package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/dlclark/regexp2"
	"go.yaml.in/yaml/v3"
)

func mustEnv(t *testing.T, buf string) *envInfo {
	t.Helper()
	env, err := loadEnvInfo([]byte(buf))
	if err != nil {
		t.Fatalf("loadEnvInfo: %v", err)
	}
	return env
}

func mustParseSub(t *testing.T, doc string) *subscription {
	t.Helper()
	sub, err := parseSubscription([]byte(doc))
	if err != nil {
		t.Fatalf("parseSubscription: %v", err)
	}
	return sub
}

// Shape A baseline mirroring the generated container template.
const shapeABase = `
proxy-providers:
  SUB1:
    type: http
    url: "https://panel.example.com/sub1"
    interval: 3600
  SUB2:
    type: http
    url: "https://provider.example.com/sub2"
    interval: 3600
proxy-groups:
  - name: SELECTOR
    type: select
    proxies: [AUTO, FALLBACK, MANUAL, LOADBALANCE, DIRECT]
  - name: AUTO
    type: url-test
    use: [SUB1, SUB2]
  - name: FALLBACK
    type: fallback
    use: [SUB1, SUB2]
  - name: MANUAL
    type: select
    use: [SUB1, SUB2]
  - name: LOADBALANCE
    type: load-balance
    use: [SUB1, SUB2]
  - name: QUIC UDP 443
    type: select
    proxies: [PASS, REJECT]
`

const sub1Doc = `
proxies:
  - name: Finland
    type: vless
  - name: Germany
    type: vless
proxy-groups:
  - name: PROXY
    type: select
    proxies:
      - "Auto select"
      - DIRECT
  - name: Auto select
    type: url-test
    proxies:
      - Finland
      - Germany
rules:
  - GEOSITE,category-ads-all,REJECT
  - AND,((DOMAIN,foo.test),(NETWORK,udp)),QUIC UDP 443
  - DOMAIN,allow.test,PROXY
  - IP-CIDR,10.0.0.0/8,DIRECT,no-resolve
  - RULE-SET,ads,REJECT
  - MATCH,PROXY
rule-providers:
  ads:
    behavior: domain
    format: yaml
    url: https://example.com/ads.yaml
    path: ./rules/a/ads.yaml
    interval: 86400
`

const (
	testSUB1URL = "https://panel.example.com/sub1"
	testSUB2URL = "https://provider.example.com/sub2"
)

func providers2() []httpProvider {
	return []httpProvider{
		{name: "SUB1", url: testSUB1URL},
		{name: "SUB2", url: testSUB2URL},
	}
}

func fragmentForDocs(t *testing.T, env *envInfo, docs map[string]string) fragment {
	t.Helper()
	caches := map[string][]byte{}
	for name, doc := range docs {
		caches[name] = []byte(doc)
	}
	// stateDir "" = pure extraction without last-good retention, the
	// semantics the pre-retention tests assert.
	frag, _ := buildFragment(env, providers2(), caches, "")
	return frag
}

func TestShapeAStaysDefault(t *testing.T) {
	env := mustEnv(t, shapeABase)
	docNoRules := "proxies:\n  - {name: Finland, type: vless}\n"

	frag := fragmentForDocs(t, env, map[string]string{"SUB1": docNoRules, "SUB2": docNoRules})

	if frag.block != emitDefaultBlock() {
		t.Fatalf("Shape A block must stay the template rules block\n--- got ---\n%s", frag.block)
	}
	if frag.groups != "" {
		t.Fatalf("Shape A groups must be empty, got %q", frag.groups)
	}
	if len(frag.active) != 0 {
		t.Fatalf("Shape A must have no active policies: %v", frag.active)
	}
}

func TestRemapShapes(t *testing.T) {
	env := mustEnv(t, shapeABase)
	e := newExtractor(env)
	sub := mustParseSub(t, sub1Doc)
	p, err := e.buildPolicy("SUB1", sub)
	if err != nil {
		t.Fatalf("buildPolicy: %v", err)
	}
	got := p.resolvedRules
	want := []string{
		"GEOSITE,category-ads-all,REJECT",
		"AND,((DOMAIN,foo.test),(NETWORK,udp)),QUIC UDP 443",
		"DOMAIN,allow.test,SUB1 PROXY",
		"IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
		"RULE-SET,SUB1 ads,REJECT",
		"MATCH,SUB1 PROXY",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("remapped rules mismatch:\n got: %v\nwant: %v", got, want)
	}
	// server references live inside the imported group: the group is
	// provider-backed but must keep the exact referenced subset via filter.
	// A separate filtered group appears only when a rule targets a server
	// directly.
	p2, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t,
		"proxies:\n  - {name: Finland, type: vless}\nrules:\n  - DOMAIN,allow.test,Finland\n"))
	if err != nil {
		t.Fatalf("buildPolicy(server target): %v", err)
	}
	if want := "DOMAIN,allow.test,SUB1 Finland"; p2.resolvedRules[0] != want {
		t.Fatalf("direct server target must map to its filtered group %q, got %q", want, p2.resolvedRules[0])
	}
	if len(p2.groups) != 1 {
		t.Fatalf("expected one filtered server group, got:\n%s", strings.Join(p2.groups, "\n---\n"))
	}
	if !strings.Contains(p2.groups[0], `"SUB1 Finland"`) ||
		!strings.Contains(p2.groups[0], `    filter: "^(?:Finland)\\z"`) ||
		!strings.Contains(p2.groups[0], "      - SUB1") {
		t.Fatalf("direct server target must use a filtered provider group:\n%s", p2.groups[0])
	}
	if len(p.groups) != 4 {
		t.Fatalf("expected two server groups and two imported groups, got:\n%s", strings.Join(p.groups, "\n---\n"))
	}
	if !strings.Contains(p.groups[0], `"SUB1 Finland"`) || !strings.Contains(p.groups[0], `filter: "^(?:Finland)\\z"`) {
		t.Fatalf("Finland server group wrong:\n%s", p.groups[0])
	}
	if !strings.Contains(p.groups[1], `"SUB1 Germany"`) || !strings.Contains(p.groups[1], `filter: "^(?:Germany)\\z"`) {
		t.Fatalf("Germany server group wrong:\n%s", p.groups[1])
	}
	inner := p.groups[2]
	if !strings.Contains(inner, `"SUB1 Auto select"`) || !strings.Contains(inner, "    proxies:") {
		t.Fatalf("inner group must list its proxies:\n%s", inner)
	}
	if strings.Index(inner, `      - "SUB1 Finland"`) > strings.Index(inner, `      - "SUB1 Germany"`) {
		t.Fatalf("inner group must keep authored server order:\n%s", inner)
	}
	if strings.Contains(inner, "use:") || strings.Contains(inner, "filter:") {
		t.Fatalf("inner group must not use a group-level provider filter:\n%s", inner)
	}
	if !strings.Contains(p.groups[3], `"SUB1 PROXY"`) || !strings.Contains(p.groups[3], `"SUB1 Auto select"`) || !strings.Contains(p.groups[3], "      - \"DIRECT\"") {
		t.Fatalf("outer group must reference inner group and DIRECT:\n%s", p.groups[3])
	}
	if len(p.ruleProviders) != 1 {
		t.Fatalf("expected one imported rule-provider, got %d", len(p.ruleProviders))
	}
	rp := strings.Join(p.ruleProviders[0].lines, "\n")
	if !strings.Contains(rp, `  "SUB1 ads":`) || !strings.Contains(rp, `path: "rules/SUB1/ads.yaml"`) ||
		!strings.Contains(rp, `behavior: "domain"`) || !strings.Contains(rp, `url: "https://example.com/ads.yaml"`) {
		t.Fatalf("imported rule-provider is wrong:\n%s", rp)
	}
}

// A multi-server subscription must keep each group's exact server subset and
// a rule targeting one server must target a per-server filtered group, never
// the whole subscription pool.
func TestGroupServerSubsetsStayExact(t *testing.T) {
	env := mustEnv(t, shapeABase)
	doc := `
proxies:
  - {name: Finland, type: vless}
  - {name: Germany, type: vless}
  - {name: Japan, type: vless}
proxy-groups:
  - name: EU
    type: url-test
    proxies: [Finland, Germany]
  - name: JP
    type: select
    proxies: [Japan]
rules:
  - DOMAIN,eu.test,EU
  - DOMAIN,jp.test,JP
  - DOMAIN,one.test,Japan
  - MATCH,EU
`
	p, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc))
	if err != nil {
		t.Fatalf("buildPolicy: %v", err)
	}
	wantRules := []string{
		"DOMAIN,eu.test,SUB1 EU",
		"DOMAIN,jp.test,SUB1 JP",
		"DOMAIN,one.test,SUB1 Japan",
		"MATCH,SUB1 EU",
	}
	if strings.Join(p.resolvedRules, "|") != strings.Join(wantRules, "|") {
		t.Fatalf("rule targets must point at the filtered groups:\n got: %v\nwant: %v", p.resolvedRules, wantRules)
	}
	groups := strings.Join(p.groups, "\n")
	for _, want := range []string{
		`"SUB1 Finland"`,
		`filter: "^(?:Finland)\\z"`,
		`"SUB1 Germany"`,
		`filter: "^(?:Germany)\\z"`,
		`"SUB1 Japan"`,
		`filter: "^(?:Japan)\\z"`,
	} {
		if !strings.Contains(groups, want) {
			t.Fatalf("missing %q in generated groups:\n%s", want, groups)
		}
	}
	var parsed struct {
		Groups []map[string]any `yaml:"proxy-groups"`
	}
	if err := yaml.Unmarshal([]byte("proxy-groups:\n"+groups+"\n"), &parsed); err != nil {
		t.Fatalf("generated groups must parse: %v\n%s", err, groups)
	}
	byName := map[string]map[string]any{}
	for _, g := range parsed.Groups {
		byName[g["name"].(string)] = g
	}
	for name, want := range map[string][]string{
		"SUB1 EU": {"SUB1 Finland", "SUB1 Germany"},
		"SUB1 JP": {"SUB1 Japan"},
	} {
		g := byName[name]
		if g == nil {
			t.Fatalf("missing group %q in %v", name, byName)
		}
		raw, _ := g["proxies"].([]any)
		var got []string
		for _, v := range raw {
			got = append(got, v.(string))
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("group %q proxy order = %v, want %v", name, got, want)
		}
		if _, ok := g["use"]; ok {
			t.Fatalf("group %q must not use group-level provider use", name)
		}
		if _, ok := g["filter"]; ok {
			t.Fatalf("group %q must not use group-level filter", name)
		}
	}
	if strings.Contains(groups, "  - name: \"SUB1\"\n") {
		t.Fatalf("a whole-pool group must not be generated:\n%s", groups)
	}

	// a name Mihomo's backtick-separated filter syntax cannot express must be
	// rejected instead of silently widening the subset
	bad := "proxies:\n  - {name: \"Fin`land\", type: vless}\nproxy-groups:\n  - {name: PROXY, type: select, proxies: [\"Fin`land\"]}\nrules:\n  - MATCH,PROXY\n"
	if _, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, bad)); err == nil ||
		!strings.Contains(err.Error(), "cannot be expressed") {
		t.Fatalf("an inexpressible subset must reject the policy, got %v", err)
	}
}

func TestRuleProviderReferencedTwiceImportedOnce(t *testing.T) {
	env := mustEnv(t, shapeABase)
	doc := `
rules:
  - RULE-SET,ads,REJECT
  - RULE-SET,ads,DIRECT
  - MATCH,DIRECT
rule-providers:
  ads:
    behavior: domain
    format: yaml
    url: https://example.com/ads.yaml
    path: ./rules/a/ads.yaml
`
	p, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc))
	if err != nil {
		t.Fatalf("buildPolicy: %v", err)
	}
	if len(p.ruleProviders) != 1 {
		t.Fatalf("the same rule-provider must be emitted once, got %d", len(p.ruleProviders))
	}
	wantRules := []string{"RULE-SET,SUB1 ads,REJECT", "RULE-SET,SUB1 ads,DIRECT", "MATCH,DIRECT"}
	if strings.Join(p.resolvedRules, "|") != strings.Join(wantRules, "|") {
		t.Fatalf("both rules must use the namespaced provider:\n got: %v\nwant: %v", p.resolvedRules, wantRules)
	}
}

func TestNoTerminalMatchAppendsGlobal(t *testing.T) {
	env := mustEnv(t, shapeABase)
	e := newExtractor(env)
	p, err := e.buildPolicy("SUB1", mustParseSub(t, "rules:\n  - DOMAIN,example.test,REJECT\n"))
	if err != nil {
		t.Fatalf("buildPolicy: %v", err)
	}
	if got := p.resolvedRules[len(p.resolvedRules)-1]; got != "MATCH,GLOBAL" {
		t.Fatalf("missing terminal MATCH must append MATCH,GLOBAL, got %q", got)
	}
}

func TestDedupIdenticalPolicies(t *testing.T) {
	env := mustEnv(t, shapeABase)
	dup := "rules:\n  - GEOSITE,category-ads-all,REJECT\n  - MATCH,DIRECT\n"

	frag := fragmentForDocs(t, env, map[string]string{"SUB1": dup, "SUB2": dup})

	if len(frag.active) != 1 || frag.active[0] != "SUB1" {
		t.Fatalf("dedup must keep the canonical SUB1 set only, got %v", frag.active)
	}
	if !strings.Contains(frag.groups, `"ROUTING SUB1"`) || !strings.Contains(frag.groups, `"ROUTING SUB2"`) {
		t.Fatalf("both options must exist:\n%s", frag.groups)
	}
	block := frag.block
	if got := strings.Count(block, "- name: "); got != 3 {
		t.Fatalf("expected three rematch proxies (SUB1, SUB2, LOCAL), got %d:\n%s", got, block)
	}
	// both rematches target the same shared set; the set is emitted once
	if n := strings.Count(block, "MATCH,DIRECT"); n != 1 {
		t.Fatalf("shared sub-rule set must be emitted once, found %d", n)
	}
	if strings.Contains(block, "\n  SUB2:") {
		t.Fatalf("dedup must not create a separate SUB2 sub-rule set:\n%s", block)
	}
	// SUB2 rematch targets the shared SUB1 set; LOCAL still targets LOCAL
	m := regexp.MustCompile(`- name: "ROUTING SUB2"\n    type: rematch\n    target-sub-rule: "SUB1"`)
	if !m.MatchString(block) {
		t.Fatalf("SUB2 rematch must target the shared SUB1 set:\n%s", block)
	}
	if !strings.Contains(block, "- name: \"ROUTING LOCAL\"\n    type: rematch\n    target-sub-rule: \"LOCAL\"") {
		t.Fatalf("LOCAL rematch missing:\n%s", block)
	}
}

func TestRulesRemovedInFreshFetch(t *testing.T) {
	env := mustEnv(t, shapeABase)
	withRules := mustParseSub(t, sub1Doc)
	noRules := "proxies:\n  - {name: Finland, type: vless}\n"
	_ = withRules

	frag1 := fragmentForDocs(t, env, map[string]string{"SUB1": sub1Doc, "SUB2": sub1Doc})
	if len(frag1.active) == 0 {
		t.Fatal("policies must activate")
	}

	// fresh fetch parsed fine but rules were removed upstream
	frag2 := fragmentForDocs(t, env, map[string]string{"SUB1": noRules, "SUB2": noRules})
	if len(frag2.active) != 0 {
		t.Fatalf("rules removed => no active policies, got %v", frag2.active)
	}
	if frag2.block != emitDefaultBlock() {
		t.Fatal("rules removed must return to the template policy block")
	}

	// mixed state: only SUB1 loses its policy; option ordering keeps SUB2 first
	frag3 := fragmentForDocs(t, env, map[string]string{"SUB1": noRules, "SUB2": sub1Doc})
	if len(frag3.active) != 1 || frag3.active[0] != "SUB2" {
		t.Fatalf("expected only SUB2 active, got %v", frag3.active)
	}
	if !strings.HasPrefix(frag3.groups, "  - name: \"ROUTING\"\n    type: select\n    proxies:\n      - \"ROUTING SUB2\"") {
		t.Fatalf("option list must start with the policy-carrying subscription:\n%s", frag3.groups)
	}
	if strings.Contains(frag3.groups, `"ROUTING SUB1"`) {
		t.Fatal("removed policy must not stay as an option")
	}
}

func TestFailedRefreshKeepsLastWorkingPolicy(t *testing.T) {
	env := mustEnv(t, shapeABase)

	// a fetch/parse failure leaves the cache file untouched: same bytes in,
	// same fragment out, last working policy preserved.
	frag := fragmentForDocs(t, env, map[string]string{"SUB1": sub1Doc})
	if len(frag.active) == 0 {
		t.Fatal("last working policy must stay active")
	}
	if got := fragmentForDocs(t, env, map[string]string{"SUB1": sub1Doc}); got.digest() != frag.digest() {
		t.Fatal("unchanged caches must produce an identical fragment")
	}
	// missing caches must not invent policies
	if got := fragmentForDocs(t, env, nil); len(got.active) != 0 {
		t.Fatalf("missing caches must yield no policies, got %v", got.active)
	}
}

func TestInvalidPoliciesRejected(t *testing.T) {
	cases := []struct {
		name string
		doc  string
	}{
		{"unknown target", "rules:\n  - DOMAIN,x.test,NOSUCH\n"},
		{"sub-rule rule", "rules:\n  - SUB-RULE,(DOMAIN,x.test),other\n"},
		{"rematch-name rule", "rules:\n  - REMATCH-NAME,foo,REJECT\n"},
		{"relay group", "proxy-groups:\n  - {name: PROXY, type: relay, proxies: [DIRECT]}\nrules:\n  - MATCH,PROXY\n"},
		{"group with use", "proxy-groups:\n  - {name: PROXY, type: select, use: [SUB1]}\nrules:\n  - MATCH,PROXY\n"},
		{"file rule provider", "rules:\n  - RULE-SET,local,REJECT\nrule-providers:\n  local:\n    behavior: domain\n    type: file\n    path: ./rules/x.yaml\n"},
		{"provider missing", "rules:\n  - RULE-SET,nope,REJECT\n"},
		{"unknown group ref", "proxy-groups:\n  - {name: PROXY, type: select, proxies: [GHOST]}\nrules:\n  - MATCH,PROXY\n"},
		{"include-all-proxies", "proxy-groups:\n  - {name: PROXY, type: select, proxies: [DIRECT], include-all-proxies: true}\nrules:\n  - MATCH,PROXY\n"},
		{"include-all-providers", "proxy-groups:\n  - {name: PROXY, type: select, proxies: [DIRECT], include-all-providers: true}\nrules:\n  - MATCH,PROXY\n"},
		{"empty group", "proxy-groups:\n  - {name: PROXY, type: select}\nrules:\n  - MATCH,PROXY\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := mustEnv(t, shapeABase)
			e := newExtractor(env)
			if _, err := e.buildPolicy("SUB1", mustParseSub(t, tc.doc)); err == nil {
				t.Fatalf("policy must be rejected")
			}
		})
	}
}

func TestLocalTemplateTargetsUnchanged(t *testing.T) {
	env := mustEnv(t, shapeABase)
	e := newExtractor(env)
	p, err := e.buildPolicy("SUB1", mustParseSub(t,
		"rules:\n  - DST-PORT,53,SELECTOR\n  - NETWORK,udp,QUIC UDP 443\n  - MATCH,AUTO\n"))
	if err != nil {
		t.Fatalf("buildPolicy: %v", err)
	}
	want := []string{"DST-PORT,53,SELECTOR", "NETWORK,udp,QUIC UDP 443", "MATCH,AUTO"}
	if strings.Join(p.resolvedRules, "|") != strings.Join(want, "|") {
		t.Fatalf("local targets must pass through: %v", p.resolvedRules)
	}
	if len(p.groups) != 0 || len(p.ruleProviders) != 0 {
		t.Fatal("no group/rule-provider imports expected")
	}
}

func TestProviderCachePathMirrorsMihomo(t *testing.T) {
	got := providerCachePath("/etc/mihomo", httpProvider{name: "SUB1", url: "https://panel.example.com/sub1"})
	if base := filepath.Base(got); len(base) != 32 {
		t.Fatalf("cache file name must be an md5 hex, got %q", base)
	}
	if dir := filepath.Base(filepath.Dir(got)); dir != "proxies" {
		t.Fatalf("cache must live under proxies/, got %q", dir)
	}
	// explicit provider paths take precedence; a relative one resolves
	// against the Mihomo home dir exactly like constant/path.go does (never
	// against the helper's CWD), absolute paths stay untouched
	if got := providerCachePath("/etc/mihomo", httpProvider{name: "SUB1", url: "https://x", path: "cache/sub1.yaml"}); got != "/etc/mihomo/cache/sub1.yaml" {
		t.Fatalf("relative path must resolve against the workdir, got %q", got)
	}
	if got := providerCachePath("/etc/mihomo", httpProvider{name: "SUB1", url: "https://x", path: "/var/cache/sub1.yaml"}); got != "/var/cache/sub1.yaml" {
		t.Fatalf("absolute path must stay unchanged, got %q", got)
	}
}

func TestFragmentDeterminism(t *testing.T) {
	env := mustEnv(t, shapeABase)
	sub2Doc := strings.Replace(sub1Doc, "allow.test", "block.test", 1)
	providers := providers2()
	a, _ := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(sub1Doc), "SUB2": []byte(sub2Doc)}, "")
	b, _ := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(sub1Doc), "SUB2": []byte(sub2Doc)}, "")
	if a.digest() != b.digest() {
		t.Fatal("fragments must be deterministic")
	}
	if !strings.Contains(a.block, "MATCH,ROUTING") || a.groups == "" {
		t.Fatal("Shape B expected")
	}
}

func TestAllRematchOptionsHaveSubRuleSets(t *testing.T) {
	env := mustEnv(t, shapeABase)
	sub2Doc := "rules:\n  - DOMAIN,block.test,REJECT\n  - MATCH,SUBPROXY\nproxy-groups:\n  - {name: SUBPROXY, type: select, proxies: [DIRECT]}\n"
	frag := fragmentForDocs(t, env, map[string]string{"SUB1": sub1Doc, "SUB2": sub2Doc})

	for _, provider := range []string{"SUB1", "SUB2"} {
		if !strings.Contains(frag.block, `name: "ROUTING `+provider+`"`) {
			t.Fatalf("missing rematch for %s", provider)
		}
	}
	// structural invariant: every rematch target has its sub-rule set, so no
	// rematch can ever hit the "absent sub-rule -> top-level rules" fallback
	// (which would recurse into MATCH,ROUTING and blackhole through the
	// rematch cycle detection).
	if !strings.Contains(frag.block, "\n  SUB1:") || !strings.Contains(frag.block, "\n  SUB2:") || !strings.Contains(frag.block, "\n  LOCAL:") {
		t.Fatalf("every rematch target needs a sub-rules set:\n%s", frag.block)
	}
	if !strings.Contains(frag.groups, `- name: "ROUTING"`) {
		t.Fatalf("ROUTING dispatcher group missing:\n%s", frag.groups)
	}
}

// defaultTemplateRules must stay in sync with the container template. The
// template documents the default block in the comment above $SUBPOLICY_BLOCK.
func TestTemplateRulesConstMatchesTemplate(t *testing.T) {
	path := filepath.Join("..", "mihomo-fs", "etc", "mihomo_preset", "template", "default_config.yaml")
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("template not found at %s: %v", path, err)
	}
	var documented []string
	inComment := false
	for _, line := range strings.Split(string(buf), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "# rules:"):
			inComment = true
		case inComment && strings.HasPrefix(trimmed, "#   - "):
			documented = append(documented, strings.TrimPrefix(trimmed, "#   - "))
		case inComment:
			inComment = false
		}
	}
	if strings.Join(documented, "|") != strings.Join(defaultTemplateRules, "|") {
		t.Fatalf("template documented rules out of sync with the helper:\n template: %s\n helper:   %s", documented, defaultTemplateRules)
	}
}

// --------------------------------------------------------------------------
// M2: last-good retention — a successfully fetched subscription whose fresh
// content cannot be parsed/imported keeps its last working policy; a
// legitimate rules removal is a distinct event that still drops the option.
// --------------------------------------------------------------------------

func fragActive(f fragment, provider string) bool {
	for _, k := range f.active {
		if k == provider {
			return true
		}
	}
	return false
}

func TestFailedContentKeepsLastWorkingPolicy(t *testing.T) {
	env := mustEnv(t, shapeABase)
	providers := providers2()
	state := t.TempDir()

	frag1, plan1 := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(sub1Doc)}, state)
	if !fragActive(frag1, "SUB1") {
		t.Fatalf("working policy must activate: %v", frag1.active)
	}
	// a fresh mapping is only a candidate until the caller commits the plan
	if _, ok := retainedLastGood(state, "SUB1", testSUB1URL); ok {
		t.Fatal("retention must not be written before the activation commit")
	}
	plan1.commit()
	retained, ok := retainedLastGood(state, "SUB1", testSUB1URL)
	if !ok || !bytes.Equal(retained, []byte(sub1Doc)) {
		t.Fatal("a committed policy must retain its content for the provider")
	}

	badFresh := "proxies:\n  - {name: Finland, type: vless}\n  - {name: Germany, type: vless}\nrules:\n  - DOMAIN,x.test,NOSUCH\n"

	// fresh content parses but its policy cannot be mapped -> last good kept
	frag2, _ := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(badFresh)}, state)
	if !fragActive(frag2, "SUB1") {
		t.Fatalf("unmappable fresh content must keep the last working policy, got %v", frag2.active)
	}
	if frag2.digest() != frag1.digest() {
		t.Fatal("the retained policy must render the identical fragment")
	}
	found := false
	for _, n := range frag2.notes {
		if strings.Contains(n, "kept the last working policy") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the retention fallback must be visible in the notes: %v", frag2.notes)
	}

	// exactly the same fresh content without retained state drops the policy
	frag3, _ := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(badFresh)}, "")
	if fragActive(frag3, "SUB1") || frag3.block != emitDefaultBlock() {
		t.Fatalf("without retained state the policy must drop: %v", frag3.active)
	}

	// a present-but-unparseable cache cannot validate server identities, so
	// retained content is not activated (X2)
	frag5, _ := buildFragment(env, providers, map[string][]byte{"SUB1": []byte("rules: [unclosed\n")}, state)
	if fragActive(frag5, "SUB1") {
		t.Fatalf("present unparseable cache must not activate retained content: %v", frag5.active)
	}
	foundUnparseable := false
	for _, n := range frag5.notes {
		if strings.Contains(n, "fresh cache is unparseable; cannot validate the retained policy; not using it") {
			foundUnparseable = true
		}
	}
	if !foundUnparseable {
		t.Fatalf("unparseable-cache drop must be distinct: %v", frag5.notes)
	}
	// an absent cache has no newer content to compare against: retention is used
	frag5b, _ := buildFragmentState(env, providers, map[string]cacheEntry{"SUB1": {state: cacheAbsent}}, state)
	if !fragActive(frag5b, "SUB1") || frag5b.digest() != frag1.digest() {
		t.Fatalf("absent cache must keep the last working policy: %v", frag5b.active)
	}

	// failed cycles never touch the retained content
	retained2, ok := retainedLastGood(state, "SUB1", testSUB1URL)
	if !ok || !bytes.Equal(retained2, []byte(sub1Doc)) {
		t.Fatal("failures must not modify the retained content")
	}

	// a later good fetch refreshes the retention; a following failure then
	// keeps the NEW policy, not the historical one
	good2 := "rules:\n  - DOMAIN,other.test,REJECT\n  - MATCH,DIRECT\n"
	frag6, plan6 := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(good2)}, state)
	if !fragActive(frag6, "SUB1") {
		t.Fatalf("fresh good content must activate: %v", frag6.active)
	}
	plan6.commit()
	if retained3, ok := retainedLastGood(state, "SUB1", testSUB1URL); !ok || !bytes.Equal(retained3, []byte(good2)) {
		t.Fatal("the refreshed content must be retained")
	}
	frag7, _ := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(badFresh)}, state)
	if !fragActive(frag7, "SUB1") || frag7.digest() != frag6.digest() {
		t.Fatal("the follow-up failure must keep the refreshed last working policy")
	}

	// distinct event: fresh fetch legitimately carries no rules -> the option
	// drops and its retained content is purged immediately, so a later import
	// error cannot resurrect it
	noRules := "proxies:\n  - {name: Finland, type: vless}\n"
	frag4, _ := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(noRules)}, state)
	if fragActive(frag4, "SUB1") || frag4.block != emitDefaultBlock() {
		t.Fatalf("legitimate rules removal must drop the option despite retention: %v", frag4.active)
	}
	if _, ok := retainedLastGood(state, "SUB1", testSUB1URL); ok {
		t.Fatal("a confirmed rules removal must purge the retained content immediately")
	}
	frag8, _ := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(badFresh)}, state)
	if fragActive(frag8, "SUB1") || frag8.block != emitDefaultBlock() {
		t.Fatalf("after a confirmed removal an import error must keep nothing: %v", frag8.active)
	}
}

// The retained content is re-mapped through the ordinary pipeline; if it no
// longer maps (e.g. the template name universe changed), the provider
// contributes nothing and the double failure is logged distinctly.
func TestRetainedContentAlsoUnmappable(t *testing.T) {
	aliasBase := `
proxy-providers:
  SUB1:
    type: http
    url: https://panel.example.com/sub1
  SUB2:
    type: http
    url: https://provider.example.com/sub2
proxy-groups:
  - name: ALIASGROUP
    type: select
    proxies: [DIRECT]
`
	envWithAlias := mustEnv(t, aliasBase)
	goodDoc := "rules:\n  - DST-PORT,53,ALIASGROUP\n  - MATCH,DIRECT\n"
	state := t.TempDir()
	frag1, plan1 := buildFragment(envWithAlias, providers2(), map[string][]byte{"SUB1": []byte(goodDoc)}, state)
	if !fragActive(frag1, "SUB1") {
		t.Fatalf("good content must map against the alias env: %v", frag1.active)
	}
	plan1.commit()

	// the template no longer knows ALIASGROUP: the cache (and the retained
	// last-good content, which holds the same doc) both fail there
	env := mustEnv(t, strings.Replace(aliasBase, "proxy-groups:\n  - name: ALIASGROUP\n    type: select\n    proxies: [DIRECT]\n", "", 1))
	frag2, _ := buildFragment(env, providers2(), map[string][]byte{"SUB1": []byte(goodDoc)}, state)
	if fragActive(frag2, "SUB1") || frag2.block != emitDefaultBlock() {
		t.Fatalf("content that cannot map anywhere must not stay active: %v", frag2.active)
	}
	found := false
	for _, n := range frag2.notes {
		if strings.Contains(n, "retained last working policy is also unmappable") {
			found = true
		}
	}
	if !found {
		t.Fatalf("double failure must be logged distinctly: %v", frag2.notes)
	}
}

// --------------------------------------------------------------------------
// L1: nested map keys are always quoted, so a crafted field from a
// subscription cannot corrupt the generated YAML structure.
// --------------------------------------------------------------------------

func TestNestedMapKeysQuoted(t *testing.T) {
	out := strings.Join(yamlFieldLines(2, "header", map[string]any{
		"a: [b": "x",
		"c\nd":  map[string]any{"e: f": true},
	}), "\n")

	var back map[string]any
	if err := yaml.Unmarshal([]byte(out), &back); err != nil {
		t.Fatalf("crafted nested keys must keep the YAML parseable: %v\n--- out ---\n%s", err, out)
	}
	h, ok := back["header"].(map[string]any)
	if !ok {
		t.Fatalf("header must stay a map:\n%s", out)
	}
	if _, ok := h["a: [b"]; !ok {
		t.Fatalf("crafted key must survive the round trip:\n%s", out)
	}
	child, ok := h["c\nd"].(map[string]any)
	if !ok {
		t.Fatalf("crafted nested map must survive:\n%s", out)
	}
	if v, ok := child["e: f"].(bool); !ok || !v {
		t.Fatalf("crafted grandchild key must survive:\n%s", out)
	}
}

// --------------------------------------------------------------------------
// P2: explicit local-name collisions are rejected instead of silently binding
// the subscription's group/rule target to the local template name.
// --------------------------------------------------------------------------

func TestLocalNameCollisionRejected(t *testing.T) {
	cases := []struct {
		name string
		doc  string
	}{
		{
			"rule target collides with a local group",
			"proxy-groups:\n  - {name: SELECTOR, type: select, proxies: [DIRECT]}\nrules:\n  - MATCH,SELECTOR\n",
		},
		{
			"group reference collides with a local group",
			"proxy-groups:\n  - {name: AUTO, type: select, proxies: [DIRECT]}\n  - {name: PROXY, type: select, proxies: [AUTO]}\nrules:\n  - MATCH,PROXY\n",
		},
		{
			"rule-provider proxy collides with a local group",
			"proxy-groups:\n  - {name: AUTO, type: select, proxies: [DIRECT]}\nrules:\n  - RULE-SET,ads,REJECT\nrule-providers:\n  ads:\n    behavior: domain\n    url: https://example.com/ads.yaml\n    proxy: AUTO\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := mustEnv(t, shapeABase)
			_, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, tc.doc))
			if err == nil {
				t.Fatal("a name collision with the local template group must reject the policy")
			}
			if !strings.Contains(err.Error(), "name collision with local template group") {
				t.Fatalf("error must name the collision clearly, got: %v", err)
			}
		})
	}
}

// --------------------------------------------------------------------------
// P2: rule-provider `proxy` is a target in the subscription namespace and
// must be remapped exactly like rule targets.
// --------------------------------------------------------------------------

func TestRuleProviderProxyRemapped(t *testing.T) {
	env := mustEnv(t, shapeABase)
	doc := `
proxies:
  - {name: Finland, type: vless}
proxy-groups:
  - name: PROXY
    type: select
    proxies: [Finland]
rules:
  - RULE-SET,via-group,REJECT
  - RULE-SET,via-server,DIRECT
  - RULE-SET,builtin,REJECT
  - RULE-SET,local,REJECT
  - MATCH,DIRECT
rule-providers:
  via-group:
    behavior: domain
    url: https://example.com/a.yaml
    proxy: PROXY
  via-server:
    behavior: domain
    url: https://example.com/b.yaml
    proxy: Finland
  builtin:
    behavior: domain
    url: https://example.com/c.yaml
    proxy: DIRECT
  local:
    behavior: domain
    url: https://example.com/d.yaml
    proxy: SELECTOR
`
	p, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc))
	if err != nil {
		t.Fatalf("buildPolicy: %v", err)
	}
	providers := strings.Join(func() []string {
		var out []string
		for _, rp := range p.ruleProviders {
			out = append(out, strings.Join(rp.lines, "\n"))
		}
		return out
	}(), "\n")
	for _, want := range []string{
		`proxy: "SUB1 PROXY"`,
		`proxy: "SUB1 Finland"`,
		`proxy: "DIRECT"`,
		`proxy: "SELECTOR"`,
	} {
		if !strings.Contains(providers, want) {
			t.Fatalf("missing %q in rule-provider entries:\n%s", want, providers)
		}
	}
	groups := strings.Join(p.groups, "\n")
	if !strings.Contains(groups, `"SUB1 Finland"`) || !strings.Contains(groups, `filter: "^(?:Finland)\\z"`) {
		t.Fatalf("server-target proxy must create its filtered group:\n%s", groups)
	}
}

// --------------------------------------------------------------------------
// P2: present-but-false/zero/empty group options must survive the round trip
// instead of being replaced by Mihomo defaults.
// --------------------------------------------------------------------------

func TestExplicitFalseAndZeroGroupFieldsRendered(t *testing.T) {
	env := mustEnv(t, shapeABase)
	doc := `
proxy-groups:
  - name: PROXY
    type: select
    proxies: [DIRECT]
    lazy: false
    hidden: true
    interval: 0
    url: ""
rules:
  - MATCH,PROXY
`
	p, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc))
	if err != nil {
		t.Fatalf("buildPolicy: %v", err)
	}
	if len(p.groups) != 1 {
		t.Fatalf("expected one group, got %d", len(p.groups))
	}
	rendered := "proxy-groups:\n" + p.groups[0] + "\n"
	var back struct {
		Groups []map[string]any `yaml:"proxy-groups"`
	}
	if err := yaml.Unmarshal([]byte(rendered), &back); err != nil {
		t.Fatalf("rendered group must stay valid YAML: %v\n%s", err, rendered)
	}
	if len(back.Groups) != 1 {
		t.Fatalf("expected one parsed group:\n%s", rendered)
	}
	g := back.Groups[0]
	if v, ok := g["lazy"].(bool); !ok || v {
		t.Fatalf("lazy: false must stay explicit, got %#v", g["lazy"])
	}
	if v, ok := g["hidden"].(bool); !ok || !v {
		t.Fatalf("hidden: true must stay explicit, got %#v", g["hidden"])
	}
	if v, ok := g["interval"].(int); !ok || v != 0 {
		t.Fatalf("interval: 0 must stay explicit, got %#v", g["interval"])
	}
	if v, ok := g["url"].(string); !ok || v != "" {
		t.Fatalf("empty string must stay explicit, got %#v", g["url"])
	}
}

// --------------------------------------------------------------------------
// B1: a subscription SERVER whose name collides with any local name must be
// rejected at all three binding points, exactly like a colliding group.
// --------------------------------------------------------------------------

func TestServerLocalNameCollisionRejected(t *testing.T) {
	cases := []struct {
		name string
		doc  string
	}{
		{
			"rule target",
			"proxies:\n  - {name: SELECTOR, type: vless}\nrules:\n  - DOMAIN,one.test,SELECTOR\n",
		},
		{
			"group server reference",
			"proxies:\n  - {name: SELECTOR, type: vless}\nproxy-groups:\n  - {name: PROXY, type: select, proxies: [SELECTOR]}\nrules:\n  - MATCH,PROXY\n",
		},
		{
			"rule-provider proxy",
			"proxies:\n  - {name: SELECTOR, type: vless}\nrules:\n  - RULE-SET,ads,REJECT\nrule-providers:\n  ads:\n    behavior: domain\n    url: https://example.com/ads.yaml\n    proxy: SELECTOR\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := mustEnv(t, shapeABase)
			_, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, tc.doc))
			if err == nil {
				t.Fatal("a subscription server colliding with a local name must reject the policy")
			}
			if !strings.Contains(err.Error(), "name collision with local template group") {
				t.Fatalf("error must name the collision clearly, got: %v", err)
			}
			if !strings.Contains(err.Error(), `"SELECTOR"`) {
				t.Fatalf("error must identify the colliding name, got: %v", err)
			}
		})
	}
}

// N1: a proxy-group and a rule-provider may share a name in Mihomo. Generated
// group names and rule-provider names need separate collision namespaces.
func TestServerGroupAndRuleProviderMayShareName(t *testing.T) {
	env := mustEnv(t, shapeABase)
	doc := `
proxies:
  - {name: ads, type: vless}
rules:
  - DOMAIN,one.test,ads
  - RULE-SET,ads,REJECT
  - MATCH,DIRECT
rule-providers:
  ads:
    behavior: domain
    url: https://example.com/ads.yaml
`
	p, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc))
	if err != nil {
		t.Fatalf("a server group and rule-provider sharing a name must import: %v", err)
	}
	groups := strings.Join(p.groups, "\n")
	if !strings.Contains(groups, `"SUB1 ads"`) || !strings.Contains(groups, `filter: "^(?:ads)\\z"`) {
		t.Fatalf("missing the filtered server group:\n%s", groups)
	}
	if len(p.ruleProviders) != 1 {
		t.Fatalf("expected one rule-provider, got %d", len(p.ruleProviders))
	}
	rp := strings.Join(p.ruleProviders[0].lines, "\n")
	if !strings.Contains(rp, `  "SUB1 ads":`) {
		t.Fatalf("rule-provider must keep its own namespace:\n%s", rp)
	}
	want := []string{"DOMAIN,one.test,SUB1 ads", "RULE-SET,SUB1 ads,REJECT", "MATCH,DIRECT"}
	if strings.Join(p.resolvedRules, "|") != strings.Join(want, "|") {
		t.Fatalf("resolved rules mismatch:\n got: %v\nwant: %v", p.resolvedRules, want)
	}
}

// --------------------------------------------------------------------------
// S1: behavior is a closed allowlist and is rendered as a quoted scalar, so a
// subscription value can never inject YAML.
// --------------------------------------------------------------------------

func TestRuleProviderBehaviorAllowlist(t *testing.T) {
	env := mustEnv(t, shapeABase)
	for _, behavior := range []string{"domain", "ipcidr", "classical"} {
		doc := "rules:\n  - RULE-SET,ads,REJECT\n  - MATCH,DIRECT\nrule-providers:\n  ads:\n    behavior: " + behavior + "\n    url: https://example.com/ads.yaml\n"
		p, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc))
		if err != nil {
			t.Fatalf("allowed behavior %q rejected: %v", behavior, err)
		}
		rp := strings.Join(p.ruleProviders[0].lines, "\n")
		if !strings.Contains(rp, `behavior: "`+behavior+`"`) {
			t.Fatalf("behavior %q must be quoted and intact:\n%s", behavior, rp)
		}
	}
	crafted := "rules:\n  - RULE-SET,ads,REJECT\n  - MATCH,DIRECT\nrule-providers:\n  ads:\n    behavior: \"domain\\nrules:\\n  - MATCH,DIRECT\"\n    url: https://example.com/ads.yaml\n"
	if _, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, crafted)); err == nil ||
		!strings.Contains(err.Error(), "unsupported behavior") {
		t.Fatalf("a crafted behavior payload must reject the policy, got %v", err)
	}
}

// --------------------------------------------------------------------------
// B3: optional rule-provider string fields authored empty are absent; false
// and 0 remain explicit (the group lazy:false case lives in
// TestExplicitFalseAndZeroGroupFieldsRendered).
// --------------------------------------------------------------------------

func TestEmptyRuleProviderStringFieldsTreatedAsAbsent(t *testing.T) {
	env := mustEnv(t, shapeABase)
	doc := `
rules:
  - RULE-SET,ads,REJECT
  - MATCH,DIRECT
rule-providers:
  ads:
    behavior: domain
    format: ""
    url: https://example.com/ads.yaml
    proxy: ""
    interval: 0
    size-limit: 0
`
	p, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc))
	if err != nil {
		t.Fatalf("empty optional strings must be treated as absent: %v", err)
	}
	rp := strings.Join(p.ruleProviders[0].lines, "\n")
	for _, absent := range []string{"proxy:", "format:"} {
		if strings.Contains(rp, absent) {
			t.Fatalf("empty %s field must not be emitted:\n%s", absent, rp)
		}
	}
	for _, present := range []string{"interval: 0", "size-limit: 0"} {
		if !strings.Contains(rp, present) {
			t.Fatalf("explicit %s must stay rendered:\n%s", present, rp)
		}
	}
	if len(p.resolvedRules) == 0 || !strings.Contains(p.resolvedRules[0], "RULE-SET,SUB1 ads") {
		t.Fatalf("the policy must remain active: %v", p.resolvedRules)
	}
}

// N2: Mihomo's regexp2 engine makes `$` match before a trailing newline, so
// the subset filter must use `\z`. A proxy named "Finland\n" must not be
// pulled in by an exact "Finland" filter, and prefixes must not match.
func TestSubsetFilterUsesTextEndAnchor(t *testing.T) {
	filter, err := subsetFilter([]string{"Finland"})
	if err != nil {
		t.Fatal(err)
	}
	re := regexp2.MustCompile(filter, regexp2.None)
	for _, tc := range []struct {
		name  string
		match bool
	}{
		{"Finland", true},
		{"Finland\n", false},
		{"Finland2", false},
		{"xFinland", false},
	} {
		got, err := re.MatchString(tc.name)
		if err != nil {
			t.Fatalf("%q: %v", tc.name, err)
		}
		if got != tc.match {
			t.Fatalf("filter %q on %q = %v, want %v", filter, tc.name, got, tc.match)
		}
	}
}

// F4: Shape A already has a local top-level rule-providers section, so any
// imported rule-provider would make the generated config emit that key twice.
// The policy must be rejected even when the names do not collide.
func TestLocalRuleProvidersSectionRejectsImport(t *testing.T) {
	env := mustEnv(t, shapeABase+`
rule-providers:
  local-ads:
    type: http
    behavior: domain
    url: https://example.com/local.yaml
`)
	doc := "rules:\n  - RULE-SET,ads,REJECT\n  - MATCH,DIRECT\nrule-providers:\n  ads:\n    behavior: domain\n    url: https://example.com/ads.yaml\n"
	_, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc))
	if err == nil || !strings.Contains(err.Error(), "duplicate top-level key") {
		t.Fatalf("an imported rule-provider beside a local rule-providers section must be rejected, got %v", err)
	}

	emptySection := mustEnv(t, shapeABase+"rule-providers: {}\n")
	if _, err := newExtractor(emptySection).buildPolicy("SUB1", mustParseSub(t, doc)); err == nil ||
		!strings.Contains(err.Error(), "duplicate top-level key") {
		t.Fatalf("even an empty local rule-providers key makes imports a duplicate, got %v", err)
	}
}

// The same collision rule covers local proxy names, not only local groups.
func TestServerLocalProxyNameCollisionRejected(t *testing.T) {
	env := mustEnv(t, shapeABase+`
proxies:
  - {name: LOCAL-PROXY, type: vless, server: 127.0.0.1, port: 443}
`)
	doc := "proxies:\n  - {name: LOCAL-PROXY, type: vless}\nrules:\n  - DOMAIN,one.test,LOCAL-PROXY\n"
	if _, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc)); err == nil ||
		!strings.Contains(err.Error(), "name collision with local template group") {
		t.Fatalf("a subscription server colliding with a local proxy must reject the policy, got %v", err)
	}
}

// P1-2: retained content is re-mapped against its own old server names. If
// the current provider renamed those servers, the retained policy must not be
// activated (its filtered groups would match nothing and silently fall back).
func TestRetainedPolicyRejectedWhenServersRenamed(t *testing.T) {
	env := mustEnv(t, shapeABase)
	providers := providers2()
	state := t.TempDir()
	retainedDoc := "proxies:\n  - {name: Finland, type: vless}\nproxy-groups:\n  - {name: PROXY, type: select, proxies: [Finland]}\nrules:\n  - MATCH,PROXY\n"
	frag1, plan := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(retainedDoc)}, state)
	if !fragActive(frag1, "SUB1") {
		t.Fatal("retained fixture must map")
	}
	plan.commit()

	renamed := "proxies:\n  - {name: Finland-01, type: vless}\nrules:\n  - DOMAIN,x.test,NOSUCH\n"
	frag2, _ := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(renamed)}, state)
	if fragActive(frag2, "SUB1") || frag2.block != emitDefaultBlock() {
		t.Fatalf("retained policy with missing servers must not activate: %v\n%s", frag2.active, frag2.groups)
	}
	found := false
	for _, n := range frag2.notes {
		if strings.Contains(n, "retained policy references servers missing from the current provider (Finland); not using it") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing-server rejection must be distinct: %v", frag2.notes)
	}
	if strings.Contains(frag2.groups, "SUB1 Finland") {
		t.Fatalf("no filtered group for a missing server may remain:\n%s", frag2.groups)
	}

	stillThere := "proxies:\n  - {name: Finland, type: vless}\nrules:\n  - DOMAIN,x.test,NOSUCH\n"
	frag3, _ := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(stillThere)}, state)
	if !fragActive(frag3, "SUB1") || frag3.digest() != frag1.digest() {
		t.Fatalf("retained policy must be used while its servers still exist: %v", frag3.active)
	}
}

// P1-3: cache absence/empty/unreadable is temporary unavailability and uses
// last-good; only present-and-parseable content without rules purges it.
func TestCacheUnavailableUsesRetained(t *testing.T) {
	env := mustEnv(t, shapeABase)
	providers := providers2()
	state := t.TempDir()
	good := "rules:\n  - DOMAIN,a.test,REJECT\n  - MATCH,DIRECT\n"
	frag1, plan := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(good)}, state)
	if !fragActive(frag1, "SUB1") {
		t.Fatal("fixture must activate")
	}
	plan.commit()

	cases := []struct {
		name  string
		cache map[string]cacheEntry
		note  string
	}{
		{"missing", map[string]cacheEntry{}, "no fetched cache for provider SUB1 yet; kept the last working policy"},
		{"empty", map[string]cacheEntry{"SUB1": {state: cacheEmpty}}, "cache is empty; kept the last working policy"},
		{"unreadable", map[string]cacheEntry{"SUB1": {state: cacheUnreadable, err: errors.New("denied")}}, "cache is unreadable: denied; kept the last working policy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frag, _ := buildFragmentState(env, providers, tc.cache, state)
			if !fragActive(frag, "SUB1") || frag.digest() != frag1.digest() {
				t.Fatalf("cache %s must use retained policy, got %v", tc.name, frag.active)
			}
			found := false
			for _, n := range frag.notes {
				if strings.Contains(n, tc.note) {
					found = true
				}
			}
			if !found {
				t.Fatalf("cache %s note missing:\n%v", tc.name, frag.notes)
			}
		})
	}

	// first boot with no cache and no retention stays empty
	freshState := t.TempDir()
	fragEmpty, _ := buildFragmentState(env, providers, map[string]cacheEntry{}, freshState)
	if fragActive(fragEmpty, "SUB1") || fragEmpty.block != emitDefaultBlock() {
		t.Fatalf("first boot without cache must stay Shape A: %v", fragEmpty.active)
	}

	// present-and-parseable without rules is confirmed removal and purges
	fragRemoved, _ := buildFragment(env, providers, map[string][]byte{"SUB1": []byte("proxies:\n  - {name: Finland, type: vless}\n")}, state)
	if fragActive(fragRemoved, "SUB1") {
		t.Fatal("rules removal must drop the policy")
	}
	if _, ok := retainedLastGood(state, "SUB1", testSUB1URL); ok {
		t.Fatal("rules removal must purge retained content")
	}
}

// P2-2: last-good files are bound to the provider URL, not just its name.
func TestRetentionIsBoundToProviderURL(t *testing.T) {
	env := mustEnv(t, shapeABase)
	state := t.TempDir()
	pvA := httpProvider{name: "SUB1", url: "https://a.example/sub"}
	pvB := httpProvider{name: "SUB1", url: "https://b.example/sub"}
	good := "rules:\n  - DOMAIN,a.test,REJECT\n  - MATCH,DIRECT\n"
	_, planA := buildFragment(env, []httpProvider{pvA}, map[string][]byte{"SUB1": []byte(good)}, state)
	if planA.content["SUB1"].URLHash != providerURLHash(pvA.url) {
		t.Fatal("plan must store the provider URL hash")
	}
	planA.commit()
	if _, ok := retainedLastGood(state, "SUB1", pvA.url); !ok {
		t.Fatal("retained content for URL A must exist")
	}

	bad := "proxies:\n  - {name: Finland, type: vless}\nrules:\n  - DOMAIN,x.test,NOSUCH\n"
	fragB, _ := buildFragment(env, []httpProvider{pvB}, map[string][]byte{"SUB1": []byte(bad)}, state)
	if fragActive(fragB, "SUB1") {
		t.Fatal("a foreign URL's retained policy must not activate")
	}
	if _, ok := retainedLastGood(state, "SUB1", pvA.url); ok {
		t.Fatal("stale URL A retention must be purged")
	}
	if _, ok := retainedLastGood(state, "SUB1", pvB.url); ok {
		t.Fatal("URL B has no retention")
	}
	matches, _ := filepath.Glob(filepath.Join(state, lastGoodDirName, providerKey("SUB1")+"-*.yaml"))
	if len(matches) != 0 {
		t.Fatalf("no stale last-good variants may remain: %v", matches)
	}
	if _, err := os.Stat(filepath.Join(state, lastGoodDirName, providerKey("SUB1")+"-"+providerURLHash(pvA.url)+".yaml")); !os.IsNotExist(err) {
		t.Fatalf("exact stale URL A filename still exists: %v", err)
	}
}

// P1-4: Shape A provider blocks carry the effective per-provider
// health-check URL (including per-provider overrides).
func TestHTTPProvidersCarryHealthCheckURL(t *testing.T) {
	base := `
proxy-providers:
  SUB1:
    type: http
    url: https://a.example/sub
    health-check:
      enable: true
      url: https://hc.example/one
  SUB2:
    type: http
    url: https://b.example/sub
    health-check:
      enable: true
      url: https://hc.example/two
`
	providers, err := httpProvidersFromBase([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, pv := range providers {
		got[pv.name] = pv.hcURL
	}
	if got["SUB1"] != "https://hc.example/one" || got["SUB2"] != "https://hc.example/two" {
		t.Fatalf("provider health-check URLs = %v", got)
	}
}

// P2-1: empty-fallback is a supported group parameter; include-all variants
// cannot be reproduced and are rejected (covered in TestInvalidPoliciesRejected).
func TestGroupEmptyFallbackRendered(t *testing.T) {
	env := mustEnv(t, shapeABase)
	doc := "proxy-groups:\n  - name: PROXY\n    type: fallback\n    proxies: [DIRECT]\n    empty-fallback: COMPATIBLE\nrules:\n  - MATCH,PROXY\n"
	p, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc))
	if err != nil {
		t.Fatalf("buildPolicy: %v", err)
	}
	if len(p.groups) != 1 || !strings.Contains(p.groups[0], "empty-fallback: \"COMPATIBLE\"") {
		t.Fatalf("empty-fallback must be rendered:\n%s", strings.Join(p.groups, "\n---\n"))
	}
}

// X1: empty-fallback must name a top-level non-group proxy. Builtins and
// local template proxies pass; subscription servers/groups, local groups and
// unknown names reject only the offending policy.
func TestEmptyFallbackValidation(t *testing.T) {
	env := mustEnv(t, shapeABase)
	cases := []struct {
		name    string
		doc     string
		wantErr string
	}{
		{"builtin", "proxy-groups:\n  - {name: PROXY, type: fallback, proxies: [DIRECT], empty-fallback: COMPATIBLE}\nrules:\n  - MATCH,PROXY\n", ""},
		{"server", "proxies:\n  - {name: A, type: vless}\nproxy-groups:\n  - {name: PROXY, type: fallback, proxies: [A], empty-fallback: A}\nrules:\n  - MATCH,PROXY\n", "subscription-defined server"},
		{"local group", "proxy-groups:\n  - {name: PROXY, type: fallback, proxies: [DIRECT], empty-fallback: SELECTOR}\nrules:\n  - MATCH,PROXY\n", "local template group"},
		{"subscription group", "proxy-groups:\n  - {name: G, type: select, proxies: [DIRECT]}\n  - {name: PROXY, type: fallback, proxies: [G], empty-fallback: G}\nrules:\n  - MATCH,PROXY\n", "subscription-defined group"},
		{"unknown", "proxy-groups:\n  - {name: PROXY, type: fallback, proxies: [DIRECT], empty-fallback: NOPE}\nrules:\n  - MATCH,PROXY\n", "unknown proxy name"},
		{"global group", "proxy-groups:\n  - {name: PROXY, type: fallback, proxies: [DIRECT], empty-fallback: GLOBAL}\nrules:\n  - MATCH,PROXY\n", "local template group"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, tc.doc))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("valid empty-fallback rejected: %v", err)
				}
				if len(p.groups) == 0 {
					t.Fatal("expected group output")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}

	// A local template proxy is accepted by the empty-fallback validator.
	// (Y5 separately rejects any active policy when the template has a local
	// top-level proxies section, so this cannot be exercised end-to-end.)
	localEnv := mustEnv(t, shapeABase+`
proxies:
  - {name: LOCAL-ONE, type: vless, server: 127.0.0.1, port: 443}
`)
	helperPolicy := &policy{sub: mustParseSub(t, "rules:\n  - MATCH,DIRECT\n")}
	if err := newExtractor(localEnv).validateEmptyFallback(helperPolicy, "PROXY", "LOCAL-ONE"); err != nil {
		t.Fatalf("local template proxy must be a valid empty-fallback: %v", err)
	}
}

// One bad empty-fallback policy must not drop another subscription's policy.
func TestEmptyFallbackRejectionIsPerPolicy(t *testing.T) {
	env := mustEnv(t, shapeABase)
	bad := "proxies:\n  - {name: A, type: vless}\nproxy-groups:\n  - {name: PROXY, type: fallback, proxies: [A], empty-fallback: A}\nrules:\n  - MATCH,PROXY\n"
	good := "rules:\n  - MATCH,DIRECT\n"
	frag := fragmentForDocs(t, env, map[string]string{"SUB1": bad, "SUB2": good})
	if fragActive(frag, "SUB1") {
		t.Fatalf("bad empty-fallback policy must be rejected: %v", frag.active)
	}
	if !fragActive(frag, "SUB2") {
		t.Fatalf("good policy must stay active: %v", frag.active)
	}
	if strings.Contains(frag.groups, `"SUB1`) {
		t.Fatalf("rejected policy must not emit groups:\n%s", frag.groups)
	}
}

// X3: include-all truthiness mirrors Mihomo's weak bool decoder (bool and
// integers only; strings are not decodable).
func TestIncludeAllWeakTruthiness(t *testing.T) {
	env := mustEnv(t, shapeABase)
	for _, tc := range []struct {
		name string
		doc  string
		err  string
	}{
		{"int true", "proxy-groups:\n  - {name: PROXY, type: select, proxies: [DIRECT], include-all-proxies: 1}\nrules:\n  - MATCH,PROXY\n", "cannot be reproduced"},
		{"int false", "proxy-groups:\n  - {name: PROXY, type: select, proxies: [DIRECT], include-all-proxies: 0}\nrules:\n  - MATCH,PROXY\n", ""},
		{"null false", "proxy-groups:\n  - {name: PROXY, type: select, proxies: [DIRECT], include-all-proxies: null}\nrules:\n  - MATCH,PROXY\n", ""},
		{"string true", "proxy-groups:\n  - {name: PROXY, type: select, proxies: [DIRECT], include-all-proxies: \"true\"}\nrules:\n  - MATCH,PROXY\n", "unsupported value type"},
		{"providers int true", "proxy-groups:\n  - {name: PROXY, type: select, proxies: [DIRECT], include-all-providers: 2}\nrules:\n  - MATCH,PROXY\n", "cannot be reproduced"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, tc.doc))
			if tc.err == "" {
				if err != nil {
					t.Fatalf("accepted case failed: %v", err)
				}
				if len(p.groups) != 1 || strings.Contains(p.groups[0], "use:") {
					t.Fatalf("accepted include-all must not expand providers:\n%s", strings.Join(p.groups, "\n---\n"))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("want error containing %q, got %v", tc.err, err)
			}
		})
	}
}

// X4: unambiguous provider filenames. safeName collisions ("SUB_1" vs
// "SUB 1") and prefix names ("SUB1" vs "SUB1-2") must coexist.
func TestRetentionFilenamesAreUnambiguous(t *testing.T) {
	env := mustEnv(t, shapeABase)
	state := t.TempDir()
	good := "rules:\n  - MATCH,DIRECT\n"
	pvUnderscore := httpProvider{name: "SUB_1", url: "https://u.example/a"}
	pvSpace := httpProvider{name: "SUB 1", url: "https://u.example/b"}
	for _, pv := range []httpProvider{pvUnderscore, pvSpace} {
		_, plan := buildFragment(env, []httpProvider{pv}, map[string][]byte{pv.name: []byte(good)}, state)
		if err := plan.commit(); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := retainedLastGood(state, "SUB_1", pvUnderscore.url); !ok {
		t.Fatal("SUB_1 retention missing")
	}
	if _, ok := retainedLastGood(state, "SUB 1", pvSpace.url); !ok {
		t.Fatal("SUB 1 retention missing after safeName collision")
	}

	pvPlain := httpProvider{name: "SUB1", url: "https://u.example/c"}
	pvPrefix := httpProvider{name: "SUB1-2", url: "https://u.example/d"}
	for _, pv := range []httpProvider{pvPlain, pvPrefix} {
		_, plan := buildFragment(env, []httpProvider{pv}, map[string][]byte{pv.name: []byte(good)}, state)
		if err := plan.commit(); err != nil {
			t.Fatal(err)
		}
	}
	if err := purgeLastGood(state, "SUB1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := retainedLastGood(state, "SUB1", pvPlain.url); ok {
		t.Fatal("SUB1 retention must be purged")
	}
	if _, ok := retainedLastGood(state, "SUB1-2", pvPrefix.url); !ok {
		t.Fatal("SUB1 purge must not touch SUB1-2")
	}

	// URL change purges only that provider's variants, not others.
	pvB := httpProvider{name: "SUB1", url: "https://u.example/e"}
	bad := "proxies:\n  - {name: Finland, type: vless}\nrules:\n  - DOMAIN,x.test,NOSUCH\n"
	buildFragment(env, []httpProvider{pvB}, map[string][]byte{"SUB1": []byte(bad)}, state)
	if _, ok := retainedLastGood(state, "SUB1", pvPlain.url); ok {
		t.Fatal("stale SUB1 URL variant must be purged")
	}
	if _, ok := retainedLastGood(state, "SUB1-2", pvPrefix.url); !ok {
		t.Fatal("SUB1-2 retention must survive a SUB1 URL change")
	}
}

// X5: exact server targets are unsafe when the provider rewrites names or
// filters the exposed proxies; health-check-only providers remain valid.
func TestServerTargetsRejectedWithProviderModifiers(t *testing.T) {
	doc := "proxies:\n  - {name: Finland, type: vless}\nrules:\n  - DOMAIN,x.test,Finland\n"
	inject := func(extra string) *envInfo {
		return mustEnv(t, strings.Replace(shapeABase,
			`url: "https://panel.example.com/sub1"`,
			`url: "https://panel.example.com/sub1"`+"\n"+extra, 1))
	}
	env := inject("    override:\n      additional-prefix: \"P-\"")
	if _, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc)); err == nil ||
		!strings.Contains(err.Error(), "name modifiers/filtering") {
		t.Fatalf("additional-prefix must reject server targets, got %v", err)
	}
	env = inject("    filter: \"Finland\"")
	if _, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc)); err == nil ||
		!strings.Contains(err.Error(), "name modifiers/filtering") {
		t.Fatalf("filter must reject server targets, got %v", err)
	}
	env = inject("    override:\n      override-expr:\n        - '.name = \"P-\" + .name'")
	if _, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc)); err == nil ||
		!strings.Contains(err.Error(), "name modifiers/filtering") {
		t.Fatalf("override-expr must reject server targets, got %v", err)
	}
	env = inject("    override:\n      proxy-name:\n        - pattern: \"^Finland$\"\n          target: P-Finland")
	if _, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc)); err == nil ||
		!strings.Contains(err.Error(), "name modifiers/filtering") {
		t.Fatalf("proxy-name must reject server targets, got %v", err)
	}
	env = inject("    include-type: \"direct\"")
	if _, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc)); err != nil {
		t.Fatalf("provider-level include-type is inert and must not reject: %v", err)
	}
	env = inject("    health-check:\n      enable: true\n      url: https://hc.example/x")
	if _, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc)); err != nil {
		t.Fatalf("health-check-only provider must keep working: %v", err)
	}
	env = mustEnv(t, shapeABase)
	if _, err := newExtractor(env).buildPolicy("SUB1", mustParseSub(t, doc)); err != nil {
		t.Fatalf("plain provider must keep working: %v", err)
	}
}

// X2: a present-but-unparseable fresh cache cannot validate retained server
// identities, so it drops the policy; an absent cache still uses retention.
func TestPresentUnparseableCacheDropsRetained(t *testing.T) {
	env := mustEnv(t, shapeABase)
	providers := providers2()
	state := t.TempDir()
	good := "rules:\n  - DOMAIN,a.test,REJECT\n  - MATCH,DIRECT\n"
	frag1, plan := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(good)}, state)
	if !fragActive(frag1, "SUB1") {
		t.Fatal("fixture must activate")
	}
	plan.commit()

	bad := map[string]cacheEntry{"SUB1": {state: cacheOK, content: []byte("not: [valid")}}
	frag2, _ := buildFragmentState(env, providers, bad, state)
	if fragActive(frag2, "SUB1") {
		t.Fatalf("unparseable present cache must drop retained: %v", frag2.active)
	}
	found := false
	for _, n := range frag2.notes {
		if strings.Contains(n, "fresh cache is unparseable; cannot validate the retained policy; not using it") {
			found = true
		}
	}
	if !found {
		t.Fatalf("distinct unparseable note missing: %v", frag2.notes)
	}
	if _, ok := retainedLastGood(state, "SUB1", testSUB1URL); !ok {
		t.Fatal("retention itself should remain stored for a later usable fetch")
	}

	absent := map[string]cacheEntry{"SUB1": {state: cacheAbsent}}
	frag3, _ := buildFragmentState(env, providers, absent, state)
	if !fragActive(frag3, "SUB1") || frag3.digest() != frag1.digest() {
		t.Fatalf("absent cache must still use retention: %v", frag3.active)
	}
}

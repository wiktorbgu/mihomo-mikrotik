package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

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

func providers2() []httpProvider {
	return []httpProvider{
		{name: "SUB1", url: "https://panel.example.com/sub1"},
		{name: "SUB2", url: "https://provider.example.com/sub2"},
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
	return buildFragment(env, providers2(), caches, "")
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
	// server references live inside the imported group (use: SUB1); a separate
	// pool group appears only when a rule targets a server directly.
	if p.poolNeeded {
		t.Fatal("group-internal server references must not create the pool group")
	}
	// direct rule target naming a subscription server: pool group required
	p2, err := e.buildPolicy("SUB1", mustParseSub(t,
		"proxies:\n  - {name: Finland, type: vless}\nrules:\n  - DOMAIN,allow.test,Finland\n"))
	if err != nil {
		t.Fatalf("buildPolicy(server target): %v", err)
	}
	if !p2.poolNeeded || p2.poolName != "SUB1" {
		t.Fatalf("direct server target must map to the pool group, got pool %q", p2.poolName)
	}
	// no group imports expected there
	if len(p2.groups) != 0 {
		t.Fatalf("unexpected groups:\n%s", strings.Join(p2.groups, "\n---\n"))
	}
	if len(p.groups) != 2 {
		t.Fatalf("expected two imported groups, got:\n%s", strings.Join(p.groups, "\n---\n"))
	}
	if !strings.Contains(p.groups[0], `"SUB1 Auto select"`) || !strings.Contains(p.groups[0], "      - SUB1") {
		t.Fatalf("inner group must be namespaced and provider-backed:\n%s", p.groups[0])
	}
	if !strings.Contains(p.groups[1], `"SUB1 PROXY"`) || !strings.Contains(p.groups[1], `"SUB1 Auto select"`) || !strings.Contains(p.groups[1], "      - \"DIRECT\"") {
		t.Fatalf("outer group must reference inner group and DIRECT:\n%s", p.groups[1])
	}
	if len(p.ruleProviders) != 1 {
		t.Fatalf("expected one imported rule-provider, got %d", len(p.ruleProviders))
	}
	rp := strings.Join(p.ruleProviders[0].lines, "\n")
	if !strings.Contains(rp, `  "SUB1 ads":`) || !strings.Contains(rp, `path: "rules/SUB1/ads.yaml"`) ||
		!strings.Contains(rp, "behavior: domain") || !strings.Contains(rp, `url: "https://example.com/ads.yaml"`) {
		t.Fatalf("imported rule-provider is wrong:\n%s", rp)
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
	a := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(sub1Doc), "SUB2": []byte(sub2Doc)}, "")
	b := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(sub1Doc), "SUB2": []byte(sub2Doc)}, "")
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

	frag1 := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(sub1Doc)}, state)
	if !fragActive(frag1, "SUB1") {
		t.Fatalf("working policy must activate: %v", frag1.active)
	}
	retained, ok := retainedLastGood(state, "SUB1")
	if !ok || !bytes.Equal(retained, []byte(sub1Doc)) {
		t.Fatal("a mapped policy must retain its content for the provider")
	}

	badFresh := "rules:\n  - DOMAIN,x.test,NOSUCH\n"

	// fresh content parses but its policy cannot be mapped -> last good kept
	frag2 := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(badFresh)}, state)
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
	frag3 := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(badFresh)}, "")
	if fragActive(frag3, "SUB1") || frag3.block != emitDefaultBlock() {
		t.Fatalf("without retained state the policy must drop: %v", frag3.active)
	}

	// distinct event: fresh fetch legitimately carries no rules -> the option
	// drops by design even though a last-good policy is retained
	noRules := "proxies:\n  - {name: Finland, type: vless}\n"
	frag4 := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(noRules)}, state)
	if fragActive(frag4, "SUB1") || frag4.block != emitDefaultBlock() {
		t.Fatalf("legitimate rules removal must drop the option despite retention: %v", frag4.active)
	}

	// a parse hiccup also falls back to the retained policy
	frag5 := buildFragment(env, providers, map[string][]byte{"SUB1": []byte("rules: [unclosed\n")}, state)
	if !fragActive(frag5, "SUB1") || frag5.digest() != frag1.digest() {
		t.Fatalf("fresh parse failure must keep the last working policy: %v", frag5.active)
	}

	// failed cycles never touch the retained content
	retained2, ok := retainedLastGood(state, "SUB1")
	if !ok || !bytes.Equal(retained2, []byte(sub1Doc)) {
		t.Fatal("failures must not modify the retained content")
	}

	// a later good fetch refreshes the retention; a following failure then
	// keeps the NEW policy, not the historical one
	good2 := "rules:\n  - DOMAIN,other.test,REJECT\n  - MATCH,DIRECT\n"
	frag6 := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(good2)}, state)
	if !fragActive(frag6, "SUB1") {
		t.Fatalf("fresh good content must activate: %v", frag6.active)
	}
	if retained3, ok := retainedLastGood(state, "SUB1"); !ok || !bytes.Equal(retained3, []byte(good2)) {
		t.Fatal("the refreshed content must be retained")
	}
	frag7 := buildFragment(env, providers, map[string][]byte{"SUB1": []byte(badFresh)}, state)
	if !fragActive(frag7, "SUB1") || frag7.digest() != frag6.digest() {
		t.Fatal("the follow-up failure must keep the refreshed last working policy")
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
	frag1 := buildFragment(envWithAlias, providers2(), map[string][]byte{"SUB1": []byte(goodDoc)}, state)
	if !fragActive(frag1, "SUB1") {
		t.Fatalf("good content must map against the alias env: %v", frag1.active)
	}

	// the template no longer knows ALIASGROUP: the cache (and the retained
	// last-good content, which holds the same doc) both fail there
	env := mustEnv(t, strings.Replace(aliasBase, "proxy-groups:\n  - name: ALIASGROUP\n    type: select\n    proxies: [DIRECT]\n", "", 1))
	frag2 := buildFragment(env, providers2(), map[string][]byte{"SUB1": []byte(goodDoc)}, state)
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

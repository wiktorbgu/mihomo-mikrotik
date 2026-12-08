package main

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

var subIndexRe = regexp.MustCompile(`^SUB(\d+)$`)

const (
	routingGroupName  = "ROUTING"
	localRematchName  = "ROUTING LOCAL"
	localSubRuleKey   = "LOCAL"
	rematchNamePrefix = "ROUTING "
)

// builtinTargets are rule-target adapters that always exist in Mihomo's
// proxies map (config/config.go of the pinned v1.19.33).
var builtinTargets = map[string]bool{
	"DIRECT": true, "REJECT": true, "REJECT-DROP": true,
	"COMPATIBLE": true, "PASS": true, "PASS-RULE": true, "GLOBAL": true,
}

// defaultTemplateRules mirrors the `rules:` block of the container default
// template (also documented in the comment above $SUBPOLICY_BLOCK in
// mihomo-fs/etc/mihomo_preset/template/default_config.yaml). The generation
// test asserts that the template comment and this const stay in sync so that
// Shape A (no subscription rules) preserves today's behavior byte for byte.
var defaultTemplateRules = []string{
	"AND,((NETWORK,udp),(DST-PORT,443)),QUIC UDP 443",
	"IN-NAME,tun-in,SELECTOR",
	"IN-NAME,mixed-in,SELECTOR",
	"MATCH,GLOBAL",
}

// templateGroups are the proxy-group names of the shipped default template;
// fallback name universe when no base config exists.
var templateGroups = []string{"SELECTOR", "AUTO", "FALLBACK", "MANUAL", "LOADBALANCE", "QUIC UDP 443", "GLOBAL"}

// unsupportedRuleTypes reference structures the import cannot provide.
var unsupportedRuleTypes = map[string]bool{
	"SUB-RULE":     true,
	"REMATCH-NAME": true,
}

// allowedImportGroupTypes: relay chains and provider-referencing groups
// cannot be reproduced from a subscription body alone.
var allowedImportGroupTypes = map[string]bool{
	"select": true, "url-test": true, "fallback": true, "load-balance": true,
}

// groupKeptFields are group options copied verbatim into the imported group.
var groupKeptFields = []string{
	"icon", "filter", "exclude-filter", "exclude-type", "include-type",
	"strategy", "tolerance", "lazy", "url", "interval", "timeout",
	"max-failed-times", "expected-status", "disable-udp", "hidden",
	"extra-intervals", "expected", "empty-fallback",
}

// rpKeptFields are rule-provider options copied verbatim into the import.
var rpKeptFields = []string{"format", "interval", "proxy", "size-limit", "header"}

// allowedRuleProviderBehaviors is the closed set Mihomo accepts. A
// subscription-controlled value must never be concatenated into YAML.
var allowedRuleProviderBehaviors = map[string]bool{
	"domain": true, "ipcidr": true, "classical": true,
}

// emptyFallbackBuiltins are top-level adapters (not proxy groups) that
// Mihomo accepts as empty-fallback. GLOBAL is a group and is deliberately
// absent.
var emptyFallbackBuiltins = map[string]bool{
	"COMPATIBLE": true, "DIRECT": true, "REJECT": true, "REJECT-DROP": true,
	"PASS": true, "PASS-RULE": true,
}

// --------------------------------------------------------------------------
// YAML models
// --------------------------------------------------------------------------

type baseConfig struct {
	ProxyProviders map[string]map[string]any `yaml:"proxy-providers"`
	ProxyGroups    []map[string]any          `yaml:"proxy-groups"`
	Proxies        []map[string]any          `yaml:"proxies"`
	RuleProviders  map[string]map[string]any `yaml:"rule-providers"`
}

// httpProvider is a subscription-shaped provider from the generated config.
type httpProvider struct {
	name  string
	url   string
	path  string // explicit cache path override, same semantics as Mihomo
	hcURL string // provider health-check URL (per-provider override included)
}

// envInfo is the name universe imported policies must fit into.
type envInfo struct {
	localNames                   map[string]bool // existing proxy/group names of the config
	localProxyNames              map[string]bool // subset: top-level proxies only (not groups)
	providerNames                map[string]bool
	providerNameModifiers        map[string][]string // provider -> name/filter modifier reasons
	localRuleProviderNames       map[string]bool     // existing rule-provider names of the config
	hasLocalRuleProvidersSection bool                // a rule-providers: key exists even if empty
	hasLocalProxiesSection       bool                // a proxies: key exists even if empty
}

func defaultEnvInfo() *envInfo {
	env := &envInfo{
		localNames:             map[string]bool{},
		localProxyNames:        map[string]bool{},
		providerNames:          map[string]bool{},
		providerNameModifiers:  map[string][]string{},
		localRuleProviderNames: map[string]bool{},
	}
	for _, name := range templateGroups {
		env.localNames[name] = true
	}
	return env
}

// providerModifierReasons lists provider-level settings that can rename or
// filter the exposed proxies before policy mapping sees them. Exact server
// targets cannot be guaranteed through such a provider.
func providerModifierReasons(pv map[string]any) []string {
	var reasons []string
	// Actual proxyProviderSchema fields that filter or rename exposed names.
	// include-type is not a provider-schema field and must not be treated as
	// one (group-level include-type is a different namespace).
	for _, field := range []string{"filter", "exclude-filter", "exclude-type"} {
		if v, ok := pv[field].(string); ok && v != "" {
			reasons = append(reasons, field)
		}
	}
	if ov, ok := pv["override"].(map[string]any); ok {
		for _, field := range []string{"additional-prefix", "additional-suffix"} {
			if v, ok := ov[field].(string); ok && v != "" {
				reasons = append(reasons, "override."+field)
			}
		}
		if v, ok := ov["proxy-name"]; ok && v != nil {
			if list, isList := v.([]any); !isList || len(list) > 0 {
				reasons = append(reasons, "override.proxy-name")
			}
		}
		if v, ok := ov["override-expr"]; ok && v != nil {
			switch t := v.(type) {
			case []any:
				if len(t) > 0 {
					reasons = append(reasons, "override.override-expr")
				}
			case string:
				if t != "" {
					reasons = append(reasons, "override.override-expr")
				}
			default:
				reasons = append(reasons, "override.override-expr")
			}
		}
	}
	sort.Strings(reasons)
	return reasons
}

func loadEnvInfo(buf []byte) (*envInfo, error) {
	var cfg baseConfig
	if err := yaml.Unmarshal(buf, &cfg); err != nil {
		return nil, fmt.Errorf("yaml: %w", err)
	}
	env := defaultEnvInfo()
	for _, p := range cfg.Proxies {
		if name, ok := p["name"].(string); ok && name != "" {
			env.localNames[name] = true
			env.localProxyNames[name] = true
		}
	}
	for _, g := range cfg.ProxyGroups {
		if name, ok := g["name"].(string); ok && name != "" {
			env.localNames[name] = true
		}
	}
	for name, pv := range cfg.ProxyProviders {
		env.providerNames[name] = true
		if reasons := providerModifierReasons(pv); len(reasons) > 0 {
			env.providerNameModifiers[name] = reasons
		}
	}
	for name := range cfg.RuleProviders {
		env.localRuleProviderNames[name] = true
	}
	// An empty `rule-providers:` key still makes a second top-level key a
	// duplicate for strict YAML readers, so track section presence too.
	var raw map[string]any
	if err := yaml.Unmarshal(buf, &raw); err != nil {
		return nil, fmt.Errorf("yaml: %w", err)
	}
	_, env.hasLocalRuleProvidersSection = raw["rule-providers"]
	_, env.hasLocalProxiesSection = raw["proxies"]
	return env, nil
}

// httpProvidersFromBase extracts the HTTP providers (the subscriptions) from
// the generated config. File providers are local sources without policy.
func httpProvidersFromBase(buf []byte) ([]httpProvider, error) {
	var cfg baseConfig
	if err := yaml.Unmarshal(buf, &cfg); err != nil {
		return nil, fmt.Errorf("yaml: %w", err)
	}
	var out []httpProvider
	for name, pv := range cfg.ProxyProviders {
		if typ, _ := pv["type"].(string); typ != "http" {
			continue
		}
		url, _ := pv["url"].(string)
		if url == "" {
			continue
		}
		hp := httpProvider{name: name, url: url}
		if path, ok := pv["path"].(string); ok && path != "" {
			hp.path = path
		}
		if hc, ok := pv["health-check"].(map[string]any); ok {
			if u, ok := hc["url"].(string); ok {
				hp.hcURL = u
			}
		}
		out = append(out, hp)
	}
	sortProviders(out)
	return out, nil
}

// --------------------------------------------------------------------------
// subscription document (the provider cache content)
// --------------------------------------------------------------------------

type subscription struct {
	proxyNames    map[string]bool
	groups        map[string]map[string]any
	ruleProviders map[string]map[string]any
	rules         []string
	hasRules      bool
}

func parseSubscription(buf []byte) (*subscription, error) {
	var doc struct {
		Proxies       []map[string]any          `yaml:"proxies"`
		ProxyGroups   []map[string]any          `yaml:"proxy-groups"`
		Rules         []string                  `yaml:"rules"`
		RuleProviders map[string]map[string]any `yaml:"rule-providers"`
	}
	if err := yaml.Unmarshal(buf, &doc); err != nil {
		return nil, fmt.Errorf("yaml: %w", err)
	}
	s := &subscription{
		proxyNames:    map[string]bool{},
		groups:        map[string]map[string]any{},
		ruleProviders: map[string]map[string]any{},
	}
	for _, p := range doc.Proxies {
		if name, ok := p["name"].(string); ok && name != "" {
			s.proxyNames[name] = true
		}
	}
	for _, g := range doc.ProxyGroups {
		if name, ok := g["name"].(string); ok && name != "" {
			s.groups[name] = g
		}
	}
	for name, rp := range doc.RuleProviders {
		s.ruleProviders[name] = rp
	}
	for _, r := range doc.Rules {
		if strings.TrimSpace(r) != "" {
			s.rules = append(s.rules, strings.TrimSpace(r))
		}
	}
	s.hasRules = len(s.rules) > 0
	return s, nil
}

// ruleTypeOf extracts the rule type token the way Mihomo truncates it.
func ruleTypeOf(line string) string {
	i := strings.Index(line, ",")
	if i < 0 {
		return strings.ToUpper(strings.TrimSpace(line))
	}
	return strings.ToUpper(strings.TrimSpace(line[:i]))
}

// --------------------------------------------------------------------------
// policy extraction
// --------------------------------------------------------------------------

type rpOut struct {
	lines []string // full entry block for rule-providers section
}

type policy struct {
	provider             string
	sub                  *subscription
	resolvedRules        []string
	canonicalKey         string // sub-rule key this policy feeds (own or dedup owner)
	groups               []string
	ruleProviders        []rpOut
	ruleProviderNames    map[string]string // original rule-provider name -> namespaced name
	serverGroups         map[string]string // server -> deterministic filtered group name
	serverRefs           map[string]bool   // subscription server names referenced by this policy
	visitedGroups        map[string]bool
	usedRPPaths          map[string]bool
	hasRuleProviderRules bool
}

// extractor maps imported names into the existing config namespace.
// Proxy-group names and rule-provider names are separate YAML namespaces in
// Mihomo: a proxy-group and a rule-provider may share a name, while duplicate
// names inside either class are rejected. Local proxy/group names belong to
// the proxy-group class; local rule-provider names belong to the
// rule-provider class.
type extractor struct {
	env                    *envInfo
	takenGroupNames        map[string]bool
	takenRuleProviderNames map[string]bool
}

func newExtractor(env *envInfo) *extractor {
	groups := map[string]bool{
		routingGroupName: true,
		localRematchName: true,
		localSubRuleKey:  true,
	}
	for name := range env.localNames {
		groups[name] = true
	}
	rps := map[string]bool{}
	for name := range env.localRuleProviderNames {
		rps[name] = true
	}
	return &extractor{
		env:                    env,
		takenGroupNames:        groups,
		takenRuleProviderNames: rps,
	}
}

func (e *extractor) takeGroupName(name string) error {
	if e.takenGroupNames[name] {
		return fmt.Errorf("name %q already in use", name)
	}
	e.takenGroupNames[name] = true
	return nil
}

func (e *extractor) takeRuleProviderName(name string) error {
	if e.takenRuleProviderNames[name] {
		return fmt.Errorf("rule-provider name %q already in use", name)
	}
	e.takenRuleProviderNames[name] = true
	return nil
}

// subsetFilter builds the whole-name alternation that preserves one
// subscription group's exact server subset through its provider.
// regexp.QuoteMeta keeps every name literal; the order is the authored order
// of the first occurrence, so the generated filter is deterministic. Names
// are matched as of the current subscription content: the same lifetime the
// source group itself has (a later refresh re-renders the filter).
func subsetFilter(names []string) (string, error) {
	if len(names) == 0 {
		return "", fmt.Errorf("empty server subset cannot be expressed as a provider filter")
	}
	quoted := make([]string, 0, len(names))
	for _, name := range names {
		if strings.ContainsRune(name, '`') {
			// Mihomo splits the filter field on backticks into separate
			// expressions, so a name containing one cannot be matched as a
			// literal whole name.
			return "", fmt.Errorf("server name %q contains a backtick and cannot be expressed as a provider filter", name)
		}
		quoted = append(quoted, regexp.QuoteMeta(name))
	}
	// \z (not $) is required: regexp2's $ also matches before a trailing
	// newline, which would let a "Name\n" proxy be included by "Name".
	return "^(?:" + strings.Join(quoted, "|") + ")\\z", nil
}

// providerFilterFields are group options that would further narrow the
// provider-backed subset. They are inert in a subscription group without
// `use` (provider groups are rejected), so a synthesized exact subset filter
// takes their place instead of duplicating/overriding it.
func providerFilterField(field string) bool {
	switch field {
	case "filter", "exclude-filter", "exclude-type", "include-type":
		return true
	}
	return false
}

// serverGroup returns the deterministic filtered provider group for one
// subscription server, creating it on first use. The group name is namespaced
// (provider + server) and gets a numeric suffix when that name is already
// taken, so a local template name can never be silently bound to. One group
// is shared by every rule and rule-provider in this policy that targets the
// same server.
func (e *extractor) serverGroup(p *policy, server string) (string, error) {
	if p.serverGroups == nil {
		p.serverGroups = map[string]string{}
	}
	if name, ok := p.serverGroups[server]; ok {
		return name, nil
	}
	base := p.provider + " " + server
	name := base
	for i := 2; e.takenGroupNames[name]; i++ {
		name = fmt.Sprintf("%s %d", base, i)
	}
	if err := e.takeGroupName(name); err != nil {
		return "", err
	}
	filter, err := subsetFilter([]string{server})
	if err != nil {
		return "", fmt.Errorf("server %q of subscription %s: %w", server, p.provider, err)
	}
	entry := []string{
		"  - name: " + yamlString(name),
		"    type: select",
		"    use:",
		"      - " + p.provider,
		"    filter: " + yamlString(filter),
	}
	p.groups = append(p.groups, strings.Join(entry, "\n"))
	p.serverGroups[server] = name
	return name, nil
}

// localCollisionKind reports how the subscription defines a name that also
// exists in the local config ("" when it does not): a subscription group or a
// subscription server/proxy. Both would otherwise bind silently to the local
// name through env.localNames precedence.
func (p *policy) localCollisionKind(name string) string {
	if _, ok := p.sub.groups[name]; ok {
		return "group"
	}
	if p.sub.proxyNames[name] {
		return "server"
	}
	return ""
}

func localNameCollision(kind, name, provider string) error {
	return fmt.Errorf("name collision with local template group: subscription %s defines %s %q, which also exists in the local config", provider, kind, name)
}

// weakBool mirrors common/structure's WeaklyTypedInput bool decoder: bool,
// signed integers and unsigned integers are accepted (non-zero = true);
// strings and floats are not.
func weakBool(v any) (value bool, ok bool) {
	switch t := v.(type) {
	case nil:
		return false, true // weak decoder leaves the destination's false zero value
	case bool:
		return t, true
	case int:
		return t != 0, true
	case int8:
		return t != 0, true
	case int16:
		return t != 0, true
	case int32:
		return t != 0, true
	case int64:
		return t != 0, true
	case uint:
		return t != 0, true
	case uint8:
		return t != 0, true
	case uint16:
		return t != 0, true
	case uint32:
		return t != 0, true
	case uint64:
		return t != 0, true
	default:
		return false, false
	}
}

// validateEmptyFallback rejects values Mihomo cannot use: subscription
// servers are exposed only as filtered groups, local groups are groups, and
// unknown names do not exist. Only top-level builtin proxies and local
// template proxies are valid.
func (e *extractor) validateEmptyFallback(p *policy, group, value string) error {
	if value == "" {
		return nil // Mihomo defaults to COMPATIBLE
	}
	if kind := p.localCollisionKind(value); kind != "" {
		return fmt.Errorf("group %q empty-fallback %q: subscription-defined %s targets are exposed only as groups and cannot be used", group, value, kind)
	}
	if emptyFallbackBuiltins[value] {
		return nil
	}
	if value == "GLOBAL" || (e.env.localNames[value] && !e.env.localProxyNames[value]) {
		return fmt.Errorf("group %q empty-fallback %q: local template group is a proxy group and cannot be used", group, value)
	}
	if e.env.localProxyNames[value] {
		return nil
	}
	return fmt.Errorf("group %q empty-fallback %q: unknown proxy name", group, value)
}

// mapTarget resolves an imported rule target against the config namespaces.
func (e *extractor) mapTarget(p *policy, target string) (string, error) {
	t := strings.TrimSpace(target)
	if t == "" {
		return "", fmt.Errorf("empty target")
	}
	if builtinTargets[t] {
		return t, nil
	}
	if e.env.localNames[t] {
		if kind := p.localCollisionKind(t); kind != "" {
			// The name exists in both namespaces. Binding to the local name
			// would silently change the subscription's routing intent, so the
			// policy is rejected instead.
			return "", localNameCollision(kind, t, p.provider)
		}
		// local template group (SELECTOR/AUTO/...) or locally defined proxy
		return t, nil
	}
	if _, ok := p.sub.groups[t]; ok {
		if err := e.importGroup(p, t); err != nil {
			return "", err
		}
		return p.provider + " " + t, nil
	}
	if p.sub.proxyNames[t] {
		// a rule routes directly at one server of this subscription: target a
		// deterministic filtered group holding exactly that server instead of
		// widening the rule to the whole subscription pool.
		p.serverRefs[t] = true
		return e.serverGroup(p, t)
	}
	return "", fmt.Errorf("target %q is neither builtin, nor local, nor part of subscription %s", t, p.provider)
}

// ruleTargetRemap locates and rewrites the target slot of a rule line with
// the same splitting rules as rules/common.ParseRulePayload of Mihomo
// v1.19.33, preserving type, payload, params and their order.
func ruleTargetRemap(line string, remap func(string) (string, error)) (string, error) {
	items := strings.Split(strings.TrimSpace(line), ",")
	for i := range items {
		items[i] = strings.TrimSpace(items[i])
	}
	if len(items) == 0 || items[0] == "" {
		return "", fmt.Errorf("empty rule")
	}
	tp := strings.ToUpper(items[0])
	var idx int
	switch tp {
	case "MATCH":
		if len(items) < 2 {
			return "", fmt.Errorf("MATCH rule needs a target")
		}
		idx = 1 // extra trailing items are kept verbatim, same as Mihomo
	case "NOT", "OR", "AND", "SUB-RULE", "DOMAIN-REGEX", "PROCESS-NAME-REGEX", "PROCESS-PATH-REGEX":
		idx = len(items) - 1 // target is the last element (no params)
	default:
		if len(items) < 3 {
			return "", fmt.Errorf("rule needs type,payload,target")
		}
		if items[1] == "" {
			return "", fmt.Errorf("missing payload for %s rule", tp)
		}
		idx = 2
	}
	mapped, err := remap(items[idx])
	if err != nil {
		return "", err
	}
	items[idx] = mapped
	return strings.Join(items, ","), nil
}

// remapRule maps one imported rule line into the generated namespace.
func (e *extractor) remapRule(p *policy, line string) (string, error) {
	tp := ruleTypeOf(line)
	if unsupportedRuleTypes[tp] {
		return "", fmt.Errorf("rule type %s is not supported in imported policies", tp)
	}
	if tp == "RULE-SET" {
		items := strings.Split(strings.TrimSpace(line), ",")
		for i := range items {
			items[i] = strings.TrimSpace(items[i])
		}
		if len(items) < 3 {
			return "", fmt.Errorf("RULE-SET rule needs name and target")
		}
		ns, err := e.importRuleProvider(p, items[1])
		if err != nil {
			return "", err
		}
		items[1] = ns
		line = strings.Join(items, ",")
		p.hasRuleProviderRules = true
	}
	return ruleTargetRemap(line, func(target string) (string, error) {
		return e.mapTarget(p, target)
	})
}

// importGroup closes the dependency graph of a subscription proxy-group and
// appends its namespaced emission entry.
func (e *extractor) importGroup(p *policy, origName string) error {
	if p.visitedGroups[origName] {
		return nil
	}
	def, ok := p.sub.groups[origName]
	if !ok {
		return fmt.Errorf("group %q not found in subscription %s", origName, p.provider)
	}
	ns := p.provider + " " + origName
	typ, _ := def["type"].(string)
	if !allowedImportGroupTypes[typ] {
		return fmt.Errorf("group %q has unsupported type %q", origName, typ)
	}
	if _, ok := def["use"]; ok {
		return fmt.Errorf("group %q references proxy-providers (use); imported policies cannot deliver provider files", origName)
	}
	for _, field := range []string{"include-all", "include-all-proxies", "include-all-providers"} {
		if v, ok := def[field]; ok {
			b, decodable := weakBool(v)
			if !decodable {
				return fmt.Errorf("group %q %s has unsupported value type %T (Mihomo weak decoder accepts only bool/integer)", origName, field, v)
			}
			if b {
				return fmt.Errorf("group %q uses %s, which cannot be reproduced from the subscription alone", origName, field)
			}
		}
	}
	p.visitedGroups[origName] = true
	if err := e.takeGroupName(ns); err != nil {
		return err
	}

	rawProxies, _ := def["proxies"].([]any)
	kept := []string{}
	hasServerRefs := false
	for _, raw := range rawProxies {
		item := fmt.Sprintf("%v", raw)
		switch {
		case item == "" || item == "<nil>":
			continue
		case builtinTargets[item]:
			kept = append(kept, item)
		case e.env.localNames[item]:
			if kind := p.localCollisionKind(item); kind != "" {
				return fmt.Errorf("group %q: %w", origName, localNameCollision(kind, item, p.provider))
			}
			kept = append(kept, item)
		default:
			if _, ok := p.sub.groups[item]; ok {
				if err := e.importGroup(p, item); err != nil {
					return err
				}
				kept = append(kept, p.provider+" "+item)
				continue
			}
			if p.sub.proxyNames[item] {
				// Preserve the authored position: the server is represented by
				// its own filtered provider group, listed inline in proxies.
				p.serverRefs[item] = true
				name, err := e.serverGroup(p, item)
				if err != nil {
					return fmt.Errorf("group %q: %w", origName, err)
				}
				kept = append(kept, name)
				hasServerRefs = true
				continue
			}
			return fmt.Errorf("group %q references unknown name %q", origName, item)
		}
	}
	if len(kept) == 0 {
		return fmt.Errorf("group %q has no proxies", origName)
	}

	lines := []string{"  - name: " + yamlString(ns), "    type: " + typ, "    proxies:"}
	for _, name := range kept {
		lines = append(lines, "      - "+yamlString(name))
	}
	for _, field := range groupKeptFields {
		if hasServerRefs && providerFilterField(field) {
			continue // server refs are filtered groups; no group-level provider filter
		}
		if v, ok := def[field]; ok && v != nil {
			if field == "empty-fallback" {
				value, isString := v.(string)
				if !isString {
					return fmt.Errorf("group %q empty-fallback must be a string", origName)
				}
				if err := e.validateEmptyFallback(p, origName, value); err != nil {
					return err
				}
			}
			lines = append(lines, yamlFieldLines(4, field, v)...)
		}
	}
	p.groups = append(p.groups, strings.Join(lines, "\n"))
	return nil
}

// importRuleProvider namespaces an imported rule-provider and gives its
// cache file an explicit path inside the container so imported fetches can
// never clobber local files or other subscriptions.
func (e *extractor) importRuleProvider(p *policy, name string) (string, error) {
	if p.ruleProviderNames == nil {
		p.ruleProviderNames = map[string]string{}
	}
	if ns, ok := p.ruleProviderNames[name]; ok {
		return ns, nil // already imported by an earlier rule; emit the entry once
	}
	def, ok := p.sub.ruleProviders[name]
	if !ok {
		return "", fmt.Errorf("rule-provider %q not found in subscription %s", name, p.provider)
	}
	ns := p.provider + " " + name
	if err := e.takeRuleProviderName(ns); err != nil {
		return "", err
	}

	typ, _ := def["type"].(string)
	if typ == "" {
		if url, _ := def["url"].(string); url != "" {
			typ = "http"
		} else {
			typ = "file"
		}
	}
	if typ != "http" {
		return "", fmt.Errorf("rule-provider %q is %q-typed; only http rule-providers can be imported", name, typ)
	}
	behavior, _ := def["behavior"].(string)
	if behavior == "" {
		return "", fmt.Errorf("rule-provider %q misses behavior", name)
	}
	if !allowedRuleProviderBehaviors[behavior] {
		return "", fmt.Errorf("rule-provider %q has unsupported behavior %q (allowed: domain, ipcidr, classical)", name, behavior)
	}
	url, _ := def["url"].(string)
	if url == "" {
		return "", fmt.Errorf("rule-provider %q misses url", name)
	}

	declared, _ := def["path"].(string)
	base := ""
	if declared != "" {
		if i := strings.LastIndexAny(declared, `/\`); i >= 0 {
			declared = declared[i+1:]
		}
		declared = safeName(declared)
		if declared != "" && declared != "." && declared != ".." {
			base = declared
		}
	}
	if base == "" {
		base = safeName(name) + ".yaml"
	}
	if p.usedRPPaths[base] {
		base = safeName(name) + "-" + shortHash(url) + ".yaml"
	}
	p.usedRPPaths[base] = true
	full := "rules/" + safeName(p.provider) + "/" + base

	entry := []string{
		"  " + yamlString(ns) + ":",
		"    type: " + typ,
		"    behavior: " + yamlString(behavior),
	}
	for _, field := range rpKeptFields {
		v, ok := def[field]
		if !ok || v == nil {
			continue
		}
		// Optional string fields authored as empty are equivalent to absent
		// (notably proxy: ""); false and 0 stay explicitly rendered.
		if s, isString := v.(string); isString && s == "" {
			continue
		}
		if field == "proxy" {
			// The value names a target in the subscription namespace, so it
			// must go through the same mapping as rule targets.
			proxy, ok := v.(string)
			if !ok {
				return "", fmt.Errorf("rule-provider %q proxy must be a string", name)
			}
			mapped, err := e.mapTarget(p, proxy)
			if err != nil {
				return "", fmt.Errorf("rule-provider %q proxy: %w", name, err)
			}
			entry = append(entry, yamlFieldLines(4, field, mapped)...)
			continue
		}
		entry = append(entry, yamlFieldLines(4, field, v)...)
	}
	entry = append(entry, "    url: "+yamlString(url), "    path: "+yamlString(full))
	p.ruleProviders = append(p.ruleProviders, rpOut{lines: entry})
	p.ruleProviderNames[name] = ns
	return ns, nil
}

// buildPolicy maps a whole subscription policy. It fails when any imported
// element cannot be represented in the generated config; the caller then
// keeps the last working policy for that subscription.
func (e *extractor) buildPolicy(provider string, sub *subscription) (*policy, error) {
	p := &policy{
		provider:          provider,
		sub:               sub,
		ruleProviderNames: map[string]string{},
		serverGroups:      map[string]string{},
		serverRefs:        map[string]bool{},
		visitedGroups:     map[string]bool{},
		usedRPPaths:       map[string]bool{},
	}
	var hasMatch bool
	for _, line := range sub.rules {
		mapped, err := e.remapRule(p, line)
		if err != nil {
			return nil, fmt.Errorf("rule %q: %w", line, err)
		}
		if ruleTypeOf(mapped) == "MATCH" {
			hasMatch = true
		}
		p.resolvedRules = append(p.resolvedRules, mapped)
	}
	if !hasMatch {
		// explicit nonrecursive local path: traffic unmatched by imported
		// rules follows the template default route (GLOBAL) instead of
		// falling back into the DISPATCH loop (which would recurse).
		p.resolvedRules = append(p.resolvedRules, "MATCH,GLOBAL")
	}
	if e.env.hasLocalProxiesSection {
		return nil, fmt.Errorf("template defines a local proxies section; the dispatcher proxies cannot be composed (duplicate top-level key)")
	}
	if len(p.serverRefs) > 0 {
		if reasons := e.env.providerNameModifiers[provider]; len(reasons) > 0 {
			return nil, fmt.Errorf("provider %s applies name modifiers/filtering (%s); exact server targets cannot be guaranteed", provider, strings.Join(reasons, ", "))
		}
	}
	if len(p.ruleProviders) > 0 &&
		(len(e.env.localRuleProviderNames) > 0 || e.env.hasLocalRuleProvidersSection) {
		// The generated fragments carry their own top-level `rule-providers:`
		// section. With a local section already present in Shape A, emitting
		// it would produce a duplicate key that strict YAML readers reject.
		return nil, fmt.Errorf("subscription %s imports rule-providers, but the template already defines a local rule-providers section; refusing to emit a duplicate top-level key", provider)
	}
	if p.canonicalKey == "" {
		p.canonicalKey = provider
	}
	return p, nil
}

func readCache(content []byte) (*subscription, error) {
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("cache file is empty")
	}
	return parseSubscription(trimmed)
}

// providerCachePath mirrors constant/path.go GetPathByHash("proxies", url):
// an http proxy-provider without an explicit path caches its fetched body at
// <homedir>/proxies/<md5(hex-of-url)>. The add_provider block of the
// entrypoint never emits a path for proxy-providers, so this always applies
// here. The file is owned and written by Mihomo's own fetch — read-only
// reuse, no second download, and it is written only after a successful proxy
// parse.
func providerCachePath(workdir string, provider httpProvider) string {
	if provider.path != "" {
		// An explicitly configured path resolves against the Mihomo home
		// dir the same way Mihomo resolves it (relative provider paths are
		// joined with the home dir, absolute ones stay); never against this
		// helper's CWD.
		if filepath.IsAbs(provider.path) {
			return provider.path
		}
		return filepath.Join(workdir, provider.path)
	}
	sum := md5.Sum([]byte(provider.url))
	return filepath.Join(workdir, "proxies", hex.EncodeToString(sum[:]))
}

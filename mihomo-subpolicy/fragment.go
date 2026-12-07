package main

import (
	"bytes"
	"sort"
	"strings"
)

// fragment holds both template placeholder contents.
type fragment struct {
	block  string // $SUBPOLICY_BLOCK (always non-empty)
	groups string // $SUBPOLICY_GROUPS ("" when no policy is active)
	notes  []string
	active []string // canonical sub-rule keys currently actuated
}

// digest identifies the policy content of a fragment (change detector).
func (f fragment) digest() string {
	return shortHash(f.block + "\x00" + f.groups)
}

// buildFragment renders both placeholders for the current cache state.
// Without any active policy the block stays the exact template rules block
// (Shape A parity with the previous container behavior).
func buildFragment(env *envInfo, providers []httpProvider, caches map[string][]byte) fragment {
	var fb fragment
	policies, notes := extractPolicies(env, providers, caches)
	fb.notes = notes

	if len(policies) == 0 {
		fb.block = emitDefaultBlock()
		return fb
	}

	// deduplicate identical resolved policies (same panel on two subs):
	// the duplicates keep their own ROUTING options but share one sub-rule
	// set and one set of imported groups.
	digests := map[string]string{}
	var canonical []*policy
	for _, p := range policies {
		digest := shortHash(strings.Join(p.resolvedRules, "\x00"))
		if key, ok := digests[digest]; ok {
			p.canonicalKey = key
			notes = append(notes, "policy of "+p.provider+" is identical to "+key+"; deduplicated")
			continue
		}
		digests[digest] = p.provider
		p.canonicalKey = p.provider
		canonical = append(canonical, p)
	}
	all := policies
	policies = canonical

	fb.block = emitPolicyBlock(all, canonical)
	fb.groups = emitGroups(all)
	for _, p := range canonical {
		fb.active = append(fb.active, p.canonicalKey)
	}
	return fb
}

// extractPolicies parses every provider cache and maps its policy. A provider
// whose fresh fetch carries no rules contributes nothing (and its routing
// option disappears on the next regeneration).
func extractPolicies(env *envInfo, providers []httpProvider, caches map[string][]byte) ([]*policy, []string) {
	var policies []*policy
	var notes []string
	for _, pv := range providers {
		content, ok := caches[pv.name]
		if !ok || len(bytes.TrimSpace(content)) == 0 {
			notes = append(notes, "no fetched cache for provider "+pv.name+" yet")
			continue
		}
		sub, err := readCache(content)
		if err != nil {
			notes = append(notes, fmtProviderError(pv.name, err))
			continue
		}
		if !sub.hasRules {
			notes = append(notes, "provider "+pv.name+" carries no rules")
			continue
		}
		e := newExtractor(env)
		p, err := e.buildPolicy(pv.name, sub)
		if err != nil {
			notes = append(notes, "provider "+pv.name+" policy rejected: "+err.Error())
			continue
		}
		policies = append(policies, p)
	}
	return policies, notes
}

func fmtProviderError(name string, err error) string {
	return "provider " + name + ": " + err.Error()
}

// emitDefaultBlock is the byte-exact replacement of the template rules block
// (see defaultTemplateRules and the template comment).
func emitDefaultBlock() string {
	var b strings.Builder
	b.WriteString("rules:")
	for _, r := range defaultTemplateRules {
		b.WriteString("\n  - ")
		b.WriteString(r)
	}
	return b.String()
}

// emitPolicyBlock renders Shape B for the $SUBPOLICY_BLOCK placeholder:
// rematch outbounds, imported rule-providers, sub-rules and the
// dispatcher-only top-level rules. All policies get rematch outbounds; only
// canonical ones (post-dedup) get their rule set emitted.
func emitPolicyBlock(all, canonical []*policy) string {
	var b strings.Builder

	b.WriteString("proxies:")
	for _, p := range all {
		b.WriteString("\n  - name: " + yamlString(rematchNamePrefix+p.provider))
		b.WriteString("\n    type: rematch")
		b.WriteString("\n    target-sub-rule: " + yamlString(p.canonicalKey))
	}
	b.WriteString("\n  - name: " + yamlString(localRematchName))
	b.WriteString("\n    type: rematch")
	b.WriteString("\n    target-sub-rule: " + yamlString(localSubRuleKey))

	var haveProviders bool
	for _, p := range canonical {
		if len(p.ruleProviders) > 0 {
			haveProviders = true
		}
	}
	if haveProviders {
		b.WriteString("\n\nrule-providers:")
		for _, p := range canonical {
			for _, rp := range p.ruleProviders {
				b.WriteString("\n" + strings.Join(rp.lines, "\n"))
			}
		}
	}

	b.WriteString("\n\nsub-rules:")
	for _, p := range canonical {
		b.WriteString("\n  " + p.canonicalKey + ":")
		for _, r := range p.resolvedRules {
			b.WriteString("\n    - " + yamlString(r))
		}
	}
	b.WriteString("\n  " + localSubRuleKey + ":")
	for _, r := range defaultTemplateRules {
		b.WriteString("\n    - " + yamlString(r))
	}

	b.WriteString("\n\nrules:\n  - " + yamlString("MATCH,"+routingGroupName))
	return b.String()
}

// emitGroups renders the $SUBPOLICY_GROUPS fragment: the dispatcher group
// (options from all policies) plus pool and imported groups (canonical only),
// sorted by name for determinism.
func emitGroups(all []*policy) string {
	var entries []string
	entries = append(entries, routingGroupEntry(all))

	var pools, imported []string
	for _, p := range all {
		if p.poolNeeded && !p.isDeduped(all) {
			pools = append(pools, strings.Join([]string{
				"  - name: " + yamlString(p.poolName),
				"    type: select",
				"    use:",
				"      - " + p.provider,
			}, "\n"))
		}
	}
	for _, g := range sortedGroupEntries(all) {
		imported = append(imported, g)
	}
	sort.Strings(pools)
	sort.Strings(imported)

	entries = append(entries, pools...)
	entries = append(entries, imported...)
	return strings.Join(entries, "\n")
}

// isDeduped reports whether this policy shares another one's sub-rule set
// (identical resolved rules), so its own artifacts stay suppressed.
func (p *policy) isDeduped(all []*policy) bool {
	for _, other := range all {
		if other == p {
			continue
		}
		if other.canonicalKey == p.canonicalKey {
			return true
		}
	}
	return false
}

func routingGroupEntry(policies []*policy) string {
	var b strings.Builder
	b.WriteString("  - name: " + yamlString(routingGroupName))
	b.WriteString("\n    type: select")
	b.WriteString("\n    proxies:")
	for _, p := range policies {
		b.WriteString("\n      - " + yamlString(rematchNamePrefix+p.provider))
	}
	b.WriteString("\n      - " + yamlString(localRematchName))
	return b.String()
}

func sortedGroupEntries(canonical []*policy) []string {
	var entries []string
	for _, p := range canonical {
		entries = append(entries, p.groups...)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return groupEntryName(entries[i]) < groupEntryName(entries[j])
	})
	return entries
}

func groupEntryName(entry string) string {
	// first line is `  - name: "<namespace> <name>"`
	line := strings.TrimPrefix(entry, "  - name: ")
	line = strings.TrimSpace(line)
	if len(line) >= 2 && line[0] == '"' && line[len(line)-1] == '"' {
		return line[1 : len(line)-1]
	}
	return line
}

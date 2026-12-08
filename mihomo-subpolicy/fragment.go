package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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

// retentionPlanFile is the on-disk form of a boot retention plan. It is
// written by `subpolicy build` and consumed by the watcher only after the
// local controller API answers, i.e. after the core is actually running the
// validated config. Bytes are JSON base64, so subscription content may be
// arbitrary YAML.
// Keep the file name in sync with entrypoint.sh (final-validation rejection).
const retentionPlanFile = "retention-plan.json"

// retentionPlan describes the last-good writes and confirmed removals that
// may only be committed after validation and activation evidence. In watch
// mode removals are still purged immediately (previous behavior); build mode
// defers both content and purges to the boot plan.
type retentionPlan struct {
	stateDir string
	content  map[string][]byte
	purge    []string
}

type retentionPlanDisk struct {
	Content map[string][]byte `json:"content,omitempty"`
	Purge   []string          `json:"purge,omitempty"`
}

// empty reports whether the plan would change nothing.
func (plan retentionPlan) empty() bool {
	return len(plan.content) == 0 && len(plan.purge) == 0
}

// save persists the plan without applying it. An empty plan removes any stale
// plan from a previous boot. The write is atomic.
func (plan retentionPlan) save() error {
	if plan.stateDir == "" {
		return nil
	}
	path := filepath.Join(plan.stateDir, retentionPlanFile)
	if plan.empty() {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(plan.stateDir, 0o755); err != nil {
		return err
	}
	buf, err := json.Marshal(retentionPlanDisk{Content: plan.content, Purge: plan.purge})
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// loadRetentionPlan reads a persisted boot plan.
func loadRetentionPlan(stateDir string) (retentionPlan, bool) {
	if stateDir == "" {
		return retentionPlan{}, false
	}
	buf, err := os.ReadFile(filepath.Join(stateDir, retentionPlanFile))
	if err != nil {
		return retentionPlan{}, false
	}
	var disk retentionPlanDisk
	if err := json.Unmarshal(buf, &disk); err != nil {
		logf("cannot parse %s: %v", filepath.Join(stateDir, retentionPlanFile), err)
		return retentionPlan{}, false
	}
	plan := retentionPlan{stateDir: stateDir, content: disk.Content, purge: disk.Purge}
	if plan.content == nil {
		plan.content = map[string][]byte{}
	}
	if plan.empty() {
		return retentionPlan{}, false
	}
	return plan, true
}

// clearRetentionPlan removes a persisted plan without applying it (boot
// failure or final-validation rejection).
func clearRetentionPlan(stateDir string) {
	if stateDir == "" {
		return
	}
	path := filepath.Join(stateDir, retentionPlanFile)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		logf("cannot remove %s: %v", path, err)
	}
}

// commit writes the plan atomically per provider, then applies confirmed
// purges. It is a no-op for a plan without a state dir (tests). The first
// error is returned so callers can keep the plan and retry instead of
// claiming success.
func (plan retentionPlan) commit() error {
	if plan.stateDir == "" {
		return nil
	}
	var firstErr error
	names := make([]string, 0, len(plan.content))
	for name := range plan.content {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := retainLastGood(plan.stateDir, name, plan.content[name]); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("retain %s: %w", name, err)
		}
	}
	purges := append([]string(nil), plan.purge...)
	sort.Strings(purges)
	for _, name := range purges {
		if err := purgeLastGood(plan.stateDir, name); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("purge %s: %w", name, err)
		}
	}
	return firstErr
}

// buildFragment renders both placeholders for the current cache state in
// watch mode: confirmed removals are purged immediately (previous behavior)
// and mapped content is returned in a plan that commits only after
// validation + activation.
func buildFragment(env *envInfo, providers []httpProvider, caches map[string][]byte, stateDir string) (fragment, retentionPlan) {
	return buildFragmentMode(env, providers, caches, stateDir, false)
}

// buildBootFragment is buildFragment for `subpolicy build`: neither content
// nor removals are committed; the plan is persisted for the watcher to apply
// once the controller API proves the booted core is running the validated
// config.
func buildBootFragment(env *envInfo, providers []httpProvider, caches map[string][]byte, stateDir string) (fragment, retentionPlan) {
	return buildFragmentMode(env, providers, caches, stateDir, true)
}

// buildFragmentMode renders both placeholders for the current cache state.
// Without any active policy the block stays the exact template rules block
// (Shape A parity with the previous container behavior).
// stateDir (the $WORKDIR/.subpolicy state directory, "" disables retention)
// holds the last successfully mapped content per provider: fresh content
// that cannot be parsed/mapped falls back to it so a rules-import error
// keeps the subscription's last working policy.
func buildFragmentMode(env *envInfo, providers []httpProvider, caches map[string][]byte, stateDir string, deferPurge bool) (fragment, retentionPlan) {
	var fb fragment
	policies, notes, plan := extractPolicies(env, providers, caches, stateDir, deferPurge)
	fb.notes = notes

	if len(policies) == 0 {
		fb.block = emitDefaultBlock()
		return fb, plan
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
	return fb, plan
}

// mapContent is the full per-provider mapping pipeline: parse one
// subscription document and remap every rule/group/rule-provider into the
// generated namespace. It fails when any element cannot be represented.
func mapContent(env *envInfo, pv httpProvider, content []byte) (*policy, error) {
	sub, err := readCache(content)
	if err != nil {
		return nil, err
	}
	return newExtractor(env).buildPolicy(pv.name, sub)
}

// extractPolicies parses every provider cache and maps its policy. A provider
// whose fresh fetch carries no rules contributes nothing (and its routing
// option disappears on the next regeneration) — that is a legitimate content
// change, kept distinct from failures. Confirmed removal also purges that
// provider's retained content immediately, so a later import error can never
// resurrect a policy the subscription already dropped. Fresh content that
// fails to parse or map falls back to the retained last successfully mapped
// content so the subscription's working policy survives the error; without
// any retained content the provider contributes nothing (as before).
func extractPolicies(env *envInfo, providers []httpProvider, caches map[string][]byte, stateDir string, deferPurge bool) ([]*policy, []string, retentionPlan) {
	var policies []*policy
	var notes []string
	plan := retentionPlan{stateDir: stateDir, content: map[string][]byte{}}
	for _, pv := range providers {
		content, ok := caches[pv.name]
		if !ok || len(bytes.TrimSpace(content)) == 0 {
			notes = append(notes, "no fetched cache for provider "+pv.name+" yet")
			continue
		}
		sub, perr := readCache(content)
		if perr == nil && !sub.hasRules {
			plan.purge = append(plan.purge, pv.name)
			if !deferPurge {
				if err := purgeLastGood(stateDir, pv.name); err != nil {
					notes = append(notes, "cannot purge retained policy of "+pv.name+": "+err.Error())
				}
			}
			notes = append(notes, "provider "+pv.name+" carries no rules")
			continue
		}
		var fail string
		var mapped *policy
		if perr != nil {
			fail = fmtProviderError(pv.name, perr)
		} else if p, berr := newExtractor(env).buildPolicy(pv.name, sub); berr != nil {
			fail = "provider " + pv.name + " policy rejected: " + berr.Error()
		} else {
			mapped = p
		}
		if mapped != nil {
			plan.content[pv.name] = content
			policies = append(policies, mapped)
			continue
		}
		if good, hasGood := retainedLastGood(stateDir, pv.name); hasGood {
			if last, gerr := mapContent(env, pv, good); gerr == nil {
				notes = append(notes, fail+"; kept the last working policy")
				policies = append(policies, last)
				continue
			} else {
				notes = append(notes, fail+"; retained last working policy is also unmappable: "+gerr.Error())
				continue
			}
		}
		notes = append(notes, fail)
	}
	return policies, notes, plan
}

// lastGoodDirName is the subdirectory of the state dir that retains the last
// successfully mapped subscription content per provider.
const lastGoodDirName = "lastgood"

func lastGoodPath(stateDir, provider string) string {
	return filepath.Join(stateDir, lastGoodDirName, safeName(provider)+".yaml")
}

// retainLastGood stores the subscription content whose policy just mapped
// successfully. Callers only invoke it through retentionPlan.commit(), i.e.
// after the composed config was validated and activated. Retention is
// content-level: the regular extract pipeline re-derives the rendered
// fragment from it, so the retained policy always stays consistent with the
// live namespace mapping.
func retainLastGood(stateDir, provider string, content []byte) error {
	if stateDir == "" {
		return nil
	}
	path := lastGoodPath(stateDir, provider)
	if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, content) {
		return nil // unchanged: nothing to store
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("update %s: %w", path, err)
	}
	return nil
}

// purgeLastGood deletes the retained content of one provider. It is called
// when a successful fetch proves the subscription no longer carries rules:
// keeping the old policy around would let a later import error resurrect it.
func purgeLastGood(stateDir, provider string) error {
	if stateDir == "" {
		return nil
	}
	path := lastGoodPath(stateDir, provider)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

// retainedLastGood loads the retained last working content of one provider.
func retainedLastGood(stateDir, provider string) ([]byte, bool) {
	if stateDir == "" {
		return nil, false
	}
	buf, err := os.ReadFile(lastGoodPath(stateDir, provider))
	if err != nil || len(bytes.TrimSpace(buf)) == 0 {
		return nil, false
	}
	return buf, true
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
// (options from all policies) plus imported groups (canonical only), sorted
// by name for determinism. Filtered single-server groups are part of the
// imported group set already.
func emitGroups(all []*policy) string {
	entries := []string{routingGroupEntry(all)}

	var imported []string
	for _, g := range sortedGroupEntries(all) {
		imported = append(imported, g)
	}
	sort.Strings(imported)

	entries = append(entries, imported...)
	return strings.Join(entries, "\n")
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

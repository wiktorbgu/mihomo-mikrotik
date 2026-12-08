package main

import (
	"bytes"
	"encoding/hex"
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

// retentionEntry is one provider's retained content bound to the provider URL
// it was fetched from. A URL change must never restore a foreign policy.
type retentionEntry struct {
	URLHash string `json:"urlHash"`
	Content []byte `json:"content"`
}

// retentionPlan describes the last-good writes and confirmed removals that
// may only be committed after validation and activation evidence. In watch
// mode removals are still purged immediately (previous behavior); build mode
// defers both content and purges to the boot plan.
type retentionPlan struct {
	stateDir string
	content  map[string]retentionEntry
	purge    []string
}

type retentionPlanDisk struct {
	Content map[string]retentionEntry `json:"content,omitempty"`
	Purge   []string                  `json:"purge,omitempty"`
}

func providerURLHash(url string) string {
	return shortHash(url)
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
		plan.content = map[string]retentionEntry{}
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
		entry := plan.content[name]
		if err := retainLastGood(plan.stateDir, name, entry.URLHash, entry.Content); err != nil && firstErr == nil {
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
	return buildFragmentMode(env, providers, okCacheEntries(caches), stateDir, false)
}

func buildFragmentState(env *envInfo, providers []httpProvider, caches map[string]cacheEntry, stateDir string) (fragment, retentionPlan) {
	return buildFragmentMode(env, providers, caches, stateDir, false)
}

// buildBootFragment is buildFragment for `subpolicy build`: neither content
// nor removals are committed; the plan is persisted for the watcher to apply
// once the controller API proves the booted core is running the validated
// config.
func buildBootFragment(env *envInfo, providers []httpProvider, caches map[string]cacheEntry, stateDir string) (fragment, retentionPlan) {
	return buildFragmentMode(env, providers, caches, stateDir, true)
}

func okCacheEntries(caches map[string][]byte) map[string]cacheEntry {
	out := make(map[string]cacheEntry, len(caches))
	for name, content := range caches {
		out[name] = cacheEntry{state: cacheOK, content: content}
	}
	return out
}

// buildFragmentMode renders both placeholders for the current cache state.
// Without any active policy the block stays the exact template rules block
// (Shape A parity with the previous container behavior).
// stateDir (the $WORKDIR/.subpolicy state directory, "" disables retention)
// holds the last successfully mapped content per provider. Absent/empty/
// IO-unreadable caches and parseable-but-unmappable fresh content may fall
// back to it (with server-composition validation); present-but-unparseable
// fresh content does not, because its server identities cannot be checked.
func buildFragmentMode(env *envInfo, providers []httpProvider, caches map[string]cacheEntry, stateDir string, deferPurge bool) (fragment, retentionPlan) {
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

type cacheState int

const (
	cacheAbsent cacheState = iota
	cacheUnreadable
	cacheEmpty
	cacheOK
)

type cacheEntry struct {
	state   cacheState
	content []byte
	err     error
}

func fmtCacheFailure(pv httpProvider, entry cacheEntry) string {
	switch entry.state {
	case cacheAbsent:
		return "no fetched cache for provider " + pv.name + " yet"
	case cacheEmpty:
		return "provider " + pv.name + " cache is empty"
	case cacheUnreadable:
		if entry.err != nil {
			return "provider " + pv.name + " cache is unreadable: " + entry.err.Error()
		}
		return "provider " + pv.name + " cache is unreadable"
	default:
		return "provider " + pv.name + " cache is unusable"
	}
}

// missingServerRefs returns the server names referenced by a retained policy
// that no longer exist in the current subscription content.
func missingServerRefs(p *policy, current *subscription) []string {
	var missing []string
	for name := range p.serverRefs {
		if !current.proxyNames[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	return missing
}

// extractPolicies parses every provider cache and maps its policy. A provider
// whose fresh fetch carries no rules contributes nothing (and its routing
// option disappears on the next regeneration) — that is a legitimate content
// change, kept distinct from failures. A missing/empty/IO-unreadable cache is
// a temporary unavailability with no newer content to compare against and
// uses retained content when present. A present-but-unparseable cache is
// different: server identities cannot be validated, so retained content is
// not activated. Present-and-parseable rules removal purges retention.
func extractPolicies(env *envInfo, providers []httpProvider, caches map[string]cacheEntry, stateDir string, deferPurge bool) ([]*policy, []string, retentionPlan) {
	var policies []*policy
	var notes []string
	plan := retentionPlan{stateDir: stateDir, content: map[string]retentionEntry{}}
	safeCounts := map[string]int{}
	for _, pv := range providers {
		safeCounts[safeName(pv.name)]++
	}
	for _, pv := range providers {
		urlHash := providerURLHash(pv.url)
		purgeLegacyLastGood(stateDir, pv.name, urlHash, safeCounts)
		purgeStaleLastGood(stateDir, pv.name, urlHash)

		entry, ok := caches[pv.name]
		if !ok {
			entry = cacheEntry{state: cacheAbsent}
		}
		var freshSub *subscription
		var fail string
		unparseable := false
		if entry.state == cacheOK {
			sub, perr := readCache(entry.content)
			if perr == nil {
				freshSub = sub
				if !sub.hasRules {
					plan.purge = append(plan.purge, pv.name)
					if !deferPurge {
						if err := purgeLastGood(stateDir, pv.name); err != nil {
							notes = append(notes, "cannot purge retained policy of "+pv.name+": "+err.Error())
						}
					}
					notes = append(notes, "provider "+pv.name+" carries no rules")
					continue
				}
				if p, berr := newExtractor(env).buildPolicy(pv.name, sub); berr != nil {
					fail = "provider " + pv.name + " policy rejected: " + berr.Error()
				} else {
					plan.content[pv.name] = retentionEntry{URLHash: urlHash, Content: entry.content}
					policies = append(policies, p)
					continue
				}
			} else {
				fail = fmtProviderError(pv.name, perr)
				unparseable = true
			}
		} else {
			fail = fmtCacheFailure(pv, entry)
		}

		if good, hasGood := retainedLastGood(stateDir, pv.name, pv.url); hasGood {
			if unparseable {
				notes = append(notes, fail+"; fresh cache is unparseable; cannot validate the retained policy; not using it")
				continue
			}
			last, gerr := mapContent(env, pv, good)
			if gerr != nil {
				notes = append(notes, fail+"; retained last working policy is also unmappable: "+gerr.Error())
				continue
			}
			if freshSub != nil {
				if missing := missingServerRefs(last, freshSub); len(missing) > 0 {
					notes = append(notes, fail+"; retained policy references servers missing from the current provider ("+strings.Join(missing, ", ")+"); not using it")
					continue
				}
			}
			notes = append(notes, fail+"; kept the last working policy")
			policies = append(policies, last)
			continue
		}
		notes = append(notes, fail)
	}
	return policies, notes, plan
}

// lastGoodDirName is the subdirectory of the state dir that retains the last
// successfully mapped subscription content per provider.
const lastGoodDirName = "lastgood"

// providerKey is an unambiguous filename component: hex of the provider
// bytes avoids safeName collisions such as "SUB 1" vs "SUB_1".
func providerKey(provider string) string {
	return hex.EncodeToString([]byte(provider))
}

func lastGoodPath(stateDir, provider, urlHash string) string {
	return filepath.Join(stateDir, lastGoodDirName, providerKey(provider)+"-"+urlHash+".yaml")
}

// purgeLegacyLastGood removes only exact old-format names whose safeName is
// unique among the current providers. Ambiguous legacy globs are ignored
// rather than risking deletion of another provider's file.
func purgeLegacyLastGood(stateDir, provider, urlHash string, safeCounts map[string]int) {
	if stateDir == "" || safeCounts[safeName(provider)] != 1 {
		return
	}
	for _, name := range []string{safeName(provider) + ".yaml", safeName(provider) + "-" + urlHash + ".yaml"} {
		path := filepath.Join(stateDir, lastGoodDirName, name)
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			logf("cannot purge legacy retained policy %s: %v", path, err)
		}
	}
}

// purgeStaleLastGood removes retained content of the same provider that was
// fetched from a different URL. The current URL's variant is kept.
func purgeStaleLastGood(stateDir, provider, currentURLHash string) {
	if stateDir == "" {
		return
	}
	pattern := filepath.Join(stateDir, lastGoodDirName, providerKey(provider)+"-*.yaml")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return
	}
	current := providerKey(provider) + "-" + currentURLHash + ".yaml"
	for _, path := range matches {
		if filepath.Base(path) == current {
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			logf("cannot purge stale retained policy %s: %v", path, err)
		}
	}
}

// retainLastGood stores the subscription content whose policy just mapped
// successfully. Callers only invoke it through retentionPlan.commit(), i.e.
// after the composed config was validated and activated. Retention is
// content-level: the regular extract pipeline re-derives the rendered
// fragment from it, so the retained policy always stays consistent with the
// live namespace mapping.
func retainLastGood(stateDir, provider, urlHash string, content []byte) error {
	if stateDir == "" {
		return nil
	}
	path := lastGoodPath(stateDir, provider, urlHash)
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
	pattern := filepath.Join(stateDir, lastGoodDirName, providerKey(provider)+"-*.yaml")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return err
	}
	for _, path := range matches {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}
	return nil
}

// retainedLastGood loads the retained last working content of one provider.
func retainedLastGood(stateDir, provider, url string) ([]byte, bool) {
	if stateDir == "" {
		return nil, false
	}
	buf, err := os.ReadFile(lastGoodPath(stateDir, provider, providerURLHash(url)))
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

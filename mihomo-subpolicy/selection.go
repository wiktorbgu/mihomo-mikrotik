// selection.go — automatic ROUTING selection controller.
//
// The watcher evaluates every subscription that contributes a ROUTING option
// (provider-backed pools via the local mihomo REST API) and moves the
// selector to the most suitable subscription by the standard health-check
// results: candidates must be alive WITH measured latency; a pool glimpsed
// alive right after a provider refetch (no latency data yet) is never taken
// as the automatic choice, and while nothing is measured the current
// selection is kept. Manual choices made through the panel/API are honored
// (sticky) while that subscription still has live nodes — tested or not;
// a takeover away from a dead manual pool likewise requires a measured
// alternative. The controller's own applied selection is persisted in a
// small file so external changes are distinguishable from self-applied
// ones (crash-safe: temp file + rename, no new env).
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const selectionStateFile = "selection"

// selectionRecord is the persisted controller state.
type selectionRecord struct {
	Applied  string `json:"applied"`            // option the controller last confirmed in place
	Mode     string `json:"mode"`               // "auto" | "manual"
	Provider string `json:"provider,omitempty"` // subscription behind Applied ("" = LOCAL)
	Attempt  string `json:"attempt,omitempty"`  // option applied but not yet confirmed
}

func loadSelectionState(dir string) selectionRecord {
	var rec selectionRecord
	buf, err := os.ReadFile(filepath.Join(dir, selectionStateFile))
	if err != nil {
		return rec
	}
	_ = json.Unmarshal(buf, &rec) // corrupt state degrades to zero (re-initialized)
	return rec
}

func saveSelectionState(dir string, rec selectionRecord) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	buf, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, selectionStateFile+".tmp")
	if err := os.WriteFile(tmp, buf, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, selectionStateFile))
}

// --------------------------------------------------------------------------
// pool status (read-only REST API views)
// --------------------------------------------------------------------------

type delayRecord struct {
	Delay int `json:"delay"`
}

type apiProxyState struct {
	Alive   bool          `json:"alive"`
	History []delayRecord `json:"history"`
}

type apiProxy struct {
	Name    string                   `json:"name"`
	Alive   bool                     `json:"alive"`
	History []delayRecord            `json:"history"`
	Extra   map[string]apiProxyState `json:"extra"`
}

type apiProvider struct {
	Name    string     `json:"name"`
	TestURL string     `json:"testUrl"`
	Proxies []apiProxy `json:"proxies"`
}

type poolStatus struct {
	Provider string
	Alive    int // nodes mihomo currently reports alive
	Best     int // lowest latest delay among alive nodes; -1 = none measured
}

// measuredDelay returns the latest successful delay (0 entries are failed or
// missing tests, mirroring mihomo's URLTest bookkeeping).
func measuredDelay(history []delayRecord) int {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Delay > 0 {
			return history[i].Delay
		}
	}
	return -1
}

// poolFromAPI evaluates per-URL health-check state when the pinned Mihomo
// exposes `extra[<testUrl>]`; the aggregate alive/history fields can mix
// different test URLs, so they are only a fallback for a missing entry.
func poolFromAPI(p apiProvider, hcURL string) poolStatus {
	st := poolStatus{Provider: p.Name, Best: -1}
	for _, px := range p.Proxies {
		alive := px.Alive
		history := px.History
		if hcURL != "" {
			if extra, ok := px.Extra[hcURL]; ok {
				alive = extra.Alive
				history = extra.History
			}
		}
		if !alive {
			continue
		}
		st.Alive++
		if d := measuredDelay(history); d >= 0 && (st.Best < 0 || d < st.Best) {
			st.Best = d
		}
	}
	return st
}

// --------------------------------------------------------------------------
// pure decision core (unit tested without a running instance)
// --------------------------------------------------------------------------

// optionProvider maps a ROUTING option name to its subscription ("" for LOCAL).
func optionProvider(option string) string {
	if option == localRematchName {
		return ""
	}
	return strings.TrimPrefix(option, rematchNamePrefix)
}

func selectionOption(provider string) string {
	return rematchNamePrefix + provider
}

// autoChoice picks the most suitable subscription by the standard
// health-check results: eligibility requires an alive node WITH a measured
// latency. A pool glimpsed alive right after a provider refetch (no latency
// data yet) is not eligible, and when no pool is measured the caller keeps
// the current selection. Lower measured latency wins; ties break by
// subscription order (SUB numbers ascending).
func autoChoice(pools []poolStatus) (provider string, status poolStatus, ok bool) {
	found := false
	var winner poolStatus
	for _, st := range pools {
		if st.Alive <= 0 || st.Best < 0 {
			continue // dead or not yet measured pools are not eligible
		}
		if !found || poolRankLess(st, winner) {
			winner = st
			found = true
		}
	}
	if !found {
		return "", poolStatus{}, false
	}
	return winner.Provider, winner, true
}

// poolRankLess orders two (already eligible, measured) pools by ascending
// best latency, ties broken by subscription order.
func poolRankLess(a, b poolStatus) bool {
	if a.Best != b.Best {
		return a.Best < b.Best
	}
	return providerOrder(a.Provider) < providerOrder(b.Provider)
}

// anyAliveWithoutData reports whether some pool is still considered alive
// while having no measurement data (the transient post-refetch state the
// healthy grace mechanism covers for stickiness but not for eligibility).
func anyAliveWithoutData(pools []poolStatus) bool {
	for _, st := range pools {
		if st.Alive > 0 && st.Best < 0 {
			return true
		}
	}
	return false
}

// selectionDecision is the outcome of one evaluation.
type selectionDecision struct {
	Put    string // option to apply ("" = none)
	Reason string
}

// decideSelection is the sticky/auto state machine. `now` is the live
// ROUTING option, `options` are the participating option names (as mihomo
// reports them), `pools` the participating subscription statuses.
func decideSelection(rec selectionRecord, now string, options []string, pools map[string]poolStatus) (selectionDecision, selectionRecord) {
	optionSet := map[string]bool{}
	for _, o := range options {
		optionSet[o] = true
	}
	unchanged := func(reason string) (selectionDecision, selectionRecord) {
		return selectionDecision{Reason: reason}, rec
	}

	// 0. no state yet: seed with what is live now (auto owns future switching)
	if rec.Applied == "" {
		return selectionDecision{Reason: "initialized selection state (auto): " + now},
			selectionRecord{Applied: now, Mode: "auto", Provider: optionProvider(now)}
	}

	// 1. our own pending apply took effect -> confirm it
	if rec.Attempt != "" && now == rec.Attempt {
		nrec := rec
		nrec.Applied = rec.Attempt
		nrec.Provider = optionProvider(rec.Attempt)
		nrec.Attempt = ""
		nrec.Mode = "auto"
		return selectionDecision{Reason: "controller selection confirmed: " + now}, nrec
	}

	// 2. the live selection differs from our applied one
	if now != rec.Applied {
		if optionSet[rec.Applied] {
			// a genuine external change while our own option still exists
			return selectionDecision{Reason: "adopted external selection " + now + " as manual (honored while its pool has live nodes)"},
				selectionRecord{Applied: now, Mode: "manual", Provider: optionProvider(now)}
		}
		// our applied option disappeared (e.g. policy/rules removed): mihomo
		// fell back mechanically, not a user choice
		return selectionDecision{Reason: "applied selection disappeared; reconciled to automatic with " + now},
			selectionRecord{Applied: now, Mode: "auto", Provider: optionProvider(now)}
	}

	// 3. live selection equals what we applied
	if !optionSet[now] {
		// defensive: option vanished while the group still reports it
		return selectionDecision{Reason: "applied selection disappeared; reconciled to automatic with " + now},
			selectionRecord{Applied: now, Mode: "auto", Provider: optionProvider(now)}
	}
	provider := rec.Provider

	if rec.Mode == "manual" {
		if provider == "" {
			// LOCAL is not a subscription pool: nothing that can die
			return unchanged("")
		}
		st, participating := pools[provider]
		if participating && st.Alive <= 0 {
			// manual pool is dead: automatic choice takes over, but only
			// to a pool with measured health-check data
			choice, cpool, ok := autoChoice(candidatesExcept(pools, provider))
			if !ok {
				if anyAliveWithoutData(candidatesExcept(pools, provider)) {
					return unchanged("manual pool " + provider + " has no live nodes; other alive pools have no measured health-check data yet, keeping manual selection")
				}
				return unchanged("manual pool " + provider + " has no live nodes but no other subscription is alive; keeping manual selection")
			}
			return selectionDecision{
				Put: selectionOption(choice),
				Reason: "manual pool " + provider + " has no live nodes; automatic selection takes over (" +
					autoReason(cpool) + ")",
			}, selectionRecord{Applied: rec.Applied, Mode: "auto", Provider: provider, Attempt: selectionOption(choice)}
		}
		// sticky: honored while the pool has live nodes (measured or not)
		return unchanged("")
	}

	// 4. automatic selection
	choice, cpool, ok := autoChoice(poolsList(pools))
	if !ok {
		// nothing measured to switch to: keep the current selection until
		// health-check data exists (revisit next cycle)
		if anyAliveWithoutData(poolsList(pools)) {
			return unchanged("alive subscription pools have no measured health-check data yet; selection unchanged")
		}
		return unchanged("no subscription pool currently has live nodes; selection unchanged")
	}
	if choice == provider && rec.Attempt == "" {
		return unchanged("")
	}
	return selectionDecision{
		Put:    selectionOption(choice),
		Reason: autoReason(cpool),
	}, selectionRecord{Applied: rec.Applied, Mode: "auto", Provider: provider, Attempt: selectionOption(choice)}
}

func autoReason(cpool poolStatus) string {
	if cpool.Best >= 0 {
		return fmt.Sprintf("auto: best latency %dms with %d alive node(s)", cpool.Best, cpool.Alive)
	}
	return fmt.Sprintf("auto: pool %s alive without latency data (%d nodes)", cpool.Provider, cpool.Alive)
}

func candidatesExcept(pools map[string]poolStatus, skip string) []poolStatus {
	var out []poolStatus
	for p, st := range pools {
		if p == skip {
			continue
		}
		out = append(out, st)
	}
	return out
}

func poolsList(pools map[string]poolStatus) []poolStatus {
	out := make([]poolStatus, 0, len(pools))
	for _, st := range pools {
		out = append(out, st)
	}
	return out
}

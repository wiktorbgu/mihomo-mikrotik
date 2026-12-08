package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pool(p string, alive int, best int) poolStatus {
	return poolStatus{Provider: p, Alive: alive, Best: best}
}

func TestAutoChoicePrefersLowestLatency(t *testing.T) {
	provider, st, ok := autoChoice([]poolStatus{
		pool("SUB2", 1, 30),
		pool("SUB1", 3, 12),
	})
	if !ok || provider != "SUB1" || st.Best != 12 {
		t.Fatalf("expected SUB1 (12ms), got %s %+v ok=%v", provider, st, ok)
	}
}

func TestAutoChoiceTiebreakBySubNumber(t *testing.T) {
	provider, _, ok := autoChoice([]poolStatus{
		pool("SUB3", 2, 30),
		pool("SUB1", 1, 30),
		pool("SUB2", 4, 30),
	})
	if !ok || provider != "SUB1" {
		t.Fatalf("equal latency must prefer ascending SUB number, got %s", provider)
	}
	// non-SUB names sort after SUB<n>, deterministic
	provider, _, _ = autoChoice([]poolStatus{
		pool("SRV", 1, 30),
		pool("SUB7", 1, 30),
	})
	if provider != "SUB7" {
		t.Fatalf("SUB<n> must outrank other names on ties, got %s", provider)
	}
}

func TestAutoChoiceExcludesDeadPools(t *testing.T) {
	provider, _, ok := autoChoice([]poolStatus{
		pool("SUB1", 0, -1),
		pool("SUB2", 1, 500),
	})
	if !ok || provider != "SUB2" {
		t.Fatalf("dead pool must be excluded, got %s ok=%v", provider, ok)
	}
	if _, _, ok := autoChoice([]poolStatus{pool("SUB1", 0, -1)}); ok {
		t.Fatal("no live candidates must yield ok=false")
	}
}

func TestAutoChoiceMeasuredBeatsUnmeasured(t *testing.T) {
	provider, st, ok := autoChoice([]poolStatus{
		pool("SUB1", 2, -1),  // alive but never measured
		pool("SUB2", 1, 900), // alive, slow measurement
	})
	if !ok || provider != "SUB2" || st.Best != 900 {
		t.Fatalf("measured pool must win over unmeasured, got %s %+v ok=%v", provider, st, ok)
	}
	// corrected semantics: eligibility requires measured latency at all — a
	// pool glimpsed alive right after a provider refetch (no health-check
	// data yet) must not become the automatic choice
	if p, _, ok := autoChoice([]poolStatus{pool("SUB1", 2, -1), pool("SUB2", 1, -1)}); ok {
		t.Fatalf("alive without measured latency must not be eligible, got %s", p)
	}
}

func TestOptionProviderMapping(t *testing.T) {
	if p := optionProvider("ROUTING SUB12"); p != "SUB12" {
		t.Fatalf("SUB option mapping broken: %q", p)
	}
	if p := optionProvider(localRematchName); p != "" {
		t.Fatalf("LOCAL must map to no subscription: %q", p)
	}
	rec := selectionRecord{Applied: "ROUTING SUB3"}
	_ = rec
}

func options3() []string {
	return []string{"ROUTING SUB2", "ROUTING SUB1", "ROUTING LOCAL"}
}

func pools3() map[string]poolStatus {
	return map[string]poolStatus{
		"SUB1": pool("SUB1", 2, 200), // slower
		"SUB2": pool("SUB2", 1, 10),  // faster
	}
}

func TestDecideInitSeedsAutoState(t *testing.T) {
	d, rec := decideSelection(selectionRecord{}, "ROUTING SUB1", options3(), pools3())
	if d.Put != "" || rec.Mode != "auto" || rec.Applied != "ROUTING SUB1" || rec.Provider != "SUB1" {
		t.Fatalf("init must seed auto state without PUT, got %+v %+v", d, rec)
	}
}

func TestDecideAutoSwitchesToBestLatency(t *testing.T) {
	rec := selectionRecord{Applied: "ROUTING SUB1", Mode: "auto", Provider: "SUB1"}
	d, nrec := decideSelection(rec, "ROUTING SUB1", options3(), pools3())
	if d.Put != "ROUTING SUB2" || nrec.Attempt != "ROUTING SUB2" || nrec.Mode != "auto" {
		t.Fatalf("auto decision must target the fast pool SUB2, got %+v", d)
	}
	if nrec.Applied != rec.Applied {
		t.Fatal("applied must stay the old value until confirmed")
	}
}

func TestDecideAutoKeepsBestSelection(t *testing.T) {
	rec := selectionRecord{Applied: "ROUTING SUB2", Mode: "auto", Provider: "SUB2"}
	d, nrec := decideSelection(rec, "ROUTING SUB2", options3(), pools3())
	if d.Put != "" || rec != nrec {
		t.Fatalf("no-op in steady auto state expected, got %+v %+v", d, nrec)
	}
}

func TestDecideAutoRetryAfterFailedPut(t *testing.T) {
	// attempt recorded, but the live selection still reports the old option
	rec := selectionRecord{Applied: "ROUTING SUB1", Mode: "auto", Provider: "SUB1", Attempt: "ROUTING SUB2"}
	d, nrec := decideSelection(rec, "ROUTING SUB1", options3(), pools3())
	if d.Put != "ROUTING SUB2" || nrec.Attempt != "ROUTING SUB2" {
		t.Fatalf("failed self-apply must be retried, got %+v", d)
	}
}

func TestDecideConfirmsOwnApply(t *testing.T) {
	rec := selectionRecord{Applied: "ROUTING SUB1", Mode: "auto", Provider: "SUB1", Attempt: "ROUTING SUB2"}
	d, nrec := decideSelection(rec, "ROUTING SUB2", options3(), pools3())
	if d.Put != "" {
		t.Fatalf("confirmation must not re-apply, got %+v", d)
	}
	if nrec.Applied != "ROUTING SUB2" || nrec.Provider != "SUB2" || nrec.Attempt != "" || nrec.Mode != "auto" {
		t.Fatalf("confirmation must finalize the record, got %+v", nrec)
	}
}

func TestDecideAdoptsExternalChangeAsManual(t *testing.T) {
	rec := selectionRecord{Applied: "ROUTING SUB1", Mode: "auto", Provider: "SUB1"}
	d, nrec := decideSelection(rec, "ROUTING SUB2", options3(), pools3())
	if d.Put != "" || nrec.Mode != "manual" || nrec.Applied != "ROUTING SUB2" || nrec.Provider != "SUB2" {
		t.Fatalf("external change must be adopted as manual without PUT, got %+v %+v", d, nrec)
	}
	// the adoption also clears a pending self-attempt
	rec.Attempt = "ROUTING SUB2"
	_, nrec = decideSelection(rec, "ROUTING LOCAL", options3(), pools3())
	if nrec.Mode != "manual" || nrec.Attempt != "" || nrec.Provider != "" {
		t.Fatalf("adoption must clear the pending attempt, got %+v", nrec)
	}
}

func TestDecideManualStickyWhilePoolAlive(t *testing.T) {
	rec := selectionRecord{Applied: "ROUTING SUB1", Mode: "manual", Provider: "SUB1"}
	d, nrec := decideSelection(rec, "ROUTING SUB1", options3(), pools3())
	if d.Put != "" || rec != nrec {
		t.Fatalf("manual choice must be honored while alive, got %+v %+v", d, nrec)
	}
}

func TestDecideManualTakeoverOnlyAfterPoolDeath(t *testing.T) {
	dead := pools3()
	dead["SUB1"] = pool("SUB1", 0, -1)
	rec := selectionRecord{Applied: "ROUTING SUB1", Mode: "manual", Provider: "SUB1"}
	d, nrec := decideSelection(rec, "ROUTING SUB1", options3(), dead)
	if d.Put != "ROUTING SUB2" || nrec.Mode != "auto" || nrec.Attempt != "ROUTING SUB2" {
		t.Fatalf("dead manual pool must be taken over by the best live pool, got %+v %+v", d, nrec)
	}
	// the takeover keeps the old applied until the PUT confirms
	if nrec.Applied != "ROUTING SUB1" {
		t.Fatalf("applied must change only on confirmation, got %+v", nrec)
	}
}

func TestDecideManualDeadWithoutAlternativeKeepsSticky(t *testing.T) {
	dead := map[string]poolStatus{
		"SUB1": pool("SUB1", 0, -1),
		"SUB2": pool("SUB2", 0, -1),
	}
	rec := selectionRecord{Applied: "ROUTING SUB1", Mode: "manual", Provider: "SUB1"}
	d, nrec := decideSelection(rec, "ROUTING SUB1", options3(), dead)
	if d.Put != "" || rec != nrec {
		t.Fatalf("no live alternative must keep the manual selection, got %+v", d)
	}
}

func TestDecideManualLocalIsSticky(t *testing.T) {
	rec := selectionRecord{Applied: "ROUTING LOCAL", Mode: "manual", Provider: ""}
	d, nrec := decideSelection(rec, "ROUTING LOCAL", options3(), pools3())
	if d.Put != "" || rec != nrec {
		t.Fatalf("manual LOCAL has no pool to die and must stay honored, got %+v", d)
	}
}

func TestDecideReconcilesWhenAppliedOptionDisappears(t *testing.T) {
	// rules of SUB2 were removed: its option vanished and mihomo fell back
	// mechanically to the first remaining option — not a user choice
	opts := []string{"ROUTING SUB1", "ROUTING LOCAL"}
	rec := selectionRecord{Applied: "ROUTING SUB2", Mode: "manual", Provider: "SUB2"}
	d, nrec := decideSelection(rec, "ROUTING SUB1", opts, map[string]poolStatus{"SUB1": pool("SUB1", 1, 5)})
	if d.Put != "" || nrec.Mode != "auto" || nrec.Applied != "ROUTING SUB1" {
		t.Fatalf("mechanical fallback must reconcile to auto, got %+v %+v", d, nrec)
	}
	// same reconciliation for auto mode
	rec = selectionRecord{Applied: "ROUTING SUB2", Mode: "auto", Provider: "SUB2"}
	_, nrec = decideSelection(rec, "ROUTING SUB1", opts, map[string]poolStatus{"SUB1": pool("SUB1", 1, 5)})
	if nrec.Mode != "auto" || nrec.Applied != "ROUTING SUB1" || nrec.Attempt != "" {
		t.Fatalf("auto reconciliation expected, got %+v", nrec)
	}
}

func TestDecideNoLiveCandidatesKeepsSelection(t *testing.T) {
	dead := map[string]poolStatus{
		"SUB1": pool("SUB1", 0, -1),
		"SUB2": pool("SUB2", 0, -1),
	}
	rec := selectionRecord{Applied: "ROUTING SUB2", Mode: "auto", Provider: "SUB2"}
	d, nrec := decideSelection(rec, "ROUTING SUB2", options3(), dead)
	if d.Put != "" || rec != nrec || d.Reason == "" {
		t.Fatalf("dead pools must freeze the selection with a logged reason, got %+v", d)
	}
}

// corrected eligibility: alive pools without measured latency never drive
// the automatic choice — the current selection is kept until data exists.
func TestDecideAutoWaitsForMeasuredData(t *testing.T) {
	unmeasured := map[string]poolStatus{
		"SUB1": pool("SUB1", 2, -1),
		"SUB2": pool("SUB2", 1, -1),
	}
	rec := selectionRecord{Applied: "ROUTING SUB1", Mode: "auto", Provider: "SUB1"}
	d, nrec := decideSelection(rec, "ROUTING SUB1", options3(), unmeasured)
	if d.Put != "" || rec != nrec {
		t.Fatalf("alive-but-unmeasured pools must not drive an auto switch, got %+v", d)
	}
	if !strings.Contains(d.Reason, "no measured health-check data") {
		t.Fatalf("the no-data steady state must be logged: %q", d.Reason)
	}
}

// sticky-manual semantics are unchanged: alive counts for stickiness even
// without measured latency.
func TestDecideManualStickyWithoutMeasuredData(t *testing.T) {
	pools := map[string]poolStatus{
		"SUB1": pool("SUB1", 1, -1),
		"SUB2": pool("SUB2", 1, 5),
	}
	rec := selectionRecord{Applied: "ROUTING SUB1", Mode: "manual", Provider: "SUB1"}
	d, nrec := decideSelection(rec, "ROUTING SUB1", options3(), pools)
	if d.Put != "" || rec != nrec {
		t.Fatalf("manual pool alive without measured data must stay sticky, got %+v", d)
	}
}

// takeover away from a dead manual pool likewise requires a measured
// alternative: alive-but-unmeasured candidates are skipped.
func TestDecideManualTakeoverWaitsForMeasuredAlternative(t *testing.T) {
	pools := map[string]poolStatus{
		"SUB1": pool("SUB1", 0, -1), // manual pool, died
		"SUB2": pool("SUB2", 1, -1), // alive glimpse, no data
	}
	rec := selectionRecord{Applied: "ROUTING SUB1", Mode: "manual", Provider: "SUB1"}
	d, nrec := decideSelection(rec, "ROUTING SUB1", options3(), pools)
	if d.Put != "" || rec != nrec {
		t.Fatalf("unmeasured alternative must not take over a dead manual pool, got %+v", d)
	}
	if !strings.Contains(d.Reason, "no measured health-check data") {
		t.Fatalf("the kept-manual reason must state the missing data: %q", d.Reason)
	}
}

// mixed takeover candidates: the unmeasured glimpse is skipped and the
// measured pool wins the takeover.
func TestDecideManualTakeoverPrefersMeasuredAlternative(t *testing.T) {
	opts := []string{"ROUTING SUB1", "ROUTING SUB2", "ROUTING SUB3", "ROUTING LOCAL"}
	pools := map[string]poolStatus{
		"SUB1": pool("SUB1", 0, -1), // manual pool, died
		"SUB2": pool("SUB2", 1, -1), // alive glimpse, no data
		"SUB3": pool("SUB3", 1, 40), // alive, measured
	}
	rec := selectionRecord{Applied: "ROUTING SUB1", Mode: "manual", Provider: "SUB1"}
	d, nrec := decideSelection(rec, "ROUTING SUB1", opts, pools)
	if d.Put != "ROUTING SUB3" || nrec.Attempt != "ROUTING SUB3" || nrec.Mode != "auto" {
		t.Fatalf("takeover must prefer the measured pool, got %+v", d)
	}
	if !strings.Contains(d.Reason, "manual pool SUB1 has no live nodes; automatic selection takes over") {
		t.Fatalf("takeover reason wording changed: %q", d.Reason)
	}
}

func TestEffectivePoolStatusAliveGrace(t *testing.T) {
	good := pool("SUB1", 2, 40)
	dead := pool("SUB1", 0, -1)

	// fresh observation wins
	if got := effectivePoolStatus(pool("SUB1", 3, 9), good, 1, 3); got.Alive != 3 || got.Best != 9 {
		t.Fatalf("fresh alive read must win, got %+v", got)
	}
	// recently-alive pool read dead during a provider refetch: grace holds
	if got := effectivePoolStatus(dead, good, 1, 3); got != good {
		t.Fatalf("recently alive pool must stay live during the refetch window, got %+v", got)
	}
	// grace expiry: the pool is treated as dead
	if got := effectivePoolStatus(dead, good, 4, 3); got != dead {
		t.Fatalf("expired grace must report the dead snapshot, got %+v", got)
	}
	// boundary: age == grace still covered
	if got := effectivePoolStatus(dead, good, 3, 3); got != good {
		t.Fatalf("age == grace must still be covered, got %+v", got)
	}
	// no last-known-good: the dead snapshot stands
	if got := effectivePoolStatus(dead, poolStatus{}, -1, 3); got != dead {
		t.Fatalf("pool never seen alive must stay dead, got %+v", got)
	}
	// grace disabled (negative)
	if got := effectivePoolStatus(dead, good, 0, -1); got != dead {
		t.Fatalf("negative grace must disable the mechanism, got %+v", got)
	}
}

func TestSelectionStateRoundtripAndCorruption(t *testing.T) {
	dir := t.TempDir()
	rec := selectionRecord{Applied: "ROUTING SUB2", Mode: "manual", Provider: "SUB2", Attempt: ""}
	if err := saveSelectionState(dir, rec); err != nil {
		t.Fatalf("save: %v", err)
	}
	if got := loadSelectionState(dir); got != rec {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}
	// corrupt file degrades to a zero record (re-initialized on next cycle)
	if err := os.WriteFile(filepath.Join(dir, selectionStateFile), []byte("{nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadSelectionState(dir); got.Applied != "" {
		t.Fatalf("corrupt state must degrade to zero, got %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, selectionStateFile+".tmp")); err == nil {
		t.Fatal("temp file must not survive a successful save")
	}
}

// P1-4: per-URL extra health-check state wins over aggregate fields; missing
// extra falls back to aggregate; different URLs are independent.
func TestPoolFromAPIUsesPerURLHealthCheck(t *testing.T) {
	const hc1 = "https://hc.example/one"
	const hc2 = "https://hc.example/two"
	p := apiProvider{Name: "SUB1", Proxies: []apiProxy{
		{
			Name: "dead-extra", Alive: true, History: []delayRecord{{Delay: 10}},
			Extra: map[string]apiProxyState{hc1: {Alive: false}},
		},
		{
			Name: "extra-wins", Alive: true, History: []delayRecord{{Delay: 10}},
			Extra: map[string]apiProxyState{hc1: {Alive: true, History: []delayRecord{{Delay: 80}}}},
		},
		{
			Name: "aggregate-fallback", Alive: true, History: []delayRecord{{Delay: 5}},
		},
		{
			Name: "other-url", Alive: true, History: []delayRecord{{Delay: 7}},
			Extra: map[string]apiProxyState{
				hc1: {Alive: false},
				hc2: {Alive: true, History: []delayRecord{{Delay: 3}}},
			},
		},
	}}
	st := poolFromAPI(p, hc1)
	if st.Alive != 2 || st.Best != 5 {
		t.Fatalf("hc1 pool = %+v, want 2 alive best 5 (extra wins, fallback 5)", st)
	}
	st = poolFromAPI(p, hc2)
	if st.Alive != 4 || st.Best != 3 {
		t.Fatalf("hc2 pool = %+v, want 4 alive best 3 (missing extra falls back)", st)
	}
	onlyDeadExtra := apiProvider{Name: "SUB1", Proxies: []apiProxy{{
		Name: "x", Alive: true, History: []delayRecord{{Delay: 10}},
		Extra: map[string]apiProxyState{hc1: {Alive: false}},
	}}}
	if st := poolFromAPI(onlyDeadExtra, hc1); st.Alive != 0 {
		t.Fatalf("extra dead must override aggregate alive: %+v", st)
	}
	if _, _, ok := autoChoice([]poolStatus{poolFromAPI(onlyDeadExtra, hc1)}); ok {
		t.Fatal("a pool with only extra-dead proxies must not be eligible")
	}
}

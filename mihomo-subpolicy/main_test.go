package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --------------------------------------------------------------------------
// M3: stat-gate primitives and the regenCycle skip/skip-boundary behavior
// --------------------------------------------------------------------------

func TestStatKeyGateDiffs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")

	if key := statKey(path); key.exists {
		t.Fatal("a missing file must not report exists")
	}

	if err := os.WriteFile(path, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	created := statKey(path)
	if !created.exists || created.size != 5 {
		t.Fatalf("created file stat wrong: %+v", created)
	}
	if statKeysEqual(
		map[string]fileKey{"f": statKey(path)},
		map[string]fileKey{"f": created},
	) != true {
		t.Fatal("unchanged file must produce equal keys")
	}
	if statKeysEqual(
		map[string]fileKey{"f": statKey(path)},
		map[string]fileKey{},
	) {
		t.Fatal("different key sets must not be equal")
	}
	if statKeysEqual(
		map[string]fileKey{"f": statKey(path)},
		map[string]fileKey{"g": statKey(path)},
	) {
		t.Fatal("different keys must not be equal")
	}

	// a rewrite with the same size and a newer mtime must differ (fetch
	// freshness), even though the bytes may be identical
	future := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	if statKeysEqual(
		map[string]fileKey{"f": statKey(path)},
		map[string]fileKey{"f": created},
	) {
		t.Fatal("newer mtime must change the key")
	}

	// size change must differ
	if err := os.WriteFile(path, []byte("hello!"), 0o644); err != nil {
		t.Fatal(err)
	}
	if statKeysEqual(
		map[string]fileKey{"f": statKey(path)},
		map[string]fileKey{"f": created},
	) {
		t.Fatal("size change must change the key")
	}

	// a file that disappears must differ (gate must notice removal)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if statKeysEqual(
		map[string]fileKey{"f": statKey(path)},
		map[string]fileKey{"f": created},
	) {
		t.Fatal("file removal must change the key")
	}
}

// newGateRegenerator builds a regenerator pointed at a temp workspace with a
// minimal marked template and one provider.
func newGateRegenerator(t *testing.T) (*regenerator, string, []byte) {
	t.Helper()
	dir := t.TempDir()
	tpl := filepath.Join(dir, "template.yaml")
	tplBytes := []byte("proxy-providers:\n" +
		"  SUB1:\n" +
		"    type: http\n" +
		"    url: https://panel.example.com/sub1\n" +
		"    interval: 3600\n" +
		"\n" +
		"$SUBPOLICY_GROUPS\n" +
		"$SUBPOLICY_BLOCK\n")
	if err := os.WriteFile(tpl, tplBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("placeholder: old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := newOptions()
	opts.workdir = dir
	opts.configName = "config.yaml"
	opts.outDir = filepath.Join(dir, ".subpolicy")
	opts.template = tpl
	opts.noApply = true
	opts.noValidate = true
	return &regenerator{opts: opts, warnedFile: map[string]bool{}}, dir, tplBytes
}

func sub1CachePath(dir string) string {
	return providerCachePath(dir, httpProvider{name: "SUB1", url: "https://panel.example.com/sub1"})
}

// The gate must skip repeated cycles when no input changed (observable: the
// candidate tmp file stays untouched) and must run a full cycle — and emit
// the new bytes — when a cache appears, changes, or the template changes.
func TestRegenGateSkipsUnchangedInputs(t *testing.T) {
	r, dir, _ := newGateRegenerator(t)
	tmpPath := r.opts.configPath() + ".subpolicy-tmp"
	tmpMtime := func() (int64, bool) {
		st, err := os.Stat(tmpPath)
		if err != nil {
			return 0, false
		}
		return st.ModTime().UnixNano(), true
	}

	// cycle 1: first full cycle (Shape A, no cache yet) writes the candidate
	if err := r.regenCycle(); err != nil {
		t.Fatalf("cycle 1: %v", err)
	}
	m1, ok := tmpMtime()
	if !ok {
		t.Fatal("cycle 1 must write the candidate tmp file")
	}
	if content := fileBytes(t, tmpPath); strings.Contains(content, "MATCH,ROUTING") {
		t.Fatalf("no-cache cycle must not produce a dispatcher config:\n%s", content)
	}

	// cycle 2: nothing changed -> skipped, candidate untouched
	if err := r.regenCycle(); err != nil {
		t.Fatalf("cycle 2: %v", err)
	}
	m2, ok := tmpMtime()
	if !ok || m2 != m1 {
		t.Fatalf("unchanged inputs must skip the cycle (mtime %+v -> %+v)", m1, m2)
	}

	// cycle 3: the cache appears where the snapshot recorded nonexistence
	cache := sub1CachePath(dir)
	if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, []byte("rules:\n  - DOMAIN,x.test,REJECT\n  - MATCH,DIRECT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.regenCycle(); err != nil {
		t.Fatalf("cycle 3: %v", err)
	}
	m3, _ := tmpMtime()
	if m3 == m1 {
		t.Fatal("cache appearance must trigger a full cycle")
	}
	if content := fileBytes(t, tmpPath); !strings.Contains(content, "MATCH,ROUTING") {
		t.Fatalf("dispatcher config expected after the cache appeared:\n%s", content)
	}

	// cycle 4: nothing changed -> skipped again
	if err := r.regenCycle(); err != nil {
		t.Fatalf("cycle 4: %v", err)
	}
	if m4, _ := tmpMtime(); m4 != m3 {
		t.Fatal("unchanged inputs after activation must skip the cycle")
	}

	// cycle 5: a template change must also break the gate
	future := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(r.opts.template, future, future); err != nil {
		t.Fatal(err)
	}
	if err := r.regenCycle(); err != nil {
		t.Fatalf("cycle 5: %v", err)
	}
	if m5, _ := tmpMtime(); m5 == m3 {
		t.Fatal("template change must trigger a full cycle")
	}
}

// The candidate file content must track a cache-only mtime/size change even
// when bytes end up identical (probes the mtime+size granularity).
func TestRegenGateRunsOnMtimeOnlyChange(t *testing.T) {
	r, dir, _ := newGateRegenerator(t)
	tmpPath := r.opts.configPath() + ".subpolicy-tmp"
	cache := sub1CachePath(dir)
	if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, []byte("rules:\n  - DOMAIN,x.test,REJECT\n  - MATCH,DIRECT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.regenCycle(); err != nil {
		t.Fatalf("cycle 1: %v", err)
	}
	m1, ok := tmpMtimeAt(tmpPath)
	if !ok {
		t.Fatal("cycle 1 must write the candidate")
	}
	if err := r.regenCycle(); err != nil {
		t.Fatalf("cycle 2: %v", err)
	}
	if m2, _ := tmpMtimeAt(tmpPath); m2 != m1 {
		t.Fatal("unchanged inputs must skip")
	}
	future := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(cache, future, future); err != nil {
		t.Fatal(err)
	}
	if err := r.regenCycle(); err != nil {
		t.Fatalf("cycle 3: %v", err)
	}
	if m3, _ := tmpMtimeAt(tmpPath); m3 == m1 {
		t.Fatal("cache mtime-only change must trigger a full cycle")
	}
}

func fileBytes(t *testing.T, path string) string {
	t.Helper()
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(buf)
}

func tmpMtimeAt(path string) (int64, bool) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	return st.ModTime().UnixNano(), true
}

// --------------------------------------------------------------------------
// L3: "validation rejected" note deduplication across regen cycles
// --------------------------------------------------------------------------

// TestValidationRejectionNoteDedupes drives the full regenCycle with a fake
// mihomo -t test binary: identical failures over changing caches must log
// once, a different failure logs again, and a healthy validation resets the
// dedupe memory so a returning identical failure is logged again.
func TestValidationRejectionNoteDedupes(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-mihomo")
	rejectFile := filepath.Join(dir, "reject.txt")
	script := "#!/bin/sh\n" +
		"if [ -f \"" + rejectFile + "\" ]; then\n" +
		"  echo \"rejected: $(cat \"" + rejectFile + "\")\" >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	r, wdir, _ := newGateRegenerator(t)
	r.opts.noValidate = false
	r.opts.testBin = bin
	cache := sub1CachePath(wdir)
	if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, []byte("rules:\n  - DOMAIN,x.test,REJECT\n  - MATCH,DIRECT\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	logFile := captureLogf(t)
	runCycle := func(label string) {
		t.Helper()
		if err := r.regenCycle(); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
	}
	countNotes := func() int {
		return strings.Count(fileBytes(t, logFile), "validation rejected the new config")
	}

	// failure #1 logs
	if err := os.WriteFile(rejectFile, []byte("stable-reason"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCycle("cycle 1")
	if got := countNotes(); got != 1 {
		t.Fatalf("first failure must be logged once, got %d\n%s", got, fileBytes(t, logFile))
	}

	// same failure after cache mtime churn: deduplicated
	touch := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(cache, touch, touch); err != nil {
		t.Fatal(err)
	}
	runCycle("cycle 2")
	if got := countNotes(); got != 1 {
		t.Fatalf("identical rejection must not be re-logged, got %d\n%s", got, fileBytes(t, logFile))
	}

	// a different failure logs again
	bump := time.Now().Add(4 * time.Minute)
	if err := os.Chtimes(cache, bump, bump); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rejectFile, []byte("other-reason"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCycle("cycle 3")
	if got := countNotes(); got != 2 {
		t.Fatalf("changed rejection must be logged again, got %d\n%s", got, fileBytes(t, logFile))
	}

	// healthy validation resets the dedupe memory
	bump2 := time.Now().Add(6 * time.Minute)
	if err := os.Chtimes(cache, bump2, bump2); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(rejectFile); err != nil {
		t.Fatal(err)
	}
	runCycle("cycle 4")
	if got := countNotes(); got != 2 {
		t.Fatalf("successful validation must not log a note, got %d\n%s", got, fileBytes(t, logFile))
	}

	// the identical failure returns after a success: logged again
	bump3 := time.Now().Add(8 * time.Minute)
	if err := os.Chtimes(cache, bump3, bump3); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rejectFile, []byte("other-reason"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCycle("cycle 5")
	if got := countNotes(); got != 3 {
		t.Fatalf("returning failure after success must be logged again, got %d\n%s", got, fileBytes(t, logFile))
	}
}

// captureLogf redirects the package logf output (stderr) into a temp file and
// restores stderr on cleanup.
func captureLogf(t *testing.T) string {
	t.Helper()
	logFile := filepath.Join(t.TempDir(), "stderr.log")
	f, err := os.Create(logFile)
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = f
	t.Cleanup(func() {
		os.Stderr = saved
		f.Close()
	})
	return logFile
}

// --------------------------------------------------------------------------
// M1: every `subpolicy build` failure leaves the default template rules
// fallback on disk with a nonzero exit
// --------------------------------------------------------------------------

func TestRunBuildDegradedFallback(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")

	// template missing: build fails but must still emit the Shape A default
	code := runBuild([]string{
		"-template", filepath.Join(dir, "missing.yaml"),
		"-workdir", dir,
		"-config-name", "config.yaml",
		"-out", out,
	})
	if code == 0 {
		t.Fatal("build with unreadable template must exit nonzero")
	}
	assertDefaultFragment(t, out)

	// template present but envsubst unavailable (broken PATH, as a container
	// fs pathology could break any exec): same fallback contract
	brokenTpl := filepath.Join(dir, "template.yaml")
	tplBytes := []byte("proxy-providers:\n" +
		"  SUB1:\n" +
		"    type: http\n" +
		"    url: https://panel.example.com/sub1\n" +
		"$SUBPOLICY_BLOCK\n")
	if err := os.WriteFile(brokenTpl, tplBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	out2 := filepath.Join(dir, "out2")
	t.Setenv("PATH", "")
	code = runBuild([]string{
		"-template", brokenTpl,
		"-workdir", dir,
		"-config-name", "config.yaml",
		"-out", out2,
	})
	if code == 0 {
		t.Fatal("build with failing envsubst must exit nonzero")
	}
	assertDefaultFragment(t, out2)
}

func assertDefaultFragment(t *testing.T, out string) {
	t.Helper()
	block, err := os.ReadFile(filepath.Join(out, "block"))
	if err != nil {
		t.Fatalf("fallback block must be written: %v", err)
	}
	if string(block) != emitDefaultBlock() {
		t.Fatalf("fallback block must be the unchanged default template rules block\n--- got ---\n%s", block)
	}
	groups, err := os.ReadFile(filepath.Join(out, "groups"))
	if err != nil || len(groups) != 0 {
		t.Fatalf("fallback groups must be empty: %v %q", err, groups)
	}
}

// --------------------------------------------------------------------------
// A-guard: an anomalously empty produced fragment must never be applied
// --------------------------------------------------------------------------

// The rules block carries the whole rules section, so a fragment with an
// empty block (the one boot corner the entrypoint guard covers, and any
// future producer regression) must be refused instead of reloaded: the note
// is logged and deduplicated across cycles, the active config file and no
// candidate are touched, the regen gate stays unsettled — and a later
// healthy fragment resumes the normal apply path and resets the dedupe
// memory, so a returning anomaly is logged again.
func TestRegenRefusesEmptyFragment(t *testing.T) {
	r, wdir, tplBytes := newGateRegenerator(t)
	cfgPath := r.opts.configPath()
	tmpPath := cfgPath + ".subpolicy-tmp"
	current := fileBytes(t, cfgPath)
	logFile := captureLogf(t)
	countRejections := func() int {
		return strings.Count(fileBytes(t, logFile), "empty rules block")
	}
	snap := r.regenSnapshot(nil)

	// cycle 1: empty produced fragment -> refused, nothing applied
	if err := r.applyFragment(tplBytes, []byte(current), snap, fragment{}, retentionPlan{}); err != nil {
		t.Fatalf("refusal must not error: %v", err)
	}
	if got := countRejections(); got != 1 {
		t.Fatalf("first refusal must be logged once, got %d\n%s", got, fileBytes(t, logFile))
	}
	if got := fileBytes(t, cfgPath); got != current {
		t.Fatalf("refused cycle must keep the active config file intact\n--- want ---\n%s\n--- got ---\n%s", current, got)
	}
	if _, err := os.Stat(tmpPath); err == nil {
		t.Fatal("refused cycle must not write a candidate tmp file")
	}
	if r.regenSettled {
		t.Fatal("refused cycle must not settle the regen gate")
	}

	// cycle 2: a whitespace-only fragment is the same anomaly -> deduplicated
	if err := r.applyFragment(tplBytes, []byte(current), snap, fragment{block: " \n"}, retentionPlan{}); err != nil {
		t.Fatalf("refusal must not error: %v", err)
	}
	if got := countRejections(); got != 1 {
		t.Fatalf("identical refusal must not be re-logged, got %d\n%s", got, fileBytes(t, logFile))
	}

	// cycle 3: a healthy fragment (real pipeline) resumes normal operation
	providers, env, err := shapeAState(tplBytes)
	if err != nil {
		t.Fatalf("shape A: %v", err)
	}
	healthy, healthyPlan := buildFragmentState(env, providers, readCaches(wdir, providers), r.opts.outDir)
	if strings.TrimSpace(healthy.block) == "" {
		t.Fatalf("fixture must produce a healthy block: %q", healthy.block)
	}
	if err := r.applyFragment(tplBytes, []byte(current), snap, healthy, healthyPlan); err != nil {
		t.Fatalf("healthy apply: %v", err)
	}
	if got := countRejections(); got != 1 {
		t.Fatalf("healthy fragment must not log a rejection, got %d\n%s", got, fileBytes(t, logFile))
	}
	cand := fileBytes(t, tmpPath)
	if !strings.Contains(cand, "MATCH,GLOBAL") {
		t.Fatalf("healthy apply must write the template-rules candidate:\n%s", cand)
	}
	if !r.regenSettled {
		t.Fatal("healthy apply must settle the regen gate")
	}

	// cycle 4: the anomaly returns after a healthy fragment -> logged again
	if err := r.applyFragment(tplBytes, []byte(current), snap, fragment{}, retentionPlan{}); err != nil {
		t.Fatalf("refusal must not error: %v", err)
	}
	if got := countRejections(); got != 2 {
		t.Fatalf("returning refusal must be logged again, got %d\n%s", got, fileBytes(t, logFile))
	}
}

// After a refusal in a settled state, a real input change must run a full
// regen cycle and resume normal operation (the refusal must not wedge the
// change gate closed on stale stats).
func TestRegenAfterRefusalResumesOnInputChange(t *testing.T) {
	r, dir, tplBytes := newGateRegenerator(t)
	tmpPath := r.opts.configPath() + ".subpolicy-tmp"
	current := fileBytes(t, r.opts.configPath())
	snap := r.regenSnapshot(nil)

	// healthy settle, then an anomalous cycle that must refuse
	providers, env, err := shapeAState(tplBytes)
	if err != nil {
		t.Fatalf("shape A: %v", err)
	}
	healthy, healthyPlan := buildFragmentState(env, providers, readCaches(dir, providers), r.opts.outDir)
	if err := r.applyFragment(tplBytes, []byte(current), snap, healthy, healthyPlan); err != nil {
		t.Fatalf("healthy apply: %v", err)
	}
	if err := r.applyFragment(tplBytes, []byte(current), snap, fragment{}, retentionPlan{}); err != nil {
		t.Fatalf("refusal must not error: %v", err)
	}

	// a later healthy output (fresh cache) resumes the normal regen path
	cache := sub1CachePath(dir)
	if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, []byte("rules:\n  - DOMAIN,x.test,REJECT\n  - MATCH,DIRECT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.regenCycle(); err != nil {
		t.Fatalf("next real cycle: %v", err)
	}
	cand := fileBytes(t, tmpPath)
	if !strings.Contains(cand, "MATCH,ROUTING") {
		t.Fatalf("the resumed cycle must apply the dispatcher config:\n%s", cand)
	}
}

// --------------------------------------------------------------------------
// L2: every controller request carries a deadline
// --------------------------------------------------------------------------

func TestApiDoRequestDeadline(t *testing.T) {
	// a wedged controller handler: the request must fail at the client
	// deadline, well before the handler would ever answer
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		<-req.Context().Done()
	}))
	defer srv.Close()

	port := strings.TrimPrefix(srv.URL, "http://")
	t.Setenv("UI_PORT", port)

	saved := apiHTTPClient.Timeout
	apiHTTPClient.Timeout = 150 * time.Millisecond
	defer func() { apiHTTPClient.Timeout = saved }()

	r := &regenerator{}
	start := time.Now()
	_, err := r.apiGet("/version")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a wedged request must fail with the client deadline")
	}
	if elapsed > 10*time.Second {
		t.Fatalf("wedged request waited too long: %v", elapsed)
	}
}

// --------------------------------------------------------------------------
// Boot validation: build validates the composed config before committing
// retention; a rejected candidate emits the fallback and keeps the previous
// last-good content. A confirmed removal purges retention immediately.
// --------------------------------------------------------------------------

func newBuildFixture(t *testing.T) (dir, tplPath, cachePath string) {
	t.Helper()
	dir = t.TempDir()
	tplPath = filepath.Join(dir, "template.yaml")
	tplBytes := []byte("proxy-providers:\n" +
		"$PROVIDERS_BLOCK\n" +
		"proxy-groups:\n" +
		"  - name: SELECTOR\n" +
		"    type: select\n" +
		"    proxies: [DIRECT]\n" +
		"$SUBPOLICY_GROUPS\n" +
		"\n" +
		"$SUBPOLICY_BLOCK\n")
	if err := os.WriteFile(tplPath, tplBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROVIDERS_BLOCK", "  SUB1:\n    type: http\n    url: \"https://panel.example.com/sub1\"\n    interval: 3600")
	t.Setenv("PROVIDERS_LIST", "      - SUB1\n")
	cachePath = sub1CachePath(dir)
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, tplPath, cachePath
}

func writeCache(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runBuildFixture(t *testing.T, dir, tplPath, outDir, testBin string) int {
	t.Helper()
	return runBuild([]string{
		"-template", tplPath,
		"-workdir", dir,
		"-config-name", "config.yaml",
		"-out", outDir,
		"-test-bin", testBin,
	})
}

func TestRunBuildRetainsOnlyAfterValidation(t *testing.T) {
	dir, tplPath, cache := newBuildFixture(t)
	out := filepath.Join(dir, "out")
	witness := filepath.Join(dir, "validated.yaml")
	accept := filepath.Join(dir, "accept-mihomo")
	if err := os.WriteFile(accept, []byte("#!/bin/sh\ncp \"$5\" \""+witness+"\" || exit 1\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	reject := filepath.Join(dir, "reject-mihomo")
	if err := os.WriteFile(reject, []byte("#!/bin/sh\necho 'synthetic validation rejection' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	mustPlan := func(pred func(retentionPlan) bool, label string) retentionPlan {
		t.Helper()
		plan, ok := loadRetentionPlan(out)
		if !ok {
			t.Fatalf("%s: no deferred retention plan", label)
		}
		if !pred(plan) {
			t.Fatalf("%s: unexpected plan content=%v purge=%v", label, plan.content, plan.purge)
		}
		return plan
	}

	goodA := "rules:\n  - DOMAIN,a.test,REJECT\n  - MATCH,DIRECT\n"
	writeCache(t, cache, goodA)
	// first-ever candidate rejected: fallback, no plan, no retention
	if code := runBuildFixture(t, dir, tplPath, out, reject); code == 0 {
		t.Fatal("rejected first candidate must exit nonzero")
	}
	assertDefaultFragment(t, out)
	if _, ok := retainedLastGood(out, "SUB1", testSUB1URL); ok {
		t.Fatal("a rejected first candidate must not retain anything")
	}
	if _, ok := loadRetentionPlan(out); ok {
		t.Fatal("a rejected first candidate must not leave a deferred plan")
	}
	if code := runBuildFixture(t, dir, tplPath, out, accept); code != 0 {
		t.Fatalf("healthy build must succeed, got %d", code)
	}
	if _, ok := retainedLastGood(out, "SUB1", testSUB1URL); ok {
		t.Fatal("build must not advance last-good before controller activation")
	}
	planA := mustPlan(func(p retentionPlan) bool {
		return string(p.content["SUB1"].Content) == goodA && len(p.purge) == 0
	}, "A")
	if validated := fileBytes(t, witness); !strings.Contains(validated, "MATCH,ROUTING") || !strings.Contains(validated, "sub-rules:") {
		t.Fatalf("the validated candidate must be the composed dispatcher config:\n%s", validated)
	}
	planA.commit()
	if got, ok := retainedLastGood(out, "SUB1", testSUB1URL); !ok || string(got) != goodA {
		t.Fatal("committing the validated plan must write A")
	}

	// a fresh mapping whose composed config is rejected must not replace A
	// and must clear the candidate plan
	goodB := "rules:\n  - DOMAIN,b.test,REJECT\n  - MATCH,DIRECT\n"
	writeCache(t, cache, goodB)
	if code := runBuildFixture(t, dir, tplPath, out, reject); code == 0 {
		t.Fatal("rejected composed config must exit nonzero")
	}
	assertDefaultFragment(t, out)
	if got, ok := retainedLastGood(out, "SUB1", testSUB1URL); !ok || string(got) != goodA {
		t.Fatalf("a rejected candidate must not replace the previous last-good content, got %q", got)
	}
	if _, ok := loadRetentionPlan(out); ok {
		t.Fatal("a rejected candidate must not leave a deferred plan")
	}

	// a later accepted B replaces A only after the plan is committed
	if code := runBuildFixture(t, dir, tplPath, out, accept); code != 0 {
		t.Fatalf("accepted B must succeed, got %d", code)
	}
	planB := mustPlan(func(p retentionPlan) bool {
		return string(p.content["SUB1"].Content) == goodB
	}, "B")
	if got, ok := retainedLastGood(out, "SUB1", testSUB1URL); !ok || string(got) != goodA {
		t.Fatal("B must remain deferred until activation evidence")
	}
	planB.commit()
	if got, ok := retainedLastGood(out, "SUB1", testSUB1URL); !ok || string(got) != goodB {
		t.Fatal("the validated B content must become the new last-good content after commit")
	}

	// a successful fetch without rules defers the purge in the boot plan
	writeCache(t, cache, "proxies:\n  - {name: Finland, type: vless}\n")
	if code := runBuildFixture(t, dir, tplPath, out, accept); code != 0 {
		t.Fatalf("rules removal must build cleanly, got %d", code)
	}
	planPurge := mustPlan(func(p retentionPlan) bool {
		return len(p.content) == 0 && len(p.purge) == 1 && p.purge[0] == "SUB1"
	}, "removal")
	if got, ok := retainedLastGood(out, "SUB1", testSUB1URL); !ok || string(got) != goodB {
		t.Fatal("rules removal must not purge before activation evidence")
	}
	planPurge.commit()
	if _, ok := retainedLastGood(out, "SUB1", testSUB1URL); ok {
		t.Fatal("committing the removal plan must purge the retained content")
	}

	// after the removal a fresh import error must keep nothing (no resurrection)
	writeCache(t, cache, "rules:\n  - DOMAIN,x.test,NOSUCH\n")
	runBuildFixture(t, dir, tplPath, out, accept)
	if _, ok := retainedLastGood(out, "SUB1", testSUB1URL); ok {
		t.Fatal("a later import error must not resurrect the purged retention")
	}
	assertDefaultFragment(t, out)
}

// --------------------------------------------------------------------------
// Transactional activation: the active config file stays byte-identical until
// the staged candidate was accepted by PUT /configs; the next successful
// cycle converges. Retention is committed only after activation.
// --------------------------------------------------------------------------

func TestReloadFailureLeavesActiveConfigUntouched(t *testing.T) {
	dir, tplPath, cache := newBuildFixture(t)
	writeCache(t, cache, "rules:\n  - DOMAIN,x.test,REJECT\n  - MATCH,DIRECT\n")
	cfgPath := filepath.Join(dir, "config.yaml")
	previous := "placeholder: previous\n"
	if err := os.WriteFile(cfgPath, []byte(previous), 0o644); err != nil {
		t.Fatal(err)
	}

	var fail = true
	var putPaths []string
	var stagedContent []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPut || req.URL.Path != "/configs" {
			http.NotFound(w, req)
			return
		}
		var payload struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		putPaths = append(putPaths, payload.Path)
		if fail {
			http.Error(w, "synthetic controller rejection", http.StatusInternalServerError)
			return
		}
		buf, err := os.ReadFile(payload.Path)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		stagedContent = buf
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	t.Setenv("UI_PORT", srv.URL[strings.LastIndex(srv.URL, ":")+1:])

	opts := newOptions()
	opts.workdir = dir
	opts.configName = "config.yaml"
	opts.outDir = filepath.Join(dir, ".subpolicy")
	opts.template = tplPath
	opts.noValidate = true
	opts.noApply = false
	r := &regenerator{opts: opts, warnedFile: map[string]bool{}}

	if err := r.regenCycle(); err == nil {
		t.Fatal("a rejected PUT must surface as a cycle error")
	} else if !strings.Contains(err.Error(), "reload staged config") {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := fileBytes(t, cfgPath); got != previous {
		t.Fatalf("failed reload must leave the active file byte-identical\n--- want ---\n%s\n--- got ---\n%s", previous, got)
	}
	if _, ok := retainedLastGood(opts.outDir, "SUB1", testSUB1URL); ok {
		t.Fatal("failed activation must not commit retention")
	}
	for _, path := range putPaths {
		if path == cfgPath {
			t.Fatalf("must never point Mihomo at the canonical config before acceptance: %q", path)
		}
	}

	fail = false
	if err := r.regenCycle(); err != nil {
		t.Fatalf("next successful cycle must converge: %v", err)
	}
	active := fileBytes(t, cfgPath)
	if !strings.Contains(active, "MATCH,ROUTING") {
		t.Fatalf("successful cycle must activate the candidate:\n%s", active)
	}
	if string(stagedContent) != active {
		t.Fatalf("PUT must have loaded exactly the bytes that become active\n--- staged ---\n%s\n--- active ---\n%s", stagedContent, active)
	}
	if _, ok := retainedLastGood(opts.outDir, "SUB1", testSUB1URL); !ok {
		t.Fatal("retention must be committed after successful activation")
	}
	if len(putPaths) < 2 || putPaths[len(putPaths)-1] == cfgPath {
		t.Fatalf("expected a successful staged PUT, got %v", putPaths)
	}
}

// --------------------------------------------------------------------------
// A wedged `mihomo -t` must be killed at the bounded validation deadline and
// reported through the ordinary rejection error.
// --------------------------------------------------------------------------

func TestValidateKillsSlowTestBinary(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "slow-mihomo")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(dir, "candidate.yaml")
	if err := os.WriteFile(candidate, []byte("rules: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := validationTimeoutOverride
	validationTimeoutOverride = 150 * time.Millisecond
	defer func() { validationTimeoutOverride = old }()

	start := time.Now()
	_, err := validateConfig(bin, dir, candidate)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a slow validation binary must fail the deadline")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("deadline must surface as a timeout error, got %v", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("validation ran past its deadline: %v", elapsed)
	}
}

// --------------------------------------------------------------------------
// API unavailable != pool dead: a failed provider-status read must not make
// the controller switch the live selection away. The note is deduplicated and
// the next readable cycle resumes normal evaluation.
// --------------------------------------------------------------------------

func TestProviderAPIErrorKeepsSelection(t *testing.T) {
	stateDir := t.TempDir()
	if err := saveSelectionState(stateDir, selectionRecord{
		Applied: "ROUTING SUB1", Mode: "manual", Provider: "SUB1",
	}); err != nil {
		t.Fatal(err)
	}
	var puts int
	var failRead = true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/proxies/ROUTING":
			_, _ = w.Write([]byte(`{"now":"ROUTING SUB1","all":["ROUTING SUB1","ROUTING SUB2"]}`))
		case req.Method == http.MethodGet && req.URL.Path == "/providers/proxies/SUB1":
			if failRead {
				http.Error(w, "synthetic API outage", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"name":"SUB1","proxies":[{"name":"a","alive":true,"history":[{"delay":100}]}]}`))
		case req.Method == http.MethodGet && req.URL.Path == "/providers/proxies/SUB2":
			_, _ = w.Write([]byte(`{"name":"SUB2","proxies":[{"name":"b","alive":true,"history":[{"delay":5}]}]}`))
		case req.Method == http.MethodPut:
			puts++
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()
	t.Setenv("UI_PORT", srv.URL[strings.LastIndex(srv.URL, ":")+1:])

	logFile := captureLogf(t)
	r := &regenerator{
		opts:          options{outDir: stateDir},
		poolLastGood:  map[string]poolStatus{},
		poolLastAlive: map[string]int{},
	}
	for i := 0; i < 2; i++ {
		if err := r.selectionCycle(); err != nil {
			t.Fatalf("cycle %d: API errors must not fail the selection cycle: %v", i+1, err)
		}
	}
	if puts != 0 {
		t.Fatalf("a failed provider read must not drive a selection change, got %d PUTs", puts)
	}
	note := "provider SUB1 status is unreadable (API unavailable)"
	if got := strings.Count(fileBytes(t, logFile), note); got != 1 {
		t.Fatalf("steady-state API failure must be logged once, got %d\n%s", got, fileBytes(t, logFile))
	}
	if rec := loadSelectionState(stateDir); rec.Applied != "ROUTING SUB1" || rec.Mode != "manual" {
		t.Fatalf("selection state must stay untouched: %+v", rec)
	}

	failRead = false
	if err := r.selectionCycle(); err != nil {
		t.Fatalf("readable cycle: %v", err)
	}
	if puts != 0 {
		t.Fatalf("sticky live manual selection must not be overridden, got %d PUTs", puts)
	}
	if r.lastPoolError != "" {
		t.Fatalf("a readable cycle must reset the dedupe memory, got %q", r.lastPoolError)
	}
}

// --------------------------------------------------------------------------
// The watch loop re-reads a changed template and stops managing it when the
// fresh content no longer carries both markers.
// --------------------------------------------------------------------------

func TestWatchReloadsTemplateAndStopsOnMarkerRemoval(t *testing.T) {
	r, _, _ := newGateRegenerator(t)
	tmpPath := r.opts.configPath() + ".subpolicy-tmp"

	// first cycle reads the on-disk template and writes the candidate
	if err := r.regenCycle(); err != nil {
		t.Fatalf("cycle 1: %v", err)
	}
	if got := fileBytes(t, tmpPath); !strings.Contains(got, "proxy-providers:") {
		t.Fatalf("cycle 1 must generate from the template:\n%s", got)
	}

	// template content changes: the next full cycle must use the new bytes
	fresh := []byte("mixed-port: 1234\nproxy-providers:\n" +
		"  SUB1:\n" +
		"    type: http\n" +
		"    url: https://panel.example.com/sub1\n" +
		"$SUBPOLICY_GROUPS\n" +
		"$SUBPOLICY_BLOCK\n")
	if err := os.WriteFile(r.opts.template, fresh, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.regenCycle(); err != nil {
		t.Fatalf("cycle 2: %v", err)
	}
	if got := fileBytes(t, tmpPath); !strings.Contains(got, "mixed-port: 1234") {
		t.Fatalf("a changed template must be re-read on the next cycle:\n%s", got)
	}

	// markers removed: management stops with a single loud line
	logFile := captureLogf(t)
	if err := os.WriteFile(r.opts.template, []byte("mixed-port: 9999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.regenCycle(); err != nil {
		t.Fatalf("marker removal must stop without error: %v", err)
	}
	if !r.stopped {
		t.Fatal("marker removal must stop the watch loop")
	}
	note := "no longer carries the $SUBPOLICY_BLOCK/$SUBPOLICY_GROUPS markers"
	if got := strings.Count(fileBytes(t, logFile), note); got != 1 {
		t.Fatalf("marker removal must be logged exactly once, got %d\n%s", got, fileBytes(t, logFile))
	}
	if err := r.regenCycle(); err != nil {
		t.Fatalf("stopped regenerator must stay quiet: %v", err)
	}
	if got := strings.Count(fileBytes(t, logFile), note); got != 1 {
		t.Fatalf("stopped regenerator must not log again, got %d", got)
	}
}

// A validation rejection in the watcher must keep the previous last-good
// content and leave the active config untouched (no retention from invalid B).
func TestWatcherValidationRejectionKeepsRetention(t *testing.T) {
	dir, tplPath, cache := newBuildFixture(t)
	goodA := "rules:\n  - DOMAIN,a.test,REJECT\n  - MATCH,DIRECT\n"
	writeCache(t, cache, "rules:\n  - DOMAIN,b.test,REJECT\n  - MATCH,DIRECT\n")
	cfgPath := filepath.Join(dir, "config.yaml")
	previous := "placeholder: previous\n"
	if err := os.WriteFile(cfgPath, []byte(previous), 0o644); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(dir, ".subpolicy")
	retainLastGood(outDir, "SUB1", providerURLHash(testSUB1URL), []byte(goodA))
	reject := filepath.Join(dir, "reject-mihomo")
	if err := os.WriteFile(reject, []byte("#!/bin/sh\necho 'synthetic rejection' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	opts := newOptions()
	opts.workdir = dir
	opts.configName = "config.yaml"
	opts.outDir = outDir
	opts.template = tplPath
	opts.noValidate = false
	opts.noApply = false
	opts.testBin = reject
	r := &regenerator{opts: opts, warnedFile: map[string]bool{}}
	if err := r.regenCycle(); err != nil {
		t.Fatalf("validation rejection must be non-fatal: %v", err)
	}
	if got := fileBytes(t, cfgPath); got != previous {
		t.Fatalf("rejected candidate must not touch the active config:\n%s", got)
	}
	if got, ok := retainedLastGood(outDir, "SUB1", testSUB1URL); !ok || string(got) != goodA {
		t.Fatalf("rejected candidate must not replace last-good A, got %q", got)
	}
	if _, err := os.Stat(cfgPath + ".subpolicy-tmp"); err == nil {
		t.Fatal("rejected candidate file must be removed")
	}
}

// The watcher may start before the core. A deferred boot plan must not be
// committed (and the generated==current path must not settle) until the local
// controller API actually answers.
func TestWatchCommitsBootPlanOnlyAfterAPISuccess(t *testing.T) {
	dir, tplPath, cache := newBuildFixture(t)
	outDir := filepath.Join(dir, ".subpolicy")
	accept := filepath.Join(dir, "accept-mihomo")
	if err := os.WriteFile(accept, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	good := "rules:\n  - DOMAIN,x.test,REJECT\n  - MATCH,DIRECT\n"
	writeCache(t, cache, good)
	if code := runBuildFixture(t, dir, tplPath, outDir, accept); code != 0 {
		t.Fatalf("healthy build: %d", code)
	}
	if _, ok := loadRetentionPlan(outDir); !ok {
		t.Fatal("build must persist the deferred plan")
	}
	if _, ok := retainedLastGood(outDir, "SUB1", testSUB1URL); ok {
		t.Fatal("build must not commit last-good")
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("placeholder: previous\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var apiUp bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/version" {
			http.NotFound(w, req)
			return
		}
		if !apiUp {
			http.Error(w, "controller starting", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	t.Setenv("UI_PORT", srv.URL[strings.LastIndex(srv.URL, ":")+1:])

	opts := newOptions()
	opts.workdir = dir
	opts.configName = "config.yaml"
	opts.outDir = outDir
	opts.template = tplPath
	opts.noValidate = true
	opts.noApply = true
	r := &regenerator{opts: opts, warnedFile: map[string]bool{}}

	if err := r.cycle(); err != nil {
		t.Fatalf("API-down cycle must be a quiet wait: %v", err)
	}
	if _, ok := retainedLastGood(outDir, "SUB1", testSUB1URL); ok {
		t.Fatal("last-good must not advance before the API answers")
	}
	if _, ok := loadRetentionPlan(outDir); !ok {
		t.Fatal("the plan must survive an API-down cycle")
	}

	apiUp = true
	if err := r.cycle(); err != nil {
		t.Fatalf("API-up cycle: %v", err)
	}
	if got, ok := retainedLastGood(outDir, "SUB1", testSUB1URL); !ok || string(got) != good {
		t.Fatal("the boot plan must commit on the first successful API read")
	}
	if _, ok := loadRetentionPlan(outDir); ok {
		t.Fatal("a committed boot plan must be removed")
	}
}

// N4: the initial template read must pair bytes with the stat identity they
// were read under, retrying when a rewrite lands between the two stats.
func TestReadTemplateStableRetriesMismatchedStat(t *testing.T) {
	oldRead, oldStat := templateReadFile, templateStat
	t.Cleanup(func() { templateReadFile, templateStat = oldRead, oldStat })

	reads, stats := 0, 0
	templateReadFile = func(string) ([]byte, error) {
		reads++
		return []byte("stable-content"), nil
	}
	templateStat = func(string) fileKey {
		stats++
		if stats == 1 {
			return fileKey{size: 1}
		}
		return fileKey{size: 2}
	}
	buf, key, err := readTemplateStable("template.yaml")
	if err != nil {
		t.Fatalf("second stable attempt must succeed: %v", err)
	}
	if string(buf) != "stable-content" || key.size != 2 {
		t.Fatalf("unexpected pairing: %q %+v", buf, key)
	}
	if reads != 2 || stats != 4 {
		t.Fatalf("expected one retry, reads=%d stats=%d", reads, stats)
	}

	// persistent churn surfaces as an error instead of a stale pairing
	stats = 0
	templateStat = func(string) fileKey {
		stats++
		return fileKey{size: int64(stats%2 + 1)}
	}
	if _, _, err := readTemplateStable("template.yaml"); err == nil ||
		!strings.Contains(err.Error(), "kept changing") {
		t.Fatalf("persistent churn must fail clearly, got %v", err)
	}
}

// The generated==current shortcut must not settle or advance retention while
// the watcher has no activation evidence yet.
func TestEqualConfigWaitsForActivation(t *testing.T) {
	r, dir, tplBytes := newGateRegenerator(t)
	providers, env, err := shapeAState(tplBytes)
	if err != nil {
		t.Fatalf("shape A: %v", err)
	}
	frag, _ := buildFragmentState(env, providers, readCaches(dir, providers), r.opts.outDir)
	generated, err := r.generate(tplBytes, frag)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.opts.configPath(), generated, 0o644); err != nil {
		t.Fatal(err)
	}
	plan := retentionPlan{stateDir: r.opts.outDir, content: map[string]retentionEntry{"SUB1": {URLHash: providerURLHash(testSUB1URL), Content: []byte("candidate")}}}
	snap := r.regenSnapshot(providers)

	if err := r.applyFragment(tplBytes, generated, snap, frag, plan); err != nil {
		t.Fatalf("pre-activation equal config: %v", err)
	}
	if _, ok := retainedLastGood(r.opts.outDir, "SUB1", testSUB1URL); ok {
		t.Fatal("equal generated==current must not commit retention before activation")
	}
	if r.regenSettled {
		t.Fatal("equal generated==current must not settle before activation")
	}

	r.activated = true
	if err := r.applyFragment(tplBytes, generated, snap, frag, plan); err != nil {
		t.Fatalf("post-activation equal config: %v", err)
	}
	if got, ok := retainedLastGood(r.opts.outDir, "SUB1", testSUB1URL); !ok || string(got) != "candidate" {
		t.Fatal("post-activation equal config must renew retention")
	}
}

// F4: build-level composition decision. A template with a local
// rule-providers section plus a subscription importing rule-providers must
// fall back to the default rules block (one top-level key) and log the reason.
func TestBuildRejectsImportedRuleProvidersBesideLocalSection(t *testing.T) {
	dir, tplPath, cache := newBuildFixture(t)
	tpl := "proxy-providers:\n" +
		"$PROVIDERS_BLOCK\n" +
		"proxy-groups:\n" +
		"  - name: SELECTOR\n" +
		"    type: select\n" +
		"    proxies: [DIRECT]\n" +
		"rule-providers:\n" +
		"  local-ads:\n" +
		"    type: http\n" +
		"    behavior: domain\n" +
		"    url: https://example.com/local.yaml\n" +
		"$SUBPOLICY_GROUPS\n" +
		"\n" +
		"$SUBPOLICY_BLOCK\n"
	if err := os.WriteFile(tplPath, []byte(tpl), 0o644); err != nil {
		t.Fatal(err)
	}
	writeCache(t, cache, "rules:\n  - RULE-SET,ads,REJECT\n  - MATCH,DIRECT\nrule-providers:\n  ads:\n    behavior: domain\n    url: https://example.com/ads.yaml\n")
	accept := filepath.Join(dir, "accept-mihomo")
	if err := os.WriteFile(accept, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	logFile := captureLogf(t)
	if code := runBuildFixture(t, dir, tplPath, out, accept); code != 0 {
		t.Fatalf("policy rejection must degrade, not fail the build: %d", code)
	}
	assertDefaultFragment(t, out)
	if log := fileBytes(t, logFile); !strings.Contains(log, "local rule-providers section") {
		t.Fatalf("the duplicate-section rejection must be loud:\n%s", log)
	}
	block := fileBytes(t, filepath.Join(out, "block"))
	groups := fileBytes(t, filepath.Join(out, "groups"))
	composed, err := runGenerate(os.Environ(), []byte(tpl), block, groups)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(composed), "\nrule-providers:"); n != 1 {
		t.Fatalf("composed config must keep exactly one top-level rule-providers key, got %d\n%s", n, composed)
	}
}

// F5: transient template churn at startup retries instead of killing the
// watcher permanently.
func TestInitialTemplateReadRetriesOnChurn(t *testing.T) {
	oldRead, oldStat := templateReadFile, templateStat
	t.Cleanup(func() { templateReadFile, templateStat = oldRead, oldStat })
	templateStat = func(string) fileKey { return fileKey{exists: true} }
	reads := 0
	templateReadFile = func(string) ([]byte, error) {
		reads++
		if reads < 3 {
			return nil, errors.New("simulated churn")
		}
		return []byte("$SUBPOLICY_GROUPS\n$SUBPOLICY_BLOCK\n"), nil
	}
	logFile := captureLogf(t)
	buf, key := readInitialTemplate("template.yaml", time.Millisecond)
	if reads != 3 {
		t.Fatalf("expected two retries, got %d reads", reads)
	}
	if !markerSet(buf) || !bytes.Contains(buf, []byte("$SUBPOLICY_GROUPS")) || !key.exists {
		t.Fatalf("stable template not returned: %q %+v", buf, key)
	}
	if got := strings.Count(fileBytes(t, logFile), "not readable/stable yet"); got != 2 {
		t.Fatalf("each retry must be logged, got %d:\n%s", got, fileBytes(t, logFile))
	}
}

// F2: hardcoded HTTP providers in the template must enable the same
// build/watch feature as $PROVIDERS_BLOCK providers: the watcher starts (the
// entrypoint condition no longer checks PROVIDERS_BLOCK) and commits the boot
// plan after the API answers.
func TestWatchCommitsPlanWithHardcodedProvider(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PROVIDERS_BLOCK", "")
	t.Setenv("PROVIDERS_LIST", "")
	tpl := "proxy-providers:\n" +
		"  SUB1:\n" +
		"    type: http\n" +
		"    url: \"https://panel.example.com/sub1\"\n" +
		"    interval: 3600\n" +
		"proxy-groups:\n" +
		"  - name: SELECTOR\n" +
		"    type: select\n" +
		"    proxies: [DIRECT]\n" +
		"$SUBPOLICY_GROUPS\n" +
		"\n" +
		"$SUBPOLICY_BLOCK\n"
	tplPath := filepath.Join(dir, "template.yaml")
	if err := os.WriteFile(tplPath, []byte(tpl), 0o644); err != nil {
		t.Fatal(err)
	}
	cache := sub1CachePath(dir)
	if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
		t.Fatal(err)
	}
	good := "rules:\n  - DOMAIN,x.test,REJECT\n  - MATCH,DIRECT\n"
	writeCache(t, cache, good)
	accept := filepath.Join(dir, "accept-mihomo")
	if err := os.WriteFile(accept, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(dir, ".subpolicy")
	if code := runBuildFixture(t, dir, tplPath, outDir, accept); code != 0 {
		t.Fatalf("hardcoded-provider build: %d", code)
	}
	if _, ok := loadRetentionPlan(outDir); !ok {
		t.Fatal("hardcoded-provider build must persist the deferred plan")
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("placeholder: previous\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/version" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, req)
	}))
	defer srv.Close()
	t.Setenv("UI_PORT", srv.URL[strings.LastIndex(srv.URL, ":")+1:])
	opts := newOptions()
	opts.workdir = dir
	opts.configName = "config.yaml"
	opts.outDir = outDir
	opts.template = tplPath
	opts.noValidate = true
	opts.noApply = true
	r := &regenerator{opts: opts, warnedFile: map[string]bool{}}
	if err := r.cycle(); err != nil {
		t.Fatalf("hardcoded-provider watch cycle: %v", err)
	}
	if got, ok := retainedLastGood(outDir, "SUB1", testSUB1URL); !ok || string(got) != good {
		t.Fatal("the plan must commit after the API answers for hardcoded providers")
	}
}

// F7: a failed retention commit keeps the plan and does not claim success;
// the next successful attempt commits and logs.
func TestEnsureActivatedCommitFailureKeepsPlan(t *testing.T) {
	stateDir := t.TempDir()
	// A file where the lastgood directory must be makes MkdirAll fail while
	// the plan file itself stays readable.
	if err := os.WriteFile(filepath.Join(stateDir, lastGoodDirName), []byte("not-a-dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan := retentionPlan{stateDir: stateDir, content: map[string]retentionEntry{"SUB1": {URLHash: providerURLHash(testSUB1URL), Content: []byte("candidate")}}}
	if err := plan.save(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/version" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, req)
	}))
	defer srv.Close()
	t.Setenv("UI_PORT", srv.URL[strings.LastIndex(srv.URL, ":")+1:])

	logFile := captureLogf(t)
	r := &regenerator{opts: options{outDir: stateDir}}
	active, err := r.ensureActivated()
	if err == nil || !strings.Contains(err.Error(), "commit deferred retention plan") {
		t.Fatalf("failed commit must surface as an error, got active=%v err=%v", active, err)
	}
	if active || r.activated {
		t.Fatal("activation must not be claimed when the plan commit failed")
	}
	if _, ok := loadRetentionPlan(stateDir); !ok {
		t.Fatal("the plan must be kept for retry")
	}
	if got := strings.Count(fileBytes(t, logFile), "committed the deferred boot plan"); got != 0 {
		t.Fatalf("failed commit must not log success, got %d", got)
	}

	if err := os.Remove(filepath.Join(stateDir, lastGoodDirName)); err != nil {
		t.Fatal(err)
	}
	active, err = r.ensureActivated()
	if err != nil || !active {
		t.Fatalf("retry must succeed: active=%v err=%v", active, err)
	}
	if _, ok := loadRetentionPlan(stateDir); ok {
		t.Fatal("successful commit must remove the plan")
	}
	if got, ok := retainedLastGood(stateDir, "SUB1", testSUB1URL); !ok || string(got) != "candidate" {
		t.Fatal("retry must write the retained content")
	}
	if got := strings.Count(fileBytes(t, logFile), "committed the deferred boot plan"); got != 1 {
		t.Fatalf("successful commit must log once, got %d", got)
	}
}

// P1-3: readCaches distinguishes absent, empty, unreadable and usable caches.
func TestReadCachesStates(t *testing.T) {
	dir := t.TempDir()
	pv := httpProvider{name: "SUB1", url: testSUB1URL}
	cache := providerCachePath(dir, pv)
	if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := readCaches(dir, []httpProvider{pv})["SUB1"].state; got != cacheAbsent {
		t.Fatalf("absent cache state = %v", got)
	}
	if err := os.WriteFile(cache, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readCaches(dir, []httpProvider{pv})["SUB1"].state; got != cacheEmpty {
		t.Fatalf("empty cache state = %v", got)
	}
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := readCaches(dir, []httpProvider{pv})["SUB1"].state; got != cacheUnreadable {
		t.Fatalf("directory cache state = %v", got)
	}
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, []byte("rules:\n  - MATCH,DIRECT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readCaches(dir, []httpProvider{pv})["SUB1"].state; got != cacheOK {
		t.Fatalf("usable cache state = %v", got)
	}
}

// P1-4: providerPool wires the per-provider health-check URL into the API
// view; an empty Shape A URL falls back to the API's own testUrl.
func TestProviderPoolUsesHealthCheckURL(t *testing.T) {
	body := `{"name":"SUB1","testUrl":"https://hc.example/api","proxies":[
		{"name":"a","alive":true,"history":[{"delay":10}],"extra":{"https://hc.example/shape":{"alive":false}}},
		{"name":"b","alive":true,"history":[{"delay":10}],"extra":{"https://hc.example/shape":{"alive":true,"history":[{"delay":40}]}}}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	t.Setenv("UI_PORT", srv.URL[strings.LastIndex(srv.URL, ":")+1:])
	r := &regenerator{}
	st, err := r.providerPool("SUB1", "https://hc.example/shape")
	if err != nil {
		t.Fatal(err)
	}
	if st.Alive != 1 || st.Best != 40 {
		t.Fatalf("Shape A hc URL must select extra state: %+v", st)
	}
	st, err = r.providerPool("SUB1", "")
	if err != nil {
		t.Fatal(err)
	}
	if st.Alive != 2 || st.Best != 10 {
		t.Fatalf("missing Shape A URL must fall back to API testUrl: %+v", st)
	}
}

// Y5: a template with its own top-level proxies section cannot receive the
// dispatcher proxies block (duplicate key). The policy is rejected at build
// time and the default rules block keeps the file authoritative.
func TestBuildRejectsLocalProxiesSection(t *testing.T) {
	dir, tplPath, cache := newBuildFixture(t)
	tpl := "proxy-providers:\n" +
		"$PROVIDERS_BLOCK\n" +
		"proxies:\n" +
		"  - name: LOCAL-ONE\n" +
		"    type: vless\n" +
		"    server: 127.0.0.1\n" +
		"    port: 443\n" +
		"    uuid: 00000000-0000-0000-0000-000000000001\n" +
		"proxy-groups:\n" +
		"  - name: SELECTOR\n" +
		"    type: select\n" +
		"    proxies: [LOCAL-ONE]\n" +
		"$SUBPOLICY_GROUPS\n" +
		"\n" +
		"$SUBPOLICY_BLOCK\n"
	if err := os.WriteFile(tplPath, []byte(tpl), 0o644); err != nil {
		t.Fatal(err)
	}
	writeCache(t, cache, "rules:\n  - DOMAIN,x.test,REJECT\n  - MATCH,DIRECT\n")
	accept := filepath.Join(dir, "accept-mihomo")
	if err := os.WriteFile(accept, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	logFile := captureLogf(t)
	if code := runBuildFixture(t, dir, tplPath, out, accept); code != 0 {
		t.Fatalf("policy rejection must degrade, not fail the build: %d", code)
	}
	assertDefaultFragment(t, out)
	if log := fileBytes(t, logFile); !strings.Contains(log, "local proxies section") {
		t.Fatalf("local-proxies rejection must be loud:\n%s", log)
	}
	composed, err := runGenerate(os.Environ(), []byte(tpl), fileBytes(t, filepath.Join(out, "block")), fileBytes(t, filepath.Join(out, "groups")))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(composed), "\nproxies:"); n != 1 {
		t.Fatalf("composed config must keep exactly one top-level proxies key, got %d\n%s", n, composed)
	}
}

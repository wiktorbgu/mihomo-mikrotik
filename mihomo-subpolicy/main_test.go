package main

import (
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
	r, dir, tplBytes := newGateRegenerator(t)
	tmpPath := r.opts.configPath() + ".subpolicy-tmp"
	tmpMtime := func() (int64, bool) {
		st, err := os.Stat(tmpPath)
		if err != nil {
			return 0, false
		}
		return st.ModTime().UnixNano(), true
	}

	// cycle 1: first full cycle (Shape A, no cache yet) writes the candidate
	if err := r.regenCycle(tplBytes); err != nil {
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
	if err := r.regenCycle(tplBytes); err != nil {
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
	if err := r.regenCycle(tplBytes); err != nil {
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
	if err := r.regenCycle(tplBytes); err != nil {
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
	if err := r.regenCycle(tplBytes); err != nil {
		t.Fatalf("cycle 5: %v", err)
	}
	if m5, _ := tmpMtime(); m5 == m3 {
		t.Fatal("template change must trigger a full cycle")
	}
}

// The candidate file content must track a cache-only mtime/size change even
// when bytes end up identical (probes the mtime+size granularity).
func TestRegenGateRunsOnMtimeOnlyChange(t *testing.T) {
	r, dir, tplBytes := newGateRegenerator(t)
	tmpPath := r.opts.configPath() + ".subpolicy-tmp"
	cache := sub1CachePath(dir)
	if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, []byte("rules:\n  - DOMAIN,x.test,REJECT\n  - MATCH,DIRECT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.regenCycle(tplBytes); err != nil {
		t.Fatalf("cycle 1: %v", err)
	}
	m1, ok := tmpMtimeAt(tmpPath)
	if !ok {
		t.Fatal("cycle 1 must write the candidate")
	}
	if err := r.regenCycle(tplBytes); err != nil {
		t.Fatalf("cycle 2: %v", err)
	}
	if m2, _ := tmpMtimeAt(tmpPath); m2 != m1 {
		t.Fatal("unchanged inputs must skip")
	}
	future := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(cache, future, future); err != nil {
		t.Fatal(err)
	}
	if err := r.regenCycle(tplBytes); err != nil {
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

	r, wdir, tplBytes := newGateRegenerator(t)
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
		if err := r.regenCycle(tplBytes); err != nil {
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
	if err := r.applyFragment(tplBytes, []byte(current), snap, fragment{}); err != nil {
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
	if err := r.applyFragment(tplBytes, []byte(current), snap, fragment{block: " \n"}); err != nil {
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
	healthy := buildFragment(env, providers, readCaches(wdir, providers), r.opts.outDir)
	if strings.TrimSpace(healthy.block) == "" {
		t.Fatalf("fixture must produce a healthy block: %q", healthy.block)
	}
	if err := r.applyFragment(tplBytes, []byte(current), snap, healthy); err != nil {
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
	if err := r.applyFragment(tplBytes, []byte(current), snap, fragment{}); err != nil {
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
	healthy := buildFragment(env, providers, readCaches(dir, providers), r.opts.outDir)
	if err := r.applyFragment(tplBytes, []byte(current), snap, healthy); err != nil {
		t.Fatalf("healthy apply: %v", err)
	}
	if err := r.applyFragment(tplBytes, []byte(current), snap, fragment{}); err != nil {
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
	if err := r.regenCycle(tplBytes); err != nil {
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

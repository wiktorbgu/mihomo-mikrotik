// Command subpolicy maintains routing policies that subscriptions carry in
// their existing proxy-provider fetches.
//
//	subpolicy build  - extract current policies into fragment files (boot)
//	subpolicy watch  - keep the generated config aligned with the provider
//	                   caches owned by the running Mihomo (no extra downloads)
//
// Both modes are marker-gated: they act only on templates that contain the
// $SUBPOLICY_BLOCK/$SUBPOLICY_GROUPS placeholders.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "build":
		os.Exit(runBuild(os.Args[2:]))
	case "watch":
		os.Exit(runWatch(os.Args[2:]))
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, "usage: subpolicy build|watch [flags]\n")
	os.Exit(2)
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "%s [subpolicy] %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
}

// --------------------------------------------------------------------------
// options
// --------------------------------------------------------------------------

type options struct {
	template   string
	workdir    string
	configName string
	outDir     string
	interval   time.Duration
	testBin    string
	noApply    bool
	noValidate bool // only for tests without the Mihomo binary
}

func newOptions() options {
	workdir := getenv("WORKDIR", "/etc/mihomo")
	configName := getenv("CONFIG", "default_config.yaml")
	return options{
		workdir:    workdir,
		configName: configName,
		outDir:     filepath.Join(workdir, ".subpolicy"),
		interval:   10 * time.Second,
		testBin:    "mihomo",
	}
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func (o *options) configPath() string {
	return filepath.Join(o.workdir, o.configName)
}

func (o *options) addFlags(fs *flag.FlagSet) {
	fs.StringVar(&o.template, "template", o.template, "template file (must contain the $SUBPOLICY_BLOCK marker)")
	fs.StringVar(&o.workdir, "workdir", o.workdir, "Mihomo home directory")
	fs.StringVar(&o.configName, "config-name", o.configName, "generated config file name")
	fs.StringVar(&o.outDir, "out", o.outDir, "fragment output directory (build)")
	fs.DurationVar(&o.interval, "interval", o.interval, "cache poll interval (watch)")
	fs.StringVar(&o.testBin, "test-bin", o.testBin, "Mihomo binary used for -t validation")
	fs.BoolVar(&o.noApply, "no-apply", false, "generate and validate, but never rename or PUT (tests)")
	fs.BoolVar(&o.noValidate, "no-validate", false, "skip mihomo -t (tests without a Mihomo binary)")
}

// --------------------------------------------------------------------------
// build mode: run once at container boot, before the entrypoint envsubst
// --------------------------------------------------------------------------

func runBuild(args []string) int {
	opts := newOptions()
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	opts.addFlags(fs)
	if fs.Parse(args) != nil {
		return 2
	}
	if opts.template == "" {
		logf("build needs -template (the template used by envsubst)")
		return 2
	}
	tplBytes, err := os.ReadFile(opts.template)
	if err != nil {
		return opts.degradedFallback(fmt.Sprintf("template %s not readable: %v", opts.template, err))
	}

	// Shape A (default block) fixes the stable name universe (template groups
	// + builtins + locally defined proxies) and the provider list without
	// masking name collisions with previously emitted policy artifacts.
	providers, env, err := shapeAState(tplBytes)
	if err != nil {
		return opts.degradedFallback(fmt.Sprintf("template state: %v", err))
	}
	caches := readCaches(opts.workdir, providers)
	frag, plan := buildBootFragment(env, providers, caches, opts.outDir)
	for _, n := range frag.notes {
		logf("%s", n)
	}

	if err := opts.validateComposed(tplBytes, frag); err != nil {
		return opts.degradedFallback(err.Error())
	}
	if err := os.MkdirAll(opts.outDir, 0o755); err != nil {
		return opts.degradedFallback(fmt.Sprintf("cannot create fragment dir %s: %v", opts.outDir, err))
	}
	if err := writeFragmentFiles(opts.outDir, frag); err != nil {
		return opts.degradedFallback(err.Error())
	}
	// Persist the retention plan; it is committed by the watcher only after
	// the entrypoint's final validation passed and the core answers the local
	// API (actual activation evidence).
	if err := plan.save(); err != nil {
		logf("cannot persist the deferred retention plan: %v", err)
		clearRetentionPlan(opts.outDir) // never let a stale plan commit
	}
	if len(frag.active) > 0 {
		logf("boot: subscription policies active: %s", strings.Join(frag.active, ","))
	}
	return 0
}

// validateComposed runs the same mihomo -t check as the watch path on the
// config the entrypoint will actually generate from this template and these
// fragments. -no-validate is the tests-only opt-out. No retained state is
// committed before this succeeds.
func (o *options) validateComposed(tplBytes []byte, frag fragment) error {
	if o.noValidate {
		return nil
	}
	composed, err := runGenerate(os.Environ(), tplBytes, frag.block, frag.groups)
	if err != nil {
		return fmt.Errorf("compose config for validation: %w", err)
	}
	if err := os.MkdirAll(o.outDir, 0o755); err != nil {
		return fmt.Errorf("cannot create fragment dir %s: %w", o.outDir, err)
	}
	tmp, err := os.CreateTemp(o.outDir, "build-candidate-*.yaml")
	if err != nil {
		return fmt.Errorf("write validation candidate: %w", err)
	}
	path := tmp.Name()
	if _, err := tmp.Write(composed); err != nil {
		_ = tmp.Close()
		_ = os.Remove(path)
		return fmt.Errorf("write validation candidate: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("write validation candidate: %w", err)
	}
	out, verr := validateConfig(o.testBin, o.workdir, path)
	_ = os.Remove(path)
	if verr != nil {
		return fmt.Errorf("validation rejected the composed config: %v%s", verr, tail(out, 2000))
	}
	logf("boot: composed config accepted by mihomo -t")
	return nil
}

// writeFragmentFiles writes the $SUBPOLICY_BLOCK/$SUBPOLICY_GROUPS fragment
// files that the entrypoint expands into the generated config.
func writeFragmentFiles(outDir string, frag fragment) error {
	blockPath := filepath.Join(outDir, "block")
	groupsPath := filepath.Join(outDir, "groups")
	if err := os.WriteFile(blockPath, []byte(frag.block), 0o644); err != nil {
		return fmt.Errorf("cannot write %s: %w", blockPath, err)
	}
	if err := os.WriteFile(groupsPath, []byte(frag.groups), 0o644); err != nil {
		return fmt.Errorf("cannot write %s: %w", groupsPath, err)
	}
	return nil
}

// degradedFallback is the boot degradation path for every `subpolicy build`
// failure: it still emits the unchanged default template rules block (the
// exact no-policy Shape A bytes), so a degraded boot keeps a working rules
// set instead of a rules-free (routing falls through to DIRECT) config. The
// failure stays loud: nonzero exit plus the logged cause.
func (o *options) degradedFallback(cause string) int {
	// A degraded boot must never advance retention: discard any plan from this
	// attempt and leave the previous last-good content untouched.
	clearRetentionPlan(o.outDir)
	fb := fragment{block: emitDefaultBlock()}
	if err := os.MkdirAll(o.outDir, 0o755); err == nil {
		if werr := writeFragmentFiles(o.outDir, fb); werr == nil {
			logf("build failed (%s); emitted default template rules fallback", cause)
			return 1
		}
	}
	logf("build failed (%s); fallback fragment could not be written to %s", cause, o.outDir)
	return 1
}

// shapeAState derives providers and local names from the default template
// expansion (no policy active).
func shapeAState(tplBytes []byte) ([]httpProvider, *envInfo, error) {
	shapeA, err := runGenerate(os.Environ(), tplBytes, emitDefaultBlock(), "")
	if err != nil {
		return nil, nil, fmt.Errorf("envsubst: %w", err)
	}
	env, err := loadEnvInfo(shapeA)
	if err != nil {
		return nil, nil, fmt.Errorf("shape A config: %w", err)
	}
	providers, err := httpProvidersFromBase(shapeA)
	if err != nil {
		return nil, nil, fmt.Errorf("providers: %w", err)
	}
	return providers, env, nil
}

func readCaches(workdir string, providers []httpProvider) map[string]cacheEntry {
	caches := map[string]cacheEntry{}
	for _, pv := range providers {
		path := providerCachePath(workdir, pv)
		buf, err := os.ReadFile(path)
		switch {
		case err == nil && len(bytes.TrimSpace(buf)) == 0:
			caches[pv.name] = cacheEntry{state: cacheEmpty}
		case err == nil:
			caches[pv.name] = cacheEntry{state: cacheOK, content: buf}
		case os.IsNotExist(err):
			caches[pv.name] = cacheEntry{state: cacheAbsent}
		default:
			caches[pv.name] = cacheEntry{state: cacheUnreadable, err: err}
		}
	}
	return caches
}

// --------------------------------------------------------------------------
// watch mode
// --------------------------------------------------------------------------

func runWatch(args []string) int {
	opts := newOptions()
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	opts.addFlags(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if opts.template == "" {
		opts.template = getenv("TEMPLATE_FILE", "")
	}
	if opts.template == "" {
		logf("watch needs -template or $TEMPLATE_FILE")
		return 2
	}
	tplBytes, tplKey := readInitialTemplate(opts.template, opts.interval)
	if !markerSet(tplBytes) || !bytes.Contains(tplBytes, []byte("$SUBPOLICY_GROUPS")) {
		logf("template %s misses the $SUBPOLICY_BLOCK/$SUBPOLICY_GROUPS markers; policies are not managed", opts.template)
		return 0
	}

	logf("watching provider caches every %s (config %s)", opts.interval, opts.configPath())
	r := &regenerator{
		opts:       opts,
		warnedFile: map[string]bool{},
		tplBytes:   tplBytes,
		tplKey:     tplKey,
	}
	for !r.stopped {
		if err := r.cycle(); err != nil {
			logf("cycle failed: %v", err)
		}
		if r.stopped {
			return 0
		}
		time.Sleep(opts.interval)
	}
	return 0
}

// markerSet reports whether the template carries the policy placeholders.
func markerSet(tplBytes []byte) bool {
	return bytes.Contains(tplBytes, []byte("$SUBPOLICY_BLOCK"))
}

type regenerator struct {
	opts             options
	lastFragment     string // digest last seen (change-detection for notes)
	selectorFails    int    // consecutive failed selector API reads (log dedupe)
	lastSelectorNote string // last selector note logged (dedupe steady-state lines)
	lastPoolError    string // last provider-status API error logged (dedupe)
	selCycleN        int    // selector evaluation counter (grace bookkeeping)
	poolLastGood     map[string]poolStatus
	poolLastAlive    map[string]int
	warnedFile       map[string]bool
	lastValidateNote string             // last "validation rejected" note logged (dedupe)
	lastEmptyFrag    string             // last empty-fragment refusal note logged (dedupe)
	regenStats       map[string]fileKey // stat identity of regen inputs at the last full cycle
	regenSettled     bool               // last full regen cycle left nothing to do
	tplBytes         []byte             // current template content (re-read on stat change)
	tplKey           fileKey            // stat identity matching tplBytes
	stopped          bool               // markers vanished from the template: stop managing
	activated        bool               // controller API answered: the core runs the validated config
	activationNote   string             // last "API not ready" note logged (dedupe)
	providerHC       map[string]string  // provider name -> health-check URL from Shape A
}

// cycle regenerates, validates and (when changed) activates the config once,
// then runs the ROUTING selection controller against the (possibly updated)
// active config. Regen and selection failures are reported independently.
func (r *regenerator) cycle() error {
	// The watcher starts before exec mihomo. Do not touch config/retention
	// until the local controller API proves the core is actually running the
	// validated boot config; commit the deferred boot retention plan then.
	active, err := r.ensureActivated()
	if err != nil {
		return err
	}
	if !active {
		return nil
	}
	regenErr := r.regenCycle()
	if r.stopped {
		return regenErr // the template no longer opts into subpolicy management
	}
	selErr := r.selectionCycle()
	switch {
	case regenErr != nil && selErr != nil:
		return fmt.Errorf("regen: %v; selector: %v", regenErr, selErr)
	case regenErr != nil:
		return regenErr
	default:
		return selErr
	}
}

// ensureActivated treats a successful local controller API read as activation
// evidence: only then may the deferred boot retention plan be committed.
// Before that, cycles are skipped so neither the generated==current settle nor
// a config change can advance retention ahead of a running core.
func (r *regenerator) ensureActivated() (bool, error) {
	if r.activated {
		return true, nil
	}
	if _, err := r.apiGet("/version"); err != nil {
		note := fmt.Sprintf("selector: controller API not ready (%v); deferred retention not applied", err)
		if note != r.activationNote {
			logf("%s", note)
			r.activationNote = note
		}
		return false, nil
	}
	if plan, ok := loadRetentionPlan(r.opts.outDir); ok {
		if err := plan.commit(); err != nil {
			// Keep the plan for the next cycle; do not claim activation until
			// the retention write actually succeeded.
			return false, fmt.Errorf("commit deferred retention plan: %w", err)
		}
		clearRetentionPlan(r.opts.outDir)
		logf("retention: committed the deferred boot plan after the controller API became available")
	}
	r.activated = true
	r.activationNote = ""
	return true, nil
}

// templateReadFile/templateStat are seams for the stat-before/stat-after
// consistency check in readTemplateStable.
var (
	templateReadFile = os.ReadFile
	templateStat     = statKey
)

// readTemplateStable reads a template together with the stat identity it
// actually corresponds to. A change between the two stats means the bytes may
// be mixed with a newer/older key, so the read is retried. This closes the
// startup race where runWatch read bytes first and computed the key after a
// concurrent template rewrite.
func readTemplateStable(path string) ([]byte, fileKey, error) {
	const attempts = 5
	for i := 0; i < attempts; i++ {
		before := templateStat(path)
		buf, err := templateReadFile(path)
		if err != nil {
			return nil, fileKey{}, err
		}
		after := templateStat(path)
		if before == after {
			return buf, after, nil
		}
	}
	return nil, fileKey{}, fmt.Errorf("template %s kept changing while being read", path)
}

// readInitialTemplate keeps retrying the startup template read instead of
// dying on transient churn. The watcher only needs the bytes once; a
// genuinely unreadable template is retried each interval and logged.
func readInitialTemplate(path string, interval time.Duration) ([]byte, fileKey) {
	for {
		buf, key, err := readTemplateStable(path)
		if err == nil {
			return buf, key
		}
		logf("template %s not readable/stable yet: %v; retrying in %s", path, err, interval)
		if interval <= 0 {
			interval = time.Second
		}
		time.Sleep(interval)
	}
}

// loadTemplate returns the template bytes matching the current stat identity.
// A changed template is re-read before any fragment is built, so a content
// change is picked up on the next full cycle instead of staying stale. If the
// fresh template no longer carries the markers, management stops: the same
// "policies are not managed" state as a template that never opted in.
func (r *regenerator) loadTemplate() ([]byte, bool, error) {
	key := statKey(r.opts.template)
	if r.tplBytes != nil && r.tplKey == key {
		return r.tplBytes, true, nil
	}
	buf, key, err := readTemplateStable(r.opts.template)
	if err != nil {
		return nil, false, fmt.Errorf("template %s not readable: %w", r.opts.template, err)
	}
	r.tplBytes = buf
	r.tplKey = key
	if !markerSet(buf) || !bytes.Contains(buf, []byte("$SUBPOLICY_GROUPS")) {
		logf("template %s no longer carries the $SUBPOLICY_BLOCK/$SUBPOLICY_GROUPS markers; policies are not managed", r.opts.template)
		r.stopped = true
		return nil, false, nil
	}
	return buf, true, nil
}

// regenCycle is the rule/policy sync path (fragment generation, validation,
// activation via PUT /configs).
func (r *regenerator) regenCycle() error {
	tplBytes, active, err := r.loadTemplate()
	if err != nil {
		return err
	}
	if !active {
		return nil
	}
	cfgPath := r.opts.configPath()
	current, err := os.ReadFile(cfgPath)
	if err != nil {
		if !r.warnedFile[cfgPath] {
			r.warnedFile[cfgPath] = true
			logf("config %s not readable yet: %v", cfgPath, err)
		}
		return nil
	}
	delete(r.warnedFile, cfgPath)

	// the stable namespace and provider list always come from Shape A
	providers, env, err := shapeAState(tplBytes)
	if err != nil {
		return fmt.Errorf("shape A: %w", err)
	}
	r.providerHC = make(map[string]string, len(providers))
	for _, pv := range providers {
		r.providerHC[pv.name] = pv.hcURL
	}

	// cheap change gate before the expensive work (cache re-read, remarshal,
	// full regen compare): identical stats over every input plus a previous
	// cycle that left nothing to do means the regen would be a no-op again.
	snap := r.regenSnapshot(providers)
	if r.regenSettled && statKeysEqual(r.regenStats, snap) {
		return nil
	}

	caches := readCaches(r.opts.workdir, providers)
	frag, plan := buildFragmentState(env, providers, caches, r.opts.outDir)
	return r.applyFragment(tplBytes, current, snap, frag, plan)
}

// applyFragment takes a freshly built fragment through the apply path: log its
// notes, generate, and (when changed) validate, activate and reload the
// config. current is the content of the active config file as read this
// cycle. It must never be called with a fragment whose block is empty: the
// rules block carries the whole rules section, so an anomalously empty one
// would reload a rules-free config.
//
// Activation is transactional: the candidate is validated at the staged path,
// Mihomo is asked to load that staged path, and only after the API accepted
// it is the staged file renamed over the active config. A failed PUT leaves
// the active file byte-identical, so disk and runtime never diverge. The
// retention plan is committed only after this succeeded.
func (r *regenerator) applyFragment(tplBytes []byte, current []byte, snap map[string]fileKey, frag fragment, plan retentionPlan) error {
	cfgPath := r.opts.configPath()

	if frag.digest() != r.lastFragment {
		r.lastFragment = frag.digest()
		for _, n := range frag.notes {
			logf("%s", n)
		}
	}

	// the produced rules block must never be empty: applying it would reload
	// a rules-free config (every connection silently DIRECT). Refuse the
	// cycle — the previous config stays active on disk and in the API — and
	// do not settle, so the next cycle rebuilds and a later healthy fragment
	// resumes normal operation.
	if strings.TrimSpace(frag.block) == "" {
		r.logEmptyFragmentRejection()
		return nil
	}
	r.lastEmptyFrag = ""

	generated, err := r.generate(tplBytes, frag)
	if err != nil {
		return fmt.Errorf("generate: %w", err)
	}

	tmpPath := cfgPath + ".subpolicy-tmp"

	if bytes.Equal(generated, current) {
		_ = os.Remove(tmpPath)
		if !r.activated {
			// The watcher may still be ahead of the core. Do not settle and do
			// not renew retention; the next cycle after the API answers will
			// rebuild and commit.
			return nil
		}
		// The active file already carries exactly these bytes and the core is
		// known to be running (API answered), so it is safe to renew retention.
		if err := plan.commit(); err != nil {
			return fmt.Errorf("commit retention plan: %w", err)
		}
		return r.settleRegen(snap)
	}

	if err := os.WriteFile(tmpPath, generated, 0o644); err != nil {
		return fmt.Errorf("write candidate: %w", err)
	}

	if !r.opts.noValidate {
		out, err := r.validate(tmpPath)
		if err != nil {
			_ = os.Remove(tmpPath)
			r.logValidationRejection(fmt.Sprintf("validation rejected the new config: %v%s", err, tail(out, 2000)))
			return r.settleRegen(snap) // keep the last working policy active; retention untouched
		}
		r.lastValidateNote = "" // a healthy validation resets the rejection note
	}
	if r.opts.noApply {
		return r.settleRegen(snap)
	}

	// Ask Mihomo to load the staged file first; the active config file stays
	// untouched until the reload is known to have succeeded.
	if err := r.reload(tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("reload staged config (active config untouched, Mihomo still runs the previous config): %w", err)
	}
	if err := os.Rename(tmpPath, cfgPath); err != nil {
		// The runtime already runs the candidate while the canonical file is
		// still the previous one. Roll the runtime back so disk and runtime
		// stay consistent; the next cycle retries the whole activation.
		if rerr := r.reload(cfgPath); rerr != nil {
			return fmt.Errorf("activate config file: %w; rollback reload also failed: %v", err, rerr)
		}
		return fmt.Errorf("activate config file: %w (runtime rolled back to the previous config)", err)
	}
	logf("config reloaded: %s", reloadSummary(frag))
	// A successful PUT is direct activation evidence: the running core parsed
	// and applied this exact staged config.
	if err := plan.commit(); err != nil {
		return fmt.Errorf("commit retention plan: %w", err)
	}
	return r.settleRegen(snap)
}

// fileKey is the cheap stat-level identity (mtime + size) of one regen input.
// A content change that keeps both mtime and size is accepted collateral of
// this minimality: subscription caches are rewritten by mihomo's own fetch,
// which gives them a fresh mtime on every successful fetch.
type fileKey struct {
	size   int64
	mt     time.Time
	exists bool
}

func statKey(path string) fileKey {
	st, err := os.Stat(path)
	if err != nil {
		return fileKey{}
	}
	return fileKey{size: st.Size(), mt: st.ModTime(), exists: true}
}

func statKeysEqual(a, b map[string]fileKey) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va != vb {
			return false
		}
	}
	return true
}

// regenSnapshot collects the stat identity of every input the regen path
// depends on: the template, the generated config file and every provider
// cache. It is taken BEFORE the cycle works: a fetch landing mid-cycle must
// make the next cycle see different stats, or that fetch would stay
// unprocessed until its content changes again.
func (r *regenerator) regenSnapshot(providers []httpProvider) map[string]fileKey {
	out := map[string]fileKey{
		r.opts.template:     statKey(r.opts.template),
		r.opts.configPath(): statKey(r.opts.configPath()),
	}
	for _, pv := range providers {
		path := providerCachePath(r.opts.workdir, pv)
		out[path] = statKey(path)
	}
	return out
}

// settleRegen marks the current inputs as reconciled: while their stats stay
// identical, subsequent cycles can skip the expensive regen.
func (r *regenerator) settleRegen(snap map[string]fileKey) error {
	r.regenStats = snap
	r.regenSettled = true
	return nil
}

// logValidationRejection deduplicates the per-cycle "validation rejected"
// note the way warnedFile/lastSelectorNote do: a persistently bad fragment
// must not spam the log every cycle.
func (r *regenerator) logValidationRejection(note string) {
	if note == r.lastValidateNote {
		return
	}
	logf("%s", note)
	r.lastValidateNote = note
}

// logEmptyFragmentRejection deduplicates the per-cycle "empty fragment
// refused" note the way logValidationRejection does: a persistently
// anomalous produced fragment must not spam the log every cycle. A healthy
// fragment resets the memory in applyFragment.
func (r *regenerator) logEmptyFragmentRejection() {
	note := "regen produced an empty rules block; not applying it (the previous config stays active)"
	if note == r.lastEmptyFrag {
		return
	}
	logf("%s", note)
	r.lastEmptyFrag = note
}

// --------------------------------------------------------------------------
// ROUTING selection controller (automatic with sticky manual override)
// --------------------------------------------------------------------------

// selectionCycle evaluates the participating subscription pools and applies
// the ROUTING selection decision. It runs after the rule/regen path so the
// option list read from mihomo matches the active config. API failures are
// non-fatal: no state changes, retried next cycle.
func (r *regenerator) selectionCycle() error {
	if r.opts.noApply {
		return nil
	}
	group, err := r.apiGet("/proxies/" + urlPathEscape(routingGroupName))
	if err != nil {
		r.selectorFails++
		if r.selectorFails == 1 {
			logf("selector: routing group not readable yet (%v)", err)
		}
		return nil
	}
	r.selectorFails = 0
	var groupInfo struct {
		Now string   `json:"now"`
		All []string `json:"all"`
	}
	if err := jsonUnmarshal(group, &groupInfo); err != nil {
		return fmt.Errorf("routing group payload: %w", err)
	}
	now, options := groupInfo.Now, groupInfo.All
	if now == "" || len(options) == 0 {
		return nil // dispatcher not active (template policy governs)
	}

	// participant pools: every option that belongs to a subscription
	r.selCycleN++
	if r.poolLastGood == nil {
		r.poolLastGood = map[string]poolStatus{}
		r.poolLastAlive = map[string]int{}
	}
	pools := map[string]poolStatus{}
	var providers []string
	for _, option := range options {
		p := optionProvider(option)
		if p == "" || seenProvider(providers, p) {
			continue
		}
		providers = append(providers, p)
		status, perr := r.providerPool(p, r.providerHC[p])
		if perr != nil {
			// API unavailable is not the same as a dead pool: no selection
			// decision may be derived from a failed read. Keep the current
			// selection and retry next cycle; dedupe the steady-state log.
			r.logPoolReadFailure(fmt.Sprintf("selector: %v; keeping the current selection", perr))
			return nil
		}
		pools[p] = effectivePoolStatus(status, r.poolLastGood[p], r.selCycleN-r.poolLastAlive[p], aliveGraceCycles)
		if status.Alive > 0 {
			r.poolLastGood[p] = status
			r.poolLastAlive[p] = r.selCycleN
		}
	}
	r.lastPoolError = ""
	if len(pools) == 0 {
		return nil // ROUTING LOCAL only: nothing to evaluate
	}

	rec := loadSelectionState(filepath.Join(r.opts.outDir))
	decision, nrec := decideSelection(rec, now, options, pools)

	if decision.Put != "" {
		if err := saveSelectionState(r.opts.outDir, nrec); err != nil {
			return fmt.Errorf("selection state: %w", err)
		}
		req := fmt.Sprintf(`{"name":%q}`, decision.Put)
		if err := r.apiPut("/proxies/"+urlPathEscape(routingGroupName), req); err != nil {
			return fmt.Errorf("apply %s: %w", decision.Put, err)
		}
		nrec = confirmRecord(nrec)
		if err := saveSelectionState(r.opts.outDir, nrec); err != nil {
			return fmt.Errorf("selection state: %w", err)
		}
		logf("selector: applied %s (%s)", decision.Put, decision.Reason)
		r.lastSelectorNote = ""
		return nil
	}
	if rec == nrec {
		if decision.Reason != "" && decision.Reason != r.lastSelectorNote {
			logf("selector: %s", decision.Reason)
			r.lastSelectorNote = decision.Reason
		}
		return nil
	}
	if err := saveSelectionState(r.opts.outDir, nrec); err != nil {
		return fmt.Errorf("selection state: %w", err)
	}
	if decision.Reason != "" {
		logf("selector: %s", decision.Reason)
		r.lastSelectorNote = ""
	}
	return nil
}

// confirmRecord finalizes a successfully applied attempt.
func confirmRecord(rec selectionRecord) selectionRecord {
	rec.Applied = rec.Attempt
	rec.Provider = optionProvider(rec.Attempt)
	rec.Attempt = ""
	rec.Mode = "auto"
	return rec
}

// aliveGraceCycles: a pool seen alive recently keeps counting as live for a
// few evaluations. Mihomo re-creates proxy entries on every provider refetch
// (alive=false until the next health-check round), so instantaneous reads
// briefly mark even healthy pools dead; the grace prevents reacting to that.
const aliveGraceCycles = 3

// effectivePoolStatus applies the alive grace to one instantaneous read.
func effectivePoolStatus(observed, lastGood poolStatus, age, grace int) poolStatus {
	if observed.Alive > 0 {
		return observed
	}
	if grace >= 0 && age >= 0 && age <= grace && lastGood.Alive > 0 {
		return lastGood
	}
	return observed
}

// providerPool reads one provider's pool status from the local API. A failed
// read is an error, never a zero-alive pool: "API unavailable" must not make
// the controller treat live servers as dead.
func (r *regenerator) providerPool(provider, hcURL string) (poolStatus, error) {
	buf, err := r.apiGet("/providers/proxies/" + urlPathEscape(provider))
	if err != nil {
		return poolStatus{}, fmt.Errorf("provider %s status is unreadable (API unavailable): %w", provider, err)
	}
	var info apiProvider
	if err := jsonUnmarshal(buf, &info); err != nil {
		return poolStatus{}, fmt.Errorf("provider %s status payload: %w", provider, err)
	}
	if hcURL == "" {
		hcURL = info.TestURL // API fallback if Shape A carried no health-check URL
	}
	return poolFromAPI(info, hcURL), nil
}

// logPoolReadFailure deduplicates the "provider status unavailable" note the
// way the selector notes do, so a temporarily wedged API logs once.
func (r *regenerator) logPoolReadFailure(note string) {
	if note == r.lastPoolError {
		return
	}
	logf("%s", note)
	r.lastPoolError = note
}

func seenProvider(list []string, p string) bool {
	for _, x := range list {
		if x == p {
			return true
		}
	}
	return false
}

func reloadSummary(frag fragment) string {
	if len(frag.active) == 0 {
		return "no subscription carries rules (template policy)"
	}
	return "policies: " + strings.Join(frag.active, ",")
}

// runGenerate runs envsubst exactly like the entrypoint does, only with the
// two policy placeholders refreshed.
func runGenerate(env []string, tplBytes []byte, block, groups string) ([]byte, error) {
	cmd := exec.Command("envsubst")
	cmd.Env = append(env, "SUBPOLICY_BLOCK="+block, "SUBPOLICY_GROUPS="+groups)
	cmd.Stdin = bytes.NewReader(tplBytes)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (r *regenerator) generate(tplBytes []byte, frag fragment) ([]byte, error) {
	return runGenerate(os.Environ(), tplBytes, frag.block, frag.groups)
}

// validationTimeout bounds one `mihomo -t` run. A wedged or pathologically
// slow test binary must surface as a rejection instead of blocking the boot
// helper or the watch loop forever.
const validationTimeout = 60 * time.Second

// validationTimeoutOverride lets tests shrink the deadline.
var validationTimeoutOverride time.Duration

func effectiveValidationTimeout() time.Duration {
	if validationTimeoutOverride > 0 {
		return validationTimeoutOverride
	}
	return validationTimeout
}

// validate runs `mihomo -t` on the candidate config before activation.
func (r *regenerator) validate(path string) (string, error) {
	return validateConfig(r.opts.testBin, r.opts.workdir, path)
}

// validateConfig runs `mihomo -t -d workdir -f path` under a bounded context;
// on expiry the process is killed and the error takes the existing rejection
// path.
func validateConfig(testBin, workdir, path string) (string, error) {
	bin, err := exec.LookPath(testBin)
	if err != nil {
		return "", fmt.Errorf("mihomo binary %q not found", testBin)
	}
	ctx, cancel := context.WithTimeout(context.Background(), effectiveValidationTimeout())
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "-t", "-d", workdir, "-f", path)
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return out.String(), fmt.Errorf("mihomo -t timed out after %s", effectiveValidationTimeout())
		}
		return out.String(), err
	}
	return out.String(), nil
}

// reload asks the running Mihomo to apply the updated config file (full
// reload without restart; DNS/listeners/TUN are patched from the config).
func (r *regenerator) reload(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	return r.apiPut("/configs", fmt.Sprintf(`{"path":%q}`, abs))
}

// apiHTTPClient bounds every controller request with a deadline: on
// http.DefaultClient a wedged mihomo API would stall the whole watch loop.
// Override the Timeout in tests for fast wedged-server cases.
var apiHTTPClient = &http.Client{Timeout: 30 * time.Second}

// apiDo performs one authenticated request against the local controller.
func (r *regenerator) apiDo(method, path, body string) ([]byte, error) {
	port := getenv("UI_PORT", "9090")
	secret := os.Getenv("UI_SECRET")
	url := fmt.Sprintf("http://127.0.0.1:%s%s", port, path)
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	resp, err := apiHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return buf.Bytes(), fmt.Errorf("%s %s returned %s: %s", method, path, resp.Status, tail(buf.String(), 500))
	}
	return buf.Bytes(), nil
}

func (r *regenerator) apiPut(path, body string) error {
	_, err := r.apiDo(http.MethodPut, path, body)
	return err
}

func (r *regenerator) apiGet(path string) ([]byte, error) {
	return r.apiDo(http.MethodGet, path, "")
}

// jsonUnmarshal decodes a controller API payload.
func jsonUnmarshal(buf []byte, v any) error {
	return json.Unmarshal(buf, v)
}

// urlPathEscape escapes one path segment for the controller API.
func urlPathEscape(s string) string {
	return url.PathEscape(s)
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) > n {
		s = s[len(s)-n:]
	}
	return "; details: " + s
}

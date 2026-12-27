package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"time"
)

// Freeing the GPU from an OpenAI-compatible upstream (agent 0.22.0, router 0.11.0).
//
// Ollama unloads a model when the router asks (/api/generate keep_alive 0) and keeps running. An OpenAI-compatible
// server such as Strata has no such call: its model stays in GPU memory for as long as the process runs. So when the
// router marks the node busy (a game needs the card), it sends {"t":"upstream-hold"} and the agent stops the child
// that runs the server (tunnel.upstream_child) and keeps it stopped. When the node is free again, or a request needs
// the model, the router sends {"t":"upstream-release"} and the supervisor starts the child again.
//
// The watcher reports both as a fact (OLLAMA frame upstream_state "held" / "starting", up with nothing loaded), so
// the router sees "the node is there, its model is not" instead of inferring "down" from failed polls.
//
// llama-server in router mode (agent 0.44.0, ADR-0187) can unload single models; the watcher reports that as
// model_load_api, and the router then unloads the models a game must not share the card with instead of sending a hold.
// The orders work for it all the same (the router still uses them for a standby switch or its upstream window).
//
// Standby Ollama (agent 0.23.0, tunnel.upstream_fallback): a held upstream leaves the node with nothing to serve
// during a game, not even the small busy_ok model of the voice assistant. With a fallback child the agent starts that
// Ollama once the upstream has stopped and sends the tunnel's requests there; the watcher reports Ollama's models
// (serving "ollama"), so the router treats the node as an Ollama node until it releases the upstream. On release the
// agent lets running answers on the standby finish, stops it, and only then starts the upstream: the two never share
// the card. The standby is parked (held) from the agent's start on.
//
// Start held and RAM check (agent 0.26.0): with a standby and remembered upstream models (upstream_memo.go) the agent
// starts with the upstream held and the standby serving; the router releases the upstream when it wants it (a request
// for its model, its window). Before every release the agent checks that the RAM in use plus the upstream's measured
// need stays within tunnel.upstream_fallback.max_ram_percent; otherwise the upstream stays held and the watcher reports
// upstream_blocked until there is room again. The standby's memory does not count as in use (agent 0.46.2, ADR-0226):
// it stops before the server starts, so its working set is free for the start. Counting it kept the server held as long
// as the standby served (need 15.1 GiB, 13.2 of 63.6 GiB available next to a standby holding ~24 GiB: refused for more
// than two hours). The decision rests on the RAM measured after the standby's stop, not on a prediction: a live reading
// of the standby's process tree was 0.1 GiB while it held 24 GiB (its runner still attaching to the child's job) and
// refused a release that fitted. A refused start restarts the standby, so the node keeps serving.
//
// What the need is (agent 0.35.1, ADR-0092, replaces the measure of ADR-0037): the larger of the peak private working set
// of the server's process tree (sampled while it runs) and the RAM that became available when it stopped, without what
// went to the file cache (pages a driver held outside the working set, pinned for the GPU, show only there), plus a
// margin. File pages the server read (parts of its expert file) are not counted: the system takes them back under
// pressure. The need only grows while the server's start configuration stays the same: memory grows over hours, so a
// short run would otherwise lower it below what a long run takes. A changed configuration, or a need an older agent
// measured another way (commit before 0.35.0, the whole working set in 0.35.0), is learned again.

// holdWait: how long Hold waits for the server's process tree to end. Stopping is a job kill; a few seconds suffice.
const holdWait = 30 * time.Second

// fallbackDrain: how long a release waits for answers still running on the standby Ollama before it stops it.
// 0 = no deadline: every accepted answer finishes first, regardless of its duration (ADR-0221).
const fallbackDrain = time.Duration(0)

// upstreamSampleEvery: how often the agent samples the running upstream (models, RAM need) and re-checks a block.
const upstreamSampleEvery = 30 * time.Second

type upstreamHold struct {
	sup   *Supervisor
	child string
	watch *OllamaWatcher
	log   *Logger

	fbChild string          // tunnel.upstream_fallback.child; "" = no standby
	fbURL   string          // its loopback URL
	sw      *upstreamSwitch // where the tunnel sends requests; nil without a standby

	// 0.26.0, only with a standby: what the agent remembers about the upstream and the RAM check before a release
	memoPath   string                 // <identity dir>/upstream.json; "" = nothing remembered, no held start
	memo       upstreamMemo           // models and RAM need (ADR-0092)
	savedNeed  uint64                 // memo.NeedBytes as last written; the sampler writes again when it rose by needSaveStep
	dirty      bool                   // memo changed since the last write
	maxRAMPct  int                    // tunnel.upstream_fallback.max_ram_percent; 0 = no check
	mem        func() (MemFact, bool) // RAM now (memoryFact; tests replace it)
	standbyMem func() (procMem, bool) // memory of the standby's tree (Supervisor.childMemory of fbChild); nil = no standby
	cache      func() (uint64, bool)  // system file cache now (systemCacheBytes; tests replace it)
	measure    func() (procMem, bool) // memory of the running upstream's tree (Supervisor.childMemory)
	config     string                 // Supervisor.childConfig of the upstream: a change relearns the need
	blocked    *UpstreamBlocked       // the last release was refused for this reason; nil = not blocked

	mu        sync.Mutex // one order at a time, in arrival order; the Ollama updater takes it too (lockStandby)
	held      bool
	fbRunning bool    // the standby was started for this hold
	fbFreed   float64 // what the standby's last stop made available, measured (a refusal rests on this, not on a live read)
	fbKnown   bool    // a stop of the standby was measured: fbFreed may be judged by (even when it is 0)
	fbPeak    float64 // most the standby was seen to hold: raises the credit for clearing a block, never for a refusal

	onStandbyStart func() // called right after the standby was started (OllamaUpdater.standbyStarted); nil = none
}

// lockStandby (standbyGate, ADR-0158): the Ollama updater swaps the standby's files only between switches. Waits until
// no hold or release is in progress, keeps the next ones waiting until unlock, and reports whether the standby runs.
func (u *upstreamHold) lockStandby(waiting func()) (bool, func()) {
	if !u.mu.TryLock() {
		if waiting != nil {
			waiting()
		}
		u.mu.Lock()
	}
	return u.fbRunning, u.mu.Unlock
}

func newUpstreamHold(sup *Supervisor, child string, fb *FallbackCfg, sw *upstreamSwitch, watch *OllamaWatcher, log *Logger) *upstreamHold {
	if sup == nil || child == "" {
		return nil
	}
	u := &upstreamHold{sup: sup, child: child, watch: watch, log: log, mem: memoryFact, cache: systemCacheBytes}
	u.measure = func() (procMem, bool) { return sup.childMemory(child) }
	u.config = sup.childConfig(child)
	if fb != nil && sw != nil {
		u.fbChild, u.fbURL, u.sw = fb.Child, fb.Upstream, sw
		u.standbyMem = func() (procMem, bool) { return sup.childMemory(fb.Child) }
		if fb.MaxRAMPercent != nil {
			u.maxRAMPct = *fb.MaxRAMPercent
		}
	}
	return u
}

// remember loads upstream.json from dir. Only with a standby: a held start without one would leave the node with
// nothing to serve. A broken file is reported and treated as none (the upstream starts once and the agent learns again).
func (u *upstreamHold) remember(dir string) {
	if u == nil || u.fbChild == "" || dir == "" {
		return
	}
	u.memoPath = filepath.Join(dir, upstreamMemoFile)
	m, err := loadUpstreamMemo(u.memoPath)
	if err != nil {
		u.log.Warnf("upstream: %s not readable (%v) - %s starts once and the agent learns its models and RAM need again", u.memoPath, err, u.child)
	}
	u.memo = m
	u.savedNeed = m.NeedBytes
	switch {
	case m.Measure == "" && m.NeedBytes > 0:
		u.log.Infof("upstream: RAM need of %s (%.1f GiB) was measured as committed memory by an older agent - discarded; the next run learns the private need (ADR-0092)",
			u.child, gib(m.NeedBytes))
	case m.Measure != "" && m.Measure != needMeasure:
		u.log.Infof("upstream: RAM need of %s (%.1f GiB) was measured as %q - discarded; the next run learns the private need (ADR-0092)",
			u.child, gib(m.NeedBytes), m.Measure)
	case m.Measure == needMeasure && m.Config != u.config:
		u.log.Infof("upstream: the start configuration of %s changed - its RAM need (%.1f GiB) is learned again", u.child, gib(m.NeedBytes))
	default:
		return
	}
	u.memo.forget(u.config)
	if m.known() || m.NeedBytes > 0 {
		u.saveMemo()
	}
}

// startHeld: with remembered models the agent starts with the upstream held and the standby serving, so a restart does
// not load the upstream (~38 GB for Strata) only for the router to hold it again. Call before the supervisor runs.
// false = nothing remembered: the upstream starts as before, and the agent learns its models and RAM need.
func (u *upstreamHold) startHeld(now time.Time) bool {
	if u == nil || u.memoPath == "" {
		return false
	}
	if !u.memo.known() {
		u.log.Infof("upstream: no remembered models of %s yet - it starts once so the agent learns them and its RAM need", u.child)
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.sup.Park(u.child)
	u.held = true
	u.watch.StartHeld(u.memo.Tags, now)
	u.startFallback(now)
	if u.memo.NeedBytes == 0 {
		u.log.Infof("upstream: agent starts with %s held (%d remembered models, RAM need not learned yet - the next release has no RAM check); the router releases it when it wants it",
			u.child, len(u.memo.Tags))
		return true
	}
	u.log.Infof("upstream: agent starts with %s held (%d remembered models, RAM need %.1f GiB); the router releases it when it wants it",
		u.child, len(u.memo.Tags), gib(u.memo.NeedBytes))
	return true
}

// ramCheckEnabled: does this agent judge a release of the held upstream by the RAM (tunnel.upstream_fallback
// .max_ram_percent not 0)? The router reads it as the fact upstream_ram_check and then leaves the decision to this check
// instead of applying its own memory pressure to a release (agent 0.46.2, ADR-0226).
func (u *upstreamHold) ramCheckEnabled() bool {
	return u != nil && u.fbChild != "" && u.maxRAMPct > 0
}

// standbyObserved: note what the standby holds right now (sample). Only ever raises what its stop is expected to free,
// for clearing a block again: a live reading of its tree is a partial read right after its start (0.1 GiB while it
// holds 24 GiB), so it never lowers the credit and never causes a refusal.
func (u *upstreamHold) standbyObserved() {
	if !u.fbRunning || u.standbyMem == nil {
		return
	}
	if pm, ok := u.standbyMem(); ok {
		if g := gib(pm.Resident); g > u.fbPeak {
			u.fbPeak = g
		}
	}
}

// standbyCredit: how much RAM the standing standby's stop gives back as far as it is known: what its last stop freed,
// measured (fbFreed), or the most it was seen to hold since (fbPeak), whichever is larger. 0 = nothing known yet.
// Only ever used to clear a block (sample); a refusal rests on the measured RAM after the stop (apply).
func (u *upstreamHold) standbyCredit() float64 {
	if !u.fbRunning {
		return 0
	}
	return max(u.fbFreed, u.fbPeak)
}

// ramBlock: would starting the upstream take the RAM over max_ram_percent, crediting credit GiB that will be free by
// then? RAM in use now, minus credit, plus the remembered need. nil = no check configured, need not learned yet, RAM
// not measurable, or it fits.
func (u *upstreamHold) ramBlock(credit float64) *UpstreamBlocked {
	if u.maxRAMPct <= 0 || u.memo.NeedBytes == 0 || u.mem == nil {
		return nil
	}
	m, ok := u.mem()
	if !ok || m.RAMTotalGiB <= 0 {
		return nil
	}
	need := gib(u.memo.NeedBytes)
	if m.RAMTotalGiB-m.RAMAvailableGiB-credit+need <= m.RAMTotalGiB*float64(u.maxRAMPct)/100 {
		return nil
	}
	return &UpstreamBlocked{Reason: blockedMemory, RAMAvailableGiB: m.RAMAvailableGiB, RAMTotalGiB: m.RAMTotalGiB,
		NeedGiB: need, LimitPercent: u.maxRAMPct}
}

func (u *upstreamHold) setBlocked(b *UpstreamBlocked) {
	u.blocked = b
	u.watch.SetBlocked(b)
}

// Run samples the upstream every upstreamSampleEvery: while it runs, its models and RAM need for upstream.json; while it
// is held and blocked, whether the RAM has room again (then the block is cleared and the router may ask once more).
func (u *upstreamHold) Run(ctx context.Context) {
	if u == nil || u.memoPath == "" {
		return
	}
	t := time.NewTicker(upstreamSampleEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			u.sample()
		}
	}
}

func (u *upstreamHold) sample() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.held {
		u.standbyObserved()
		if u.blocked != nil && u.ramBlock(u.standbyCredit()) == nil {
			u.log.Infof("upstream: RAM has room for %s again - no longer blocked", u.child)
			u.setBlocked(nil)
		}
		return
	}
	newTags := u.observeRun()
	if newTags || u.memo.NeedBytes >= u.savedNeed+needSaveStep || (u.savedNeed == 0 && u.memo.NeedBytes > 0) {
		u.saveMemo()
	}
}

// needSaveStep: while the server runs, its resident memory grows page by page; the sampler writes upstream.json again only
// when the need rose by this much (the hold writes the exact values).
const needSaveStep = 256 << 20

// releaseSettle: after the server's tree has ended, how long the agent waits before it reads the RAM released a second
// time (the system returns a dead process's pages, and a driver its pinned pages, shortly after the end). A variable so
// the tests need not wait.
var releaseSettle = 2 * time.Second

// observeRun takes the running upstream's models and memory into the memo; true = its models changed.
func (u *upstreamHold) observeRun() bool {
	newTags := false
	if tags, ok := u.watch.UpstreamTags(); ok && !sameRaw(tags, u.memo.Tags) {
		u.memo.Tags, newTags, u.dirty = tags, true, true
	}
	if m, ok := u.measure(); ok {
		u.dirty = raise(&u.memo.PeakPrivateBytes, m.Private) || u.dirty
		u.dirty = raise(&u.memo.PeakResidentBytes, m.Resident) || u.dirty
		u.dirty = raise(&u.memo.PeakCommitBytes, m.Commit) || u.dirty
	}
	u.raiseNeed()
	return newTags
}

// raise sets *peak to v if v is higher; true = it changed.
func raise(peak *uint64, v uint64) bool {
	if v <= *peak {
		return false
	}
	*peak = v
	return true
}

// raiseNeed: the need follows the measured peaks, upwards only (ADR-0092).
func (u *upstreamHold) raiseNeed() {
	if n := u.memo.need(); n > u.memo.NeedBytes {
		u.memo.NeedBytes, u.dirty = n, true
	}
}

// ramSnap: available RAM and the system file cache at one moment, taken just before a stop.
type ramSnap struct {
	avail   MemFact
	cache   uint64
	cacheOK bool
}

func (u *upstreamHold) snapRAM() (ramSnap, bool) {
	m, ok := u.mem()
	if !ok {
		return ramSnap{}, false
	}
	s := ramSnap{avail: m}
	s.cache, s.cacheOK = u.cache()
	return s, true
}

// release: what a stop gave back. Hard is the RAM that became available without what went to the file cache - what the
// server's tree held for itself, including pages outside its working set. ToCache is the file cache that grew at the same
// time (the file pages the server had read), for comparison only.
type release struct {
	Hard, ToCache uint64
}

// releasedSince: what became available since before (taken just before the stop). The larger of a read right away and
// one after releaseSettle; zero = nothing measurable. Other programs changing their memory meanwhile blur it (a game
// starting lowers it); the need takes the larger of this and the private peak, so a low value costs nothing. Without a
// readable file cache (Linux: MemAvailable leaves the page cache out of the rise anyway) the whole rise counts.
func (u *upstreamHold) releasedSince(before ramSnap) release {
	var best release
	for i := range 2 {
		if i > 0 {
			time.Sleep(releaseSettle)
		}
		now, ok := u.snapRAM()
		if !ok {
			continue
		}
		rise := gibToBytes(now.avail.RAMAvailableGiB - before.avail.RAMAvailableGiB)
		var toCache uint64
		if before.cacheOK && now.cacheOK && now.cache > before.cache {
			toCache = now.cache - before.cache
		}
		hard := uint64(0)
		if rise > toCache {
			hard = rise - toCache
		}
		if hard > best.Hard || (best.Hard == 0 && toCache > best.ToCache) {
			best = release{Hard: hard, ToCache: toCache}
		}
	}
	return best
}

// standbyStopped: how much the standby's stop made available and whether that could be read, for judging a refusal
// without stopping it again (standbyCredit). The rise of the available RAM, file cache included: the standby's runner
// maps its model as a file, and those pages are available again once it ends - unlike releasedSince, which wants the
// server's own memory and therefore takes the cache out. Reads twice (right away and after releaseSettle), the larger
// value. ok=false = not measurable: the stop says nothing about the standby's worth either way.
func (u *upstreamHold) standbyStopped(before ramSnap, measured bool) (float64, bool) {
	if !measured {
		if releaseSettle > 0 {
			time.Sleep(releaseSettle)
		}
		return 0, false
	}
	best, read := 0.0, false
	for i := range 2 {
		if i > 0 {
			time.Sleep(releaseSettle)
		}
		now, ok := u.snapRAM()
		if !ok {
			continue
		}
		read = true
		if rise := now.avail.RAMAvailableGiB - before.avail.RAMAvailableGiB; rise > best {
			best = rise
		}
	}
	return best, read
}

// gibToBytes: a GiB difference as bytes; negative = 0.
func gibToBytes(g float64) uint64 {
	if g <= 0 {
		return 0
	}
	return uint64(g * (1 << 30))
}

// endRun: the upstream has stopped (r = what the stop gave back, zero = not measured). The memo keeps the largest
// release; the need follows. The models were taken before the stop (observeRun). 0.26.1: outside its window the router
// holds the server as soon as it answers - seconds after the start, before the 30-s sampler saw its models - so the hold
// itself must remember them, or every restart would start the server again to learn.
func (u *upstreamHold) endRun(r release) {
	if u.memoPath == "" {
		return
	}
	if r.Hard > u.memo.ReleasedBytes {
		u.memo.ReleasedBytes, u.memo.ReleasedToCacheBytes, u.dirty = r.Hard, r.ToCache, true
	}
	u.raiseNeed()
	u.log.Infof("upstream: run of %s ended - peak private working set %.1f GiB, released at the stop %.1f GiB (plus %.1f GiB into the file cache); for comparison peak working set %.1f GiB, peak commit %.1f GiB; RAM need %.1f GiB",
		u.child, gib(u.memo.PeakPrivateBytes), gib(r.Hard), gib(r.ToCache), gib(u.memo.PeakResidentBytes), gib(u.memo.PeakCommitBytes), gib(u.memo.NeedBytes))
	if u.dirty {
		u.saveMemo()
	}
}

func (u *upstreamHold) saveMemo() {
	u.memo.Updated = time.Now().UTC()
	u.memo.Measure, u.memo.Config = needMeasure, u.config
	if err := saveUpstreamMemo(u.memoPath, u.memo); err != nil {
		u.log.Warnf("upstream: %s not written: %v", u.memoPath, err)
		return
	}
	u.savedNeed, u.dirty = u.memo.NeedBytes, false
}

func sameRaw(a, b []json.RawMessage) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if string(a[i]) != string(b[i]) {
			return false
		}
	}
	return true
}

// Handle executes a router order. Runs in its own goroutine (stopping waits for the process tree).
func (u *upstreamHold) Handle(hold bool) {
	if u == nil {
		return
	}
	go u.apply(hold, time.Now())
}

func (u *upstreamHold) apply(hold bool, now time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if hold == u.held {
		return // repeated order (the router resends while its view lags): nothing to do
	}
	if hold {
		var before ramSnap
		measured := false
		if u.memoPath != "" {
			u.observeRun() // models and memory once more: the watcher stops listing them once held
			before, measured = u.snapRAM()
		}
		u.watch.SetHeld(true, now) // report first: no request should go to a server that is about to stop
		stopped := u.sup.Hold(u.child, holdWait)
		u.held = true
		if !stopped {
			u.endRun(release{}) // still running: nothing was released to measure
			u.log.Warnf("upstream-hold: %s did not stop within %s; held anyway, it will not be restarted", u.child, holdWait)
			if u.fbChild != "" {
				u.log.Warnf("upstream-hold: standby %s not started - the card is not free", u.fbChild)
			}
			return
		}
		var r release
		if measured {
			r = u.releasedSince(before) // before the standby starts and takes its own share
		}
		u.endRun(r)
		u.log.Infof("upstream-hold: %s stopped to free the GPU (router order)", u.child)
		u.startFallback(now)
		return
	}
	if !u.fbRunning {
		// No standby in the way: the measured RAM alone decides, before anything changes
		if b := u.ramBlock(0); b != nil {
			u.log.Warnf("upstream-release refused: %s needs %.1f GiB, %.1f of %.1f GiB available - RAM would exceed %d %%; stays held",
				u.child, b.NeedGiB, b.RAMAvailableGiB, b.RAMTotalGiB, b.LimitPercent)
			u.setBlocked(b)
			return
		}
	}
	// A refusal that leaves the standby serving costs nothing; it may only rest on a credit its stop is known to give
	// back (standbyCredit: measured, or the most it was seen to hold), never on a live reading that a partial process
	// tree made too small (ADR-0226). Before a stop was measured the release goes through to the measurement below.
	if u.fbRunning && u.fbKnown {
		u.standbyObserved() // a model loaded since the last sample raises the credit before it is used
		if b := u.ramBlock(u.standbyCredit()); b != nil {
			u.log.Warnf("upstream-release refused: %s needs %.1f GiB, %.1f of %.1f GiB available (the standby's stop frees %.1f GiB) - RAM would exceed %d %%; stays held",
				u.child, b.NeedGiB, b.RAMAvailableGiB, b.RAMTotalGiB, u.standbyCredit(), b.LimitPercent)
			u.setBlocked(b)
			return
		}
	}
	if u.blocked != nil {
		u.setBlocked(nil)
	}
	u.watch.SetHeld(false, now) // report first: the router stops sending to the standby while its answers finish
	hadStandby := u.fbRunning
	if hadStandby {
		// ADR-0226: the standby stops before the server starts and gives its RAM back, so the decision is taken on the
		// RAM measured after its stop. Its stop also teaches what it is worth (fbFreed), so the next refusal can be
		// answered without stopping it.
		before, measured := u.snapRAM()
		u.stopFallback()
		u.watch.SetHeld(false, time.Now()) // the start grace counts from the upstream's start, not from the drain
		if freed, read := u.standbyStopped(before, measured); read {
			u.fbFreed, u.fbKnown = freed, true
		}
	}
	if b := u.ramBlock(0); b != nil {
		u.log.Warnf("upstream-release refused: %s needs %.1f GiB, %.1f of %.1f GiB available - RAM would exceed %d %%; stays held",
			u.child, b.NeedGiB, b.RAMAvailableGiB, b.RAMTotalGiB, b.LimitPercent)
		if hadStandby {
			u.watch.SetHeld(true, now) // the server does not start after all: held, and the standby serves again
			u.startFallback(now)
		}
		u.setBlocked(b)
		return
	}
	u.sup.Release(u.child)
	u.held = false
	u.log.Infof("upstream-release: %s started again (router order)", u.child)
}

// startFallback: the upstream has stopped; start the standby and send the tunnel's requests to it.
func (u *upstreamHold) startFallback(now time.Time) {
	if u.fbChild == "" {
		return
	}
	u.sup.Release(u.fbChild)
	u.sw.set(true)
	u.watch.SetFallback(u.fbURL, now)
	u.fbRunning = true
	u.fbPeak = 0 // a new standby instance: what it holds has yet to be seen (fbFreed, the measured stop, stays)
	u.log.Infof("upstream-hold: standby %s started in place of %s", u.fbChild, u.child)
	if u.onStandbyStart != nil {
		u.onStandbyStart()
	}
}

// stopFallback: let every answer running on the standby finish, then stop it, so the upstream gets the whole card.
// Requests stay on the standby until then: the router sends new ones elsewhere once the watcher reports the release.
// False = there was no standby to stop.
func (u *upstreamHold) stopFallback() bool {
	if !u.fbRunning {
		return false
	}
	if !u.sw.drain(fallbackDrain) {
		u.log.Warnf("upstream-release: answers on standby %s still running after %s; stopping it anyway", u.fbChild, fallbackDrain)
	}
	u.sw.set(false)
	if !u.sup.Hold(u.fbChild, holdWait) {
		u.log.Warnf("upstream-release: standby %s did not stop within %s", u.fbChild, holdWait)
	}
	u.fbRunning = false
	u.log.Infof("upstream-release: standby %s stopped", u.fbChild)
	return true
}

// upstreamSwitch: where the tunnel sends a request no route claims - the upstream, or the standby Ollama while it
// stands in. Counts the requests on the standby so a release can let them finish.
type upstreamSwitch struct {
	fallback string

	mu       sync.Mutex
	on       bool // the standby serves
	inflight int  // requests on the standby
}

func newUpstreamSwitch(fb *FallbackCfg) *upstreamSwitch {
	if fb == nil {
		return nil
	}
	return &upstreamSwitch{fallback: fb.Upstream}
}

// acquire returns the target for one request and the function to call when it ends. A nil switch is the upstream.
func (s *upstreamSwitch) acquire(upstream string) (string, func()) {
	if s == nil {
		return upstream, func() {}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return upstream, func() {}
	}
	s.inflight++
	var once sync.Once
	return s.fallback, func() {
		once.Do(func() {
			s.mu.Lock()
			s.inflight--
			s.mu.Unlock()
		})
	}
}

func (s *upstreamSwitch) set(on bool) {
	s.mu.Lock()
	s.on = on
	s.mu.Unlock()
}

// drain waits until no request runs on the standby. A positive wait is a deadline; wait <= 0 waits without a deadline.
// False only when a positive deadline expires while requests are still running.
func (s *upstreamSwitch) drain(wait time.Duration) bool {
	var deadline time.Time
	if wait > 0 {
		deadline = time.Now().Add(wait)
	}
	for {
		s.mu.Lock()
		n := s.inflight
		s.mu.Unlock()
		if n == 0 {
			return true
		}
		if wait > 0 && !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const giB = uint64(1) << 30

func TestUpstreamMemoFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, upstreamMemoFile)
	m, err := loadUpstreamMemo(path)
	if err != nil || m.known() || m.NeedBytes != 0 {
		t.Fatalf("no file yet: empty memo, no error: %+v %v", m, err)
	}
	want := upstreamMemo{Tags: []json.RawMessage{json.RawMessage(`{"name":"big-moe"}`)}, NeedBytes: 42 * giB}
	if err := saveUpstreamMemo(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := loadUpstreamMemo(path)
	if err != nil || !got.known() || got.NeedBytes != want.NeedBytes || string(got.Tags[0]) != `{"name":"big-moe"}` {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	if _, err := os.Stat(path + ".tmp"); err == nil {
		t.Fatal("temp file left behind")
	}
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if m, err := loadUpstreamMemo(path); err == nil || m.known() {
		t.Fatalf("broken file: reported as error and treated as none: %+v %v", m, err)
	}
}

// heldSetup: an upstream "strata" with a standby "ollama", as on the desktop node.
func heldSetup(t *testing.T, standbyURL string) (*Supervisor, *upstreamSwitch, *OllamaWatcher, *upstreamHold) {
	t.Helper()
	sup := &Supervisor{children: map[string]*childState{"strata": {}, "ollama": {}}}
	sup.Park("ollama")
	pct := 90
	fbCfg := &FallbackCfg{Child: "ollama", Upstream: standbyURL, MaxRAMPercent: &pct}
	sw := newUpstreamSwitch(fbCfg)
	w := newOllamaWatcher("http://127.0.0.1:9", upstreamOpenAI, quietLogger())
	return sup, sw, w, newUpstreamHold(sup, "strata", fbCfg, sw, w, quietLogger())
}

// With remembered models the agent starts with the upstream held and the standby serving, and still lists the upstream's
// models so the router can release it; without them the upstream starts as before.
func TestStartHeld(t *testing.T) {
	fb := &fakeOllama{}
	fb.set(`{"name":"small:8b","size_vram":1}`, `{"name":"small:8b"}`, false)
	fbSrv := httptest.NewServer(fb)
	defer fbSrv.Close()

	dir := t.TempDir()
	sup, sw, w, u := heldSetup(t, fbSrv.URL)
	u.remember(dir)
	if u.startHeld(time.Now()) || sup.isHeld("strata") || !sup.isHeld("ollama") {
		t.Fatalf("nothing remembered: upstream starts as before: strata held=%v ollama held=%v", sup.isHeld("strata"), sup.isHeld("ollama"))
	}

	memo := upstreamMemo{Tags: []json.RawMessage{json.RawMessage(`{"name":"big-moe","digest":"openai:big-moe"}`)}, NeedBytes: 42 * giB}
	if err := saveUpstreamMemo(filepath.Join(dir, upstreamMemoFile), memo); err != nil {
		t.Fatal(err)
	}
	sup, sw, w, u = heldSetup(t, fbSrv.URL)
	u.remember(dir)
	now := time.Now()
	if !u.startHeld(now) {
		t.Fatal("remembered models: start held")
	}
	if !sup.isHeld("strata") || sup.isHeld("ollama") || !u.held || !u.fbRunning {
		t.Fatalf("held start: upstream parked, standby released: strata=%v ollama=%v", sup.isHeld("strata"), sup.isHeld("ollama"))
	}
	st, _ := w.Snapshot()
	if !st.Up || st.UpstreamState != upstreamHeld || !strings.Contains(string(joinRaw(st.Tags)), "big-moe") {
		t.Fatalf("held start reported at once with the remembered models: %+v", st)
	}
	w.poll(context.Background(), now.Add(time.Second))
	st, _ = w.Snapshot()
	tags := string(joinRaw(st.Tags))
	if st.Serving != servingOllama || !strings.Contains(tags, "small:8b") || !strings.Contains(tags, "big-moe") {
		t.Fatalf("standby answering: its models plus the upstream's: %+v tags=%s", st, tags)
	}
	if target, done := sw.acquire("http://127.0.0.1:8080"); target != fbSrv.URL {
		t.Fatalf("held start: requests go to the standby, got %s", target)
	} else {
		done()
	}

	noStandby := newUpstreamHold(&Supervisor{children: map[string]*childState{"strata": {}}}, "strata", nil, nil, w, quietLogger())
	noStandby.remember(dir)
	if noStandby.startHeld(now) {
		t.Fatal("without a standby a held start would leave the node with nothing to serve")
	}
}

// A release that would take the RAM over max_ram_percent is refused: the upstream stays held, the standby keeps serving,
// the reason is reported; once there is room again the block is cleared and the next release goes through.
func TestReleaseRAMCheck(t *testing.T) {
	sup, sw, w, u := heldSetup(t, "http://127.0.0.1:11434")
	u.remember(t.TempDir())
	u.memo = upstreamMemo{Tags: []json.RawMessage{json.RawMessage(`{"name":"big-moe"}`)}, NeedBytes: 42 * giB}
	avail := 20.0
	u.mem = func() (MemFact, bool) { return MemFact{RAMAvailableGiB: avail, RAMTotalGiB: 64}, true }
	now := time.Now()
	u.apply(true, now)
	if !u.held || !u.fbRunning {
		t.Fatal("setup: held with the standby")
	}

	u.apply(false, now) // in use 44 + need 42 = 86 GiB > 90 % of 64 = 57.6
	st, _ := w.Snapshot()
	if !u.held || !sup.isHeld("strata") || !u.fbRunning || st.UpstreamState != upstreamHeld {
		t.Fatalf("refused release: upstream stays held, standby serves: held=%v %+v", u.held, st)
	}
	b := st.UpstreamBlocked
	if b == nil || b.Reason != blockedMemory || b.NeedGiB != 42 || b.RAMAvailableGiB != 20 || b.LimitPercent != 90 {
		t.Fatalf("reason reported with its numbers: %+v", b)
	}
	if target, done := sw.acquire("http://127.0.0.1:8080"); target != "http://127.0.0.1:11434" {
		t.Fatalf("refused release: requests still on the standby, got %s", target)
	} else {
		done()
	}
	rev := st.Rev
	u.apply(false, now)
	if st, _ = w.Snapshot(); st.Rev != rev {
		t.Fatalf("same refusal again: no new revision (%d -> %d)", rev, st.Rev)
	}

	avail = 50 // in use 14 + 42 = 56 <= 57.6
	u.sample()
	if st, _ = w.Snapshot(); st.UpstreamBlocked != nil || u.blocked != nil {
		t.Fatalf("room again: block cleared by the sampler: %+v", st.UpstreamBlocked)
	}
	u.apply(false, now)
	if u.held || sup.isHeld("strata") || u.fbRunning {
		t.Fatalf("release with room: upstream started, standby stopped: held=%v", u.held)
	}

	u.memo.NeedBytes = 0 // need not learned yet: nothing to compare, the release goes through
	if u.ramBlock(0) != nil {
		t.Fatal("unknown need blocks nothing")
	}
	u.memo.NeedBytes, u.maxRAMPct = 42*giB, 0
	avail = 1
	if u.ramBlock(0) != nil {
		t.Fatal("max_ram_percent 0 = no check")
	}
}

// ADR-0226: the standby Ollama stops before the upstream starts and gives its RAM back, so the check must not count the
// standby's own memory as RAM in use. Counting it kept the server held while the standby served: a deadlock (need
// 15.1 GiB, 13.2 of 63.6 GiB available, the standby's runner held ~24 GiB; a release stayed refused for over two hours).
func TestReleaseRAMCheckExcludesStandby(t *testing.T) {
	noSettle(t)
	need := uint64(15462) << 20 // 15.1 GiB, a measured need of a large MoE server
	// setup models the node: while the standby runs, its working set is part of the measured available RAM's counterpart,
	// and its stop frees exactly that; frees=false models a standby whose stop freed nothing. treeGiB is what the live
	// reading of the standby's process tree reports - a partial read (its runner not in the child's job yet) is far
	// below what the stop really frees.
	setup := func(avail, standbyGiB, treeGiB float64, frees bool) (*Supervisor, *upstreamSwitch, *OllamaWatcher, *upstreamHold) {
		sup, sw, w, u := heldSetup(t, "http://127.0.0.1:11437")
		u.remember(t.TempDir())
		u.memo = upstreamMemo{Tags: []json.RawMessage{json.RawMessage(`{"name":"big-moe"}`)}, NeedBytes: need}
		u.mem = func() (MemFact, bool) {
			a := avail
			if frees && !u.fbRunning { // the standby stopped: its pages are available now
				a += standbyGiB
			}
			return MemFact{RAMAvailableGiB: a, RAMTotalGiB: 63.6}, true
		}
		u.standbyMem = func() (procMem, bool) {
			return procMem{Private: 8 * giB, Resident: uint64(treeGiB * float64(giB))}, true
		}
		u.apply(true, time.Now())
		if !u.held || !u.fbRunning {
			t.Fatalf("setup: held with the standby (held=%v standby=%v)", u.held, u.fbRunning)
		}
		return sup, sw, w, u
	}

	// 13.2 GiB available, the standby holds 24 GiB it gives back when it stops: 37.2 available, in use 26.4 + 15.1 = 41.5 <= 57.2
	sup, sw, w, u := setup(13.2, 24, 24, true)
	u.apply(false, time.Now())
	if st, _ := w.Snapshot(); u.held || sup.isHeld("strata") || u.fbRunning || st.UpstreamState == upstreamHeld {
		t.Fatalf("released with the standby's room: upstream started, standby stopped: held=%v standby=%v %+v", u.held, u.fbRunning, st)
	}
	if u.fbFreed < 23.99 || u.fbFreed > 24.01 {
		t.Fatalf("the stop's measured release is remembered for clearing a block: %v", u.fbFreed)
	}
	if target, done := sw.acquire("http://127.0.0.1:8080"); target != "http://127.0.0.1:8080" {
		t.Fatalf("after the release the upstream serves, got %s", target)
	} else {
		done()
	}

	// The live node (22:17:55): 6.5 of 63.6 GiB available next to a standby holding 24 GiB, but the live reading of its
	// process tree saw 0.1 GiB (the runner not in the child's job). The refusal must not rest on that reading - the stop
	// is measured (30.5 available, in use 33.1 + 15.1 = 48.2 <= 57.2) and the release goes through.
	sup, _, w, u = setup(6.5, 24, 0.1, true)
	u.apply(false, time.Now())
	if st, _ := w.Snapshot(); u.held || sup.isHeld("strata") || u.fbRunning || st.UpstreamState == upstreamHeld || u.blocked != nil {
		t.Fatalf("a partial reading of the standby's tree refused a release that fits: held=%v standby=%v %+v", u.held, u.fbRunning, st)
	}

	// The standby's 2 GiB do not make room: refused on the measured RAM after its stop (15.2 available, in use 48.4 +
	// 15.1 > 57.2). The standby serves again, so the node is not left without a service.
	sup, _, w, u = setup(13.2, 2, 2, true)
	u.apply(false, time.Now())
	if st, _ := w.Snapshot(); !u.held || !sup.isHeld("strata") || !u.fbRunning || st.UpstreamState != upstreamHeld {
		t.Fatalf("still too little RAM: refused after the stop, held with the standby again: held=%v standby=%v %+v", u.held, u.fbRunning, st)
	}
	if b := u.blocked; b == nil || b.Reason != blockedMemory || b.RAMAvailableGiB != 15.2 || b.NeedGiB != 15.1 || b.LimitPercent != 90 {
		t.Fatalf("refused with the measured numbers after the stop: %+v", b)
	}
	if st, _ := w.Snapshot(); st.UpstreamBlocked == nil || st.UpstreamBlocked.RAMAvailableGiB != 15.2 {
		t.Fatalf("reason reported: %+v", st.UpstreamBlocked)
	}

	// Without a running standby the measured available RAM decides
	_, _, _, u = setup(13.2, 0, 0, false)
	u.fbRunning = false
	if b := u.ramBlock(0); b == nil || b.RAMAvailableGiB != 13.2 {
		t.Fatalf("no standby: the measured available RAM decides: %+v", b)
	}

	// The standby claimed 24 GiB but its stop freed nothing: the check after the stop refuses the start on the measured
	// RAM - the two never stack on a standby that did not end in time. The server stays held and the standby serves
	// again, so the node is not left without a service.
	sup, _, w, u = setup(13.2, 24, 24, false)
	u.apply(false, time.Now())
	if st, _ := w.Snapshot(); !u.held || !sup.isHeld("strata") || !u.fbRunning || st.UpstreamState != upstreamHeld {
		t.Fatalf("stop freed nothing: refused after the stop, held with the standby again: held=%v standby=%v %+v", u.held, u.fbRunning, st)
	}
	if b := u.blocked; b == nil || b.Reason != blockedMemory || b.RAMAvailableGiB != 13.2 {
		t.Fatalf("reason reported after the stop with the measured numbers: %+v", b)
	}
}

// ADR-0226: once a stop of the standby has been measured, a release that would be refused anyway is refused without
// stopping the standby again (the stop costs the node its service for seconds), and a block is cleared again from that
// measured credit - never from a live reading of the standby's process tree, which is 0.1 GiB while it holds 24 GiB.
func TestRefusalCreditsMeasuredStandbyAndBlockClears(t *testing.T) {
	noSettle(t)
	sup, _, w, u := heldSetup(t, "http://127.0.0.1:11437")
	u.remember(t.TempDir())
	u.memo = upstreamMemo{Tags: []json.RawMessage{json.RawMessage(`{"name":"big-moe"}`)}, NeedBytes: uint64(15462) << 20}
	u.mem = func() (MemFact, bool) {
		a := 6.5
		if !u.fbRunning {
			a += 24 // the standby's stop makes its 24 GiB available
		}
		return MemFact{RAMAvailableGiB: a, RAMTotalGiB: 63.6}, true
	}
	u.standbyMem = func() (procMem, bool) { return procMem{Resident: giB / 10}, true } // a partial read: 0.1 GiB
	u.apply(true, time.Now())
	if !u.held || !u.fbRunning {
		t.Fatal("setup: held with the standby")
	}

	// Nothing measured yet: the release goes to the stop and the measurement (30.5 available, 48.2 <= 57.2: it fits)
	u.apply(false, time.Now())
	if u.held || u.fbRunning || sup.isHeld("strata") {
		t.Fatalf("first release decided on the measured RAM after the stop: held=%v standby=%v", u.held, u.fbRunning)
	}
	if !u.fbKnown || u.fbFreed < 23.99 {
		t.Fatalf("the stop's release is remembered: known=%v freed=%v", u.fbKnown, u.fbFreed)
	}

	// A release that does not fit is refused without stopping the standby again: 5 GiB available and a stop that freed
	// only 2 GiB before (in use 58.6 - 2 + 15.1 > 57.2). The standby keeps serving, the reason carries the measured
	// figures.
	sup, _, w, u = heldSetup(t, "http://127.0.0.1:11437")
	u.remember(t.TempDir())
	u.memo = upstreamMemo{Tags: []json.RawMessage{json.RawMessage(`{"name":"big-moe"}`)}, NeedBytes: uint64(15462) << 20}
	avail := 5.0
	u.mem = func() (MemFact, bool) { return MemFact{RAMAvailableGiB: avail, RAMTotalGiB: 63.6}, true }
	u.standbyMem = func() (procMem, bool) { return procMem{Resident: giB / 10}, true } // a partial read: 0.1 GiB
	u.fbFreed, u.fbKnown = 2, true                                                     // this standby's stop was measured to free only 2 GiB
	u.apply(true, time.Now())
	u.apply(false, time.Now())
	if st, _ := w.Snapshot(); !u.held || !sup.isHeld("strata") || !u.fbRunning || st.UpstreamState != upstreamHeld {
		t.Fatalf("refused on the measured credit, standby keeps serving: held=%v standby=%v %+v", u.held, u.fbRunning, st)
	}
	if b := u.blocked; b == nil || b.Reason != blockedMemory || b.RAMAvailableGiB != 5 || b.NeedGiB != 15.1 {
		t.Fatalf("refused with the measured numbers: %+v", b)
	}

	// Room again: the sampler clears the block from the measured credit, not from the 0.1 GiB the tree reads
	avail = 20 // of 63.6: in use 43.6 - 2 + 15.1 = 56.7 <= 57.2
	u.sample()
	if st, _ := w.Snapshot(); u.blocked != nil || st.UpstreamBlocked != nil {
		t.Fatalf("room again: block cleared from the measured credit: %+v", st.UpstreamBlocked)
	}
}

// ADR-0226: the router learns from the fact upstream_ram_check that the agent judges a release itself (max_ram_percent
// configured). Without the fact the router keeps its own memory pressure gate for a release.
func TestFactUpstreamRAMCheck(t *testing.T) {
	sup, sw, w, u := heldSetup(t, "http://127.0.0.1:11437")
	if !u.ramCheckEnabled() {
		t.Fatalf("setup: max_ram_percent %d configured - the RAM check is on, the fact belongs in the hello", u.maxRAMPct)
	}
	noCheck := 0
	fbCfg := &FallbackCfg{Child: "ollama", Upstream: "http://127.0.0.1:11437", MaxRAMPercent: &noCheck}
	if newUpstreamHold(sup, "strata", fbCfg, sw, w, quietLogger()).ramCheckEnabled() {
		t.Fatal("max_ram_percent 0 = no RAM check: no fact, the router keeps its own gate")
	}
	withoutStandby := newUpstreamHold(sup, "strata", nil, nil, w, quietLogger())
	if withoutStandby.ramCheckEnabled() {
		t.Fatal("no standby, no RAM check: no fact")
	}
}

// noSettle: the hold reads the released RAM a second time after releaseSettle; the tests' RAM is a function, no need to wait.
func noSettle(t *testing.T) {
	old := releaseSettle
	releaseSettle = 0
	t.Cleanup(func() { releaseSettle = old })
}

// withMargin: the need from a measured peak (needMarginPercent).
func withMargin(peak uint64) uint64 { return peak + peak*needMarginPercent/100 }

// ADR-0092 (agent 0.35.1): while the upstream runs, the sampler remembers its models and the peak of its private working
// set - not the whole working set with the expert-file pages it read, not its commit; the need is that peak plus the
// margin and only grows - a later, shorter run does not lower it.
func TestSampleLearnsUpstream(t *testing.T) {
	noSettle(t)
	up := &fakeOpenAI{}
	up.set(`{"id":"big-moe","status":{"value":"loaded"}}`)
	upSrv := httptest.NewServer(up)
	defer upSrv.Close()

	dir := t.TempDir()
	sup := &Supervisor{children: map[string]*childState{"strata": {}, "ollama": {}}}
	sup.Park("ollama")
	pct := 90
	fbCfg := &FallbackCfg{Child: "ollama", Upstream: "http://127.0.0.1:11434", MaxRAMPercent: &pct}
	w := newOllamaWatcher(upSrv.URL, upstreamOpenAI, quietLogger())
	u := newUpstreamHold(sup, "strata", fbCfg, newUpstreamSwitch(fbCfg), w, quietLogger())
	u.remember(dir)
	// As measured with a resident budget of 8: commit far above everything, the working set grows with read expert pages
	run := procMem{Private: 12 * giB, Resident: 20 * giB, Commit: 52 * giB}
	u.measure = func() (procMem, bool) { return run, true }
	u.mem = func() (MemFact, bool) { return MemFact{RAMAvailableGiB: 60, RAMTotalGiB: 64}, true } // room for the release
	u.cache = func() (uint64, bool) { return 10 * giB, true }

	w.poll(context.Background(), time.Now())
	u.sample()
	run.Private, run.Resident = 14*giB, 29*giB // long prompts: some private memory more, 15 GiB of expert pages read
	u.sample()
	m, err := loadUpstreamMemo(filepath.Join(dir, upstreamMemoFile))
	if err != nil || !m.known() || !strings.Contains(string(m.Tags[0]), "big-moe") {
		t.Fatalf("learned while running: models saved: %+v %v", m, err)
	}
	if m.NeedBytes != withMargin(14*giB) || m.PeakPrivateBytes != 14*giB || m.PeakResidentBytes != 29*giB ||
		m.PeakCommitBytes != 52*giB || m.Measure != needMeasure || m.Config != u.config {
		t.Fatalf("need = private peak + margin; working set and commit only for comparison: %+v", m)
	}
	tags, _ := w.UpstreamTags()
	if !sameRaw(tags, m.Tags) {
		t.Fatalf("saved models byte-equal to the watcher's, else every sample rewrites the file: %s vs %s", joinRaw(tags), joinRaw(m.Tags))
	}

	run.Private += needSaveStep / 2 // a small rise: kept in memory, not written at once
	u.sample()
	if m, _ = loadUpstreamMemo(filepath.Join(dir, upstreamMemoFile)); m.PeakPrivateBytes != 14*giB {
		t.Fatalf("a rise below needSaveStep is not written by the sampler: %d", m.PeakPrivateBytes)
	}
	if u.memo.PeakPrivateBytes != 14*giB+needSaveStep/2 {
		t.Fatalf("but it counts at once: %d", u.memo.PeakPrivateBytes)
	}

	u.apply(true, time.Now()) // end of this run: the hold writes the exact values
	if m, _ = loadUpstreamMemo(filepath.Join(dir, upstreamMemoFile)); m.PeakPrivateBytes != 14*giB+needSaveStep/2 {
		t.Fatalf("the hold writes the exact peak: %d", m.PeakPrivateBytes)
	}
	want := m.NeedBytes
	u.apply(false, time.Now())
	run.Private = 6 * giB // next run is short: the router held it before its pages came in
	u.sample()
	u.apply(true, time.Now())
	if m, _ = loadUpstreamMemo(filepath.Join(dir, upstreamMemoFile)); m.NeedBytes != want {
		t.Fatalf("a shorter run does not lower the need: %.1f GiB, want %.1f", gib(m.NeedBytes), gib(want))
	}
}

// ADR-0092: the RAM that becomes available when the server stops counts too - pages a driver holds for it outside its
// working set (pinned for the GPU) show only there - but not the part that went to the file cache (the expert pages it
// read are available, not freed). Also 0.26.1: the router holds the server seconds after it answers, before any sample -
// the hold itself must remember the models and the need, or the next start learns again.
func TestHoldLearnsWithoutSample(t *testing.T) {
	noSettle(t)
	up := &fakeOpenAI{}
	up.set(`{"id":"big-moe","status":{"value":"loaded"}}`)
	upSrv := httptest.NewServer(up)
	defer upSrv.Close()

	dir := t.TempDir()
	sup := &Supervisor{children: map[string]*childState{"strata": {}, "ollama": {}}}
	sup.Park("ollama")
	pct := 90
	fbCfg := &FallbackCfg{Child: "ollama", Upstream: "http://127.0.0.1:11434", MaxRAMPercent: &pct}
	w := newOllamaWatcher(upSrv.URL, upstreamOpenAI, quietLogger())
	u := newUpstreamHold(sup, "strata", fbCfg, newUpstreamSwitch(fbCfg), w, quietLogger())
	u.remember(dir)
	if u.startHeld(time.Now()) {
		t.Fatal("setup: nothing remembered, the server starts")
	}
	u.measure = func() (procMem, bool) { return procMem{Private: 12 * giB, Resident: 28 * giB, Commit: 52 * giB}, true }
	reads, cacheReads := 0, 0
	u.mem = func() (MemFact, bool) { // 20 GiB available before the stop, 52 GiB after: 32 GiB more available
		reads++
		if reads == 1 {
			return MemFact{RAMAvailableGiB: 20, RAMTotalGiB: 64}, true
		}
		return MemFact{RAMAvailableGiB: 52, RAMTotalGiB: 64}, true
	}
	u.cache = func() (uint64, bool) { // of those, 15 GiB went to the standby list (expert pages): 17 GiB freed for good
		cacheReads++
		if cacheReads == 1 {
			return 10 * giB, true
		}
		return 25 * giB, true
	}
	w.poll(context.Background(), time.Now()) // the server answers; no sample has run
	u.apply(true, time.Now())                // the router holds it at once
	m, err := loadUpstreamMemo(filepath.Join(dir, upstreamMemoFile))
	if err != nil || !m.known() {
		t.Fatalf("the hold remembered the models: %+v %v", m, err)
	}
	if m.ReleasedBytes != 17*giB || m.ReleasedToCacheBytes != 15*giB || m.PeakPrivateBytes != 12*giB || m.NeedBytes != withMargin(17*giB) {
		t.Fatalf("need = the larger of released without cache (17) and private (12) + margin: %+v", m)
	}
	if reads != 3 || cacheReads != 3 {
		t.Fatalf("RAM and cache read before the stop, right after it and after the settle time: %d/%d reads", reads, cacheReads)
	}
	sup2 := &Supervisor{children: map[string]*childState{"strata": {}, "ollama": {}}}
	sup2.Park("ollama")
	u2 := newUpstreamHold(sup2, "strata", fbCfg, newUpstreamSwitch(fbCfg), newOllamaWatcher(upSrv.URL, upstreamOpenAI, quietLogger()), quietLogger())
	u2.remember(dir)
	if !u2.startHeld(time.Now()) || !sup2.isHeld("strata") {
		t.Fatal("next start: held")
	}
}

// ADR-0092: a need an older agent stored as commit, or one learned under another start configuration, is discarded and
// learned again; the models stay, so the agent still starts held.
func TestNeedRelearned(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, upstreamMemoFile)
	tags := []json.RawMessage{json.RawMessage(`{"name":"big-moe"}`)}
	budget16 := []ChildSpec{{Name: "strata", Cmd: "strata.exe", Args: []string{"--resident-budget-gib", "16"}}, {Name: "ollama"}}
	setup := func(specs []ChildSpec) (*Supervisor, *upstreamHold) {
		sup := &Supervisor{specs: specs, children: map[string]*childState{"strata": {}, "ollama": {}}}
		sup.Park("ollama")
		pct := 90
		fbCfg := &FallbackCfg{Child: "ollama", Upstream: "http://127.0.0.1:11434", MaxRAMPercent: &pct}
		u := newUpstreamHold(sup, "strata", fbCfg, newUpstreamSwitch(fbCfg),
			newOllamaWatcher("http://127.0.0.1:9", upstreamOpenAI, quietLogger()), quietLogger())
		u.mem = func() (MemFact, bool) { return MemFact{RAMAvailableGiB: 10, RAMTotalGiB: 64}, true }
		return sup, u
	}

	// An older agent's file: the commit as need, no measure
	if err := saveUpstreamMemo(path, upstreamMemo{Tags: tags, NeedBytes: 52 * giB}); err != nil {
		t.Fatal(err)
	}
	sup, u := setup(budget16)
	u.remember(dir)
	if u.memo.NeedBytes != 0 || !u.memo.known() || u.ramBlock(0) != nil {
		t.Fatalf("commit of an older agent discarded, models kept, no check until learned: %+v", u.memo)
	}
	if !u.startHeld(time.Now()) || !sup.isHeld("strata") {
		t.Fatal("models remembered: still starts held")
	}
	m, _ := loadUpstreamMemo(path)
	if m.NeedBytes != 0 || m.Measure != needMeasure || m.Config != u.config || !m.known() {
		t.Fatalf("file rewritten with the new measure, models kept: %+v", m)
	}

	// Agent 0.35.0's file: the whole working set as need (measure "resident") - also discarded
	old := m
	old.Measure, old.PeakResidentBytes, old.NeedBytes = "resident", 29*giB, withMargin(29*giB)
	if err := saveUpstreamMemo(path, old); err != nil {
		t.Fatal(err)
	}
	_, u = setup(budget16)
	u.remember(dir)
	if u.memo.NeedBytes != 0 || u.memo.PeakResidentBytes != 0 || u.memo.Measure != needMeasure || !u.memo.known() {
		t.Fatalf("working-set need of agent 0.35.0 discarded, models kept: %+v", u.memo)
	}

	// Learned under budget 16; the same configuration keeps it
	m.PeakPrivateBytes, m.NeedBytes = 28*giB, withMargin(28*giB)
	if err := saveUpstreamMemo(path, m); err != nil {
		t.Fatal(err)
	}
	_, u = setup(budget16)
	u.remember(dir)
	if u.memo.NeedBytes != withMargin(28*giB) || u.ramBlock(0) == nil {
		t.Fatalf("same configuration: need kept and checked: %+v", u.memo)
	}

	// Another budget: learned again
	budget8 := []ChildSpec{{Name: "strata", Cmd: "strata.exe", Args: []string{"--resident-budget-gib", "8"}}, {Name: "ollama"}}
	_, u = setup(budget8)
	u.remember(dir)
	if u.memo.NeedBytes != 0 || u.memo.PeakPrivateBytes != 0 || !u.memo.known() || u.memo.Config != u.config {
		t.Fatalf("changed configuration: need learned again, models kept: %+v", u.memo)
	}
}

// releasedSince: the rise of available RAM minus the growth of the file cache; without a readable cache (Linux) the
// whole rise; a shrinking cache or falling RAM count as nothing.
func TestReleasedSince(t *testing.T) {
	noSettle(t)
	// Three snapshots: before the stop, right after it, after the settle time (snapRAM reads RAM, then the cache)
	avail, cache, cacheOK := []float64{20, 50, 52}, []uint64{10 * giB, 20 * giB, 21 * giB}, true
	i := 0
	u := &upstreamHold{}
	u.mem = func() (MemFact, bool) { return MemFact{RAMAvailableGiB: avail[i], RAMTotalGiB: 64}, true }
	u.cache = func() (uint64, bool) { v := cache[i]; i++; return v, cacheOK }
	run := func() release {
		i = 0
		before, _ := u.snapRAM()
		return u.releasedSince(before)
	}
	if r := run(); r.Hard != 21*giB || r.ToCache != 11*giB {
		t.Fatalf("Windows: 32 GiB more available, 11 GiB of it into the cache -> 21 GiB freed: %+v", r)
	}
	cacheOK = false
	if r := run(); r.Hard != 32*giB || r.ToCache != 0 {
		t.Fatalf("no cache reading (Linux): the whole rise counts: %+v", r)
	}
	cacheOK, avail, cache = true, []float64{20, 18, 19}, []uint64{10 * giB, 5 * giB, 5 * giB}
	if r := run(); r.Hard != 0 || r.ToCache != 0 {
		t.Fatalf("less RAM available and a smaller cache: nothing released: %+v", r)
	}
}

// The configuration print changes with every part of how the child starts, and only with that.
func TestChildConfig(t *testing.T) {
	print := func(sp ChildSpec) string {
		sp.Name = "strata"
		return (&Supervisor{specs: []ChildSpec{{Name: "ollama", Cmd: "ollama.exe"}, sp}}).childConfig("strata")
	}
	base := ChildSpec{Cmd: "strata.exe", Args: []string{"serve", "--resident-budget-gib", "16"}, Env: []string{"A=1"}}
	same := print(base)
	if same == "" || same != print(base) {
		t.Fatalf("stable print: %q", same)
	}
	changed := []ChildSpec{
		{Cmd: "strata2.exe", Args: base.Args, Env: base.Env},
		{Cmd: base.Cmd, Args: []string{"serve", "--resident-budget-gib", "8"}, Env: base.Env},
		{Cmd: base.Cmd, Args: base.Args, Env: []string{"A=2"}},
		{Cmd: base.Cmd, Cwd: "work", Args: base.Args, Env: base.Env},
		{Cmd: base.Cmd, Args: []string{"serve", "--resident-budget-gib"}, Env: []string{"16", "A=1"}}, // moved between lists
	}
	for _, sp := range changed {
		if print(sp) == same {
			t.Fatalf("change not seen: %+v", sp)
		}
	}
	if (&Supervisor{}).childConfig("strata") != "" {
		t.Fatal("no such child: empty print")
	}
}

func TestConfigMaxRAMPercent(t *testing.T) {
	base := "router:\n  url: https://r.example.net\nchildren:\n  - name: strata\n    cmd: strata.exe\n" +
		"  - name: ollama\n    cmd: C:/Users/x/AppData/Local/Programs/Ollama/ollama.exe\n    args: [serve]\n" +
		"tunnel:\n  upstream: http://127.0.0.1:8080\n  upstream_api: openai\n  upstream_child: strata\n  upstream_fallback:\n    child: ollama\n"
	c, err := loadConfig(writeCfg(t, base))
	if err != nil || c.Tunnel.UpstreamFallback.MaxRAMPercent == nil || *c.Tunnel.UpstreamFallback.MaxRAMPercent != 90 {
		t.Fatalf("default 90: %v %v", c, err)
	}
	if c, err := loadConfig(writeCfg(t, base+"    max_ram_percent: 0\n")); err != nil || *c.Tunnel.UpstreamFallback.MaxRAMPercent != 0 {
		t.Fatalf("0 = no check, accepted: %v", err)
	}
	for _, bad := range []string{"40", "100"} {
		if _, err := loadConfig(writeCfg(t, base+"    max_ram_percent: "+bad+"\n")); err == nil {
			t.Fatalf("max_ram_percent %s accepted", bad)
		}
	}
}

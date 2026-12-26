package main

import (
	"os"
	"sync"
	"testing"
	"time"
)

// A release with no deadline must wait for every accepted standby answer, not stop after a fixed cap.
func TestUpstreamSwitchDrainWithoutDeadlineWaitsForInflight(t *testing.T) {
	sw := &upstreamSwitch{fallback: "http://127.0.0.1:11434", on: true}
	_, done := sw.acquire("http://127.0.0.1:8080")
	returned := make(chan bool, 1)
	go func() { returned <- sw.drain(0) }()
	select {
	case ok := <-returned:
		t.Fatalf("drain(0) returned before the standby request ended: %v", ok)
	case <-time.After(300 * time.Millisecond):
	}
	done()
	select {
	case ok := <-returned:
		if !ok {
			t.Fatal("drain(0) did not report a drained standby")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("drain(0) did not return after the standby request ended")
	}
}

// A positive wait is a bounded drain and still expires while the standby is busy.
func TestUpstreamSwitchDrainPositiveDeadlineStillExpires(t *testing.T) {
	sw := &upstreamSwitch{fallback: "http://127.0.0.1:11434", on: true}
	_, done := sw.acquire("http://127.0.0.1:8080")
	if sw.drain(60 * time.Millisecond) {
		t.Fatal("bounded drain succeeded while a request was in flight")
	}
	done()
	if !sw.drain(time.Second) {
		t.Fatal("bounded drain failed after the request ended")
	}
}

// stopFallback must not mark the standby held or stop it while answers are still running.
func TestStopFallbackDoesNotHoldBusyStandby(t *testing.T) {
	var mu sync.Mutex
	running := true
	var sup *Supervisor
	sup = &Supervisor{children: map[string]*childState{
		"strata": {},
		"ollama": {Running: true, kill: func() {
			mu.Lock()
			running = false
			mu.Unlock()
			sup.mu.Lock()
			sup.children["ollama"].Running = false
			sup.mu.Unlock()
		}},
	}}
	sw := &upstreamSwitch{fallback: "http://127.0.0.1:11434", on: true}
	_, done := sw.acquire("http://127.0.0.1:8080")
	u := &upstreamHold{sup: sup, child: "strata", fbChild: "ollama", fbRunning: true, sw: sw, log: quietLogger()}
	returned := make(chan bool, 1)
	go func() { returned <- u.stopFallback() }()
	time.Sleep(250 * time.Millisecond)
	if sup.isHeld("ollama") {
		t.Fatal("standby was held while an accepted answer was still running")
	}
	mu.Lock()
	stillRunning := running
	mu.Unlock()
	if !stillRunning {
		t.Fatal("standby was stopped before its accepted answer ended")
	}
	done()
	select {
	case stopped := <-returned:
		if !stopped || !sup.isHeld("ollama") {
			t.Fatalf("standby was not stopped after the drain: stopped=%v held=%v", stopped, sup.isHeld("ollama"))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stopFallback did not finish after the drain")
	}
}

// Env-gated: prove the swap still waits after the old two-minute deadline.
func TestStopFallbackWaitsPastLegacyTwoMinuteDeadline(t *testing.T) {
	if _, ok := os.LookupEnv("SKIRNIR_RUN_LONG_DRAIN"); !ok {
		t.Skip("set SKIRNIR_RUN_LONG_DRAIN=1 to run the 125-second drain test")
	}
	var sup *Supervisor
	sup = &Supervisor{children: map[string]*childState{"strata": {}, "ollama": {Running: true, kill: func() {
		sup.mu.Lock()
		sup.children["ollama"].Running = false
		sup.mu.Unlock()
	}}}}
	sw := &upstreamSwitch{fallback: "http://127.0.0.1:11434", on: true}
	_, done := sw.acquire("http://127.0.0.1:8080")
	u := &upstreamHold{sup: sup, child: "strata", fbChild: "ollama", fbRunning: true, sw: sw, log: quietLogger()}
	returned := make(chan bool, 1)
	go func() { returned <- u.stopFallback() }()
	time.Sleep(125 * time.Second)
	select {
	case <-returned:
		t.Fatal("standby stopped at the old two-minute cap while its answer was running")
	default:
	}
	if sup.isHeld("ollama") {
		t.Fatal("standby was held before the accepted answer ended")
	}
	done()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("stopFallback did not finish after the long drain")
	}
}

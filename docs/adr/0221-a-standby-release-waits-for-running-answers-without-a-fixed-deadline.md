---
status: proposed
date: 2026-12-26
decision-makers: operator
---

# A standby release waits for running answers without a fixed deadline

> Refines [ADR-0033](0033-standby-ollama-while-the-server-is-held.md) and
> [ADR-0036](0036-switching-to-the-standby-waits-for-a-gap.md).

## Context and Problem Statement

A release stops the standby Ollama before starting the OpenAI-compatible server. `upstream_hold.go` gave that drain a
fixed two-minute cap (`fallbackDrain = 2 * time.Minute`). Local agent or tool requests can run longer than two minutes;
the cap silently truncates an accepted answer before the server starts.

## Decision Drivers

* An accepted answer must not be cut off by a release.
* The standby and the server must still never share the card.
* A stuck client must remain diagnosable; no silent cap may hide it.
* Existing GPU nodes without long requests keep behaving as before.

## Considered Options

* Keep the two-minute cap.
* Wait without a deadline until `upstreamSwitch.inflight` reaches zero, then stop the standby and start the server.
* Reject a release when a standby request is running instead of waiting.

## Decision Outcome

Chosen option: "Wait without a deadline", because the router already routes new requests elsewhere once the release
starts, and only accepted answers remain on the standby. `fallbackDrain` becomes `0`; `drain(wait)` treats `wait <= 0`
as no deadline and positive waits as bounded. `stopFallback` still sets the watcher to starting before the drain and
stops the standby only after `inflight == 0`. A stuck answer is visible in the router/agent status and can be ended by
the client or an agent restart; timeout policy stays at the request layer.

### Consequences

* Good: no accepted stream is truncated by a process switch.
* Good: router admission deadlines and request timeouts remain the only bounded waits.
* Bad: a genuinely stuck standby request can delay a server release until it ends or is stopped.
* Bad: the old warning for a missed two-minute deadline no longer fires because the drain has no deadline.

### Confirmation

`agent/upstream_hold_drain_test.go`: `TestUpstreamSwitchDrainWithoutDeadlineWaitsForInflight`,
`TestUpstreamSwitchDrainPositiveDeadlineStillExpires`, `TestStopFallbackDoesNotHoldBusyStandby`, and the env-gated
`TestStopFallbackWaitsPastLegacyTwoMinuteDeadline`.

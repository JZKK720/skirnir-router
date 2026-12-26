---
status: proposed
date: 2026-12-26
decision-makers: operator
---

# A request waits for a standby release within its admission deadline

> Refines [ADR-0033](0033-standby-ollama-while-the-server-is-held.md),
> [ADR-0036](0036-switching-to-the-standby-waits-for-a-gap.md) and
> [ADR-0174](0174-no-hold-while-the-openai-compatible-server-is-starting.md), following
> [ADR-0221](0221-a-standby-release-waits-for-running-answers-without-a-fixed-deadline.md).

## Context and Problem Statement

After ADR-0221 the agent's standby drain has no deadline: a release waits for every accepted standby answer. The router
still waited for a release or a standby switch only up to `openai_node.START_WAIT_S` (180 s). A request for the held
server's model that arrived while a long standby answer was still running therefore gave up after three minutes and got
503, although the request's own admission budget (up to `modes.admission.max_wait_s` or `routing.deadline_ms`) was still
open. On a single-GPU host with one long standby turn this made the model unreachable for the rest of that turn.

## Decision Drivers

* A release that waits for a long accepted answer must be waited for as long as the request may wait anyway.
* `modes.admission` and `routing.deadline_ms` must stay the single source for how long a request may wait.
* Direct callers and existing tests of `ensure_loaded` and `ensure_standby` must keep the fixed default timeout.
* No new configuration key and no protocol change.

## Considered Options

* Raise `START_WAIT_S` to the largest admission budget. Rejected: a voice request with a 60 s budget would then wait 30
  minutes, and a router with `max_wait_s: 600` would still fail at 180 s.
* Pass the request's admission deadline through `proxy.dispatch` into the relay and from there into
  `ensure_loaded` and `ensure_standby` as an optional `deadline`. Chosen.
* Make the release wait unbounded in the router. Rejected: it would outlive the client request and leave no bound.

## Decision Outcome

Chosen option: "Pass the admission deadline". `_route_inner` passes `acquire.deadline_at` to `dispatch`; the relay
keeps it and hands it to `ensure_loaded` and `ensure_standby`. Both take an optional `deadline` (epoch seconds) that
overrides `timeout_s` for the release/standby wait; when it is absent the previous fixed `START_WAIT_S` behavior remains.
A released server that still has not loaded its model when the deadline passes returns `False` and the request moves to
its next candidate or gets the usual 503, as before. `switch_wait` already used the admission deadline. No configuration
key, default or wire format changes.

### Consequences

* Good: a long standby drain no longer turns a still-within-budget request into a 503 after 180 s.
* Good: interactive requests keep their short wait budget; normal and batch requests use theirs.
* Bad: a stuck standby drain can hold a request until its admission deadline instead of 180 s; it is still bounded.
* Neutral: callers that do not pass a deadline (tests, helpers) behave exactly as before.

### Confirmation

`test/selftest_openai_node_release.py` (deadline overrides a short timeout for a slow release; an earlier deadline bounds
the wait instead of `timeout_s`; `proxy.dispatch` passes the deadline to the relay) and
`test/selftest_switch_waits_for_gap.py` (deadline bounds the gap wait and the standby wait). Existing release, gap,
standby and hold tests stay green.

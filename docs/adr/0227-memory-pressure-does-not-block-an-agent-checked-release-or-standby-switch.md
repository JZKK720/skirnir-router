---
status: proposed
date: 2026-12-28
decision-makers: operator
---

# Memory pressure does not block an agent-checked release or standby switch

> Refines [ADR-0226](0226-a-standby-release-does-not-count-the-standbys-own-ram.md) (which did this for the release
> branch of `assess` only) and [ADR-0108](0108-one-pure-node-assessment-for-selection-and-explanation.md).

## Context and Problem Statement

ADR-0226 let the router leave a *release* of a held OpenAI-compatible server to the agent's own RAM check when the
agent reports `upstream_ram_check`. Two other actions do the same thing the release does - stop the process that holds
most of the RAM before anything loads - and the router's own `modes.memory_pressure` still refused them:

* the **standby switch** (`scheduler.assess`, `n.standby_switch(model)`): a request for a model only the standby Ollama
  has. The hold stops the server (its memory is the larger part of what the router's figure counts) and the fit is
  measured against `standby_budget_gib`, the empty node.
* the **prewarm release** (`poll.prewarm`): the node is free again after a hold and the router releases the held server.
  The release stops the standby first.

On a 64 GiB node running a 30 GiB model on a 24 GiB card, `memory_pressure` sits at `min_free_gib` on and off all day
(a free RAM figure that moves between about 6 and 8 GiB), and the journal shows prewarm skips on `memory pressure`, and
requests served only after waiting out the pressure for a standby switch. All of these frees happen before a load.

## Decision Drivers

* An action that stops the memory holder before it loads must not be refused by a figure that counts that memory.
* One rule for the three branches (release, standby switch, prewarm release) of an OpenAI-compatible node whose agent
  checks the RAM itself: the agent's verdict decides.
* Cold loads, the Ollama plan, older agents and every other use of `modes.memory_pressure` stay as
  they are.
* No new protocol field, no new configuration key.

## Considered Options

1. Lower `modes.memory_pressure.min_free_gib` on the node.
2. Extend ADR-0226 to the standby switch and the prewarm release: `upstream_ram_check` also lifts the router's memory
   pressure gate there, while the fit / the agent's own check still decides.
3. Also lift the gate for agents without the fact.

## Decision Outcome

Chosen option: "Extend ADR-0226 to the standby switch and the prewarm release" (2), because the memory figure is wrong
for the same reason in all three places: it counts the process the router itself is about to stop.

* `scheduler.assess`, standby-switch branch: the router's `memory_pressure` is skipped when the node reports
  `upstream_ram_check` - the same condition as the release branch (ADR-0226), not a second predicate. The model still has
  to fit `standby_budget_gib`. The fact is deliberately not tied to `gpu_present`: a node whose card the agent does not
  probe (`gpu.probe: none`) reports `gpu_present: false` and still has a standby; the fact already implies an
  OpenAI-compatible upstream with a fallback and `max_ram_percent`.
* `poll.prewarm`: `memory_pressure` no longer skips the prewarm when this is a release of a held server
  (`upstream_ram_check`, OpenAI-compatible upstream, not `loads_single_models`, `upstream_state == held`). The release
  then sends `upstream-release`; the agent stops the standby, measures the RAM and refuses with `upstream_blocked` if
  it does not fit (ADR-0226). Any other prewarm keeps the gate.
* Not changed: the release branch already made this decision (ADR-0226); cold loads, the Ollama prewarm plan and the
  residency rule keep the gate; `modes.memory_pressure` and `tunnel.upstream_fallback.max_ram_percent` keep their
  meaning. Older agents (without the fact) and older routers behave exactly as before.

### Consequences

* Good: a standby switch and a prewarm release are no longer refused during a memory-pressure period that the release
  itself would end.
* Good: the refusal, if any, is the agent's own, with its measured numbers.
* Bad: on a node whose agent checks RAM, the router no longer independently guards these two actions. With
  `max_ram_percent` 90 a refused release can retry at the agent's sample interval (30 s) after a stop of the standby.
* Neutral: the standby-switch branch uses the same condition as the release branch, so a node with the fact that
  reports `gpu_present: false` (an unprobed card) also skips the gate.

### Confirmation

`test/selftest_node_assessment.py` (standby switch under memory pressure with `upstream_ram_check` is not blocked; a
cold load with the fact still is), `test/selftest_standby_switch.py` (candidate with the fact, blocked without it),
`test/selftest_openai_node_release.py` (prewarm release under memory pressure with the fact sends `upstream-release`,
without it sends nothing). `test/selftest_server_while_standby.py`, `test/selftest_upstream_blocked.py` and the matrix
in `test/selftest_node_assessment.py` stay green.

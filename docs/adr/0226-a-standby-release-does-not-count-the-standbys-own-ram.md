---
status: proposed
date: 2026-12-27
decision-makers: operator
---

# A standby release does not count the standby's own RAM

> Refines [ADR-0037](0037-agent-starts-the-server-held-and-checks-ram.md) (the RAM check before a start) and
> [ADR-0108](0108-one-node-assessment-for-selection-and-explanation.md) (the release branch of `assess`).

## Context and Problem Statement

The agent keeps the held OpenAI-compatible server stopped when starting it would take the RAM over
`tunnel.upstream_fallback.max_ram_percent`: RAM in use plus the remembered need, against the limit. A node with a
standby Ollama that serves during the hold was refused for over two hours: 13.2 of 63.6 GiB available, the server's
need 15.1 GiB, the limit 90 %. The standby's llama-server runner held about 24 GiB of working set (22 GiB model in
VRAM, the rest mapped model pages), and `memoryFact` (the operating system's available RAM) counts those pages as in
use. The standby is stopped before the server starts, so its working set is free for the start: the check refused a
start that would have fit.

The router carries the same figure in its own gate. `modes.memory_pressure` marks a node under pressure when the
reported available RAM (or free commit) stays below `min_free_gib` for `polls` heartbeats, and `scheduler.assess`
returns `memory_pressure` for a release under that pressure before it reads the agent's verdict. The same 24 GiB
made that figure flap around the threshold all day (39 changes in one day on a node that keeps about 8 GiB free next
to the server) and blocked releases the agent would have allowed.

## Decision Drivers

* A release the agent's own check allows must not be refused by a figure that counts memory the release frees.
* A release the agent refuses must be explained with the agent's numbers; one gate decides, not two.
* Nodes with older agents, and every other use of `modes.memory_pressure` (cold loads, prewarm), stay as they are.
* The protocol stays additive: an older router ignores the new fact, an older agent sends none.

## Considered Options

1. Only fix the agent's check (subtract the standby's working set) and leave the router's gate.
2. Only fix the router (skip its memory pressure on a release) and leave the agent's check.
3. Fix the agent's check and let the router leave a release to the agent's verdict once the agent says it checks the
   RAM (new fact `upstream_ram_check`), instead of applying its own memory pressure to a release.
4. Lower `modes.memory_pressure.min_free_gib` on the node.

## Decision Outcome

Chosen option: "Fix the agent's check and let the router leave a release to it" (3), because the agent has the exact
measurement (the process tree of the standby and of the server) and the router only a coarse figure that includes
the standby's pages. Both gates read the same fact, so the one that knows the numbers decides.

* Agent 0.46.2: `ramBlock` subtracts the working set of the standby's process tree (`Supervisor.childMemory`) while the
  standby runs, because `stopFallback` stops it before `sup.Release` starts the server. The `upstream_blocked` figures
  reported to the router keep the measured available RAM; only the decision uses the room the stop frees. The subtraction
  is a prediction: after the standby has stopped the agent reads the RAM once more without it and starts the server only
  if the measured figure has room (a standby that did not end in time, or pages the driver did not return, keep the
  server held and the standby serving again). The agent sends the fact `upstream_ram_check` when the check is configured
  (`max_ram_percent` not 0).
* Router 0.80.4: `registry.node_spec_from_entry` passes the fact to `Node.upstream_ram_check`; `scheduler.assess`
  appends its own `memory_pressure` for a release only without that fact. The agent's `upstream_blocked` still yields
  `memory_pressure` with `agent: true` and its numbers. Cold loads, prewarm and the standby switch keep the gate.

### Consequences

* Good: a release is refused only when the start would really exceed the limit, and the refusal names the agent's
  numbers.
* Good: one decision per release; the router's flapping figure cannot block a release the agent allows.
* Good: older agents and older routers keep working and behave as before (the fact is optional).
* Bad: on a node with the fact, the router no longer independently guards a release against RAM pressure; it relies on
  the agent's check (which is the measured one).
* Neutral: `modes.memory_pressure` still governs cold loads, prewarm, the standby switch and the busy heuristic of a
  light game, where the standby's memory is not freed before the load.

### Confirmation

`agent/upstream_start_held_test.go`: `TestReleaseRAMCheckExcludesStandby` (released with the standby's room; still
refused with only 2 GiB of standby; without a running standby the measured figure decides) and `TestFactUpstreamRAMCheck`
(the fact only with a configured check). `test/selftest_server_while_standby.py` (a node with the fact is a release
candidate under memory pressure, the agent's block still refuses, an agent without the fact keeps the gate) and
`test/selftest_openai_node_standby.py` (the fact reaches the node spec). `test/selftest_upstream_blocked.py` and
`test/selftest_node_assessment.py` stay green.

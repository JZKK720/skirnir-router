---
status: proposed
date: 2026-12-26
decision-makers: operator
---

# A node without a GPU gets main-memory room for a standby switch

> Refines [ADR-0102](0102-the-agent-starts-without-a-gpu-and-the-router-sizes-such-a-node-by-main-memory.md) and
> [ADR-0108](0108-one-node-assessment-for-selection-and-explanation.md).

## Context and Problem Statement

For a node without a GPU (`gpu_present: false`), cold loads and prewarm use main-memory budgets, but
`Node.standby_budget_gib()` always called `card_budget_gib()`. Such a node has `vram_total_gib == 0`, so a standby switch
for a model only the standby Ollama has was refused even when the reported main memory had room.

## Decision Drivers

* No-GPU nodes must be able to switch from a held OpenAI-compatible server to their standby Ollama.
* Existing GPU nodes must keep the card minus reserve, desktop baseline and foreign-VRAM budget unchanged.
* The budget must use the same main-memory rule as `empty_room_gib` and the too-large test.

## Considered Options

* Keep `card_budget_gib()` for every node and require a fake VRAM value.
* Use `empty_room_gib(self, self.state)` on a node without a GPU, and keep `card_budget_gib(self.state)` on a GPU node.
* Add a new configuration key for a per-node memory budget.

## Decision Outcome

Chosen option: "Use `empty_room_gib(self, self.state)` on a node without a GPU", because it is the existing ADR-0102
formula already used for empty-node fits and the too-large test, and because the stopped side frees its main memory.
`standby_budget_gib()` returns `max(0.0, empty_room_gib(self, self.state))` when `gpu_present` is false; GPU behavior is
unchanged.

### Consequences

* Good: a no-GPU AMD node can reach standby models without fake VRAM in configuration.
* Good: the reserve follows the node state and `memory_pressure.min_free_gib` as existing budgets do.
* Bad: the budget is an empty-node approximation; the real model load still depends on host RAM/VRAM placement and is
  verified by live tests.

### Confirmation

New checks in `test/selftest_cpu_node.py` and `test/selftest_node_assessment.py` (standby budget equals main memory minus
the larger reserve; no-GPU standby switch fits); existing GPU standby checks remain green.

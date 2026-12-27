---
status: proposed
date: 2026-12-27
decision-makers: operator
---

# The container router publishes on non-Ollama host ports

> Refines [ADR-0116](0116-an-official-container-image-for-the-router.md) (the official router image and compose example).

## Context and Problem Statement

The router compose example published `11434:11434` and `11435:11435`. Host port 11434 is Ollama Desktop's default API
port. On a host that also runs Ollama Desktop, starting or rebuilding the router container could claim that port, so the
Desktop client could no longer reach its local Ollama endpoint or complete cloud sign-in. The collision is avoidable in
the example without changing the router's internal listeners or the systemd deployment.

## Decision Drivers

* Leave the host's default Ollama ports 11434 and 11435 free for Ollama Desktop.
* Keep the router's internal configuration and listeners unchanged: it still listens on 11434 and 11435 inside the
  container.
* Keep host installs and existing configuration keys unchanged.
* Make the mapping explicit and testable, not dependent on an operator remembering to edit the example.

## Considered Options

* Keep `11434:11434`/`11435:11435` and document that Ollama users must edit compose. Rejected: the shipped default would
  still break Ollama Desktop on the same host.
* Move the router's internal listen ports as well. Rejected: that would change configuration and agent/client URLs
  unnecessarily.
* Publish the container router on host `21434` and `21435` while keeping internal `11434` and `11435`. Chosen.

## Decision Outcome

Chosen option: "Publish on host 21434/21435". `router/compose.yaml` maps `21434:11434` for the API and `21435:11435`
for the control port; the container still listens on 11434/11435. Clients and agents using the container example use
host ports 21434 and 21435. The systemd installation and all router configuration keys keep their ports and defaults.

### Consequences

* Good: a fresh `docker compose up -d` no longer competes with Ollama Desktop on 11434/11435.
* Good: no changes to router configuration, protocol or the host installation.
* Bad: clients, agents and the web UI for the container install use different host ports from the host installation;
  the README and installation guide state the mapping.
* Neutral: an operator can still remap the published ports or change the internal configuration if needed.

### Confirmation

`test/selftest_container_image.py` asserts the compose mapping is exactly `21434:11434` and `21435:11435`. The container
smoke test continues to probe the image's internal API and health check; `test/check_public_changes.py` and
`test/check_adr_index.py` cover publication and index consistency.

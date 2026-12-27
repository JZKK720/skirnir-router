---
status: proposed
date: 2026-12-27
decision-makers: operator
---

# The router image is published to GitHub Container Registry

> Extends [ADR-0116](0116-an-official-container-image-for-the-router.md) (official router image) and
> [ADR-0121](0121-the-router-image-installs-its-own-complete-hash-lock-on-the-official-python-image.md).

## Context and Problem Statement

The repository builds and tests the router image (`router/Dockerfile`) but publishes it nowhere. Operators must build
it from a release or clone before they can run `router/compose.yaml`, and there is no shared, versioned image to deploy
from CI. Publishing must keep the project's supply-chain guarantees: pinned action versions, minimal token permissions,
no long-lived registry secret and tags that map to a commit.

## Decision Drivers

* A published router image that matches the tested Dockerfile and lock, downloadable without a local build.
* No new secret: use the workflow's `GITHUB_TOKEN` with the smallest permission that can push.
* Immutable references per commit and human-readable tags for releases and `main`.
* Keep the existing CI build and smoke tests as the build gate; publishing only runs after merge or on a dispatch.
* Support only what the container lock actually ships: the lock's wheels are x86_64, so `linux/amd64` is published.

## Considered Options

* Publish `router/` to `ghcr.io/<owner>/skirnir-router` on pushes to `main` and tags `v*` with `docker build`/`docker
  push` and `GITHUB_TOKEN`. Chosen.
* Publish only on release tags. Rejected for now: `main` needs a deployable image without waiting for a release, and a
  tag-only workflow can be added later without changing the package.
* Publish the decision service images too. Rejected for this decision: they need model files and a separate build; a
  later ADR can extend the same pattern.
* Keep building locally only. Rejected: it leaves the container path without a shared artifact.

## Decision Outcome

Chosen option: "Publish the router image from `main` and `v*` tags". `.github/workflows/router-image.yml` builds
`router/Dockerfile` for `linux/amd64`, tags every push with `sha-<12>` and the `VERSION` from
`router/skirnir_router/common.py`, adds `main` for pushes to `main` and `latest` for `v*` tags, and pushes with
`GITHUB_TOKEN` (`contents: read`, `packages: write`). Actions are pinned to full commit SHAs (ADR-0055). No image is
pushed on pull requests; the existing `container` job still builds and smoke-tests every PR before merge.

### Consequences

* Good: a router image is available from GHCR for `main` and releases, built from the same Dockerfile and lock CI tests.
* Good: no registry secret and no new trusted dependency; the workflow has no `pull_request` trigger.
* Bad: GHCR availability and the owner namespace become an operational dependency; an org policy that disables
  `packages: write` would fail the workflow.
* Neutral: only `linux/amd64` is published, matching the container lock's wheels.

### Confirmation

The workflow follows `test/selftest_container_image.py`'s image checks; the next self-test addition asserts the
workflow's pinned `uses:` lines and that its tags include the SHA, version and `main`/`latest` conditions. The existing
`container` job remains the build/smoke authority.

# CI pipelines

Generated from `.github/workflows/` on `main`; the workflow files are the source of truth. Standards: `~/projects/docs/standards/ci-pipelines.md` and `runners.md`.

## Workflows

| File | Triggers | Notes |
|---|---|---|
| `ci.yml` | push (main), pull_request | Tests, vet, govulncheck and an image build on every push and PR; a v* tag also publishes the image to GHCR. |

## Jobs

| Workflow | Job | Runner | Timeout (min) |
|---|---|---|---|
| `ci.yml` | test | hosted (`ubuntu-latest`) | 15 |
| `ci.yml` | image | hosted (`ubuntu-latest`) | 20 |
| `ci.yml` | release-binaries | hosted (`ubuntu-latest`) | 15 |

## Runners

This repository is public: every job runs on GitHub-hosted runners. The homelab pools never run public repositories.

## Rules

- Every action is pinned by commit SHA (version in a comment); Dependabot keeps them current.
- Token permissions are restricted (workflow-level or per job).
- Every job has `timeout-minutes`.
- Every workflow has a `concurrency` group (PR runs cancel when superseded; publishing is never cancelled).

# runner-scaling

Ephemeral, autoscaled GitHub Actions runners on one Docker host (Go). One fresh runner per queued job, removed after
it. Built on `actions/scaleset` (public preview). Start with `docs/SECURITY-POSTURE.md`; reference in `README.md`.

## Commands

```sh
gofmt -l .                                   # must print nothing
go vet ./... && go test -race -count=1 ./...
CGO_ENABLED=0 go test -c -o /dev/null ./internal/fence    # CI compiles the fence test without cgo; keep it buildable that way
go build ./cmd/runner-scaling
```

- CI also runs govulncheck and an image build, and CI only sees pushed branches.
- `scripts/check-runner-image.sh` and `scripts/e2e-onboarding.sh` are the heavier checks; they need Docker.
- **Never point this repo's own CI at the homelab self-hosted runners** (it would depend on the thing it builds).

## Navigating the code

Packages: `internal/scaler` (GitHub long-poll), `guard` (builds containers from `guard.yaml`), `fence` (nftables table keeping runner networks off private address space), `jit`,
`ghapi`, `onboard`, `dashboard`, `api`. Entry points: `cmd/runner-scaling`, `cmd/runners`.

## Invariants (do not break)

Three components with deliberately separate privileges (see the diagram in `README.md`):

- **The scaler holds the GitHub credential and no Docker access.**
- **The guard builds containers from `guard.yaml` and has no network, no GitHub credential, no Docker socket, and is not root.**
- **`docker-policy` alone holds the Docker socket** and refuses any call that is not exactly what `guard.yaml` builds.
- Never widen one component's privileges to fix a bug in another; fix the boundary instead.
- The scaler is outbound-only (long poll); do not add an inbound webhook endpoint.
- Runners are single-use; nothing may reuse a runner or leave slots idle.

## Workflow

- Branch for work. Commit only when asked. Never push or open a PR until the owner confirms.
- Every bug fix gets a regression test that fails without the fix.
- Ask before adding a dependency. The project is 0.x: record user-visible changes in `CHANGELOG.md`.

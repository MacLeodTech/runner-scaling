# Releases

How releases are numbered, what a release publishes, how to cut one, and how to roll one out or back. What changed in each
version is in [CHANGELOG.md](CHANGELOG.md).

## Versioning

[Semver](https://semver.org/). Until 1.0, a minor version (0.15 to 0.16) may change the config or flags, so read the changelog
before moving across one. A patch version (0.15.0 to 0.15.1) is fixes, CI and docs, and does not change the config.

## What a release publishes

A `v*` tag runs CI, and CI publishes all of this:

| Artifact | Where | Notes |
|---|---|---|
| Container image | `ghcr.io/macleodtech/runner-scaling` | Tags `X.Y.Z`, `X.Y` (moves with each patch), `latest` (every stable release; not pre-releases with a `-`, such as `v1.0.0-rc1`) and the commit SHA. `latest` exists from 0.15.1. |
| Provenance attestation | GitHub | `gh attestation verify oci://ghcr.io/macleodtech/runner-scaling:X.Y.Z -R MacLeodTech/runner-scaling` |
| Keyless cosign signature | GHCR | Checked by CI right after signing, so a release with no real signature fails. Command in the README's Setup section. |
| `runners` CLI | GitHub release | linux and darwin, amd64 and arm64 |
| `runner-scaling` setup tool | GitHub release | linux, amd64 and arm64 (`init`, `doctor`, `pin-tenant`) |
| `SHA256SUMS` | GitHub release | for the binaries |

## Cutting a release

Work on a branch, and get the owner's go-ahead before pushing, opening a PR or tagging (see `CLAUDE.md`).

1. In `CHANGELOG.md`, rename `[Unreleased]` to `[X.Y.Z] - YYYY-MM-DD` and leave a new empty `[Unreleased]` above it.
2. For a new minor version, change the image pins from `runner-scaling:<old X.Y>` to `<new X.Y>` in `examples/compose.yaml`,
   `docs/QUICKSTART.md` and `docs/TROUBLESHOOTING.md`. (`runner-scaling init` rewrites whatever minor the example names, so the
   onboarding test does not depend on this, but the docs should match.)
3. Run the checks (or `scripts/pre-push.sh`): `gofmt -l .` prints nothing, `go vet ./...`, `go test -race -count=1 ./...`.
4. Open a PR and wait for CI: `test`, CodeQL, and `image` (which builds the image and runs the onboarding e2e) must pass.
5. Merge (squash), then tag `main`: `git tag -a vX.Y.Z -m vX.Y.Z && git push origin vX.Y.Z`.
6. Watch the tag's CI run (`gh run list --branch vX.Y.Z`). It publishes the image, signs it and attaches the binaries.
7. Check the result: `docker buildx imagetools inspect ghcr.io/macleodtech/runner-scaling:latest` and `...:X.Y.Z` show the same
   digest, and `docker run --rm ghcr.io/macleodtech/runner-scaling:X.Y.Z version` prints `vX.Y.Z`.

## Rolling one out

Compose only pulls a tag that is missing locally, so a moving tag (`latest`, `0.15`) can quietly start an old local copy.
Pull before you restart: `docker pull ghcr.io/macleodtech/runner-scaling:<tag>`, then recreate the stack. For this project's own
homelab stack, `autoscale.sh up` does the pull and prints the version it resolved.

Restarting the scaler or guard does not kill running jobs. `autoscale.sh down` does, so check `runners-status` first.
Pin a version or a digest where a surprise upgrade would hurt: the guard holds the Docker socket, so a bad release reaches it
directly. `latest` follows every stable release and can cross a minor version.

## Rolling back

Every published version stays in GHCR. Set the tag back to the previous `X.Y.Z` and recreate the stack. `latest` only moves
forward with a new release, so pin the version you want rather than waiting on `latest`. Across a minor version, undo any config
change the changelog told you to make.

## Recent releases

Older versions are in the [changelog](CHANGELOG.md). Dates are when the tag was cut.

| Version | Date | Headline |
|---|---|---|
| 0.15.1 | 2026-12-16 | CI publishes a `latest` image tag |
| 0.15.0 | 2026-12-16 | Fewer round trips between scaler, guard and dashboard; redesigned dashboard |
| 0.14.0 | 2026-12-16 | A full memory budget logs as waiting, not DENY; scaler retry backoff; cosign verify in CI; Go and dependency security fixes; OIDC sign-in |
| 0.13.0 | 2026-11-21 | `DASHBOARD_ADMIN_PASSWORD` sets the dashboard admin password at every start |
| 0.12.0 | 2026-11-20 | Multi-pool (one guard, policy proxy and scaler for any number of pools); nftables fence; onboarding (`init`, `doctor`) |

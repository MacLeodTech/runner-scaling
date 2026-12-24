# Changelog

Format follows [Keep a Changelog](https://keepachangelog.com/). Versions follow [semver](https://semver.org/); until
1.0, a minor version may change the config or flags.

## [Unreleased]

### Security
- The JIT config check refuses URLs written in ways the runner's parser may repair (`https:\\host`, `https:/host`, `//host`) and objects with two keys that
  differ only in case. Both could carry a server, runner name or work folder past the pinned tenant if the scaler were taken over.
- Dashboard lockout: a password guess is counted before it is checked, so parallel guesses no longer get past the limit of 5, and a flood of made-up
  usernames no longer lifts the lockout of a real account.

### Fixed
- A slow teardown (prune, cache wipe) no longer holds up the guard's reaper. `gate_loss`, `max_runtime` and the memory backstop of the other slots keep running
  meanwhile, and memory of a slot that is being torn down no longer counts towards reaping another one.
- The reaper looks at a slot again after claiming it, so it can no longer remove a runner that started while it was listing containers.
- Starts in two pools can no longer both be admitted against the same free `memory_budget`.
- An image pull that fails after it started (disk full, registry gone) is reported as an error instead of passing as done.
- The dashboard's cache of GitHub answers is limited to 16 MiB; it used to grow with every workflow run until the scaler restarted.

## [0.15.1] - 2026-12-16

### Added
- CI publishes a `latest` tag on every stable `v*` release (not on pre-releases such as `v1.0.0-rc1`). It follows the newest release, so pulling it can cross a minor version; pin a tag or digest where that matters.

## [0.15.0] - 2026-12-16

### Changed
- Fewer round trips at the seams between components, with no change in behaviour. The guard lists containers once per dashboard poll instead of twice. The scaler looks at the guard's slots once per GitHub message instead of once per trusted job plus once more. While the memory budget is full, a retry tries one slot, not every slot it wants, so it costs one JIT config at GitHub instead of one per slot; when that slot gets in, the rest follow at once.
- Dashboard CPU % is measured over at least one second. Polls that arrive sooner (a UI refresh next to a Prometheus scrape) get the last rate instead of a noisy one, and no longer shorten each other's window.
- Redesigned dashboard. A one-line status says whether anything needs attention. Runners show as bays: each slot has its job, live step progress along the bottom edge and CPU and memory; free capacity shows as dashed bays, and a stalled job is marked in amber. Recent jobs get a pass/fail history strip, and state is shown by shape as well as color. Network and disk counters moved into a tooltip. Still one embedded file with no external assets, so the content security policy is unchanged.

## [0.14.0] - 2026-12-16

### Security
- Built with Go 1.27.5 and `golang.org/x/net` 0.64.0 (net/http, http2 and encoding/json advisories GO-2026-7037, -7038, -7049, -7051, -7052) and `go-jose` 4.1.6 (GO-2026-6810, -6812, -6813; used by the dashboard's OIDC sign-in). `govulncheck` is clean.

### Guard and scaler
- A start held back by a full memory budget is backpressure, not a refusal: the guard now logs it as `INFO waiting` instead of `DENY`
  (the 503 and the `not_ready_total` / `admission_refused_total` counters are unchanged) and marks the response body with `"reason": "budget_full"`.
  `DENY` lines are real refusals again, so alerts on them mean something. The firewall gate and wipe failures still log `DENY`.
- The scaler logs a budget wait at INFO (any other failed start stays an ERROR) and backs off its retries: `RetryDelay` doubles for each
  consecutive failed converge, up to 8x (2 minutes by default), and resets on success. A new message from GitHub still converges at once.
  This cuts the JIT-config create and remove calls against GitHub while the host is busy.

### CI
- A release now runs `cosign verify` right after signing, so a signature that was not really made fails the release job.
- `runner-scaling init` rewrites the example's image pin whatever minor it names, so a release no longer breaks the onboarding test (it failed on the 0.13.0 changelog PR for this reason).
- `scripts/pre-push.sh` runs the same gofmt, vet and race-test checks as CI before a push (`ln -s ../../scripts/pre-push.sh .git/hooks/pre-push`).

### Dashboard
- Sign-in with an OpenID Connect provider (`OIDC_ISSUER`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET`, `PUBLIC_URL`, `OIDC_EMAIL_ROLES`) next to the local accounts. SSO accounts have no usable password and the last admin is never demoted.
- Edge SSO: `GET /api/auth/oidc/edge` accepts the ID token a trusted sign-in proxy forwards (`OIDC_EDGE_AUDIENCE`, `OIDC_EDGE_PROXIES`); the client secret is then optional. The login page hops there by itself over https. See `docs/login-flows.md`.

## [0.13.0] - 2026-11-21

### Dashboard
- `DASHBOARD_ADMIN_PASSWORD[_FILE]`: when set, the scaler applies it as the `admin` password at every start (creating `admin` if missing, no forced change). A password changed in the page lasts only until the next restart.

## [0.12.0] - 2026-11-20

### Multi-pool: one guard, one policy proxy and one scaler for any number of pools
- `guard.yaml` can hold several pools under `pools:`: settings above it are shared, a pool's own keys replace them, the prefix
  defaults to `<prefix>-<name>` and the labels to `self-hosted, linux, <arch>, <name>`. A file without `pools:` is one pool, as before.
  The loader refuses pools that share a prefix, a subnet, a host path, or have no label of their own. `x-...` top-level keys are ignored (for YAML anchors).
- The guard serves `GET /v1/pools` and each pool's API under `/v1/pools/{pool}/...` on its one socket (a guard with a single pool still answers `/v1/...`).
  `docker-policy` loads every pool and allows a request only if one pool's policy allows it whole. The scaler asks the guard for its
  pools and keeps one scale set per pool (named by the pool's prefix, so existing scale sets are reused); `--name` and `--labels` apply to a single-pool guard only.
  The dashboard and `/metrics` of that one scaler cover every pool (`pool="..."` label).
- The whole stack is four containers (firewall, docker-policy, guard, scaler) however many pools you run. `examples/compose.yaml` is that stack and
  `examples/guard-pools.yaml` has a `lite` and a `sysbox` pool; `compose.lite.yaml`, `guard-lite.yaml` and `guard-sysbox.yaml` are gone.
- `init --pools lite,sysbox`; `doctor` checks every pool and requires Sysbox when a pool uses it, and says what Ubuntu 22.04's `docker.io` (API 1.43) needs.
- **Migrating from one trio per pool:** merge your guard files into one `guard.yaml` with `pools:` (keep each old `prefix` as the pool's `prefix:` and its
  scaler's `--labels` as the pool's `labels:`, so scale sets, containers and workflows' `runs-on` stay the same); run one `docker-policy`, one `guard` and
  one `scaler` on it; remove the other trios. Runners that are running finish their jobs only if you restart nothing: plan the switch for a quiet time.
- Image tag in the examples is `0.12`.

### Added
- `runner-scaling firewall`: the fence is now part of the image. It speaks nftables over netlink (no `iptables` or `nft` binary), keeps
  its own table `inet gh_runners` (so `ufw`, `firewalld` and `iptables -F` do not touch it), covers IPv4 and, with `FENCE_SRC6`,
  IPv6, reads the kernel's ruleset back every 3 seconds and replaces it atomically if anything differs, and exports Prometheus
  metrics (`FENCE_METRICS`). More destinations are blocked: loopback, `0/8`, multicast, `240/4`, `192.0.0.0/24`, `198.18/15`.
  `--check` and `--remove` flags.
- Guard `gate_loss: stop` and `gate_grace`: remove running slots when the firewall's gate file has been gone longer than the grace
  period (default stays `warn`: log only).

- **Onboarding tools** in the `runner-scaling` binary (also attached to releases for linux/amd64 and arm64):
  - `doctor [--dir D] [--sysbox] [--github] [--json]`: checks Docker (version, rootful, Compose, Sysbox), kernel (cgroup v2, nf_tables), disk, memory, clock skew against GitHub, reachability, and in a stack directory the `.env`, `DOCKER_GID`, the key's owner and mode, the guard configs, subnet overlaps with the host and Docker, subnets inside the fence and, with `--github`, the App's permissions and the runner group. Every problem prints its fix.
  - `init --org ORG [--create-app] [--pools lite,sysbox]`: writes `compose.yaml`, `guard.yaml`, `.env` and the key for this host (free /16, slots and budget sized to the RAM). `--create-app` uses GitHub's App manifest flow: one button in the browser, with only the Self-hosted runners permission.
  - `pin-tenant`: reads the guard's refusal, asks for confirmation, writes `tenant_url` and restarts the policy and the guard.
- `docs/SYSBOX.md`: install, verify and know the limits of the Sysbox pool.
- CI runs an onboarding end-to-end check (`scripts/e2e-onboarding.sh`) on every change.

### Changed
- The example compose files run the firewall from the runner-scaling image (`command: [firewall]`, `user: 0:0`, only `NET_ADMIN`)
  instead of `docker:dind` with `firewall.sh`. **Migrating:** replace the `firewall` service as in `examples/compose.yaml`; the old
  `GH_RUNNERS` iptables rules are no longer maintained, so remove them (`iptables -D DOCKER-USER -s <range> -j GH_RUNNERS`,
  `iptables -D INPUT -s <range> -m conntrack ! --ctstate ESTABLISHED,RELATED -j DROP`, `iptables -F GH_RUNNERS; iptables -X GH_RUNNERS`) after the new fence is up.
  `examples/firewall.sh` is now `examples/firewall-iptables.sh` for kernels without nf_tables.

## [0.11.0] - 2026-11-20

### Added
- `runner-scaling docker-policy`: an optional **Docker policy proxy** between the guard and the Docker socket. It loads the guard's
  config and refuses any Docker call that is not exactly one the guard's templates produce: container creates are compared
  field by field with the spec the config builds for that slot (so a privileged flag, an extra mount, another image or any
  unknown setting is a 403), exec only runs the config's own commands in the pool's own sidecars, networks and volumes
  only match the pool's names and subnet, and everything else (`/info`, build, archive, attach, other containers) is refused.
  The guard no longer needs the socket or root: the examples run it as `65532:65532` with no socket, and only `docker-policy`
  (unprivileged user plus the socket's group, no network, read-only) mounts it. `health --docker-policy-socket` is its healthcheck.
  Tested end to end against a fake daemon (every guard operation passes; about 50 tampered requests are refused) and against
  a real Docker daemon, including a Sysbox sidecar and the module-blocklist helper. See docs/SECURITY-POSTURE.md.
- The image has pre-owned `/run/runner-scaling` and `/run/docker-policy` so non-root processes can create sockets in fresh named volumes.

### Changed (compose examples)
- `examples/compose.lite.yaml` and `examples/compose.yaml` add `docker-policy` (one per pool) and run the guards without the socket
  and without root. **Migrating an existing deployment:** add `DOCKER_GID` to `.env` (`stat -c %g /var/run/docker.sock`), add the
  `docker-policy` service, remove `/var/run/docker.sock` from the guard, set its `DOCKER_SOCKET` to the policy socket and its `user` to
  `65532:65532`. Pointing the guard straight at the socket keeps working.
- After editing a guard config, restart that pool's `docker-policy` as well as the guard.

### Changed
- The guard no longer runs `prune_on_stop` when the slot's dind data is a `cache_dirs` entry that is about to be wiped (an untrusted job). The prune held the slot for nothing.
- `Reap` tears down several slots at once instead of one after another, so one slow teardown no longer delays the others, `max_runtime` or the memory backstop by the sum of their prune and wipe times.

### Documentation
- New [docs/QUICKSTART.md](docs/QUICKSTART.md) (host checks, GitHub App, files, first job, tenant pin, hardening, adding a Docker pool, day two), [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md) and [docs/SECURITY-POSTURE.md](docs/SECURITY-POSTURE.md) (who can do what, pool choice, checklist, and whether the guard should use a Docker socket proxy).
- `examples/compose.lite.yaml` (firewall + a no-Docker pool, key as a file) and `examples/env.example`: the smallest safe first deployment.
- The example compose files pinned `:0.1`, a version whose guard rejects the example configs; they now pin `:0.10`.
- README: start-here links, the guard API is six calls (not five).

### Repository
- The ghcr package is public; README and the example compose file no longer say "private preview".
- Dependabot for GitHub Actions, Go modules and the Dockerfile base images.

## [0.10.0] - 2026-11-20

### Added
- **`memory_host_headroom`**: keep a share of the host's memory for other services (a game server, say). Admission uses the smaller of `memory_budget` and the host's available memory plus current runner use minus the headroom, so new runners wait while something else holds the memory. A running job is reaped only if the host's available memory stays below half the headroom for three checks. Needs `memory_budget`; fails open if `/proc/meminfo` cannot be read.

## [0.9.0] - 2026-11-19

### Changed
- Dashboard: one **Runners** section. Each slot now carries the job it is running (repo, trigger, who, step progress, step list, stall flag) next to its CPU and memory, so the separate **Running** list is gone; it only appears, as "Running (no runner slot)", for a job with no matching slot (for example just after a scaler restart).

### Added
- **Job detail from GitHub** on the dashboard, `/api/state`, `runners` and `/metrics`: each runner slot and job shows its repo, job, workflow, trigger, branch or PR, commit title and who triggered it; running jobs show the current step (`7/14`, name, time in it, progress bar) with an expandable step list; finished jobs keep their step timings and the failed step. Needs `Actions: read` on the App or on a token (`DASHBOARD_GITHUB_TOKEN[_FILE]`); without it the dashboard says so and carries on. See the README.
- A **stalled** flag for a job that sits in one step for `DASHBOARD_STALL_AFTER` (10m) while its runner is idle, and `runner_scaling_jobs_stalled`.
- Optional `DASHBOARD_FAILURE_LOGS=on`: the last 40 log lines of failed jobs.
- `runners slots` shows repo, job, who and step per runner; `runners jobs` the same, and `-v` lists steps and failure logs.
- Metrics `runner_scaling_github_up`, `runner_scaling_github_rate_remaining`, `runner_scaling_github_requests_total`.

### Fixed
- Dashboard and `runners` showed busy runners as "idle" and listed no running or queued jobs. The tracker keyed jobs by `runnerRequestId`, which live scale set messages send as 0, so every job collapsed into one entry. Jobs are now keyed by the request id when set, else the job id, else repo, run and job name. The runners themselves were never affected.
- `runners host --gate-file` reported a gate it could not read (root-only Docker volume) as MISSING; it now says `unknown`. The token-file warning no longer suggests `chmod 600` on a file a container also reads.

### Documentation
- README: a section on running a repo-level scale set, for setups without an organization (credentials, no runner groups, public-repo warning). Marked as not run end to end.

## [0.8.0] - 2026-11-19

### Added
- Dashboard **Sessions** page: each user sees and can end their own logins (address, browser, sign-in time, last
  activity); admins see and can end everyone's. API: `GET /api/sessions`, `POST /api/sessions/{id}/revoke`.
- Dashboard **audit log**: login, failed-login, lockout, logout, password, user and session-revoke events are appended
  to a size-bounded JSON-lines file (`DASHBOARD_AUDIT_FILE`, `DASHBOARD_AUDIT_MAX`; on by default next to the users
  file, `off` to disable), with an admin-only **Audit** page (`GET /api/audit`).
- `runners`: warns when the token file is readable by other users; `runners completion bash|zsh`; `runners host`
  takes `--gate-file` and `--fence` to check the firewall gate and that containers sit inside the fenced range.
- CI attaches `runners` binaries (linux and macOS, amd64 and arm64) and `SHA256SUMS` to each `v*` release.

### Changed
- The firewall script falls back to the `FORWARD` chain when Docker has no `DOCKER-USER` chain (Docker's nftables
  backend), instead of failing. The example compose file logs to journald, so logs survive container removal.

### Fixed
- The scaler compared scale-set labels in a way that let a duplicate label hide a change (`[x,y]` vs `[x,x]` counted as
  equal), so a label change might not recreate the scale set. It now compares the two label sets.

### Tests
- `ensureScaleSet` against a fake GitHub (create, unchanged, in-place update, recreate when the update is ignored).
- Wire-format contract test for `internal/api`, and tests for the `cmd/runner-scaling` helpers.

## [0.7.0] - 2026-11-18

### Added
- `cache_max` (guard config): caps the warm caches a slot keeps after trusted jobs. Over the cap, the guard empties
  them after the job (a cold start for the next one), so cache growth is bounded.
- The dashboard links each job to its workflow run on GitHub.

## [0.6.1] - 2026-11-18

### Security
- The JIT config is passed to the runner as `ACTIONS_RUNNER_INPUT_JITCONFIG` instead of `--jitconfig`, so it no longer
  appears in the runner's `/proc/<pid>/cmdline` (readable by every user on the host, and by jobs through `ps`).

### Documentation
- Reverse-proxy example for the dashboard (Caddy, LAN only, `X-Forwarded-Proto`), and a note on running `:latest`.

## [0.6.0] - 2026-11-18

### Added

- **Dashboard accounts** (`DASHBOARD_USERS_FILE`, opt-in). A login page instead of the shared token for browsers. The
  first start creates `admin`/`admin`, which must choose a new password at first login. Admins add users in the dashboard;
  each gets a generated one-time password they must change at first login (also for resets). Roles `admin` and `user`
  (view only), PBKDF2-HMAC-SHA256 hashes in a 0600 file, 12 h in-memory sessions (HttpOnly, SameSite=Strict), a lockout
  after five failures, JSON-only and same-origin state changes. The token keeps working for peers, the `runners` CLI and
  Prometheus. See README, "Dashboard accounts".

## [0.5.0] - 2026-11-18

### Added

- **`module_blocklist`.** The guard can now stop jobs from making the host kernel load modules. A container with
  `NET_ADMIN` that creates a link of an unloaded type (`ip link add type ifb`) makes the kernel autoload that module on
  the host, with plain runc and under Sysbox alike. At startup the guard writes `install <module> /bin/false` rules to
  `/etc/modprobe.d/50-runner-scaling-<prefix>.conf` from a one-shot container with no network and only that directory
  mounted. Opt-in (omitted: the host is not touched; `[]` removes the guard's own file), idempotent, and it never touches a
  file it did not write. A failed write is logged and counted (`module_blocklist_failures_total`); the pool keeps running.
  Checked on a real host: a listed module was refused (`Unknown device type`), an unlisted one still loaded.

### Changed

- Docs: the Sysbox section records two verified results. Writes to `/proc/sys` and `/proc/sysrq-trigger` from a
  privileged inner container are refused under Sysbox (and change the host under a plain privileged container), and module
  autoload happens under Sysbox too, which `module_blocklist` now covers.

## [0.4.0] - 2026-11-18

### Added

- **`runners` CLI** (`cmd/runners`): a read-only command that shows pools, slots, jobs and memory from the scaler's
  dashboard (`status`, `slots`, `jobs`, `memory`, `watch`, `--json`). It needs only the dashboard URL and token,
  which it reads from `--token-file`, `RUNNERS_TOKEN`, or `~/.config/runners/token`. `runners host` lists the runner
  containers on the host with their runtime and privilege flag; it runs the `docker` CLI.
- **Sysbox support, tested.** `runtime: sysbox-runc` on `dind` runs the sidecar without `privileged`. A real image
  build took the same time as under privileged dind, three Sysbox slots ran at once next to a privileged one, and the
  inner privileged container had an unprivileged host uid, 16 `/dev` entries (218 under privileged dind) and no host
  block devices (14). New `examples/guard-sysbox.yaml` and a README section, "Running dind under Sysbox", with the
  install pitfalls, what was measured, and what it does not cover.

### Changed

- The README's threat model points at the Sysbox section instead of saying the runtime was untested.
- Docs: `examples/guard.yaml` mentions `runtime: sysbox-runc` next to `privileged`.

### Known limitations

- Sysbox narrows the "any job is root on the host" route; it does not remove the shared kernel. A job with
  `NET_ADMIN` can still make the host kernel load a module (`dummy`, `ifb`, `bonding`, `nlmon` seen), with or without Sysbox.
- Sysbox was tried with one real workflow and a probe suite, not weeks of use. Reboot behaviour is untested.

## [0.3.0] - 2026-11-18

### Changed

- Docs: the ghcr image is in private preview for now; the README and example compose say how to build it locally.

### Added

- **`runtime:`** on `runner` and `dind`: the name of an OCI runtime registered with Docker (Sysbox, gVisor), so the
  dind sidecar can run without `privileged`. Passed through as-is; untested against a real runtime so far.
- **Gate watch.** The guard now notices when `require_file` vanishes while slots are running (the firewall lost its
  rules): one `GATE WITHDRAWN` error line and a `gate_withdrawn_total` count per outage. Running jobs are left alone.
- **Runner image check.** `scripts/check-runner-image.sh guard.yaml [...]` compares the runner version inside each
  pinned runner image with the newest `actions/runner` release. Runners never update themselves
  (`DisableUpdate`), so run it now and then.

## [0.2.0] - 2026-11-18

### Added

- **Metrics.** `GET /metrics` on the scaler's dashboard listener, in Prometheus text format and behind the dashboard
  token: jobs queued and running, slots by state, memory use against the budget, histograms of job start latency,
  job duration and slot start time, and the guard's counters (denials, refusals, reaps by reason, starts).
- **Guard counters.** The guard counts what it does and serves it on a new read-only `GET /v1/counters`, and `GET
  /v1/info` now reports `memory_budget`. The scaler re-exports the counters, since the guard has no network.

## [0.1.0] - 2026-11-18

First release. It depends on `github.com/actions/scaleset` v0.5.0 and the runner scale set API, both in public
preview: GitHub may change them.

### Added

- **Scaler and guard.** The scaler long-polls GitHub for the runner scale set and holds the GitHub credential (a
  GitHub App or a token, from the environment or a file). The guard holds the Docker socket, has no network, and
  builds every container from `guard.yaml`. The scaler can only pick a slot number and hand over a JIT config.
- **Ephemeral runners.** Each queued job gets a fresh runner, and optionally its own `dind` sidecar and network, which
  is removed after that one job. Nothing runs while nothing is queued. Slots start in parallel, and a failed start is
  retried after 15 seconds.
- **JIT config checks.** The guard requires every URL in a JIT config to be https and under the pinned tenant URL
  (or on a shared host such as the Actions broker), the runner name and work folder to match the request, and every
  file name to be a plain name. The tenant URL is pinned on first use.
- **Pools.** Run several guard + scaler pairs, for example one with `dind` and one without. They share one
  host-wide `memory_budget` enforced by the guards (admission check, reserve, reap-newest backstop), plus `cpu_shares`.
  A new slot counts at half its memory limits for its first 2 minutes (`memory_ramp`, `memory_ramp_share`), then at
  measured use, so a burst of fresh jobs isn't admitted against memory they haven't used yet.
- **Cache isolation.** Directories in `cache_dirs` are emptied after every job except one the scaler vouches for
  (push, schedule, dispatch or release on `CACHE_TRUSTED_REFS`, default `refs/heads/main`), and at startup. A slot
  whose wipe failed is not reused until a wipe succeeds. Work directories (`work_bind`) are emptied after every job.
- **Firewall gate.** `require_file` holds back every slot until a host firewall has put its rules in place.
  `examples/firewall.sh` is a sidecar that applies the fence and keeps it applied.
- **Soft memory limit.** Optional `memory_high` on `runner` and `dind` slows a container down past it (cgroup v2
  `memory.high`) instead of OOM-killing it. Docker can't set it, so the guard writes it from a one-shot container.
- **Limits.** `max_runtime` reaps a stuck runner; `memory`, `cpus`, `pids` and `log_opts` limit each container.
- **Dashboard.** A read-only status page (`DASHBOARD_ADDR`) with the slots, running and queued jobs, recent
  results, and each runner's CPU, memory, processes, network and disk use. `DASHBOARD_PEERS` folds other pools in.
- **Examples** for both pool kinds (`examples/guard.yaml`, `examples/guard-lite.yaml`, `examples/compose.yaml`).
- **Fuzzing and network checks.** A fuzz test for the JIT config validator (`FuzzValidate`), and the guard refuses to
  reuse an existing Docker network whose subnet differs from the one it expects.
- CI on GitHub-hosted runners: `gofmt`, `go vet`, `go test -race`, `govulncheck`, and an image build with build
  provenance attestation on `v*` tags.

### Known limitations

- **With a `dind` sidecar, any job is root on the host** (the sidecar is privileged). Only run jobs from repos you
  trust on that pool, and use a pool without `dind` for everything else. Running dind under Sysbox, and the other
  pool under gVisor, is planned but not in this release. See the README's threat model.
- Caches are shared between jobs from different repos on a trusted ref.
- The runner image is pinned with `DisableUpdate`, so it needs a deliberate bump when GitHub retires its runner
  version.
- The firewall script needs Docker's iptables backend with the `DOCKER-USER` chain.

[0.13.0]: https://github.com/MacLeodTech/runner-scaling/releases/tag/v0.13.0
[0.12.0]: https://github.com/MacLeodTech/runner-scaling/releases/tag/v0.12.0
[0.11.0]: https://github.com/MacLeodTech/runner-scaling/releases/tag/v0.11.0
[0.10.0]: https://github.com/MacLeodTech/runner-scaling/releases/tag/v0.10.0
[0.9.0]: https://github.com/MacLeodTech/runner-scaling/releases/tag/v0.9.0
[0.6.0]: https://github.com/MacLeodTech/runner-scaling/releases/tag/v0.6.0
[0.5.0]: https://github.com/MacLeodTech/runner-scaling/releases/tag/v0.5.0
[0.4.0]: https://github.com/MacLeodTech/runner-scaling/releases/tag/v0.4.0
[0.3.0]: https://github.com/MacLeodTech/runner-scaling/releases/tag/v0.3.0
[0.2.0]: https://github.com/MacLeodTech/runner-scaling/releases/tag/v0.2.0
[0.1.0]: https://github.com/MacLeodTech/runner-scaling/releases/tag/v0.1.0

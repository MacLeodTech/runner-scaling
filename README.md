# runner-scaling

Ephemeral, autoscaled GitHub Actions runners on a single Docker host. There's no Kubernetes, and the part that
talks to the internet doesn't hold the Docker socket.

Each queued job gets a fresh runner (and, optionally, its own private Docker daemon), which takes that one job and
is thrown away. Nothing runs while nothing is queued. The scaler is built on GitHub's
[`actions/scaleset`](https://github.com/actions/scaleset) client, the same runner scale set API that
Actions Runner Controller uses. It long-polls GitHub (outbound only), so there's no webhook endpoint to expose.

> Status: early (0.x); see the [changelog](CHANGELOG.md). The scale set API and the `actions/scaleset` module are in public preview.

**New here? Start with these, in order:**

1. [docs/SECURITY-POSTURE.md](docs/SECURITY-POSTURE.md): what this protects, what it does not, and what you must do yourself. Five minutes.
2. [docs/QUICKSTART.md](docs/QUICKSTART.md): from nothing to a working runner. The fast path is three commands: `runner-scaling doctor` (is this host ready?), `runner-scaling init --org YOUR-ORG --create-app` (creates the GitHub App in your browser and writes every file), then `docker compose up -d`. The manual steps explain each piece.
3. [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md): symptoms, causes and fixes, and a table of every message you will see.

The rest of this README is the reference: how it works, every setting, operations, metrics and the dashboard.

## How it works

```mermaid
flowchart LR
    GH[("GitHub<br/>Actions service")]:::ext
    subgraph host["Docker host"]
        direction LR
        S["<b>scaler</b><br/>holds the GitHub credential<br/>no Docker access"]:::net
        G["<b>guard</b><br/>builds containers from guard.yaml<br/>no network, no GitHub credential,<br/>no Docker socket, not root"]:::net
        P["<b>docker-policy</b><br/>holds the Docker socket<br/>refuses any call that is not<br/>exactly what guard.yaml builds"]:::priv
        D[("docker.sock")]:::priv
        subgraph slot["slot N (network &lt;prefix&gt;-slot-N)"]
            R["&lt;prefix&gt;-runner-N"]:::job
            DIND["&lt;prefix&gt;-dind-N<br/>(optional)"]:::job
        end
    end
    S -- "long poll, outbound only" --> GH
    S -- "unix socket API" --> G
    G -- "unix socket" --> P
    P --> D
    G -. "builds every container<br/>from guard.yaml" .-> slot
    R -- "register with JIT config" --> GH
    R --- DIND

    classDef ext fill:#dbeafe,stroke:#2563eb,stroke-width:2px,color:#1e3a8a
    classDef net fill:#fef3c7,stroke:#d97706,stroke-width:2px,color:#78350f
    classDef priv fill:#fee2e2,stroke:#dc2626,stroke-width:2px,color:#7f1d1d
    classDef job fill:#dcfce7,stroke:#16a34a,stroke-width:2px,color:#14532d
    style host fill:#f8fafc22,stroke:#64748b,stroke-dasharray:4 3
    style slot fill:#16a34a22,stroke:#16a34a,stroke-dasharray:4 3
```

The software has three parts, all in one small image (`runner-scaling scaler` / `guard` / `docker-policy`):

- **The scaler** registers a runner scale set, receives job messages, and asks GitHub for a single-use
  just-in-time (JIT) runner config whenever it needs a runner. It hands that config to the guard. It never
  touches Docker.
- **`docker-policy`** is the only container that holds the Docker socket. It sits between the guard and Docker, reads
  every request body, and forwards a call only if it is exactly one the guard's config produces (the container the
  config describes for that slot, the config's exec commands, this pool's networks and volumes, its images). Anything
  else, including a privileged flag or an extra mount, is refused with a 403 and a `DENY` line. See
  [the posture document](docs/SECURITY-POSTURE.md#the-docker-policy-proxy). It is optional only in the sense that
  `guard` can still be pointed straight at the socket (`DOCKER_SOCKET`), which gives up this layer; the examples use it.
- **The guard** builds containers from its config, talks to Docker only through `docker-policy`, and exposes six calls to the scaler, on a unix socket:

  | Call | What it does |
  |---|---|
  | `GET /v1/info` | prefix, slot count, work dir, GitHub URL |
  | `GET /v1/slots` | which slots exist and their state |
  | `GET /v1/counters` | refusal and lifecycle counters (for metrics) |
  | `PUT /v1/slots/{n}` | `{runner_name, jit_config}`: start slot *n* |
  | `DELETE /v1/slots/{n}` | stop slot *n* |
  | `POST /v1/slots/{n}/keep-cache` | `{runner_name}`: the job on slot *n* is trusted, so keep its caches (see [Caches](#caches)) |

  Image, mounts, capabilities, limits, networks, `privileged`: every detail of the containers comes from
  `guard.yaml`, a file the scaler can't change. The guard has no network. It also reaps slots whose runner has
  exited, so slots never leak even if the scaler dies.

### Life of a job

```mermaid
sequenceDiagram
    autonumber
    participant GH as GitHub
    participant S as scaler
    participant G as guard
    participant C as slot containers
    rect rgba(37, 99, 235, 0.15)
    Note over GH,S: scale up
    GH-->>S: job queued (long poll)
    S->>GH: request single-use JIT config
    GH-->>S: JIT config
    end
    rect rgba(217, 119, 6, 0.15)
    Note over S,C: start a slot
    S->>G: PUT /v1/slots/N (runner name, JIT config)
    G->>G: validate JIT config, check memory budget
    G->>C: start dind (if configured), then runner
    end
    rect rgba(22, 163, 74, 0.15)
    Note over GH,C: run the job
    C->>GH: runner registers and takes the job
    GH-->>S: JobStarted (event, workflow ref)
    opt trusted job: push, schedule, dispatch or release on a trusted ref
        S->>G: POST /v1/slots/N/keep-cache
    end
    end
    rect rgba(220, 38, 38, 0.15)
    Note over GH,C: tear down
    GH-->>S: JobCompleted
    S->>G: DELETE /v1/slots/N
    G->>C: remove containers and work volume
    G->>C: wipe cache_dirs (unless vouched for)
    end
```

## Threat model

The question this design answers: **what does someone who takes over the scaler get?** The scaler is the part
exposed to the internet: it parses GitHub's messages and holds the GitHub credential.

They can:
- start up to `max_slots` runners built exactly from your templates, and stop them;
- register runners in your scale set (they hold your GitHub credential, which this tool can't protect).

They can't:
- create containers of their own design, mount host paths, pick images or turn on `privileged`. The API
  has no way to express any of that;
- point a runner at a server of their own, or at a GitHub org of their own. The guard checks every JIT config
  (see below);
- reach the Docker API in any other way. Every request outside the six calls above is refused and logged as `DENY`.

**What the guard checks in a JIT config.** A JIT config isn't signed, and a runner trusts whatever servers it
names. The guard decodes it and requires that:
- `.runner`'s `ServerUrl` sits under your org's pinned **tenant URL**
  (`https://pipelines….actions.githubusercontent.com/<tenant>/`);
- every URL anywhere in the config is https and either under that tenant or on a shared host (the Actions broker,
  which only accepts runners holding a token your tenant issued);
- `AgentName` is the runner name requested for that slot, and `WorkFolder` is the guard's work dir;
- the config stays under 64 KiB.

**Not solved by this tool. Know these before you use it:**
- **`docker-policy` is root-equivalent**, because it holds the Docker socket. It is kept small: no network, no
  credentials, runs as an unprivileged user with only the socket's group, read-only filesystem, all capabilities
  dropped. The guard no longer holds the socket; a taken-over guard can do only what `guard.yaml` allows. If you run the
  guard without `docker-policy`, the guard is root-equivalent again.
- **With a privileged dind sidecar, any job is root on the host.** (Sysbox narrows this route; see below.) The sidecar is privileged, so a job can start a
  `--privileged` container against it and mount the host's disk. The guard's API limits what a taken-over *scaler*
  can ask for; it does not limit what a *job* can do. Anyone who can get a workflow onto a repo that uses these
  runners (a push to any branch, a bot such as Dependabot, a stolen token) can run code as root on the host, and so
  can anyone who holds the scaler's GitHub credential (they can create a repo and a workflow of their own). That is
  the cost of letting jobs run `docker build`. Drop the `dind:` section if your jobs don't need Docker, and use a
  Docker-less pool for everything else. To narrow it, run the sidecar under Sysbox (see
  [Running dind under Sysbox](#running-dind-under-sysbox)), which makes "privileged" harmless to the host's disks and
  devices. It narrows the most common route; it is not a guarantee, because jobs still share the host kernel.
- **Only run jobs from repos you trust.** On GitHub, limit the runner group to private repos, disable fork PR
  workflows (or require approval), keep bot PRs off the Docker pool, and fence the per-slot subnets with a host
  firewall so jobs reach only the internet. On plans without branch protection, any branch can change a workflow.
- **Caches carry over between jobs, unless you list them in `cache_dirs`.** Runners are thrown away, but per-slot
  cache directories (`binds`, including a dind `/var/lib/docker`) are not. A job that can write to them can plant
  code (a toolchain binary, a retagged image) that the next job on that slot runs, whatever repo it comes from.
  Directories listed in `cache_dirs` are emptied by the guard after every job except one the scaler vouches for
  (a push, schedule, dispatch or release on a trusted ref, `refs/heads/main` by default), so a PR or branch job can't
  leave anything behind for a `main` build. Jobs from different repos on `main` still share caches, and a reusable
  workflow's ref is the called workflow's, not the caller's. Unlisted cache binds are not protected.
- **Without dind, jobs are still root in their container** unless the runner image says otherwise, and containers
  share the host kernel: a kernel escape is root on the host. Add a stronger runtime (gVisor, Sysbox, user
  namespaces) if the jobs aren't fully trusted.
- **Jobs can read their runner's credentials.** A job runs as the same user as its runner, so it can read the
  runner's session credentials. This is true of every self-hosted runner. The JIT config reaches the runner
  through its environment (`ACTIONS_RUNNER_INPUT_JITCONFIG`), not its command line, so other users on the host can't
  read it with `ps`. A job could still read it from the runner's environment, but it is single-use and the runner has
  already spent it by the time a job starts.
- **The tenant URL is pinned on first use.** Leave `tenant_url` empty on first start. The guard refuses the first
  config and logs the URL it named. Pin that URL only if you are sure the scaler that sent it is yours and talks to
  your org. Check this before anything untrusted could reach the scaler, so on a fresh setup.

## Setup

> **Image:** `ghcr.io/macleodtech/runner-scaling` is public. CI builds and attests it on every `v*` tag. Pin a tag or digest
> in your compose file rather than `:latest` (published from 0.15.1, and it follows every stable release, so
> a pull can cross a minor version; see [RELEASES.md](RELEASES.md)), and check the attestation with `gh attestation verify`. The image is also signed
> keylessly with cosign (from 0.14.0): `cosign verify ghcr.io/macleodtech/runner-scaling:<tag>
> --certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-identity-regexp '^https://github.com/MacLeodTech/runner-scaling/\.github/workflows/ci\.yml@refs/tags/v'`.

1. **Credentials for the scaler.** A GitHub App (recommended: `GITHUB_APP_CLIENT_ID`, `GITHUB_APP_INSTALLATION_ID`,
   `GITHUB_APP_PRIVATE_KEY` or `GITHUB_APP_PRIVATE_KEY_FILE`) with organization *Self-hosted runners: read and
   write*, or a classic PAT with `admin:org` (`GITHUB_TOKEN` or `GITHUB_TOKEN_FILE`). For a repo-level scale set, use
   repo *Administration: read and write*.
   To make the App: Organization settings > Developer settings > GitHub Apps > New GitHub App. Untick Webhook, grant
   only Organization permission *Self-hosted runners: Read and write*, and choose "Only on this account". Then
   *Generate a private key* (a `.pem`), and *Install App* on the organization. The Client ID is on the App's page; the
   installation ID is the number at the end of the installation's settings URL
   (`.../settings/installations/<id>`). The App can only manage runners: unlike the PAT it can't touch repos or
   members, and its tokens expire after an hour.
2. **`guard.yaml`.** Start from [examples/guard.yaml](examples/guard.yaml). Pin image digests. (The `:latest` tag is fine if you are the only operator and update by hand with `docker compose pull`,
   but you give up the digest check: a bad release would reach the guard, which holds the Docker socket.)
3. **Compose.** See [examples/compose.yaml](examples/compose.yaml). Start it and watch the guard:
   `docker compose logs -f guard`.
4. **Pin the tenant.** The first runner request is refused with
   `DENY ... no tenant_url pinned: this config's ServerUrl is "https://…/<tenant>/"`. Check it, put it in
   `tenant_url`, and restart the guard.
5. **Fence the slot networks (recommended).** Give `subnet` a fixed range and run the [firewall](#firewall)
   sidecar, so jobs reach the internet but not your LAN or the host. Set `require_file` to its gate file, and the
   guard won't start a slot until the rules are in place.
6. **Target it from workflows** with the scale set's labels, for example `runs-on: [self-hosted, ci]`.
7. **Optional: more pools.** Several kinds of runner (with and without Docker) run from one guard, one policy proxy and one
   scaler: see [Several pools](#operations) and [examples/guard-pools.yaml](examples/guard-pools.yaml).

### Without an organization (repo-level scale set)

Set `github_url` in `guard.yaml` to a repository URL (`https://github.com/<owner>/<repo>`) instead of an org URL. The
rest of the setup is the same, with these differences:

- **Credentials.** A PAT needs the `repo` scope, or a fine-grained token / GitHub App needs repo *Administration: read
  and write* on that repository. The org permission *Self-hosted runners* does not apply.
- **Runner group.** Repositories have no runner groups: leave `--runner-group` at `default`.
- **Reach.** Only that repository can use the labels. Another repository needs its own scale set (its own guard and
  scaler pair, with a different `prefix`, `subnet` and `--name`), which also keeps its caches apart.
- **Public repositories.** A self-hosted runner executes whatever a pull request's workflow says. On a public repo that
  means anyone who can open a PR can run code on your host, so don't point a public repo at it. The org runner group
  that blocks public repos by default does not exist here, and the Free plan has no such setting either.

This path has not been run end to end by the author; the org path is the tested one. Treat the list above as what the
GitHub API requires, and report what differs.

### Firewall

A job can talk to anything its network can reach. With the default Docker bridge setup that includes your LAN, the
host's own services and the other slots. The fence closes that: runner networks reach the internet and nothing else.

`runner-scaling firewall` is a small sidecar (the same image, no extra binary) that does it with **nftables** and is wired into
[examples/compose.yaml](examples/compose.yaml):

- **Rules.** Its own table, `inet gh_runners`, with a `forward` chain (traffic the runners send through the host) and an
  `input` chain (traffic aimed at the host itself), both at priority -5, ahead of Docker's, `ufw`'s and `firewalld`'s default
  chains. Traffic from the fenced range to private, link-local, shared (CGNAT), loopback, multicast, reserved and benchmarking
  addresses is dropped (`10/8`, `172.16/12`, `192.168/16`, `169.254/16`, `100.64/10`, `127/8`, `0/8`, `192.0.0.0/24`,
  `198.18/15`, `224/4`, `240/4`), and the rest goes through to Docker's normal handling. Replies to connections the host
  opened still work. The table is separate from everyone else's, so a firewall reload, `ufw`, `firewalld` or `iptables -F`
  does not touch it.
- **IPv4 and IPv6.** One `inet` table covers both. IPv6 is fenced when you give the runner networks IPv6 and list them in
  `FENCE_SRC6` (then `fc00::/7`, `fe80::/10`, `ff00::/8`, `::1`, IPv4-mapped and the NAT64 prefix are dropped). The guard creates
  IPv4-only networks, so by default there is nothing to fence; the sidecar logs a warning if the host forwards IPv6 and no
  IPv6 range is listed.
- **Range.** `FENCE_SRC` (default `172.30.0.0/16`) must contain every guard's `subnet`. This is why `subnet` has a
  fixed value: with `subnet` empty Docker picks ranges the fence can't know about.
- **Gate.** Once the rules are verified the sidecar creates a file (`/gate/firewall-ok`, on a tmpfs volume).
  Set `require_file` to it in every guard: no slot starts without it, so a reboot can't start an unfenced runner
  before the rules are back.
- **Upkeep.** Every 3 seconds it reads the kernel's ruleset back (the table, both chains' hook, priority and policy, and every
  rule in order) and compares it with what it expects. Anything different is replaced in one atomic transaction (there is no
  moment without rules), and the gate is withdrawn while it is in doubt. So the unfenced window after something deletes the
  rules is at most the interval, not 30 seconds. The guard watches the gate too: it logs one `GATE WITHDRAWN` error and
  counts `gate_withdrawn_total`. With `gate_loss: stop` in the guard config it also **removes running slots** after
  `gate_grace` (default 10s) of no gate, so nothing keeps running unfenced; the default `warn` leaves jobs alone.
- **Metrics.** `FENCE_METRICS=127.0.0.1:9102` serves `runner_fence_ok`, `runner_fence_reapplied_total`,
  `runner_fence_apply_failures_total` and `runner_fence_dropped_packets{chain}` for Prometheus. A rising `reapplied` means
  something keeps changing your rules: find it.
- **Limits.** It needs host networking and `NET_ADMIN` (root in the container, with every other capability dropped) and a
  kernel with nf_tables. Hosts that only have legacy iptables can use [examples/firewall-iptables.sh](examples/firewall-iptables.sh).
  It cannot stop a job sending data to the internet.

Check it from a runner: a job that runs `curl -m 5 http://<a LAN address>` should time out, and
`curl https://github.com` should work.

### Scaler flags (or environment)

| Flag | Env | Default | |
|---|---|---|---|
| `--name` | `SCALE_SET_NAME` | guard prefix | scale set name |
| `--labels` | `SCALE_SET_LABELS` | the name | comma-separated labels workflows target |
| `--runner-group` | `RUNNER_GROUP` | `default` | runner group |
| `--min-runners` | `MIN_RUNNERS` | 0 | runners kept warm |
| `--max-runners` | `MAX_RUNNERS` | guard `max_slots` | can't exceed `max_slots` |
| `--delete-scale-set` | | | delete the scale set and exit |
| `--socket` | `GUARD_SOCKET` | `/run/runner-scaling/guard.sock` | guard API socket |
| | `DASHBOARD_ADDR` | off | e.g. `127.0.0.1:8080`: serve the [dashboard](#dashboard) |
| | `DASHBOARD_PEERS` | none | `name=http://host:port,...`: fold other scalers (pools) into this dashboard; they must share the token |
| | `DASHBOARD_TOKEN[_FILE]` | none | if set, the dashboard requires it (bearer, `?token=`, or basic-auth password) |
| | `DASHBOARD_AUDIT_FILE` | `audit.jsonl` next to the users file | where the [audit log](#dashboard-accounts) goes; `off` disables it |
| | `DASHBOARD_AUDIT_MAX` | `5M` | size at which the audit log rotates (`5M`, `512K`, bytes) |
| | `DASHBOARD_GITHUB` | `auto` | `off` disables [job detail from GitHub](#job-detail-from-github) (steps, who triggered a job, failure logs) |
| | `DASHBOARD_GITHUB_TOKEN[_FILE]` | none | a read-only token (fine-grained, `Actions: read`) for job detail; used before the App and `GITHUB_TOKEN` |
| | `DASHBOARD_GITHUB_POLL` | `20s` | how often job detail is refreshed (at least `5s`) |
| | `DASHBOARD_STALL_AFTER` | `10m` | flag a job that stays in one step this long while its runner is idle |
| | `DASHBOARD_FAILURE_LOGS` | `off` | `on`: keep the last 40 log lines of failed jobs on the dashboard |
| | `GITHUB_API_URL` | `https://api.github.com` | for GitHub Enterprise Server |
| | `DASHBOARD_USERS_FILE` | none | turns on [accounts](#dashboard-accounts): a login page instead of the token for browsers. The file is created on first start; its directory must be writable |
| | `CACHE_TRUSTED_REFS` | `refs/heads/main` | refs whose push/schedule/dispatch/release jobs keep their caches; `none` wipes always |
| | `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |

### Operations

- **Logs.** `docker logs <guard> 2>&1 | grep DENY` shows every refusal; the same events are counted in
  [metrics](#metrics). When the guard refuses a JIT config, it
  also logs the config's shape: keys and URL hosts only, never values.
  Docker's default `json-file` driver deletes a container's logs with the container, so a `compose down` or a recreate
  loses the evidence of what happened. [`examples/compose.yaml`](examples/compose.yaml) uses the `journald` driver, which
  keeps them in the host journal: `journalctl CONTAINER_NAME=<container> | grep DENY`. The journal's size is bounded by
  journald (`SystemMaxUse`). `docker logs` keeps working.
- **Restarts.** Restarting the scaler or guard doesn't kill running jobs. The scale set stays registered, and
  queued jobs wait for it. If the old message session hasn't expired yet, the scaler retries until it has.
- **Remove everything.** Stop the scaler, then
  `docker rm -f $(docker ps -aq -f label=io.github.runner-scaling.instance=<prefix>)`.
  To remove the scale set from GitHub too: `runner-scaling scaler --delete-scale-set`.
- **Changing labels.** The scaler keeps the scale set's labels in step with `--labels`. GitHub accepts a label
  update on an existing scale set and ignores it, so when the labels change the scaler deletes the scale set and
  creates it again (with a new id). Runners already started for the old one finish their jobs. Renaming `--name` creates a second scale set and leaves the first behind: remove it with
  `--delete-scale-set`.
- **Several pools.** One `guard.yaml` can describe several kinds of runner under `pools:` (for example `lite` with no Docker,
  and `sysbox` with a private Docker per job): the settings above `pools:` are shared, and a pool's own keys replace
  them (a pool's `runner:` is the whole runner section; `x-...` keys are free for YAML anchors, as in Compose). Each pool
  gets the prefix `<prefix>-<name>` and the labels `self-hosted, linux, <arch>, <name>` unless you set `prefix` or `labels`.
  One guard, one `docker-policy` and one scaler serve all of them, so the stack stays at four containers; the scaler asks the guard
  which pools exist and keeps one scale set per pool (named by the pool's prefix). **A workflow picks a pool with `runs-on`**:
  GitHub matches the labels, and the tool never inspects a job to decide, so the choice is the repo's (or the workflow's)
  and an unprivileged pool can never hand a job to a more powerful one. The loader refuses pools that share a prefix, a
  subnet, a host path or every label. [examples/guard-pools.yaml](examples/guard-pools.yaml) and
  [examples/compose.yaml](examples/compose.yaml) show a `lite` and a `sysbox` pool. A `guard.yaml` without `pools:` is one pool, as
  before (and `--name`/`--labels` on the scaler still apply to it). Without dind, `work_bind` directories are emptied by a one-shot container (runner image,
  no network, no other mounts). Upgrading from separate trios: [CHANGELOG 0.12.0](CHANGELOG.md).
- **One memory budget for all runners.** Set `memory_budget` (e.g. `8G`) and `memory_reserve` (default `1G`, the
  assumed minimum size of one slot) in every pool's guard config, with the same values. The guard measures the working
  set of every runner-scaling container on the host (all pools, found by label) through the Docker API. It starts a
  new slot only if measured use, counting each slot as at least the reserve, plus the reserve fits the budget;
  otherwise the scaler is told to retry on its next poll. A slot counts as its measured use but at least the reserve,
  and for `memory_ramp` (default 2m) after its containers were created, at least `memory_ramp_share` (default half)
  of their memory limits: a job that has just started looks light and then grows, so a burst of new jobs isn't
  admitted against memory they haven't used yet, while settled light jobs pack tightly. If measured use stays over the budget for three checks in a
  row, the guard removes its newest runner. This is enforced in the guard, so it needs no host or systemd setup, but it
  is a polling limit: a sudden spike can briefly overshoot, so keep the per-container `memory` limits as the hard
  stop. The guard rejects a config where one slot's `memory` limits add up to more than the budget (that slot could never
  finish) and prints a notice at startup when all slots together may exceed it, which is normal for a shared budget.
  **Sharing the host with something else** (a game server, a database): set `memory_host_headroom` (e.g. `3G`) next to
  `memory_budget`. Admission then uses the smaller of `memory_budget` and what the host can spare, that is its
  available memory plus what the runners already use, minus the headroom, so new slots wait while the other service
  is using the memory and resume when it frees. It only ever lowers the budget. The backstop reaps a running job for
  host pressure only when the host's available memory is below half the headroom for three checks in a row (the
  refusal and log lines say so). The guard reads the host's `MemAvailable` from `/proc/meminfo`, which a container
  sees as the host's figure; if it cannot, the plain budget applies.
  Concurrent starts on one guard are serialised, and a slot whose containers exist but are not running yet counts as
  the reserve, so two guards starting slots at the same moment can only both be admitted in the few milliseconds before
  the first container exists; the backstop covers that. Set `cpu_shares` (Docker's default weight is 1024) to make runners yield CPU to other workloads when the host
  is busy. If you'd rather have the kernel enforce one limit, `cgroup_parent` (e.g. `runner-scaling.slice`) puts all
  runners under one cgroup that you can cap with `systemctl set-property`.

### Keeping the runner image current

The scale set is registered with `DisableUpdate: true`: a runner never updates itself, so the version inside your
pinned runner image is the version you run. GitHub refuses runners that get too old, and when that happens jobs just
wait. Check from time to time (or from cron):

```
scripts/check-runner-image.sh guard.yaml   # exits 1 when behind (checks the first runner image in the file)
```

To bump: pick a newer tag of your runner image, `docker pull` it, put its digest in every guard config's runner
`image`, run `runner-scaling guard --check`, then restart the guards (running jobs keep their containers).

### Prebuilt CI tool images (draft)

`images/` holds a layered image family (`lite`, `sysbox`) that bakes in Go, Node, JDK, Maven, Rust, security scanners
and Playwright so ephemeral runners stop re-downloading them. Versions and checksums come from the consuming repo's
versions file. Build with `images/build.sh`, check staleness with `images/check.sh` (the counterpart of
`scripts/check-runner-image.sh`, which still covers the runner version). See [images/README.md](images/README.md).

### Metrics

With the [dashboard](#dashboard) on (`DASHBOARD_ADDR`), the scaler also serves `GET /metrics` in Prometheus text
format. It sits behind the same token (use `Authorization: Bearer <token>`) and carries a `pool` label, so one
scrape of the scaler covers every pool. History isn't kept by the scaler: Prometheus (or anything that reads the format) does that.

```yaml
scrape_configs:
  - job_name: runner-scaling
    authorization: {type: Bearer, credentials_file: /etc/prometheus/runner_scaling_token}   # the dashboard token
    static_configs:
      - targets: ["scaler:8080"]   # one scaler serves every pool, each with its own pool="..." label
```

| Metric | Type | Meaning |
|---|---|---|
| `runner_scaling_jobs{state}` | gauge | jobs queued and running, as the scaler knows them |
| `runner_scaling_scale_set{stat}` | gauge | GitHub's own scale set counters (available, acquired, assigned, running, busy and idle runners) |
| `runner_scaling_slots{state}` | gauge | slots by runner state (`running`, `starting`, `exited`, ...) |
| `runner_scaling_jobs_stalled` | gauge | running jobs stuck in one step while their runner is idle (needs [job detail](#job-detail-from-github)) |
| `runner_scaling_github_up` | gauge | 1 if the last GitHub job-detail call worked |
| `runner_scaling_github_rate_remaining` | gauge | GitHub API requests left in the current window |
| `runner_scaling_github_requests_total{outcome}` | counter | job-detail requests: `ok`, `not_modified`, `error` |
| `runner_scaling_max_slots` | gauge | the guard's `max_slots` |
| `runner_scaling_memory_used_bytes` | gauge | working set of this pool's runners |
| `runner_scaling_memory_budget_bytes` | gauge | `memory_budget` (shared by every pool on the host) |
| `runner_scaling_slot_memory_bytes{slot}` | gauge | working set per slot |
| `runner_scaling_job_start_latency_seconds` | histogram | from a job being queued to a runner starting it |
| `runner_scaling_job_duration_seconds` | histogram | how long jobs ran |
| `runner_scaling_slot_start_seconds` | histogram | time to bring one slot up |
| `runner_scaling_slot_starts_total{outcome}` | counter | slot starts, `ok` or `error` |
| `runner_scaling_jobs_completed_total{result}` | counter | finished jobs by result |
| `runner_scaling_guard_up` | gauge | 1 if the guard answered |
| `runner_scaling_guard_*_total` | counters | the guard's own counters, below |

The guard counts what it does, since it started, and the scaler re-exports it (the guard has no network, so it can't
serve metrics itself; its read-only `GET /v1/counters` is what the scaler reads):

| Counter | Meaning |
|---|---|
| `denied_total` | a bad or refused request, or an unknown endpoint: the guard's API was misused. **Alert on any.** |
| `not_ready_total` | a start refused with 503: the memory budget was full (logged as INFO `waiting`), or the firewall gate was missing (logged as `DENY`) |
| `admission_refused_total` | starts held back by the memory budget (normal under load; a steady climb with idle memory means the reserve or ramp is too cautious) |
| `module_blocklist_failures_total` | `module_blocklist` could not be written at startup: jobs can still make the host load those modules. **Alert on any.** |
| `gate_withdrawn_total` | `require_file` vanished (the firewall rules were lost): running slots may be unfenced until it returns. **Alert on any.** |
| `conflicts_total` | a start or stop refused because the slot was in use or in transition |
| `starts_total`, `start_failures_total` | slots started, and starts that failed after being admitted |
| `reaped_runner_exited_total`, `reaped_max_runtime_total`, `reaped_memory_budget_total` | slots torn down, by reason. `memory_budget` means the backstop killed a running job. |

Alerts worth having:

```yaml
- alert: RunnerScalingGuardDenied   # the guard's API was misused: look at the guard's DENY log lines
  expr: increase(runner_scaling_guard_denied_total[10m]) > 0
- alert: RunnerScalingFirewallGateLost   # the fence is down; running jobs may be unfenced
  expr: increase(runner_scaling_guard_gate_withdrawn_total[10m]) > 0
- alert: RunnerScalingJobKilledForMemory   # the memory backstop removed a running job
  expr: increase(runner_scaling_guard_reaped_memory_budget_total[1h]) > 0
- alert: RunnerScalingGuardDown
  expr: runner_scaling_guard_up == 0
  for: 2m
- alert: RunnerScalingJobsWaiting   # jobs queued while no slot is free and memory isn't the reason: check start errors
  expr: runner_scaling_jobs{state="queued"} > 0 and runner_scaling_slots{state="running"} == 0
  for: 10m
- alert: RunnerScalingNearBudget
  expr: sum(runner_scaling_memory_used_bytes) > 0.9 * max(runner_scaling_memory_budget_bytes)
  for: 10m
```

### Slow a job down instead of killing it (`memory_high`)

`memory` is a hard limit: a container that passes it is OOM-killed, and so is its job. Set `memory_high` below it
(for example `memory: 3G`, `memory_high: 2560M`) and a container that passes `memory_high` is slowed by the kernel's
memory reclaim instead, which usually lets a short spike pass. It is the cgroup v2 `memory.high` setting. It is optional and
off unless you set it on `runner` or `dind`.

Docker has no setting for it (the Engine API ignores cgroup v2 `Unified` values), so the guard writes it after the
container has started, from a one-shot container: no network, all capabilities dropped but two, and the host's
`/sys/fs/cgroup` mounted read-write for that one write. The guard container itself gets no cgroup access. The one-shot
finds each container's cgroup by its id, wherever `cgroup_parent` puts it. This needs cgroup v2 and a runner image
with `sh` and `find`. It is best effort: if the write fails, the guard logs `memory_high not applied` and the job runs
with the hard limit alone.

How it behaves: a container that grows past `memory_high` is held there, and the kernel pushes the excess to swap
and throttles the allocating process. Tested with a 512M hard limit and a 256M `memory_high`: use stayed at about 256M,
the rest went to swap, and nothing was killed until the swap allowance (by default as large as `memory`) ran out. That
means the throttle needs swap on the host to work: with none, the excess is all that reclaim has to work with and the
container ends up in the same place as without it. Pick a value that leaves headroom: a job held at `memory_high` runs
slowly rather than failing, so a job that really needs more will crawl until it hits the hard limit or `max_runtime`.

### Dashboard

Set `DASHBOARD_ADDR` and the scaler serves a read-only status page, a bit like the Actions tab: the runner slots and
their state, running jobs with elapsed time, queued jobs with wait time, and the last 100 finished jobs (repo,
workflow, event, branch, result, duration). It refreshes every few seconds from `/api/state` (JSON).

- Running several pools? One scaler serves them all, and its page shows every pool, tagged by name. (`DASHBOARD_PEERS` still
  folds in other scalers, for example on another host; they need the same token and a network path.)
- The dashboard has no controls: it only shows. (With accounts on, the one thing that can change is the account list.) History lives in memory, so a scaler restart empties it.
- Job names and repos can be sensitive for private repos. Bind it to loopback or a private network, and put a reverse
  proxy with TLS in front if it leaves the host. `DASHBOARD_TOKEN` adds a shared-secret check but sends it in clear
  without TLS.
- In a container, listen on `0.0.0.0:8080` and publish the port on loopback only (`ports: ["127.0.0.1:8080:8080"]`).
  `/healthz` is always open.

### Job detail from GitHub

The scale set only says that a job started or finished. With a credential that can read Actions, the scaler also asks
GitHub's REST API about the runs it is serving and shows, for every runner slot and job:

- **what the runner is for**: repo, job, workflow, trigger (push, pull request, schedule), branch or PR number,
  commit title, who triggered it and the commit;
- **where it is**: step `7/14`, its name and how long it has been in it, a progress bar, and a list of every step
  with its duration (open it from the job row);
- **what went wrong**: the failed step of a finished job and, with `DASHBOARD_FAILURE_LOGS=on`, the last 40 log lines;
- **a stall flag**: a job that has sat in one step longer than `DASHBOARD_STALL_AFTER` while its runner uses under 5% CPU
  is marked, and counted in `runner_scaling_jobs_stalled`.

`runners slots` and `runners jobs` show the same (`runners jobs -v` lists every step and the failure log lines).

It needs the **Actions: Read-only** repository permission, and nothing else: on the GitHub App, or on a fine-grained
token given as `DASHBOARD_GITHUB_TOKEN` (the App is used when there is no such token, then `GITHUB_TOKEN`). An org owner
has to accept a changed App permission on the installation. Without it everything else works; the page shows a line
saying the credential cannot read workflow runs, and the scaler retries each repo every five minutes.

It only asks about runs that have a queued or running job here, plus the ones that finished in the last 15 minutes. Calls
are conditional (ETag), so an unchanged poll costs no rate limit, and polling pauses when fewer than 200 requests
remain in the window. `runner_scaling_github_up`, `_github_rate_remaining` and `_github_requests_total` show its health.
Log lines come from GitHub already secret-masked, but they can still hold private output: leave failure logs off unless
the dashboard is only seen by people who may read the logs.

### Dashboard accounts

Set `DASHBOARD_USERS_FILE` (for example `/data/users.json`, on a writable volume) and browsers get a login page instead of
the token. Meant for a dashboard on a private network that a few people look at.

- **First start** creates the file with one account, `admin` / `admin`. The first login is forced to choose a new password
  before anything else works, and the guard logs a warning until then.
- **Adding people:** an admin opens **Users**, types a username and picks `user` (view only) or `admin`. The dashboard
  generates a random 16-character password and shows it once, to hand over. At their first login they must change it.
  **Reset password** generates a new temporary one the same way (and logs that user out); **Delete** removes the account.
  The last admin cannot be deleted, and nobody can delete their own account.
- **Storage:** passwords are stored as salted PBKDF2-HMAC-SHA256 hashes (600,000 iterations) in the file, mode 0600. Lost
  admin password: stop the scaler, delete the file, start again, and you are back to `admin`/`admin`.
- **Sessions:** a random cookie (HttpOnly, SameSite=Strict, `Secure` behind an HTTPS proxy), 12 hours, kept in memory so a
  restart logs everyone out. Changing a password logs the account out of its other sessions.
- **Sessions page:** **Sessions** lists your active logins (browser, address, when you signed in, last activity) and
  lets you sign out any of them. Admins see everyone's and can end any of them. Last activity is kept in memory with the
  rest of the session, so a restart clears the list.
- **Audit log:** an admin-only **Audit** page shows the 200 most recent account events: logins (including failed ones
  and lockouts), logouts, password changes and resets, users created and deleted, and sessions ended, each with who did
  it and from which address. It is a JSON-lines file (mode 0600, default `audit.jsonl` next to the users file) that
  survives restarts. It rotates at `DASHBOARD_AUDIT_MAX` (default 5 MB) into one `.1` backup, so it keeps between one and
  two times that much history. Passwords are never written to it. Behind a reverse proxy the recorded address is the
  proxy's; the `X-Forwarded-For` value is stored next to it as an unverified hint. Anyone who can reach the login page
  can add failed-login lines, so a flood can push older entries out; the size cap is what keeps the file bounded.
- **Abuse limits:** five wrong passwords for a name lock that name for five minutes (the change-password form counts too).
  State-changing requests must be JSON and, when the browser sends an `Origin`, from the same host.
- **Machines still use the token.** Peer scalers, the `runners` CLI and Prometheus send `DASHBOARD_TOKEN` as a bearer
  token, which is accepted alongside a login session. Peers need no accounts of their own: put `DASHBOARD_USERS_FILE` on
  the scaler whose page you open. Without it nothing changes.
- Without TLS the password crosses the network in clear, like the token did. Keep it on a private network or behind a
  TLS proxy.

Behind a reverse proxy, forward to the scaler's port and send `X-Forwarded-Proto` so the session cookie is marked
`Secure`. Do not add a second login in front: machines send the bearer token and cannot answer one. Example (Caddy,
LAN only, upstream is the published host port so the proxy need not join the stack's network):

```
runner.example.com {
	@tunnelled header Cf-Connecting-Ip *
	@not_lan not remote_ip private_ranges
	respond @tunnelled "Home network only." 403
	respond @not_lan "Home network only." 403
	reverse_proxy 172.17.0.1:8787 {
		header_up X-Forwarded-Proto {scheme}
	}
}
```

The dashboard controls your runners: keep it off the public internet unless you have changed every default password.

### Caches

Bind per-slot cache directories (`{slot}` in a path is replaced with the slot number) so warm jobs skip downloads.
A dind `/var/lib/docker` must never be shared between slots. Slots are only ever reused one runner at a time.

A job can plant code in a cache that the next job on that slot runs, so list the same directories under
`cache_dirs`. The guard then empties them in a one-shot container (no network) when a slot is torn down, at startup,
and before reusing a slot whose wipe failed, unless the scaler vouched for the job:

```mermaid
flowchart TD
    A["Job started on slot N"]:::start --> B{"event is push, schedule,<br/>workflow_dispatch or release?"}:::q
    B -- no --> W
    B -- yes --> C{"workflow ref in<br/>CACHE_TRUSTED_REFS?"}:::q
    C -- no --> W
    C -- yes --> V["scaler calls keep-cache"]:::good
    V --> K["slot torn down:<br/>caches kept"]:::good
    W["slot torn down:<br/>caches wiped"]:::wipe
    M["scaler down or<br/>missed the job start"]:::bad --> W
    W --> F{"wipe succeeded?"}:::q
    F -- yes --> R["slot can be reused"]:::good
    F -- no --> X["slot blocked until<br/>a wipe succeeds"]:::bad

    classDef start fill:#dbeafe,stroke:#2563eb,stroke-width:2px,color:#1e3a8a
    classDef q fill:#fef3c7,stroke:#d97706,stroke-width:2px,color:#78350f
    classDef good fill:#dcfce7,stroke:#16a34a,stroke-width:2px,color:#14532d
    classDef wipe fill:#ede9fe,stroke:#7c3aed,stroke-width:2px,color:#4c1d95
    classDef bad fill:#fee2e2,stroke:#dc2626,stroke-width:2px,color:#7f1d1d
```

`CACHE_TRUSTED_REFS` is comma-separated and defaults to `refs/heads/main`; `none` wipes after every job. A missing
vouch always means a wipe, so a failure costs speed, not safety. The cost is cold caches for every PR and branch job.

### guard.yaml reference

[examples/guard.yaml](examples/guard.yaml) shows the common fields. All of them:

| Field | Meaning |
|---|---|
| `github_url` | org or repo URL the scale set is registered at |
| `tenant_url` | pinned Actions tenant URL; leave empty on first start |
| `shared_hosts` | extra hosts allowed in a JIT config with any path (default: the Actions broker) |
| `prefix` | names everything the guard creates; 1-31 lowercase letters, digits, dashes |
| `max_slots` | most runners at once (1-250) |
| `subnet` | per-slot network such as `172.30.{slot}.0/24`; empty lets Docker pick |
| `work_dir` | job workspace path inside the runner (and dind); not under `/tmp` with dind |
| `work_bind` | host directory (`{slot}` required) to use as `work_dir` instead of a Docker volume |
| `cache_dirs` | host directories (`{slot}` required) emptied after untrusted jobs |
| `cache_max` | optional size cap (e.g. `20G`) for one slot's kept caches together; over it, they are emptied after the job |
| `memory_budget`, `memory_reserve` | host-wide memory cap and per-slot admission estimate |
| `memory_host_headroom` | optional (e.g. `3G`): memory kept for the rest of the host; admission waits when the host cannot spare more than the budget, see above |
| `memory_ramp`, `memory_ramp_share` | how long a new slot counts at a share of its memory limits (default `2m`, `0.5`; `0s` turns the ramp off) |
| `cgroup_parent` | put all runner containers under one cgroup you can cap with systemd |
| `require_file` | the guard starts no slot until this file exists (a gate for a host firewall) |
| `module_blocklist` | kernel modules the host must not autoload for a job (see [Kernel module autoload](#kernel-module-autoload)). Omitted: the host is not touched. `[]`: remove the guard's own file |
| `start_timeout` | how long a slot may take to come up (default 2m) |
| `max_runtime` | the reaper removes a runner that runs longer than this (default: no limit) |
| `reap_interval` | how often exited runners are cleaned up (default 5s) |
| `runner`, `dind` | container templates: `image`, `user`, `command`, `env`, `binds`, `privileged`, `runtime`, `cap_drop`, `cap_add`, `security_opt`, `dns`, `memory`, `memory_high`, `cpus`, `cpu_shares`, `pids`, `healthcheck`, `log_opts`, `labels`, and for dind `prune_on_stop` |

Omit `dind` for runners without a private Docker daemon.

## Running dind under Sysbox

[Sysbox](https://github.com/nestybox/sysbox) is an OCI runtime that runs the dind sidecar without `privileged`. Root
inside it maps to an unprivileged host uid, so a job that starts a `--privileged` container against that dind gets a
container that cannot see the host's disks or devices. The `sysbox` pool in `examples/guard-pools.yaml` is
`examples/guard.yaml` with `runtime: sysbox-runc` in place of `privileged: true`; run it as a pool of its own (own `prefix`,
own subnets) so you can move repos over one at a time.

Install Sysbox on the host first and register it with Docker (`runtimes` in `daemon.json`). Things that bit us on
Ubuntu 24.04 with Docker 29:

- The Sysbox installer refuses to run while containers exist unless `bip` and `default-address-pools` are set in
  `daemon.json`. Set them to Docker's own defaults first.
- sysbox-fs needs an AppArmor override for `fusermount3` that allows `/var/lib/sysboxfs/**/`.
- Sysbox adds host services (`sysbox-mgr`, `sysbox-fs`) that Docker now depends on for these containers. Keep them
  in mind when you upgrade the kernel or Docker.

What we measured on a real build and a probe suite (private repo, quiet host, runner state on local NVMe):

- A real BuildKit image build took the same time as with privileged dind (388 s against 383 s).
- Three Sysbox slots and one privileged slot ran at the same time. The inner privileged container had uid map
  `0 165536 65536` (privileged dind: `0 0 4294967295`, real host root), 16 `/dev` entries against 218, and no host
  block devices against 14. `/proc/sys`, `/proc/uptime` and `/proc/swaps` are served by sysbox-fs.
- The per-slot firewall fence behaved the same, from the runner and from inside inner containers, and no slot could
  reach another slot's dind.
- Writes to `/proc/sys` and `/proc/sysrq-trigger` from a privileged inner container were refused under Sysbox, and the host's
  values were unchanged. The same writes from a plain privileged container changed the host (we restored it afterwards).
- Compose, published ports, a mounted `docker.sock`, `--network host`, `NET_ADMIN`, ptrace, `chown` on bind mounts,
  overlay mounts and memory limits all worked as under privileged dind. No job changed the host's sysctls, `/dev`,
  accounts, cron or sudoers.

What it does not do:

- Containers still share the host kernel. A kernel exploit is still an escape, and we did not try to escape.
- A job can still make the host kernel load a module. A container with `NET_ADMIN` that creates a link of a type the host
  hasn't loaded (`ip link add ... type ifb`) makes the kernel autoload that module on the host. We saw this under plain runc
  (`bonding`) and under Sysbox, from an unprivileged inner container (`ifb`) and from a privileged one (`nlmon`), so Sysbox
  does not prevent it. Set `module_blocklist` in the guard config to stop it (see
  [Kernel module autoload](#kernel-module-autoload)).
- It only changes the dind sidecar. The runner container, the guard and the firewall are as before.
- Only a few kinds of workflow were tried. Jobs that need KVM, kernel modules or `/proc/sys` writes may not work.
- Start and stop took no longer on a quiet host. Under heavy load on a slow disk we saw slow starts and a container
  that would not stop; keep runner state on a fast local disk.

## Kernel module autoload

A container with `CAP_NET_ADMIN` that creates a network link of a type the host hasn't loaded (`ip link add ... type ifb`) makes
the host kernel load that module. Any job with a dind can start such a container, and we saw it under plain runc and under
Sysbox alike (`ifb`, `nlmon`, `bonding`, `dummy`). The modules are harmless, but a job should not change what the host kernel has loaded.

`module_blocklist` in the guard config fixes it from the guard, with no manual host step:

```yaml
module_blocklist: [dummy, ifb, nlmon, bonding, team, geneve, bareudp, gtp, amt, netdevsim, macsec, ipvlan, vxlan]
```

At startup the guard runs a one-shot container (no network, no privileges, only `/etc/modprobe.d` mounted) that writes
`install <module> /bin/false` for each entry to `/etc/modprobe.d/50-runner-scaling-<prefix>.conf`, so the autoload fails
(`ip link add` says `Unknown device type`). Details:

- **Name only modules the host never uses.** Modules that are already loaded stay loaded: the list only stops new loads.
- It writes only its own file, marked on the first line, and replaces it atomically; a restart with the same list changes nothing.
  `module_blocklist: []` removes its own file and never touches a file it didn't write. Omit the option and the guard doesn't touch the host.
- It applies once per guard start. If the write fails the guard logs an error and counts `module_blocklist_failures_total` (**alert on any**);
  the pool keeps running, without the protection.
- Give every guard with a dind the same list (each writes its own file; the duplicate `install` lines are harmless). A pool without a dind
  doesn't need it: its runner container has no `NET_ADMIN`.
- Checked on a real host: with `nlmon` listed, a `NET_ADMIN` container's `ip link add type nlmon` failed and nothing loaded, while an
  unlisted type (`ifb`) still loaded as before.

## The `runners` CLI

`runners` is a small read-only command for asking a running deployment what it is doing. It talks only to the
scaler's dashboard (`/api/state` and `/metrics`), so it needs the dashboard URL and token and nothing else: no Docker
socket, no GitHub credential. It shows every pool the dashboard folds in (the `DASHBOARD_PEERS` ones too).

```sh
go install github.com/MacLeodTech/runner-scaling/cmd/runners@latest   # or: go build -o runners ./cmd/runners

export RUNNERS_URL=http://localhost:8787            # default
export RUNNERS_TOKEN_FILE=/path/to/dashboard_token  # or RUNNERS_TOKEN; sent as a bearer header, never in the URL

runners            # status: slots in use, queued and running jobs, per pool
runners slots      # every slot with memory, CPU and process count
runners jobs -n 20 # queued, running and the 20 most recent jobs
runners memory     # memory used against memory_budget, per slot
runners watch -i 2 # status, refreshed every 2 seconds
runners status --json   # status, slots, jobs and memory also have --json

runners host --gate-file /gate/firewall-ok --fence 172.30.0.0/16   # on the Docker host (needs Docker access)

source <(runners completion bash)   # or: runners completion zsh
```

- **Token file.** `runners` warns on stderr when the token file is readable by other users (anything beyond mode 0600). If the file is also a container's secret, keep a private 0600 copy for the CLI instead of changing its mode.
- **`runners host`.** It runs the `docker` CLI and lists the runner containers with their runtime and privilege. With
  `--gate-file` (the guards' `require_file`) it also reports whether the firewall gate exists (`unknown` when your user can't read that path, e.g. a gate in a Docker volume under `/var/lib/docker`: run as root, or put the gate on a host directory), and with `--fence`
  (the firewall's `FENCE_SRC`) it marks any container that has an address outside that range as `UNFENCED`.
  Both can also be set with `RUNNERS_GATE_FILE` and `RUNNERS_FENCE`.
- **Release binaries.** Each `v*` tag attaches `runners` binaries for linux and macOS (amd64, arm64) to the GitHub
  release, with a `SHA256SUMS` file.

## Development

```
go test -race ./...
docker build -t runner-scaling:dev .
```

This repository's CI always runs on GitHub-hosted runners. It builds the image that will hold a Docker socket,
so it must not build on a runner that image controls.

## License

Apache-2.0. See [LICENSE](LICENSE). Copyright 2026 MacLeodTech.
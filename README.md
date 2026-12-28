<div align="center">
  <h1>gvx-serverless-actions-runner</h1>
  <p><strong>Scale-to-zero GitHub Actions self-hosted runners, one gVisor sandbox per job.</strong></p>

  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-blue.svg?style=flat" alt="License"></a>
  <a href="https://github.com/gosuda/gvx-serverless-actions-runner/actions/workflows/ci.yml"><img src="https://github.com/gosuda/gvx-serverless-actions-runner/actions/workflows/ci.yml/badge.svg" alt="CI status"></a>
  <a href="https://github.com/gosuda/gvx-serverless-actions-runner/pkgs/container/gvx-serverless-actions-runner"><img src="https://img.shields.io/badge/ghcr.io-image-2496ED.svg?style=flat&logo=docker&logoColor=white" alt="Container image"></a>

[![Built with Depot](https://depot.dev/badges/built-with-depot.svg)](https://depot.dev?utm_source=gosuda)
</div>

## What is this?

`gvx-actions-runner` is a small controller that gives a Linux host, a container, or a Kubernetes cluster an on-demand pool of GitHub Actions runners. Nothing runs while no job waits. When a job is queued, the controller starts one ephemeral runner for it inside a [gvx](https://github.com/gfire-sigs/gvx) sandbox. When the job ends, the sandbox and everything the job wrote are gone.

gvx runs unmodified Linux containers on a memory-safe Go kernel derived from gVisor, inside one unprivileged process. That gives every job its own kernel boundary without root, KVM, or a container daemon on the host.

- **Scale to zero**: with `minRunners: 0` (the default), an idle host runs only the controller. On Kubernetes, runner Pods exist only while jobs run, so idle nodes hold no runner resource requests.
- **No inbound traffic**: the controller registers a [runner scale set](https://github.com/actions/scaleset) and long-polls GitHub. It needs no public endpoint, webhook, or ingress.
- **One job, one sandbox**: each runner gets a just-in-time (JIT) configuration, runs exactly one job, and is deregistered. No state leaks between jobs.
- **Unprivileged**: the controller and `rungvx` run as a normal user. On Kubernetes, Pods run as non-root with every capability dropped and the `RuntimeDefault` seccomp profile.
- **Five deployment targets**: a hardened systemd unit, a Windows service, a macOS launchd agent (Apple Silicon), a multi-arch container image, and a Helm chart.

## Why this project?

It gives every job its own kernel and scales to zero, without root, a Docker daemon, KVM, or a Kubernetes dependency. In exchange, it pays in raw speed and in Docker-based job support (see [Trade-offs](#trade-offs)).

| | Stock runner (`svc.sh`) | Docker-based runner | [ARC](https://github.com/actions/actions-runner-controller) (scale sets) | **gvx-serverless-actions-runner** |
| :--- | :--- | :--- | :--- | :--- |
| Job isolation | Host user; state carries over between jobs | Shares the host kernel | Pod; shares the node kernel | **Own gVisor kernel per job** |
| Ephemeral JIT runners | Persistent by default | Depends on setup | Yes | Yes (same scale set API) |
| Autoscaling and scale to zero | No, always on | Needs extra tooling | Yes, **requires Kubernetes** | Yes, **also on one systemd host or one container** |
| Privileges | Host user | Docker socket (root-equivalent) or privileged dind | Privileged for dind mode | **Non-root, no capabilities, `RuntimeDefault` seccomp** (AppArmor unconfined) |
| Inbound traffic | None | None | None | None |
| Footprint | One service | One container | Controller, listeners, CRDs | **One binary**; the controller requests 64 MiB |
| Hosts | Linux, macOS, Windows | Linux | Kubernetes | Linux (`amd64`, `arm64`), Windows (`linux/amd64` or `linux/arm64` jobs), Apple Silicon macOS (`linux/arm64` jobs) |
| Kernel isolation on Kubernetes | Not applicable | Not applicable | Needs `runsc` or Kata on nodes and a `RuntimeClass` | **Plain Pods on any cluster**, no node changes |

What that buys you:

1. **ARC-style autoscaling without Kubernetes.** A single host gets scale set long polling, one JIT runner per job, and scale to zero. In the [verified run](#verified), three parallel jobs ran and the host went back to zero sandboxes and zero `rungvx` processes.
2. **A sandbox boundary without privileges.** No Docker socket, `--privileged`, or `/dev/kvm`. For untrusted code, such as pull requests to a public repository, the attack surface is much smaller than a stock runner or a shared host kernel.
3. **gVisor isolation on any cluster.** ARC needs a cluster admin to install `runsc` on every node for the same boundary. Here it works with ordinary non-root Pods.
4. **Per-job limits built in.** Every sandbox has its own CPU and memory cap and a disk-backed ephemeral `_work` volume, also in `local` mode.
5. **One code base for five targets.** The same controller and flags drive systemd, a Windows service, launchd, `docker run`, and Helm. On Windows, gvx uses the Windows Hypervisor Platform, and on Apple Silicon, Hypervisor.framework. So a Windows PC or a Mac becomes a Linux runner pool without Docker Desktop, WSL2, or a Linux VM.

It fits best when you want to **run untrusted or public-repository CI safely on hosts or clusters you already have, with nothing running while idle**. If raw build speed or `container:` jobs matter most today, use ARC (optionally with a gVisor `RuntimeClass`).

## How it works

```mermaid
sequenceDiagram
    participant GH as GitHub Actions
    participant C as gvx-actions-runner
    participant S as gvx sandbox (rungvx)
    C->>GH: create or reuse scale set, open message session
    loop long poll (about 50 s)
        C->>GH: get message (max capacity)
        GH-->>C: statistics.totalAssignedJobs = N
    end
    C->>GH: acquire jobs, generate JIT config per runner
    C->>S: rungvx run ghcr.io/actions/actions-runner (JIT config in env)
    S->>GH: runner connects, runs one job, reports result
    S-->>C: process exits
    C->>GH: (idle surplus only) remove runner
```

The controller follows `statistics.totalAssignedJobs` from GitHub: it keeps `min(maxRunners, minRunners + assigned)` runners online. A surplus idle runner (for example, after a job is cancelled before it starts) is removed only after `--idle-grace` and only when GitHub agrees to deregister it, so a runner that just received a job is never killed.

| Backend | Where a runner runs | Idle footprint | Use it for |
| :--- | :--- | :--- | :--- |
| `local` | A `rungvx` child process of the controller | Controller process only | systemd hosts, `docker run`, or a single controller Pod |
| `kubernetes` | Its own short-lived Pod, created through the Kubernetes API | One controller Pod (64 MiB request) | Clusters that should release CPU and memory between jobs |

## Quick start

On a Linux host (amd64 or arm64, no root needed at runtime):

```bash
curl -fsSL https://raw.githubusercontent.com/gosuda/gvx-serverless-actions-runner/main/scripts/install.sh | sudo sh
sudo cp /etc/gvx-actions-runner/example.env /etc/gvx-actions-runner/linux.env
sudoedit /etc/gvx-actions-runner/linux.env    # set GVX_RUNNER_URL, GVX_RUNNER_NAME, credentials
sudo systemctl enable --now gvx-actions-runner@linux
```

Then target the scale set from a workflow:

```yaml
jobs:
  build:
    runs-on: gvx-linux   # the value of GVX_RUNNER_NAME
    steps:
      - uses: actions/checkout@v5
      - run: make test
```

The first start pulls and compiles the runner image into the layer cache (about one minute). Later sandboxes start in about one second.

## Install

### systemd

`scripts/install.sh` installs `rungvx` (checksum-verified from the gvx release), `gvx-actions-runner`, a `gvx-runner` system user, and the template unit [`gvx-actions-runner@.service`](deploy/systemd/gvx-actions-runner@.service). Each instance reads `/etc/gvx-actions-runner/<instance>.env`, so one host can serve several scale sets.

```bash
sudo sh install.sh --version v0.1.0                 # a specific release
sudo sh install.sh --binary ./gvx-actions-runner    # a local build
journalctl -fu gvx-actions-runner@linux
```

The unit runs without capabilities, with `NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`, and `PrivateDevices`. The layer cache lives in `/var/cache/gvx-actions-runner` and is shared by every instance. On stop, the controller gets `SIGTERM` first so it can stop its sandboxes and deregister their runners.

### Windows service

On Windows 10 2004+ or Windows 11, gvx runs Linux jobs on the Windows Hypervisor Platform (`whpx`). It needs no WSL2, Docker Desktop, or Hyper-V VM. Run these commands from an elevated PowerShell:

```powershell
irm https://raw.githubusercontent.com/gosuda/gvx-serverless-actions-runner/main/scripts/install-windows.ps1 -OutFile install-windows.ps1
.\install-windows.ps1 -Name gvx-win -EnableHypervisorPlatform   # restart Windows once if it enables the feature
notepad $env:ProgramData\gvx-actions-runner\gvx-win.env        # set GVX_RUNNER_URL and credentials
Start-Service gvx-actions-runner-gvx-win
Get-Content -Wait $env:ProgramData\gvx-actions-runner\logs\gvx-win.log
```

[`scripts/install-windows.ps1`](scripts/install-windows.ps1) verifies both downloads against `SHA256SUMS` and installs them into `%ProgramFiles%\gvx-actions-runner`. It creates the service `gvx-actions-runner-<name>`, which:

- runs as the virtual account `NT SERVICE\gvx-actions-runner-<name>`, not LocalSystem;
- starts automatically (delayed) and restarts on failure through SCM recovery actions;
- reads `%ProgramData%\gvx-actions-runner\<name>.env`, which only Administrators, SYSTEM, and the service account can read.

On Stop or Shutdown, the controller stops its sandboxes and deregisters their runners. The controller also holds every `rungvx` child in a kill-on-close Job Object, so no sandbox outlives it. Remove the service with `-Uninstall`, and add `-Purge` to delete its data too.

### macOS (launchd)

On an Apple Silicon Mac, gvx runs `linux/arm64` jobs on Hypervisor.framework (`hvf`) as your user. It needs no sudo, Docker Desktop, or Linux VM.

```bash
curl -fsSL https://raw.githubusercontent.com/gosuda/gvx-serverless-actions-runner/main/scripts/install-macos.sh | sh -s -- --name gvx-mac
$EDITOR ~/.config/gvx-actions-runner/gvx-mac.env    # set GVX_RUNNER_URL and credentials
launchctl kickstart -k gui/$(id -u)/dev.gosuda.gvx-actions-runner.gvx-mac
tail -f ~/Library/Logs/gvx-actions-runner/gvx-mac.log
```

`scripts/install-macos.sh` installs `rungvx` and `gvx-actions-runner` into `~/.local/bin` and writes the env file (mode 0600). It then loads the LaunchAgent [`dev.gosuda.gvx-actions-runner.plist`](deploy/launchd/dev.gosuda.gvx-actions-runner.plist) into the `gui/<uid>` domain, or into `user/<uid>` without a login session. launchd restarts the controller when it crashes and sends `SIGTERM` on stop, so it can stop its sandboxes and deregister their runners. Remove it with `--uninstall`.

### Container

```bash
docker run -d --name gvx-runner \
  --security-opt apparmor=unconfined \
  -v gvx-cache:/cache \
  -e GVX_RUNNER_URL=https://github.com/OWNER/REPO \
  -e GVX_RUNNER_NAME=gvx-docker \
  -e GVX_RUNNER_TOKEN \
  ghcr.io/gosuda/gvx-serverless-actions-runner:latest
```

The image (`linux/amd64`, `linux/arm64`) holds the controller and `rungvx`, runs as UID 65532, and needs no `--privileged`, added capabilities, or devices. It does need `apparmor=unconfined` on hosts with AppArmor (Ubuntu, Debian): the default `docker-default` profile denies the `ptrace` calls that the gvx `systrap` platform uses. gvx confines each guest with its own `seccomp` and Landlock rules.

### Kubernetes (Helm)

```bash
kubectl create namespace gvx-runner
kubectl -n gvx-runner create secret generic gvx-auth --from-literal=github_token="$GITHUB_TOKEN"
helm install gvx oci://ghcr.io/gosuda/charts/gvx-actions-runner -n gvx-runner \
  --set githubConfigUrl=https://github.com/OWNER/REPO \
  --set auth.existingSecret=gvx-auth
```

The default `backend: kubernetes` creates one Pod and one JIT Secret per job. The controller sets the Pod as the Secret’s owner so Kubernetes can garbage-collect the Secret when the Pod is deleted. Runner Pods mount no service account token, run as UID 65532, drop every capability, and use `RuntimeDefault` seccomp with `appArmorProfile: Unconfined` (see [Container](#container) for why). The controller needs a namespaced Role for `pods` and `secrets` only.

| Value | Default | Meaning |
| :--- | :--- | :--- |
| `githubConfigUrl` | (required) | Repository, organization, or enterprise URL |
| `scaleSetName` | release name | `runs-on` label of the scale set |
| `minRunners` / `maxRunners` | `0` / `4` | Warm runners and the concurrency cap |
| `auth.existingSecret` | | Secret with `github_token`, or `github_app_client_id`, `github_app_installation_id`, `github_app_private_key` |
| `backend` | `kubernetes` | `kubernetes` (Pod per job) or `local` (sandboxes inside the controller Pod) |
| `runner.memory` / `runner.cpus` | `4g` / `2` | Limits inside each sandbox |
| `runner.workDiskSize` | `20g` | Disk-backed ephemeral `_work` volume; empty keeps `_work` in memory |
| `runnerPod.startupTimeout` | `5m` | Initial limit for a Pod to reach `Running`, including scheduling and image pulls |
| `runnerPod.resources` | requests 100m CPU and 256 MiB; limits 2 CPU and 5 GiB | Small requests keep node reservations low; limits cap each runner Pod |
| `runnerPod.cacheHostPath` | `/var/cache/gvx-actions-runner-pods` | Node directory that keeps the layer cache warm; empty uses an `emptyDir` |
| `runnerPod.nodeSelector` / `tolerations` | | Placement of runner Pods |
| `metrics.service.enabled` / `metrics.serviceMonitor.enabled` | `false` | Expose `/metrics` |

See [`values.yaml`](charts/gvx-actions-runner/values.yaml) for every value.

#### Runner Pod startup

The controller logs waiting reasons and the time from Pod creation to the first observation of `Running`. This ends the startup check for that Pod. If a Pod is still `Pending` at the limit, the next successful poll starts cleanup. A change to the Pod between that poll and deletion forces a fresh status check.

For failed Pods, controller logs now show the termination reason and exit code when available. The controller no longer collects the last five lines of container output. To investigate further, check the runner logs separately while the Pod still exists or use your cluster's log archive.

Five minutes is a starting point. Compare startup times with cold and warm caches on your cluster before choosing an operating limit. The [verified](#verified) cold start of about 160 seconds measures the full interval from job queueing to execution.

If linking a JIT Secret to its Pod fails after retries, the controller starts deleting the Secret while GitHub deregistration proceeds. Running containers already have their environment. The controller keeps the Pod as a recovery record until it confirms ownership or Secret removal, even if the Pod exits, times out or receives a stop request in the meantime. A failed start holds its slot until Secret removal and Pod exit are confirmed.

A metadata-only dry-run patch checks the attempt ID after a lost Secret creation response. On restart the controller also checks for unlinked Secrets using the surviving Pod identities. A completed Pod with an outstanding Secret check still holds its slot until cleanup is confirmed. The controller cannot discover an orphan without a surviving Pod. Unresolved API errors can keep a slot occupied.

#### Shutdown and restart

The controller stops admitting runners on shutdown. It allows up to 75 seconds of the default 90-second grace period for the message session, runner deregistration and sandbox shutdown. If GitHub refuses deregistration, the controller leaves the runner alone and logs the reason. Local processes remain subject to the host service manager's shutdown policy.

On Kubernetes, a terminating Pod still occupies a slot. The controller tries a Pod deletion up to three times per poll cycle for transient failures and checks for exit before reusing the slot. If a Pod creation response is lost, the controller requires two checks at least a minute apart to confirm absence. On restart it waits for a complete Pod inventory, then counts nonterminal runner Pods for this registration URL, runner group and scale set against `maxRunners`. Check the startup log for occupied and available slots. Pods from older versions can lack group identity. Matching legacy Pods count against capacity until they exit. The controller logs their names and leaves them in place. Verify ownership and job status before cleaning them up manually.

## Configuration

Every flag has an environment variable: upper-case the flag name, replace `-` with `_`, and prefix `GVX_RUNNER_` (`--max-runners` becomes `GVX_RUNNER_MAX_RUNNERS`). Flags win over the environment.

| Flag | Default | Meaning |
| :--- | :--- | :--- |
| `--url` | (required) | Where to register the scale set |
| `--name` | (required) | Scale set name and `runs-on` label |
| `--labels` | | Extra labels, comma-separated |
| `--runner-group` | `default` | Runner group |
| `--token`, `--token-file` | `$GITHUB_TOKEN` | Personal access token (`repo` scope for a repository, `admin:org` for an organization) |
| `--app-client-id`, `--app-installation-id`, `--app-private-key[-file]` | | GitHub App credentials (preferred) |
| `--min-runners` / `--max-runners` | `0` / `4` | Warm pool and concurrency cap |
| `--idle-grace` | `2m` | Age before a surplus idle runner may be removed |
| `--backend` | `local` | `local` or `kubernetes` |
| `--kube-startup-timeout` | `5m` | Positive duration for a runner Pod to reach `Running` |
| `--runner-image` | `ghcr.io/actions/actions-runner:latest` | Image with the runner in `/home/runner` |
| `--runner-memory` / `--runner-cpus` / `--pids-limit` | `4g` / `2` / `0` | Sandbox limits |
| `--work-disk-size` | `20g` | Ephemeral ext4 volume for `_work` |
| `--cache-dir` | rungvx default | Layer cache directory |
| `--pre-pull` | `true` | Pull the runner image at startup |
| `--host-ca-certs` | `false` | Inject host root CAs (TLS-inspecting proxies) |
| `--extra-rungvx-args` | | Extra `rungvx run` flags, such as `--host-dns 1.1.1.1` |
| `--delete-scale-set-on-exit` | `false` | Remove the scale set on shutdown |
| `--health-addr` | | Serve `/healthz`, `/readyz`, and `/metrics` |
| `--log-level` / `--log-format` | `info` / `text` | Logging |
| `--log-file` | stderr | Append logs to a file (used by the Windows service) |
| `--env-file` | | Read `KEY=VALUE` defaults from a file; process variables and flags win |

Run `gvx-actions-runner -h` for the `--kube-*` flags of the Kubernetes backend.

### Metrics

| Metric | Type | Meaning |
| :--- | :--- | :--- |
| `gvx_runner_ready` | gauge | 1 while the controller holds a message session |
| `gvx_runner_desired` | gauge | Runners GitHub wants online |
| `gvx_runner_sandboxes{phase}` | gauge | Sandboxes that are `idle`, `busy`, or `draining` |
| `gvx_runner_started_total` | counter | Sandboxes started |
| `gvx_runner_start_failures_total` | counter | JIT or sandbox start failures |
| `gvx_runner_jobs_started_total` | counter | Jobs started |
| `gvx_runner_jobs_completed_total{result}` | counter | Jobs completed, by result |
| `gvx_runner_job_queue_wait_seconds` | summary | Seconds from queue entry to runner assignment, exposed as `_sum` and `_count` |

The controller keeps the most recent 8,192 start and completion events in memory for up to one hour. Within that window, it counts each event once per runner request ID, even across listener reconnects. Events without a request ID count on every delivery.

A job start contributes a wait sample only when both `queueTime` and `runnerAssignTime` are present and assignment occurs at or after queue entry.

## Inside a job

A job sees the stock `ghcr.io/actions/actions-runner` image: Ubuntu, user `runner` with passwordless `sudo`, and a gVisor kernel (`uname -r` prints `4.19.0-gvisor`).

| Property | Value |
| :--- | :--- |
| CPUs and memory | `--runner-cpus` and `--runner-memory` (`nproc` and `free` report them) |
| `_work` | Disk-backed ephemeral ext4 volume of `--work-disk-size`, deleted after the job |
| Root filesystem | Read-only image layers with an in-memory writable layer |
| Network | Outbound NAT; the sandbox has its own network stack and no host network access |

## Trade-offs

- **Performance**: on Linux, gvx uses the `systrap` platform, which traps guest system calls with `seccomp` in stub processes instead of using hardware virtualization. Syscall-heavy work runs slower than on the host: in the verified run, compiling and testing this repository took about 3 minutes per job.
- **No `container:` or `services:` jobs yet**: these need Docker, which the stock runner image does not start. gvx can run `docker:dind`, but built-in support is not implemented. ARC supports them through dind or its Kubernetes mode.
- **gVisor kernel limits**: no kernel modules, eBPF, `io_uring`, `nftables` (use `iptables-legacy`), or GPU.
- **Cold start**: the first pull compiles the runner image into the layer cache in about 70 seconds. After that, a sandbox starts in about 1 second. On Kubernetes, `runnerPod.cacheHostPath` keeps the cache warm per node.
- **AppArmor**: Ubuntu and Debian hosts need `apparmor=unconfined` for the container or Pod (see [Container](#container)).
- **Same architecture only**: guests must match the host CPU (`linux/amd64` or `linux/arm64`).
- **One controller per scale set**: a scale set has one message session, so run one replica per scale set.
- **Nested gvx**: the container image inside a gvx-based Docker engine on macOS (gvx `hvf` outside, `systrap` inside) needs [gfire-sigs/gvx#298](https://github.com/gfire-sigs/gvx/pull/298). Without it, the inner `rungvx` stops with `SIGILL` at startup.
- **Maturity**: ARC is the official and widely deployed option. This project is new.

## Verified

The repository's [`e2e`](.github/workflows/e2e.yml) workflow runs three parallel jobs on a deployed scale set: checkout, `setup-go`, `go test` of this repository, and outbound HTTPS. Every target ran against `github.com` on 2026-11-28:

| Target | Host | Result | Queue to running | State after the run |
| :--- | :--- | :--- | :--- | :--- |
| systemd, `local` backend | Intel Xeon E5-2670 v2, Ubuntu 26.04 | 3 of 3 passed | about 13 s | 0 sandboxes, 0 `rungvx` processes |
| Helm, `kubernetes` backend | k3s v1.36, containerd 2.3, same node | 3 of 3 passed | about 2 min 40 s with an empty node cache | Controller Pod only; no runner Pods or JIT Secrets |
| launchd, `local` backend (`hvf`) | Apple M4 Max, macOS 26 | 3 of 3 passed (`maxRunners: 2`) | about 11 s | 0 sandboxes |
| Windows service, `local` backend (`whpx`) | AMD EPYC 4585PX, Windows 11 Pro build 26300 (QEMU VM with nested virtualization) | 3 of 3 passed (`maxRunners: 2`) | about 16 s | 0 sandboxes; SCM stop in 1.6 s |

The Kubernetes cold start includes three Pods compiling the runner image into an empty `cacheHostPath` at once. Later Pods on the same node start in seconds.

## Contributing

```bash
go vet ./... && go test -race ./...
helm lint charts/gvx-actions-runner --set githubConfigUrl=https://github.com/o/r --set auth.token=t
```

Commits follow Conventional Commits (`feat:`, `fix:`, `ci:`, `docs:`). CI runs on [Depot](https://depot.dev) runners and builds the image natively for amd64 and arm64.

## License

Copyright 2026 GoSuda. Licensed under the Apache License, Version 2.0; see [LICENSE](LICENSE).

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
- **Three deployment targets**: a hardened systemd unit, a multi-arch container image, and a Helm chart.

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

The default `backend: kubernetes` creates one Pod and one JIT Secret per job. The Pod owns the Secret, so Kubernetes deletes both together. Runner Pods mount no service account token, run as UID 65532, drop every capability, and use `RuntimeDefault` seccomp with `appArmorProfile: Unconfined` (see [Container](#container) for why). The controller needs a namespaced Role for `pods` and `secrets` only.

| Value | Default | Meaning |
| :--- | :--- | :--- |
| `githubConfigUrl` | (required) | Repository, organization, or enterprise URL |
| `scaleSetName` | release name | `runs-on` label of the scale set |
| `minRunners` / `maxRunners` | `0` / `4` | Warm runners and the concurrency cap |
| `auth.existingSecret` | | Secret with `github_token`, or `github_app_client_id`, `github_app_installation_id`, `github_app_private_key` |
| `backend` | `kubernetes` | `kubernetes` (Pod per job) or `local` (sandboxes inside the controller Pod) |
| `runner.memory` / `runner.cpus` | `4g` / `2` | Limits inside each sandbox |
| `runner.workDiskSize` | `20g` | Disk-backed ephemeral `_work` volume; empty keeps `_work` in memory |
| `runnerPod.resources` | 2 CPU, 4 GiB requests | Requests and limits of runner Pods |
| `runnerPod.cacheHostPath` | `/var/cache/gvx-actions-runner-pods` | Node directory that keeps the layer cache warm; empty uses an `emptyDir` |
| `runnerPod.nodeSelector` / `tolerations` | | Placement of runner Pods |
| `metrics.service.enabled` / `metrics.serviceMonitor.enabled` | `false` | Expose `/metrics` |

See [`values.yaml`](charts/gvx-actions-runner/values.yaml) for every value.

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

## Inside a job

A job sees the stock `ghcr.io/actions/actions-runner` image: Ubuntu, user `runner` with passwordless `sudo`, and a gVisor kernel (`uname -r` prints `4.19.0-gvisor`).

| Property | Value |
| :--- | :--- |
| CPUs and memory | `--runner-cpus` and `--runner-memory` (`nproc` and `free` report them) |
| `_work` | Disk-backed ephemeral ext4 volume of `--work-disk-size`, deleted after the job |
| Root filesystem | Read-only image layers with an in-memory writable layer |
| Network | Outbound NAT; the sandbox has its own network stack and no host network access |

## Limits

- **Container jobs and services**: jobs that use `container:` or `services:` need Docker, which the stock runner image does not start. gvx can run `docker:dind`; built-in support is not implemented yet.
- **Same architecture only**: guests must match the host CPU (`linux/amd64` or `linux/arm64`).
- **Performance**: on Linux, gvx uses the `systrap` platform, so syscall-heavy work (large builds) runs slower than on the host.
- **Kernel features**: gVisor omits kernel modules, eBPF, `io_uring`, and `nftables` (use `iptables-legacy`).
- **One controller per scale set**: a scale set has one message session, so run one replica per scale set.

## Verified

The repository's [`e2e`](.github/workflows/e2e.yml) workflow runs three parallel jobs (checkout, `setup-go`, `go test`, outbound HTTPS) on a deployed scale set. Results on an Intel Xeon (Ubuntu 26.04, kernel 7.0, k3s v1.36):

| Target | Result | Queue to running | Idle state after the run |
| :--- | :--- | :--- | :--- |
| systemd, `local` backend | 3 of 3 passed | about 13 s | 0 sandboxes, 0 `rungvx` processes |
| Helm, `kubernetes` backend | see [Kubernetes test](#kubernetes-test) | | |

## Contributing

```bash
go vet ./... && go test -race ./...
helm lint charts/gvx-actions-runner --set githubConfigUrl=https://github.com/o/r --set auth.token=t
```

Commits follow Conventional Commits (`feat:`, `fix:`, `ci:`, `docs:`). CI runs on [Depot](https://depot.dev) runners and builds the image natively for amd64 and arm64.

## License

Apache-2.0; see [LICENSE](LICENSE).

# Nano Cloud

[中文](./README.zh-CN.md)

[![Go](https://img.shields.io/badge/Go-1.25+-00ADD8?logo=go)](https://golang.org)
[![License](https://img.shields.io/badge/License-MIT-blue.svg)](./LICENSE)
[![Docker](https://img.shields.io/badge/Docker-24.0+-2496ED?logo=docker)](https://docker.com)

> Distributed agent execution — gateway/worker architecture, Docker isolation, one command to scale your [nano-agent](https://github.com/nano-harness/nano-agent) fleet.
>
> Part of the [nano series](https://nano-harness.github.io) — [nano-symphony](https://github.com/nano-harness/nano-symphony) · [nano-agent](https://github.com/nano-harness/nano-agent) · [nano-cloud](https://github.com/nano-harness/nano-cloud). Pairs with the [harness-101](https://nano-harness.github.io) course.

Nano Cloud is the Gateway + Worker backend for the **Nano Agent** ecosystem. The Gateway dispatches runs and serves the Console; Workers connect to it and start isolated Docker runtime containers.

## Quick Start

Install Docker and Docker Compose, keep `nano-agent` in a sibling `../nano-agent` checkout, then run:

```bash
git clone https://github.com/nano-harness/nano-agent.git ../nano-agent
make quickstart
```

The wizard configures `.env`, builds the required runtime images when possible, and starts Gateway + Worker. For the local default, open [http://localhost:8081/console](http://localhost:8081/console), sign in with the local-only `dev-token`, approve the Worker's short code, and create a test run. Use a different token for any non-local deployment.

See [setup wizard details](#3-minute-quick-start), [remote Gateway mode](#remote-gateway-mode), or [troubleshooting](#troubleshooting).

```mermaid
graph TD
    A[Nano Agent CLI / API Client] -->|HTTP / SSE| G[Nano Gateway]
    W[Nano Worker] -->|WebSocket| G
    W -->|Spawns| D[Docker Container]
    D -->|Runs| R[Agent Runtime]
```

## What runs where?

- **Gateway**: central HTTP/WebSocket server, Console, run dispatch, pairing approval.
- **Worker**: connects to the Gateway and starts isolated Docker runtime containers.
- **Runtime images**: `nano-agent-runtime`, `nano-cli-runtime`, and optional network-policy runtime used by the Worker.

## Security hardening

The Worker config supports an optional `container_runtime` key (for example, `runsc` for gVisor) that starts agent containers with `docker run --runtime=<value>`.

For untrusted, model-generated code you can run agent containers under gVisor (`runsc`) instead of runc, and restrict egress per run with network policies (`none` / `allowlist` / `all`) enforced by the `net-policy-proxy` sidecar. See [`docs/SECURITY-HARDENING.md`](docs/SECURITY-HARDENING.md) ([中文](docs/SECURITY-HARDENING.zh-CN.md)) for the isolation selection matrix by threat tier, the full network policy matrix, credential guidance, and how it layers with nano-agent's bwrap/sandbox-exec sandbox.

## Positioning: Harbor-style evaluation backend (mid-term)

Nano Cloud's mid-term positioning is the **execution backend for large-scale nano-agent benchmarks**, following the paradigm of [Harbor](https://github.com/laude-institute/harbor) in the Terminal-Bench ecosystem: each benchmark task runs in its own container, and an **independent verifier** — not the agent, not the model — scores the outcome. The object under evaluation is *any complete agent*, not "a model plus a fixed scaffold", so the same harness can benchmark nano-agent releases, third-party agents, and ablations side by side.

This maps onto the existing architecture:

- **Gateway** = experiment scheduler: dispatches tasks and collects run events/verdicts;
- **Worker fleet** = parallel executors: one containerized task per run, resource-capped via `Policy.resources`;
- **Verifier** = a separate consumer of task artifacts that runs after the agent finishes — see the handoff-surface principle in [`docs/SECURITY-HARDENING.md`](docs/SECURITY-HARDENING.md) for why its consumption path must be audited.

Target scale: full **SWE-bench 500-task** runs and **pass^k** repeated-trial experiments, which require tens to hundreds of runs executing in parallel across the worker fleet.

A caveat this positioning is designed around: **the evaluation environment itself introduces variance** — different sandbox backends (runc vs `runsc`) install dependencies at different speeds, which shifts timeout-sensitive scores. Serious comparisons require unified hardware, a fixed sandbox backend, and repeated runs; making that reproducibility practical at fleet scale is one of the problems nano-cloud-as-eval-backend exists to solve.

## 3-minute quick start

Use one entry point for first-time setup:

```bash
make quickstart
```

The wizard will:

1. create `.env` from `.env.example` if needed;
2. check Docker and Docker Compose;
3. ask for Gateway URL, LLM base URL, API key, model, mirror, and Go proxy;
4. build local runtime images when the sibling `../nano-agent` checkout is available;
5. start Docker Compose;
6. print the Console URL, approval steps, a sample run command, and diagnostics commands.

For the local default, open [http://localhost:8081/console](http://localhost:8081/console), login with `dev-token`, approve the pending Worker short code, then create a test run from the Console.

> If runtime image build is skipped because `../nano-agent` is missing, clone `nano-agent` next to this repository or provide prebuilt runtime images before running real `nano_agent` tasks.

## Daily commands

```bash
make quickstart   # configure and start Gateway + Worker
make logs         # follow compose logs
make stop         # stop services
make reset        # stop services and remove local .workdir state
make test         # run Go tests
```

## Remote Gateway mode

When connecting only a Worker to an existing remote Gateway:

```bash
make quickstart
```

Enter your remote relay URL, for example `wss://nano-gateway.example.com`. The wizard starts only the Worker service and prints the remote Console URL. Approve the Worker in that Console.

## Configuration

Most first-time users only need `.env`:

- `RELAY_URL`: Gateway relay URL, such as `ws://localhost:8081` or `wss://your-gateway.com`.
- `NANO_BASE_URL`: OpenAI-compatible LLM endpoint.
- `NANO_API_KEY`: LLM API key.
- `NANO_MODEL`: model name.
- `DOCKERHUB_MIRROR`, `GOPROXY`: optional acceleration settings.

Advanced Worker configuration lives in [`configs/worker.example.yaml`](configs/worker.example.yaml). The Worker CLI can also generate config files directly:

```bash
go build -o bin/worker ./cmd/worker
./bin/worker quickstart
./bin/worker diagnose -relay ws://localhost:8081 --verbose
```

## Console onboarding

The Console shows:

- Gateway health and current Worker status;
- pending Worker pairing requests and short-code approval;
- a minimal test-run form;
- recent runs, event links, and run detail diagnostics.

## Troubleshooting

Start with these commands:

```bash
make logs
./bin/worker diagnose -relay ws://localhost:8081 --verbose
```

Common causes:

- Docker daemon is not running.
- Worker was not approved in the Console.
- `NANO_API_KEY` or model settings are missing.
- Runtime images are missing.
- Proxy, Docker mirror, or `GOPROXY` settings are incorrect.

More low-level local debugging steps are in [`LOCAL_DEBUG.md`](LOCAL_DEBUG.md).

## Project structure

- `cmd/`: binaries for Gateway, Worker, and runtimes.
- `pkg/`: Gateway and Worker core logic.
- `proto/`: Runtime Protocol V1 protobuf definitions.
- `configs/`: example Worker configuration.
- `deployment/`: production Gateway deployment helper.
- `scripts/`: setup and local operation scripts.
- `docker/`: Gateway, Worker, and runtime Dockerfiles.

## Development

Requires Go 1.25+ and Docker.

```bash
go build ./...
go test ./...
```

Note: this repository currently uses `replace github.com/nano-harness/nano-agent => ../nano-agent`, so commands that build `cmd/runtime-nano-agent` require the sibling `../nano-agent` checkout.

# Build guide

How to produce the artifacts you install: **agent OS packages** and **container images for console / UI / agent**. Both are driven from the project root `Makefile`. This guide explains what each target does, why they exist alongside each other, and the variables you'll override per environment.

If you only want to install a release someone else built, you don't need this — go to [`install.md`](install.md). This guide is for whoever builds the release.

---

## Why two artifact types

The agent is delivered as **OS packages** *and* as a **container image**. They are not redundant — they serve different deployment models:

- **OS packages** install the agent on the **PostgreSQL host itself**, with a real systemd unit, a real `pgbelaycrew` user in the `postgres` group, peer auth via Unix socket, and direct filesystem reach to `PGDATA` and the WAL archive. This is what production sites use. Five formats so the agent installs cleanly on every Linux distro your fleet might be on (Debian, RHEL, Alpine, Arch, generic tarball).
- **Container image** of the agent exists primarily for the **validation harness** — same code, packaged for a Docker network. Production agents don't run in containers because the host requirements (`PGDATA`, sockets, host wal-g) make container packaging awkward.

The console and UI are container-only — they don't have host-level requirements.

Everything builds for **amd64 and arm64**. Multi-arch is not optional: Apple Silicon laptops and Graviton fleets are normal now.

---

## Prerequisites

Minimum host tooling:

| Need | For |
|---|---|
| `docker` ≥ 24 with the `buildx` plugin | All targets — even the "no-Docker" agent build path uses Docker for cross-arch packaging by default. |
| `make` | Driving the targets. |
| `git` | Version + commit injection (the build embeds `git rev-parse --short HEAD` into binaries). |

Optional:

| Need | For |
|---|---|
| Go toolchain (matching `go.mod`) | `--no-docker` agent build, native `make backend-build` / `make agent-build`. |
| `node` ≥ 20, `npm` | Native `make ui-build`. |
| `nfpm` | `--no-docker` agent packaging. |

In CI, none of the optional tools are required: every build runs in a pinned container.

---

## Versioning

Every module's `VERSION` file holds the same string, in the form `YY.MM.<short-sha>`:

```bash
$ make version
VERSION=26.05.2ce6d86
COMMIT=2ce6d86
BUILD_DATE=2026-05-08T19:10:00Z
REGISTRY=ghcr.io/pgbelaycrew
TAG=26.05.2ce6d86
PLATFORMS=linux/amd64,linux/arm64
```

- `VERSION` is read from `modules/agent/VERSION`. The three modules are kept in lockstep — there is no path where the agent and the console can drift apart, because the gRPC contract evolves together.
- `make bump-version` runs `scripts/bump-version.sh`, which writes the same `YY.MM.<sha>` into every module's `VERSION` file. Run it before tagging a release; commit the result.

Override at invocation time:

```bash
make image-backend REGISTRY=ghcr.io/myorg TAG=v1.2.3
make packages       # honors VERSION from modules/agent/VERSION
```

---

## Agent packages — what `make packages` produces

Five formats × two arches = 10 artifacts in `modules/agent/dist/`:

| Target | Output |
|---|---|
| `make packages-deb` | `pgbelaycrew-agent_<ver>_{amd64,arm64}.deb` |
| `make packages-rpm` | `pgbelaycrew-agent-<ver>-1.{x86_64,aarch64}.rpm` |
| `make packages-apk` | `pgbelaycrew-agent_<ver>_{amd64,arm64}.apk` |
| `make packages-archlinux` | `pgbelaycrew-agent-<ver>-1-{x86_64,aarch64}.pkg.tar.zst` |
| `make packages-tgz` | `pgbelaycrew-agent_<ver>_linux_{amd64,arm64}.tar.gz` |
| `make packages` | All of the above |
| `make packages-amd64` / `make packages-arm64` | All formats, single arch |
| `make packages-bundle` (`-deb` / `-rpm` / `-apk` / `-archlinux` / `-tgz`) | Same formats, but with **`wal-g` bundled** into the package (`pgbelaycrew-agent-bundle.*`) |

By default the agent package does **not** ship `wal-g` — operators install the version their team is on (see [`configure.md`](configure.md)). The `packages-bundle*` targets (`build-deb.sh --with-walg [--walg-version vX.Y.Z]`) produce a `pgbelaycrew-agent-bundle` package with a pinned `wal-g` baked in, for fleets that prefer one self-contained artifact.

Under the hood: `modules/agent/packaging/build-deb.sh`. It runs Go cross-compilation in a `golang:1.24-bookworm` container, then hands the binary to `goreleaser/nfpm` for `.deb` / `.rpm` / `.apk` / `.archlinux`, and tars the rest. No host toolchain needed.

If you do have Go and `nfpm` locally and prefer not to spawn containers:

```bash
modules/agent/packaging/build-deb.sh --no-docker
```

The packages embed `version`, `commit`, and `build_date` via `-ldflags="-X main.version=… -X main.commit=… -X main.buildDate=…"`. `pgbelaycrew-agent version` echoes them; surface them in your release notes so support requests carry the build identity.

### Post-install behavior (good to know when shipping)

The packages run a portable post-install script (`modules/agent/packaging/postinst.sh`) that:

- creates the `pgbelaycrew` system user and adds it to the `postgres` group;
- creates `/etc/pgbelaycrew`, `/var/lib/pgbelaycrew`, `/var/log/pgbelaycrew` with `0750`;
- copies `agent.toml.example` to `/etc/pgbelaycrew/agent.toml` if no config exists yet;
- ships `observer-role.sql` to `/usr/share/pgbelaycrew/`;
- registers (but does not enable) the systemd unit.

Operators run `pgbelaycrew-agent enroll` and `systemctl enable --now pgbelaycrew-agent` themselves — see [`install.md`](install.md). The package never auto-starts a daemon.

---

## Container images — what `make images` produces

Four images, each with two tags (`<TAG>` and `latest`):

| Target | Image |
|---|---|
| `make image-backend` | `<REGISTRY>/console:<TAG>` |
| `make image-ui` | `<REGISTRY>/ui:<TAG>` |
| `make image-agent` | `<REGISTRY>/agent:<TAG>` |
| `make images` | All three |

Defaults:

```
REGISTRY = ghcr.io/pgbelaycrew
TAG      = $(VERSION)            # the YY.MM.<sha> string
```

Override per environment:

```bash
make images REGISTRY=ghcr.io/myorg TAG=v1.2.3
```

Each Dockerfile is multi-stage and small:

- **console** — `golang:1.25-alpine` builder → `gcr.io/distroless/static-debian12:nonroot`. `EXPOSE 8080 9090 9091`.
- **ui** — `node:20-alpine` builder runs `npm run build:prod` (the strict gate refuses if mock flags are set) → `node:20-alpine` runtime. `EXPOSE 3000`. Runs as `node`, not root.
- **agent** — `golang:1.25-alpine` builder → **`ubuntu:24.04`** runtime (not distroless: the bundled `wal-g` is built against Ubuntu glibc and won't run on musl). The image **bundles `wal-g`** (`--build-arg WALG_VERSION=…`) because the console's sandbox RestoreWorker runs this image one-shot to `wal-g backup-fetch`, and the validation harness runs it long-lived next to PG. `EXPOSE 9234`. Runs as root (short-lived one-shot containers); lock down with `USER` + a pre-chowned volume if you need to.

The schema (`goose`) and queue (`river`) migrations are embedded in the **console** image (`migrations/embed.go`) and applied in-process at startup, so there is no separate migrate image to build or publish. See [`install.md`](install.md).

`VERSION`, `COMMIT`, `BUILD_DATE` are passed in via `--build-arg` and `-ldflags`-injected the same way as the agent packages.

### Single-arch (host) vs multi-arch (push)

`make image-*` builds for the **host arch only** and loads into the local Docker engine. This is what you want for development and for the validation harness.

`make image-*-push` uses `docker buildx build --platform linux/amd64,linux/arm64 --push`. It cannot load a multi-arch manifest into the local engine — buildx pushes directly to the registry. This is what you want for releases.

```bash
# Development build, single-arch, local
make images

# Release build, multi-arch, pushed to registry
make images-push REGISTRY=ghcr.io/myorg TAG=v1.2.3

# Override the platform list
make image-backend-push PLATFORMS=linux/amd64
```

You will need `docker login <registry>` before `*-push`. The Makefile will not paper over an unauthenticated push.

---

## Aggregates

For a complete release run:

```bash
# Local — packages + all images (host arch). Useful for end-to-end testing on one box.
make release

# Real release — packages + multi-arch images pushed to the registry.
make release-push REGISTRY=ghcr.io/myorg TAG=v1.2.3
```

Other useful aggregates:

| Target | What it does |
|---|---|
| `make test` | Backend + UI + agent unit tests. |
| `make ci` | Full backend + agent CI (lint, test, vuln-scan, OpenAPI lint, OpenAPI ↔ UI drift). |
| `make clean` | Remove `dist/`, `bin/`, `build/`, `.svelte-kit`. Does not touch images already in the engine. |

---

## Per-module shortcuts

If you only need to rebuild one component:

```bash
# Console
make backend-build      # produces modules/backend/bin/console
make backend-test
make backend-ci         # full backend CI (lint + test + vuln-scan + openapi-drift)
make backend-run        # run with dev defaults

# UI
make ui-install         # npm ci
make ui-build           # production build (strict mock gate)
make ui-test
make ui-lint
make ui-dev             # vite dev server

# Agent
make agent-build        # host-arch binary at modules/agent/bin/agent
make agent-test
make agent-ci
```

These call into per-module `Makefile`s — `modules/backend/Makefile`, `modules/agent/Makefile`. They drive the same logic the CI uses, so a green local run means a green CI run.

---

## Reproducibility — what is and isn't pinned

- **Go toolchain** — pinned to the version in `go.mod` (currently `golang:1.25-alpine` for image builds, `golang:1.24-bookworm` for package cross-compilation). Bump in lockstep with `go.mod`.
- **Node** — pinned to `node:20-alpine`.
- **`nfpm`** — `goreleaser/nfpm:latest` (pin if you need byte-identical reproducibility).
- **Runtime bases** — console uses `gcr.io/distroless/static-debian12:nonroot`; the agent uses `ubuntu:24.04` (override with `--build-arg RUNTIME_IMAGE=…`). All tags are rolling; pin to a digest if you need supply-chain reproducibility.
- **`wal-g` (agent image)** — `--build-arg WALG_VERSION=latest` resolves to whatever GitHub's `/releases/latest` redirects to at build time. Pin `WALG_VERSION` (and optionally `WALG_SHA256`) explicitly for reproducible builds.
- **`COMMIT`** — embedded from `git rev-parse --short HEAD`. Build inside a non-git checkout and you get `unknown` instead. Don't.

For a fully-reproducible release pipeline, pin every container by digest in CI rather than tag. The Makefile is intentionally not opinionated about your pinning policy — override `GO_IMAGE` and `NFPM_IMAGE` from the environment.

---

## Troubleshooting

**`buildx` not available** — install the `docker-buildx` plugin (`apt install docker-buildx-plugin` on Debian/Ubuntu) or run on a Docker Desktop install where buildx ships in-box.

**Multi-arch image won't load locally** — that's expected. `buildx build --push` cannot load a multi-arch manifest; pull from the registry, or build single-arch with `make image-*` instead.

**Agent build fails in the golang container with permissions errors** — the script uses host UID/GID inside the container; an SELinux-confined or rootless Docker setup may need `--security-opt label=disable` or a `:Z` mount flag added to `build-deb.sh`. File an issue with the exact message.

**UI build fails with "mock gate"** — `npm run build:prod` refuses to ship mock-mode bundles. Make sure `VITE_USE_MOCK` and `VITE_MOCK_AUTH` are unset (or `0`) when building for release.

**Registry push 401/403** — `docker login` first. The Makefile is silent about credentials; that's by design.

---

## Where to go next

- The Makefile itself, which is the source of truth for every target: [`../Makefile`](../Makefile). Run `make help` for the cheat sheet.
- Agent packaging script with all its flags: [`../modules/agent/packaging/build-deb.sh`](../modules/agent/packaging/build-deb.sh).
- Backend per-module Makefile (migrations, sqlc, proto, OpenAPI drift): [`../modules/backend/Makefile`](../modules/backend/Makefile).
- Validation harness build/run targets: [`../Makefile`](../Makefile) (the `validation-*` family).

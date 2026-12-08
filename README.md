<p align="center">
  <img src="images/monstrobook.png" alt="Monstrobook mascot" width="220">
</p>

# Monstrobook

A fast, standalone Go server implementing the **Audiobookshelf v2.38.0** server
protocol and SQLite schema. It serves the official upstream v2.38.0 web UI
(pulled directly from `ghcr.io/advplyr/audiobookshelf:2.38.0` in Docker, with
an experimental `:v3` React UI image workflow) and supports official iOS,
Android, and third-party mobile apps as a drop-in replacement with bidirectional
SQLite rollback compatibility.

## History & Design Principles

<p align="center">
  <img src="images/slop_ahead.png" alt="Slop Ahead" width="140">
</p>

Monstrobook is a heavily AI-assisted engineering project started in late October
2026 to fix repeated OOM kills on a self-hosted Node.js Audiobookshelf pod
(which spiked past 2.1 GiB of working set during routine operation). After an
initial `map[string]any`-heavy port and a detour through a 532k-LOC static test
harness, the project went through a 4-wave greenfield rewrite and replaced the
static harness with a live **Twin-Server Differential Oracle** that runs pinned
upstream TypeScript and Go side by side and drove 768 divergences down to 0. For
the full story, see [archive/JOURNEY.md](archive/JOURNEY.md).

The architecture follows five core principles (see
[ARCHITECTURE.md](ARCHITECTURE.md)):

1. **Two fixed contracts — everything else is idiomatic Go.** The SQLite
   database (`/config` + `/metadata`) and the real-client wire protocol (HTTP
   routes, JSON types, auth flows, Socket.IO events) stay strictly compatible
   with upstream Audiobookshelf so you can switch back and forth at any time.
   Internal JS quirks (Express error HTML, `Number()` coercion, Sequelize
   internals) are not emulated.
2. **Prove parity against the real upstream server.** Every CI run boots pinned
   upstream TypeScript `v2.38.0` alongside Go and diffs HTTP responses, all 26
   SQLite tables + `typeof()` storage classes, 3-audience Socket.IO broadcasts,
   filesystem/`metadata.json`, outbound stubs, and bidirectional TS↔Go rollback.
3. **Typed, simple, compiler-enforced Go.** Typed structs over `map[string]any`,
   explicit `db.Tx` context-carried transactions, `log/slog` logging, and a
   strict acyclic package DAG (`internal/*`) enforced by the Go compiler rather
   than lint ratchets.
4. **Zero-CGO, minimal runtime footprint.** `CGO_ENABLED=0` static binaries with
   pure-Go SQLite (WAL + read/write pools + additive non-breaking indexes that
   checkpoint cleanly on shutdown) and seek-based pure-Go audio probing,
   lossless cover extraction, and JPEG/PNG resizing — keeping `ffmpeg`/`ffprobe`
   only for transcoding, M4B encoding, and exotic-format fallback.
5. **Security and resource bounds by default.** Request body limits, SSRF
   protection, secret redaction, strict per-user/per-library authorization and
   Socket.IO event scoping, and bounded idle/session/download lifecycles.

## Quick Start

### Docker

Run with Docker Compose using [docker-compose.yml](docker-compose.yml):

```sh
docker compose up -d
```

Or build the multi-stage image locally (uses
`ghcr.io/advplyr/audiobookshelf:2.38.0` for `/app/client/dist` — no Node build
required):

```sh
docker build -t monstrobook .
docker run -d \
  -p 13378:80 \
  -v ./config:/config \
  -v ./metadata:/metadata \
  -v ./audiobooks:/audiobooks \
  -v ./podcasts:/podcasts \
  -e TZ=UTC \
  monstrobook
```

Existing Audiobookshelf v2.37.2 / v2.38.0 `/config` and `/metadata` volumes work
unchanged, and can be reopened by the upstream TypeScript server at any time.

### Local Build & Test

With Nix (recommended — provides Go, Node 22, WebP-enabled `ffmpeg`/`ffprobe`,
and `golangci-lint` without needing `mise` or custom FFmpeg builds):

```sh
nix develop        # or: make nix-shell (direnv: cp .envrc.example .envrc && direnv allow)
make build         # builds ./monstrobook from ./cmd/monstrobook
make test          # runs go test ./... -count=1
```

Or run single targets inside Nix from outside the shell (`make nix-test`,
`make nix-verify`).

Without Nix, building and testing requires Go 1.27+ (matching [go.mod](go.mod)),
Node 22 (for the differential oracle), and `ffmpeg`/`ffprobe` with WebP support
(see [TESTING.md](TESTING.md)).

### Twin-Server Differential Oracle & OpenAPI

Verification compares Monstrobook live against pinned TypeScript Audiobookshelf
v2.37.2 across HTTP, all 26 SQLite tables, 3-audience Socket.IO,
filesystem/`metadata.json`, outbound stubs, and bidirectional TS↔Go rollback:

```sh
make upstream    # fetch pinned TS v2.37.2 into .oracle-upstream/ (gitignored)
make verify      # run the Twin-Server Differential Oracle (alias: make check / make oracle)
make nix-verify  # run make verify inside nix develop
make openapi     # run the oracle and emit docs/openapi.json
```

## Large-Library Performance & Resource Benchmarks

Measured side by side in identical `linux/arm64` containers (**4 CPUs / 2 GB RAM** each, Apple Silicon host) against fresh copies of the same **8,000-book (~162.5 MB)** stock Audiobookshelf v2.37.2 SQLite database (`1,230` authors, `662` series, `2,000` progress records, `3,000` listening sessions). All requests are live end-to-end HTTP calls with cache-busting query parameters so Express's `ApiCacheManager` cannot mask database latency; numbers are medians across repeated runs after warm-up.

### Endpoint Latency (median ms)

| Action | Upstream TS (`v2.38.0`) | `audiobookshelf-plus` | **Monstrobook (Go)** | vs. Upstream | vs. Plus |
|---|---:|---:|---:|---:|---:|
| **User Yearly Listening Stats** | 170.7 ms | 169.2 ms | **30.5 ms** | **5.6×** | **5.5×** |
| **Authors (Sort by Name)** | 50.6 ms | 6.6 ms | **2.4 ms** | **20.8×** | **2.7×** |
| **Series (Sort by # Books)** | 158.4 ms | 110.0 ms | **42.5 ms** | **3.7×** | **2.6×** |
| **Series (Sort by Name)** | 151.9 ms | 100.0 ms | **41.9 ms** | **3.6×** | **2.4×** |
| **Library Grid (Offset 5,000)** | 24.9 ms | 21.1 ms | **9.1 ms** | **2.7×** | **2.3×** |
| **Series (Sort Last Book Added)** | 160.8 ms | 92.0 ms | **41.6 ms** | **3.9×** | **2.2×** |
| **Authors (Sort by # Books)** | 204.7 ms | 7.3 ms | **4.1 ms** | **49.7×** | **1.8×** |
| **Full Home Page (`/personalized`)** | 139.8 ms | 69.4 ms | **51.0 ms** | **2.7×** | **1.4×** |
| **Narrators Page** | 130.6 ms | 19.4 ms | **16.9 ms** | **7.7×** | **1.2×** |
| **Concurrent (15 Writes + 3 Reads)** | 163.2 ms | 129.7 ms | **116.2 ms** | **1.4×** | **1.1×** |
| **Live Library Search** | 116.0 ms | 84.3 ms | **76.1 ms** | **1.5×** | **1.1×** |
| **Library Grid (Sort by Duration)** | 41.4 ms | 25.4 ms | 27.1 ms | **1.5×** | 0.94× |
| **Library Stats Page** | 180.6 ms | 157.9 ms | 173.6 ms | **1.04×** | 0.91× |
| **Library Grid (Collapse Series)** | 974.8 ms | 43.5 ms | 58.7 ms | **16.6×** | 0.74× |
| **Filter Menu Data (Cold Load)** | 389.6 ms | 67.8 ms | 108.6 ms | **3.6×** | 0.62× |
| **Library Grid (Filter by Genre)** | 44.8 ms | 31.2 ms | 60.1 ms | 0.75× | 0.52× |

### Container Resource Usage (cgroup v2, same 8,000-book workload)

| Metric | Upstream TS (`v2.38.0`) | `audiobookshelf-plus` | **Monstrobook (Go)** |
|---|---:|---:|---:|
| **Steady-State RAM (`memory.current`, post-workload)** | 613.6 MB | 490.8 MB | **78.1 MB** *(6.3× less than Plus, 7.9× less than Upstream)* |
| **Peak RAM (`memory.peak`, incl. page cache)** | 668.5 MB | 501.5 MB | **400.0 MB** |
| **Idle RAM (post-startup, incl. page cache)** | 280.0 MB | 415.3 MB | **322.4 MB** |
| **Workload CPU Time (`cpu.stat`)** | 19,433 ms | 7,569 ms | **6,610 ms** *(2.9× less than Upstream)* |
| **Total CPU Time (incl. startup)** | 20,406 ms | 8,583 ms | **6,919 ms** *(2.95× less than Upstream)* |
| **Config Disk (`/config`, DB + indexes)** | 162.6 MB | 166.5 MB | **166.8 MB** |
| **Container Image (`linux/arm64`)** | 128.0 MB | 131.5 MB | **12.1 MB** *(server-only; ~80 MB full image w/ ffmpeg + UI)* |

### Library Scanning (Native Go vs. `ffprobe` / `ffmpeg`, SMB over Wi-Fi)

Measured on 12 real audiobook author folders (`16` books, `50` M4B/MP3 tracks, `777` chapters, ~300 hours of audio) over an SMB/Wi-Fi mount:

| Operation | `ffprobe` / `ffmpeg` | **Native Go** | Speedup | Parity |
|---|---:|---:|---:|---|
| **Full Library Scan** | 9.61 s | **0.64 s** | **14.9× faster** | 16/16 books, 50/50 tracks, 777/777 chapters, 0.00 s duration diff |
| **Cover Resize (`16` covers, `width=400`, JPEG)** | 1.38 s | **1.10 s** | **1.26× faster** | Zero `ffmpeg` spawns |

> **Native media handling:** Monstrobook uses seek-based pure-Go parsers for MP4/M4B/M4A, MP3, FLAC, and Ogg (Opus & Vorbis) audio probing and embedded cover extraction, plus a pure-Go JPEG/PNG image resizer — avoiding `ffprobe`/`ffmpeg` process spawns while falling back to `ffprobe`/`ffmpeg` automatically for unsupported/exotic formats or WebP encoding. Set `MONSTRO_FORCE_FFMPEG=1` to force external `ffprobe`/`ffmpeg` for A/B testing.

> **SQLite tuning & rollback note:** Monstrobook enables `WAL` mode with a 4-connection read pool + 1-connection write pool and creates 25 non-breaking `idx_monstro_*` indexes on startup. On clean shutdown it checkpoints (`wal_checkpoint(TRUNCATE)`) and restores `DELETE` journal mode so upstream v2.37.2/v2.38.0 can reopen `/config/absdatabase.sqlite` directly. Set `SQLITE_JOURNAL_MODE=DELETE` if `/config` resides on an NFSv3 share without WAL locking.

## Repository Layout

- `cmd/monstrobook/` — server entrypoint, flags, logging, database startup, and
  shutdown
- `internal/` — domain packages (`auth`, `browse`, `db`, `item`, `library`,
  `playback`, `podcast`, `realtime`, `scan`, `server`, etc.)
- `testmachine/oracle/` — Twin-Server Differential Oracle, declarative flows
  (`flows/*.json`), route/socket manifests, and `cmd/abs-record` mobile capture
  proxy
- `docs/` — behaviour changes ([docs/CHANGES.md](docs/CHANGES.md)), release
  checklist ([docs/RELEASE_CHECKLIST.md](docs/RELEASE_CHECKLIST.md)),
  performance test plan ([docs/PERF_TEST_PLAN.md](docs/PERF_TEST_PLAN.md)),
  production resource telemetry
  ([docs/resource-comparison-2026-11-21.md](docs/resource-comparison-2026-11-21.md)),
  domain surveys (`docs/survey/`), and generated OpenAPI spec
  (`docs/openapi.json` via `make openapi`)
- `archive/` — historical pre-rewrite notes, reports, and task logs

## Documentation

- [ARCHITECTURE.md](ARCHITECTURE.md) — contracts, design rules, package import
  order, foundation APIs, and request pipeline
- [TESTING.md](TESTING.md) — local acceptance environment and WebP FFmpeg setup
- [ROADMAP.md](ROADMAP.md) — completed rewrite waves, oracle cutover, and active
  parity work
- [handover.md](handover.md) — current oracle scorecard and open follow-ups
- [docs/CHANGES.md](docs/CHANGES.md) — deliberate behaviour differences from the
  pre-rewrite Go build
- [docs/openapi.json](docs/openapi.json) — OpenAPI specification (generated via
  `make openapi`)

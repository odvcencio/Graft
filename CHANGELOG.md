# Changelog

## v0.12.0

### Layer 1

- HTTP and local remotes sync `.gtqv` vector sidecars with
  `CapabilityGTQVSidecars` negotiation.
- `graft merge --explain` shows how Graft resolved a structural merge.
- Upgrade Canopy to v0.19.0.
- Expand CI to five Linux, macOS, and Windows targets and add enterprise
  release and vulnerability checks.

### Layer 2

- The autonomous speculative integration queue batches compatible agent
  drafts. Use `graft_coordd_integration_queue` to inspect or run the queue.
- Cross-repository 3D lease checks cover `signature_edit` changes and their
  callers.
- `graft mcp serve --relay-url` relays Orchard coordination feed and
  integration updates over SSE. Set `--relay-token-env` for authenticated
  streams.

## v0.11.1

Patch release fixing `windows/amd64` cross-compilation and adding Layer 1 hybrid
RRF search, persistent embedding caching, and PPR + TurboQuant context packing.

### Fixes

- **Windows Cross-Compilation**: Split `syscall.O_NOFOLLOW` into OS-specific
  helpers (`pkg/coordd/nofollow_unix.go`, `pkg/coordd/nofollow_windows.go`) so
  `GOOS=windows GOARCH=amd64 CGO_ENABLED=0` builds cleanly alongside Linux and
  macOS targets.

### Layer 1: Next-Gen Chunk-Native VCS

- **Hybrid BM25 + TurboQuant RRF Search**: Added `tqindex.Index.HybridSearch`
  combining TurboQuant semantic search with BM25 lexical scoring via
  deterministic Reciprocal Rank Fusion (`RRF`) and exact-identifier boosting,
  wired into `graft grep --semantic --hybrid` and MCP
  `graft_ci_semantic_search`.
- **Content-Addressed Embedding Cache & Batch Reindex**: Added
  `pkg/tqindex/cache.go` (`EmbeddingCache` + `UpsertChunkBatch`) and wired
  `--batch-size`, `--concurrency`, and cache hit/miss reporting into
  `graft vectors index`.
- **PPR + TurboQuant Token-Budgeted Context Packing**: Added deterministic
  Personalized PageRank + TurboQuant hybrid context packing
  (`pkg/codegraph/ppr.go`) wired into `graft context --budget --query --semantic`
  (`--budget 0` preserves legacy output; strict Layer 1 zero-coord boundary).

## v0.11.0

`v0.11.0` establishes Graft's two-layer architecture—separating a pure,
zero-coordination chunk-native VCS (**Layer 1**) from multi-agent coordination
and governed execution (**Layer 2**), enforced by CI import-boundary tests.

### Layer 1: Next-Gen Chunk-Native VCS

Pure structural version control with zero coupling to coordination packages.

- **Extraction, Hashing, and Sub-Chunking**: Upgraded to `gotreesitter` RC3
  (`4.90×` faster / `5.04×` lower memory parallel entity extraction). Added
  `SignatureHash`, language-aware `SkeletonHash`, threshold sub-declaration
  chunking (`>120` lines or `>4 KiB`), and cross-granularity normalization.
- **Repository Format v2 & Deduplicated Chunk Store**: Introduced Repository
  Format v2 with the `GCBI` `chunk_blobs.idx` deduplicated chunk store,
  `graft migrate` for seamless v1-to-v2 upgrades, persisted-chunk execution
  paths for merge/blame/log/cherry-pick, and automatic v2 fetch dedup
  registration.
- **Binary Staging Index & Pack Delta Compression**: Added the `GIDX v2`
  binary staging index (`2.09×` faster `graft status`, `-44.3%` allocations)
  and 8-byte copy+insert pack delta compression.
- **206-Language CodeGraph & Workspace Federation**: Extracted the
  206-language `pkg/codegraph` engine with multi-repo federated `CodeGraph`
  and semantic workspace queries (`graft workspace search`,
  `graft workspace impact`), backed by a CI-enforced zero-import Layer 1 /
  Layer 2 boundary.
- **TurboQuant Semantic Index & Search**: Integrated TurboQuant `v0.3.0`
  (`pkg/tqindex`) with the `GTQV v1` binary vector index (`~33 µs` AVX2
  `FastScan` / `~100 µs` Matryoshka over 1,000 × 384d chunks), 2-bit
  Delta-TQ lineage residuals, a Tier-0 offline structural embedder plus a
  Tier-1 HTTP embeddings client, `.gtqv` pack sidecar search and GC scoping,
  `graft grep --semantic`, `graft log --semantic-drift`,
  `graft vectors stats|index|verify`, and pure Layer 1 MCP tools
  (`graft_ci_semantic_search`, `graft_ci_semantic_drift`).
- **Whole-Tree Structural Merge & Rename Continuity**: Wired whole-tree
  `Repo.MergeTrees` into `graft merge` to resolve cross-file move+edit chunks,
  emit non-blocking `semantic-duplicate-candidate` advisories, and track
  cross-commit renames with Tier-3 TurboQuant continuity.
- **Zero-Worktree Virtual Slices & Next-Gen Diagnostics**: Added
  zero-worktree virtual chunk slices (`pkg/repo/slice.go`,
  `graft_slice_checkout`, `graft_slice_patch`) and expanded `graft doctor`
  diagnostics for Format v2, `GCBI`, `GIDX v2`, and `GTQV` sidecar health.

### Layer 2: Agent Coordination & Collaboration Through VCS

Built on top of Layer 1 structural objects, code graphs, and vector lineage.

- **Sharded Feeds & Batch CAS Sync**: Replaced single-ref contention with
  per-agent sharded coordination feeds (`refs/coord/feeds/<agent-id>`),
  `ObservedTips` vector clocks, epoch checkpoints, and incremental
  fast-forward batch CAS coord push.
- **3D Orthogonal Leases & Semantic Collision Radar**: Added 3D orthogonal
  lease scopes (`body_edit`, `signature_edit`, `editing`, `watching`) with
  `ValidateBodyEditInvariance`, 1-hop caller impact checks, ~148B `IntentTQ`
  semantic collision radar, and Arbiter policy enforcement wired into
  `graft coord claim` and `graft_coord_claim`.
- **Graph+TQ Codebase Decomposition**: Added weighted 3-channel Graph+TQ
  codebase decomposition (`graft coord decompose --create-plan`) with
  transactional contract-first plan materialization and automatic rollback on
  failure.
- **Speculative Merge Matrix, Overlay Sandboxes & Live MCP**: Added continuous
  pairwise `SpeculativeMergeMatrix` tracking in `coordd`, fail-closed
  `host-bwrap` ephemeral scoped overlay sandboxes with
  `os.OpenRoot`/`O_NOFOLLOW` draft syncing (`graft_spawn`), and live MCP
  speculative-collision and feed push notifications (`graft mcp serve --watch`,
  `graft_coord_subscribe`, `graft_coordd_speculative_status`,
  `graft_coordd_sync_overlay_draft`).
- **Federated Cross-Repo Impact Analysis**: Upgraded multi-language
  cross-repo `AnalyzeImpact` to run directly on federated `CodeGraph`.

### Requires

- Go 1.25+
- gotreesitter v1.0.0-rc.2+ (RC3 snapshot)
- m31labs.dev/turboquant v0.3.0+
- m31labs.dev/arbiter v1.9.0+
- m31labs.dev/canopy v0.18.0+

## v0.10.0

### Release Readiness

Graft now has first-class release tooling and CI gates for producing auditable
artifacts.

- `graft release` can generate and verify SHA-256 manifests, SPDX JSON SBOMs,
  provenance statements, artifact signatures, and changelog preflight checks.
- Tag releases build Linux, macOS, and Windows binaries with embedded version,
  commit, and build-time metadata.
- Release workflows run the full test suite, race detector, tier-1 parser fuzz
  smoke test, remote protocol conformance checks, and `go vet`.
- Performance workflows and scripts generate benchmark artifacts, fixture data,
  and machine-readable timing summaries.

### Diagnostics and Automation Contracts

- Added `graft doctor` with repository diagnostics, global install preflight,
  redacted support bundles, repair guidance, and JSON output.
- Added stable CLI exit-code classes for usage, conflict, verification, auth,
  network, and repository-repair failures.
- Added `schemaVersion` to command JSON outputs and expanded JSON coverage
  across version, status, config, auth, remote, reflog, release, doctor, and
  coordination commands.
- Added `graft protocol --json` as the machine-readable contract for Orchard
  and third-party remote implementations.
- Added `graft completion`, `graft man`, and `graft workflows` helpers for
  shell integration, man-page generation, and common workflow recovery guides.

### Repository Hardening

- Added `.graft/config` repository format metadata, legacy migration support,
  object-hash policy checks, and diagnostics for unsupported future formats.
- Added repository-level locking, transaction records, atomic writes, stale
  lock repair, and interrupted-operation repair commands.
- Hardened repository path handling against absolute paths, parent traversal,
  case-folding collisions, symlink traversal, and non-portable path elements.
- Improved verify/doctor coverage for refs, indexes, reflogs, transactions,
  locks, git shadow state, and coordination feed roots.
- Added signed tag and commit verification paths plus release artifact signing
  metadata.

### Remote, Auth, and Protocol

- Added resumable-pack capability metadata, protocol contract tests, response
  size limits, pagination guards, and native client conformance smoke tests.
- Hardened remote URL handling by rejecting insecure non-local HTTP and
  `git://` remotes unless explicitly allowed.
- Expanded auth with host/profile precedence, SSH login and bootstrap flows,
  token-safe diagnostics, and credential redaction.
- Added push signature requirements and allowed-signers verification support.

### Coordination and Governed Execution

- Added coord session recovery, stale-agent cleanup, richer coord JSON output,
  coordination analysis helpers, and stricter mutation contracts.
- Added coordd execution traces, spawn trace export, phase grouping,
  heartbeat collapse, and redacted support-safe trace views.
- Added sandbox backend health checks for container, bubblewrap, and direct
  host execution, including selected/effective runtime profile diagnostics.
- Added check-only governed execution, post-action effects, and improved policy
  bundle/runtime reporting.

### Core CLI and Engine Improvements

- Added `graft archive`, expanded grep, remote, reflog, status, workon,
  workspace, merge, repair, verify, tag, and config behavior with focused
  regression tests.
- Added parser-pool extraction and tier-1 fuzz seeds for entity reconstruction.
- Improved merge confidence reporting, object serialization validation, git
  shadow commit mapping, checkout/fetch/reset/rebase/stash robustness, and
  module lock/config handling.

### Requires

- Go 1.25+
- gotreesitter v0.22.5+
- m31labs.dev/arbiter v1.9.0+

## v0.7.0

### Full Git Interop

Graft is now a drop-in companion to git. Every graft repo is also a git repo by default. `gh`, GitHub Actions, GitLab CI, and collaborators work without knowing graft exists.

**Dual-track init** — `graft init` creates both `.graft/` and `.git/`. Existing git repos get a bridge as before. Use `--no-git` to opt out.

**Full git shadow** — Every graft operation that mutates refs, staging, or the working tree shadows the equivalent git operation immediately. Branch, tag, checkout, stash, merge, rebase, reset — all mirrored. Git is the safety net; graft is authoritative.

**Shadow failure policy** — If a git shadow operation fails, graft warns but doesn't block. Failures are logged to `.graft/shadow-failures.log`. `graft status` shows a desync indicator. `graft repair resync-git` force-syncs git to match graft.

### Analysis Sidecar

The `.gts/` directory (owned by gts-suite) is automatically committed in graft trees without being staged. Fresh clones and branch switches restore it from the committed tree. CI and collaborators get analysis artifacts for free.

**Pre-commit-analysis hook** — New hook point runs before tree build during commit. gts-suite can register a hook to refresh `.gts/` incrementally. Failures are non-blocking.

**Sidecar injection** — `BuildTree` walks `.gts/` at commit time and injects its contents into the tree. Checkout restores sidecars from the target branch's tree. Stale sidecars are cleaned on switch.

### OOM Protection for `graft add`

- **File size limit** — Files above 100MB are rejected (configurable via `GRAFT_MAX_FILE_SIZE_MB`). Stat before read prevents unbounded allocation.
- **Binary detection** — Null-byte check in first 8KB. Binary files get blobs but skip entity extraction entirely.
- **Entity extraction cap** — Files above 10MB skip tree-sitter parsing to prevent runaway AST allocation.
- **No content retention** — Phase 1 content is released immediately; Phase 2 re-reads from blob store.

### Coordd: Governed Execution

Multi-agent coordination daemon with policy-driven execution.

- **Spawn lifecycle** — Lease-based and detached launch modes with heartbeat, finish, and wait commands.
- **Policy runtime** — File-based policy loading with caching, hot-reload, and governance tracing.
- **Bubblewrap sandboxing** — Container invocation support with environment and path rewriting.
- **Execution tracing** — Unified spawn/exec audit logging with phase grouping.
- **Post-action effects** — Policy rules that trigger after command execution.

### Coordination Features

- **Shared notes** — `graft coord note` for scratch, handoff, status, and decision notes across agents.
- **Activity feed** — Feed events for agent and claim lifecycle, with publishing and tracking.
- **Plans** — Multi-step coordination plans stored in `refs/coord/plans/`.
- **Process governance** — Centralized `RunExternalProcess` with guard and executor support across all git/hook/rebase operations.

### Other

- `graft status -s` — Short format output matching git's porcelain style.
- `graft check-ignore` — Improved git interop for ignore rule explanation.
- Arbiter API migrated from `CompileResult` to `Program` type.

### New Environment Variables

- `GRAFT_MAX_FILE_SIZE_MB` — Maximum file size for `graft add` (default: 100)
- `GRAFT_COORD_AGENT_ID` — Override agent identity from environment

### Requires

- gotreesitter v0.7.0+
- arbiter v0.0.0 (local)

## v0.6.0

Coordination daemon foundation, activity feed design, and governed process execution. See commit history for details.

## v0.5.0

### Hooks Engine

Declarative hooks system that replaces git's hidden `.git/hooks/` scripts with committed, configurable, entity-aware hooks.

**`hooks.toml`** — Committed with the repo. Repo hooks are mandatory and cannot be disabled by users. User hooks in `~/.graftconfig` extend repo hooks.

```toml
[pre-commit.lint]
run = "golangci-lint run --new-from-rev HEAD"
on-fail = "abort"

[post-push.mirror]
type = "mirror"
remote = "github"
```

**Structured JSON payloads** — Hooks receive rich context on stdin: staged files, entity diffs, commit hashes, ref updates. A pre-commit hook can see exactly which functions changed signatures.

**Hook points:** pre-commit, post-commit, pre-push, post-push. Pre-hooks can abort the operation. Post-hooks run all handlers even if one fails.

**Built-in types:**
- `mirror` — Push to a git remote after graft push. Makes graft the source of truth with GitHub as a read-only mirror.

**Timeout support** — Set `timeout = "120s"` per hook. Hooks without a timeout run until completion.

### Requires

- gotreesitter v0.7.0+

## v0.4.0

### Memory-Safe Entity Extraction

Entity extraction during `graft add` has been completely reworked for reliability. Large repositories that previously caused out-of-memory crashes now complete safely.

**Two-phase add pipeline** — Blob staging (parallel, I/O-bound) runs separately from entity extraction (bounded concurrency). File contents are released between phases to minimize memory pressure.

**Data format denylist** — Pure data files (JSON, YAML, TOML, INI, CSV) above 256KB are automatically skipped for entity extraction. Small config files like `package.json` still get entities. All code files are always extracted regardless of size.

**Parser pool reuse** — Entity extraction now uses `ParseFilePooled` with per-language parser pools, eliminating repeated parser allocation overhead during bulk operations.

**New CLI flags:**
- `--skip-entities` — Skip all entity extraction (fast bulk import)
- `--force-entities` — Force extraction on data format files above threshold

**New environment variables:**
- `GRAFT_ENTITY_WORKERS` — Max concurrent entity extraction workers (default: 2)
- `GRAFT_ENTITY_MEMORY_MB` — Source-bytes semaphore budget in MB (default: 64)

### Git Bridge Fix

`graft init` in a git repository no longer runs entity extraction during the initial import. This was loading WASM grammars for every git-tracked file and discarding the results, causing multi-GB memory usage and minutes-long init times. Init now completes in under 2 seconds.

### Requires

- gotreesitter v0.7.0+

## v0.3.0

Initial public release with structural merge, entity-aware diff, coordination protocol, and git bridge.

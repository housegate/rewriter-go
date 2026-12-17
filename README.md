# rewriter-go

Native **Go** implementation of the ClickHouse SQL `Rewriter` interface — an in-process
(no gRPC hop) alternative to the C++ [`rewriter-grpc`](../rewriter-grpc) service, built on
[tobilg/polyglot](https://github.com/tobilg/polyglot) (Rust SQL transpiler, ClickHouse
dialect) via its PureGo SDK (`CGO_ENABLED=0`).

Target: **full behavioral parity** with `rewriter-grpc` across `Rewrite` +
`RewriteErrorMessage`, validated by a differential oracle harness that runs both engines and
diffs their responses.

## Status

**Phase 0 complete** (engine + harness + fidelity spike). Verdict: **GO** for full parity
via a **dual-dialect + raw-SQL** architecture — see the
fidelity report (internal design doc `2026-06-03-phase0-fidelity`). Phases 1–5
(the statement handlers) land on `feat/*` branches via PR.

**Phase 1 complete** (SELECT handler, branch `feat/phase-1-select`). Implemented:

- Table resolution — static 3-map (`table_map`, `remote_table_map`, `table_with_database_map`) + dynamic (logical→physical, `buildDynamicTableName`, known-physical passthrough), including `remote()` wrapping for remote upstreams.
- Option pipeline — `LimitRewrite` (force + replace), `OffsetRewrite`, `SettingsRewrite`.
- CTE injection (`CommonTableExprRewrite`) — parse-and-inject bodies before the table walk, failing aliases recorded and sorted.
- GLOBAL cross-shard pass (`ForceGlobalForRemoteAsymmetry`) to handle mixed local/remote JOIN patterns.
- Full response population (`table_rewrites`, `original_accessed_tables`, `failed_cte_aliases`, `sql_after_rewrite`).
- Validated by `internal/harness` golden tests (10 cases covering dynamic rename, static maps, remote, CTE injection, limit, JOIN, passthrough) and, when `REWRITER_ORACLE_ADDR` is set, an env-gated differential against the live C++ oracle.

Known limitation: a GLOBAL JOIN whose left operand is a `remote()` function cannot be synthesised through polyglot's generator — such cases are left un-GLOBAL and allow-listed in the harness corpora.

**Storage-integrity read surface (Spec G) complete.** Versioned v1 requests can map
logical tables to safe/unsafe physical tables. SELECT uses a derived table in SAFE or
UNSAFE_LATEST mode while hiding the reserved row-id column; EXISTS maps to the safe
table; DESCRIBE emits a metadata-shaped `system.columns` query. Non-lane writes and
DDL reject fail-closed (INSERT intentionally keeps the existing signed-ingress path),
and every accepted SI request positively acknowledges its contract version (v1 or
v2) in the response. Contract v2 (dynamic table set) differs from v1 in three ways:
it activates the SI surface by version, even with an empty table map; it protects
every database in `reserved_databases` exactly like a database named by a
safe/unsafe table (v1 ignores that field); and it accepts a plain
`DROP TABLE [IF EXISTS] name[, name...] [SYNC]` of logical SI tables by dropping
only their ordinary physical tables.
An SI logical key is usable only when its database is present in the account-filtered
`database_map` (including INSERT); `known_physical_databases` does not grant that access.
Every database that hosts a configured safe/unsafe table is a protocol-owned namespace:
direct table nodes, table functions, USE/SHOW, database DDL, and database-scope DCL all
reject with SI-classified metadata. V1 validation rejects malformed logical/physical
table keys and unknown read modes before acknowledging the contract.

### Table-reference policy

A dynamic rewrite request also enforces the table-reference hardening policy (spec 2026-09-26 §5, internal design doc `2026-09-26-table-reference-hardening-design`) before any statement handler runs: no query parameter may occupy a database or table position, no protected database (any `database_map` value, any `protected_databases` entry, and, while the storage-integrity surface is active, every storage-integrity physical or reserved database) may be named directly by caller SQL, every table-function/table-engine/table-setting carrier is checked against an explicit allowlist, and every joinGet/dictGet/hasColumnInTable-family string lookup is either resolved through the same logical→physical policy an ordinary table reference gets or refused. A statement class this repo does not model at all (an opaque command whose text the tokenizer cannot even lex, or a source-role position no handler classifies) rejects rather than passing SQL through unexamined. This policy adds exactly five rejection message families, one per message constant: `engine.IdentifierParameterMessage` (a query parameter in a database or table position), `nameresolve.ProtectedDatabaseRejectMessage` (a protected database), the table-function / table-engine / table-setting allowlist messages in `internal/engine/allowlists.go` (`… is not accepted` / `… is not recognised`), the string-lookup message (`<fn> target "<arg>" does not resolve through the caller's databases`), and `engine.UnsupportedStatementMessage` (`statement is not supported`: an unmodelled statement class, a read in a position the rewriter does not rewrite, a setting value that is not a plain literal or identifier, or an internal error). With the storage-integrity surface active an unmodelled class is refused with the storage-integrity catch-all instead. See the table-reference section of `AGENTS.md` for the precedence.

## Layout

| Path | What |
|---|---|
| `rewriter.go` / `native.go` / `service.go` | Public `Rewriter` interface + `RewriteResult`; the per-connection `NativeRewriter`; the stateless `Service` (request/response shape mirroring the gRPC contract — the embedding entry point for hosts like housegate) |
| `internal/engine` | The polyglot seam — the ONLY package that imports the polyglot SDK (`Engine` interface, `NodeKind`/`CommandSQL`, fidelity metric) |
| `internal/corpus` | SQL corpus loader |
| `internal/harness` | Differential comparator + env-gated `rewriter-grpc` oracle client |
| `cmd/fidelity-spike` | Round-trip fidelity probe over a corpus |
| [`rewriter-proto`](https://github.com/housegate/rewriter-proto) | Versioned protobuf contract and generated Go types imported by this module |

### Protobuf package migration

Releases through `v0.3.0` exposed generated types at
`github.com/housegate/rewriter-go/gen/pb`. The shared-contract migration removes
that package; consumers upgrading to the first release containing this change
must switch imports to `github.com/housegate/rewriter-proto/gen/pb`. Treat that
upgrade as a breaking source migration.

## Build & test

polyglot is a git submodule at `third_party/polyglot-src` (pinned commit = single source of
truth for both the Go bindings, via the `replace` in `go.mod`, and the Rust FFI lib). Clone
with `--recurse-submodules`, or run `git submodule update --init` after a plain clone. The
FFI library itself is **not** vendored — build it once from the submodule (`cargo build`, a
few minutes):

```bash
make ffi      # builds third_party/lib/libpolyglot_sql_ffi.<ext> from the submodule
make test-ordinary # ordinary unit/FFI regressions; excludes snapshot qualification
```

Tests that need the engine skip themselves when `POLYGLOT_SQL_FFI_PATH` is unset, so
`SNAPSHOT_QUERY_ORDINARY=1 go test ./...` runs the pure-Go units (comparator, corpus,
fidelity-metric, contract tests). Ordinary public CI/release lanes retain their FFI
and fidelity checks; they do not qualify the snapshot contract. Final paired
qualification belongs to the private rewriter-grpc lane.

### Measured snapshot queries

`NewServiceWithSnapshotQueryProfiles(libPath, profilePath)` and
`NewNativeRewriterWithSnapshotQueryProfiles(libPath, profilePath, opts...)` each own
an independent engine and immutable, measured profile registry. Their
`AnalyzeSnapshotQuery` and `PrepareSnapshotQuery` methods use the closed snapshot
language. The ordinary constructors have no authorized snapshot profiles.

On Linux, `make test` requires `SNAPSHOT_OUT`, `SNAPSHOT_TOOL` (the external HouseGate
profile generator), and `SNAPSHOT_RECIPE` (actual artifact paths). It first runs the
ordinary regressions, then compiles three test executables, externally generates
the profile and resolved frozen corpus, and executes those exact unchanged files.
The recipe must identify the just-built root/engine/harness executables, matching
FFI, actual private rewriter service, and execution-profile artifacts. Missing
inputs fail the full target. The phases are also available as
`snapshot-measured-compile`, `snapshot-measured-generate`, and
`snapshot-measured-run` for external generation on a separate host.
The final paired run also requires `REWRITER_ORACLE_ADDR`, `SNAPSHOT_CLICKHOUSE`,
`SNAPSHOT_TZDATA_ARCHIVE`, `SNAPSHOT_DEADLINE_PROFILE`, `TZ=UTC`, `TZDIR`, and a fresh
`SNAPSHOT_RUN_LOG_DIR`. The private RC workflow supplies the measured service and
one-millisecond diagnostic profile, pinned Linux/AMD64 ClickHouse, complete selected
timezone archive/directory, and an isolated runtime with fallback timezone roots
masked. The harness verifies runtime bytes against Q, reads back all six settings
in each execution session, and independently executes each backend's returned
Prepare SQL. The separate 102-fixture matrix performs 228 SQL executions and 78
analyzer refusals without changing the frozen 636/130 corpus; 14 actual RPC checks
cover cancellation and deadlines. Raw responses, complete metadata/value/error
results and strict counts are written to the run directory. Missing inputs,
semantic skips, partial results and incomplete counts fail this gate. This finite
test runner does not qualify authenticated restore, canonical outputs, or production
output/restore/sort/spill limits; those remain the consuming roles' acceptance gates. Never rebuild
a test executable after generating its profile. Darwin `make test` runs only the
explicitly labeled ordinary lane; measured qualification requires Linux.

### Oracle differential (optional, local-only)

When `REWRITER_ORACLE_ADDR` points at a live `rewriter-grpc` gRPC server, the
`internal/harness` tests additionally diff every golden corpus field-by-field against it:

```bash
make ffi
POLYGLOT_SQL_FFI_PATH="$PWD/third_party/lib/libpolyglot_sql_ffi.$(uname | grep -qi darwin && echo dylib || echo so)" \
  SNAPSHOT_QUERY_ORDINARY=1 REWRITER_ORACLE_ADDR=localhost:50051 go test ./internal/harness -count=1
```

A small, documented allow-list of intentional divergences is carved out per-case in the
corpora (`allow_*_divergence` flags): the `IN(>50)` OR-batch preprocess we skip (§6f), admin
statements polyglot parses but ClickHouse's parser rejects (COPY / ATTACH GRANT →
`SyntaxError`), the `GRANT … TO ALL` marker backtick-quoting, and the static-`table_map`
db-qualifier (a C++-internal inconsistency, flagged for review).

## Design

See `2026-06-03-native-go-rewriter-design` (internal design doc)
for the full design: architecture, the polyglot engine seam (incl. the dual-dialect parse
strategy, §3.1), the parity risk register, the differential-harness validation strategy, and
the phased build plan. The phase implementation plans are internal design docs as well.

## License

Apache License 2.0. See [LICENSE](LICENSE).

The polyglot engine under `third_party/polyglot-src` is a git submodule of
[tobilg/polyglot](https://github.com/tobilg/polyglot) and stays under its own MIT license.

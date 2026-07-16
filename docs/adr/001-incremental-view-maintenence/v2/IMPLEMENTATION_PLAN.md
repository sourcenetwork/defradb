# Incremental View Maintenance Engine — Implementation Plan

**Status:** Proposed
**Date:** 2026-07-16
**Design:** [DESIGN.md](./DESIGN.md) — the design of record; all `§` references below

## Context

DefraDB's materialized views today are refreshed only by `RefreshViews`, which throws the cache away and re-runs the whole query. DESIGN.md specifies an engine that instead updates affected view rows automatically when source documents change, doing work proportional to the change: change capture at commit, one background worker per node, and a DBSP-style dataflow executor with traces and per-row assembly.

This plan turns that design into ordered implementation phases. Each phase is a mergeable unit: it compiles, passes `make lint`, leaves every existing suite green, and has its own acceptance criteria. Nothing in this plan redesigns anything — where the design gives a rule, the plan cites the section instead of restating it.

**Revision note (2026-07-16):** `VerifyViews` was dropped from the public API before implementation began — verification is the test harness's job, not an API (see the staging decisions below). DESIGN.md is amended accordingly (§1, §10, §12, §14, §15, §18, §19.10–12): no `VerifyViews` method, no verification result types, no `ErrViewsNotCaughtUp`.

## How the phases fit together

```
1 foundations      2 fold helpers     3 definition surface     4 capture (inactive)
 (dataflow, keys,   (query/semantics   (directive, classifier,  (txn capture state,
  codecs)            extraction)        direct-eval reads)       gate, dirty keys)
        └──────────────┴──────────────────┴──────────────────────┘
                                   5 engine mechanics (compiler, assembly, drain step)
                                   6 worker + lifecycle (first live views, root-only)
                                   7 public API + test-matrix flag
                                   8 relations
                                   9 groupBy + aggregates (full §13 surface)
                                  10 property test, crash/backend hardening, benchmarks
```

Three staging decisions keep this safe and simple:

- **The classifier controls what reaches the engine.** It lands in Phase 3 with the full §13 *rejection* set, but its *accepted* set starts at root-only shapes and widens in Phases 8 and 9. Partially built engine wiring is never reachable from a user definition.
- **Capture is built before it is enabled.** Phase 4 builds the whole write-path capture, but the production tracked set stays empty until the worker exists (Phase 6), so no dirty backlog can build up with no worker to drain it.
- **Verification is the harness's job — there is no verify API.** The same test suites run under every `DEFRA_VIEW_TYPE`, so their checked-in expected results — already validated by the cacheless and materialized runs — are the from-scratch oracle the incremental run must match after a flush. Where results aren't checked in (the property test), the harness compares the incremental view against a plain non-materialized shadow view created from the same definition. §14's "maintained rows equal a from-scratch run" invariant is enforced by these comparisons in test code.

## Design-vs-repo notes (verified against the code)

1. Keep `internal/db/view.go` (legacy manual path: `addView`, `refreshViews`, `buildViewCache`) and add `internal/db/views.go` for engine wiring, as §17 lists. Not a rename.
2. §17 says "seven key families"; §6's table has six prefixes (`/vd /vi /vt /vr /vw /vs`) — `/vw` holds two work kinds. Implement the §6 table; the count is a doc nit.
3. The planner's fold helpers (`internal/planner/aggregate.go` `reduceDocs`/`reduceItems`) are coupled to `internal/planner/mapper` (filters, order, limit). Only the type-specific fold logic moves to `internal/query/semantics` (§17 forbids views→planner imports); the mapper-driven plumbing stays in the planner and delegates. Assembly applies contribution filters itself via `internal/connor` (§10), so it never needs the mapper plumbing.
4. Datastore doc keys are already `/<collection>/<instanceType>/<docShortID>/<field>`, so collection scans already enumerate in document-short-ID order. The §10 fold-order standardization is mostly pinning that as an explicit contract, not changing scan machinery.
5. Engine key families live in the systemstore and must **not** implement `keys.CollectionedKey` — datastore Get/Set auto-takes collection read locks for keys exposing `GetCollectionShortID()`. The worker takes collection locks explicitly through `internal/db/lock`.
6. Test harness geography: the view-type switch (`DEFRA_VIEW_TYPE`) already exists in `tests/state/state.go`; directive injection is in `tests/action/add_view.go`; `SupportedViewTypes` is on `TestCase` in `tests/integration/test_case.go`. The recently added `tests/integration/view/aggregates/` and `view/group_by/` suites were written to be the oracle for this work.

Existing code reused throughout (no new equivalents): `internal/connor` + `mapper.RunFilter` (filters), `internal/encoding` (order-preserving value encoding), `internal/db/id` (collection uint32 / document uint64 short IDs), `internal/db/lock` (collection lock set), `event` bus (worker wake), `client/options` builder pattern, the `db.ctx`/WaitGroup background-goroutine pattern in `internal/db/db.go`, and the testo action framework.

---

## Phase 1 — Foundations: executor, key families, codecs

**Goal.** The generic dataflow executor and every persistent encoding exist as pure, fully unit-tested packages. No engine, no worker, no behavior change anywhere.

**Work.**
- `internal/dataflow` exactly per §5: `delta.go` (Sign, Entry, Delta; consolidation to at most one Add and one Remove per (Key, DocShortID)), `circuit.go` (Node, Circuit, topological `Step` with inbox seeding and edge broadcast), `nodes.go` (Transform, Arrange), `trace.go` (StateStore contract: snapshot reads overlaid with staged writes). Imports only stdlib + `internal/core`.
- `internal/keys/datastore_views.go`: the §6 key families, constructors and prefix/round-trip helpers following existing key conventions; suffixes and group keys use `internal/encoding`; no `CollectionedKey` (note 5).
- `internal/views/rows.go` (codec only): the row/outcome record — tagged union of row and evaluation error, one leading version byte, canonical CBOR with explicit type tags (§6) — and the dirty-entry value codec (§8 fields).

The §5 core (carried; comments trimmed, see §5 for full):

```go
type Sign int8
const ( Add Sign = 1; Remove Sign = -1 )

type Entry struct {
    Key        []byte   // index key: docID, foreign key value, or group key
    DocID      []byte   // logical identity, retained in trace values
    DocShortID uint64   // physical identity and trace-key suffix
    Row        core.Doc
    Sign       Sign
}
type Delta struct{ Entries []Entry }

type Node interface {
    Step(ctx context.Context, in Delta, st StateStore) (Delta, error)
}
type Circuit struct {
    Nodes  map[NodeID]Node
    Inputs map[SourceID][]NodeID
    Edges  map[NodeID][]NodeID
    Order  []NodeID
}
func (c *Circuit) Step(ctx context.Context, input map[SourceID]Delta, st StateStore) error

type StateStore interface {
    Get(t TraceID, key []byte, docShortID uint64) (Entry, bool, error)
    Scan(t TraceID, key []byte) Iterator
    Apply(t TraceID, e Entry) error
}

type Transform struct{ Fn func(Entry) (Entry, bool) } // filter+project fused
type Arrange struct{ Trace TraceID }                  // write delta into a trace, forward it
```

The §6 key families (carried):

| Key | Value |
|---|---|
| `/vd/<seq>/<ordinal>` | timestamp, captureGroupID, groupSize, collectionShortID, docShortID, docID |
| `/vi/<subjectShortID>/<id>` | reason, timestamp, phase, dependency cursor |
| `/vt/<viewShortID>/<epoch>/<traceID>/<key>/<docShortID>` | docID, encoded projected row |
| `/vr/<viewShortID>/<epoch>/<rowKey>` | row or evaluation-error record |
| `/vw/<viewShortID>/<epoch>/<kind>/<workID>` | scan cursor or queued row key |
| `/vs/<viewShortID>` | state record |

**Files.** `internal/dataflow/{delta,trace,circuit,nodes}.go`, `internal/keys/datastore_views.go`, `internal/views/rows.go` — all new, all with tests.

**Acceptance.**
- Unit tests: a hand-built circuit of the §7 example shape (two sources, branch to base trace + arrangement) steps correctly over an in-memory StateStore; delta consolidation; key encode/decode round-trips; encoded keys sort like their values, nil group-key values encode distinctly and sort stably (§19.1); codec round-trips for both the row and evaluation-error arms.
- `make lint`; no existing test changes.

## Phase 2 — Shared aggregate fold helpers (`internal/query/semantics`)

**Goal.** The type-specific aggregate fold logic lives in `internal/query/semantics/aggregate.go`, the planner's aggregate nodes call it, and document-derived fold order is pinned to document-short-ID enumeration (§10). A pure refactor, proven by green suites.

**Work.**
- Extract the fold/number/nil semantics from `internal/planner/{count,sum,average,min,max,aggregate}.go` into `internal/query/semantics` (count/sum/average/min/max folds, float32/float64/int handling, nil and empty-set results). Per note 3, the mapper-coupled filter/order/limit plumbing stays in the planner and delegates.
- Pin the ordering contract (§10, §19.3): document-derived folds enumerate in document-short-ID order on the planner path. Per note 4 this is mostly making the existing scan order an explicit contract and covering enumeration paths that don't come straight off a scan. The planner's move to checked exact integer arithmetic is explicitly out of scope (§19.8).

**Files.** `internal/query/semantics/aggregate.go` (new, with tests), `internal/planner/{aggregate,count,sum,average,min,max}.go`.

**Acceptance.**
- Differential unit tests per §19.8: float32/float64 rounding, nils, empty groups, filtered contributions, and an order-sensitive float fixture folded identically through the planner path and direct helper calls.
- All existing suites green — especially `tests/integration/view/aggregates/` and `view/group_by/`. Any deliberate observable order change is called out and justified on its own.
- `make lint`.

## Phase 3 — Definition surface: directive, `IsIncremental`, classifier, read fallback

**Goal.** `@materialized(if: true, incremental: true)` parses, validates, and persists a local `CollectionVersion.IsIncremental`; the classifier gates definitions with stable machine-readable reasons; and an incremental view answers reads by direct evaluation of its stored query (the §11 fallback row of the read table). Everything is correct end to end — just not incremental yet.

**Work.**
- Directive and flag: add `incremental` to the materialized directive (schema types + parsing in `internal/request/graphql/schema/`); §18 semantics — defaults false, repeated directives OR independently, `incremental=true` rejected on a non-view or when the final materialized value is false. `IsIncremental` on `client.CollectionVersion`, locally persisted, never synced; P2P receive initializes both flags false (§11, §19.10). `AddView` can set it at creation.
- Classifier (`internal/views/classify.go` + `errors.go`): the §13 rejection table with stable reason codes (order/limit/offset anywhere, relations in grouped views, contributor-relation contribution filters, aggregate-target windows, view-over-view, `_version`/`showDeleted`, Lens/`_similarity`, document-policy-protected sources). The accepted set starts at root-only shapes (field selection, aliases, `_docID`, filters over the root's own fields); relations, groupBy, and aggregates get a temporary "not yet supported" reason that Phases 8–9 lift. Hook at `addView` and at `PatchCollection` local enable; monotonic opt-in — true-to-false rejected (§11).
- Read dispatch: `IsIncremental` ⇒ the planner evaluates the stored query directly (skip `cachedViewFetcher` in `internal/planner/view.go`); `addView` skips the eager `buildViewCache` for incremental views; `RefreshViews` returns no-op success for them (§18).

**Files.** `internal/request/graphql/schema/` (directive), `client/collection_description.go`, `internal/views/{classify,errors}.go`, `internal/db/view.go`, `internal/planner/view.go`, collection patch/sync validation in `internal/db/`.

**Acceptance.**
- Integration tests: each §13 rejected shape errors at `AddView` with its reason code; accepted root-only shapes create; patch-enable of a synced view works; true-to-false is rejected; queries against an incremental view return correct data via direct evaluation; `RefreshViews` no-ops on it.
- Existing view suites green under both current `DEFRA_VIEW_TYPE` values. `make lint`.

## Phase 4 — Change capture (inactive until the worker exists)

**Goal.** Transactions remember written document identities and commit runs the §8 capture sequence: gate-mode selection, dirty entries staged immediately before the KV commit, tracked-set publication ordering, truncate invalidation markers. The production tracked set is empty until Phase 6, so capture is exercised only by tests — zero production behavior change, and no backlog can accumulate before something exists to drain it.

**Work.**
- `internal/db/capture.go` (new): an unexported, concurrency-safe capture state per underlying transaction — deduped written-document identities plus the definition-change flag (§8). It hangs off `db.Txn` as one unexported pointer field, set at transaction creation and copied by the `ensureContextTxn` clone constructor, so all clones share one state. `datastore.Txn` is not touched — no document or view vocabulary enters the datastore package.
- The capture coordinator runs inside `db.Txn.Commit` (`internal/db/txn.go`), around `BasicTxn.Commit`: gate-mode selection, dirty staging through the transaction's systemstore, publication and gate release after the commit result — distinct from the existing post-commit `OnSuccess`/`OnError` callbacks. Explicit clones no-op their `Commit`, so the coordinator runs exactly once, at the creator's commit. Verified coverage: every document-writing commit flows through `db.Txn.Commit` (`datastore.NewTxnFrom`'s only other caller is the versioned fetcher's scratch store; the storeless `TxnShim` is truncate-only, which capture handles via the invalidation marker).
- Recording call sites: collection create/save/delete and the P2P merge executor in `internal/db/merge.go` (document identities are already in hand before commit) record into the shared capture state.
- `internal/db/views.go` (new): the process-local `captureGate`; the commit-time append per §8 (carried):

```go
if !txn.HasWrittenDocuments() && !txn.ChangesViewCompilation() {
    return commitUnderlying()
}
var release func()
if txn.ChangesViewCompilation() {
    captureGate.Lock()  // exclusive; never also takes the read side
    release = captureGate.Unlock
} else {
    captureGate.RLock()
    release = captureGate.RUnlock
}
defer release() // after commit result and committed-plan publication

tracked := union(views.Tracked(), txn.TrackedAfterCommit())
groupID := newCaptureGroupID()
groupSeq := views.NextSeq()
captured := trackedDocuments(txn.WrittenDocuments(), tracked)
for ordinal, doc := range captured {
    txn.Put(keys.NewViewDirtyKey(groupSeq, ordinal),
        encodeDirtyValue(nowUnixMilli, groupID, len(captured),
            doc.CollectionShortID, doc.DocShortID, doc.DocID))
}
// success: publish committed tracked set/plans before releasing the gate
```

- The `/vd` sequence counter seeded from the maximum pending sequence at startup; random 128-bit capture-group and control IDs (§6). Definition commits that change tracking or compilation take the write side and stage `/vi` scheduling markers for the views they invalidate (§8).
- Truncate (`internal/db/collection_truncate.go`): write the unique `deleting`-phase `/vi` marker before the first delete; try to set `ready` on both success and error exits — all under the collection write lock it already holds (§8).

**Files.** `internal/db/capture.go` (new), `internal/db/txn.go`, `internal/db/views.go` (new), `internal/db/merge.go`, `internal/db/collection_truncate.go`, collection write paths in `internal/db/`. No changes under `internal/datastore/`.

**Acceptance** (Go tests with a stubbed tracked set, per §19.7):
- One dirty entry per written tracked document with correct group ID/size/ordinals; repeated writes to one document dedupe; no gate taken when a commit has no document writes and no definition changes; both gate orderings (writer-first, definition-first) covered deterministically; a mixed definition+document commit uses exclusive mode and captures against the pre/post tracking union; writes through a cloned context transaction land in the owner's shared state (this test pins the clone constructor copying the capture pointer); a failed commit publishes nothing; truncate leaves `deleting`→`ready` markers, including a simulated crash before the ready write.
- Existing suites green (empty tracked set in production). `make lint`.

## Phase 5 — Engine mechanics: compiler, assembly, drain step (no worker yet)

**Goal.** The code that turns dirty entries into trace updates and rebuilt rows exists and is tested by stepping it manually against a real KV store — no goroutine, no lifecycle. Scope: root-only views.

**Work.**
- Compiler (`internal/views/compile.go`): §7's shapes for root-only views — projection union of selected + filtered fields (§19.4), base trace keyed by docID, affected row key = the entry's own docID; the fingerprint manifest over every §7 input, with the index-exclusion rule from day one. Carried signatures:

```go
func Compile(
    view client.CollectionVersion,
    sources map[string]client.CollectionVersion,
    migrations []MigrationIdentity,
) (*Plan, error)

type Plan struct {
    Circuit      *dataflow.Circuit
    Roles        map[dataflow.SourceID]sourcePlan
    ByCollection map[uint32][]dataflow.SourceID
    Grouped      bool
    GroupFields  []groupField
    Fingerprint  string
}
func (p *Plan) BindSourceShortIDs(shortIDs map[string]uint32) error
```

- Assembly (`internal/views/assemble.go`): §10's document-rooted steps 1, 4, 5 — root row from the base trace (absent ⇒ delete), whole root filter evaluated on the assembled row via `internal/connor` through the §19.2 filter adapter, then project/alias/encode with the root's docShortID.
- Drain step (`internal/views/{engine,work}.go`): the §9 fast path as a plain, callable function — read a dirty batch; diff each document (old projection by `(docID, docShortID)` from the base trace, current committed state by short ID); step the circuit against the snapshot-plus-staged overlay; queue and coalesce row work by `(view, epoch, rowKey)`; assemble; stage row upserts/deletes; delete consumed input only when every dependent view/role is complete, durably continued, or abandoned (§9). Entry/byte budgets are hard; wall time is a soft target.

**Files.** `internal/views/{compile,assemble,engine,work}.go` (+ `rows.go` growth), tests alongside.

**Acceptance.**
- Go tests stepping manually over a real store: seeded dirty entries produce correct traces and rows; add/update/delete diffs; a write touching only unprojected fields diffs to an empty delta; reprocessing an already-absorbed document is a no-op; budgets split work across steps with correct durable handoff; stopping after any commit and re-stepping converges (§19.6 crash discipline at this layer).
- Filter-adapter differential tests: same documents through `connor` via the adapter and via a direct planner query agree (§19.2).
- A projection-union test derives the dependency closure independently and compares it to the compiler's (§19.4). Fingerprint unit tests: field/version/migration changes shift it; index-only changes don't (§19.9).
- `make lint`; everything still dead code from production's point of view.

## Phase 6 — Worker, backfill, lifecycle, serving: first live views

**Goal.** Root-only incremental views work end to end. One worker goroutine per node drains, backfills, rebuilds, and drops; the state record and build epochs exist; reads serve stored rows when `active` and fall back per §11 otherwise; an internal flush exists; the real tracked set is published, turning capture on.

**Work.**
- Worker loop (`internal/views/engine.go`): one goroutine following the `db.ctx`/WaitGroup pattern; wakes on `event.UpdateName` plus a ticker (§8). Each drain step: short discovery snapshot → step-scoped collection read locks via `internal/db/lock` → fresh revalidating snapshot → staged overlay → put/delete-only commit (§9). Interleave drain, backfill, and GC slices; retry with backoff; the §9 error rules — oversized document transition, oversized indivisible value, or repeatable internal failure ⇒ `degraded` with a reason and `AbandonedThrough`.
- Lifecycle (`internal/views/lifecycle.go`): the §6 state record (carried):

```go
type viewState struct {
    Version          uint8
    Lifecycle        string            // building | active | rebuilding | degraded | dropping
    DegradedReason   string
    Fingerprint      string
    BuildEpoch       uint64
    AbandonedThrough uint64
    ScanCursors      map[string][]byte
    EvaluationErrors uint64
    StepCount        uint64
}
```

  Backfill per §11 (per-source cursor batches as synthetic handoff groups, live dirty drained between batches, flip to `active` only when fully drained); rebuild (durable scheduling record, epoch increment, bounded old-epoch GC); drop; the §11 startup pass, including sequence-counter seeding and leftover truncate-marker promotion under held collection read locks (§8); consuming `ready` truncate markers ⇒ scheduling rebuilds; pending invalidation markers force fallback reads.
- Serving (`internal/planner/view_incremental.go`): scan `/vr/<viewShortID>/<epoch>/`, decode rows, dispatch by the §11 read table (lifecycle, fingerprint match, evaluation-error count) — replacing Phase 3's always-direct rule.
- Wiring (`internal/db/views.go`): engine construction, start/stop on `db.Close`; publish the real tracked set and committed plans; definition-commit notifications; internal `flush(ctx, selection)` with §15 semantics — it reconciles committed definitions first, then polls durable-work snapshots, and returns `ErrViewDegraded` for degraded selections.

**Files.** `internal/views/{engine,work,lifecycle}.go`, `internal/db/views.go`, `internal/db/db.go`, `internal/planner/{view_incremental,view}.go`.

**Acceptance** (Go-level integration tests in `internal/db`; every test ends with the oracle comparison — served rows against direct evaluation of the stored query, roots compared as a multiset, done in test code):
- Create → write → flush → oracle comparison converges for root-only views (the §12 walkthrough minus relations); restart mid-backfill resumes from cursors; restart mid-drain converges; a fingerprint-changing definition/source change triggers rebuild while an index-only change does not (§19.9); truncating a source schedules rebuild and reads fall back while the marker is pending; drop removes every key prefix; a degraded view still answers by direct evaluation and flush on it returns `ErrViewDegraded`; internal repair schedules wipe + backfill.
- Existing suites green (only classifier-accepted root-only incremental views engage the engine). `make lint`.

## Phase 7 — Public API and the test-matrix flag

**Goal.** The §18 surface is public and uniform across Go client, HTTP, and CLI, with mocks and permission checks; the test harness gains the incremental view type. From here on, phases are validated through the real test matrix.

**Work.**
- `client`: the §18 option aliases and result types (carried in signature form; §18 has the full structs):

```go
// client/options — ViewOptions = GetCollectionsOptions, ViewOptionsBuilder, Views()

// client.TxnStore only (root-only; transaction routes reject them):
ListViewStatus(ctx, opts ...options.Enumerable[options.ViewOptions]) ([]client.ViewStatus, error)
RepairViews(ctx, opts ...options.Enumerable[options.ViewOptions]) error
FlushViews(ctx, opts ...options.Enumerable[options.ViewOptions]) error
```

  Result types `ViewStatus`/`ViewPendingWork`/`ViewBuildProgress` verbatim from §18; sentinel errors `ErrViewDegraded`, `ErrViewNotIncremental`; §18 selection semantics (active-only default, `SetGetInactive`, explicit `VersionID`, manual views rejected for flush/repair); the `AddView` comment notes asynchronous build + `FlushViews`.
- `internal/db/store.go`: implement the three over Phase 6 internals, each checking `acpTypes.NodeRefreshViewPerm` (same pattern as `RefreshViews`).
- HTTP (`http/handler_store.go`, client, error codes — 409 for lifecycle/selection conflicts, transaction routes reject the three) and CLI (`cli/view_*.go`); `make mocks`.
- Harness (§19.11): add the incremental view type to `tests/state/state.go`; `tests/action/add_view.go` injects `@materialized(if: true, incremental: true)` under it and auto-skips tests whose AddView fails classification; flush before result assertions — the suites' checked-in expected results, already validated by the legacy view-type runs, are the from-scratch oracle; new testo actions for the three APIs; `SupportedViewTypes` plumbing as needed.

**Files.** `client/{db,errors}.go` + new results file, `client/options/store.go`, `internal/db/store.go`, `http/{handler_store,client,errors}.go`, `cli/` (three commands), `client/mocks/`, `tests/state/state.go`, `tests/action/`, `tests/integration/{test_case,utils}.go`.

**Acceptance.**
- HTTP/CLI round-trips for all three including error-code mapping and transaction-route rejection; permission checks tested; `make mocks && make lint` clean.
- The existing view suites run under `DEFRA_VIEW_TYPE=incremental`: `view/simple/` passes with flush before assertions, producing the same expected results the legacy view types produce; relation/groupBy/aggregate/order suites auto-skip with the correct classifier reasons (the skip is itself the assertion). Both legacy view types stay green.
- §19.11 deterministic tests now expressible publicly: AddView→Flush and Repair→Flush immediate reconciliation; degraded-view flush error.

## Phase 8 — Relations

**Goal.** The classifier accepts relation trees (1:1 and 1:N, any depth, either direction) and filters over relation fields; the engine maintains them with per-edge arrangements, resumable affected-key rules, and durable continuations. The relation view suites pass under the incremental matrix.

**Work.**
- Compiler: relation edges per §7's wiring table — the FK-carrying side gets an arrangement keyed by the FK value; hidden source roles synthesized for filter-only relation paths (§7 Projections, §19.4); self-relation multi-role plans (§19.5); affected-key rules that hop backward through arrangements with deterministic document-short-ID cursors.
- Worker: durable continuations (`/vw` cursor kind) — oversized fan-out resumes in bounded chunks, each committing row work, assembled changes, and cursor advancement together; alternate transition/continuation/assembly work (§9).
- Assembly: §10 step 2 — recursive child attachment from arrangement prefix scans in document-short-ID order, per-selection child filters, to-one prefix-reads.
- Classifier: lift the temporary relation rejection.

**Files.** `internal/views/{compile,assemble,classify,work,engine}.go`.

**Acceptance.**
- The §12 walkthrough (minus `bookCount`) as an integration test, including step 5 (a re-pointed foreign key updates both old and new parent) and step 6 (dangling references heal without special handling); deep nesting; self-relations; a filter through an unselected relation (hidden role); fan-out large enough to force continuation resumption across drain steps, with crash-stops between commits proving cursor atomicity.
- `view/one_to_many/`, `view/one_to_one/`, and relation-filter suites pass under `DEFRA_VIEW_TYPE=incremental` with flush before assertions; all other matrices green.

## Phase 9 — groupBy and aggregates: the full §13 surface

**Goal.** The classifier's accepted set now equals §13 exactly. Grouped views (group-key row keys, member arrangements, `_group` arrays) and all five aggregates — root or grouped, over related children, with contributor-row-local contribution filters — are maintained, folding through `internal/query/semantics` in document-short-ID order. Recoverable evaluation-error outcomes work end to end.

**Work.**
- Compiler: `groupBy` wiring per §7 — root entries keyed by encoded group-key values, `Grouped`/`GroupFields` on the Plan, nil group values per §19.1; aggregate target fields join the projection union.
- Assembly: the §10 grouped path — first-member existence scan (no members ⇒ delete the row), group-key decode, `_group` member arrays, aggregate folds over arrangement scans with contribution filters applied per projected child; evaluation-error outcomes — typed record stored in place of the row, error-count update atomic with the outcome write, nonzero count ⇒ reads use direct evaluation, later success replaces the error (§10).
- Classifier: lift the remaining temporary rejections; the permanent §13 rejections stay.
- White-box engine tests (not an API) check stored evaluation-error outcomes by typed identity (§10).

**Files.** `internal/views/{compile,assemble,classify,rows,engine}.go`; `internal/query/semantics/aggregate.go` only if assembly exposes a missing helper shape (additive).

**Acceptance.**
- `view/aggregates/` and `view/group_by/` suites pass under `DEFRA_VIEW_TYPE=incremental` with flush before assertions — these suites' checked-in results are the oracle. The full §12 walkthrough passes verbatim, including `bookCount: 2` while the filtered array holds one book.
- §19.8 differential coverage through the assembly path: float rounding, nils, an empty group deleting its row, filtered contributions.
- Evaluation-error path via an injected fold error (no accepted v1 shape produces one naturally, §10): outcome stored (checked white-box by typed identity), the `ListViewStatus` error count goes nonzero and reads fall back to direct evaluation, reassembly clears it, no dirty group left wedged. Definition-order suites still auto-skip with the right reason. All matrices green.

## Phase 10 — Property test, crash and backend hardening, benchmarks

**Goal.** The design's mandatory safety net (§14) and the §19.6/7/12 hardening exist and run in CI; performance is measured, not asserted.

**Work.**
- Differential property test (§14 — "not optional"): a generator for random accepted view shapes spanning the full §13 table, and random mutation sequences (create/update/delete/re-point, cloned-transaction writes, truncate, concurrent batches); after every flush, quiesce mutations and compare the incremental view's rows against a plain non-materialized shadow view created from the same definition — roots as a multiset, nested arrays order-sensitive, in harness code; shrinking and checked-in seeds (§19.11). Built on the testo action framework.
- Crash tests (§19.6, §19.9): stop after every commit boundary across capture → drain → continuation → assembly → backfill → rebuild → drop; assert resume-and-converge, old-epoch work never executes, degraded epochs release shared dirty groups.
- Backend tests (§19.12): user transactions block without lock-order deadlock against a truncating collection on every backend; the worker's put/delete-only commits are conflict-free on Badger; LevelDB single-slot hold times are reported; flush covers all work committed before the call; soft-target overruns are reported, not hidden.
- Benchmarks (§19.12): capture gate + dirty puts on the write path, drain and continuation throughput, fan-out, backfill, serve latency — per backend.

**Files.** `tests/integration/view/` (new differential and crash suites), `tests/action/`, `tests/bench/`, small test hooks in `internal/views/` (crash-point and fold-error injection).

**Acceptance.** A bounded property-test lane runs in CI (extended lane locally), seeds committed; every crash point converges; the backend matrix is green; benchmark baselines are recorded in the repo.

---

## Phase-order risks

- **Compiler/classifier churn across Phases 5→8→9 is deliberate.** The classifier's accepted set decides what users can create, so unfinished wiring is never reachable. Nothing in `internal/views` is public API — only the §18 types are.
- **Phase 6 is the largest phase.** Its internal build order is fixed (loop → lifecycle → serving → wiring) and Phase 5 already built and tested the mechanics underneath it. If it must split during execution, the split point is lifecycle+startup vs serving+flush.
- **Capture stays inactive until Phase 6** so a backlog cannot build with no worker to drain it. Do not publish a non-empty tracked set earlier.
- **The harness flag lands before relations**, so most view suites initially auto-skip under the incremental type. Intended: Phases 8–9's acceptance is exactly those suites un-skipping and passing.
- **Phase 2 extracts minimally on purpose.** Adding a helper shape later (Phase 9) is additive; pulling mapper-coupled code back out of a shared package would not be.

## Verification

- **Each phase:** its acceptance list above, plus `make lint` and the full existing test suite green (`make test`, and the view suites under both legacy `DEFRA_VIEW_TYPE` values).
- **End state (after Phase 10):** `DEFRA_VIEW_TYPE=incremental` runs the whole view test matrix with flush before assertions, producing the same expected results as the legacy view types; the differential property test compares against a shadow view after every flush, guarding the §14 convergence claim continuously; benchmarks quantify the §15 costs per backend.

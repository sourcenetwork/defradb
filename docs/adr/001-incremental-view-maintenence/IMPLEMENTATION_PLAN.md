# ADR 001 — Incremental View Maintenance: Phased Implementation Plan

Status: Draft for review
Date: 2026-07-02
Inputs: `REQUIREMENTS.md` (binding — decisions D1–D11, requirements FR-A..FR-I, NFR-1..8,
constraints CON-1..12, support matrix Appendix A), `ENGINE_DESIGN_NOTES.md` (engine shape §3,
refactors R1–R6, state residency §5).

This is the "subsequent planning document" that `REQUIREMENTS.md` defers to. It sequences the
work into separately-landable phases, states the dependencies between them, and schedules where
each systemic risk and open question is forced. Where this document conflicts with
`REQUIREMENTS.md`, `REQUIREMENTS.md` is authoritative. File/line references were validated
against the tree at the date above.

---

## 0. Decisions inherited and made at planning time

Binding decisions D1–D11 are inherited unchanged. In addition, the following were decided by the
project owner while this plan was drafted:

- **OQ-1, surface half — decided.** Opt-in is an expanded argument on the existing directive:
  `@materialized(incremental: true)`. One directive owns materialization behavior; the argument
  maps to a new maintenance-mode field on `client.CollectionVersion`, which is automatically
  JSON-patchable and introspectable. The *other* half of OQ-1 (`RefreshViews` semantics on an
  incremental view) remains open and is forced in Phase 4 (recommendation recorded there).
- **T-3 coverage debt is in-plan.** The missing manual-path integration coverage for aggregates,
  `groupBy`, `order`/`limit`, and `SIMILARITY` in view queries is Phase 0 of this plan, not a
  separately-tracked effort — it defines the oracle behavior later phases are tested against.
- **Delivery model.** Every phase lands on `jsimnz/feat/incremental-view-maintenence-wip` from one or more worktrees, each leaving the tree
  green with **zero behavior change for non-opted-in views** (NFR-6). Early phases are base
  primitives and small, locally-scoped changes to existing production code; frameworks
  (lifecycle, dependency management) come after the pipeline is proven end-to-end.

---

## 1. Architecture recap

The engine is a storage-backed, single-step DBSP-style interpreter (`internal/ivm/`,
`ENGINE_DESIGN_NOTES.md` §2.5/§3): per-view maintenance programs are compiled from
`mapper.Select` at definition/load time (D5), fed old/new document pairs in-transaction by a
generalized maintainer registry at the existing index-capture sites (D4/CON-1), and apply
signed-weight deltas (D3) against stably-keyed, versioned KV state written through the same
transaction (D1, FR-D8) — with the snapshot planner retained as oracle, backfill source, and
repair path (G3/D7). The plan sequences from dependency-free primitives (delta algebra,
key/encoding schema), through one small high-leverage production refactor (the capture registry,
with index maintenance as its only client), to an early end-to-end vertical slice
(projection/filter views — zero auxiliary state, idempotent by construction), and only then to
the frameworks: lifecycle/backfill/exactly-once handoff, join arrangements, accumulators, and the
view-over-view dependency manager.

---

## 2. Phase overview and dependency graph

| Phase | Title | Depends on | Parallel with | Size / risk |
|---|---|---|---|---|
| P0 | Manual-path oracle coverage (T-3 debt) | — | P1–P5 | M / low |
| P1 | IVM core primitives: delta algebra + state schema | — | P0, P2 | M / low |
| P2 | Capture-registry generalization (index-only client) | — | P0, P1 | S / medium |
| P3 | Vertical slice: incremental projection/filter views | P1, P2 | — | L / high |
| P4 | Lifecycle: handoff, recovery, disposal, repair | P3 | P5 | L / high |
| P5 | Relation joins and arrangements | P1–P3 | P4 | L / medium-high |
| P6 | Aggregates, groupBy, min/max, serving order/limit | P0, P4, P5 | P7 | L / high |
| P7 | Dependency manager: view-over-view | P3, P4 | P6 | M / medium |
| P8 | Observability, benchmarks, hardening, GA | P6, P7 | — | M / low-medium |

```
P0: T-3 oracle coverage (manual path) ────────────────────────┐  gates aggregate
    [independent; start immediately]                          │  claims in P6
P1: delta algebra + state keys     P2: capture-registry       │
    [parallel]                         generalization [parallel]
      └────────────┬──────────────────┘
                   ▼
P3: VERTICAL SLICE — incremental projection/filter views + harness type
      ┌────────────┴──────────────┐
      ▼                           ▼
P4: lifecycle/backfill/       P5: relation joins &
    exactly-once/disposal         arrangements   [P4 ∥ P5]
      │          └────────┬───────┘
      ▼                   ▼
P7: dependency manager  P6: aggregates/groupBy/min-max/
    (view-over-view)        serving-time order+limit  [P6 ∥ P7; P6 needs P0+P4+P5]
      └─────────┬─────────┘
                ▼
P8: observability, benchmarks, GA hardening
```

Parallel lanes: **P0 ∥ P1 ∥ P2** at the start; **P4 ∥ P5** after P3; **P6 ∥ P7** after P4
(P6 additionally requires P5 and P0).

---

## 3. Phases

### Phase 0 — Manual-path oracle coverage (T-3 debt)

**Objective.** Close the zero-coverage gap for aggregates, `groupBy`, `order`/`limit`, and
`SIMILARITY` in view queries on the *existing* cacheless/materialized paths. These tests define
the oracle behavior that later phases must match; without them, "supported" claims for FR-C4–C8
are unfounded.

**Scope.** Tests only: new suites under `tests/integration/view/` (`aggregates/`, `group_by/`,
`order/`, `similarity/` alongside the existing `simple/`, `one_to_many/`, …), running under both
existing `DEFRA_VIEW_TYPE` values. Budget for small manual-path bug fixes if the tests expose
undefined-by-omission behavior (landed as separate PRs).

**Depends on.** Nothing. Start immediately; fully parallel with everything through P5.

**Excludes.** Any IVM code; any harness changes.

**Verification.** New tests green on both existing view types; discovered manual-path bugs
triaged (fixed or documented as skips with issues).

**Delivers.** T-3. Gates the classifier's acceptance of aggregates/groupBy/order/limit/similarity
in P3 (stretch) and P6.

**Risk/size.** Low risk (may surface latent production bugs — that is the point). Size M.

---

### Phase 1 — IVM core primitives: delta algebra + state key/encoding schema

**Objective.** The dependency-free ~20% (`ENGINE_DESIGN_NOTES.md` §1.1): the Z-set algebra, the
pure operator interface, the first two operators, and the durable-state key/value schema — all
testable in isolation, with no production call sites.

**Scope.**

- New package `internal/ivm/` per the §3 layout: `zset.go` (`Delta{RowKey, Row, Weight}`,
  `consolidate()`), `op.go` (`Op` interface: `Apply(ctx, txn, in []Delta) ([]Delta, error)` —
  pure, all state externalized), `ops/filter.go` + `ops/project.go` (row-local maps including
  aliases; predicate evaluation reusing `connor` over logical rows).
- `internal/ivm/state/`: arrangement/accumulator accessors over corekv (point probe, prefix
  iterate) and a versioned row-value codec on `fxamacker/cbor` (FR-D2 — self-describing,
  version-tagged; retires the positional `MarshalViewItem` encoding for maintained state, D8).
- New key types in `internal/keys/` following the one-file-per-type convention
  (view rows, arrangements, accumulators, support counts, per-view metadata), implementing
  `Key`/`Walkable`/`CollectionedKey` (collection-lock participation, FR-D5); prefix constants
  added beside `COLLECTION_VIEW_ITEMS` in `internal/keys/datastore.go`, collision-checked across
  the six store namespaces (NFR-6). Key components use the order-preserving
  `internal/encoding.EncodeFieldValue` (FR-D1).
- **Bake an epoch/generation component into every IVM state key from day one** (template:
  `IndexDataStoreKey.Epoch`, `internal/keys/datastore_index.go:30-52`). This is what makes P4
  rebuilds an atomic epoch-swap + lazy GC instead of a CON-4-violating in-place wipe.
- Promote `pgregory.net/rapid` (already pinned as an indirect dependency) to a direct test
  dependency.

**Depends on.** Nothing.

**Excludes.** Joins, aggregates, compiler, runtime, any `internal/db` change.

**Verification.** `rapid` property tests: consolidation laws (additive weights, zero elision,
order independence), filter/project delta rules against a brute-force in-memory reference; key
round-trip/ordering tests mirroring the index-key tests; a `GOOS=js` compile check for
`internal/ivm/...` (NFR-8).

**Delivers.** D3, D8 groundwork, FR-D1/D2 (schema), partial FR-C1; NFR-8.

**Risk/size.** Low risk — additive, unused by production code. Size M.

---

### Phase 2 — Capture-registry generalization (production refactor, index-only client)

**Objective.** Generalize the CON-1 hook so IVM can register alongside secondary indexes, landed
as a **behavior-preserving refactor whose only client is index maintenance**. This de-risks the
single scariest integration point (merge-path capture) before any IVM code touches it.

**Scope.** `internal/db` only:

- Introduce an internal per-document maintainer abstraction (the shape of
  `client.CollectionIndex`'s `Save/Update(old,new)/Delete`, `client/index.go:50-63`) and a
  `collection`-level registry populated in `newCollection` (`internal/db/collection.go:55-100`)
  beside `indexes` — the same fresh-per-instance construction.
- Route the four capture sites through it: create (`addDocToIndex`,
  `internal/db/document.go:243`), update (`updateIndexedDoc` with its pre-CRDT-write old-doc
  fetch, `document.go:470-475` / `collection_index.go:89-114`), delete
  (`deleteIndexedDocWithID`, `document_delete.go:173`), merge (`syncIndexedDoc` dispatch,
  `merge.go:760-783`). All P2P ingest paths (pushlog gossip, `SyncDocuments`, branchable-
  collection sync) already funnel into `executeMerge`, so this covers FR-B1's enumeration.
- **Widen the `len(mp.col.indexes) == 0` guard in `trackMergedDocument` (`merge.go:~649`)** to
  consult the full registry, so pre-merge document snapshots are taken whenever *any* maintainer
  is registered — without this, IVM would receive nil old values on the merge path.
- Field-level elision stays per-maintainer (`isUpdatingIndexedFields` remains index-owned; IVM
  brings its own FR-B4 pruning in P3).
- **OQ-2 investigation lands here:** trace whether the lazy Lens-migration write-back
  (`internal/lens/fetcher.go:292`) re-enters `save()`/capture. The outcome is recorded;
  enforcement (conservative classifier rejection if unresolved) is P3.

**Depends on.** Nothing (parallel with P0/P1).

**Excludes.** Any IVM maintainer; any behavior change.

**Verification.** The entire existing suite (index, filtered ops, P2P merge, doc-sync,
branchable) passing unchanged *is* the acceptance test. Add unit tests: registry dispatch on all
four paths; the widened merge guard delivers old/new pairs to a registered test-double maintainer
under merge, including delivery-order permutations.

**Delivers.** FR-B1 structurally (single registry; future write paths are structurally hard to
add without capture); NFR-6 preserved. Proves risk (a) — merge capture — with zero IVM exposure.

**Risk/size.** Medium risk (merge hot path), small diff. Size S.

---

### Phase 3 — Vertical slice: incremental projection/filter views end-to-end

**Objective.** The smallest honest end-to-end system: FR-C2 views (single collection,
projection + filter + aliases) maintained in-transaction on every write path, served from
stable-keyed state, opted in via SDL, exercised by the harness. Zero auxiliary state — every
state write is an idempotent keyed upsert, so backfill needs no exactly-once protocol yet. This
validates the entire pipeline (capture → compile → runtime → state → read) before any hard
operator lands.

**Scope.**

- **API surface (decided, §0):** `incremental: Boolean` argument on `@materialized` (directive
  definition `internal/request/graphql/schema/types/types.go:232-247`, parsing
  `schema/collection.go:190-207`, introspection registration `schema/schema.go:106`) plus a
  maintenance-mode field on `client.CollectionVersion` (`client/collection_description.go`) —
  automatically JSON-patchable via `PatchCollection` and introspectable. FR-A1/A2.
- **Definition-sync trust boundary (FR-H2 — owns the otherwise-unassigned gap):** the new
  maintenance field must behave under P2P definition sync exactly like `IsMaterialized` — a
  *local* opt-in a peer never inherits from a remote definition. Two co-located obligations:
  (1) **Safe-by-omission on the wire, asserted rather than assumed.** The field must NOT be added
  to `CollectionDefinitionDelta` (`internal/core/crdt/collection_definition.go:25-31`, which today
  carries only `Priority`/`Name`/`QuerySelect`/`QueryTransform`); add a guard/round-trip test that
  fails if a future edit ever puts it on the wire. (2) **Explicit normalization on ingestion.**
  Extend the existing local re-derivation at `internal/db/p2p/sync_col_versions.go:216-218`
  (`col.IsMaterialized = !query.HasValue()`) to also force the maintenance field to its
  non-incremental default on every synced version. This is not merely defensive: a synced view
  already arrives non-materialized, and incremental ⇒ materialized (FR-A2), so a synced view
  *must* arrive non-incremental or the FR-A2 invariant is violated on the receiving peer — a
  remote flag must never induce writer-side maintenance without a local opt-in. A peer re-opts-in
  locally via SDL / `PatchCollection` (which stays local, since the flag is absent from the
  delta). This keeps the D6 / FR-H2 boundary *owned* rather than an implicit consequence of the
  field simply not being serialized.
- **Validators:** new `definitionValidator` funcs appended to the lists in
  `internal/db/definition_validation.go` (templates: `validateCollectionMaterialized`:1168,
  `validateMaterializedHasNoPolicy`:1187): incremental ⇒ materialized (FR-A2), reject Lens
  transforms (D10), reject DAC-policied sources transitively (SEC-1), reject
  `_version`/time-travel; run the classifier at `AddView`/patch time (FR-A3); conservative
  rejection for migration-bearing sources if OQ-2 came back unresolved.
- **Classifier v0 + compiler v0** (`internal/ivm/compile/`): input is the `mapper.Select` the
  view pipeline already produces (`internal/db/view.go:36-111`); accept projection/filter only;
  machine-readable two-tier rejection reasons (FR-A4), including *temporary*
  `unsupported:relation|aggregate|order_limit|view_source` reasons that later phases flip.
  Constant-vector `SIMILARITY` (FR-C8) is a stretch goal, gated on P0's similarity coverage.
- **Runtime** (`internal/ivm/runtime.go`): the IVM maintainer registered through P2's registry
  when a collection sources incremental views; in-memory routing index
  (collectionID → programs) with field-pruning masks (FR-B3/B4 — memory-permitted per FR-D8);
  per-document consolidated deltas applied sequentially; maintenance failure fails the
  transaction (FR-B5). Program fingerprint persisted in per-view metadata; the program itself is
  recompiled deterministically at collection load (FR-D2).
- **State + read path:** view rows keyed by source DocID + epoch under the P1 prefixes; a new
  incremental-view fetcher beside `cachedViewFetcher` behind the existing `viewNode` dispatch
  (`internal/planner/view.go:33-62`, `internal/planner/datasource.go:29-58` — CON-9 shape
  preserved). FR-E1–E3.
- **Backfill v0:** watermarked batch loop reusing the index template
  (`internal/db/index_backfill.go`: `withTxnRetries`, `iterateDocsBatch`,
  watermark-in-batch-txn), a new `client.Action` value on the `/a/s`,`/a/r`,`/a/p` actions
  pattern, and index-recovery-style startup resume — correct here *because rows are idempotent*.
  Minimal persisted lifecycle: `building → active`.
- **Lifecycle edges, interim:** add IVM prefixes to the `collection_truncate.go` wipes; a
  conservative interim answer in `collectionHasDocumentsReader`
  (`internal/db/description/collection_store.go:472-511`) so incremental views remain deletable
  (the full OQ-4 decision is P4's).
- **Harness (fixes CON-11):** `IncrementalViewType` in `tests/state/state.go`; SDL rewrite in
  `tests/action/add_view.go`; skip the auto-refresh for incremental in
  `tests/action/request.go:124-129`; CI matrix entries
  (`.github/workflows/test-coverage.yml`); mirror the LevelDB skips
  (`tests/integration/utils.go:2398-2427`). T-2.

**Depends on.** P1 (algebra, keys, encoding) and P2 (registry, merge guard).

**Excludes.** All auxiliary state; joins; aggregates; definitional order/limit acceptance;
view-over-view; repair API; full lifecycle machine; patch-triggered rebuild (FR-A5/A6 — patching
an incremental view's query is temporarily rejected outright until P4).

**Verification.** Existing simple/filter view integration tests pass under the `incremental`
view type (T-2); freshness tests (write → read with no refresh); per-write-path tests —
create/update/delete, filtered ops, upsert, counter-field sources, **P2P merge with
delivery-order permutations (INV-2), doc-sync, branchable collections** (T-4, simple shapes);
`rapid` end-to-end property test: random mutation sequences vs oracle recompute (T-1 foundation).
A **definition-sync** test distinct from the data-path tests above: after
`SyncCollectionVersions` pulls an incremental view definition from a peer, the receiving node
holds it non-materialized and non-incremental — no maintainer registered, zero writer-side cost —
until an explicit local opt-in, and the field is confirmed absent from the wire delta. The
merge/doc-sync data-path tests do not exercise this boundary (FR-H2).

**Delivers.** FR-A1–A4, A7 (interim no-op), FR-B1–B5, FR-C2 (+C8 stretch), FR-C9 rejections,
FR-C10 (simple shapes), FR-D1/D2/D5/D8, FR-E1–E3, FR-F1 (v0), FR-H1/H2/H4, T-2; partial NFR-1;
NFR-5/6/7 behavior; SEC-1/SEC-2 boundaries.

**Risk/size.** High risk (first full integration; harness ripple), mitigated by P1/P2. Size L —
split into stacked PRs (SDL + validators; compiler + runtime + state; read path; backfill;
harness), each green.

---

### Phase 4 — Lifecycle framework: backfill/live handoff, recovery, disposal, repair

**Objective.** The full FR-F machinery, and the one piece of genuinely novel protocol design:
**exactly-once backfill/live handoff for non-idempotent state (FR-F2)** — required before any
accumulator ships. Proves risks (b) and (c).

**Scope.**

- **Persisted lifecycle state machine** (`building → active → (degraded | rebuilding) → active`,
  plus `dropping`) in per-view metadata; new `client.Action` values following the
  `/a/s`,`/a/r`,`/a/p` actions pattern (`internal/db/action`); startup-recovery extension
  (template `internal/db/index_recovery.go`, hook `internal/db/db.go:228-232`). FR-F3.
- **Handoff protocol (design + implement + prove).** Candidate to validate — a doc-shortID
  watermark fence: live capture applies deltas only for documents ≤ the watermark; documents
  above it are skipped (backfill batches read latest-committed state and will absorb them); the
  watermark advances inside batch transactions so racing writers conflict-and-retry
  (`withTxnRetries`). Covers accumulators and rows uniformly. This deliberately replaces the
  index subsystem's at-least-once + idempotent tolerance, which IVM's accumulators cannot
  inherit.
- **Epoch-swap rebuild:** backfill into a new epoch → atomic metadata flip → batched GC of the
  old epoch (uses P1's key epoch; avoids the CON-4 truncate-outside-txn hole for IVM state).
  FR-F4.
- **Disposal (FR-F5):** IVM prefixes woven into truncate, view drop (collection patch),
  dematerialize (extend the `validateDematerializedViewHasNoData` pattern,
  `definition_validation.go:1330`), and purge (SEC-3); **forces OQ-4** (does auxiliary state
  count as "documents" for the delete-with-docs guard).
- **Patch flows:** FR-A5 (view-query patch → re-classify → recompile → rebuild) and FR-A6
  (source-schema patch → dependent invalidation) as new `definitionValidator`s.
- **Repair API (FR-F6)**; **forces OQ-3** (building-state read behavior) and **the remaining
  half of OQ-1** — recommendation: `RefreshViews` on an incremental view is a no-op success (it
  is never stale); repair is the explicit API.

**Depends on.** P3 (there is a lifecycle to manage; the v0 backfill to supersede). Parallel with
P5.

**Excludes.** Join/aggregate operators (P5/P6); dependency cascades (P7 — the state machine
exposes hooks for them).

**Verification.** T-5 in full: `Restart` during build/rebuild/drop; **build-under-load with
concurrent writers asserting exactly-once contribution** (counting sentinel views); disposal
completeness via prefix enumeration (zero orphaned keys — precursor of FR-I4); patch-triggered
rebuild; degraded-state read behavior.

**Delivers.** FR-F1–F6, FR-A5/A6/A7 (final), FR-D2 (fingerprint-mismatch rebuild trigger),
NFR-5; OQ-1 (complete)/OQ-3/OQ-4 decided; SEC-3.

**Risk/size.** High risk (handoff correctness is subtle). Size L.

---

### Phase 5 — Relation joins and arrangements

**Objective.** FR-C3: 1:1/1:N traversal to arbitrary permitted depth, including relation
re-targeting, via FK-directional probes (R5) — plus the D11 flat-state/re-nest-at-read model
that all nested output relies on.

**Scope.**

- `internal/ivm/ops/join_child.go` / `join_parent.go`: child-by-FK arrangements in
  `internal/ivm/state/`; parent-by-docID probes ride the base collection's own datastore keys
  (`ENGINE_DESIGN_NOTES.md` §5.3, nuance 1 — no IVM state, and no dependence on user-droppable
  secondary indexes, FR-D7). Per-operator decision recorded in code review: projected-row vs
  keys-only arrangement values.
- Re-targeting: an FK change in the old/new pair ⇒ retract from the old parent's rendering,
  assert into the new parent's (T-4).
- First use of support counts (`ops/support.go`) and reverse-dependency entries, only where
  provenance is not derivable from the old/new rows themselves (narrower than FR-D4's general
  statement — in-transaction capture hands us the old FK).
- Compiler extension over nested `mapper.Select` relation fields; classifier flips
  `unsupported:relation`.
- Read path: flat per-source rows + link state re-nested via `DocumentMapping` at render (D11) —
  the incremental fetcher composes parent rows with child membership.
- Arrangement sharing per `(collection, key-spec)` with reference counts (FR-D6): the schema must
  permit it; the implementation is optional here.

**Depends on.** P1–P3. Parallel with P4. GA gate: any join shape whose state includes
non-idempotent support counts holds classifier acceptance until P4's handoff protocol has landed
(development proceeds regardless).

**Excludes.** Aggregates over children (P6 — even though they probe these arrangements); groupBy;
view-over-view.

**Verification.** Oracle equivalence for 1:1, 1:N, nested depth, absent-child (empty array/null)
via support counts; re-targeting; child create/delete reflected in parent arrays; `rapid`
property tests with relational mutation generators; INV-2 merge permutations with relations.

**Delivers.** FR-C3, D11, FR-D3/D4/D6/D7 (partial), the relation rows of Appendix A.

**Risk/size.** Medium-high (the re-nesting render is the subtle part). Size L.

---

### Phase 6 — Aggregates, groupBy, min/max, and serving-time order/limit

**Objective.** The accumulator family (R4) and the read-path completion for D9 — and first
contact with the primary systemic risk, hot-key contention (NFR-2), **forcing OQ-5**.

**Scope.**

- `internal/ivm/ops/group_agg.go` (read per-key state, apply signed delta, emit
  retract-old/assert-new, support counts for group appearance/disappearance — FR-C4/C6);
  `ops/min_max.go` (ordered value state keyed `{groupKey}/{encodedValue}/{srcKey}`;
  extremum-delete = prefix seek — FR-C5); `_group` membership sets; `_avg` via the mapper's
  existing sum/count decomposition (`internal/planner/mapper/mapper.go:797-854`). Inline child
  aggregates compile against P5 arrangements.
- Serving-time definitional `order`/`limit`/`offset` in the incremental fetcher/planner path
  (sort-then-limit above maintained rows, below user-level operations; FR-C7 including surfacing
  the unlimited-state cost). Classifier flips `unsupported:aggregate|group|order_limit`.
- Support-count GC at zero (NFR-4).
- **OQ-5, benchmark-driven:** concurrent-writer conflict tests on hot group keys; evaluate
  sharded accumulator keys vs collection-lock serialization vs documented retry guidance (note:
  Badger's `MergeOperator` is ruled out — it runs outside managed transactions,
  `ENGINE_DESIGN_NOTES.md` §4); pick, implement, document.

**Depends on.** P4 (exactly-once for accumulator backfill; lifecycle for rebuilds), P5 (child
aggregates), **P0 (oracle tests must exist before support is claimed)**. Parallel with P7.

**Excludes.** Ordered serving indexes (OQ-6 — read-time sort ships; the decision is deferred
with P8 benchmark data); view-over-view.

**Verification.** Oracle equivalence including zero-crossing groups and extremum deletion;
adversarial cases mined from the DD/DBSP test corpora (retraction storms, key churn); T-6
contention tests; existing-plus-P0 view tests green under the incremental view type.

**Delivers.** FR-C4–C7, FR-D3/D4 (complete), NFR-2 mitigation named and tested, NFR-4; OQ-5
decided.

**Risk/size.** High (contention is the accepted systemic risk of D1 — this is where it is
proven). Size L.

---

### Phase 7 — Dependency manager: view-over-view

**Objective.** FR-G: persisted DAG, in-transaction topological delta propagation between
per-view programs (R6), cycle rejection, lifecycle cascades.

**Scope.**

- Persisted DAG (new systemstore key type) registered at `addView`/patch; topological order in
  the in-memory routing index; `internal/ivm/runtime.go` propagates a source view's output
  deltas as the dependent view's input deltas within the same transaction (FR-G1 — D1 applies
  transitively).
- Cycle rejection (FR-G2) and `stale_source` rejection of incremental-over-manual-materialized
  (FR-G3) as validators; composed-query classification for non-materialized sources.
- Lifecycle cascade on P4's state machine (FR-G4: dependents cannot be `active` while a source
  is not; rebuilds cascade).
- Cheap adjacent win, separate PR: use the DAG to fix `refreshViews`' arbitrary VersionID
  ordering for the *manual* path (CON-6, `REQUIREMENTS.md` Appendix B item 8).

**Depends on.** P3 (engine), P4 (lifecycle hooks). Functional with only P3-era operators; richer
once P5/P6 land. Parallel with P6.

**Excludes.** Cross-view arrangement sharing beyond FR-D6's schema allowance; subscriptions.

**Verification.** Oracle equivalence for two- and three-level view chains under all write paths;
cascade tests (source rebuild ⇒ dependent not `active`); cycle-rejection and
stale-source-rejection tests; propagation-order tests under multi-document transactions.

**Delivers.** FR-G1–G4; closes CON-6.

**Risk/size.** Medium. Size M.

---

### Phase 8 — Observability, benchmarks, hardening, GA

**Objective.** FR-I, the NFR-1/NFR-2 enforcement benchmarks, and the honest-capability paperwork
that lets incremental views be called supported.

**Scope.**

- Explain integration for `viewNode`/the incremental fetcher (FR-I1 — closing today's total
  non-explainability of view nodes); status API surfaced through client/http/cli (FR-I2: mode,
  lifecycle, reasons, program fingerprint, backfill progress, state-size estimates); metrics
  (FR-I3); debug state dump + oracle verify (FR-I4, backing FR-F6's verify mode).
- Benchmarks: new `tests/bench/view/` (framework: `tests/bench/`, `DEFRA_BENCH_STORAGE`) proving
  delta-proportional scaling — fixed write cost as collection size grows; per-dependent-view
  overhead O(k) for simple views (NFR-1); contention benchmarks completing T-6; OQ-6 data
  gathered, decision deferred post-GA.
- SEC-3 purge verification; LevelDB support decision (mirror or lift the existing view skips,
  NFR-7); user documentation (`docs/website`).

**Depends on.** P6 + P7 (everything observable/benchmarkable exists).

**Excludes.** Subscriptions integration; async per-view mode (`ENGINE_DESIGN_NOTES.md` §5.4
placeholder); ordered serving state (OQ-6 outcome).

**Verification.** Benchmarks in CI or a documented baseline; explain tests per the existing
explain-test conventions; the end-to-end T-1 property suite run across the full support matrix
as the release gate.

**Delivers.** FR-I1–I4, NFR-1 enforced, T-6 complete, remaining SEC items.

**Risk/size.** Low-medium. Size M.

---

## 4. Where the risks and open questions are forced

| Item | Phase(s) | Mechanism |
|---|---|---|
| (a) Merge capture / `len(indexes)==0` guard | **P2** (guard widened, index-only client, full suite) → **P3** (first IVM client, INV-2 permutation tests) | behavior-preserving refactor first, then vertical slice |
| (b) Backfill/live exactly-once (non-idempotent state) | **P4** designed + proven (build-under-load) → **P6** stressed with real accumulators | watermark-fence protocol; P3 deliberately needs only idempotent state |
| (c) Disposal in truncate/drop/dematerialize | **P3** interim (truncate prefixes, deletability) → **P4** complete (FR-F5, epoch GC, purge) | prefix-enumeration completeness tests |
| (d) Hot aggregate-key contention (NFR-2) | **P6** (conflict tests, OQ-5 decision) → **P8** (enforced benchmarks) | benchmark-driven key-schema decision |
| (e) Definition-sync trust boundary (remote incremental flag forcing local maintenance) | **P3** (owned with the API surface): safe-by-omission guard test on `CollectionDefinitionDelta` + explicit non-incremental normalization at `sync_col_versions.go:216-218` + a definition-sync test | mirror the existing local-opt-in `IsMaterialized` derivation (D6/FR-H2) |
| OQ-1 | surface **decided** (§0): `@materialized(incremental: true)`, lands in **P3**; `RefreshViews` semantics forced in **P4** | recommendation: no-op success; repair is the explicit API |
| OQ-2 (lazy Lens migration writes) | investigated in **P2**; enforced by **P3** classifier | conservative rejection if unresolved |
| OQ-3 (building-state reads) | **P4** | |
| OQ-4 (aux state vs delete-with-docs guard) | interim answer **P3**; decided **P4** | |
| OQ-5 (contention mitigation) | **P6** | benchmark-driven |
| OQ-6 (ordered serving state) | explicitly deferred; data from **P8** | read-time sort ships in P6 |

## 5. Requirements coverage map

| Requirement group | P0 | P1 | P2 | P3 | P4 | P5 | P6 | P7 | P8 |
|---|---|---|---|---|---|---|---|---|---|
| FR-A (definition/API) | | | | A1–A4, A7ᵢ | A5–A7 | | | | |
| FR-B (capture) | | | B1ₛ | B1–B5 | | | | | |
| FR-C (subset/operators) | oracle | C1ₚ | | C2, C8*, C9, C10ₚ | | C3 | C4–C7 | | |
| FR-D (state) | | D1/D2ₛ | | D5, D8 | D2 | D3/D4/D6/D7ₚ | D3/D4 | | |
| FR-E (read path) | | | | E1–E3 | | | C7 serving | | |
| FR-F (lifecycle) | | | | F1ᵥ₀ | F1–F6 | | | | |
| FR-G (view-over-view) | | | | | | | | G1–G4 | |
| FR-H (P2P) | | | | H1/H2/H4 | | H3ₚ | | | H3 |
| FR-I (observability) | | | | | | | | | I1–I4 |
| NFR | | NFR-8 | NFR-6 | 5/6/7 | NFR-5 | | NFR-2/4 | | NFR-1 |
| T (testing) | T-3 | T-1ₚ | | T-1/T-2/T-4ₚ | T-5 | T-4 | T-6ₚ | | T-1/T-6 |
| SEC | | | | SEC-1/2 | SEC-3 | | | | SEC-3✓ |

Legend: ₛ structural, ₚ partial, ᵢ interim, ᵥ₀ initial version, * stretch goal, ✓ verified.

# ADR 001 — Incremental View Maintenance: Requirements & Target Architecture

Status: Draft for review
Date: 2026-07-01
Inputs: `IVM_RESEARCH_CLAUDE.md`, `IVM_RESEARCH_CODEX.md`, `IVM_RESEARCH_CODEX_2.md`, `IVM_RESEARCH_LINKS.md`, plus direct codebase validation (see Appendix B).

This document converges the collected research into a single requirements and target-architecture
statement for Incremental View Maintenance (IVM) in DefraDB. It defines the problem, the goals, the
binding decisions, the normative semantic model, the component architecture at requirements level,
and the constraints the implementation must satisfy. It deliberately does **not** contain an
implementation plan, phasing, or release scoping — those belong to the subsequent planning document,
which should treat this document and the research notes as its inputs.

Research-doc claims were not taken as ground truth: every load-bearing codebase claim was
re-validated against the current tree, and several were corrected. Corrections are integrated
throughout and catalogued in Appendix B.

---

## 1. Problem Statement

DefraDB views are collections whose `CollectionVersion.Query` holds a `client.QuerySource`
(a stored DQL `request.Select` plus optional Lens transform CID). A materialized view caches its
result rows; a non-materialized view re-executes its query at read time.

The materialized path today is **full clear + full rebuild**:

- `refreshViews` (`internal/db/view.go:113`) truncates the entire view cache, then
  `buildViewCache` (`internal/db/view.go:209`) re-executes the complete view query and rewrites
  every row.
- Cache rows are keyed by **result-set ordinal** (`ViewCacheKey{CollectionShortID, ItemID}`,
  `internal/keys/datastore_view_item.go:22`) and serialized as **positional arrays** against the
  current `DocumentMapping` (`internal/core/view_item.go`), with no schema-version tag.
- Refresh is **manual**: source writes never update the cache
  (`tests/integration/view/simple/materialized_test.go`). Between refreshes, materialized views
  serve arbitrarily stale data.
- Refresh cost is O(|source data|) regardless of how little changed, and the truncate step
  deliberately bypasses the transaction due to store-level transaction size limits
  (`internal/db/collection_truncate.go:112-122`), so a refresh is not even atomic with respect to
  concurrent readers.

**Incremental View Maintenance** is the property that when base data changes by a delta, the
view's materialized state is updated with work proportional to the delta (and the state it
touches), not to the total data size — and, under the contract chosen here, updated **within the
same transaction** as the base change, so that materialized views are never stale with respect to
committed local state.

This is the foundation for DefraDB's "dynamic views": views that stay correct in real time under
local writes, filtered mutations, and P2P merges, and that can later feed live query
subscriptions.

---

## 2. Goals

**G1 — Fresh views.** A committed transaction leaves every incrementally-maintained view exactly
consistent with the new base state. No manual `RefreshViews` step, no staleness window for local
readers.

**G2 — Delta-proportional cost.** Maintenance work per transaction is proportional to the size of
the change and the view state it touches — never a full re-evaluation of the view query.
Formally: O(|Δ| · cost of affected-state lookup), not O(|D|).

**G3 — Correctness by construction, verified by oracle.** Maintained state must be provably
equivalent to full recomputation of the view query at every commit point. The existing snapshot
planner (full rebuild) is retained as the correctness oracle, the backfill mechanism, and the
repair path.

**G4 — Full write-path coverage.** Local creates/updates/deletes, filtered mutations, P2P merges,
document sync, and branchable-collection merges all maintain views identically. There must be no
write path that mutates effective document state without maintaining dependent views.

**G5 — Explicit, honest capability surface.** Incremental maintenance is opt-in per view. A view
query outside the maintainable subset is rejected at opt-in time with a machine-readable reason.
No silent degradation, no surprise full-refresh behavior on a view the user believes is live.

**G6 — Convergence under P2P.** Two peers holding the same base state and the same view definition
converge to identical view results, regardless of the order in which they received updates.

**Secondary goal (enabled, not required):** IVM's output deltas form a keyed changelog per view.
This is the natural substrate for future live-query subscriptions — including fixing the existing
gap where a change to a related (child) document does not trigger a parent-collection subscription
(`internal/db/subscriptions.go` re-runs the selection with the *child's* DocID against the parent
collection, matching nothing). Subscription integration is out of scope here but the state and
delta model must not preclude it.

## 3. Non-Goals

- **Replacing the Volcano planner.** The pull-based `planNode` executor remains the engine for
  ad-hoc queries, view reads, and backfill. IVM adds a separate, compiled, push-based maintenance
  representation; it does not rewrite query execution.
- **Streaming/analytics platform features.** No Kafka-style connectors, no exposure of a public
  changelog API, no cross-node dataflow. (The internal delta model should not preclude these.)
- **Incremental maintenance through Lens transforms.** Lenses are opaque WASM with no dependency
  or delta contract and unconstrained output cardinality (`internal/planner/lens.go:22-26`);
  they are a hard incrementalization boundary (see FR-C9).
- **ACP-protected view state.** Materialized views with DAC policy are already rejected
  (`internal/db/definition_validation.go:1184`); IVM keeps and extends that boundary (§10) rather
  than solving authorized-view semantics.
- **Syncing view state over P2P.** View/IVM state is local derived state; peers recompute
  (D6, §FR-H).
- **Cost-based automatic materialization decisions.** Whether to maintain a view is the user's
  explicit choice (D2), not an optimizer decision.

---

## 4. Decisions

The following are binding for the design/implementation plan. D1 and D2 were made by the project
owner; the rest are derived from validated evidence and the aggregate research.

| # | Decision | Rationale (short) |
|---|----------|-------------------|
| **D1** | **Maintenance is synchronous, in-transaction.** View state updates commit atomically with the base write, in the same transaction — for local writes *and* merge transactions. | Read-your-writes freshness; crash consistency for free (no durable changelog, replay, idempotence ledger, or frontier needed in steady state); old values are only reliably available in-transaction (see CON-2); exact precedent exists: secondary indexes maintain in-txn on every path, including merges (`internal/db/merge.go:112-117`). |
| **D2** | **Explicit opt-in per view.** A new definition-level flag/directive marks a view as incrementally maintained. Opt-in on an unsupported query fails at `AddView`/patch time with a machine-readable reason. Existing views are untouched. | Maintenance cost lands on writers under D1 — that must be a deliberate user choice. Predictability over magic. |
| **D3** | **The delta model is signed weighted deltas (Z-sets) over stably-keyed logical rows.** Update = retract old row (−1) + assert new row (+1). Multiplicity/support counts are first-class internal state. | Unanimous across the literature (DBSP, differential dataflow, pg_ivm counting, F-IVM) and all three research docs; makes deletes/updates first-class and operators compositional. |
| **D4** | **Change capture is the in-transaction maintainer hook, not the event bus.** IVM registers alongside secondary-index maintenance at the existing capture sites (save/delete/merge), receiving old+new document pairs. | Validated: the event bus is in-memory with no replay, can block the whole bus behind a slow subscriber, does not carry old values or operation kind, misses the `SyncDocuments`/branchable-sync paths entirely, and its P2P relay events carry the *remote block verbatim*, which is not the post-merge effective state (Appendix B, items 1–4). The index hook already solves all of this. |
| **D5** | **Maintenance programs are compiled per view at definition time from the mapper-level query representation** (`mapper.Select` and `DocumentMapping`), producing a stateful delta-operator graph plus state descriptors. The snapshot planner is reused for backfill and as oracle. | The mapper already resolves field dependencies, relations, filters, aggregates, hidden fields, and render shape; re-parsing GraphQL or reusing pull-based `planNode`s as live operators are both wrong layers. This is the DBSP/OpenIVM "IVM as query compilation" position, shared by all research docs. |
| **D6** | **IVM state is local-only derived state.** Never synced over P2P; every peer maintains its own. Aligns with existing behavior: synced view definitions are forced non-materialized locally (`internal/db/p2p/sync_col_versions.go:216-218`). | Derived state is recomputable; syncing it would create a second consistency problem and conflict with per-peer identity/ACP contexts. |
| **D7** | **Full rebuild is retained** as backfill, repair, and definition-change path — but never as a silent runtime fallback for an opted-in view. Rebuild is an observable lifecycle state. | G5. Production systems keep full refresh as an escape hatch; the opt-in contract forbids it being silent. |
| **D8** | **Ordinal cache keys and positional row encoding are retired for maintained views.** State rows are keyed by stable, provenance-derived keys and carry a self-describing/versioned encoding. | Ordinal keys cannot express point updates or deletes; positional arrays silently corrupt on mapping drift (`internal/core/view_item.go:24-25` warns exactly this). Both flagged by all research docs; validated. |
| **D9** | **Order and limit in view definitions are serving-time semantics over unordered maintained state.** The maintained row set is the *unlimited, unordered* query result; definitional `order`/`limit`/`offset` are applied at read time (optionally accelerated later by ordered serving state — a design option, not a requirement). | Keeps top-k churn out of the write path; matches how `cachedViewFetcher` already defers filtering to the plan above it. Note this makes definitional `limit` state O(unlimited result), which the classifier must surface (FR-C7). |
| **D10** | **Lens-transformed views cannot opt in** to incremental maintenance (rejected with reason). Revisit only when a Lens delta contract exists. | Validated: lenses are fully opaque (`model.Lens` = path + args, no dependency metadata) and can change cardinality arbitrarily. |
| **D11** | **Nested output is rendered from maintained state; nesting is not the maintained representation.** Internal state is flat, keyed relations (per-source rows, join/link state, group state); `DocumentMapping` re-nests at read time. | Nested-blob state makes child-level deltas O(parent row) and breaks sharing; consensus of CODEX docs + Mumick/DBSP nested-data literature. The simple-projection case degenerates to one row per source doc, so this costs nothing where views are simple. |

---

## 5. Normative Semantic Model

This section defines *what the system must compute*. It is binding; the mechanism is design space.

### 5.1 Logical rows and deltas

For each collection (base or view) participating in a maintained view, define its **logical rows**:
the projection of each active document onto the fields the view depends on, tagged with the
document's identity. A **delta** is a finite set of `(row, weight)` pairs, weight ∈ ℤ \ {0}:

- create ⇒ `{(new_row, +1)}`
- delete ⇒ `{(old_row, −1)}`
- update ⇒ `{(old_row, −1), (new_row, +1)}` (consolidated if old = new on all depended-on fields —
  in which case the delta is empty and maintenance must be a no-op)

Weights compose additively through operators (union = add, join = multiply, projection = sum over
projected-away identity). DefraDB's document identity means most view rows have natural provenance
keys and weights rarely exceed 1 — but join fan-out, group membership, and future features require
the general model; support counts are what make deletes correct (a row leaves the view only when
its support reaches zero).

### 5.2 The maintenance invariant

Let `Q` be the view query, `D_t` the committed base state after transaction `t`, and `S_t` the
maintained view state. The invariant is:

> **INV-1:** After every committed transaction `t`, `render(S_t) ≡ Q(D_t)` — where `≡` is
> result-set equivalence: equality of rendered documents, order-sensitive wherever DQL semantics
> specify an order (explicit `order` clauses), set/bag equality elsewhere.

Because maintenance is in-transaction (D1), INV-1 holds at *every* commit point, and a crash can
never observe base state without matching view state (both roll back together).

> **INV-2 (convergence):** For peers `p, q` with identical view definitions, whenever their base
> collection states are CRDT-equal, `render(S^p) ≡ render(S^q)`. Maintenance must therefore be a
> function of *effective post-merge document state transitions*, never of block/delivery order.

### 5.3 Delta rules (operator semantics)

The compiler (D5) must implement the standard delta rules; these are the normative definitions the
implementation is tested against (oracle: full recompute):

| Operator (DefraDB form) | Delta rule | Auxiliary state |
|---|---|---|
| Projection / field selection / aliases | `Δ(π(R)) = π(ΔR)` | none |
| Filter (`filter:` on any select level) | `Δ(σ_p(R)) = σ_p(ΔR)` — old row evaluated against p decides retraction; new row decides assertion | none |
| Row-local computed fields (e.g. `SIMILARITY` with constant vector) | pure map: apply to ΔR | none |
| Relation join, 1:1 / 1:N (`typeJoinOne`/`typeJoinMany` semantics) | `Δ(R ⋈ S) = ΔR ⋈ S + R' ⋈ ΔS` (sequential within a txn; R' = post-ΔR state) | keyed lookup state ("arrangement") on the join field for **both** directions: child-by-parent-FK and parent-by-docID |
| Inline aggregates over children (`_count`, `_sum`, `_avg`) | additive per parent: apply signed contribution | running count + sum per parent row |
| `groupBy` + `_count`/`_sum`/`_avg` | additive per group; group appears at support 0→>0, disappears at →0 | per-group accumulators + membership/support count |
| `_min`/`_max` (inline or grouped) | insert: compare; delete of current extremum: recompute from group state | per-group value multiset (or affected-group rescan — design choice; both satisfy INV-1) |
| `_avg` | maintained as sum + count, rendered as quotient (mapper already decomposes it — `internal/planner/mapper/mapper.go:797-854`) | via sum/count state |
| `_group` (member rendering) | membership set maintenance per group key | per-group member row-key set |
| `order` / `limit` / `offset` in the view definition | serving-time (D9): maintained state is the unordered, unlimited result | none required (ordered serving index optional) |
| View-over-view | output deltas of the source view are input deltas of the dependent view, propagated in dependency order within the same transaction | dependency DAG (FR-G) |

Multi-row transactions (filtered updates, merges touching several documents) apply per-document
deltas **sequentially** against the successively-updated state (the standard sequencing that
avoids double-counting the bilinear join term).

Not maintainable — no delta rule exists or is permitted (rejected at opt-in, FR-A4): Lens
transforms (D10), `_version`/CID/time-travel selections, sources with DAC policy (§10), and any
query construct the classifier cannot prove into the table above.

---

## 6. Validated Current-System Context (binding constraints)

Facts the design must accommodate; each was verified against the tree (Appendix B has the
corrections this validation forced on the research docs).

**CON-1 — The write path has exactly the right hook, and it is the only complete one.**
Secondary-index maintenance runs in-transaction on every effective-state change, with old+new
values:
- update: `save()` calls `updateIndexedDoc` *before* CRDT writes, fetching the old doc
  (`internal/db/document.go:470-475`, `internal/db/collection_index.go:89-114`);
- create: `addDocToIndex` after write, same txn (`internal/db/document.go:243`);
- delete: `deleteIndexedDocWithID` re-fetches values pre-tombstone (`internal/db/document_delete.go:173`);
- filtered update/delete: same per-document paths;
- **P2P merge:** `executeMerge` snapshots old docs, applies CRDT merge, then calls
  `syncIndexedDoc(docID, col, oldDoc)` inside the merge txn with old/new dispatch to
  update/add/delete (`internal/db/merge.go:112-117`, `merge.go:760-781`).
The registry shape is `collection.indexes []client.CollectionIndex` with
`Save/Update(old,new)/Delete` (`client/index.go:50-63`) — precisely the old/new per-document hook
IVM needs (D4).

**CON-2 — Old values do not survive commit (except for deletes).** LWW merge overwrites datastore
value keys in place; field blocks store new values only; composite blocks carry no field values.
Post-commit, an update's old row is recoverable only via DAG traversal of prior heads (expensive)
or from IVM's own maintained state. Deletes relocate field values under deleted-flag keys
(`internal/core/crdt/composite.go:156-213`), so they remain readable. This is the decisive
argument for in-txn capture (D1/D4) — and it means any *asynchronous* future mode must source old
rows from IVM's own arrangements, not from the store.

**CON-3 — The event bus is not a change-capture substrate.** In-memory only; no replay after
restart; a full subscriber buffer (100) blocks the single dispatch goroutine for *all* subscribers
and, once the 100k command buffer fills, blocks `Publish` — which runs inside `txn.OnSuccess`
during `Commit` (`event/channel_bus.go:66,79-88,169-178`, `internal/db/db.go:60-63`).
`event.Update` carries no old values, no changed-field list, no op kind, no txn identity
(`event/event.go:83-102`). Update events are not emitted at all on the `SyncDocuments` /
`SyncBranchableCollection` paths, and the `IsRelay` update carries the remote block verbatim even
when local CRDT resolution kept different values (`internal/db/p2p/p2p.go:677-690`). The bus
remains fine for *notifications about* IVM (status, telemetry, future subscriptions) — never for
correctness.

**CON-4 — Transactions are optimistic with size limits.** Merge retries on `ErrTxnConflict`
(`internal/db/merge.go:63-73`); truncate bypasses transactions because of store-level txn size
limits (`internal/db/collection_truncate.go:112-122`). Consequences: (a) in-txn maintenance
enlarges write/conflict footprints — concurrent writers touching the same aggregate/group state
will conflict where they previously did not; (b) backfill/rebuild cannot be a single transaction
and needs a batched, resumable protocol (the index subsystem already has one:
`internal/db/index_backfill.go` watermarked batches, `internal/db/index_recovery.go` startup
recovery).

**CON-5 — View definitions are nearly unvalidated and freely patchable.** `addView` accepts
anything the query parser accepts (`internal/db/view.go:36-111`); view queries can be edited via
collection patch after creation (`tests/integration/collection_version/updates/replace/query_source_query_test.go`);
only presence/absence of `Query` is frozen (`internal/db/definition_validation.go:469-471`).
Aggregates/order/limit/similarity in view queries are accepted today but have no integration-test
coverage. IVM must add real validation at opt-in and re-validation + rebuild on patch.

**CON-6 — View-over-view exists with no dependency management.** Planner recursion supports it
(`TestView_SimpleViewOfView`); refresh order is ascending VersionID — effectively arbitrary — so
stale source caches can propagate into dependents today. There is no dependency graph, no
topological ordering, no cycle detection (only relation-traversal cycle guards).

**CON-7 — Lifecycle edges are sharp.** Deleting a collection version with cached view rows fails
(`internal/db/description/collection_store.go:327-340`, cached rows count as documents);
dematerializing a populated view is blocked (`definition_validation.go:1330`); there is no
`DropView` — removal is a collection patch. IVM auxiliary state must be woven into these flows
(created, counted or exempted, and disposed of, deliberately).

**CON-8 — Relations are 1:1 and 1:N only** (no many-to-many; `docs/website/guides/schema-relationship.md`).
Join maintenance therefore always has an FK side with at-most-one parent — the cheap case from the
FK-aware IVM literature. Relation joins in plans assume `scanNode` children; views are never join
targets today (`internal/planner/select.go:471-478` embeds view sub-objects instead) — view-over-view
deltas flow through IVM's own dependency propagation (FR-G), not through planner joins.

**CON-9 — The read path is already two-phase.** `viewNode` dispatches materialized →
`cachedViewFetcher` (raw prefix scan, no filter/order/limit — the `selectNode` above filters;
`internal/planner/view.go:33-52,189-243`) vs. non-materialized → re-planned stored query (+ lens).
IVM replaces the fetcher's underlying state and adds definitional-order/limit serving semantics
(D9) without changing this dispatch shape.

**CON-10 — Counter CRDT fields** flow through `save()` with the *increment* as the delta; the
merged new total is derived from the stored old value (`internal/core/crdt/counter.go:227-233`).
In-txn capture sees consistent old/new; counters cannot back secondary indexes
(`internal/db/index.go:98-100`) but may appear in IVM state as values or keys of IVM-internal
arrangements.

**CON-11 — The integration-test harness auto-refreshes materialized views before every request**
unless `DoNotRefreshViews` is set (`tests/action/request.go:124-129`), and view type is a global
multiplier (`DEFRA_VIEW_TYPE`). As-is, the harness would *mask* incremental freshness; the test
plan must account for this (§11).

**CON-12 — Lazy Lens migrations mutate documents during reads** (`internal/lens/fetcher.go:292`
writes migrated results back to the datastore at fetch time). Any write path that changes
effective document state outside `save()`/merge must either be routed through IVM capture or
proven not to change view-relevant logical rows. This one is currently unproven either way —
tracked as OQ-2.

---

## 7. Target Architecture (requirements level)

Nine components. Boundaries are binding; internals are design space.

```
                       ┌────────────────────────────────────────────────┐
  AddView / patch ───► │ (1) Classifier: maintainable? reason if not    │
                       │ (2) Compiler: mapper.Select ─► maintenance      │
                       │     graph + state descriptors + stable-key plan │
                       └───────────────┬────────────────────────────────┘
                                       │ compiled program + metadata (persisted)
   write txn (local save/delete,       ▼
   filtered ops, merge)        ┌──────────────────┐   deltas    ┌──────────────────────┐
  ────────────────────────────►│ (3) Change        │───────────►│ (4) Maintenance       │
   old+new doc pairs, in-txn   │     Capture hook  │  (per doc,  │     Executor          │
                               └──────────────────┘  sequenced) │  delta operators over  │
                                                                │  auxiliary state       │
                                                                └──────┬───────────────┘
                                        (5) IVM State Store (datastore,│ same txn
                                         stable keys: view rows, joins,▼
                                         groups, support counts,  ┌──────────────┐
                                         dependency index, meta)  │ view rows +  │
                                                                  │ aux state    │
                                                                  └──────┬───────┘
   read (query on view) ──► (8) Read path: fetcher over view rows ──────┘
                             + definitional order/limit serving + render (DocumentMapping)
   lifecycle (create/patch/drop/truncate/restart) ──► (6) Backfill & Rebuild engine
   view-over-view ──► (7) Dependency manager (DAG, topo order, cycles)
   everything ──► (9) Status & Observability (state machine, explain, metrics)
```

1. **Incrementalizability Classifier** — decides membership in the supported subset (Appendix A)
   from the mapped query; produces the machine-readable rejection reason (FR-A4).
2. **IVM Compiler** — per D5. Output persists beside the collection-version metadata: operator
   graph, auxiliary-state schema, stable-key strategy, source-dependency set (collections +
   fields + relations), compiled-program version.
3. **Change Capture** — per D4/CON-1: a maintainer registered at the index-maintenance call sites
   (local save, delete, filtered ops, merge), receiving `(collection, oldDoc?, newDoc?)` in-txn.
   Constructs consolidated logical-row deltas (no-op when depended-on fields are unchanged).
4. **Maintenance Executor** — runs the compiled graph over the delta, reading/writing auxiliary
   state and view rows in the same transaction; propagates to dependent views in DAG order.
5. **IVM State Store** — new key types in the datastore namespace following existing key/encoding
   conventions (`internal/keys/`, `internal/encoding/field_value.go`), collection-scoped so
   existing locking applies. Holds: view rows (stable keys, versioned encoding — D8), join
   arrangements, group/aggregate accumulators, support counts, reverse-dependency entries
   (source doc → affected view keys), and per-view metadata (status, program version, watermark).
6. **Backfill & Rebuild Engine** — batched, resumable, watermark-based population using the
   snapshot planner, modeled on index backfill (CON-4); handles create, definition patch, repair,
   and source-schema-change rebuilds with exactly-once contribution semantics (FR-F2).
7. **Dependency Manager** — the persisted view-dependency DAG (FR-G): registration, topological
   maintenance order, cycle rejection, invalidation cascade on patches.
8. **Read Path** — maintained-view fetcher over stable-keyed rows; applies definitional
   order/limit at serve time (D9); renders nested output via `DocumentMapping` (D11); preserves
   the `viewNode` dispatch shape (CON-9).
9. **Status & Observability** — per-view lifecycle state machine, explain integration, metrics
   (§FR-I).

---

## 8. Functional Requirements

### A — Definition & API surface

- **FR-A1.** A view definition gains an explicit maintenance mode with at least
  `manual` (today's behavior; default) and `incremental`. Exact surface (directive argument on
  `@materialized`, new directive, or `QuerySource` field) is a design decision; it must be
  expressible in SDL, persist in `CollectionVersion`, and round-trip through collection
  patches and introspection.
- **FR-A2.** `incremental` requires materialization. Combinations with non-materialized views are
  rejected.
- **FR-A3.** Opt-in triggers classification (component 1) at `AddView`/patch time. Acceptance
  compiles and persists the maintenance program and schedules backfill (FR-F1).
- **FR-A4.** Rejection returns a structured, machine-readable reason identifying the offending
  construct(s) (e.g. `lens_transform`, `time_travel`, `policied_source`, `unsupported_aggregate`),
  following the two-tier error convention. The same reasons are introspectable afterwards (FR-I2).
- **FR-A5.** Patching an incremental view's query re-runs classification; an accepted patch
  recompiles and triggers rebuild (FR-F4); a rejected patch fails the patch operation atomically.
- **FR-A6.** Patching a *source* collection re-validates dependents: changes that alter a
  depended-on field's type/existence or the relation structure either fail validation or force
  dependent rebuild — never silent corruption (closes the positional-drift hazard, D8/CON-5).
- **FR-A7.** All existing view behavior for non-opted-in views is unchanged, including
  `RefreshViews`. `RefreshViews` on an incremental view is a no-op success (it is never stale) —
  or an explicit repair trigger; pick one in design and document it.

### B — Change capture

- **FR-B1.** Capture runs in-transaction at every effective-state change site enumerated in CON-1
  (local create/update/delete, filtered mutations, `executeMerge` for both doc and
  branchable-collection merges, doc-sync merge paths). Adding a future write path without capture
  must be structurally hard (single registry, shared with index maintenance).
- **FR-B2.** Capture receives old and new document states sufficient to build the logical-row
  delta for every dependent view's depended-on fields. For merges, "old" is the pre-merge
  effective state and "new" the post-merge effective state (the `syncIndexedDoc` pattern), so
  CRDT resolution is already folded in — satisfying INV-2's order-independence.
- **FR-B3.** Routing is by dependency index, not enumeration: a write to collection C consults a
  persisted map C → dependent maintenance programs (+ field-level pruning) so collections with no
  dependents pay only a lookup.
- **FR-B4.** Field-level no-op elision: if no depended-on field changed, maintenance for that view
  performs no state writes (mirrors `isUpdatingIndexedFields`, `internal/db/index.go:519`).
- **FR-B5.** Multi-document transactions apply per-document deltas sequentially (§5.3) within the
  txn; maintenance failures fail the transaction (atomicity of INV-1). There is no partial-apply
  state.

### C — Maintainable subset & operator semantics

- **FR-C1.** The classifier implements the support matrix of Appendix A; the executor implements
  the delta rules of §5.3. Every accepted construct must have oracle-equivalence tests (§11).
- **FR-C2.** Single-collection projection + filter views maintain with zero auxiliary state beyond
  the view rows themselves (keyed by source DocID).
- **FR-C3.** Relation traversal (1:1, 1:N, nested to arbitrary permitted depth) maintains via join
  arrangements in both directions, including **relation re-targeting** (FK value change must
  retract from the old parent's rendering and assert into the new parent's).
- **FR-C4.** Inline and grouped `_count`/`_sum`/`_avg` maintain additively with per-key
  accumulators; `_avg` via sum+count decomposition.
- **FR-C5.** `_min`/`_max` maintain per §5.3; deletions of the current extremum must not degrade
  beyond the affected group.
- **FR-C6.** `groupBy` maintains group appearance/disappearance by support count; `_group` member
  arrays render from maintained membership state.
- **FR-C7.** Views with definitional `order`/`limit`/`offset` are accepted with serving-time
  semantics (D9). The classifier must surface (in status/explain) that maintained state is the
  unlimited result; the read path must honor definitional ordering before limiting so results
  match the oracle exactly.
- **FR-C8.** Row-local computed constructs that are pure functions of the row (aliases, embedded
  `SIMILARITY` against a constant vector) are maintained as maps. (Corrects the research docs'
  "similarity = hard" classification — with a constant vector it is row-local and linear;
  see Appendix B item 10.)
- **FR-C9.** Rejected constructs (initial contract): Lens transforms (D10); `_version`/CID/
  time-travel selections; sources bearing DAC policy (§10); any construct absent from Appendix A.
  Rejection is at opt-in (G5), never a runtime surprise.
- **FR-C10.** Views over branchable collections are supported: capture keys off effective
  per-document state changes, which branchable merges also produce.

### D — State model & storage

- **FR-D1.** Every maintained relation (view rows and every auxiliary structure) is keyed by a
  **stable key** derived from provenance per the compiled key strategy: source DocID (simple),
  composite provenance keys (join paths), group-key tuples (grouped), plus the encoded key
  strategy version. Keys use the existing order-preserving field-value encoding.
- **FR-D2.** Row/state values are self-describing or version-tagged such that a
  definition/mapping change can never misread old state (D8). Unreadable-version state ⇒ rebuild
  required, detected, and reported — never silently misrendered. Per-view metadata additionally
  records a **compiled-program fingerprint**: maintenance programs are recompiled deterministically
  from the persisted definition at load (the compiled graph itself is not persisted), and a
  fingerprint mismatch between stored state and the loaded program is a rebuild trigger (FR-F4).
- **FR-D3.** Support counts/weights are stored wherever a row's presence is not a pure function of
  a single source doc (join results, group membership, distinct-style dedup).
- **FR-D4.** A reverse-dependency index (source doc key → dependent state keys) exists wherever
  needed to make deletes/updates O(affected state) — notably join fan-out and group membership.
- **FR-D5.** State keys are collection-scoped (participate in collection locking) and enumerable
  by prefix for disposal (FR-F5) and audit (FR-I4).
- **FR-D6.** Arrangements may be shared across views of the same collection when key-compatible
  (design option, not required); the state schema must not preclude it.
- **FR-D7.** Existing secondary indexes may serve as read-side lookup accelerators during
  maintenance, but IVM correctness must not depend on user-managed indexes existing (users can
  drop them; counter fields can't be indexed — CON-10).
- **FR-D8 (state residency).** All state participating in INV-1 — view rows, arrangements,
  accumulators, support counts, lifecycle/watermark metadata — lives in the store and is read and
  written exclusively through the active transaction. **No IVM state may outlive a transaction in
  process memory**, and no write-back/in-memory caching layer over IVM state is permitted:
  concurrent optimistic transactions would observe uncommitted increments or require
  application-level rollback — i.e., reimplementing the store's snapshot isolation. Read
  performance relies on the store's own caching. Permitted in memory: compiled maintenance
  programs and the collection→dependents routing index (both deterministic caches over persisted
  definitions, rebuilt at load), and transaction-scoped scratch (delta batches, intermediate
  operator outputs), which an abort discards with zero cleanup. See
  `ENGINE_DESIGN_NOTES.md` §5 for the full residency inventory.

### E — Read path

- **FR-E1.** Reads of an `active` incremental view serve exclusively from maintained state —
  no query-time fallback to source re-execution (that would violate G5's honesty by hiding
  breakage; unreadable state is an error + repair path, FR-F6).
- **FR-E2.** Read semantics equal the oracle per INV-1, including definitional ordering (FR-C7)
  and nested rendering (D11). User-query-level filter/order/limit on top of the view continue to
  apply above the fetcher (CON-9).
- **FR-E3.** Reads within the writing transaction observe the maintained state as of that
  transaction (read-your-writes inside the txn), consistent with how index reads behave in-txn.

### F — Lifecycle, backfill, recovery

- **FR-F1.** Opt-in acceptance schedules backfill via the snapshot planner in batched, resumable
  transactions (CON-4), with the live capture hook active from registration.
- **FR-F2.** The backfill/live handoff guarantees **exactly-once contribution** per source
  document (a watermark or equivalent protocol; note that keyed row upserts are idempotent but
  accumulator state is not — the protocol must cover both).
- **FR-F3.** Per-view lifecycle state machine, persisted:
  `building → active → (degraded | rebuilding) → active`, plus `dropping`. Reads during
  `building`/`rebuilding` behave as the pre-IVM view would (non-materialized evaluation or a
  defined "not ready" error — design choice, documented); reads during `degraded` fail with the
  degradation reason. Startup recovery resumes interrupted builds/drops
  (precedent: `internal/db/index_recovery.go`).
- **FR-F4.** Rebuild triggers: view-query patch (FR-A5), source-schema invalidation (FR-A6),
  state-version mismatch (FR-D2), explicit repair API, corruption detection. Rebuild = dispose +
  backfill under the same exactly-once protocol.
- **FR-F5.** Disposal: dropping a view, dematerializing, truncating, or removing opt-in must
  remove *all* IVM state (rows + auxiliary + metadata + dependency entries). The CON-7 lifecycle
  checks must be extended deliberately: define whether auxiliary state counts as "documents" for
  the delete-with-docs guard, and ensure truncate covers auxiliary prefixes.
- **FR-F6.** A repair operation exists (API-level) that verifies and/or rebuilds a view's state
  against the oracle; `degraded` status directs users to it.

### G — View-over-view dependencies

- **FR-G1.** A persisted dependency DAG over maintained views (and their base sources) exists;
  maintenance propagates deltas topologically within the transaction (D1 applies transitively).
- **FR-G2.** Cycles are rejected at definition time.
- **FR-G3.** An incremental view over a *manual* materialized view is rejected (its input is
  stale by definition) — or explicitly specified otherwise in design. An incremental view over a
  non-materialized view is classified against the *composed* query.
- **FR-G4.** Dependent lifecycle coupling: rebuild/degradation of a source view cascades
  (dependents cannot be `active` while a source is not).

### H — P2P, CRDT, convergence

- **FR-H1.** Merge transactions maintain views in-txn (CON-1 pattern); merge-retry on
  `ErrTxnConflict` re-runs maintenance idempotently because the whole txn re-executes.
- **FR-H2.** IVM state is never replicated (D6); collection-definition sync continues to force
  synced views non-materialized locally; a peer opting in locally builds its own state.
- **FR-H3.** Convergence tests enforce INV-2 across delivery orders, concurrent branches, and
  branchable-collection merges.
- **FR-H4.** Maintenance must not publish to, block on, or otherwise couple with the event bus in
  the write path (CON-3). Optional post-commit notifications (e.g. for future subscriptions) must
  be fire-and-forget.

### I — Observability & operability

- **FR-I1.** `explain` (simple + debug) reports for view plan nodes: maintenance mode, lifecycle
  status, and (debug) state/key statistics. (Today `viewNode`/`cachedViewFetcher`/`lensNode` are
  not explainable at all — this gap gets closed for maintained views.)
- **FR-I2.** A status API exposes per-view: mode, lifecycle state, rejection/degradation reasons,
  program version, backfill progress, state size estimate, last-maintenance cost stats.
- **FR-I3.** Metrics: per-view maintenance latency contribution to write txns, delta sizes, state
  size, rebuild counts, conflict-retry counts attributable to IVM state.
- **FR-I4.** A debug facility can enumerate/dump a view's state and verify it against the oracle
  (foundation for FR-F6 and for test tooling).

---

## 9. Non-Functional Requirements

- **NFR-1 (write-path budget).** For a single-document write with `k` dependent simple
  (projection/filter) views, maintenance overhead is O(k) point operations — the same order as
  `k` secondary indexes. For join/aggregate views, overhead is bounded by affected-state lookups
  (arrangement point reads + affected rows), never by view or collection cardinality. The
  implementation plan must include benchmarks enforcing this shape.
- **NFR-2 (contention).** In-txn maintenance widens optimistic-conflict windows (CON-4),
  concentrated on hot aggregate/group keys. The design must name its mitigation (state sharding,
  key layout, serialization via existing collection locks, and/or documented retry guidance) and
  the tests must cover concurrent-writer conflict behavior. This is the primary systemic risk of
  D1 — it is accepted, not ignored.
- **NFR-3 (memory).** Maintenance is streaming per delta; no operation may require materializing
  an entire collection or view in memory (backfill batches included).
- **NFR-4 (state overhead).** Auxiliary state per operator follows Appendix A's size bounds;
  status API exposes actuals (FR-I2). No unbounded growth without a corresponding live row
  (support-count GC at zero).
- **NFR-5 (crash safety).** No recovery scanning or reconciliation in steady state — atomicity of
  D1 is the mechanism. Only interrupted *lifecycle* operations (build/rebuild/drop) need startup
  recovery (FR-F3).
- **NFR-6 (compatibility).** No behavior change for existing views, collections, replication, or
  the test matrix when IVM is not opted into. New key types must not collide with existing
  prefixes across `s/d/h/b/p/e` namespaces (`internal/datastore/multi.go:29-34`).
- **NFR-7 (portability).** Works across all supported store backends (Badger, memory; LevelDB
  caveats mirror existing view support — views/refresh are currently skipped on LevelDB in tests,
  `tests/integration/utils.go:2411`).
- **NFR-8 (pure Go).** The IVM engine is pure Go — no cgo/FFI dependencies. DefraDB ships a
  first-class `GOOS=js`/wasm client build (`js/` package, `event/event_target_bus.go`); the
  engine must compile and behave identically on it. (This also structurally rules out embedding
  external IVM runtimes — see `ENGINE_DESIGN_NOTES.md` §1 for the build-vs-buy analysis.)

---

## 10. Security & Access Control

- **SEC-1.** Materialized-view-with-policy remains rejected (existing validator). Additionally,
  incremental opt-in is rejected when any **source** collection (transitively, through
  view-over-view) carries DAC policy — maintenance runs in writer transactions where
  reader-identity filtering is impossible, so policied sources would leak through shared state.
  This tightens an ambiguity that exists today (manual refresh caches whatever the refreshing
  identity could read); requirements here choose the conservative boundary. Revisit alongside a
  dedicated authorized-views design.
- **SEC-2.** Node-level ACP: maintenance is an internal function of the write it extends and
  needs no separate node permission; lifecycle APIs (repair, status) get node-ACP gates parallel
  to `NodeRefreshViewPerm`.
- **SEC-3.** IVM state lives in the datastore with the same protection level as materialized
  field values (block-level encryption does not cover datastore values today); view state must be
  included in purge (`PurgeName`) and truncate flows.

---

## 11. Testing & Verification Requirements

- **T-1 (oracle equivalence).** Every supported construct: after arbitrary mutation sequences,
  maintained results ≡ full-recompute results (INV-1). Deterministic cases in the action
  framework, plus randomized/property-based mutation sequences against the oracle.
- **T-2 (harness changes).** A new view-type multiplier value (incremental) alongside
  `DEFRA_VIEW_TYPE`'s cacheless/materialized; incremental runs must set `DoNotRefreshViews` (or
  the harness must skip auto-refresh for incremental views) so freshness is actually exercised
  (CON-11). Existing view tests must pass under the incremental multiplier for supported shapes.
- **T-3 (coverage debt).** Aggregates, groupBy, order/limit, and similarity in view queries have
  **zero** integration coverage today (validated). The supported-subset contract requires
  oracle-backed tests for each before it can be claimed — including for the *manual* path where
  behavior is currently undefined-by-omission.
- **T-4 (write paths).** Per-path maintenance tests: create/update/delete, filtered ops, upsert,
  relation re-targeting, counter fields, branchable collections, P2P merge (including concurrent
  branches and delivery-order permutations — INV-2), doc-sync path.
- **T-5 (lifecycle).** Build-under-load (concurrent writes during backfill; exactly-once), restart
  during build/rebuild/drop (`Restart` action), patch-triggered rebuilds, disposal completeness
  (no orphaned keys), degraded-state read behavior.
- **T-6 (contention & performance).** Concurrent-writer conflict tests on shared aggregate state;
  benchmarks demonstrating NFR-1 scaling (delta-proportional vs collection-size-proportional) and
  measuring write-latency overhead per dependent view.

---

## 12. Open Questions (tracked, non-blocking)

- **OQ-1.** Exact API surface for the maintenance mode (directive vs `QuerySource` field) and
  whether `RefreshViews` on an incremental view is no-op or repair (FR-A7). Design-doc decision.
- **OQ-2.** Lazy Lens migrations mutating documents at read time (CON-12): confirm whether those
  writes re-enter `save()`/capture; if not, either route them through capture or exclude
  migration-bearing source collections from opt-in. Must be resolved during design.
- **OQ-3.** `building`-state read behavior (FR-F3): fallback to on-demand evaluation vs "not
  ready" error. UX decision with performance implications for large sources.
- **OQ-4.** Whether IVM auxiliary state counts as "documents" for the delete-with-docs guard
  (FR-F5) — needs a deliberate answer to avoid un-deletable views.
- **OQ-5.** Contention mitigation choice for hot aggregate keys (NFR-2): sharded accumulators vs
  collection-lock serialization vs documented retry. Benchmark-driven design decision.
- **OQ-6.** Ordered serving state for definitional order/limit (D9 optimization): ship read-time
  sort first; decide the trigger/threshold for maintaining ordered indexes later.

---

## Appendix A — Support Matrix & Auxiliary State Contract

Classification for the opt-in contract (G5). "State" bounds are per view unless noted.
`|rows|` = maintained result cardinality; `|src|` = source rows contributing.

| Construct | Class | Delta cost per source-doc change | Auxiliary state |
|---|---|---|---|
| Projection, aliases, row-local computed fields (incl. constant-vector `SIMILARITY`) | Supported | O(1) row upsert | none |
| Filter (any level) | Supported | O(1) (old/new predicate eval) | none |
| 1:1 relation traversal | Supported | O(1) point lookups both directions | parent/child arrangements: O(\|src\|) |
| 1:N relation traversal (nested arrays) | Supported | O(affected parent rows) | arrangements + reverse deps: O(\|src\|) |
| Inline `_count`/`_sum`/`_avg` | Supported | O(1) per affected parent | count+sum per parent: O(\|rows\|) |
| `groupBy` + `_count`/`_sum`/`_avg` | Supported | O(1) per affected group | accumulators + support: O(\|groups\|) |
| `_group` member rendering | Supported | O(1) membership ops | member key sets: O(\|src\|) |
| `_min`/`_max` | Supported (costed) | O(log g) or O(g) on extremum delete | per-group multiset: O(\|src\|) |
| Definitional `order` (no limit) | Supported (serving-time, D9) | none at write | none (read-time sort O(\|rows\| log \|rows\|)) |
| Definitional `order`+`limit`/`offset` | Supported (serving-time; surfaced cost) | none at write | state is unlimited result: O(\|unlimited\|) — surfaced in status |
| View-over-view (maintained sources) | Supported | propagation in DAG order | dependency DAG entries |
| Branchable-collection sources | Supported | as underlying ops | none extra |
| Counter-field sources | Supported | as underlying ops | none extra |
| Lens transform in view | **Rejected** (`lens_transform`) | — | — |
| `_version` / CID / time-travel selections | **Rejected** (`time_travel`) | — | — |
| DAC-policied source (transitive) | **Rejected** (`policied_source`) | — | — |
| Incremental view over manual materialized view | **Rejected** (`stale_source`) (FR-G3) | — | — |
| Anything not classifiable above | **Rejected** (`unsupported:<construct>`) | — | — |

Notes: DefraDB has no SQL `DISTINCT`/`UNION`/outer-join surface, and no many-to-many relations
(CON-8) — the classically hard SQL cases either don't arise or arise only in the bounded 1:N
optional-relation form (absent child ⇒ empty array/null, maintained by support counts). This
materially shrinks the problem relative to SQL IVM.

## Appendix B — Corrections to the Research Docs (validated)

Where this document contradicts the research notes, this appendix is authoritative; all items
were verified against the tree on 2026-07-01.

1. **Event bus** — `IVM_RESEARCH_CLAUDE.md` describes `Publish` as non-blocking with 100-buffered
   subscribers (implying lossy). Reality: lossless but **blocking** — a full subscriber channel
   stalls the single dispatch goroutine for all subscribers; a full 100k command buffer blocks
   `Publish` inside `Commit` (`event/channel_bus.go:66,169-178`). Worse for IVM than lossy: it
   couples correctness *and* liveness. Reinforces D4.
2. **Event coverage** — Update events are *not* emitted on `SyncDocuments`/
   `SyncBranchableCollection` merge paths (only `MergeComplete` is), and one edge case can emit an
   `IsRelay` update with no committed merge (retry exhaustion). Bus-triggered IVM would have
   correctness holes.
3. **Relay events ≠ effective state** — the `IsRelay` update carries the remote block verbatim
   (`internal/db/p2p/p2p.go:677-690`); local CRDT resolution may have kept different values.
   `IVM_RESEARCH_CLAUDE.md` §4.5's "IVM sees only post-resolution state" is true only for
   in-txn capture, which is what D1/D4 adopt.
4. **Merge precedent** — none of the docs noted that `executeMerge` already performs old/new
   index maintenance in-txn (`merge.go:112-117,760-781`). This is the strongest single piece of
   evidence that D1 is implementable across all write paths.
5. **buildViewCache "global mutation"** — `IVM_RESEARCH_CODEX.md` flags the temporary
   dematerialize as a global-state hazard. Validated: it is transaction-scoped (per-txn
   description cache) and never commits. The *real* atomicity hole is truncate bypassing the txn
   (CON-4).
6. **pg_ivm outer joins** — `IVM_RESEARCH_CLAUDE.md` lists outer joins as unsupported; outdated.
   pg_ivm 1.13+ supports inner *and* outer joins (equijoin-only, with restrictions)
   ([release note](https://www.postgresql.org/about/news/pg_ivm-113-released-3159/),
   [repo](https://github.com/sraoss/pg_ivm)). `IVM_RESEARCH_CODEX_2.md` is correct.
7. **Store namespaces** — six, not five: `s/d/h/b/p/e` (`internal/datastore/multi.go:29-34`).
8. **View-over-view refresh order** — worse than the docs state: order is ascending VersionID,
   so manual refresh can propagate stale source caches into dependents *today*. Motivates FR-G.
9. **View query validation** — effectively absent (anything parseable is accepted; queries are
   patchable post-creation). None of the docs stated how permissive this is; FR-A5/A6 and CON-5
   respond.
10. **Similarity** — classified "hard/likely later" by the CODEX docs without analysis. With a
    constant query vector it is a pure row-local map — trivially maintainable (FR-C8). Views get
    `SIMILARITY` by schema construction already, though untested (T-3).
11. **Deleted docs retain field values** under deleted-flag keys (`composite.go:156-213`) —
    old rows for deletes are recoverable post-commit; only *update* old-values vanish (CON-2).
    None of the docs made this distinction.
12. **No many-to-many relations** in DefraDB — the docs' many-to-many/cyclic-join concerns
    (IVM-ε, triangle queries) are not reachable through today's relation model (CON-8).
13. **Test harness auto-refresh** — confirmed, with the `DoNotRefreshViews` escape and
    `DEFRA_VIEW_TYPE` multiplier; without harness changes, IVM freshness would be untested
    (CON-11, T-2).

## Appendix C — Glossary

- **Logical row** — projection of a document onto a view's depended-on fields + identity (§5.1).
- **Delta / Z-set** — finite set of (row, signed weight) pairs; the unit of change (D3).
- **Arrangement** — persisted, keyed lookup state over a relation, used to probe the non-changing
  side of joins (differential-dataflow term).
- **Support count** — number of independent derivations of a state row; row is live iff > 0.
- **Stable key** — provenance-derived state key that survives unrelated inserts/deletes (D8).
- **Backfill / handoff** — initial population from a snapshot, and the protocol ensuring
  exactly-once contribution when live maintenance runs concurrently (FR-F2).
- **Oracle** — full recomputation via the snapshot planner; the definition of correct (G3).
- **Maintenance program** — the compiled per-view delta-operator graph + state descriptors (D5).

## Appendix D — References

Primary literature (per the research docs, which contain the full annotated survey):
DBSP ([VLDB 2023](https://www.vldb.org/pvldb/vol16/p1601-budiu.pdf)); Differential Dataflow
(CIDR 2013); DBToaster (VLDB J. 2014); F-IVM (VLDB J. 2023); OpenIVM (arXiv 2404.16486);
"Recent Increments in IVM" survey (arXiv 2404.17679); FK-aware IVM (Amazon Science); Noria
(OSDI'18); Mumick, nested-model view maintenance. Production references: pg_ivm, Materialize,
Feldera, RisingWave, Flink dynamic tables, Snowflake dynamic tables, Databricks MVs, BigQuery
MVs, Oracle fast refresh — see `IVM_RESEARCH_CODEX_2.md` §Concrete Systems for the comparative
analysis and `IVM_RESEARCH_LINKS.md` for the link index.

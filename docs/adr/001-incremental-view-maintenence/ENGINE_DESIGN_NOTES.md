# ADR 001 Addendum — IVM Engine Design Notes

Status: Design notes (input to the implementation plan)
Date: 2026-07-01
Relationship: subordinate to `REQUIREMENTS.md` (binding decisions D1–D11, FR/NFR numbering
referenced throughout). This document records the build-vs-buy analysis, the relationship of the
DefraDB engine to differential dataflow / DBSP, the concrete engine shape, and the state-residency
model. It exists so the implementation plan inherits this reasoning instead of re-deriving it.

---

## 1. Build vs Buy

### 1.1 Decomposition

Under the REQUIREMENTS architecture, the engine decomposes into roughly:

- **~80% DefraDB-specific integration** — the compiler from `mapper.Select` (D5), the classifier,
  write-path capture at the index-maintainer sites (D4/CON-1), the corekv state schema, lifecycle/
  backfill/recovery (FR-F), dependency management (FR-G), and the read/render path.
- **~20% delta algebra** — the operators implementing the §5.3 delta rules. This part is
  mechanically specified by the literature: each operator is tens to low-hundreds of lines over
  KV state.

External frameworks offer only the algebra plus a runtime; the algebra is the cheap part, and the
runtime is the part our constraints forbid.

### 1.2 The structural disqualifier: state ownership

Every credible external IVM engine — timely/differential dataflow, the DBSP crate (Feldera's
engine), Materialize, RisingWave, ReadySet (Noria's successor) — **owns its own state and
scheduling**. INV-1 requires view state to commit atomically inside the same corekv/Badger
transaction as the base write (D1). A foreign engine's operator state cannot be written through
our transaction; it becomes a second source of truth requiring WAL/2PC-style reconciliation —
i.e., reimplementing exactly the crash consistency D1 gives us for free, while keeping the
foreign runtime. Worst of both.

Secondary disqualifiers, each independently sufficient:

- **Capture locality.** Old/new document pairs are born in Go, inside our write transaction
  (CON-1/CON-2). Shipping them across an FFI boundary per delta inverts the cost model.
- **Build matrix.** DefraDB ships a first-class `GOOS=js`/wasm build (`js/` package,
  `event/event_target_bus.go`). cgo breaks it outright; a second pure-Go implementation would be
  required anyway, at which point the FFI bought nothing. Now normative as NFR-8.
- **Precedent.** The project's one FFI-adjacent dependency (Lens via `host-go`) is deliberately
  held behind a runtime abstraction with pure-Go alternatives.
- **Frontend mismatch.** These engines speak SQL or Rust-constructed circuits; our compiler input
  is `mapper.Select`/`DocumentMapping`. Feldera's SQL frontend emits Rust source — a build
  pipeline, not a library call.

The FFI question is therefore not "is the call overhead acceptable" — it fails earlier, on
transactional state ownership and the build matrix.

### 1.3 Ecosystem survey result (verified mid-2026)

No maintained Go-native IVM or differential-dataflow library exists. Adjacent options examined
and rejected: `go-incr` (Jane Street Incremental port — real and well-built, but node-granular
self-adjusting recomputation with in-memory state and no transaction integration: wrong
granularity and wrong state model for relational deltas); `dida` (Zig, explicitly experimental);
pg_ivm (inseparable from PostgreSQL's trigger/executor internals — design reference only).

**Verdict: bespoke engine over in-repo primitives.** Most of the substrate already exists in
DefraDB: the index-maintainer registry is the capture hook, `internal/keys` +
`internal/encoding/field_value.go` provide order-preserving arrangement keys, index backfill/
recovery is the lifecycle template, `connor` evaluates predicates on old/new rows, and the
snapshot planner is the oracle (G3).

---

## 2. Relationship to Differential Dataflow: why a port fails, what a redesign keeps

### 2.1 Why "translate the subset we need" is the wrong model

Timely/DD's architectural pillars are not strippable features — every operator's implementation
is written against them:

1. **Progress tracking** (capabilities, frontiers, pointstamps, path summaries) — roughly half of
   timely's complexity; all stateful-operator correctness is phrased as "when the frontier passes
   t…".
2. **Multi-versioned traces** (arrangements as spines of immutable sorted batches, LSM-style
   merging, cursors, lazy compaction as frontiers advance) — every join and reduce is cursor
   alignment over these spines.
3. **Partially-ordered timestamps** (product timestamps for nested iteration scopes; DD's
   `reduce` reconstructs per-key history at all "interesting times" — famously the hardest code
   in the codebase).

Our constraints don't shrink these pillars; they **nullify** them. Removing them means rewriting
every operator against different time and state abstractions — a new engine that cites DD's
semantics, not a port. (Rust idioms — trait generics as zero-cost abstractions, `Rc`-shared
immutable batches, abomonation serialization — don't transplant to Go regardless.)

### 2.2 Collapse table

| DD/timely architecture | Fate in the DefraDB engine | Why |
|---|---|---|
| Progress tracking, capabilities, frontiers | **Deleted.** "Frontier passed t" ≡ "the transaction is committing" | Time is the txn sequence, totally ordered, single writer context (D1) |
| Worker model, exchange channels, activations | **Synchronous topo-ordered walk of a compiled DAG inside the txn** | Badger transactions are not safe for concurrent use — single-threaded execution is mandatory, not merely simpler |
| In-memory batch spines + cursors + compaction | **Arrangements = transactional KV ranges**; compaction is eager (consolidated weight per key, deleted at zero); Badger's LSM *is* the spine | Only one reader time exists ("now"); multi-version history is dead weight; crash consistency comes from the txn |
| Partial-order / product timestamps, `iterate` | **Deleted.** No recursion in DQL | DD's lattice time solves concurrent updates — DefraDB already solves that with CRDT merge, and IVM sits strictly post-resolution (INV-2) |
| `reduce` via per-key history reconstruction | **Accumulator transition**: read per-key state, apply signed delta, emit `(old_out, −1)(new_out, +1)`, maintain support counts | Tens of lines replacing DD's hardest module |
| Generic cursor-alignment join + deferred work | **FK-directional 1:1/1:N probes** incl. relation re-targeting | No many-to-many, no θ-joins in DefraDB (CON-8); generality is pure cost |
| Diff-stream outputs | **Apply/render boundary**: upsert stably-keyed view rows; serving-time order/limit (D9); DAG-ordered propagation to dependents in the same txn | Views are user-visible collections, not internal streams |

### 2.3 Named refactors (for the implementation plan)

- **R1 — Time becomes the transaction.** No timestamps in data; ordering is implicit in the
  sequential per-document application of §5.3. Lattice time is a solution to a problem the CRDT
  layer already solves.
- **R2 — State ownership inverts.** The store owns state; operators borrow it through the txn.
  This adds obligations DD never has: state must be enumerable/disposable (FR-F5) and
  version-tagged (FR-D2), and the key schema is a contention-engineering surface (NFR-2/OQ-5,
  e.g. sharded accumulator keys).
- **R3 — The scheduler becomes a compiled plan.** The "dataflow graph" is per-view data produced
  by the compiler (D5), walked by one interpreter. No goroutines, channels, or operator
  activation: a delta batch is a function-call chain.
- **R4 — Reduce becomes accumulator transition** (per-key persistent state + support counts;
  min/max via ordered value ranges or affected-group rescan).
- **R5 — Join specializes to the relation model.** Two directional probe paths per relation;
  re-targeting = retract-from-old-parent + assert-into-new-parent.
- **R6 — Per-view programs composed by the dependency manager, not one mega-dataflow.** DD would
  compile view-over-view into a single graph; we keep per-view programs so each view has
  independent lifecycle/rebuild (FR-F/FR-G), at the cost of materializing intermediate view rows
  — which are user-visible collections we must materialize anyway.

### 2.4 Consciously lost relative to DD (a trade, not an oversight)

- **Iteration / recursive queries** (semi-naive Datalog for free in DD). DQL has none today. A
  DBSP-style feedback edge could be added later; it is a major extension, and this is the one
  genuine capability the design gives up.
- **Multi-temporal reads** ("view as of t") — already rejected (FR-C9).
- **Intra-maintenance parallelism** — bounded by the txn model; the escape hatch for an expensive
  view is a future per-view async mode (see §5.4), not parallel operators.

### 2.5 What we deliberately steal (design-level, not code)

- **Consolidation discipline**: consolidate (sum weights, drop zeros) at every operator boundary
  before applying downstream. Small habit, large correctness payoff.
- **Arrangement sharing**: one arrangement range per `(collection, key-spec)`, reference-counted
  across every view that joins on it (FR-D6) — DD's signature optimization, mapping cleanly to a
  shared key prefix.
- **Pure operator interface** with all state externalized — the property that makes oracle and
  property-based testing tractable.
- **Adversarial test scenarios** from the DD/DBSP test corpora (retraction storms, key churn,
  zero-crossing counts) mined into our property-test cases (T-1); no code transfers.
- From the wider literature: the DBSP paper as the normative delta-rule spec; pg_ivm's counting
  approach (already D3); F-IVM's key→payload layout informing the accumulator schema.

**The honest name for this artifact is a *storage-backed, single-step DBSP interpreter*.** DBSP
is already DD simplified to totally-ordered time; our constraints go one step further:
always-consolidated state, a single implicit timestamp, and state held in the database's own
transactions.

---

## 3. Concrete engine shape

```
internal/ivm/
  zset.go        // Delta{RowKey, Row, Weight}, consolidate()
  program.go     // compiled Program: ops in topo order + state descriptors + key strategy
  op.go          // type Op interface { Apply(ctx, txn, in []Delta) ([]Delta, error) }
  ops/           // filter, project, joinChild, joinParent, groupAgg, minMax, support
  state/         // arrangement & accumulator access over corekv (prefix iter, point probe)
  compile/       // mapper.Select -> Program, + classifier
  runtime.go     // per-txn driver: capture deltas -> programs in dep order -> view rows
```

- Operators are pure functions `(txn-scoped state, input deltas) → output deltas`; ~15–25 core
  types; low-thousands of lines plus tests. (For calibration: timely and differential are each
  tens of thousands of lines, and the fraction doing work we need is small.)
- The compiled `Program` is **not persisted**: it is recompiled deterministically at collection
  load from the stored definition; only its fingerprint is durable (FR-D2), so program drift is
  detected as a rebuild trigger (FR-F4) without a program-serialization versioning surface.

---

## 4. Ecosystem: the short list worth adopting

- **`pgregory.net/rapid`** (property-based testing; test-only) — near-mandatory. The T-1 oracle
  strategy — random mutation sequences, assert maintained ≡ recomputed — is the single
  highest-leverage correctness tool for a bespoke engine, and rapid is the best-maintained Go
  shrinker. This substitutes for the years of hardening a framework would have carried.
- **Optional**: `google/btree` / `tidwall/btree` for in-memory ordered scratch (backfill
  batching, min/max operator work). Since durable state is already ordered KV, `sort.Slice` may
  suffice — decide per operator in the implementation plan.
- Already in `go.mod` and sufficient: `fxamacker/cbor` (state-value encoding),
  `sourcenetwork/immutable`, corekv + backends.
- **OQ-5 note**: Badger's `MergeOperator` runs *outside* managed transactions — it cannot rescue
  in-txn accumulators. Hot-key contention mitigation must live in the key schema (e.g., sharded
  accumulator keys), not the storage engine.

---

## 5. State residency: KV store vs process memory

Rule (now normative as FR-D8): **anything participating in INV-1 is durable and written through
the base write's transaction; memory holds only derivable, transaction-scoped, or
cache-of-durable-truth state.**

### 5.1 KV store (durable, written in-txn)

| State | Shape (sketch) | Why durable |
|---|---|---|
| View result rows | `…/rows/{viewShortID}/{stableKey} → versioned row` | This *is* the materialized view (FR-D1/D2) |
| Join arrangements (child-by-FK direction only — §5.3) | `…/arr/{collection}/{keySpec}/{fkValue}/{docShortID} → projected row or marker` | Join probes must reflect committed state exactly; shared across views per key-spec (FR-D6) |
| Aggregate accumulators | `…/agg/{viewShortID}/{groupKey} → {count, sum…}` | A crash cannot lose an increment; the txn is the durability mechanism |
| Support counts / multiplicities | alongside rows or `…/sup/{…} → n` | Presence under joins/groups isn't a function of one source doc; count-to-zero drives deletion (FR-D3) |
| Min/max ordered value state | `…/mm/{groupKey}/{encodedValue}/{srcKey} → n` | "Next extremum after delete" becomes a prefix seek instead of a group rescan |
| `_group` membership sets | `…/mem/{groupKey}/{memberKey}` | Renders member arrays; enables member retraction |
| Reverse-dependency entries | `…/rdep/{srcDocKey} → affected state keys` | Only where provenance isn't derivable from the old/new rows themselves — in-txn capture hands us the old FK, so this is narrower than FR-D4 first suggests |
| Per-view metadata | mode, lifecycle status, program fingerprint, state-encoding version, reasons | Drives FR-F3 lifecycle and FR-D2 drift detection across restarts |
| Backfill/rebuild progress | watermark + build-state records | Crash-resumable builds (index-backfill precedent) |
| Lifecycle action records | existing actions pattern | Consistency with index builds/truncate reporting |

Deliberately absent: **no durable work queue, no changelog, no frontier** — D1 makes them
unnecessary in steady state.

### 5.2 Process memory

- **Compiled maintenance programs** — rebuilt deterministically at load; only the fingerprint is
  durable (§3).
- **Routing index** (`collectionID → dependent programs` + field-level pruning masks, FR-B3/B4)
  — a cache over persisted view definitions, rebuilt at startup and on definition change.
  Persisting it would be a startup-cost optimization, never a correctness requirement.
- **Per-transaction scratch**: consolidated delta batches, operator intermediate outputs, pending
  row writes. Lifetime = the txn; the txn write-set is the durability path; abort discards
  everything with zero cleanup.
- **Metrics/status snapshots** (FR-I2/I3), except where they feed durable lifecycle state.

### 5.3 Two nuances

1. **The base datastore is already half the arrangement.** A 1:1/1:N join needs two probe
   directions: parent-by-docID is a point lookup on the base collection's own datastore keys —
   free, no IVM state. Only child-by-FK needs an IVM-owned range (FR-D7 forbids depending on
   user-droppable secondary indexes; the design may let an IVM arrangement and a secondary index
   share structure). Within the arrangement there is a per-operator trade: store projected
   logical rows (fatter state, no re-fetch at probe time) vs keys-only (leaner, one extra
   in-txn point read per probe). Both are correct; decide per operator in the implementation
   plan.
2. **Why *zero* long-lived in-memory operator state — the real reason is MVCC.** Beyond crash
   safety (NFR-5) and the memory bound (NFR-3): DefraDB runs concurrent optimistic transactions.
   A shared in-memory accumulator or arrangement would let txn A observe txn B's uncommitted
   increments and would need rollback-on-abort — i.e., reimplementing snapshot isolation in
   application memory. The KV store already provides per-txn isolation plus conflict detection
   (which is also what makes the NFR-2 hot-key contention story tractable to reason about).
   Hence the FR-D8 anti-requirement: no write-back caching of IVM state; read performance rides
   the store's own block cache. This is the deepest single divergence from DD's
   in-memory-spine performance model.

### 5.4 If a per-view async mode ever lands

The residency split shifts: a durable work log / frontier enters the KV side (capture must then
log deltas transactionally for deferred application), and arrangements could grow
memory-resident read replicas. Under D1, neither exists — this section is the placeholder so
that future work changes this document rather than rediscovering the boundary.

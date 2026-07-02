
# Incremental View Maintenance (IVM) Research Report for DefraDB

## Table of Contents

- [Executive Summary](#executive-summary)
- [Part I: IVM Theoretical Foundations](#part-i-ivm-theoretical-foundations)
  - [1.1 The Core Problem](#11-the-core-problem)
  - [1.2 Z-Relations and Ring Algebra](#12-z-relations-and-ring-algebra)
  - [1.3 Delta Rules for Relational Operators](#13-delta-rules-for-relational-operators)
  - [1.4 The DBSP Framework](#14-the-dbsp-framework)
  - [1.5 Higher-Order and Recursive IVM](#15-higher-order-and-recursive-ivm)
  - [1.6 Query Compilation: The Differentiation Algorithm](#16-query-compilation-the-differentiation-algorithm)
- [Part II: State of the Art — Systems and Implementations](#part-ii-state-of-the-art--systems-and-implementations)
  - [2.1 pg_ivm (PostgreSQL Extension)](#21-pg_ivm-postgresql-extension)
  - [2.2 Materialize (Differential Dataflow)](#22-materialize-differential-dataflow)
  - [2.3 Feldera (DBSP)](#23-feldera-dbsp)
  - [2.4 Noria (Partially Stateful Dataflow)](#24-noria-partially-stateful-dataflow)
  - [2.5 Cross-System Synthesis](#25-cross-system-synthesis)
- [Part III: DefraDB Architecture Deep-Dive](#part-iii-defradb-architecture-deep-dive)
  - [3.1 Query Planner — The Volcano Model](#31-query-planner--the-volcano-model)
  - [3.2 Plan Node Inventory](#32-plan-node-inventory)
  - [3.3 Plan Construction and Expansion Pipeline](#33-plan-construction-and-expansion-pipeline)
  - [3.4 Current View Implementation](#34-current-view-implementation)
  - [3.5 Event System and Mutation Flow](#35-event-system-and-mutation-flow)
  - [3.6 Storage Architecture and Key Encoding](#36-storage-architecture-and-key-encoding)
  - [3.7 Index Maintenance — The Pattern for IVM](#37-index-maintenance--the-pattern-for-ivm)
- [Part IV: Architectural Analysis — IVM in DefraDB](#part-iv-architectural-analysis--ivm-in-defradb)
  - [4.1 Natural Integration Points](#41-natural-integration-points)
  - [4.2 The Push vs Pull Inversion](#42-the-push-vs-pull-inversion)
  - [4.3 Operator-by-Operator Mapping](#43-operator-by-operator-mapping)
  - [4.4 Auxiliary State and Arrangements](#44-auxiliary-state-and-arrangements)
  - [4.5 CRDT and P2P Considerations](#45-crdt-and-p2p-considerations)
  - [4.6 GraphQL/Document Model Considerations](#46-graphqldocument-model-considerations)
- [Part V: Key Design Decisions](#part-v-key-design-decisions)
  - [5.1 Eager vs Lazy Maintenance](#51-eager-vs-lazy-maintenance)
  - [5.2 View Cache Key Scheme](#52-view-cache-key-scheme)
  - [5.3 Incremental Scope — What to Support First](#53-incremental-scope--what-to-support-first)
  - [5.4 Delta Representation](#54-delta-representation)
  - [5.5 Arrangement Storage](#55-arrangement-storage)
- [Appendix A: Auxiliary State Requirements by Operator](#appendix-a-auxiliary-state-requirements-by-operator)
- [Appendix B: Key Files Reference](#appendix-b-key-files-reference)
- [Appendix C: Research Sources](#appendix-c-research-sources)

---

## Executive Summary

This document captures comprehensive research into Incremental View Maintenance (IVM) — both the theoretical foundations and practical implementation landscape — and maps those findings onto DefraDB's concrete architecture to inform the design of an IVM system for DefraDB.

**What is IVM?** Incremental View Maintenance is the problem of keeping a derived result (a materialized view) up to date as its source data changes, without recomputing the view from scratch. When a base table changes by a small delta, the corresponding change to the view should be computable from work proportional to the delta size, not the total data size.

**DefraDB's current state:** Views are defined by a GQL query + SDL schema + optional lens transform. Materialized views are refreshed via full recomputation (`clearViewCache` + `buildViewCache`). There is no incremental update path — `RefreshViews` always re-executes the entire underlying query and rewrites all cache entries.

**Key findings:**

1. **IVM is mechanical symbolic differentiation of the query plan tree.** Every relational operator has a well-defined delta rule. The transformation from a standard query to its incremental maintenance version can be automated by traversing the plan tree and applying these rules recursively.

2. **DefraDB's Volcano-model planner maps cleanly to a differential dataflow architecture.** Each `planNode` can grow an incremental counterpart. The tree structure of the plan is the dataflow graph. Instead of pulling rows via `Next()`, delta Z-sets are pushed up the tree.

3. **The event bus (`event.UpdateName`) is the natural IVM trigger point.** It fires post-commit for all mutation paths (local writes, P2P merges) and carries `CollectionID`, `DocID`, and the raw block.

4. **The current `ViewCacheKey` sequential-integer scheme must change.** Position-based keys break incremental updates because inserting/deleting a row shifts all subsequent IDs. Content-based or DocID-based keys are required.

5. **CRDT semantics align with Z-sets.** Document CRDT deltas are essentially Z-set entries: each field update has an old value (weight -1) and a new value (+1).

6. **Existing secondary indexes are conceptually arrangements.** The index infrastructure already maintains sorted, keyed views of collection data — the same role that "arrangements" play in differential dataflow.

---

## Part I: IVM Theoretical Foundations

### 1.1 The Core Problem

Given a materialized view `V = Q(D)` over database `D`, when `D` changes to `D' = D + delta_D`, we want:

```
V' = Q(D') = V + delta_V
```

Where `delta_V` is computed from `delta_D` without re-executing `Q(D')` from scratch. The cost should be O(|delta_D|) rather than O(|D|).

**Deltas** are multisets of signed tuples — each tuple tagged with a multiplicity (+1 for insertion, -1 for deletion). Updates are modeled as delete-old + insert-new: `UPDATE r SET x=x'` becomes `{(r_old, -1), (r_new, +1)}`.

**Linearity** is the key property. An operator Q is linear in R if:

```
Q(R + delta_R) = Q(R) + Q(delta_R)
```

Linear operators have trivial delta rules: just apply the operator to the delta. Selection, projection (bag semantics), and union are linear. Join and aggregation are not.

### 1.2 Z-Relations and Ring Algebra

The foundational algebraic model for IVM is the **Z-relation** (integer-weighted relation). A Z-relation over domain D is a function `f: D -> Z` with finite support.

```
ZSet[D] = { f: D -> Z | support(f) is finite }
```

Key properties:
- **+1** = tuple is present (inserted)
- **-1** = tuple is retracted (deleted)
- **0** = tuple is absent
- Multiplicities > 1 represent duplicates (bag semantics)

Z-sets form an **abelian group** under pointwise addition:
- `(f + g)(x) = f(x) + g(x)`
- `0(x) = 0` for all x (the empty collection)
- `(-f)(x) = -f(x)` (negation = retraction of all elements)

Under the Z-relation model, relational operators form a **ring**:
- **Union** = addition of multiplicities
- **Join/Cross product** = multiplication of multiplicities
- **Projection** = sum of multiplicities over projected-away attributes
- **Selection** = filter (zero out non-matching tuples)

This algebraic structure means every relational operator has a clean, compositional delta rule — essentially the "product rule" from calculus applied to the ring of Z-relations.

### 1.3 Delta Rules for Relational Operators

The following are the complete delta rules for all standard relational operators. These form the core of any IVM implementation.

#### Selection (Filter / WHERE)

```
delta(sigma_p(R)) = sigma_p(delta_R)
```

Linear. Apply the same predicate to the delta. **No auxiliary state needed.**

#### Projection (bag semantics)

```
delta(pi_A(R)) = pi_A(delta_R)
```

Linear under bag semantics. Under set semantics with DISTINCT, requires a count table `C(a, count)` tracking how many tuples project to each value `a`. A projected tuple enters the view when count goes 0->1 and leaves when 1->0.

#### Join

```
delta(R join S) = (delta_R join S_old)
               + (R_old join delta_S)
               + (delta_R join delta_S)
```

**Bilinear** (linear in each argument when the other is fixed). The third term (`delta_R join delta_S`) captures pairs from simultaneous changes. Under single-table-at-a-time updates, this simplifies to `delta_R join S` (join the delta with the current state of the other side).

**Auxiliary state:** Must maintain indexed copies of both R and S to probe during delta processing. These indexed copies are called "arrangements" in differential dataflow terminology.

**Multi-way joins** expand recursively: `delta(R join S join T)` = expand `delta(R join (S join T))` and recursively expand `delta(S join T)`.

**Foreign key optimization (Amazon Science):** When a FK constraint `R.fk -> S.pk` exists, each R row matches at most one S row. Delta propagation for R changes is O(|delta_R|) not O(|delta_R| x |S_group|). This is directly applicable to DefraDB's document relationships.

#### Aggregation (GROUP BY + aggregate function)

Aggregation is non-linear in general. The delta rule depends on the aggregate function:

**COUNT:**
```
delta_count(group_k) = SUM(multiplicity) for (r, mult) in delta_R where key(r) = k
```
Linear per group. Emit new group when count transitions 0->1, remove when 1->0.

**SUM(x):**
```
delta_sum(group_k) = SUM(value(r) * mult) for (r, mult) in delta_R where key(r) = k
```
Also linear. **Auxiliary state:** Running sum + count per group.

**AVG(x):** Non-linear. Rewrite as `SUM(x) / COUNT(x)`. Maintain both separately, divide. **Auxiliary state:** Running sum + count per group.

**MIN/MAX:** The hard case. Inserting a value smaller than the current min: trivial. Deleting the current min: must find the new minimum — requires access to the full group.

Solutions:
1. **Sorted multiset per group** — O(log n) insert/delete, O(1) min/max lookup
2. **Full group rescan on delete of extreme** — simple but O(group_size) for deletes
3. **Counting histogram** — for bounded domains, maintain `hist[k][v] = count`

**COUNT DISTINCT(x):** Requires per-group per-value counts: `cdist[g][v] = count`. Distinct count changes when any per-value count crosses 0.

#### Set Difference (R \ S)

Non-linear. Requires count tables for both R and S:
```
C_R[t] tracks multiplicity of t in R
C_S[t] tracks multiplicity of t in S
View contains t iff C_R[t] > 0 AND C_S[t] == 0
```
Transition detection: emit +1 when `(C_R > 0 AND C_S == 0)` becomes true; -1 when it becomes false.

#### Anti-Join (R anti-join S)

Equivalent to "tuples in R with no match in S." Requires maintaining `match_count[t]` for each `t` in R:
- When S inserts a matching row: if match_count goes 0->1, emit (t, -1) — t is now "blocked"
- When S deletes a matching row: if match_count goes 1->0, emit (t, +1) — t is "unblocked"

#### Outer Join (LEFT JOIN)

Decomposes to: `R LEFT JOIN S = (R inner-join S) UNION ((R anti-join S) x NULL_padding)`. Delta rule follows from components but requires careful handling of tuples transitioning between "matched" and "null-padded" states. **Auxiliary state:** Match counts per R tuple.

#### ORDER BY + LIMIT + OFFSET

ORDER BY alone: `delta(ORDER_BY_k(R)) = ORDER_BY_k(delta_R)`. Insertions/deletions maintain sorted order via a sorted structure (B-tree).

LIMIT n: Requires a "boundary buffer" of at least n+1 elements. Insertions that rank in the top-n displace the current n-th element. Deletions from the top-n require promoting the (n+1)-th element.

These operators are expensive for IVM — practical systems often defer or de-optimize LIMIT/OFFSET queries.

#### DISTINCT

Count-based: maintain `count[t]` for every tuple. Emit +1 when count crosses 0->1, -1 when crossing 1->0.

### 1.4 The DBSP Framework

DBSP (Database Stream Processing, Budiu et al., VLDB 2023) provides the most rigorous formal foundation for IVM. It is the theoretical basis for Feldera and conceptually underlies Materialize.

**Core abstraction:** A **stream** is an infinite sequence of Z-sets, one per timestamp:

```
Stream[ZSet[D]] = ZSet[D]^omega   (one Z-set per timestamp)
```

Two fundamental stream operators:

- **Integration I:** Accumulates all past deltas into the current value. `(I(s))[t] = SUM_{i<=t} s[i]`. This is the "running total" — the materialized view state.
- **Differentiation D:** Computes the delta at each step. `(D(s))[t] = s[t] - s[t-1]`. This is "what changed."

**The central IVM identity:** For a query operator Q, its incremental version is:

```
Q_inc = D . Q . I
```

Integrate the input stream (reconstruct full state), apply Q, then differentiate the output (emit only the delta). DBSP's central theorem: **for any linear operator Q, Q_inc = Q** — applying Q to the delta gives the correct output delta directly. For bilinear operators (joins), Q_inc expands to the standard delta join formula, derived automatically.

**Recursive queries** are handled with a delay operator `z^{-1}` (one-step feedback loop) and integration/differentiation to convert between level and delta representations. At convergence, `D(V) = 0` (no more changes). This enables fixed-point computation for Datalog-style queries.

### 1.5 Higher-Order and Recursive IVM

**View chaining** (views over views):
```
V1 = Q1(R)         -- view over base table R
V2 = Q2(V1, S)     -- view over view V1 and table S
V3 = Q3(V2)         -- view over a view of a view
```

For IVM of V3 when R changes: compute delta_V1 from delta_R, then delta_V2 from delta_V1, then delta_V3 from delta_V2. Forms a **dataflow DAG** of delta operators.

**DBToaster (EPFL, Koch group):** Higher-order delta evaluation — recursively incrementalizes the maintenance queries themselves. For a k-way join, computes "delta of delta of ... delta" (k times), reducing to O(|delta|^(n-1)) complexity.

**F-IVM (Nikolic & Olteanu):** Factorized IVM — avoids materializing exponentially large intermediate joins by keeping results in factorized form.

**Recursive IVM (Datalog):** Semi-naive evaluation — track "newly derived" tuples per iteration, stop when no new tuples appear. For deletions: DRed (Delete-and-Re-derive) algorithm tentatively deletes all dependent facts, then re-derives which are still valid from alternative paths.

### 1.6 Query Compilation: The Differentiation Algorithm

The transformation from a standard query Q to its incremental maintenance version follows a recursive process analogous to symbolic differentiation:

```
FUNCTION to_incremental(Q: QueryPlan, changed_relations: Set[Relation]):
  MATCH Q with:

  CASE Scan(R):
    IF R in changed_relations: RETURN DeltaScan(delta_R)
    ELSE: RETURN Empty()

  CASE Filter(p, child):
    RETURN Filter(p, to_incremental(child, changed_relations))

  CASE Project(cols, child):
    RETURN Project(cols, to_incremental(child, changed_relations))

  CASE Join(left, right, condition):
    d_left = to_incremental(left, changed_relations)
    d_right = to_incremental(right, changed_relations)
    RETURN Union(
      Join(d_left, MaterializedScan(right)),    -- new left x old right
      Join(MaterializedScan(left), d_right),    -- old left x new right
      Join(d_left, d_right)                     -- new left x new right
    )

  CASE Aggregate(funcs, group_by, child):
    d_child = to_incremental(child, changed_relations)
    RETURN IncrementalAggregate(funcs, group_by, d_child, AuxState(Q))

  CASE Union(left, right):
    RETURN Union(
      to_incremental(left, changed_relations),
      to_incremental(right, changed_relations)
    )
```

**When multiple base relations change simultaneously** (same transaction), process deltas sequentially to avoid double-counting:

```
V' = V + delta_Q(delta_R1, R2, R3)         -- apply delta_R1 first
       + delta_Q(R1_new, delta_R2, R3)      -- then delta_R2 with updated R1
       + delta_Q(R1_new, R2_new, delta_R3)  -- then delta_R3
```

---

## Part II: State of the Art — Systems and Implementations

### 2.1 pg_ivm (PostgreSQL Extension)

**Architecture:** Retrofits IVM onto PostgreSQL via triggers and transition tables. When a view is created with `CREATE INCREMENTAL MATERIALIZED VIEW`, pg_ivm registers `AFTER INSERT OR UPDATE OR DELETE` triggers on every referenced base table.

**Change capture:** Statement-level triggers with transition tables (`REFERENCING NEW TABLE AS new_table OLD TABLE AS old_table`). Fires within the same transaction as the modification. This is **synchronous, in-transaction IVM** — readers always see a consistent view, but write latency increases.

**Delta computation:** The view query is rewritten to run against delta (transition) tables. For joins, both sides are checked. An extra hidden column `__ivm_count__` tracks tuple multiplicity (bag semantics counting approach).

**Aggregate handling:**
- COUNT, SUM: Truly incremental — add/subtract delta values
- AVG: Maintained as separate SUM + COUNT, then divided
- MIN/MAX: If the deleted row contains the current extreme, rescan the affected group; otherwise apply incrementally

**Supported patterns:** SPJ queries, aggregates with GROUP BY, DISTINCT, self-joins.

**Not supported:** Subqueries in WHERE/FROM, HAVING, window functions, UNION/INTERSECT/EXCEPT, outer joins, recursive queries, non-deterministic functions.

**Key insight for DefraDB:** pg_ivm validates the trigger + delta table approach as viable for extending an existing database with IVM. The counting approach for bag semantics is universal. However, pg_ivm's manual case-by-case handling of each operator type becomes exponentially complex for outer joins and recursive queries.

### 2.2 Materialize (Differential Dataflow)

**Architecture:** Purpose-built streaming SQL database built entirely on Differential Dataflow (DD). The query execution engine is an incremental dataflow graph where every operator is inherently incremental.

**Change capture:** Streaming sources — Kafka topics, PostgreSQL CDC (logical replication/WAL), MySQL binlog, webhooks. Changes arrive as `(row, timestamp, diff)` triples.

**Delta computation via DD:** All data is represented as collections of `(data, time, diff)` triples. Every operator is incrementally maintained:
- **Map/Filter:** Stateless — propagate triples with transformed data
- **Join:** Maintains an **arrangement** (indexed, sorted collection) for each input. When new data arrives on one side, probe the arrangement on the other side
- **Aggregation (Reduce):** Hierarchical aggregation with partial aggregates per level

**Arrangements** are the key data structure — persistent, indexed, shareable versions of collections organized for efficient lookup. Multiple operators share a single arrangement, amortizing memory cost. Arrangements use a spine-and-merge structure (similar to LSM trees) with compaction.

**Consistency:** Strict serializability via logical timestamps and frontier tracking. Each dataflow output has a "frontier" — the minimum timestamp at which the output is complete. Queries block until the frontier advances.

**Key insight for DefraDB:** Materialize validates that the differential dataflow model works at production scale. Arrangement sharing across multiple views is a powerful optimization. The lattice-based timestamp model enables handling of out-of-order updates — relevant for DefraDB's P2P scenario.

### 2.3 Feldera (DBSP)

**Architecture:** Open-source continuous analytics platform built on DBSP. Computation organized into **pipelines** — directed graphs of SQL views over input streams, compiled to Rust dataflow graphs.

**Change capture:** Kafka connectors, HTTP push, Debezium CDC.

**Delta computation via DBSP:** Operators are defined as group homomorphisms on Z-sets. Linear operators get automatic incremental maintenance: `delta(f(x)) = f(delta_x)`. Non-linear operators (joins, DISTINCT) use the bilinear expansion derived from the DBSP derivative transformation.

**Consistency:** Epoch-level — all changes within an epoch are processed atomically. Deterministic replay guaranteed.

**Key insight for DefraDB:** DBSP's formal algebraic framework provides the most rigorous theoretical foundation. Every well-formed relational query can be mechanically compiled to a DBSP circuit. The compilation is more systematic than pg_ivm's case-by-case approach.

### 2.4 Noria (Partially Stateful Dataflow)

**Architecture:** Research database (MIT, OSDI'18) using **partially stateful dataflow**. Key innovation: not all intermediate state needs to be maintained — missing state is computed on-demand via "upqueries."

**Change capture:** Direct API — application calls Noria's mutation API.

**Partial state and upqueries:** Operator state can have "holes" (missing keys). When a reader requests a missing key, an upquery propagates upstream through the dataflow graph to compute and cache the result. State can be evicted under memory pressure, triggering recomputation on next access.

**Key insight for DefraDB:** Partial state enables IVM for datasets larger than RAM by only materializing "hot" working sets. However, the upquery protocol adds significant complexity. Production systems (Materialize) have largely opted for full materialization + compaction rather than partial state. DefraDB's document model with DocID-based access patterns could benefit from partial state for views with highly selective access.

### 2.5 Cross-System Synthesis

#### The Four Universal Components of IVM

Every IVM system has these four components:

1. **Change Capture Layer** — Detect what changed (triggers, WAL, CDC, event bus, direct API)
2. **Delta Computation Engine** — Compute how the view changes (query rewriting, differential dataflow, DBSP circuits)
3. **Intermediate State Management** — Maintain auxiliary data for stateful operators (arrangements, operator indexes, count tables)
4. **Result Application Layer** — Apply the computed delta to the materialized view (INSERT/DELETE/UPDATE on the view store)

#### Key Lessons from Production

1. **The counting approach for bag semantics is universal and essential.** Every production system uses count-based deduplication for DISTINCT and set-semantics queries.

2. **Arrangements are the fundamental IVM data structure.** Indexed, compacted intermediate state — and sharing them across views — is the dominant optimization pattern.

3. **Batching is essential for performance.** Processing deltas one row at a time is inefficient. Accumulate changes and process together.

4. **The trigger/query-rewriting approach hits a wall at complex queries.** For outer joins, recursive queries, and complex subqueries, the dataflow approach (DD/DBSP) is more principled.

5. **Memory management is the dominant operational concern.** Arrangements grow without bound without compaction.

6. **In-transaction vs asynchronous is a fundamental architectural choice.** In-transaction (pg_ivm) gives zero staleness but increases write latency. Asynchronous (Materialize) decouples write and view-update latency.

| System | Change Capture | Delta Method | Intermediate State | Consistency | Scope |
|--------|---------------|-------------|-------------------|-------------|-------|
| pg_ivm | Statement triggers | Query rewriting | View + base tables | Synchronous in-txn | SPJ + agg |
| Materialize | Kafka/CDC/WAL | Differential Dataflow | Arrangements (mem+disk) | Linearizable with lag | Full SQL + recursive |
| Feldera | Kafka/Debezium/HTTP | DBSP Z-sets | Indexed Z-sets | Epoch-consistent | Full SQL + recursive |
| Noria | Direct API | Dataflow graph | Partial hash maps | Eventual / ticket-based | SPJ + agg |

---

## Part III: DefraDB Architecture Deep-Dive

### 3.1 Query Planner — The Volcano Model

DefraDB's query planner explicitly implements the Volcano/Iterator model (referencing the original 1994 paper in `internal/planner/doc.go`). Every node in the plan graph implements the `planNode` interface:

```go
type planNode interface {
    Init() error           // Initialize/re-initialize state
    Start() error          // Start internal logic
    Prefixes([]keys.Walkable)
    Next() (bool, error)   // Advance to next result doc (pull-based)
    Value() core.Doc       // Current doc (valid after true Next())
    Source() planNode      // Child/source node (nil for leaves)
    Kind() string          // Node type name
    DocumentMap() *core.DocumentMapping
    Close() error
}
```

The execution lifecycle is: `MakePlan() -> Init() -> Start() -> Next()/Value() loop -> Close()`.

**Data model:** All data flows through the plan tree as `core.Doc` with positional field access (`doc.Fields[index]`). The `DocumentMapping` maps field names to positional integer indexes. This is the schema contract between plan layers.

**Plan construction pipeline:**

```
request.Request
  -> mapper.ToOperation()     (maps GQL request to typed mapper structs)
  -> Planner.Operation()      (builds initial plan tree)
  -> Planner.optimizePlan()   (expandPlan: wires aggregates, limits, orders, joins)
  -> planNode                 (ready to execute)
```

The plan tree is strictly single-threaded pull pipeline. Each `Next()` call bubbles through the entire tree from root to leaves. There is no push, no backpressure, and no parallelism within a single `Next()` call.

### 3.2 Plan Node Inventory

| Node | File | Type | Description |
|------|------|------|-------------|
| `scanNode` | `scan.go` | Leaf | Fetches docs from a collection via fetcher |
| `multiScanNode` | `scan.go` | Wrapper | Fan-out a single scanNode to multiple consumers |
| `selectNode` | `select.go` | Unary | Applies top-level filter, wraps a source |
| `selectTopNode` | `select.go` | Wrapper | Assembles the full select graph before expansion |
| `topLevelNode` | `top.go` | Multi | Root of top-level queries |
| `operationNode` | `operation.go` | Multi | Root of a full GQL operation |
| `typeIndexJoin` | `type_join.go` | Unary | Wraps typeJoinOne or typeJoinMany |
| `typeJoinOne` | `type_join.go` | Join | 1:1 relation join |
| `typeJoinMany` | `type_join.go` | Join | 1:N relation join |
| `invertibleTypeJoin` | `type_join.go` | Join | Core join logic; can invert direction via index |
| `groupNode` | `group.go` | Aggregator | Groups docs by fields; **eager** — collects all docs on first Next() |
| `limitNode` | `limit.go` | Unary | Applies LIMIT/OFFSET |
| `orderNode` | `order.go` | Sorter | Eagerly sorts all results into a valuesNode |
| `countNode` | `count.go` | Aggregate | Computes _count |
| `sumNode` | `sum.go` | Aggregate | Computes _sum |
| `averageNode` | `average.go` | Aggregate | Computes _avg (depends on count+sum) |
| `minNode` | `min.go` | Aggregate | Computes _min |
| `maxNode` | `max.go` | Aggregate | Computes _max |
| `viewNode` | `view.go` | Unary | Routes to cachedViewFetcher (materialized) or query re-exec |
| `cachedViewFetcher` | `view.go` | Leaf | Reads materialized view cache from datastore |
| `lensNode` | `lens.go` | Transform | Applies WASM-based lens transform |
| `addNode` | `add.go` | Mutation | Executes insert |
| `updateNode` | `update.go` | Mutation | Executes update |
| `deleteNode` | `delete.go` | Mutation | Executes delete |
| `dagScanNode` | `commit.go` | Leaf | Traverses the MerkleDAG (commit history) |
| `pipeNode` | `pipe.go` | Buffer | Lazy cache for groupNode's child scans |
| `valuesNode` | `values.go` | Buffer | In-memory doc buffer; used by orderNode |
| `parallelNode` | `multi.go` | Multi | Merges parallel sub-plans |

**Key observations for IVM:**
- `groupNode` is **eager** — reads ALL docs on first `Next()`. For IVM with groups, the internal `join()` function and values cache would need delta-aware variants.
- All aggregate nodes (`count`, `sum`, `average`, `min`, `max`) operate on **already-fetched nested doc arrays** in `Fields[source.Index]`. They reduce, not scan. IVM would need to apply delta arithmetic rather than full recomputation.
- `lensNode` can produce a **different number of output docs** than its source (transforms are arbitrary). Delta propagation through a lens is non-trivial.
- Mutation nodes (`addNode`, `updateNode`, `deleteNode`) are natural sources of deltas — they have before/after doc information during `Next()`.

### 3.3 Plan Construction and Expansion Pipeline

**Source selection** (`datasource.go`): The planner checks if a collection has a `.Query` defined — if so, it creates a `viewNode`; otherwise a `scanNode`.

**Join construction** (`type_join.go`): The `invertibleTypeJoin` supports both 1:1 (`typeJoinOne`) and 1:N (`typeJoinMany`) relations. It maintains a `parentSide` and `childSide`, each with their own sub-plan. The join can be "inverted" (`invertJoinDirectionWithIndex()`) when the optimizer detects that the child side has an index matching a filter or order clause.

**Join execution:** The `invertibleTypeJoin.Next()` iterates the first side, then for each row looks up matching rows from the second side (via FK-based point lookup or index scan). Results are queued in `docsToYield []core.Doc` because a single secondary doc may match multiple primary docs.

**Aggregate wiring** (`expandAggregatePlans`): Aggregates are wired in reverse dependency order. Each `aggregate.SetPlan(plan)` wraps the current top of the chain. The `averageNode` depends on `countNode` and `sumNode` having already set their virtual fields.

**Filter splitting** (`prepareScanNodeFilterForTypeJoin`): Filters are split between the `scanNode` (pre-join, simple conditions on base fields) and the `selectNode` (post-join, complex conditions and conditions on joined fields).

### 3.4 Current View Implementation

**View definition:** A view is a `CollectionVersion` with a non-nil `Query` field containing a `QuerySource{Query: request.Select, Transform: lensID}`. Views are created via `AddView(ctx, gqlQuery, sdl, opts)`.

**The two-path dispatch** (`planner/view.go`):

```go
if col.Version().IsMaterialized {
    source = cachedViewFetcher    // read from KV cache
} else {
    source = selectNode(viewQuery) // re-execute the view's defining query
    if hasLensTransform {
        source = lensNode(source)
    }
}
return viewNode{source: source}
```

**Materialized view cache storage:**
- Keys: `ViewCacheKey{CollectionShortID, ItemID}` = `/collection/vi/{colShortID}/{itemID}`
- ItemID is a **sequential integer** (1, 2, 3, ...) — the position in the query result set
- Values: JSON-serialized `[]any` (array of field values via `core.MarshalViewItem`)

**Full rebuild on refresh** (`view.go`):
1. `clearViewCache(ctx, col)` — delete all keys under `ViewCacheColPrefix`
2. `buildViewCache(ctx, col)` — temporarily mark as non-materialized, execute the full query, iterate all results, write each to a new `ViewCacheKey` with sequential ItemID
3. There is **no delta/incremental logic** — it's always clear + rebuild

**Critical finding:** The `cachedViewFetcher` applies no filters, ordering, or limits at the cache level. The `selectNode` above it handles filtering post-read. The entire cache is always read for any query.

**The `viewNode.Value()` mapping:** `convertBetweenMaps(srcMap, dstMap, src)` remaps fields from the source plan's mapping to the request's mapping. IVM deltas would need to pass through the same remapping.

### 3.5 Event System and Mutation Flow

**Event bus architecture** (`event/`): Pure in-process pub/sub via `channelBus` using a serialized `commandChannel chan any`. Subscriber delivery channels are buffered at 100 events `Publish` is non-blocking.

**Key events for IVM:**

| Event | Timing | Payload | Coverage |
|-------|--------|---------|----------|
| `event.UpdateName` ("update") | After kvstore commit, synchronous | `{DocID, Cid, CollectionID, Block, IsRetry, IsRelay}` | ALL local mutations (create, update, delete) |
| `event.UpdateName` with `IsRelay: true` | After merge commit | Same | All P2P-received mutations |
| `event.MergeCompleteName` ("merge-complete") | After merge commit | `{Merge: {DocID, ByPeer, FromPeer, Cid, CollectionID}}` | P2P merges only |

**Document mutation flow (local):**
1. `collection.AddDocument()` / `UpdateDocument()` / `DeleteDocument()`
2. Calls `c.save(ctx, doc, isAdd)` or `c.applyDelete(ctx, primaryKey)`
3. Inside `save()`: for each dirty field, creates CRDT delta, writes block via `coreblock.AddDelta()`, updates indexes
4. Registers `txn.OnSuccess(func() { c.db.sendUpdate(updateEvent) })` — event queued for post-commit
5. On `txn.Commit()`: underlying kvstore commits, then `OnSuccess` callbacks fire synchronously
6. `sendUpdate()` publishes to the event bus AND forwards to P2P replicators/pubsub

**What the event DOES NOT carry:**
- The old field values (pre-mutation state) — must be fetched separately
- Which specific fields changed — must decode the linked field blocks
- The full document state — must be fetched via `col.GetDocument(ctx, docID)`

**Existing subscriber pattern** (`subscriptions.go`): The GQL subscription handler subscribes to `event.UpdateName`, filters by docID/CID, runs a `planner.RunSelection` for each matching event, and pushes results. This is the closest existing analog to IVM.

**Transaction hooks:**
- `txn.OnSuccess(fn)` — synchronous, runs after commit, before `Commit()` returns
- `txn.OnSuccessAsync(fn)` — runs in a new goroutine (fire-and-forget)
- All event publications use the synchronous variant

### 3.6 Storage Architecture and Key Encoding

**Multi-store architecture** — five namespaced sub-stores from a single `corekv.ReaderWriter`:

| Sub-store | Prefix | Purpose |
|-----------|--------|---------|
| Blockstore (`'b'`) | IPLD DAG blocks (CRDT history, Merkle DAG) |
| Datastore (`'d'`) | Live document field values, indexes, view cache |
| Encstore (`'e'`) | Encryption key blocks |
| Headstore (`'h'`) | Current Merkle-CRDT heads |
| Peerstore (`'p'`) | Replicator targets and retry state |
| Systemstore (`'s'`) | Collection definitions, sequences, metadata |

**Document storage is field-by-field.** Each field is a separate KV entry under `DataStoreKey`. There is no single "document" value — a full document is reconstructed by scanning all entries with the same `{colShortID}/v/{docID}/` prefix:

```
/{colShortID}/pk/{docID}           -> object marker (0xff = active, 0xfe = deleted)
/{colShortID}/v/{docID}/{fieldID}  -> CBOR-encoded field value
/{colShortID}/p/{docID}/{fieldID}  -> CRDT priority (uvarint)
/{colShortID}/d/{docID}/{fieldID}  -> deleted field value
```

**Index key encoding** (`IndexDataStoreKey`):

```
/{colShortID}/{indexID}/{encodedFieldValue1}/{encodedFieldValue2}/...
```

Field values are encoded with type-discriminant encoding from `internal/encoding/field_value.go` preserving lexicographic sort order across all value types (null, bool, int, float, string, time, JSON).

**Key hierarchy summary:**

```
Root KV store
+-- 'b' -> Blockstore (CID-keyed IPLD blocks)
+-- 'd' -> Datastore
|    +-- /{colShortID}/pk/{docID}           -> object marker
|    +-- /{colShortID}/v/{docID}/{fieldID}  -> field values
|    +-- /{colShortID}/{indexID}/{...}      -> index entries
|    +-- /collection/vi/{colShortID}/{itemID} -> view cache
+-- 'h' -> Headstore
|    +-- /d/{docID}/{fieldID}/{cid}         -> doc field heads
|    +-- /c/{colShortID}/{cid}              -> collection heads
+-- 's' -> Systemstore
     +-- /collection/id/{versionID}          -> JSON(CollectionVersion)
     +-- /collection/name/{name}             -> active versionID
     +-- /seq/collection                     -> sequence counter
```

### 3.7 Index Maintenance — The Pattern for IVM

Secondary index maintenance in DefraDB follows the exact pattern IVM would use:

**On document create** (`save()` with `isAdd=true`):
- `c.addDocToIndex(ctx, doc)` -> `index.Save(ctx, doc)` for each index

**On document update** (`save()` with `isAdd=false`):
- `c.updateIndexedDoc(ctx, doc)` -> fetch old doc -> `index.Update(ctx, oldDoc, newDoc)` for each index
- `Update` = `Delete(old)` + `Save(new)` — exactly the Z-set model (-1 old, +1 new)

**On document delete:**
- `deleteIndexedDoc(ctx, doc)` -> `index.Delete(doc)` for each index

This creates the natural extension point: IVM would register alongside indexes as another "state-maintainer" that is invoked on every mutation. The existing fetch-old-then-update pattern already provides the before/after pairs needed for Z-set delta construction.

---

## Part IV: Architectural Analysis — IVM in DefraDB

### 4.1 Natural Integration Points

Based on the architecture analysis, these are the key integration points for IVM:

**1. Event Bus Subscription (Primary IVM trigger)**

Subscribe to `event.UpdateName` on `db.events`. This covers both local mutations and P2P relayed mutations. The existing subscription handler (`subscriptions.go`) demonstrates the pattern.

```
event.Update{DocID, Cid, CollectionID, Block}
    |
    v
IVM Coordinator
    |-- looks up dependent views via reverse index: collectionID -> []viewCollectionID
    |-- constructs Z-set delta: {old_doc: -1, new_doc: +1}
    |-- propagates delta through incremental plan tree
    |-- applies output delta to view cache
```

**2. `cachedViewFetcher` Replacement/Extension**

The `cachedViewFetcher` is the most direct IVM target. It reads from the view cache KV store. IVM maintains this cache incrementally instead of rebuilding it. The `viewNode` already has the two-path structure (materialized vs non-materialized).

**3. Mutation Nodes as Delta Producers**

`addNode`, `updateNode`, `deleteNode` have collection-level before/after doc information during `Next()`. These are natural delta sources — hooking into them to emit change events is the most direct trigger mechanism.

**4. Collection Mutation Hooks (alongside index maintenance)**

The `save()` and `applyDelete()` functions already iterate registered indexes for maintenance. IVM could register similarly — a "view dependency" alongside indexes that is notified of every mutation.

**5. `planNode` Interface Extension**

A new optional interface for incremental processing:

```go
type incrementalNode interface {
    planNode
    ProcessDelta(delta []DeltaDoc) ([]DeltaDoc, error)
    AuxState() AuxStateStore
}
```

### 4.2 The Push vs Pull Inversion

The Volcano model is pull-based (consumer calls `Next()` on producer). IVM is fundamentally push-based (changes push up through the plan). This is the core architectural tension.

**Resolution: Two plan trees per view.**
- **Read tree:** Original Volcano tree for query answering (reads from materialized view cache via `cachedViewFetcher`)
- **Maintenance tree:** A separate push-based delta-processing tree triggered by events

The maintenance tree mirrors the structure of the view's original query plan but with inverted data flow — deltas enter at the leaf (the changed collection) and propagate upward to the view cache.

**Alternative: Hybrid approach.**
Keep the pull model for initial view population (`buildViewCache`). Add a separate push-based maintenance pipeline for incremental updates. On each `event.Update`, run the delta through the maintenance pipeline and apply the resulting delta to the cache.

### 4.3 Operator-by-Operator Mapping

How each DefraDB plan node type maps to its incremental counterpart:

| DefraDB Node | Delta Rule | Aux State | IVM Complexity |
|-------------|-----------|-----------|---------------|
| `scanNode` | Emit delta Z-set from event | None | Trivial — this is the delta source |
| `selectNode` (filter) | Apply filter to delta, weight-preserving | None | Trivial (linear) |
| `typeJoinOne` | Probe arrangement of other side | Indexed copy of other collection | Medium — need persistent arrangement |
| `typeJoinMany` | Probe arrangement, handle multi-valued | Indexed copy of other collection | Medium — same as above |
| `groupNode` | Route delta rows to per-key accumulators | Per-group state | Hard — currently eager, needs delta-aware rewrite |
| `countNode` | delta_count = SUM(multiplicity) per group | Running count per group | Easy (linear) |
| `sumNode` | delta_sum = SUM(value * mult) per group | Running sum + count per group | Easy (linear) |
| `averageNode` | Update sum+count, divide | Running sum + count per group | Easy (derived from sum+count) |
| `minNode` | Insert: compare with current min. Delete of min: rescan group | Sorted multiset per group | Hard (non-distributive) |
| `maxNode` | Same as min, reversed | Sorted multiset per group | Hard (non-distributive) |
| `orderNode` | Maintain sorted structure | Sorted set | Medium |
| `limitNode` | Boundary buffer of size n+1 | Top-n buffer | Medium |
| `lensNode` | Non-trivial — lens can change doc count | Full re-evaluation or lens-specific delta support | Hard |
| `viewNode` | Output delta to cache | The view cache itself | Trivial (just the application point) |

### 4.4 Auxiliary State and Arrangements

For each stateful IVM operator, auxiliary state must be persisted. DefraDB's existing datastore infrastructure supports this naturally:

**Storage location:** A new key prefix within the Datastore (`'d'` namespace), following the existing key pattern. Example:

```
/{colShortID}/arr/{arrangementID}/{fieldValue}/{docID}  -> serialized doc
/{colShortID}/aux/{viewShortID}/{nodeID}/{groupKey}     -> aggregate state
```

**Connection to secondary indexes:** DefraDB's secondary indexes are conceptually arrangements keyed by field value. For IVM joins, the existing index infrastructure could be reused:
- An index on `books.author_id` is exactly the arrangement needed for an IVM join between Authors and Books
- The `indexFetcher` already supports point-lookup by field value — the same lookup needed for delta join probing

**New key type** should implement `CollectionedKey` so it participates in the collection-level RLock system automatically.

### 4.5 CRDT and P2P Considerations

**CRDT semantics align with Z-sets.** DefraDB's MerkleCRDT model already thinks in terms of deltas:
- Each field update produces an `LWWDelta{Data, Priority, CollectionVersionID}`
- The merge function (`LWW.setValue`) resolves conflicts by priority comparison
- Document deletes produce `DocCompositeDelta{Status: Deleted}`

For IVM, the relevant abstraction is: after CRDT merge resolution, what is the **net change** to the materialized document state? This is: `{old_field_values: -1, new_field_values: +1}`.

**P2P merge integration:**
- P2P merges fire `event.UpdateName` with `IsRelay: true` and `event.MergeCompleteName`
- The merge process (`executeMerge`) applies CRDT deltas within a transaction, then fires events post-commit
- IVM should trigger on these events identically to local mutations
- **Important:** P2P merges can be concurrent — the IVM system must handle deltas arriving from multiple peers without double-counting. Deduplication by `Cid` is necessary.

**CRDT conflicts and IVM:** When two peers concurrently update the same document field, the CRDT merge resolution produces a single winner. The IVM system sees only the **post-resolution state** (the event fires after `crdt.Merge()`). This means IVM never needs to handle conflicts directly — it operates on already-resolved state.

### 4.6 GraphQL/Document Model Considerations

DefraDB uses a document model with nested/hierarchical queries:

```graphql
query {
  Authors {
    name
    books {
      title
      tags {
        label
      }
    }
  }
}
```

This differs from flat SQL in important ways for IVM:

**Nested deltas:** A change to a deeply nested document (e.g., a tag's label) produces a "path update" — only the affected path through the hierarchy changes. The outer Author document is "touched" but the change is localized.

**Document-level relationships are FK joins:** GraphQL relationships (`hasMany`, `belongsTo`) are essentially foreign keys. The `typeJoinOne`/`typeJoinMany` nodes implement these. For IVM, the FK optimization applies — each R row matches at most one S row in a belongsTo relationship, making delta propagation O(|delta_R|).

**The materialized view stores nested documents.** The current `ViewCacheKey` stores the full result document (with nested sub-documents embedded). An incremental update to a nested sub-document requires either:
1. **Replace the entire view row** — simpler, but means any nested change rewrites the full row
2. **Patch the nested sub-document** — more efficient, but requires path-based update logic

For the initial implementation, option (1) is recommended — treat each view row as atomic, replace it entirely when any contributing source document changes. The cost is proportional to the view row size, not the total view size, which is still a massive improvement over full rebuild.

---

## Part V: Key Design Decisions

### 5.1 Eager vs Lazy Maintenance

| Approach | Pros | Cons |
|----------|------|------|
| **Eager (synchronous, in-txn)** | Zero staleness, simple consistency | Increases write latency, complexity in P2P merges |
| **Lazy (async, event-driven)** | Writes unaffected, P2P-friendly | Views may be stale, consistency reasoning harder |
| **Demand-driven (on-read)** | No wasted computation for unread views | First read after changes is slow |

**Recommendation for DefraDB: Lazy (async, event-driven).**

Rationale:
- DefraDB's P2P/CRDT model is already eventually consistent — adding synchronous IVM would introduce latency without improving consistency guarantees
- The event bus already provides the async notification mechanism
- The `txn.OnSuccess` pattern ensures deltas are only processed after successful commit
- Views can tolerate bounded staleness (milliseconds in practice)

The IVM coordinator would subscribe to `event.UpdateName`, process deltas asynchronously in a dedicated goroutine, and apply results in a new transaction.

### 5.2 View Cache Key Scheme

**Current scheme:** Sequential integer ItemID — `/collection/vi/{colShortID}/{itemID}`.

**Problem:** Position-based keys break incremental updates. Inserting a row at position 3 would require renumbering all subsequent rows. Deleting a row leaves a gap. The order of results depends on the query's ORDER BY which may not be stable across incremental updates.

**Recommended scheme: Content-addressed or DocID-based keys.**

For views over a single collection:
```
/collection/vi/{colShortID}/{sourceDocID}  -> serialized view row
```

For views with joins (results span multiple source docs):
```
/collection/vi/{colShortID}/{compositeKey}  -> serialized view row
```

Where `compositeKey` is derived from the join key values — e.g., for `Authors join Books`, the composite key would be `{authorDocID}/{bookDocID}`.

For views with aggregates (one output row per group):
```
/collection/vi/{colShortID}/{groupKeyHash}  -> serialized view row
```

This enables O(1) lookup for incremental updates — given a delta for a specific source document, compute the affected view cache key directly.

**Trade-off:** Ordering is no longer inherent in the key space. If the view has an ORDER BY, the query-time `selectNode` would need to sort the cached results. This is already the current behavior (the `cachedViewFetcher` applies no ordering).

### 5.3 Incremental Scope — What to Support First

Based on complexity analysis, a phased approach:

**Phase 1 — Linear operators only (filter + project over single collection):**
- Delta rule: `sigma_p(delta_R)` — trivially correct
- No auxiliary state needed
- Handles: `SELECT name, age FROM Users WHERE age > 21`
- Implementation: On `event.Update` for the source collection, apply the view's filter to the changed doc. If it passes, upsert in cache. If it no longer passes, delete from cache.

**Phase 2 — Joins (1:1 and 1:N relationships):**
- Delta rule: `delta_R join S` — requires probing the other collection
- Auxiliary state: Use existing secondary indexes as arrangements
- Handles: `Authors { name, books { title } }` — the common GQL pattern
- Implementation: On doc change, look up related docs via FK, construct view row, upsert.

**Phase 3 — Distributive aggregates (COUNT, SUM, AVG):**
- Delta rule: Incremental add/subtract per group
- Auxiliary state: Running sum+count per group key
- Handles: `Authors { name, _count { books } }`

**Phase 4 — Non-distributive aggregates (MIN, MAX) and complex patterns:**
- Requires sorted multisets or group rescans
- Handles: Full aggregate views

**Phase 5 — ORDER BY + LIMIT, DISTINCT, lens transforms:**
- Boundary buffers, count tables, lens delta propagation
- The hardest cases

**Fallback strategy:** For any view query that falls outside the current phase's supported patterns, fall back to full refresh (`refreshViews`). This ensures correctness while incrementally expanding IVM coverage.

### 5.4 Delta Representation

The Z-set model maps naturally to DefraDB's `core.Doc`:

```go
type DeltaDoc struct {
    Doc    core.Doc     // The document (field values)
    Weight int          // +1 for insert, -1 for delete
}
```

An update is represented as two DeltaDocs: `{old_doc, -1}` and `{new_doc, +1}`.

For the event-driven approach, the delta is constructed from the event:
1. Receive `event.Update{DocID, CollectionID, Block}`
2. Read the **current** doc state from the datastore (this is the post-mutation state)
3. For creates: delta = `[{new_doc, +1}]`
4. For deletes: delta = `[{old_doc, -1}]` — but old doc state is no longer in the datastore. Options:
   - Read from the view cache (the previous view row for this source doc)
   - Decode the block to extract the old state
   - Maintain a "previous state" store alongside the view cache
5. For updates: delta = `[{old_doc, -1}, {new_doc, +1}]`

**Recommended approach:** Maintain a reverse mapping from `{sourceCollectionID, sourceDocID}` to view cache keys. On update, read the previous view row from the cache, compute the new view row from the current source state, and apply the delta.

### 5.5 Arrangement Storage

For join-based views, the IVM system needs indexed copies of source collection data (arrangements). DefraDB's existing secondary indexes can serve this role:

**When existing indexes suffice:** If the view's join condition matches an existing secondary index on the joined collection, use that index for delta probing. No new storage needed.

**When new indexes are needed:** Create IVM-specific arrangements stored in the Datastore:

```
/{colShortID}/arr/{viewShortID}/{joinFieldID}/{fieldValue}/{docID}  -> doc bytes
```

These would be maintained alongside the regular index maintenance in `save()` / `applyDelete()`. The key encoding uses the existing `internal/encoding/field_value.go` primitives for sort-order-preserving field value encoding.

**Arrangement sharing:** If multiple views join on the same collection field, a single arrangement can serve all of them — the same optimization that makes Materialize's differential dataflow efficient.

---

## Appendix A: Auxiliary State Requirements by Operator

| Operator | Auxiliary State | Size | Storage Key Pattern |
|----------|----------------|------|---------------------|
| Selection (filter) | None | O(1) | N/A |
| Projection (bag) | None | O(1) | N/A |
| Projection (DISTINCT) | Count table: tuple -> count | O(\|R\|) | `/{col}/aux/{view}/distinct/{tupleHash}` |
| Join | Indexed copies of both sides | O(\|R\| + \|S\|) | Existing secondary indexes or `/{col}/arr/...` |
| GROUP BY + COUNT | Running count per group | O(\|groups\|) | `/{col}/aux/{view}/count/{groupKey}` |
| GROUP BY + SUM | Running sum + count per group | O(\|groups\|) | `/{col}/aux/{view}/sum/{groupKey}` |
| GROUP BY + AVG | Running sum + count per group | O(\|groups\|) | Same as SUM |
| GROUP BY + MIN/MAX | Sorted multiset per group | O(\|R\|) | `/{col}/aux/{view}/minmax/{groupKey}/{value}` |
| GROUP BY + COUNT DISTINCT | Per-group per-value counts | O(\|R\|) | `/{col}/aux/{view}/cdist/{groupKey}/{value}` |
| DISTINCT | Count table: tuple -> count | O(\|R\|) | `/{col}/aux/{view}/distinct/{tupleHash}` |
| Anti-Join | Match counts + copies of R, S | O(\|R\| + \|S\|) | `/{col}/aux/{view}/antijoin/{rKey}` |
| ORDER BY | Sorted structure | O(\|R\|) | In-memory or `/{col}/aux/{view}/order/{sortKey}` |
| LIMIT n | Boundary buffer | O(n) | In-memory |

---

## Appendix B: Key Files Reference

### Core IVM Integration Points

| Area | File | Key Functions/Types |
|------|------|-------------------|
| View definition | `internal/db/view.go` | `addView()`, `buildViewCache()`, `clearViewCache()`, `refreshViews()` |
| View plan node | `internal/planner/view.go` | `viewNode`, `cachedViewFetcher` |
| Event bus | `event/event.go` | `Update`, `MergeComplete`, `Bus` interface |
| Event bus impl | `event/channel_bus.go` | `channelBus`, `Publish()`, `Subscribe()` |
| Event emission | `internal/db/document.go` | `save()` — `txn.OnSuccess` + `sendUpdate` |
| Delete emission | `internal/db/document_delete.go` | `applyDelete()` — `txn.OnSuccess` + `sendUpdate` |
| P2P events | `internal/db/p2p.go` | `sendUpdate()` — dual publish (bus + P2P) |
| Merge flow | `internal/db/merge.go` | `executeMerge()`, `MergeComplete` event |
| Subscription example | `internal/db/subscriptions.go` | `handleSubscription()` — event subscriber pattern |
| Transaction hooks | `internal/datastore/txn.go` | `OnSuccess()`, `OnSuccessAsync()` |

### Planner Architecture

| Area | File | Key Types |
|------|------|-----------|
| Plan interface | `internal/planner/plan.go` | `planNode` interface |
| Planner | `internal/planner/planner.go` | `Planner`, `MakePlan()`, `expandPlan()` |
| Source selection | `internal/planner/datasource.go` | `getCollectionScanPlan()` |
| Select node | `internal/planner/select.go` | `selectNode`, `selectTopNode` |
| Scan node | `internal/planner/scan.go` | `scanNode`, `multiScanNode` |
| Join nodes | `internal/planner/type_join.go` | `invertibleTypeJoin`, `typeJoinOne`, `typeJoinMany` |
| Group node | `internal/planner/group.go` | `groupNode` |
| Aggregates | `internal/planner/count.go`, `sum.go`, `average.go`, `min.go`, `max.go` | `countNode`, `sumNode`, etc. |
| Mapper | `internal/planner/mapper/` | `Select`, `Targetable`, `Filter`, `ToSelect()` |
| Filter utilities | `internal/planner/filter/` | `SplitByFields()`, `Merge()`, etc. |

### Storage Architecture

| Area | File | Key Types |
|------|------|-----------|
| Multi-store | `internal/datastore/multi.go` | `Multistore` |
| Transaction | `internal/datastore/txn.go` | `BasicTxn`, `Txn` interface |
| Keyedstore | `internal/datastore/keyedstore.go` | `Keyedstore`, `Key` interface |
| All key types | `internal/keys/` | `DataStoreKey`, `IndexDataStoreKey`, `ViewCacheKey`, etc. |
| View cache key | `internal/keys/datastore_view_item.go` | `ViewCacheKey` |
| Value encoding | `internal/encoding/field_value.go` | `EncodeFieldValue()` |
| Index impl | `internal/db/index.go` | `collectionSimpleIndex`, `collectionUniqueIndex` |
| Index maintenance | `internal/db/collection_index.go` | `addDocToIndex()`, `updateIndexedDoc()` |
| CRDT layer | `internal/core/crdt/` | `LWW`, `Counter`, `DocComposite`, `FieldLevelCRDT` |
| Block/DAG | `internal/core/block/store.go` | `AddDelta()`, `ProcessBlock()` |
| Collection metadata | `internal/db/description/collection_store.go` | `collectionStore.Write()` |
| View item marshal | `internal/core/view_item.go` | `MarshalViewItem()`, `UnmarshalViewItem()` |

---

## Appendix C: Research Sources

### Academic Papers and Surveys

- **OpenIVM: a SQL-to-SQL Compiler for Incremental Computations** (arXiv 2404.16486) — SQL-to-SQL compilation, Z-relation ring algebra, compositional delta rules
- **Recent Increments in Incremental View Maintenance** (arXiv 2404.17679) — IVM survey, taxonomy (eager/lazy, top-down/bottom-up), DBToaster, F-IVM, ring-based IVM
- **DBSP: Automatic Incremental View Maintenance** (VLDB 2023, Budiu et al.) — Formal algebraic framework, Z-sets, stream operators, integration/differentiation
- **Differential Dataflow** (McSherry 2013+) — Collections of (data, time, diff) triples, arrangements, partial orders
- **Foreign Keys Open the Door for Faster IVM** (Amazon Science) — FK-aware optimizations for join delta propagation
- **Noria: Partially Stateful Dataflow** (OSDI'18, Gjengset et al.) — Partial state, upqueries, eviction
- **Implementing IVM in Nested Data Models** (Mumick) — IVM for non-flat/hierarchical data

### Practical Systems

- **pg_ivm** (github.com/sraoss/pg_ivm) — PostgreSQL IVM extension, trigger-based, counting approach
- **Materialize** (materialize.com) — Streaming SQL database on Differential Dataflow
- **Feldera** (feldera.com) — Streaming pipeline on DBSP
- **Apache Flink SQL** — Changelog streams with retraction for streaming IVM

### DefraDB Reference

- **Volcano Model** — Graefe, "Volcano — An Extensible and Parallel Query Evaluation System" (1994)
- **DefraDB CLAUDE.md** — Architecture overview, request pipeline, key packages
- **DefraDB planner/doc.go** — Volcano model documentation within the codebase

### Collected Research Links

See `IVM_RESEARCH_LINKS.md` for the full set of research URLs explored during this investigation.

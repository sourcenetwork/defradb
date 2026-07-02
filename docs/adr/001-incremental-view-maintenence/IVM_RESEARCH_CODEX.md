# Incremental View Maintenance Research Notes

Date: 2026-04-30

Status: research and context gathering only. This is not the architecture plan.

Scope:

- Expand the starting points in `IVM_RESEARCH_LINKS.md` with additional primary sources and codebase investigation.
- Survey the current IVM landscape: academic systems, production systems, and implementation patterns.
- Relate those ideas to DefraDB's current query planner, view model, materialized view cache, event flow, and CRDT/P2P constraints.
- Keep the target direction in view: compile a DefraDB view query into a realtime IVM process using ideas from differential dataflow, DBSP-style delta algebra, and query compilation, while preserving the existing Volcano-style planner as much as is practical.

## Executive Findings

1. DefraDB already has a strong snapshot query execution foundation. The planner maps GraphQL requests into a Volcano-style `planNode` graph, where each node is initialized, started, and repeatedly pulled with `Next()`/`Value()`. That shape is useful for full refresh and initial state construction, but it does not by itself encode deltas, operator state, timestamps, multiplicities, or progress.

2. The current materialized view implementation is full-clear/full-rebuild. `internal/db/view.go` clears all cached rows for a materialized view, runs a maximal select through the planner, serializes each output row, and stores it under a key derived from the view collection root ID plus an ordinal result-set position. This cache shape is not suitable for IVM because result ordinals are unstable under inserts, deletes, ordering changes, joins, and grouping.

3. A serious IVM design for DefraDB needs a separate delta-maintenance layer generated from the same mapped query representation used by the planner. It can reuse query analysis, mapping, filters, field dependencies, relation structure, and index choices, but the runtime interface should be an incremental operator graph, not a direct reuse of pull-based `planNode.Next()`.

4. The strongest research fit is a hybrid of:
   - DBSP/differential dataflow: signed changes over collections, durable arrangements/indexes, timestamps/frontiers, and composable delta operators.
   - OpenIVM/DBToaster: query compilation from a declarative query into maintenance programs and auxiliary state.
   - pg_ivm/Snowflake dynamic tables/Materialize: practical operator coverage matrices, fallback behavior, and implementation lessons from production-like systems.

5. DefraDB-specific complexity is higher than ordinary SQL IVM because views are GraphQL-shaped, relations can produce nested documents, Lens transforms can arbitrarily reshape row streams, document commits are CRDT/DAG-backed, remote updates can arrive through P2P merge paths, and access control interacts poorly with shared materialized state.

6. The most important research conclusion for the later architecture phase is that IVM cannot be treated as "run the existing view query on every event and patch the cache." That is closer to the current subscription model. Real IVM needs stable view identities, before/after row extraction, signed deltas, auxiliary indexes, idempotent update processing, and operator-specific maintenance rules.

## Terminology

- Base collection: A normal DefraDB collection that stores source documents.
- View collection: A DefraDB collection whose `CollectionVersion.Query` contains a `client.QuerySource`.
- Materialized view: A view whose result is cached under view-cache datastore keys and read from cache.
- Virtual view: A view evaluated by executing its stored query at read time.
- Delta: A signed change to a logical collection. Insertions are positive; deletions are negative; updates are usually represented as a deletion of the old row plus insertion of the new row.
- Arrangement: A durable indexed representation of an intermediate collection, used by differential/dataflow systems to join and aggregate changes efficiently.
- Auxiliary state: Any persisted intermediate state needed to maintain a view incrementally, not just the final result rows.
- Frontier/checkpoint: A recorded notion of how far the IVM process has applied input changes.

## External Landscape

### Classical Materialized View Maintenance

The long-running database literature starts from the observation that a materialized view can be maintained by applying a derived delta query after each base-table change instead of recomputing the entire view. The Wisconsin SIGMOD 2000 materialized view selection work is useful background for cost tradeoffs, especially the tension between query speed, maintenance cost, and storage overhead.

Relevance to DefraDB:

- The current materialized view cache is all-or-nothing: either read from cached rows or evaluate the view query on demand.
- IVM adds a third dimension: cached result rows plus maintenance state.
- Cost-based decisions should not only ask "materialized or not?" but also "which intermediate state should be maintained?"

Source:

- [Materialized View Selection and Maintenance Using Multi-query Optimization, SIGMOD 2000](https://pages.cs.wisc.edu/~beyer/papers/matview_sigmod00.pdf)

### PostgreSQL pg_ivm

`pg_ivm` is a PostgreSQL extension that implements incremental maintenance for immediate materialized views. It is valuable because it shows what it looks like to retrofit IVM into a mature Volcano-style SQL database rather than designing a dataflow database from scratch. The implementation hooks into PostgreSQL's parser, rewrite, executor, trigger, and materialized view code paths.

Key ideas:

- IVM is attached to view creation and refresh semantics rather than implemented only as an external worker.
- Immediate maintenance relies on base table changes producing maintenance actions for dependent views.
- Supported SQL is intentionally constrained. Practical systems draw a boundary around operators they can maintain correctly and cheaply.
- PostgreSQL integration needs parse analysis, dependency tracking, trigger generation, and executor support.

Applicability to DefraDB:

- DefraDB's planner is also iterator-oriented, so pg_ivm is the closest "retrofit IVM into an existing DB runtime" reference.
- The main lesson is not to reuse the normal executor blindly. Instead, compile a maintenance representation at view-definition time and attach it to dependency metadata.
- DefraDB should expect an explicit support matrix, with fallback to full refresh or non-IVM materialization for unsupported views.

Limits:

- PostgreSQL tables are tuple-oriented and transactionally centralized. DefraDB documents, relations, CRDT blocks, P2P merges, and GraphQL-shaped outputs introduce different state and identity problems.

Sources:

- [pg_ivm repository](https://github.com/sraoss/pg_ivm)
- [pg_ivm README](https://github.com/sraoss/pg_ivm/blob/main/README.md)
- [pg_ivm `createas.c`](https://github.com/sraoss/pg_ivm/blob/4baea1ef1439dc2bd468d0ef2822b6190543bdfe/createas.c#L335)
- [pg_ivm `matview.c`](https://github.com/sraoss/pg_ivm/blob/4baea1ef1439dc2bd468d0ef2822b6190543bdfe/matview.c#L180)
- [pg_ivm `subselect.c`](https://github.com/sraoss/pg_ivm/blob/4baea1ef1439dc2bd468d0ef2822b6190543bdfe/subselect.c)

### OpenIVM

OpenIVM describes a SQL-to-SQL compiler for incremental computations. It takes a declarative query and generates SQL maintenance logic instead of introducing a new database runtime. This is important for DefraDB because the likely first-class artifact is not a standalone stream processor; it is a compiled maintenance plan integrated with existing query and storage components.

Key ideas:

- Compile view maintenance from declarative queries into executable maintenance programs.
- Treat arbitrary updates as first-class, not only append-only streams.
- Use algebraic query representation to derive incremental programs.
- Keep the target execution engine familiar by compiling back into a database language.

Applicability to DefraDB:

- DefraDB can compile from `mapper.Select` or a closely related algebraic IR into an IVM operator graph.
- The target of compilation would likely be Go maintenance operators and datastore state, not SQL.
- The compiler boundary should sit after GraphQL request mapping and before physical operator selection.

Limits:

- OpenIVM is SQL-centered. DefraDB needs to account for document identity, nested selection, GraphQL relation traversal, CRDT commits, and Lens transforms.

Source:

- [OpenIVM: a SQL-to-SQL Compiler for Incremental Computations](https://arxiv.org/html/2404.16486v1)

### DBToaster and Higher-order IVM

DBToaster is one of the most relevant research systems for DefraDB's desired "query compilation" direction. It uses recursive finite differencing and materializes higher-order delta views so that each update can be applied with low latency.

Key ideas:

- Compile a query into trigger-like maintenance code.
- Maintain auxiliary views, not just the final result.
- Higher-order deltas can remove expensive repeated work from update-time maintenance.
- Averages and other derived aggregates are often best maintained as simpler pieces, such as sum plus count.

Applicability to DefraDB:

- DefraDB view maintenance will need auxiliary state for joins, aggregates, counts, ordering, and duplicate/multiplicity handling.
- Query compilation can specialize maintenance logic to the exact view rather than using one generic "re-run query" operator.
- For view queries with joins, a DBToaster-style approach suggests maintaining per-join-key indexes and partial aggregates.

Limits:

- DBToaster targets relational SQL and update streams, not CRDT document DAGs.
- Fully recursive higher-order IVM can be memory-intensive. DefraDB will need conservative heuristics for which auxiliary state is worth maintaining.

Sources:

- [DBToaster: higher-order delta processing for dynamic, frequently fresh views](https://link.springer.com/article/10.1007/s00778-013-0348-4)
- [VLDB Journal DBToaster article page](https://vldb.org/vldb_journal/index.php/component/article_manager/article/1285)

### Differential Dataflow and Materialize

Differential dataflow represents changing collections as records annotated with logical time and signed differences. Operators transform streams of differences while retaining indexed state for efficient future updates. Materialize is the production system most closely associated with this model for SQL views.

Key ideas:

- Data is modeled as collections that change over time via signed diffs.
- Logical time and progress tracking let the system know when outputs are complete for a frontier.
- Arrangements provide maintained indexes over intermediate collections.
- The model handles joins, aggregation, recursion/iteration, and arbitrary input changes more naturally than trigger-only approaches.

Applicability to DefraDB:

- The diff representation maps well to document updates if DefraDB can derive old and new logical rows.
- Arrangements map to durable per-view/per-operator indexes in the datastore.
- Differential's "collection at time" model is a useful way to reason about CRDT/P2P convergence, even if DefraDB chooses a simpler time domain for the first implementation.
- Materialize's approach demonstrates that SQL views can be compiled into persistent dataflows rather than recomputed.

Limits:

- Differential dataflow is a runtime model, not just an optimizer rule. Adopting it deeply would add substantial machinery: time domains, progress/frontiers, compaction, arrangement maintenance, and dataflow scheduling.
- DefraDB's update events currently expose a document/CID-level notification, not a full logical row delta stream.

Sources:

- [Differential Dataflow, CIDR 2013](https://www.microsoft.com/en-us/research/publication/differential-dataflow/)
- [Differential Dataflow paper PDF](https://www.cidrdb.org/cidr2013/Papers/CIDR13_Paper111.pdf)
- [Materialize: Life in Differential Dataflow](https://materialize.com/blog/life-in-differential-dataflow/)
- [Materialize Architecture](https://materialize.com/blog/materialize-architecture/)

### DBSP and Feldera

DBSP is a formal model and intermediate representation for incrementalizing rich query languages. Feldera builds on DBSP and presents "universal IVM" as an approach where batch, streaming, and incremental processing use the same algebraic foundation.

Key ideas:

- Queries are represented as circuits/operators over streams of changes.
- Incrementalization is a property of the compiled circuit, not a hand-written operator per query.
- The model handles rich SQL-like query fragments including joins and aggregation.
- It offers a useful separation between declarative query, incremental IR, and execution runtime.

Applicability to DefraDB:

- DBSP is the cleanest conceptual fit for "compile a view query into an IVM process."
- DefraDB could introduce an internal IVM IR inspired by DBSP without adopting Feldera or DBSP wholesale.
- The IR could be generated from `mapper.Select`, optimized with DefraDB's existing index and relation metadata, and lowered to Go operators with datastore-backed state.

Limits:

- The formal model assumes a clean stream relation abstraction. DefraDB first needs a reliable translation from CRDT document changes to relation-like deltas.

Sources:

- [DBSP: Automatic Incremental View Maintenance for Rich Query Languages](https://arxiv.org/abs/2203.16684)
- [DBSP PVLDB paper PDF](https://www.vldb.org/pvldb/vol16/p1601-budiu.pdf)
- [Feldera: Universal Incremental View Maintenance](https://www.feldera.com/blog/universal-ivm)

### Snowflake Dynamic Tables

Snowflake's dynamic tables documentation is useful because it gives a production-style operator support matrix. It describes which query operators are incrementally maintainable, which are expensive, and which trigger full refresh behavior.

Key ideas:

- Incremental maintenance is not uniformly cheap across operators.
- Simple projections, filters, and many joins can be maintained incrementally.
- Aggregates need per-group maintenance state.
- `ORDER BY`, limits, window functions, subqueries, and complex expressions often carry restrictions or higher cost.
- Production systems often expose refresh modes and fallbacks instead of promising universal incrementalization.

Applicability to DefraDB:

- DefraDB should treat operator coverage as an explicit compatibility contract.
- This is a practical template for classifying GraphQL selection features into "incremental", "incremental with auxiliary state", "expensive", and "fallback."

Source:

- [Snowflake dynamic tables: performance of incremental refresh operators](https://docs.snowflake.com/en/en/user-guide/dynamic-tables-performance-incremental-operators)

### F-IVM, Rings, and Factorization

F-IVM extends higher-order IVM using factorized computation and ring-valued payloads. It is particularly useful for joins with aggregates and analytical workloads over normalized relational data.

Key ideas:

- Views can be represented as functions from keys to payloads.
- Inserts and deletes are modeled with positive and negative payloads.
- A hierarchy of simpler views can reduce update cost and memory.
- Factorization avoids materializing unnecessary Cartesian products in joins.

Applicability to DefraDB:

- GraphQL relation traversal can easily create fan-out joins. Factorized state may be essential to avoid exploding nested result maintenance.
- A "key to payload" representation maps cleanly to view result keys, group keys, join keys, and aggregate payloads.
- The ring abstraction is relevant for counts, sums, multiplicities, and provenance-like state.

Limits:

- DefraDB's output is nested documents, while F-IVM is framed around relational analytics. The useful part is the internal state model, not the external result shape.

Sources:

- [Incremental View Maintenance with Triple Lock Factorization Benefits](https://www.cs.ox.ac.uk/dan.olteanu/papers/no-sigmod18.pdf)
- [F-IVM: analytics over relational databases under updates](https://link.springer.com/article/10.1007/s00778-023-00817-w)

### Recent Fine-grained IVM Theory

Recent IVM theory studies optimal update time, enumeration delay, and memory for classes of conjunctive queries. Work such as IVM epsilon and q-hierarchical query maintenance matters because it explains why some joins are inherently harder than others.

Key ideas:

- Query shape determines whether constant or sublinear update time is possible.
- Acyclic, hierarchical, and free-connex query classes have better maintenance properties.
- Triangle-like cyclic joins illustrate worst-case tradeoffs between update time, space, and result enumeration delay.
- Theoretical lower bounds are useful guardrails for product promises.

Applicability to DefraDB:

- DefraDB relation traversal should be classified by join shape. Simple parent/child traversals are very different from cyclic view definitions over several relations.
- A future optimizer can use query-shape classification to choose between IVM, full refresh, partial maintenance, or unsupported status.

Source:

- [Recent Increments in Incremental View Maintenance](https://sigmod.org/wp-content/uploads/2024/09/GemsPODS24-Olteanu.pdf)

### Foreign-key-aware IVM

Foreign keys and functional dependencies can reduce IVM work because they constrain possible join partners and multiplicities. This matters for DefraDB because relation fields encode structural constraints similar to foreign keys, even though they are expressed through document relations rather than SQL DDL.

Key ideas:

- Schema constraints can reduce delta query complexity.
- Key/foreign-key joins are often much cheaper to maintain than unconstrained many-to-many joins.
- Optimizers should exploit dependency metadata in maintenance plans.

Applicability to DefraDB:

- Relation metadata should feed the IVM compiler. One-to-one, one-to-many, and many-to-many traversals should not be maintained the same way.
- DefraDB can use collection schema and relation metadata to identify stable view row keys and efficient reverse-dependency indexes.

Source:

- [Amazon Science: Foreign keys open the door for faster incremental view maintenance](https://www.amazon.science/publications/foreign-keys-open-the-door-for-faster-incremental-view-maintenance)

### Nested and Object-shaped Views

Mumick's work on nested data and view maintenance is relevant because DefraDB views are not only flat relational rows. GraphQL selections naturally produce nested objects and arrays.

Key ideas:

- Nested view maintenance needs careful treatment of identity and containment.
- It may be useful to maintain a flattened internal representation and render nested output at read time.
- Updates inside nested structures can affect multiple output paths.

Applicability to DefraDB:

- DefraDB's `core.Doc` and `DocumentMapping` already track nested fields and relation output structure.
- IVM state should probably not be a single serialized JSON-like output blob for every view row. Maintaining path-level or relation-level state will be more robust.

Source:

- [Mumick: Maintenance of Views in Object-Oriented and Nested Data Models](https://www.kirusa.com/mumick/pspapers/views96PubNestedViews.pdf)

### Industry and Practitioner Signals

Practitioner writing from Sophie Alpert, Materialize, Feldera, MaterializedView.io, Hacker News, and Reddit is less authoritative than papers and source code, but it is still useful for understanding product expectations:

- Users expect materialized views to stay fresh without hand-written refresh jobs.
- Systems frequently advertise realtime or low-latency refresh, but actual semantics vary from immediate consistency to asynchronous eventual consistency.
- Operator limitations surprise users unless clearly surfaced.
- Existing systems often start with a supported subset and expand coverage over time.

Sources:

- [Sophie Alpert: Materialized views are obviously useful](https://sophiebits.com/2025/08/22/materialized-views-are-obviously-useful)
- [MaterializedView.io](https://materializedview.io/)

## DefraDB Current Architecture

### View Definition Model

Relevant files:

- `client/collection_description.go`
- `client/data_definition.md`
- `internal/request/graphql/schema/types/types.go`
- `internal/db/definition_validation.go`

Findings:

- A view is represented as a collection version with `CollectionVersion.Query` set to a `client.QuerySource`.
- `QuerySource` stores a `request.Select` plus an optional Lens transform CID.
- `IsMaterialized` controls whether the view is read from a cache or evaluated on demand.
- The GraphQL `@materialized(if:)` directive defaults materialization to true when omitted.
- Non-view collections cannot currently be non-materialized.
- Materialized views with ACP policy are rejected by definition validation.
- Views may point at other views, which means any IVM design needs a dependency graph, topological refresh/maintenance order, and cycle handling.

Implications for IVM:

- IVM metadata likely belongs beside or under collection version metadata, but the stored `QuerySource` is not sufficient by itself.
- Needed additional metadata includes dependencies, compiled IVM plan identity, view result key strategy, auxiliary state schema, compatibility status, checkpoint/watermark, and invalidation state.
- The optional Lens CID is a major boundary because arbitrary Lens transforms are not generally incrementally maintainable.

### Current Materialized View Refresh

Relevant files:

- `internal/db/view.go`
- `internal/core/view_item.go`
- `internal/keys/datastore_view_item.go`
- `internal/db/collection_define.go`
- `internal/db/description/collection_store.go`
- `tests/integration/view/simple/materialized_test.go`

Findings:

- `DB.addView` wraps the provided view query in `query { ... }`, parses it, extracts the first select, stores it as `client.QuerySource`, adds the collection, reloads definitions, and refreshes materialized views.
- `refreshViews` finds views for a version, skips non-materialized views, clears cache, and rebuilds cache.
- `clearViewCache` deletes all keys under `keys.NewViewCacheColPrefix(shortID)`.
- `buildViewCache` temporarily marks the view collection as non-materialized, saves the collection definition, generates a maximal select for the view collection, runs a selection plan, and writes each output row into the datastore.
- `generateMaximalSelectFromCollection` selects every field recursively while avoiding cycles.
- View cache keys are shaped as `/collection/vi/[CollectionRootID]/[ItemID]`.
- `ItemID` is currently the result-set position, and the code comments already suggest this may change.
- `core.MarshalViewItem` serializes a view item as ordered field values using the document mapping, not as self-describing field/value JSON.
- `core.UnmarshalViewItem` relies on the mapping to reconstruct the output `core.Doc`.
- Integration tests show that materialized views are refreshed when added and can be refreshed later, but they do not automatically update after subsequent document writes unless refresh is invoked.
- The test framework may auto-refresh materialized views before requests unless disabled, which can hide stale-cache behavior in tests.

Implications for IVM:

- The existing cache is a final-result cache, not a maintenance state store.
- Ordinal result keys cannot support incremental delete/update semantics.
- IVM needs stable keys:
  - Source doc ID for one-to-one projections.
  - Composite keys for joins.
  - Group keys for grouped aggregates.
  - View-specific keys for nested relation paths.
  - Ranking/top-k keys for ordered or limited views.
- IVM needs to store auxiliary state separately from result rows. Examples: join indexes, group accumulators, multiplicity counts, ordered multisets, reverse dependencies, processed update IDs.
- The current refresh path mutates collection definition state to force query-time evaluation. IVM should avoid this global mutation pattern.

### Planner and Execution Flow

Relevant files:

- `internal/planner/doc.go`
- `internal/planner/planner.go`
- `internal/planner/operation.go`
- `internal/planner/select.go`
- `internal/planner/datasource.go`
- `internal/planner/view.go`
- `internal/planner/scan.go`
- `internal/planner/type_join.go`
- `internal/planner/group.go`
- `internal/planner/order.go`
- `internal/planner/limit.go`
- `internal/planner/count.go`
- `internal/planner/sum.go`
- `internal/planner/average.go`
- `internal/planner/top.go`
- `internal/planner/pipe.go`
- `internal/planner/multi.go`

Findings:

- The planner package explicitly documents that plan graphs implement the Volcano iterator method.
- `planNode` exposes `Init`, `Start`, `Prefixes`, `Next`, `Value`, `Source`, `Kind`, `DocumentMap`, and `Close`.
- `Planner.MakePlan` maps a request through `mapper.ToOperation`, builds an `Operation`, and runs plan optimization.
- `Planner.MakeSelectionPlan` maps a single select through `mapper.ToSelect`, builds a `Select`, and optimizes.
- `Planner.RunRequest` and `executeRequest` initialize, start, and pull `Next()` until exhausted.
- `Operation` creates child plans for select, mutation, commit, and aggregate request roots.
- `selectTopNode` wraps select execution with grouping, ordering, limits, aggregates, similarity, and child selection behavior.
- `selectNode` initializes sources, filters, doc ID filters, CID prefixes, indexes, aggregate fields, nested selects, version fields, group fields, type joins, and similarity logic.
- `getSource` chooses `p.View` if a collection version has a query; otherwise it scans the base collection.
- `Planner.View` reads materialized views from cache; non-materialized views map the stored query and execute it as a normal select, optionally wrapped in a Lens node.
- `viewNode.Value()` converts between document mappings because view internals and requested output mappings can differ.
- `scanNode` reads collection data through a fetcher with transaction, access control, index, collection, field, filter, order, mapping, and delete visibility context.
- `typeIndexJoin` and related join code can invert joins based on filters and ordering, and it has special handling for primary/secondary scans and orphan/exhaustive behavior.
- `groupNode` is blocking: on first `Next`, it consumes the source, computes grouped joined data, then serves results.
- `orderNode` is blocking: it consumes all source values into a `valuesNode`, sorts, then emits.
- `limitNode` is streaming over its source.
- Aggregates such as count, sum, and average are layered as plan nodes that decorate documents. Average depends on sum and count.
- `pipeNode` provides lazy document caching for multiple consumers or restarts.
- `parallelNode` and `multiScanNode` support parallel/multi-source behavior in the snapshot executor.

Implications for IVM:

- The mapper output and plan construction phase are the correct places to extract view dependencies and operator structure.
- Existing physical `planNode` implementations are not enough for IVM because they do not expose incremental state, delta input/output, or stable operator keys.
- Blocking operators identify the hard IVM cases: group, order, top-level aggregates, joins with fan-out, and Lens transforms.
- Existing optimizer knowledge around relation traversal and index selection should be reused, especially for join maintenance.
- Initial backfill can use the existing snapshot planner. Ongoing maintenance should use compiled delta operators.

### Subscriptions, Events, and Change Flow

Relevant files:

- `event/event.go`
- `internal/db/document.go`
- `internal/db/document_delete.go`
- `internal/db/db.go`
- `internal/db/subscriptions.go`
- `internal/db/p2p/p2p.go`
- `internal/datastore/txn.go`

Findings:

- `event.Update` contains `DocID`, `Cid`, `CollectionID`, a raw block, and flags for retry/relay.
- Add/update/delete writes register `txn.OnSuccess` callbacks that send update events after the underlying datastore transaction commits.
- Delete writes create delete deltas and emit the same update event shape.
- P2P merge processing can publish update events with `IsRelay`.
- Subscriptions listen for update events, create a new transaction, build a planner, transform the event into a subscription select with doc ID and CID filters, run the planner, and discard empty results.
- Current subscriptions are event-driven, but they re-run a selection against current state for each event. They do not maintain persistent view state.
- Transaction success hooks run after commit. A hook can enqueue work or start a separate transaction, but it cannot make the original user transaction and view update atomic without changing the write path.

Implications for IVM:

- The existing event flow is a useful trigger source, but not a complete delta stream.
- IVM needs old and new logical rows, or enough information to derive them deterministically.
- Document updates often need to be treated as delete-old plus insert-new, especially for joins, filters, groups, and order keys.
- Deletions need tombstone-aware extraction.
- Relationship changes can affect two join keys: the old relation target and the new relation target.
- P2P and retries require idempotence. A durable processed-update set keyed by collection/doc/CID or a stronger transaction/update identity will be needed.
- Realtime consistency has an architectural tension:
  - Synchronous IVM inside the user write transaction gives stronger read-after-write semantics but requires write-path integration.
  - Asynchronous IVM from `OnSuccess` is easier to integrate but produces temporary staleness and needs retry/recovery.

### Lens Transforms

Relevant files:

- `internal/planner/lens.go`
- `tests/integration/view/simple/with_transform_test.go`

Findings:

- A Lens node transforms an enumerable stream of maps.
- Lens output may differ in shape and cardinality from input.
- Tests show transforms can copy fields, set default values, filter rows, and return more rows than the input.

Implications for IVM:

- Arbitrary Lens transforms are not incrementally maintainable unless they expose a delta contract.
- Reasonable support boundaries:
  - No Lens support for IVM initially.
  - Lens support only for pure one-input-to-one-output projections with declared dependencies.
  - Lens support through a future Lens delta API that accepts input deltas and emits output deltas.
  - Fallback to full refresh when a materialized view contains a non-incremental Lens.

## Operator-level IVM Implications for DefraDB

| Query feature | Current snapshot behavior | Incremental maintenance requirement | Research alignment |
| --- | --- | --- | --- |
| Projection | `selectNode` maps selected fields into `core.Doc` output | Recompute projected fields for changed docs; update result row by stable key | DBSP map operator; Snowflake scalar projection |
| Scalar filters | `selectNode` applies filters while scanning | Need before/after predicate result; emit insert, delete, or update | Classical delta rules; DBSP filter |
| Doc ID filter | Used heavily in subscriptions and point lookups | Straightforward if updates include doc ID | Existing event flow helps |
| CID/version selection | Planner can use CID prefixes | Hard for IVM if views are over historical versions or DAG-specific state | Needs explicit time/CID semantics |
| Base scan | `scanNode` fetches current docs from datastore/indexes | Need base collection delta extraction and optional initial snapshot | Differential input collection |
| One-to-one relation | Type join machinery resolves relation traversal | Maintain reverse dependency from target/source relation key | FK-aware IVM |
| One-to-many relation | Can fan out nested child docs | Maintain per-parent child set and emit nested result changes | Factorized IVM; arrangements |
| Many-to-many/cyclic joins | Snapshot planner can evaluate if expressible | Potentially expensive; needs query-shape classification and indexes | Recent IVM theory; F-IVM |
| Group by | `groupNode` consumes all input and joins/group data | Maintain per-group accumulators and membership counts | DBToaster; F-IVM; Snowflake |
| Count | Aggregate nodes decorate documents | Maintain integer payload per key; handle negative diffs | Ring/multiset semantics |
| Sum | Aggregate over scalar fields/child docs | Maintain sum plus membership/multiplicity | Ring semantics |
| Average | Computed using sum and count | Maintain sum and count separately; render quotient | DBToaster piecewise materialization |
| Min/max | Snapshot aggregation can scan values | Maintain ordered multiset or heap per group; deletions are hard | Arrangement/order-state requirement |
| Order by | `orderNode` consumes all input then sorts | Maintain ordered index over result keys; update ranks | Differential arrangements |
| Limit/top-k | `limitNode` streams over sorted/unsorted source | Maintain top-k plus boundary candidates; changes can add/remove many visible rows | Production systems often restrict |
| Nested selects | Planner recursively maps child selections | Need internal flat/path state or nested delta representation | Nested view maintenance |
| View over view | `getSource` routes to `p.View` | Need dependency DAG and propagated deltas between views | Dataflow graph model |
| Materialized view cache | Reads serialized final rows by ordinal | Need stable result keys and separate auxiliary state | All practical IVM systems |
| Lens transform | `lensNode` can change shape/cardinality | Needs declared delta semantics or fallback | Unsupported in generic IVM |
| ACP/DAC | Scan fetchers check access during read | Shared materialized state may leak data unless policy model is explicit | Existing ACP restriction is relevant |
| P2P remote update | Merge emits update events | Need idempotent, convergent maintenance under replay/retry | Differential time/progress model helps |

## Fit With the Existing Volcano Planner

The existing planner should be treated as the source of query meaning and snapshot execution, not as the IVM runtime.

What can be reused:

- GraphQL parsing and request mapping.
- `mapper.Select` and document mapping metadata.
- Collection and relation definitions.
- Filter analysis.
- Index selection heuristics.
- Existing scan and join logic for initial backfill.
- Existing plan optimization as a source of physical hints.
- Rendering logic from internal docs to requested output maps.

What does not transfer directly:

- Pull-based `Next()` execution.
- Blocking group/order operators that assume full-source consumption.
- Cache keys based on output position.
- A final-row-only materialized cache.
- Event handling that only re-runs a select per updated document.
- Arbitrary Lens stream transforms.

Research-driven design shape for later planning:

- Add an IVM compiler beside the snapshot planner.
- Input: mapped view query plus collection/schema/index metadata.
- Output: a compiled IVM graph with operator state descriptors and result key strategy.
- Runtime: accepts batches of base collection deltas, updates auxiliary state, and emits result deltas.
- Backfill: use the snapshot planner to seed base/result/auxiliary state.
- Read path: read stable result rows from IVM materialized state, then render through existing mapping code.

This is not a final plan, but it captures the architectural pressure from the research: the IVM graph should be generated from the same query model, while the physical execution model should be delta/dataflow-oriented rather than Volcano-pull-oriented.

## DefraDB-specific State Needed for IVM

### View Dependency Metadata

Needed state:

- View collection ID/version/root ID.
- Source collections and fields read by the view query.
- Relation dependencies and traversal direction.
- Dependencies on other views.
- Whether the dependency path includes Lens, group, order, limit, aggregate, similarity, or unsupported operators.
- Dependency graph version and invalidation state.

Why:

- Update routing should not inspect every view for every document event.
- View-over-view maintenance needs topological order.
- Schema changes need invalidation or recompilation.

### Stable Result Identity

Needed state:

- A result key strategy per view.
- Mapping from logical output row to stable key.
- For nested results, path-level or child-row keys.

Candidate key strategies:

- One source document ID for simple one-to-one projections.
- Group key tuple for grouped views.
- Composite source document IDs for joins.
- Relation path key for nested child rows.
- Synthetic stable key with provenance mapping when no natural key exists.

Why:

- Deletes and updates need to locate previous output rows.
- Ordered outputs need stable membership independent of current ordinal rank.
- The current `/collection/vi/[CollectionRootID]/[ItemID]` key shape cannot represent this reliably.

### Base Delta Extraction

Needed state/logic:

- Convert document commit/CID events into logical row deltas.
- Recover old row values for fields used by dependent views.
- Recover new row values at the committed state.
- Represent updates as negative old row plus positive new row.
- Include relation changes, deletes, and branch/CID semantics.

Why:

- Filters need to know if a row entered or left the predicate.
- Joins need old and new join keys.
- Aggregates need old and new aggregate values.
- Idempotence needs a durable update identity.

### Operator State

Needed state examples:

- Per-source arranged rows keyed by doc ID and join keys.
- Reverse dependency indexes from base docs to affected view rows.
- Multiplicity counters for joined rows.
- Per-group aggregate accumulators.
- Ordered indexes for `ORDER BY` and top-k.
- Child membership sets for nested relation output.
- Per-view processed update ledger.

Why:

- The final result cache alone is insufficient to derive later deltas.
- Efficient deletion is impossible without knowing why a row exists.
- Aggregates and joins require state that may not be visible in the final output.

### Consistency and Scheduling State

Needed state:

- View build status: building, active, stale, failed, unsupported.
- Checkpoint/frontier for applied updates.
- Retry queue or durable work log.
- Error and invalidation metadata.
- Optional synchronous/asynchronous maintenance mode.

Why:

- DefraDB needs predictable read semantics.
- Async IVM needs crash recovery.
- P2P replay and retry need idempotence.

## Research-informed Risks

### Stable row identity is foundational

Most IVM algorithms assume tuple identity or relation keys. DefraDB's current view cache is based on result position. That must change before meaningful incremental maintenance can exist.

### Event payloads are insufficient as deltas

The current update event identifies a changed document and CID. It does not directly provide the old and new projected row values needed by filters, joins, groups, and orders. The later architecture must decide whether to decode CRDT deltas, query before/after state, or enrich write-path events.

### Async maintenance changes view freshness semantics

`txn.OnSuccess` callbacks run after commit. If IVM runs there, writes can commit before view state is updated. That may be acceptable for eventually consistent materialized views, but it is not the same as immediate IVM.

### Joins and nested GraphQL output need factorization

Naively materializing every joined nested output row can explode in fan-out cases. F-IVM and differential arrangements point toward maintaining indexed intermediate state rather than only rendered nested documents.

### Lens transforms are an incrementalization boundary

The current Lens API can change cardinality and shape without exposing a delta contract. Generic IVM cannot soundly maintain such transforms.

### Access control is unresolved

DefraDB currently rejects materialized views with ACP policy. IVM will inherit or amplify this issue because cached results and auxiliary state may contain data generated outside a specific reader's authorization context.

### CRDT/P2P updates require idempotence and convergence

Remote relay, retries, branchable documents, and content-addressed commits mean maintenance must tolerate duplicate or out-of-order notifications. Differential dataflow's time/progress ideas are relevant, but DefraDB may need a custom time domain based on transaction order, CID DAG order, or a durable merge sequence.

## Compatibility Classification for Future Planning

This is not a proposed rollout plan, but a research-based classification of likely IVM difficulty.

Likely straightforward:

- One-source projection views.
- Scalar field filters.
- One-to-one row identity by source document ID.
- Count and sum over one collection if old/new values are available.
- View refresh backfill using existing snapshot planner.

Incremental with meaningful auxiliary state:

- One-to-many relation traversal.
- Joins where relation metadata provides key constraints.
- Group by with count/sum/average.
- Nested output rendered from maintained flat/path state.
- View-over-view propagation through a DAG.

Hard or likely later:

- Arbitrary many-to-many/cyclic joins.
- Min/max with deletions.
- Order plus limit/top-k.
- Similarity/vector/search operators.
- CID/time-travel views.
- Views over arbitrary Lens transforms.
- ACP-protected materialized views.
- Strongly immediate IVM across local and P2P writes.

Likely fallback:

- Unsupported operators should either keep using full materialized refresh or remain virtual/non-materialized.
- The system should record why a view is not IVM-compatible.

## Open Questions for the Architecture Phase

1. What freshness contract is required for "realtime" views: same-transaction immediate, read-after-write after commit, or eventually consistent with low-latency async update?

2. What is DefraDB's IVM time domain: datastore transaction order, document CID, composite CRDT head, block order, P2P merge order, or a new durable sequence?

3. Where should old row values come from: pre-write snapshots, CRDT delta decoding, query-at-previous-CID, or an enriched mutation pipeline?

4. Should IVM maintenance write result rows in the same transaction as base writes, or should base writes append durable work that a worker processes?

5. How should materialized view definitions evolve to distinguish full-refresh materialization from incrementally maintained materialization?

6. What result key strategies are valid for each query shape?

7. How much of the existing optimizer should be reused for IVM physical planning versus reimplemented as a separate compiler?

8. How should view-over-view dependencies handle cycles, failures, and invalidation after schema changes?

9. What subset of Lens transforms can be declared incremental?

10. How should ACP/DAC interact with shared cached view state and auxiliary state?

11. What recovery process rebuilds IVM state after crash, corruption, or unsupported schema/query changes?

12. What observability does the IVM process need: lag, last applied update, failed view, rebuild count, fallback reason, state size?

## Research Takeaways for DefraDB

The most useful mental model is:

```text
GraphQL view query
  -> existing parser/mapper/document mapping
  -> IVM query IR
  -> compiled delta operator graph
  -> durable state descriptors and result key strategy
  -> backfill from snapshot planner
  -> ongoing maintenance from base document deltas
```

The existing Volcano planner remains valuable for parsing, semantic mapping, source access, and initial snapshots. The IVM runtime should be closer to DBSP/differential dataflow: collections of signed changes flowing through stateful operators.

For the later architecture document, the first major design decision should not be "which operator do we implement first?" It should be "what is a DefraDB document delta, and what stable keys and timestamps make it safe to apply repeatedly under local writes, deletes, and P2P merges?"

## Source Index

Local code and docs:

- `client/collection_description.go`
- `client/data_definition.md`
- `event/event.go`
- `internal/core/view_item.go`
- `internal/db/collection_define.go`
- `internal/db/db.go`
- `internal/db/definition_validation.go`
- `internal/db/description/collection_store.go`
- `internal/db/document.go`
- `internal/db/document_delete.go`
- `internal/db/p2p/p2p.go`
- `internal/db/subscriptions.go`
- `internal/db/view.go`
- `internal/datastore/txn.go`
- `internal/keys/datastore_view_item.go`
- `internal/planner/doc.go`
- `internal/planner/planner.go`
- `internal/planner/operation.go`
- `internal/planner/select.go`
- `internal/planner/datasource.go`
- `internal/planner/view.go`
- `internal/planner/scan.go`
- `internal/planner/type_join.go`
- `internal/planner/group.go`
- `internal/planner/order.go`
- `internal/planner/limit.go`
- `internal/planner/count.go`
- `internal/planner/sum.go`
- `internal/planner/average.go`
- `internal/planner/top.go`
- `internal/planner/pipe.go`
- `internal/planner/multi.go`
- `internal/planner/lens.go`
- `internal/request/graphql/schema/types/types.go`
- `tests/action/request.go`
- `tests/action/refresh_view.go`
- `tests/integration/view/simple/materialized_test.go`
- `tests/integration/view/simple/with_transform_test.go`

External technical sources:

- [OpenIVM: a SQL-to-SQL Compiler for Incremental Computations](https://arxiv.org/html/2404.16486v1)
- [Recent Increments in Incremental View Maintenance](https://sigmod.org/wp-content/uploads/2024/09/GemsPODS24-Olteanu.pdf)
- [DBSP: Automatic Incremental View Maintenance for Rich Query Languages](https://arxiv.org/abs/2203.16684)
- [DBSP PVLDB paper PDF](https://www.vldb.org/pvldb/vol16/p1601-budiu.pdf)
- [Differential Dataflow, CIDR 2013](https://www.microsoft.com/en-us/research/publication/differential-dataflow/)
- [Differential Dataflow paper PDF](https://www.cidrdb.org/cidr2013/Papers/CIDR13_Paper111.pdf)
- [Materialize: Life in Differential Dataflow](https://materialize.com/blog/life-in-differential-dataflow/)
- [Materialize Architecture](https://materialize.com/blog/materialize-architecture/)
- [Feldera: Universal Incremental View Maintenance](https://www.feldera.com/blog/universal-ivm)
- [DBToaster: higher-order delta processing for dynamic, frequently fresh views](https://link.springer.com/article/10.1007/s00778-013-0348-4)
- [VLDB Journal DBToaster article page](https://vldb.org/vldb_journal/index.php/component/article_manager/article/1285)
- [pg_ivm repository](https://github.com/sraoss/pg_ivm)
- [pg_ivm README](https://github.com/sraoss/pg_ivm/blob/main/README.md)
- [Snowflake dynamic tables: performance of incremental refresh operators](https://docs.snowflake.com/en/en/user-guide/dynamic-tables-performance-incremental-operators)
- [Incremental View Maintenance with Triple Lock Factorization Benefits](https://www.cs.ox.ac.uk/dan.olteanu/papers/no-sigmod18.pdf)
- [F-IVM: analytics over relational databases under updates](https://link.springer.com/article/10.1007/s00778-023-00817-w)
- [Amazon Science: Foreign keys open the door for faster incremental view maintenance](https://www.amazon.science/publications/foreign-keys-open-the-door-for-faster-incremental-view-maintenance)
- [Mumick: Maintenance of Views in Object-Oriented and Nested Data Models](https://www.kirusa.com/mumick/pspapers/views96PubNestedViews.pdf)
- [Materialized View Selection and Maintenance Using Multi-query Optimization, SIGMOD 2000](https://pages.cs.wisc.edu/~beyer/papers/matview_sigmod00.pdf)

External background sources:

- [Sophie Alpert: Materialized views are obviously useful](https://sophiebits.com/2025/08/22/materialized-views-are-obviously-useful)
- [MaterializedView.io](https://materializedview.io/)

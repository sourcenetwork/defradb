# Incremental View Maintenance Research Notes

Date: 2026-04-30

Status: research and context gathering. This is not an architecture plan.

Seed material: `IVM_RESEARCH_LINKS.md`

Research lanes covered:

- Academic and state-of-the-art IVM algorithms.
- Concrete IVM systems and production database implementations.
- DefraDB query parser, mapper, planner, and execution flow.
- DefraDB view definition, materialization, and cache behavior.
- DefraDB write path, transactions, events, indexes, CRDT merge, subscriptions, and sync.

The motivating target is an eventual design that uses the existing Volcano-like planner as much as possible, while exploring differential dataflow, DBSP, and query-compilation ideas to turn a view query into a continuously maintained process.

## Executive Findings

The modern IVM landscape has converged on a few common ideas:

- Use bag or Z-set semantics internally, even if the external API looks set-like. Inserts and deletes become signed multiplicities. Updates become delete-old plus insert-new.
- Keep auxiliary state. Joins need indexed base or intermediate state. Aggregates need group state. Distinct and set-visible outputs need counts. Min/max need candidate support state or fallback recomputation for affected groups.
- Treat IVM as query compilation, not only as caching. DBSP, Feldera, OpenIVM, DBToaster, Materialize, RisingWave, Flink, and Snowflake all expose variants of "compile a query into a delta-maintenance program."
- Backfill and reinitialization are first-class problems. Creating a maintained view requires an initial consistent snapshot, then a clean handoff to the live change stream.
- Production systems almost always combine incremental and full refresh. They need escape hatches for unsupported SQL, expensive change volumes, source schema changes, policy changes, and state corruption.

The DefraDB codebase already has useful pieces:

- The planner has a clear pull-based `planNode` interface in `internal/planner/planner.go:35`.
- Query requests pass through parser -> request model -> mapper -> plan graph -> iterator execution.
- Views are already represented as collection versions with a stored `QuerySource`.
- Current materialized view refresh uses the normal planner to rebuild a cache, which is a good correctness oracle for any future incremental implementation.
- Transactions expose success callbacks, writes publish structured update events, and secondary indexes already have incremental maintenance code paths.

The largest gaps relative to IVM are:

- Materialized view cache entries are ordinal rows, not stable tuple keys with multiplicities.
- There is no persisted dependency graph from base collections/fields to dependent views.
- Update events expose document ID, commit CID, collection ID, and block bytes, but not a ready old/new relational delta for the fields used by each view.
- The planner is pull-based and ephemeral. IVM needs push/update-oriented, stateful maintenance operators.
- DefraDB's CRDT, P2P merge, branchable collections, lenses, ACP, nested documents, and graph-style relationships make the problem richer than ordinary single-writer SQL triggers.

## DefraDB Current Landscape

### Request And Query Flow

Request execution starts in `internal/db/request.go:22`. The flow is:

1. Build a GraphQL AST.
2. Ignore introspection when appropriate.
3. Parse into DefraDB request structures.
4. Handle subscriptions separately.
5. Construct `planner.New`.
6. Run `RunRequest`.

The parser contract is `core.Parser` in `internal/core/parser.go:41`. The GraphQL parser uses `graphql-go` in `internal/request/graphql/parser.go:60`, validates against the schema in `internal/request/graphql/parser.go:122`, and delegates to `ParseRequest` in `internal/request/graphql/parser/request.go:28`.

Parsed request types live in `client/request`:

- `client/request/request.go:17`: request root with queries, mutations, subscriptions, and operation selections.
- `client/request/select.go:23`: query selection shape, including children, limit, offset, order, filter, doc IDs, CIDs, group flags, and aggregate targets.
- `client/request/filter.go:25`: filters remain map-like at the parsed request boundary.
- `client/request/order.go:18`: order paths are field-path strings.
- `client/request/aggregate.go:19`: aggregate descriptors target host and child fields.

For IVM research, the key observation is that DefraDB already has a typed query/request boundary before planning. This is a candidate input surface for a future "incrementalizable subset" checker or delta compiler.

### Mapper And Logical Shape

Mapping starts with:

- `internal/planner/mapper/mapper.go:53`: `ToOperation`.
- `internal/planner/mapper/mapper.go:102`: `ToSelect`.

The mapper resolves collection names, field mappings, child mappings, filter dependencies, order dependencies, relation IDs, group-by structure, aggregates, and targetability. Runtime rows are `core.Doc{Fields []any}` in `internal/core/doc.go:30`. `DocumentMapping` tracks field indexes, render keys, and child mappings in `internal/core/doc.go:99`, and renders final output in `internal/core/doc.go:217`.

Important mapper behavior for IVM:

- Filters are rewritten from field names into field-index keys and evaluated via `connor.Match`.
- Order paths are rewritten to index chains.
- Aggregates often create hidden dependency fields.
- Child selections and relation fields become nested document mappings.

This means any IVM compiler should not try to parse raw GraphQL again. The mapper already knows which source fields are used, which virtual fields are needed, and how the output document is shaped.

### Volcano Planner Model

The core `planNode` interface is in `internal/planner/planner.go:35`:

- `Init`
- `Start`
- `Prefixes`
- `Next`
- `Value`
- `Source`
- `Kind`
- `DocumentMap`
- `Close`

Normal execution is pull-based. `RunRequest` builds and initializes a plan in `internal/planner/planner.go:817`. Selection execution calls `Start`, repeatedly calls `Next`, reads `Value`, then renders through `DocumentMap.ToMap` in `internal/planner/planner.go:775`. `MakePlan` maps parsed operations, creates an `operationNode`, then calls `optimizePlan` in `internal/planner/planner.go:889`.

Optimization is not a separate cost-based optimizer package. It is expansion and wiring:

- `internal/planner/planner.go:158`: `optimizePlan` and `expandPlan`.
- `internal/planner/planner.go:229`: select-top pipeline wiring.
- `internal/planner/index_helpers.go:158`: index selection priority is filter, relation ID, then order.
- `internal/planner/planner.go:478` and `internal/planner/planner.go:542`: join direction can be inverted when child-side filter or order has an index.
- `internal/planner/filter/split.go:27`: relation filter splitting.
- `internal/planner/filter/merge.go:20`: normalized filter merging.
- `internal/planner/filter/complex.go:22`: complex relation filter handling.

This is enough structure to mine for an incremental plan, but the existing runtime nodes are not themselves IVM operators. They are iterators over a snapshot.

### Core Query Operators

Important planner nodes:

- `operationNode`, `internal/planner/operation.go:24`: top-level wrapper over multiple selections or mutations. Its `Next` drains child plans into one result document at `internal/planner/operation.go:87`.
- `selectTopNode`, `internal/planner/select.go:55`: finalized select pipeline wrapper.
- `selectNode`, `internal/planner/select.go:159`: pulls from source, applies remaining filters and doc-ID checks, and yields docs.
- `scanNode`, `internal/planner/scan.go:39`: owns collection scan state and fetcher setup.
- `scanNode.Init`, `internal/planner/scan.go:66`: initializes fetchers.
- `scanNode.Next`, `internal/planner/scan.go:229`: fetches rows.
- Fetcher wrappers, `internal/db/fetcher/wrapper.go:86`: choose index vs prefix scan and wrap showDeleted, ACP, and filters.
- `typeIndexJoin`, `internal/planner/type_join.go:54`: relation joins.
- `invertibleTypeJoin`, `internal/planner/type_join.go:511`: inverted relation join behavior.
- Main join `Next`, `internal/planner/type_join.go:863`.
- `orderNode`, `internal/planner/order.go:163`: buffers all upstream docs, sorts, and yields.
- `valuesNode`, `internal/planner/values.go:97`: field-index comparison for sorting.
- `groupNode`, `internal/planner/group.go:149`: materializes groups through `join(dataSources, groupByFields, mapping)`.
- `arbitrary_join`, `internal/planner/arbitrary_join.go:177`: group data-source merge logic.
- `countNode`, `internal/planner/count.go:127`: computes count into a virtual field.
- `sumNode`, `internal/planner/sum.go:234`: computes sum into a virtual field.
- `averageNode`, `internal/planner/average.go:40`: depends on generated SUM and COUNT fields.
- `limitNode`, `internal/planner/limit.go:68`: streaming offset and limit wrapper.

IVM relevance by operator:

- Scan can become a source delta input.
- Filter and projection have straightforward delta propagation.
- Joins require maintained indexes or arrangements of the non-changing side.
- Group and aggregate nodes currently recompute from pulled input. IVM needs per-group state.
- Order and limit are not naturally local. They need ordered indexes, top-k state, or an unsupported/fallback policy.
- Nested child rendering should probably be a final rendering step over flat maintained state, rather than the primitive maintained representation.

### Views

Views are ordinary `client.CollectionVersion` values with `Query` set to `client.QuerySource`, not a separate storage type:

- `client/collection_description.go:29`
- `client/collection_description.go:163`

`IsMaterialized` controls cached vs recomputed view behavior:

- `client/collection_description.go:96`

SDL parsing supports `@materialized(if:)`:

- `internal/request/graphql/schema/collection.go:185`
- `internal/request/graphql/schema/collection.go:240`

The public `AddView` path wraps permission checks, identity context, write transaction, and commit in `internal/db/store.go:375`. The core `addView` flow is in `internal/db/view.go:35`:

1. Wrap the input query in a GraphQL `query { ... }`.
2. Parse the SDL and query.
3. Validate the optional Lens CID.
4. Store the query source on the parsed collection definition.
5. Call `addCollections`.
6. Reload schema metadata.
7. Refresh if the view is materialized.

Materialized views are refreshed once on creation in `internal/db/view.go:100`. Explicit `RefreshViews` is transactional in `internal/db/store.go:411`.

Query-time routing:

- `internal/planner/datasource.go:29`: a collection with `Query` routes through `p.View`.
- `internal/planner/view.go:33`: materialized views read cache; non-materialized views plan the stored source query.
- `internal/planner/view.go:165`: cached view fetcher scans cache entries.
- `internal/planner/lens.go:22` and `internal/planner/lens.go:48`: Lens transforms can change cardinality.

### Current Materialized View Behavior

Materialized refresh is a full rebuild:

- `internal/db/view.go:112`: find views, skip non-materialized, clear cache, rebuild cache.
- `internal/db/view.go:174`: temporarily mark the view non-materialized so the planner reads source data rather than stale cache.
- `internal/db/view.go:224`: write cached rows under `keys.NewViewCacheKey(shortID, itemID)`.
- `internal/keys/datastore_view_item.go:22`: view cache key uses a monotonically increasing result index.
- `internal/core/view_item.go:19` and `internal/core/view_item.go:59`: cached row encoding is positional against the current document mapping, not source-document keyed.

Tests confirm the current semantics:

- `tests/integration/view/simple/materialized_test.go:23`: materialized views populate on add.
- `tests/integration/view/simple/materialized_test.go:76`: manual refresh updates cache.
- `tests/integration/view/simple/materialized_test.go:141`: source writes do not automatically update the cache.

This cache format is appropriate for full refresh, but it is not an IVM state model. Real IVM needs stable tuple identity, multiplicity or derivation counts, and auxiliary state for affected groups, joins, and distinct outputs.

### View Lifecycle And Dependencies

There is no direct `DropView`; removal goes through collection patching:

- `internal/db/store.go:218`
- `internal/db/collection_define.go:136`

Deleting a materialized view with cache can fail because cached rows count as documents:

- `internal/db/description/collection_store.go:320`
- `internal/db/description/collection_store.go:472`

Tests cover these differences:

- `tests/integration/collection_version/updates/remove/view_test.go:164`
- `tests/integration/collection_version/updates/remove/view_test.go:213`
- `tests/integration/collection_version/updates/remove/view_test.go:263`

No reverse dependency graph was found from source collections/fields to dependent views. The stored dependency is the view's embedded `QuerySource.Query`. Validation prevents toggling an existing collection between view and non-view, but allows editing query internals:

- `internal/db/definition_validation.go:420`

Materialized views cannot have ACP policy:

- `internal/db/definition_validation.go:1079`

P2P sync preserves query metadata in collection-definition CRDT blocks, but synced views are forced non-materialized locally:

- `internal/core/crdt/collection_definition.go:25`
- `internal/db/p2p/sync_col_versions.go:172`
- `internal/db/p2p/sync_col_versions.go:216`

### Mutation And Write Flow

Public document writes are exposed on `client.Collection`:

- `client/collection.go:38`: add, update, save, delete, filtered update/delete.
- `client/collection.go:62` and `client/collection.go:94`: direct delete vs filtered delete semantics.

GraphQL mutations are parsed as `add_`, `update_`, `delete_`, and `upsert_` in `internal/request/graphql/parser/mutation.go:51`, then dispatched by the planner in `internal/planner/planner.go:138`.

Planner mutation nodes call collection methods directly:

- `internal/planner/add.go:99`
- `internal/planner/update.go:77`
- `internal/planner/delete.go:41`
- `internal/planner/upsert.go:39`

Central write paths:

- `internal/db/document.go:141`: `AddDocument` ensures a transaction, checks access, and calls `c.add`.
- `internal/db/document.go:232`: `c.add` checks existing/deleted state, writes an empty-doc marker if needed, calls `c.save`, and writes secondary indexes.
- `internal/db/document.go:322`: `UpdateDocument` rejects missing/deleted docs before update.
- `internal/db/document.go:482`: update index maintenance happens before CRDT field writes.
- `internal/db/document.go:523`: `c.save` walks dirty fields and creates field deltas.
- `internal/db/document.go:562`: field blocks are stored.
- `internal/db/document.go:582`: composite commit is created.
- `internal/db/document.go:587`: post-commit update/head callbacks are registered.
- `internal/db/document.go:602`: branchable collections write collection-level commits/events linked to the document composite.
- `internal/db/document.go:669`: direct delete removes indexes and calls `applyDelete`.
- `internal/db/document_delete.go:69` and `internal/db/document_delete.go:141`: filtered delete fans out through a selection plan, then deletes matching docs.
- `internal/db/document_update.go:72` and `internal/db/document_update.go:116`: filtered update builds a selection plan, materializes selected docs, applies JSON merge input, then updates.

### Transactions And Hooks

`ensureContextTxn` reuses context transactions or creates a new one:

- `internal/db/txn.go:26`
- `internal/db/txn.go:81`

Nested operations inside explicit context transactions do not self-commit. Transaction callbacks are the current post-commit side-effect mechanism:

- `internal/datastore/txn.go:139`: `Commit` runs success or error callbacks.
- `internal/datastore/txn.go:172`: callback registration.

For research purposes, there are two different hook shapes:

- Async/post-commit: use the existing `txn.OnSuccess` update event path. This is naturally compatible with subscriptions and P2P eventing, but view cache changes are not atomic with base writes.
- In-transaction: update view state before commit. This can make base and view state atomic, but must be carefully integrated with the current ordering of index writes, CRDT commits, and callbacks.

This document does not choose between them. It only notes that immediate IVM systems such as `pg_ivm` update inside the modifying transaction, while log-based and streaming systems frequently decouple commit from maintenance by using a durable change log.

### Commit, CRDT, Merge, And Version Flow

DefraDB is not a plain relational engine with one append-only transaction log. Its write model is block, CRDT, and merge oriented.

Important code paths:

- `internal/core/block/store.go:48`: `coreblock.AddDelta` reads current heads, constructs a block, encrypts/signs when needed, stores it, processes CRDT merge, and returns raw block bytes for events.
- `internal/core/block/store.go:196`: `ProcessBlock` merges a delta and updates headstore state.
- `internal/core/block/store.go:211`: head replacement and merge marking.
- `internal/core/crdt/lww.go:111`: LWW merge semantics, priorities, tie-breaks, and nil-as-delete.
- `internal/core/crdt/composite.go:124`: composite delete moves active field keys into deleted state.
- `internal/planner/commit.go:89`: `_commits` is a DAG scan over headstore/blockstore.
- `internal/planner/commit.go:270`: commit traversal and depth behavior.
- `internal/planner/commit.go:337`: commit field mapping.

IVM implication: a future delta stream cannot assume that "the latest write command" is the only semantic change. P2P blocks and merges may produce effective document-state changes that need to be reflected in maintained views.

### Notifications And Subscriptions

`event.Update` carries:

- document ID
- composite CID
- collection ID
- raw encoded block
- relay/retry flags

Definition:

- `event/event.go:78`

Local writes publish to the event bus and then to P2P:

- `internal/db/p2p.go:26`

Subscriptions listen to `event.UpdateName`, prefilter by document ID and CID, open a fresh transaction, rerun a selection, and suppress empty results:

- `internal/db/subscriptions.go:42`
- `internal/db/subscriptions.go:68`
- `internal/db/subscriptions.go:91`

P2P receive flow:

- `internal/db/p2p/p2p.go:559`: receive a block, sync the DAG, and merge it.
- `internal/db/p2p/p2p.go:576`: emit a relay update.

Merge flow:

- `internal/db/merge.go:40`: merge serialization per doc or collection.
- `internal/db/merge.go:340`: composite block processing.
- `internal/db/merge.go:571`: affected index sync.

Current subscriptions are not IVM. They are event-triggered recomputation for a subscription query. They may still be useful as semantic tests for freshness and visibility.

### Secondary Index Maintenance

Secondary indexes are the closest existing analogue to IVM in the codebase. They already maintain derived state from base documents:

- `internal/db/collection_index.go:68`: add, update, delete, rebuild, and artifact removal.
- `internal/db/index.go:65`: index implementations generate datastore keys.
- `internal/db/index.go:311`: unique constraint checks.
- `internal/db/index.go:419`: index key/value behavior.
- `internal/planner/index_helpers.go:158`: query-side index selection.
- `internal/db/fetcher/wrapper.go:143`: fetcher uses an index when possible, otherwise prefix scan.

For IVM, index maintenance is useful precedent for:

- derived-key encoding
- uniqueness and collision handling
- rebuild-on-definition-change
- write-path integration
- sync and merge after remote changes

### Lens And Transform Behavior

Views can optionally use Lens transforms. Lenses can change cardinality:

- `internal/planner/lens.go:22`
- `internal/planner/lens.go:48`

The lensed fetcher can run migrations at read time:

- `internal/lens/fetcher.go:75`: migration detection and setup.
- `internal/lens/fetcher.go:164`: fetch plus migration path.
- `internal/lens/fetcher.go:292`: datastore update from migrated results.

IVM implication: a transform that can change cardinality is a delta operator in its own right. Unless Lens transforms expose incremental semantics, a future IVM subsystem may need to treat transformed views as unsupported, as a full-refresh boundary, or as a separate compiled transformation stage.

## IVM Semantics And Algorithms

### Terminology

Incremental View Maintenance is the problem of maintaining `V = Q(DB)` after base data changes without recomputing all of `Q(DB)`.

Useful terms:

- Base delta: the change to source data.
- View delta: the change to the view output.
- Immediate maintenance: update the view in the same transaction as the base write.
- Deferred maintenance: update the view after commit, on read, on schedule, or in a background worker.
- Backfill: initial population of the maintained view from historical/source data.
- Handoff: transition from snapshot backfill to live deltas without losing or double-applying changes.
- Multiplicity: the signed count or weight of a tuple in a bag/Z-set.
- Arrangement: indexed maintained state used by differential dataflow systems to make joins and lookups efficient.

### Bags, Z-Sets, And Multiplicity

Modern systems generally model relations as bags or Z-sets internally. A Z-set maps each tuple to an integer weight. A positive weight means insertion. A negative weight means deletion. A zero weight means the tuple is absent after consolidation.

Why this matters:

- Deletes are first-class, not a special case.
- Updates are represented as deleting the old tuple and inserting the new tuple.
- SQL duplicate semantics are representable.
- `DISTINCT` can be represented as "visible if multiplicity is non-zero."
- The same representation can flow through joins, aggregates, and nested operators.

Relevant sources:

- DBSP paper: https://www.vldb.org/pvldb/vol16/p1601-budiu.pdf
- OpenIVM: https://arxiv.org/html/2404.16486v1
- Materialize `SUBSCRIBE` docs expose `mz_diff`: https://materialize.com/docs/sql/subscribe/
- pg_ivm stores hidden count columns for DISTINCT and aggregates: https://github.com/sraoss/pg_ivm

DefraDB relevance:

- Current view cache rows are positional documents.
- A future maintained view likely needs stable view tuple keys and multiplicities, even if rendered output hides multiplicity.
- For set-like document output, count transitions decide whether to insert, update, or remove a visible view row.

### Core Delta Rules

For selection and projection, deltas mostly pass through the same operator:

- `delta(select_p(R)) = select_p(delta(R))`
- `delta(project_a(R)) = project_a(delta(R))`, with multiplicity consolidation.

For joins, a base-table change must be joined with maintained state from the other side. For `R join S`, a simple first-order single-relation update is:

- `delta(R join S) = delta(R) join S`

For multi-relation transactions, one must account for both the old and new sides consistently. Systems either sequence the deltas, use a snapshot timestamp, or include cross terms such as `delta(R) join delta(S)` depending on the model.

For updates:

- Delete old tuple contribution.
- Insert new tuple contribution.
- Consolidate if old and new map to the same view tuple.

For DefraDB, deriving "old tuple" may require reading previous document state or interpreting CRDT deltas. The current update event payload is not yet a ready relational delta.

### Distinct And Duplicate Handling

`DISTINCT` is not just a projection. It requires support counts.

Example:

- Base tuples A and B both project to the same view tuple X.
- If A is deleted, X must stay visible while B still supports it.
- X is deleted only when support count reaches zero.

This is the classic counting-algorithm pattern. pg_ivm uses `__ivm_count__` for `DISTINCT`. DBSP and differential dataflow model the same idea with weights.

DefraDB relevance:

- If a view returns documents with no direct one-to-one base document identity, view rows need derived identity plus support counts.
- Existing cache key by row ordinal cannot support this.

### Aggregates

Aggregates divide into different maintenance classes:

- `COUNT`: additive. Increment/decrement group counts.
- `SUM`: additive. Add/subtract input values.
- `AVG`: maintain `SUM` and `COUNT`, render sum/count.
- `MIN` and `MAX`: non-invertible under deletion unless auxiliary candidate state is kept. When deleting the current min/max, the system must find the next candidate, often by scanning affected group state or maintaining value refcounts/ordered state.
- User-defined aggregates: require algebraic properties or custom delta logic.

pg_ivm supports `count`, `sum`, `avg`, `min`, and `max`, but notes that min/max may require recalculation for affected groups. It adds hidden maintenance columns for aggregate state.

Sources:

- pg_ivm: https://github.com/sraoss/pg_ivm
- PostgreSQL IVM wiki: https://wiki.postgresql.org/wiki/Incremental_View_Maintenance
- DBSP: https://www.vldb.org/pvldb/vol16/p1601-budiu.pdf
- F-IVM and ring payloads: https://link.springer.com/article/10.1007/s00778-023-00817-w

DefraDB relevance:

- Current aggregate nodes are pull-time computations over a snapshot.
- An IVM aggregate needs persistent per-group state, not only a rendered field.
- The mapper already creates hidden dependencies for aggregates. That metadata is useful input to a future aggregate-state compiler.

### Outer Joins, Anti-Joins, Exists, And Nulls

Outer joins are significantly harder than inner joins:

- A right-side insert can remove a null-extended left row and insert one or more matched rows.
- A right-side delete can recreate a null-extended left row if it removes the last match.
- Null behavior and non-strict functions are difficult.

pg_ivm supports outer joins only with restrictions:

- Simple equijoins only.
- Join columns must appear in the target list.
- No aggregates with outer joins.
- No subqueries with outer joins.
- No target expressions that can turn NULL input into non-NULL output.
- No non-null-rejecting predicates in `WHERE`.

Sources:

- pg_ivm release 1.13 outer joins: https://www.postgresql.org/about/news/pg_ivm-113-released-3159/
- pg_ivm release 1.14 bug fixes for outer joins and NULLs: https://www.postgresql.org/about/news/pg_ivm-114-released-3265/
- pg_ivm restrictions: https://github.com/sraoss/pg_ivm

DefraDB relevance:

- Relationship queries and optional child relations will need a precise policy. Inner joins and required relationships are a much simpler research starting point than optional/outer semantics.

### Nested Documents And Graph-Like Results

DefraDB query results are nested documents. The IVM literature has nested-data and nested-relational work, and DBSP models nested relations, but production systems frequently flatten internally.

Practical pattern:

1. Represent nested result components as flat relations keyed by parent/path/source IDs.
2. Maintain flat deltas.
3. Re-nest only when rendering the final query result.

Relevant sources:

- DBSP nested relations support: https://www.vldb.org/pvldb/vol16/p1601-budiu.pdf
- Nested data model IVM seed: https://www.kirusa.com/mumick/pspapers/views96PubNestedViews.pdf

DefraDB relevance:

- `DocumentMapping` already knows nested render shape.
- Maintaining the rendered JSON-like document directly would make joins, counts, and child-array deltas harder.
- Flat internal state plus render-time nesting is likely the research direction to evaluate.

### Order And Limit

`ORDER BY` and `LIMIT` are maintenance-sensitive:

- Full ordering requires an ordered index over the maintained result.
- `LIMIT N` is a top-k problem. A row outside the current top N can become visible when a visible row is deleted or updated.
- Offset makes this worse, because many rows can shift position without changing values.

Many systems either restrict order/limit in materialized views or treat it as a query-time serving concern over a maintained base view.

pg_ivm does not support `ORDER BY`, `LIMIT`, or `OFFSET` inside IMMV definitions. Materialize indexes do not optimize `ORDER BY` and `LIMIT` as ordinary ordered btrees would. BigQuery materialized view syntax is also restricted.

DefraDB relevance:

- Current `orderNode` buffers all docs and sorts.
- Current view cache row keys are ordinal, but ordinals are unstable under incremental updates.
- If order/limit are supported eventually, they should probably be represented as derived serving indexes over an unordered maintained relation, not as the core view identity.

### Constraints And Foreign Keys

Constraints can reduce delta work. Amazon's Redshift-related research shows that foreign-key knowledge can prune unnecessary delta branches for join maintenance.

Source:

- https://www.amazon.science/publications/foreign-keys-open-the-door-for-faster-incremental-view-maintenance

DefraDB relevance:

- Relationship definitions, collection schemas, and indexes may provide similar pruning opportunities.
- Constraint-aware IVM is optimization, not a first correctness requirement.

### Higher-Order IVM

DBToaster recursively materializes deltas of deltas. Instead of computing an expensive delta query from scratch, it maintains auxiliary views that make future delta computation cheaper.

Source:

- https://link.springer.com/article/10.1007/s00778-013-0348-4

Strengths:

- Very fast for appropriate query classes.
- Strong query-compilation story.
- Useful when a delta query still contains expensive joins or aggregates.

Costs:

- More auxiliary state.
- More complex materialization-choice optimization.
- More complex invalidation and schema evolution.

DefraDB relevance:

- Higher-order IVM is relevant after first-order correctness.
- It may matter for high-fanout relation joins and repeated view queries.

### Factorized IVM

F-IVM combines:

- higher-order IVM
- factorized computation
- ring abstractions

It maintains hierarchies of simpler maps from key tuples to ring payloads. This is particularly relevant for joins with aggregates and analytics over normalized data.

Source:

- https://link.springer.com/article/10.1007/s00778-023-00817-w

DefraDB relevance:

- Ring payloads are a useful abstraction for `count`, `sum`, `avg`, and later richer analytics.
- Factorized state may be useful for nested relationship views where materializing the full join result would explode.
- This is more advanced than the first likely IVM implementation, but it should influence the state model so the first version does not block future factorized state.

### Differential Dataflow

Differential dataflow represents data as `(record, time, diff)` updates and maintains indexed traces of collections across logical times. Its strengths are:

- signed diffs
- multi-version logical time
- efficient incremental joins via arrangements
- iterative and recursive computations
- compaction once times are no longer distinguishable

Sources:

- Differential Dataflow paper: https://www.microsoft.com/en-us/research/publication/differential-dataflow/
- Materialize explanation: https://materialize.com/blog/life-in-differential-dataflow/
- Differential dataflow code: https://github.com/TimelyDataflow/differential-dataflow

DefraDB relevance:

- DefraDB has CIDs, CRDT heads, and transaction callbacks rather than one simple integer timestamp.
- For a local database IVM process, total transaction order may be sufficient at first.
- For P2P and merge semantics, a richer time model may eventually be needed, or a policy that IVM runs over the effective local state after merge.

### DBSP

DBSP gives a formal IVM model over streams. The DBSP paper defines the incremental version of a query as:

`Q_delta = D o lift(Q) o I`

Where:

- `I` integrates a stream of input deltas into snapshots.
- `lift(Q)` applies the query to snapshots.
- `D` differentiates the output snapshots into view deltas.

The important result is not to literally integrate and recompute, but to use algebraic transformations to compile an efficient incremental circuit.

DBSP supports or models:

- relational algebra
- sets and bags
- nested relations
- aggregation
- unnest/flatmap
- monotonic and non-monotonic recursion
- Datalog-like computations
- SQL implementations

Source:

- https://www.vldb.org/pvldb/vol16/p1601-budiu.pdf

DefraDB relevance:

- DBSP is the best conceptual match for "compile a query plan into an IVM process."
- It argues for a separate stateful circuit/operator graph rather than mutating pull-based Volcano nodes into long-running push nodes.
- The existing planner can still provide the logical operator tree, field dependencies, and optimization hints.

### Fine-Grained Dynamic Query Evaluation

Recent theoretical work studies optimal update time, enumeration delay, and memory for conjunctive queries under updates.

Relevant threads:

- Dynamic Yannakakis for acyclic/free-connex conjunctive queries.
- IVM-epsilon for update/enumeration tradeoffs on cyclic queries.
- The "Recent Increments" survey over fine-grained IVM complexity.

Sources:

- https://arxiv.org/abs/2404.17679
- https://doi.org/10.1145/3035918.3064027
- https://www.research.ed.ac.uk/en/publications/maintaining-triangle-queries-under-updates

DefraDB relevance:

- This is useful for long-term optimizer research.
- It is not the first implementation target unless DefraDB needs worst-case-optimal dynamic joins.
- It does suggest classifying view queries by shape: simple SPJ, acyclic joins, cyclic joins, grouped joins, nested joins, etc.

## Concrete Systems

### pg_ivm

Source:

- https://github.com/sraoss/pg_ivm
- https://wiki.postgresql.org/wiki/Incremental_View_Maintenance
- https://www.postgresql.org/about/news/pg_ivm-114-released-3265/

As of the 2026-04-01 PostgreSQL announcement, pg_ivm 1.14 is the latest observed release. It supports PostgreSQL 13 through 18 and provides immediate maintenance through AFTER triggers.

Key properties:

- Creates Incrementally Maintainable Materialized Views through `pgivm.create_immv`.
- Stores metadata and creates triggers on base tables.
- Updates the IMMV immediately after base table modification.
- Creates unique indexes automatically when possible.
- Uses hidden columns such as `__ivm_count__` for multiplicities and aggregate state.
- Supports inner joins, self joins, outer joins with restrictions, `DISTINCT`, `GROUP BY`, `count`, `sum`, `avg`, `min`, `max`, simple FROM subqueries, `EXISTS`, and simple CTEs.
- Does not support window functions, `HAVING`, `ORDER BY`, `LIMIT/OFFSET`, set operations, many subquery shapes, views/materialized views as bases, partitioned/foreign tables, or logical replication.

Lessons:

- Immediate trigger-based IVM is practical for a SQL engine, but even mature PostgreSQL extension work has many restrictions.
- Hidden maintenance columns are normal and acceptable.
- A unique key or index over view tuples is crucial for efficient updates.
- Outer joins and min/max are high-complexity features.
- Logical replication and distributed maintenance are separate hard problems.

DefraDB fit:

- Useful model for in-transaction maintenance.
- Less directly applicable for P2P/CRDT merge and document-shaped results.

### OpenIVM

Source:

- https://arxiv.org/html/2404.16486v1

OpenIVM is a SQL-to-SQL compiler for incremental computations. It uses existing SQL engines for IVM logic rather than implementing a separate runtime. Its demonstration integrates with DuckDB and cross-system PostgreSQL-to-DuckDB HTAP maintenance.

Key properties:

- Compiles view definitions into SQL statements that propagate deltas.
- Uses delta tables and materialized result tables.
- Tracks multiplicity.
- Can run maintenance eagerly or lazily.
- Uses DuckDB internals for parsing, transforming, and optimizing.
- Demonstrates cross-system IVM where OLTP updates happen in PostgreSQL and analytical views live in DuckDB.

Lessons:

- IVM can be built as a compiler that emits ordinary query/update programs.
- This is relevant to DefraDB because the existing planner may serve as frontend IR even if the IVM engine is separate.
- The generated maintenance program has lifecycle artifacts: delta tables, indexes, intermediate tables, and cleanup steps.

### Materialize

Sources:

- https://materialize.com/docs/concepts/views/
- https://materialize.com/docs/sql/create-materialized-view/
- https://materialize.com/docs/sql/create-index/
- https://materialize.com/docs/sql/subscribe/

Materialize is a PostgreSQL-compatible streaming database built around timely/differential dataflow ideas.

Key properties:

- Ordinary views are recomputed when accessed unless indexed.
- Indexes on views maintain query results incrementally in memory within a cluster.
- Materialized views persist results in durable storage and are incrementally updated as data arrives.
- `SUBSCRIBE` exposes a stream of updates with `mz_timestamp` and `mz_diff`.
- It distinguishes durable materialized views from in-memory indexed views.
- It supports clusters for separating maintenance compute from serving compute.

Lessons:

- There is a useful distinction between "maintained for serving in this process" and "durably materialized."
- A view can be an optimization object, a durable object, and a stream source.
- Exposing diffs as a first-class API is powerful for downstream systems.

DefraDB fit:

- DefraDB may eventually need both local maintained state and durable materialized state.
- A subscription-like output of view deltas could unify IVM and real-time query subscriptions.

### Feldera And DBSP

Sources:

- https://docs.feldera.com/
- https://docs.feldera.com/sql/intro/
- https://docs.feldera.com/literature/papers
- https://www.vldb.org/pvldb/vol16/p1601-budiu.pdf

Feldera is a DBSP-based incremental computation engine. Users define tables as inputs and views as outputs. SQL is compiled to a Rust DBSP program.

Key properties:

- Tables are inputs.
- Views are outputs unless declared local.
- The compiled program consumes input table changes and emits output view changes.
- Inputs can include insertions, deletions, and updates.
- DBSP itself is not a database and does not provide traditional transactions or concurrency control.
- Feldera positions itself as full-SQL incremental computation with connectors, fault tolerance, and ad hoc query support.

Lessons:

- Treating IVM as a stream processor beside a database is viable.
- The DB still needs to own durability, transactions, identity, authorization, and source-of-truth semantics.
- Strong consistency claims require careful integration between the database snapshot and the IVM stream.

DefraDB fit:

- This is the strongest reference model for a compiled IVM process.
- DefraDB cannot simply outsource semantics to DBSP because it has document, CRDT, P2P, ACP, and Lens behavior.

### RisingWave

Sources:

- https://docs.risingwave.com/get-started/architecture
- https://docs.risingwave.com/sql/commands/sql-create-mv
- https://docs.risingwave.com/processing/deletes-and-updates

RisingWave is a distributed streaming database with PostgreSQL-compatible SQL.

Key properties:

- Serving nodes parse, optimize, and serve ad hoc queries.
- Streaming nodes execute stream graphs, maintain streaming-job state, and propagate updates.
- Meta nodes coordinate scheduling, checkpointing, and failure recovery.
- Compactor nodes optimize LSM-based storage.
- Materialized views are streaming jobs that backfill historical data and then continuously process upstream data.
- Materialized views update when tables are inserted, updated, or deleted.
- Ordinary updates/deletes are supported, but RisingWave docs call out transaction limitations.
- Backfill controls are explicit, including background DDL and backfill order.

Lessons:

- MV creation is two phase: backfill, then stream.
- Backfill resource management is a real product feature.
- DDL/job lifecycle and observability are central to the user experience.

DefraDB fit:

- If DefraDB IVM has long-running processes, it will need status, progress, error, and rebuild lifecycle hooks.

### Flink Dynamic Tables

Sources:

- https://nightlies.apache.org/flink/flink-docs-release-1.20/docs/dev/table/concepts/dynamic_tables/
- https://nightlies.apache.org/flink/flink-docs-master/docs/sql/reference/queries/changelog/

Flink's table model maps streams to dynamic tables and continuous queries to dynamic-table transformations.

Key properties:

- A continuous query is semantically equivalent to the same batch query on a snapshot at any point in time.
- Dynamic table changes are emitted as append-only, retract, or upsert streams.
- Retract streams encode update as retract old plus add new.
- Upsert streams require a unique key.

Lessons:

- This is the clearest industry vocabulary for output encodings.
- DefraDB should distinguish raw diff streams, keyed upsert streams, and rendered subscription payloads.

### Noria

Source:

- https://www.usenix.org/conference/osdi18/presentation/gjengset

Noria compiles application queries into a partially stateful dataflow. It precomputes read results and incrementally applies writes. Its distinctive idea is partial statefulness: state can be evicted and reconstructed on demand.

Lessons:

- Not every intermediate must be fully materialized forever.
- Sharing state across related queries can reduce duplicate work.
- Dynamic graph changes are important for long-lived applications.

DefraDB fit:

- Useful for thinking about multiple maintained views over overlapping source collections.
- Partial state may be useful if local storage or memory constraints matter.

### Snowflake Dynamic Tables

Sources:

- https://docs.snowflake.com/user-guide/dynamic-tables-refresh
- https://docs.snowflake.com/en/user-guide/dynamic-tables-limitations

Snowflake dynamic tables are scheduled, target-lag-based maintained tables. They support automatic, incremental, and full refresh modes.

Key properties:

- Refresh is based on target lag, not necessarily immediate commit-time maintenance.
- Incremental refresh analyzes changes since the last refresh and merges them into the table.
- Full refresh replaces the table by rerunning the query.
- AUTO chooses a mode at creation based on complexity and expected performance.
- Change tracking and retention matter.
- Snapshot isolation across dependencies is explicit.
- Some changes force reinitialization.

Lessons:

- Incremental vs full is often a policy decision.
- Snapshot alignment across dependencies is a first-class consistency issue.
- Some upstream changes should fail, not silently produce stale incremental state.

### Databricks Materialized Views

Sources:

- https://docs.databricks.com/aws/en/optimizations/incremental-refresh
- https://docs.databricks.com/aws/en/ldp/dbsql/materialized

Databricks materialized views use serverless pipelines for refresh. Incremental refresh is a best-effort or policy-controlled optimization, with full recompute fallback.

Key properties:

- Results must match batch query semantics.
- Incremental refresh uses changes in supported sources.
- Source features such as row tracking, deletion vectors, and change data feed are recommended or required.
- Unsupported expressions can trigger full recompute.
- `EXPLAIN CREATE MATERIALIZED VIEW` can test incrementalizability.
- Refresh policies can prefer, require, or disable incremental refresh.

Lessons:

- A user-visible explain/checker for "can this view be incrementally maintained?" is valuable.
- Full-refresh fallback is part of a robust product model.
- The change stream needs enough metadata to support deletes and updates efficiently.

### BigQuery Materialized Views

Sources:

- https://cloud.google.com/bigquery/docs/materialized-views-intro
- https://docs.cloud.google.com/bigquery/docs/materialized-views-use
- https://cloud.google.com/bigquery/docs/materialized-views-create

BigQuery materialized views are precomputed views with background refresh and query rewrite support.

Key properties:

- Incremental updates are automatic for supported patterns.
- Querying remains consistent with base tables.
- If changes invalidate the cached materialized view, BigQuery can read base tables instead.
- Syntax is restricted.
- For single-table MVs, append-only changes are easiest.
- For joins, changes on the right side can prevent incremental update use.
- Updates, deletes, truncation, partition expiration, and metadata operations can prevent incremental use.
- Unsupported SQL includes many window functions, self joins, some outer joins, nondeterministic functions, UDFs, and other features.

Lessons:

- A maintained view can be used opportunistically by the optimizer while falling back to base query evaluation.
- Append-only and mutable-source cases have very different complexity.

### Oracle Materialized View Fast Refresh

Sources:

- https://docs.oracle.com/en/database/oracle/oracle-database/26/sqlrf/CREATE-MATERIALIZED-VIEW-LOG.html
- https://docs.oracle.com/en/database/oracle/oracle-database/19/dwhsg/refreshing-materialized-views.html

Oracle has long-standing materialized view refresh machinery.

Key properties:

- Fast refresh is log-based incremental refresh.
- Materialized view logs record base-table changes.
- Complete refresh reruns the defining query.
- Partition Change Tracking can refresh affected partitions.
- Refresh can be on demand, scheduled, or on commit.
- Synchronous refresh uses staging logs.

Lessons:

- Durable change logs and refresh metadata are mature patterns.
- Partition or key-based invalidation can be a practical middle ground between row-level IVM and full refresh.

## Cross-System Pattern Summary

| System | Main model | Timing | State shape | Main lesson |
| --- | --- | --- | --- | --- |
| pg_ivm | PostgreSQL triggers | Immediate | IMMV table plus hidden columns | Trigger IVM works, but supported SQL is constrained |
| OpenIVM | SQL-to-SQL compiler | Eager or lazy | Delta tables, indexes, result tables | Reuse the DB query engine by generating maintenance SQL |
| Materialize | Differential dataflow DB | Continuous | Arranged traces, durable MVs, indexes | Diffs and maintained indexes are first-class |
| Feldera | DBSP compiler | Continuous batches of changes | Compiled Rust DBSP program | IVM as query compilation over streams |
| RisingWave | Streaming database | Continuous after backfill | Streaming job state, persisted storage | Backfill and job lifecycle are product features |
| Flink | Dynamic tables | Continuous | Append/retract/upsert streams | Changelog encodings matter |
| Noria | Partially stateful dataflow | Write-driven | Shared partial state | Not all state must be fully materialized |
| Snowflake | Dynamic tables | Target-lag refresh | Table plus change tracking | Incremental/full policy and snapshot alignment |
| Databricks | Serverless refresh pipelines | Refresh-driven | Delta metadata and checkpoints | Explainable incrementalizability and cost-based fallback |
| BigQuery | Managed MV cache/query rewrite | Background | Restricted MV storage | Opportunistic use of cached results with base fallback |
| Oracle | MV logs and fast refresh | On commit/on demand/scheduled | Logs, staging logs, MV tables | Durable logs and complete refresh fallback |

## DefraDB-Specific Research Implications

These are implications to carry into later design. They are not design decisions.

### Existing Planner As Frontend, Not Runtime

The current Volcano-like planner should be viewed as a strong frontend and correctness oracle:

- It parses and maps queries.
- It knows source collections, relationships, filters, ordering, grouping, aggregate dependencies, and render shape.
- It already produces executable plans for full recomputation.

But IVM needs stateful update operators:

- delta scan/source
- delta filter/project
- indexed join maintenance
- group state update
- output diff consolidation
- durable state writes
- backfill and live handoff

Research conclusion: keep the current planner in the loop, but expect a separate incremental maintenance representation or compiler.

### View State Must Be Re-Modeled

Current materialized view cache:

- key: collection short ID plus row ordinal
- value: positional JSON view item
- refresh: clear and rebuild

IVM needs:

- stable view tuple key
- multiplicity/support count
- possibly source provenance or derivation keys
- group keys and aggregate state
- join indexes/intermediate state
- version/epoch/checkpoint metadata
- invalidation/rebuild markers

### Change Capture Is Not Rich Enough Yet

Current events are good for subscriptions, but IVM will need a more precise source delta:

- collection ID
- document ID
- operation kind, or old/new tuple pair
- changed fields relevant to view dependencies
- old and new values for update-sensitive filters and joins
- delete and undelete semantics
- transaction or commit ordering
- local vs relay/merge origin

The event block may contain enough raw information, but a future IVM layer needs a normalized API so each view compiler does not decode CRDT details ad hoc.

### Backfill Is Required

All serious IVM systems have an initial load problem. DefraDB currently has a full-refresh implementation that can act as backfill:

- mark view non-materialized
- run maximal select through planner
- write cache entries

Future research should distinguish:

- initial build
- rebuild after schema/view definition changes
- rebuild after unsupported source changes
- live delta handoff
- failure recovery from partially built state

### Consistency Must Be Defined Around Transactions And CRDT Merge

Possible consistency targets to research later:

- Same-transaction immediate: after commit, base and view state are atomically updated.
- Post-commit eventually fresh: base commit succeeds, view catches up asynchronously.
- Query-time repair: if view is behind, run full or partial refresh before serving.
- Merge-aware local state: IVM maintains the effective local state after CRDT merge, not every raw block as a relational transaction.

The codebase's transaction callback model and CRDT merge model make this a core question.

### Query Subset Classification Will Be Necessary

Production IVM systems do not support every query equally. A DefraDB IVM checker should eventually classify view queries by maintainability:

- SPJ: selection, projection, inner join.
- SPJA: SPJ plus additive aggregates.
- Distinct with counts.
- Exists with counts.
- Outer joins with restrictions.
- Min/max with candidate state or affected-group recompute.
- Nested result rendering.
- Order/limit as serving concern or unsupported.
- Lens transforms as unsupported, full-refresh boundary, or incremental transform if possible.
- ACP-sensitive views as unsupported until semantics are clear.

This classification can be informed by the mapper and plan expansion.

### Indexes And Arrangements Are Central

Efficient IVM needs maintained lookup state:

- join by relation ID or field
- group by key
- distinct tuple key
- min/max candidates
- source-document-to-view dependencies for updates/deletes

DefraDB's existing index subsystem provides important implementation precedent, but IVM state is not identical to secondary indexes. It may need multiple internal indexes per maintained view.

### P2P And Sync Need A Separate Story

pg_ivm explicitly does not handle logical replication. DefraDB cannot ignore sync forever because P2P is central to the product.

Research questions:

- Are materialized IVM caches local-only derived state?
- Are view caches synced?
- Should remote peers recompute locally from synced base data?
- How are relay events handled?
- Does IVM process raw remote blocks or post-merge effective document changes?
- What happens to materialized views when synced collection definitions are forced non-materialized locally?

### Lenses Are A Hard Boundary

Lens transforms can change cardinality and can mutate stored data during fetch. That makes them materially different from pure relational projection.

Potential research classifications:

- No IVM for Lens-backed views.
- Full-refresh only.
- Incremental only for transforms that expose delta semantics.
- Treat Lens output as another source relation with its own change stream.

## Feature Difficulty Matrix

| Feature | IVM difficulty | Why | DefraDB note |
| --- | --- | --- | --- |
| Projection | Low | Apply to changed tuple | Mapper already resolves output fields |
| Selection | Low to medium | Need old/new if filter field changes | Connor filter dependencies are useful |
| Inner join | Medium | Need indexed state for other side | Relationship indexes may help |
| Self join | Medium to high | Avoid double counting and handle aliases | pg_ivm supports but with care |
| Distinct | Medium | Need multiplicity/support count | Current cache has no count |
| Count/sum | Medium | Maintain group state | Aggregate nodes currently recompute |
| Average | Medium | Maintain sum and count | Existing average already decomposes |
| Min/max | High | Delete current extrema needs candidates | Could start unsupported |
| Exists | Medium | Maintain existence counts | Similar to distinct support counts |
| Outer join | High | Matched/unmatched transitions and NULLs | Likely later |
| Order | High | Needs ordered state | Current node buffers/sorts |
| Limit/offset | High | Top-k and shifting rows | Current ordinal cache is misleading |
| Nested output | Medium | Maintain flat, render nested | DocumentMapping can help |
| Lens transform | High | Cardinality and migration side effects | Needs separate policy |
| ACP/security | High | User-dependent visibility | Materialized views currently cannot have ACP policy |
| P2P/merge | High | Effective state changes after CRDT merge | Must be researched explicitly |

## Open Research Questions For The Later Planning Phase

These questions should be answered before architecture decisions are made:

- What freshness contract should DefraDB expose: immediate, eventual, target-lag, on-read, or configurable?
- Should maintained view state be durable by default, or can there be in-memory maintained views distinct from materialized views?
- What is the authoritative delta source: write commands, transaction callbacks, event bus payloads, CRDT blocks, or post-merge document diffs?
- How should old document values be obtained for updates and deletes?
- How should view tuple identity be derived for nested documents and joins?
- Is multiplicity visible only internally, or should a debug/explain API expose it?
- How should IVM backfill hand off to live writes without missing or double-applying changes?
- What source schema/view definition changes force full rebuild?
- Can the existing secondary-index infrastructure host IVM state, or should IVM have separate internal key spaces?
- How should IVM state interact with branchable collections and `_commits` queries?
- Should P2P peers sync materialized view state or recompute it locally?
- What should happen to materialized views during remote collection sync, given that synced views are currently forced non-materialized?
- Which query subset should be the first incrementally maintainable subset?
- How should `EXPLAIN` report incrementalizability and maintenance state?
- What operational APIs are needed for status, rebuild, pause, resume, and repair?

## Source Inventory

### Seed Links From `IVM_RESEARCH_LINKS.md`

- OpenIVM: https://arxiv.org/html/2404.16486v1
- Nested data model view maintenance: https://www.kirusa.com/mumick/pspapers/views96PubNestedViews.pdf
- PostgreSQL IVM internals slides: https://www.postgresql.org/message-id/attachment/54440/5.%20internals-of-ivm.pdf
- Sophie Alpert materialized views discussion: https://sophiebits.com/2025/08/22/materialized-views-are-obviously-useful
- Olteanu IVM Berkeley slides: https://berkeley-cs294-248.github.io/lectures/Olteanu-IVM-Berkeley.pdf
- PostgreSQL materialized view internals discussion: https://materializedview.io/p/how-postgres-stores-materialized-views
- Hacker News discussion: https://news.ycombinator.com/item?id=45011072
- Reddit thread: https://www.reddit.com/r/PostgreSQL/comments/1lxbn1j/why_dont_postgres_views_have_a_watch_or_listen/
- Amazon Science foreign keys and faster IVM: https://www.amazon.science/publications/foreign-keys-open-the-door-for-faster-incremental-view-maintenance
- Feldera universal IVM post: https://www.feldera.com/blog/universal-ivm
- Recent Increments: https://arxiv.org/abs/2404.17679
- pg_ivm source: https://github.com/sraoss/pg_ivm
- pg_ivm `matview.c`: https://github.com/sraoss/pg_ivm/blob/main/matview.c
- pg_ivm `createas.c`: https://github.com/sraoss/pg_ivm/blob/main/createas.c
- Materialize differential dataflow blog: https://materialize.com/blog/differential-from-scratch/
- DBSP PVLDB paper: https://www.vldb.org/pvldb/vol16/p1601-budiu.pdf

### Additional External Sources Used

- PostgreSQL pg_ivm 1.14 release: https://www.postgresql.org/about/news/pg_ivm-114-released-3265/
- PostgreSQL IVM wiki: https://wiki.postgresql.org/wiki/Incremental_View_Maintenance
- Materialize views: https://materialize.com/docs/concepts/views/
- Materialize `CREATE MATERIALIZED VIEW`: https://materialize.com/docs/sql/create-materialized-view/
- Materialize indexes: https://materialize.com/docs/sql/create-index/
- Materialize `SUBSCRIBE`: https://materialize.com/docs/sql/subscribe/
- Feldera docs: https://docs.feldera.com/
- Feldera SQL intro: https://docs.feldera.com/sql/intro/
- Feldera publications: https://docs.feldera.com/literature/papers
- RisingWave architecture: https://docs.risingwave.com/get-started/architecture
- RisingWave create materialized view: https://docs.risingwave.com/sql/commands/sql-create-mv
- RisingWave deletes and updates: https://docs.risingwave.com/processing/deletes-and-updates
- Flink dynamic tables: https://nightlies.apache.org/flink/flink-docs-release-1.20/docs/dev/table/concepts/dynamic_tables/
- Flink changelog conversion: https://nightlies.apache.org/flink/flink-docs-master/docs/sql/reference/queries/changelog/
- DBToaster: https://link.springer.com/article/10.1007/s00778-013-0348-4
- F-IVM: https://link.springer.com/article/10.1007/s00778-023-00817-w
- Noria: https://www.usenix.org/conference/osdi18/presentation/gjengset
- Snowflake dynamic table refresh: https://docs.snowflake.com/user-guide/dynamic-tables-refresh
- Snowflake dynamic table limitations: https://docs.snowflake.com/en/user-guide/dynamic-tables-limitations
- Databricks incremental refresh: https://docs.databricks.com/aws/en/optimizations/incremental-refresh
- Databricks materialized views: https://docs.databricks.com/aws/en/ldp/dbsql/materialized
- BigQuery materialized views intro: https://cloud.google.com/bigquery/docs/materialized-views-intro
- BigQuery materialized view usage: https://docs.cloud.google.com/bigquery/docs/materialized-views-use
- BigQuery materialized view creation and limitations: https://cloud.google.com/bigquery/docs/materialized-views-create
- Oracle materialized view logs: https://docs.oracle.com/en/database/oracle/oracle-database/26/sqlrf/CREATE-MATERIALIZED-VIEW-LOG.html
- Oracle refreshing materialized views: https://docs.oracle.com/en/database/oracle/oracle-database/19/dwhsg/refreshing-materialized-views.html
- Differential dataflow paper: https://www.microsoft.com/en-us/research/publication/differential-dataflow/
- Differential dataflow repository: https://github.com/TimelyDataflow/differential-dataflow

### DefraDB Code Areas Reviewed

- Query execution entry: `internal/db/request.go`
- Parser contracts: `internal/core/parser.go`
- GraphQL parser: `internal/request/graphql/parser.go`
- Request models: `client/request`
- Mapper: `internal/planner/mapper/mapper.go`
- Planner core: `internal/planner/planner.go`
- Select pipeline: `internal/planner/select.go`
- Scan/fetch: `internal/planner/scan.go`, `internal/db/fetcher`
- Joins: `internal/planner/type_join.go`, `internal/planner/arbitrary_join.go`
- Grouping and aggregates: `internal/planner/group.go`, `internal/planner/count.go`, `internal/planner/sum.go`, `internal/planner/average.go`
- Sorting and limits: `internal/planner/order.go`, `internal/planner/values.go`, `internal/planner/limit.go`
- Views: `internal/db/view.go`, `internal/planner/view.go`, `client/collection_description.go`
- View cache keys and values: `internal/keys/datastore_view_item.go`, `internal/core/view_item.go`
- Store/view APIs: `internal/db/store.go`
- Mutations: `internal/planner/add.go`, `internal/planner/update.go`, `internal/planner/delete.go`, `internal/planner/upsert.go`
- Document writes: `internal/db/document.go`, `internal/db/document_update.go`, `internal/db/document_delete.go`
- Transactions: `internal/db/txn.go`, `internal/datastore/txn.go`
- Events and subscriptions: `event/event.go`, `internal/db/subscriptions.go`
- P2P and merge: `internal/db/p2p.go`, `internal/db/p2p/p2p.go`, `internal/db/merge.go`
- Secondary indexes: `internal/db/collection_index.go`, `internal/db/index.go`
- CRDT/block storage: `internal/core/block/store.go`, `internal/core/crdt`
- Lenses: `internal/planner/lens.go`, `internal/lens/fetcher.go`
- Tests used as semantic anchors: `tests/integration/view/simple/materialized_test.go`, `tests/integration/txn/update_doc_test.go`, `tests/integration/mutation/update/with_filter_test.go`, `tests/integration/subscription/subscription_test.go`, `tests/integration/query/commits/simple_test.go`, `tests/integration/subscription/with_commit_test.go`, `tests/integration/events.go`

## Bottom Line

The strongest research direction for DefraDB is not "make the existing materialized cache update row by row." The stronger framing is:

1. Use the existing parser, mapper, and planner as the source of truth for query meaning and full-recompute correctness.
2. Define an internal delta model based on signed multiplicities and stable tuple keys.
3. Compile an incrementally maintainable subset of view queries into a stateful maintenance graph.
4. Keep full refresh as the correctness oracle, backfill mechanism, and fallback.
5. Treat transactions, CRDT merge, P2P sync, lenses, ACP, and nested rendering as first-order research constraints rather than edge cases.

The first future planning doc should therefore decide scope and contracts before implementation details: freshness, durability, query subset, state model, delta source, and rebuild/fallback behavior.

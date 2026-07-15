# Incremental View Maintenance Engine Design

**Status:** Proposed
**Date:** 2026-07-09
**Updated:** 2026-07-14
**Branch:** `jsimnz/x/ivm-dbsp`

This document is self-contained. It describes the problem, the design, and the
work required, without assuming knowledge of any prior incremental-view work.

---

## 1. Problem

A DefraDB view is a stored GraphQL query plus an SDL type describing its
output. A materialized view (`@materialized`) caches its result rows so reads
do not re-run the query. Today the cache is only updated by `RefreshViews`,
which throws the cache away and re-runs the whole query. Between refreshes the
view is stale, and each refresh costs the full query no matter how small the
change that made it stale.

The goal: when a source document changes, update the affected view rows
automatically, doing work proportional to the change — not to the size of the
view or its sources.

Constraints that shape the design:

- DefraDB is an embedded, single-process Go database over a transactional KV
  store (badger, in-memory, or leveldb).
- Writes can also arrive through P2P sync: field-wise CRDT merges can produce
  a document state no single node wrote. The engine must work from committed
  document state, not from write payloads.
- Change capture adds bounded O(written documents) work to commit; view
  maintenance itself remains asynchronous. Backend transaction serialization
  can delay a commit (§15); maintenance never rejects one.
- When the worker is caught up, maintained rows must exactly equal what
  running the view's query from scratch would produce. `VerifyViews`,
  introduced by this design, checks this invariant, and the incremental-view
  test matrix calls it after flushing.

---

## 2. Solution overview

Three parts:

1. **Change capture.** Transactions remember written document identities.
   Immediately before commit, a short capture gate stages one small **dirty
   entry** per document in a tracked source, in the same transaction.
2. **A single background worker.** One goroutine per node owns all view
   state. It drains dirty entries in batches and updates view rows. No locks
   are needed *within view state*; a short write/DDL capture gate closes the
   view-creation race (§8).
3. **A dataflow executor** (borrowing ideas from DBSP, see §3) that turns
   document changes into view row changes. Each incremental view compiles to
   a small circuit: per-source ingest pipelines, indexed state (traces), and
   an assembly step that rebuilds affected output rows, aggregates included.

```
  user write txn                      worker goroutine (one per node)
 ┌──────────────────────┐            ┌─────────────────────────────────────┐
 │ write documents      │            │ loop:                               │
 │ pre-commit: stage    │  commit    │   read a batch of dirty entries     │
 │  one dirty entry per │───────────▶│   diff each doc against its trace   │
 │  written doc         │  + event   │     → deltas (add/remove entries)   │
 └──────────────────────┘   wakeup   │   update traces                     │
                                     │   find affected output row keys     │
        read path                    │   assemble those rows from traces   │
 ┌──────────────────────┐            │   write rows, advance durable work  │
 │ active: scan stored  │◀───────────│   (bounded atomic commits)          │
 │  rows (query applies │    rows    └─────────────────────────────────────┘
 │  its own order/limit)│
 │ building: run query  │
 │ degraded: run query  │
 └──────────────────────┘
```

Views maintained this way are **eventually consistent**: a write is visible
after the worker drains its relevant work, not in the writing transaction.
A new `FlushViews` API is a catch-up wait for tests and callers that need to
know all earlier work has landed. It takes no locks and stalls no writers: it
polls until the selected views are quiescent, bounded by the caller's context.
It does not make a later query atomic with the flush: another write may
commit after it returns. Staleness is observable through the status API
(pending work count, oldest work age).

---

## 3. Prior art: DBSP, and the ideas borrowed here

DBSP (Budiu et al., VLDB 2023; productized as Feldera,
github.com/feldera/feldera) is a theory of incremental computation:

- Data is a **Z-set**: a collection of rows, each with an integer weight.
  A change (a **delta**) is a Z-set where weight +1 means "row added" and
  −1 means "row removed". An update is a remove of the old row plus an add
  of the new one.
- A query is a circuit of operators. **Linear** operators (filter, project)
  process deltas directly: the delta of the output is the operator applied
  to the delta of the input. No state needed.
- Stateful operators (join, group, aggregate) keep their accumulated input
  in indexed form — a **trace** — and use it to answer "what else is in this
  group/join key" when a delta arrives.
- For non-linear aggregates, the practical strategy (used by Feldera itself)
  is: use the delta only to find *which keys changed*, then recompute those
  keys' outputs by rescanning the trace for that key. The delta bounds the
  keys touched; the trace bounds the reads to one group.

This design borrows DBSP's signed-change, indexed-state, and affected-key
recomputation ideas. It is not a DBSP implementation: it omits general
weights, integration/feedback, and compositional output deltas. Three
deliberate narrowings make the executor fit a document database:

1. **Weights are only ever ±1.** Every row in the pipeline keeps its source
   document ID, and every piece of state is keyed by a unique
   (index key, document short ID) pair, so identical rows never merge and weights never
   exceed 1. General Z-set weights exist to handle rows that lose identity
   (DISTINCT, projections that merge duplicates); our query surface never
   does that. If it ever does, general weights come back — the delta type
   keeps a signed field so the door stays open.
2. **No recursion, no feedback edges.** Circuits are acyclic and evaluated in
   one pass per batch. The accepted first-version surface (§13) is
   expressible this way. Recursive queries are out of scope.
3. **Output rows are rebuilt per affected key, from traces.** DefraDB view
   rows are nested documents (a parent with embedded children), not flat
   tuples. Any change to an embedded child changes the whole stored parent
   row, so composing fine-grained output deltas buys nothing — the row gets
   rewritten either way. Instead, deltas flow through the linear layer to
   maintain traces, and a final **assembly** step rebuilds each affected
   output row by reading the traces. This is Feldera's
   aggregate strategy applied to the whole document-shaping layer.

---

## 4. Vocabulary

Plain definitions, used consistently below:

- **delta** — a small set of entries, each
  `(key, docShortID, docID, row, +1|−1)`,
  describing rows added to or removed from one point in the circuit.
- **base trace** — per (view, source collection): the projection of every
  source document as the worker last processed it, keyed by docID. This is
  how the worker knows a document's *previous* state (the committed store
  only has the current one), and it makes reprocessing a document harmless:
  diffing an unchanged document yields an empty delta.
- **arrangement** — a copy of projected rows indexed by a chosen key. One
  arrangement per relation edge, keyed by the foreign key; one per grouped
  view, keyed by the group key. Arrangements answer "which rows have this
  key" with one prefix scan.
- **row key** — the identity of one output row: the root document's ID for
  document-rooted views, the encoded group-key values for grouped views.
  Every row key maps to at most one stored row or evaluation-error outcome.
- **assembly** — rebuilding one output row from the traces, producing a row,
  a recoverable query-error outcome, or nothing (delete the stored outcome).
- **dirty entry** — one committed write to a tracked source document that the
  worker has not yet processed. Durable, appended in the writer's transaction.
- **invalidation marker** — durable collection/view-wide rebuild scheduling.
  Truncate writes one before root-store deletes; definition changes and repair
  use the same bounded scheduling protocol.
- **continuation** — durable, cursored work for one document/view transition
  whose affected rows do not fit in one worker transaction.
- **drain step** — one bounded worker iteration and atomic commit. A step can
  consume dirty entries, advance continuations, or assemble queued row keys.
- **caught up** — no unreconciled definition generation or missing state, and
  no relevant dirty entry, invalidation marker, continuation, queued assembly,
  or build/rebuild scan remains. The correctness bar (§14) applies when the
  worker is caught up.

---

## 5. The executor package: `internal/dataflow`

A small executor package. It knows about keys, opaque `core.Doc` rows, deltas,
traces, and circuits, but does not interpret GraphQL, document, or collection
semantics; that knowledge lives in the compiler (§7). Keys are
order-preserving encoded bytes.

```go
// package dataflow

// Sign marks an entry as an addition or a removal.
type Sign int8

const (
	Add    Sign = 1
	Remove Sign = -1
)

// Entry is one row change at one point in a circuit.
// DocID is the logical source identity retained in values; DocShortID is the
// unique suffix in every state key, which keeps weights at ±1 (§3).
type Entry struct {
	Key        []byte // index key: docID, foreign key value, or group key
	DocID      []byte // logical identity, retained in trace values
	DocShortID uint64 // physical identity and trace-key suffix
	Row        core.Doc
	Sign       Sign
}

// Delta is a consolidated set of entries: at most one Add and one Remove per
// (Key, DocShortID). An update to a document appears as a Remove of its old row
// and an Add of its new row (possibly under different keys).
type Delta struct{ Entries []Entry }

// Node is one operator in a circuit. Stateless nodes ignore state.
type Node interface {
	// Step consumes its consolidated inbox and returns one output delta.
	// All state access goes through st and is staged into the drain step's
	// single write transaction.
	Step(ctx context.Context, in Delta, st StateStore) (Delta, error)
}

// Circuit is an acyclic graph of nodes, evaluated in topological order once
// per drain step. Built once per view definition; never persisted.
type Circuit struct {
	Nodes  map[NodeID]Node
	Inputs map[SourceID][]NodeID // nodes seeded by each source role
	Edges  map[NodeID][]NodeID   // output broadcast to downstream inboxes
	Order  []NodeID              // topological order
}

// Step seeds inboxes from input, then walks Order. Each node receives the
// consolidated union of all source and predecessor deltas in its inbox; its
// output is broadcast to every node in Edges[id]. Branches therefore express
// a base trace and any number of differently keyed arrangements.
func (c *Circuit) Step(ctx context.Context, input map[SourceID]Delta, st StateStore) error

// StateStore gives nodes access to their persistent state. Reads see the
// drain step's snapshot overlaid with staged writes (read-your-writes);
// writes commit atomically with the step (§9).
type StateStore interface {
	// Get returns the entry under (traceID, key, docShortID), if any.
	Get(t TraceID, key []byte, docShortID uint64) (Entry, bool, error)
	// Scan iterates entries under (traceID, key) in document-short-ID order.
	Scan(t TraceID, key []byte) Iterator
	// Apply stages one entry: Add puts the row, Remove deletes it.
	Apply(t TraceID, e Entry) error
}
```

Concrete nodes provided by the package:

```go
// Transform applies a per-entry function: filter and project fused into one
// stateless node. Fn returns zero or one output entries per input entry.
type Transform struct {
	Fn func(Entry) (Entry, bool)
}

// Arrange writes its input delta into a trace (keyed by whatever Key the
// entries carry) and forwards the delta unchanged for downstream nodes.
type Arrange struct{ Trace TraceID }
```

That is the whole generic executor: two value types, two node types, a
trace interface, explicit graph edges, and a topological executor. Assembly
is deliberately *not* a `Node`: it consumes a view-specific affected-row
work queue and stages row upserts/deletes after the circuit has updated its
indexed state (§9–10).

---

## 6. State layout

All state is engine-private: user transactions never read these key families.
The worker owns mutations except that document writers append dirty entries
and definition/repair/truncate control paths append invalidations.

| Key | Value | Purpose |
|---|---|---|
| `/vd/<seq>/<ordinal>` | timestamp, captureGroupID, groupSize, collectionShortID, docShortID, docID | one document in a writer-transaction handoff group (not an after-image) |
| `/vi/<subjectShortID>/<id>` | reason, timestamp, phase, dependency cursor | truncate/definition/repair invalidation and bounded rebuild scheduling |
| `/vt/<viewShortID>/<epoch>/<traceID>/<key>/<docShortID>` | docID, encoded projected row | base traces and arrangements; suffix preserves collection scan order |
| `/vr/<viewShortID>/<epoch>/<rowKey>` | row or evaluation-error record | stored view outcome |
| `/vw/<viewShortID>/<epoch>/<kind>/<workID>` | affected-row scan cursor or queued row key | durable continuation and queued assembly work |
| `/vs/<viewShortID>` | state record | lifecycle |

`seq` is a process-monotonic counter, seeded from the maximum pending `/vd`
sequence before writers start, so a new key cannot collide with pending input.
Continuation/invalidation IDs use persisted random 128-bit capture/control
IDs, not `seq`, so handing off and deleting a dirty key cannot make restart
reuse a live work generation. Writers append unique keys and the worker only
deletes committed inputs it has read.

**Row/outcome record:** a tagged union of `{ docShortID uint64, fields }` and
`{ docShortID uint64, evaluationError: {code, path, typedDetails} }`.
`docShortID` is the root
document's compact integer alias and supplies default collection-scan order;
zero for grouped rows. `fields` and typed
error details use a deterministic, self-describing codec (one leading version
byte, then canonical CBOR with explicit value-type tags). Rows are stored fully
nested — embedded children and aggregate values included — so a read never
composes anything. `viewState.EvaluationErrors` counts outcome errors. A
nonzero count makes that view use direct evaluation instead of serving a
partial stored collection; a later successful assembly replaces the error
with a row.

**State record**, one format version:

```go
type viewState struct {
	Version          uint8             // starts at 1
	Lifecycle        string            // building | active | rebuilding | degraded | dropping
	DegradedReason   string            // set only when degraded
	Fingerprint      string            // canonical transitive compilation manifest hash (§7)
	BuildEpoch       uint64            // incremented when old state/work is superseded
	AbandonedThrough uint64            // work at/below this epoch is terminally acknowledged
	ScanCursors      map[string][]byte // per-source backfill resume point
	EvaluationErrors uint64            // recoverable data-dependent outcome errors
	StepCount        uint64            // durable count of committed worker steps
}
```

State size, honestly: per view, the base traces total one projected copy of
each source document, and each relation edge adds one arrangement (a second
projected copy of the FK-carrying side). This is the price of computing
deltas without before-images and answering "who references this document"
without scanning collections. It buys: no reads on the write path, no
secondary-index requirements, free detection of no-op writes, and safe
reprocessing after a crash.

---

## 7. Compiling a view query into a circuit

The compiler (`internal/views/compile.go`) consumes the view's stored
`request.Select` and the collection definitions. It does not touch the query
planner — the circuit is derived from the request AST directly.

Wiring rules, one per query construct:

| Construct | Wiring |
|---|---|
| root collection | base trace keyed by docID; affected row key = the docID itself (or the group key, below) |
| selected / filtered / aggregated field | added to that source's projection (see below) |
| relation edge (1:1 or 1:N, either direction) | the FK-carrying side gets an arrangement keyed by the FK value; the other side is read from its base trace by docID |
| `groupBy` | the root's entries are keyed by the encoded group-key values; an arrangement holds members per group; row existence is decided at assembly by scanning for a contributing member |
| `_count`, `_sum`, `_avg`, `_min`, `_max`, `_group` member arrays | computed at assembly by scanning the arrangement with the planner's shared fold helpers (§10) |

**Projections.** A source's projection is the union of everything the view
needs from it: selected fields, fields referenced by any filter condition,
foreign key fields, group-key fields, and aggregate target fields. A field
outside the projection is invisible to the engine, so a write touching only
unprojected fields diffs to an empty delta and costs nothing past the diff.

Projection is the leaf of a **dependency closure**, not a substitute for
relation wiring. A filter path through an unselected relation synthesizes
hidden source roles, relation edges/arrangements, and every FK hop exactly as
a selected relation would. Assembly builds those hidden relation objects
before filter matching, then final projection removes them. Thus `Books(filter: {author: {name: ...}}) {title}`
does not require `author` to be selected, but still has a real author role and
books-by-author wiring in its plan.

**Filters.** Filters are *not* evaluated at ingest. Traces store all
documents of a source (projected), and the whole root filter is evaluated at
assembly, on the assembled row, using the same filter-matching package the
query planner uses (`internal/connor`). This has three consequences worth
the storage:

- One filter implementation in the whole system. The engine cannot drift
  from the planner's filter semantics because it calls the same code.
- Filters over relation fields work (`Books(filter: {author: {name: ...}})`)
  — the assembled row has the author embedded, so the filter just runs.
- A document that fails the filter today may pass tomorrow because a
  *related* document changed. Since traces keep everything, the engine can
  always re-decide; nothing needs re-scanning collections.

Group membership and aggregate contribution filters are evaluated the same
way, during assembly's arrangement scans, against each projected contributing
row. They are limited to the contributing row's own fields because the scan
does not assemble the contributor's relations; the classifier (§13) enforces
the limit.

**Affected row keys.** Each source role also compiles a resumable *key rule*:
how a delta at this role maps to affected output row keys. One collection can
occupy several roles in a self-relation; a dirty document runs every role and
unions their results.

- root source → the entry's own docID (or its group key).
- FK-carrying child → the FK value in the removed row and in the added row
  (a re-pointed child affects both its old and new parent).
- a source deeper in the tree (e.g. the publisher inside
  `Author { books { publisher } }`) → hop backwards through arrangements:
  scan books-by-publisher for the publisher's docID, collect those books'
  author FKs. Every hop is one arrangement prefix scan; no collection is
  ever scanned. Each scan exposes a deterministic document-short-ID cursor so
  high fan-out can resume from durable continuation state (§9).

**Fingerprint.** The compiler hashes a canonical, sorted manifest of every
compile input that can affect maintained state: engine/state/key/row-codec
versions; the complete local view `client.CollectionVersion` (including
stored query and transform); complete transitive source `CollectionVersion`s
(version/collection IDs, fields, relations, and previous versions); and every
migration or Lens transform ID on a source path. Collection indexes are
deliberately excluded: assembly reads only traces, and with no
definition-level ordering (§13) an index cannot affect a maintained byte, so
index changes must not trigger rebuilds. The state record is compared at
startup, on reads, and after any definition, migration, or active-version
change; any mismatch triggers a rebuild (§11). Circuits are not persisted.

Compiler skeleton:

```go
// Compile turns stored collection versions into a runnable circuit and the
// metadata the worker needs. It is a pure function; local short IDs are bound
// afterward by BindSourceShortIDs.
func Compile(
	view client.CollectionVersion,
	sources map[string]client.CollectionVersion,
	migrations []MigrationIdentity,
) (*Plan, error)

type MigrationIdentity struct {
	SourceVersionID      string
	DestinationVersionID string
	TransformID          string
}

type Plan struct {
	Circuit      *dataflow.Circuit
	Roles        map[dataflow.SourceID]sourcePlan // one entry per query role
	ByCollection map[uint32][]dataflow.SourceID   // bound after compilation
	Grouped      bool
	GroupFields  []groupField // name + kind, for key encoding and nil handling
	Fingerprint  string
}

type sourcePlan struct {
	input    dataflow.SourceID
	project  func(core.Doc) core.Doc          // projection (union of needed fields)
	affected affectedPath                    // resumable key rule (§9)
	baseID   dataflow.TraceID
}

func (p *Plan) BindSourceShortIDs(shortIDs map[string]uint32) error
```

### Compiled example

```
query {
  Author {
    name
    books(filter: {published: {_eq: true}}) { title }
    bookCount: _count(books: {})
  }
}
```

compiles to:

```
Author docs ─ Transform(project: name) ─ Arrange(base: authors-by-docID)
Book docs   ─ Transform(project: title, published, author_id) ─┬─ Arrange(base: books-by-docID)
                                                               └─ Transform(key: author_id)
                                                                    └─ Arrange(books-by-author)

affected row keys ────────────────────────────────────────────────────────────▶ Assemble(AuthorView)
                                                                                 → row upserts/deletes
```

The explicit branch and edge map produce three traces: authors base, books
base, and books-by-author. The book base trace and arrangement hold the same
projected rows under different keys. The plan also has one assembly phase;
`bookCount` is counted during assembly's scan of books-by-author. A grouped
view replaces the relation arrangement with one keyed by group.

---

## 8. Write-path integration

One process-local gate, `captureGate`, orders definition publication against
document commit. Ordinary document commits take its read side across the KV
commit; definition commits that change incremental tracking or compilation
take the write side. Its mode is selected once by the shared transaction
state below. `FlushViews` and `VerifyViews` take no gates at all: they wait
on snapshots of durable work, never on writers (§15).

The write path remembers which documents a transaction wrote and stages dirty
entries immediately before the underlying KV commit. The set must live on
`datastore.BasicTxn`, not on `db.Txn`: `ensureContextTxn` creates wrapper
copies that share the same `*BasicTxn`. The shared extension is
concurrency-safe and stores `(collection short ID, document short ID, docID)`,
deduplicating repeated writes to one document.

`BasicTxn` gains one around-commit coordinator. Unlike the existing
`OnSuccess` / `OnError` callbacks, which run after the KV commit, it can stage
KV writes before `underlyingTxn.Commit` and hold cleanup until commit returns.
All wrapper clones record into shared state; they do not register independent
lock-taking hooks. That state also records whether the transaction changes
definitions/compiled plans.

```go
// Collection create/save/delete and the P2P merge executor record identities.
txn.RecordDocumentWrite(colShortID, docShortID, docID)

// The one coordinator chooses exactly one gate mode for this BasicTxn.
// If there are no document writes or compilation changes, it takes no gate.
if !txn.HasWrittenDocuments() && !txn.ChangesViewCompilation() {
	return commitUnderlying()
}
var release func()
if txn.ChangesViewCompilation() {
	captureGate.Lock() // exclusive; never takes the read side too
	release = captureGate.Unlock
} else {
	captureGate.RLock()
	release = captureGate.RUnlock
}
defer release() // after commit result and any committed-plan publication

tracked := union(views.Tracked(), txn.TrackedAfterCommit())

groupID := newCaptureGroupID() // durable handoff identity, not a source snapshot
groupSeq := views.NextSeq()
captured := trackedDocuments(txn.WrittenDocuments(), tracked)
for ordinal, doc := range captured {
	if tracked.Contains(doc.CollectionShortID) {
		txn.Put(keys.NewViewDirtyKey(groupSeq, ordinal),
			encodeDirtyValue(nowUnixMilli, groupID, len(captured),
				doc.CollectionShortID, doc.DocShortID, doc.DocID))
	}
}

// On success, publish the committed tracked set/plans before releasing the
// chosen gate. On error, publish nothing.
```

The process-local `captureGate` closes the check/commit race. Any definition
commit that changes incremental tracking or compilation — create, local
enable, drop, source patch/migration, or active-version change — selects the
write side across its KV commit and committed tracked-set/plan publication.
A transaction that mixes definitions and document writes uses that one
exclusive mode and captures against the union of pre/post-commit tracking; it
never recursively takes the read side. The same definition transaction stages
a `/vi` scheduling marker for every view it invalidates, so fallback/rebuild
intent is durable before the in-memory plan publication.
The two possible lock orderings prove capture:

- Writer first: its commit finishes before the definition commit, so the
  document is visible to the later backfill snapshot.
- Definition first: the tracked set is published before the writer obtains
  the read side, so the writer stages a dirty entry in its own commit.

The gate is not held during backfill. It is a short commit/DDL fence, not a
view-state lock. Dirty entries remain blind puts; there are no old-document
reads, field comparisons, filters, or CRDT arithmetic on the write path. The
P2P merge path records the same identities, and the worker later reads merged
committed state.

The backlog is unbounded. Dirty entries are identity-only and small, so
sustained input above worker throughput grows durable pending work and
staleness rather than failing commits. Status reports pending counts, bytes,
and oldest work age; the operator response to sustained overload is to
repair, disable, or drop the offending view. A dirty put can still push an
otherwise near-limit transaction over a backend cap; that ordinary commit
error is returned.

**Truncate.** `collection.truncate` deliberately clears the context
transaction and deletes through root stores, including document-ID mappings,
so per-document capture cannot observe it. It already holds the collection's
write lock in the existing db lock set (`internal/db/lock`) for its whole
run, and every normal datastore read takes the matching collection read lock,
so ordering against readers and the worker needs no new mechanism — a
direct-fallback read during a truncate blocks exactly like every other query
does today. Before the first delete, truncate writes a unique
`/vi/<collectionShortID>/<id>` marker in `deleting` phase. After the final
attempt, both success and error paths try to set it to `ready` before the
collection lock is released.

Startup promotion is not the only recovery path. Whenever the worker holds a
collection's read lock, that acquisition proves no truncate remains active;
it promotes any leftover `deleting` marker to `ready` before doing other
source work. This covers a failed ready write in a live process as well as a
crash. The startup pass applies the same rule before accepting requests.

A ready marker schedules a rebuild of every view that reads the collection:
the worker increments each such view's build epoch and sets `rebuilding`;
with view-over-view rejected (§13), dependents are one level deep, so this is
a small loop that normally fits one commit, and the marker remains until
every affected view is durably scheduled. Pending invalidation markers make
affected reads use direct evaluation even before their individual lifecycle
record flips. This handles a partially failed truncate without enumerating
deleted docIDs. Retry emits another marker.

Blocking on a collection lock is safe on every backend, even while holding
LevelDB's only transaction slot: `Truncate` opens its backend transaction
before taking the collection lock, and its deletes bypass transactions
entirely, so a lock holder never waits on the slot and always finishes.

The worker wakes on database update events (as a signal only — the event bus
is not durable) and on a ticker that bounds staleness if events are missed
and drives the startup drain.

---

## 9. The worker and the drain step

One goroutine per node owns every mutation of view state: draining, backfill
scans, rebuild wipes, drops. Activities are interleaved in bounded slices so
none starves the others.

Each step opens at most one backend transaction at a time. A short discovery
snapshot identifies candidate collections and closes. The worker then takes
the candidates' collection read locks in the existing db lock set (owned by a
step-scoped lock holder, since the lock set releases on transaction close),
opens a new snapshot, and revalidates the candidates; the locks are held
through the step's write commit. Blocking on a collection lock is safe even
while holding a backend slot (§8). Read-only and read-write transactions both
occupy LevelDB's one slot.
The processing snapshot gathers state into a staged overlay, is discarded, and
a put/delete-only transaction commits it. On Badger the empty write-transaction
read set avoids conflicts with user documents.

Dirty entries sharing `captureGroupID` came from one writer transaction and
are handed off as a unit: the input group remains until every member has been
absorbed or durably continued for every dependent role. The group is
**bookkeeping, not an after-image or snapshot**. Dirty values contain identities
only, so a worker reread may observe a later committed value; its later dirty
entry then diffs to a no-op. Consequently the engine promises convergence, not
transaction-atomic intermediate view states.

Completed later transitions may update traces while earlier affected-row work
remains. Row work is presence-keyed and coalesced by
`(view, epoch, rowKey)`, so assembly reads the newest complete trace state and
redundant requests collapse. The fast path is:

1. For every document, run every source role in each dependent plan. Read the
   old projection by `(docID, docShortID)`, read current committed state by
   short ID, and produce at most one remove plus one add per role.
2. Step the circuit against the snapshot-plus-staged overlay, updating the
   current build epoch's base traces and arrangements.
3. After the selected transitions are ingested, traverse their affected-row
   rules and queue/coalesce assemblies. Separate rows may commit in different
   chunks, and later transitions may land before a queued row assembles.
4. Delete source input only when every dependent view/role is complete,
   durably continued, or terminally abandoned by a newer/degraded epoch.
   Evaluation-error outcomes follow §10.

**Transaction fit and oversized fan-out.** One document transition — its old
and current projections plus the trace writes they imply — must fit in one
worker transaction. The batch budget already shrinks a step down to a single
document; a document whose projected copies alone exceed the backend's
transaction cap is not maintainable and degrades the view with a reason
naming the document (see **Errors** below). Affected-row traversal for one
source group is not eligible until every document transition in that group
has committed.

Fan-out is different and fully supported: the affected traversal resumes in
bounded document-short-ID cursor chunks, without materializing the whole
fan-out list. Each chunk commits row work, any assembled row changes, and
cursor advancement together. Thus thousands of small affected rows make
progress in bounded commits; only an indivisible trace value or output row
over the backend limit is unrepresentable.

Batch budgets count input entries, staged bytes, and wall time. The worker
stops at the last complete unit that fits and alternates transition,
continuation, and assembly work. Entry/byte limits are hard. Wall time is a
soft target checked between iterator reads and units: one indivisible backend
operation can overrun it, so LevelDB transaction hold time is measured and
reported rather than falsely promised as a hard bound.

**Crash safety and epochs** follow from durable handoff. Input remains until
its effects and any continuation cursor are durable. A cursor advances only
in the commit containing its effects. All trace, row, and work keys carry
`BuildEpoch`. Entering building/rebuilding increments
the epoch atomically, so old-plan work is unreachable and is garbage-collected
in batches; it can never run against new traces. A crash before a commit
changes nothing, and a crash after it resumes from the new cursor.

**Conflicts.** On Badger, the worker's reads are on a discarded snapshot and
its write transaction touches only engine-private keys plus previously
committed dirty keys that no future writer reuses, so optimistic conflicts
with user documents do not occur. LevelDB serializes the transactions instead.
A user write that lands between worker snapshots belongs to a later step.

**Errors.** A failing step retries with backoff. Legitimate fan-out uses
continuations and does not degrade the view. Numeric result errors are a
recoverable query outcome handled by assembly (§10), not a maintenance
failure. A document transition that cannot fit one worker transaction, a
single trace value or encoded row/outcome above the backend limit, or a
repeatable internal semantic/codec failure atomically marks that view
`degraded`, records the reason (naming the document where one applies), and
sets `AbandonedThrough` to the current epoch. The terminal epoch acknowledges
all of the failed view's old work, so shared dirty groups can finish for
other views. A degraded view keeps answering reads by direct evaluation of
current sources (§11); `FlushViews` on it returns `client.ErrViewDegraded`
instead of waiting forever. `RepairViews` increments the failed view's epoch
and schedules a wipe and full backfill, relying solely on backfill rather
than abandoned work. If the degrade cause is still present — an oversized
document still projected by an unchanged definition — backfill re-degrades
with the same reason; the fix is changing the view or the data, and the
reason says so.

---

## 10. Assembly

Assembly rebuilds one output row from traces. It is the only place output
semantics live, and it is deliberately dumb: read state, build the nested
document, filter, project.

Aggregates are computed here, not maintained incrementally: assembly scans
the host's arrangement in document-short-ID order and folds with the same
type-specific helpers the query planner uses, extracted to
`internal/query/semantics`. Parity is by construction — both paths run the
same fold code over the same values — with one prerequisite: the planner's
document-derived folds must be standardized on document-short-ID enumeration
order, since floating-point (and float-folded integer) addition is
order-sensitive. The planner's move from `float64` folding to checked exact
integer arithmetic is explicitly *not* a prerequisite; because the helpers
are shared, both paths change together whenever that lands.

A checked, data-dependent error from a shared fold helper is a recoverable
query outcome and **never degrades the view**. Assembly stores a typed
evaluation-error outcome for that row and acknowledges its work, allowing
later transitions to proceed and requeue it. Successful reassembly replaces
the error with the row; the error-count update is atomic with that outcome
write. A nonzero count makes the view use direct evaluation of current
sources, never a partial stored result. With the current shared helpers no
accepted v1 shape produces such an error (`float64` folds do not
overflow-check), so this path is exercised by tests; it becomes live when the
planner adopts checked exact arithmetic. `VerifyViews` inspects the stored
outcome and compares result-vs-error plus typed error identity, rather than
treating fallback success as sufficient verification.

An evaluation-error outcome is not a row. It retains `docShortID`, and its
later replacement by a row or deletion is an ordinary outcome write;
persistent errors leave no dirty group wedged.

For a document-rooted view, row key = root docID:

1. Read the root's projected row from its base trace. Absent → the document
   is gone → delete its stored row or evaluation-error outcome. Done.
2. For each relation edge, attach children: prefix-scan the edge's
   arrangement under the root's key in document-short-ID order and recursively
   attach *their* children. Apply that child selection's own filter before
   adding it to the embedded array. For a to-one edge, prefix-read the unique
   related base-trace entry by logical docID.
3. Attach aggregate values by scanning the edge's arrangement with the
   planner's shared type-specific fold helper, applying any contribution
   filter to each projected child during the scan. A checked result error
   stores the recoverable outcome described above.
4. Evaluate the root filter (`internal/connor`) against the assembled
   document. Fail → delete the stored row.
5. Project selected output fields, apply aliases, encode, and stage with the
   root document's short ID.

For a grouped view, row key = encoded group key:

1. Scan the group's arrangement for the first member passing the group's
   row-local filter. None → delete the stored row (empty groups do not
   exist, matching a from-scratch run of the query).
2. Build the row: group-key fields (decoded from the row key), aggregates by
   the same arrangement scan and fold helpers, and the `_group` member array
   by prefix-scanning the group's arrangement in document-short-ID order and
   applying its member filter, if selected.

Two details here carry the exactness of the whole design:

- **Ordering.** Trace keys end with encoded document short ID, not docID, so
  unmodified member arrays reproduce a collection scan. Order/window
  modifiers are rejected everywhere in a v1 definition (§13); ordering and
  windowing belong to the reading query, so stored output never depends on
  whether the planner happened to use a forward or reversed index scan.
- **Numbers.** Aggregates fold through the planner's own helpers, so numeric
  behavior — including today's `float64` integer folding — matches direct
  evaluation exactly. Floating-point addition is order-dependent, so folds
  are not arrival-order state: assembly scans by document short ID and uses
  the same fold helper and order as the normal planner.

Cost of assembly, plainly: O(size of the assembled row) reads from
engine-local traces (sequential prefix scans); aggregate folds ride the same
scans. An aggregate whose members are not otherwise selected still scans its
group — O(members) contiguous engine-local reads (§16). A change to one book
rewrites its author's whole row — unavoidable, since the stored row embeds
the books — but the siblings come from one contiguous scan, not from
collection lookups.

---

## 11. Lifecycle

```
            create                    definition change / repair
  (none) ─────────▶ building ─▶ active ─────────▶ rebuilding ─▶ active
                        │            │                 │
                        └── error ──▶│ degraded ◀──────┘
                                     │     │ RepairViews → rebuilding
                            drop ────▶ dropping ─▶ (state deleted)
```

**Create and local enable.** `@materialized(if: true, incremental: true)` adds
a locally persisted `client.CollectionVersion.IsIncremental` flag; it is not
part of the synced collection CRDT. `AddView` can set it at creation. A synced
view arrives with `IsMaterialized=false` and `IsIncremental=false`, then a
local `PatchCollection` may atomically set both true. Patching an existing
materialized stored-query view from incremental false to true is also allowed.
The patch validates/classifies under the capture gate's write side; missing
state means `building` and reads fall back immediately. For v1 the opt-in is
monotonic per collection version: true-to-false is rejected because handoff
to the legacy manual cache is not defined. Dropping the view remains allowed.
Creation starts at build epoch 1.

**Backfill.** For each source collection, scan it in batches; each batch is a
synthetic handoff group through the same transition/assembly path (diff against
the initially empty base trace, complete every transition, then queue the
batch's deduplicated affected keys). A per-source cursor makes it resumable.
Live writes during backfill just append dirty entries and are drained
between scan batches; because both paths go through the base-trace diff,
any interleaving or repetition is a no-op or a correct update. After every
cursor reaches the end, captured dirty and continuation work for the view is
drained before the state flips to `active`. Reads before that fall back to
running the stored query directly, so the view is usable (slowly) while it
builds.

**Definition change / repair.** A change to any fingerprint input triggers
rebuild. A durable scheduling record first makes the affected views fall back
on read; the worker then flips them to `rebuilding` and increments build
epochs/resets `EvaluationErrors` in bounded commits, and backfill follows.
Old-epoch traces, rows, and work become unreachable per flip and are
prefix-deleted in bounded GC slices. Reads fall back to direct evaluation
throughout, so nothing serves rows computed under a stale query, source
schema, relation, migration, or Lens transform. `RepairViews` returns only
after the worker has durably committed `rebuilding` for every selected view;
the asynchronous wipe/backfill follows. The root-only method commits and
closes its small marker transaction before it waits for that scheduling
acknowledgement; it never waits on the worker while holding a user/backend
transaction.

**Drop.** Set `dropping` (reads now error), remove from the tracked set, then
prefix-delete every epoch's traces, rows, work, and the state
record last. Runs on the worker, so a drop cannot race a drain step's writes.

**Startup.** One pass over state records: no record → backfill; `building` /
`rebuilding` → resume (wipe first if rebuilding); `active` → fingerprint
check, mismatch → rebuild; `degraded` → wait for repair; `dropping` → resume
the drop; record without a live collection → delete its prefixes. Then seed
the sequence counter, discard/sweep non-current-epoch work, and
resume current markers/continuations before any view is declared active or
the worker is reported caught up.

**Reads**, by lifecycle:

| Lifecycle | Read behavior |
|---|---|
| `active` (fingerprint matches, zero evaluation-error count) | serve stored rows |
| `active` (nonzero evaluation-error count) | evaluate the stored query directly |
| `active` (fingerprint mismatch — definition changed, worker not caught up) | treat as rebuilding |
| `building`, `rebuilding` | evaluate the stored query directly |
| `degraded` | evaluate the stored query directly; the reason stays in status |
| `dropping` | error |

Serving scans `/vr/<viewShortID>/<currentEpoch>/`. Document-rooted rows sort
deterministically by `docShortID`; grouped roots sort by encoded group row
key. This default sequence is not part of the correctness contract. A
definition carries no order or windows (§13), so ordering and windowing
always belong to the reading query: user queries *against* the view (their
own filters, order, limit) run above this, unchanged, over the complete
stored rows.

---

## 12. End-to-end walkthrough

The view from §7:

```graphql
# AddView(query, sdl)
query {
  Author {
    name
    books(filter: {published: {_eq: true}}) { title }
    bookCount: _count(books: {})
  }
}

type AuthorView {
  name: String
  books: [BookView]
  bookCount: Int
}
```

Collections: `Author {name}` (short ID 7), `Book {title, published,
author: Author}` with the foreign key `author_id` on Book (short ID 8).
View short ID 12. Existing data: author `A1` ("Ann"), books `B1`
("Go", published, author A1) and `B2` ("Drafts", unpublished, author A1).

**1. Creation.** `AddView` validates and classifies the query, commits the
definition. The worker finds no state record for view 12, writes
`{building, fingerprint: f0, epoch: 1}`, and compiles the plan: Author base trace
(projection: name), Book base trace and books-by-author arrangement
(projection: title, published, author_id), and the assembly plan. `bookCount`
is counted at assembly by scanning books-by-author (the `_count` target has
no filter, so every book contributes). Book's `published` filter is wired per
§7.

**2. Backfill.** Scan Authors: `A1` diffs against an empty base trace →
delta `Add(key=A1, doc=A1, short=sid(A1), {name: Ann})` → base trace write
`/vt/12/1/authors/A1/sid(A1) = {docID: A1, row: ...}`; affected row keys
`{A1}`. Scan Books: `B1` → base trace + arrangement write
`/vt/12/1/books-by-author/A1/sid(B1) = {docID: B1, row: {title: Go,
published: true, author_id: A1}}`;
affected `{A1}`. Same for `B2`. Assembly of `A1`
(coalesced once per batch): root row from the base trace; scan
`/vt/12/1/books-by-author/A1/*` → B1, B2 in document-short-ID order; the `published`
filter keeps B1 and drops B2 from the embedded array; `bookCount` counts the
same scan → 2 (the count has no filter, so B2 contributes even though the
array drops it, matching what the query returns);
row stored at `/vr/12/1/A1 = {docShortID: sid(A1), fields: {name: Ann, books:
[{title: Go}], bookCount: 2}}`. Cursors reach the end → state record flips
to `{active}`.

**3. A read.** `query { AuthorView { name bookCount } }` → lifecycle active,
fingerprint matches → prefix scan `/vr/12/1/`, decode, project. No composition,
no joins.

**4. A steady-state write.** User updates B2: `published = true`. The
transaction writes the document and appends
`/vd/1042/0 → (t, group=g7, size=1, collection=8, sid(B2), B2)`. The
worker wakes, diffs B2 against its base trace: `Remove(A1, B2, old)`,
`Add(A1, B2, new)`. Circuit: arrangement entry for `(A1, B2)` replaced.
Affected keys from the key rule: old FK A1, new FK A1 → `{A1}`. Assembly of
A1: now both books pass the `published` filter → new row `{name: Ann, books:
[{title: Go}, {title: Drafts}], bookCount: 2}` → differs from stored →
staged. One fast-path commit updates arrangement/base/row and deletes
`/vd/1042/0`.

**5. A re-pointed foreign key.** B2's author changes to A2. Diff:
`Remove(key=A1, B2, old)`, `Add(key=A2, B2, new)` — the key rule yields
`{A1, A2}`. Assembly rebuilds both rows: A1
loses the book from its array and count; A2 (assembled for the first time)
gets a row if author A2 exists in the Author base trace — if A2 doesn't
exist yet, assembly finds no root row and stores nothing; when A2 is later
created, its own dirty entry assembles the row with B2 already in the
arrangement. Dangling references heal without special handling.

**6. A delete.** Author A1 is deleted. Dirty entry → diff removes A1 from
the base trace → affected `{A1}` → assembly finds no root row → stored row
`/vr/12/1/A1` deleted. The books' arrangement entries remain (their documents
still exist); they simply have no row to appear in until an A1 exists again.

**7. Flush and verify.** A test does: mutate → `FlushViews(ctx)` (blocks until
the selected view is caught up) → `VerifyViews` — which runs the stored query
from scratch and compares the result set to the stored rows. When the worker is
caught up they must be identical.

---

## 13. Supported query surface

The first version deliberately accepts a strict subset of the query features
views support today. The classifier runs at `AddView` and at local incremental
enable, rejecting unsupported shapes with a stable, machine-readable reason
(surfaced in status) before any build begins.

Accepted:

| Shape | Mechanism |
|---|---|
| field selection, aliases, `_docID` | projection at ingest, shaping at assembly |
| filters, including on relation fields | evaluated at assembly on the assembled row via `internal/connor` |
| relation trees, 1:1 and 1:N, any nesting depth | one arrangement per edge (FK side, keyed by FK); assembly attaches recursively |
| `groupBy` on scalar fields (nil group values form their own group) | root arranged by encoded group key; row existence decided by scanning members at assembly |
| `_count`, `_sum`, `_avg`, `_min`, `_max`, `_group` arrays (root or grouped, integer or float) | arrangement scan at assembly with the planner's shared fold helpers, after the fold-order standardization in §10 |
| aggregates over related children (`_count(books: {...})`) with filters on the child's own fields | contribution filter applied to each projected child during the assembly scan |

Rejected, with the reason:

| Shape | Why |
|---|---|
| `order`, `limit`, or `offset` anywhere in the definition — root, nested, or grouped | the same clauses in the reading query operate on the same complete stored rows with identical semantics; definition-level support is deferred (§16) |
| relations selected inside a grouped view | group rows have no root document to attach them to (matches what views support today) |
| aggregate contribution filters over the contributor's relations | the contribution decision is made against the projected child row during the assembly scan, which does not assemble the child's relations; lift later if needed |
| aggregate targets with their own `limit`/`offset`/`order` (`_count(books: {limit: 5})`) | the result depends on a nested window not maintained in v1 |
| any view as a source of an incremental view | incremental view-over-view is deferred (§16); a non-materialized or manual materialized view over an incremental view covers composition today |
| `_version`, CID/docID time-travel targets, `showDeleted` | historical state is not maintained |
| Lens-transformed views, `_similarity` | deferred; both are per-row transforms that fit assembly, but neither is in scope for the first version |
| sources protected by document-level access policies | maintenance runs without a user identity; a maintained row set cannot vary per reader |

---

## 14. Correctness

For an active, non-degraded view, five invariants carry the design:

1. **Capture.** The capture gate makes every normal tracked document commit
   include a dirty entry; truncate persists a collection invalidation before
   any bypass delete begins.
2. **Durable handoff.** Capture-group input is deleted only after every
   view/role is complete, durably continued, or covered by a durable
   terminal abandoned epoch. A work cursor advances only in the commit
   containing its output effect.
3. **No lost affected key.** Every current-epoch trace transition retains
   group/continuation work until its affected-key traversal and assemblies
   complete. Incrementing epoch supersedes it only together with a full
   rebuild obligation.
4. **Base trace = last ingested state.** After a source transition finishes,
   the current-epoch base trace holds the projection read for that document.
   That may already include a later committed write; reprocessing its later
   dirty identity then produces an empty delta. Once caught up, every base
   trace therefore matches current source state.
5. **Assembly is deterministic.** For accepted query shapes,
   `assemble(traces, rowKey)` uses the same filters, encodings, shared fold
   helpers, checked evaluation errors, and explicit document-short-ID
   ordering contract as direct evaluation.

Convergence argument, short form: when an active view is caught up, capture
(1) has delivered every normal change and every truncate has forced a rebuild.
Durable handoff and affected-key closure (2, 3) mean there is no ingested
transition whose row work remains. Base traces therefore match current source
projections (4). Every affected row has run deterministic assembly (5), so
neither a stored row nor stored evaluation error can mismatch direct
evaluation. Crashes and
duplicate delivery do not change the argument because queue advancement is
atomic and re-diffing an absorbed state is empty.

**The residual risk is semantic, not mechanical:** assembly is a second
implementation of the query's meaning, and it must match the query planner
exactly — filter edge cases, nil handling, numeric typing, array ordering,
average division. Three mitigations, all mandatory:

- Reuse the planner's own building blocks wherever one exists: the filter
  matcher (`internal/connor`), the field-value encoding package, the scalar
  coercion helpers, and the aggregate fold helpers
  (`internal/query/semantics`).
- `VerifyViews`: evaluates the view from scratch through the normal query path
  without modifying state. Roots compare as a multiset (definitions carry no
  order, and no-order query sequence is unspecified); nested arrays remain
  order-sensitive. Run it in every integration test after a flush.
- A differential property test from day one: random mutation sequences
  against randomly generated accepted view shapes; after every flush,
  verify. This test is the design's real safety net and is not optional.

---

## 15. Consistency contract

Written plainly for users:

- A write is reflected after the worker processes its dirty and any
  continuation/row work, not within the writing transaction. There is no
  read-your-writes guarantee.
- Different rows may reflect different moments between drains. Dirty entries
  retain identities rather than immutable after-images, so a worker processing
  transaction T1 may already read one document at T2 while another trace still
  reflects T1. Output rows from one transaction may also appear in separate
  assembly chunks. Transaction-atomic intermediate visibility is not promised;
  the view converges whenever the worker catches up.
- Lag is visible: dirty/continuation/row-work counts and bytes, oldest work
  age, build progress, and the durable committed-step counter.
- `FlushViews(ctx)` takes no locks and stalls no writers. It asks the worker
  to reconcile committed definitions and missing state first, so AddView or
  Repair followed immediately by Flush cannot observe an empty queue before
  build scheduling. It then polls read snapshots until the selected views
  show no pending work — no dirty entry, invalidation marker, continuation,
  queued assembly, or build/rebuild scan. A commit stages its dirty entries
  atomically, so a snapshot can never see a document change without its
  pending work. Under sustained concurrent writes the quiescent point may
  never arrive; the context bounds the wait, and work committed after Flush
  returns is not covered. Degraded selected views return
  `client.ErrViewDegraded`.
- `VerifyViews` evaluates the direct query and the incremental serving path
  in one datastore read snapshot. That snapshot also confirms matching
  lifecycle/fingerprint and no pending work for the selected views, returning
  retryable `client.ErrViewsNotCaughtUp` if the check fails, so a concurrent
  commit cannot create a false success or mismatch — and no writer is ever
  blocked.
- The backlog is unbounded and durable. Sustained input above worker
  throughput grows pending work and staleness rather than failing commits;
  status makes the growth visible, and the operator response is repair,
  disable, or drop.
- On concurrent backends, capture adds the short read-side gate plus blind
  dirty puts. On LevelDB, every worker read or write transaction temporarily
  occupies the backend's only transaction slot and therefore blocks user
  transactions. Entry/byte slices are hard bounds; wall time is a soft target
  because one backend operation can overrun it. Status and benchmarks report
  observed hold times.
- Backlog alone leaves an active view readable and stale. Only an oversized
  indivisible unit (a document transition, trace value, or encoded row above
  the backend transaction limits) or a repeatable internal
  correctness/encoding failure degrades a view — and a degraded view still
  answers by direct evaluation; data-dependent aggregate errors and
  building/rebuilding views use the same direct path.

---

## 16. Simplifications taken, and their ceilings

Each of these was chosen deliberately; the ceiling names what to build if it
is ever hit.

1. **Signs are ±1, state is presence-keyed.** No general weights, no
   weight-merge compaction. Ceiling: query features that merge row identity
   (DISTINCT-like) need real Z-set weights back in the delta and trace types.
2. **All filters evaluate at assembly.** Traces retain non-matching rows and
   assembly discards them; group membership and aggregate contribution are
   decided during assembly's scans too, so no filter runs at ingest anywhere.
   This costs storage but keeps every filter on the shared matcher. Ceiling:
   provably row-local ingest pre-filters as pure optimizations.
3. **All aggregates scan the arrangement at assembly.** No accumulators, no
   ordered-by-value traces, no incremental extremum tracking. O(group) per
   affected key, from a contiguous engine-local scan folded with the
   planner's shared helpers. Ceiling: exact accumulators for count/sum hot
   paths, and a value-ordered trace per extremum spec, if profiling demands
   them.
4. **Per-view traces; no sharing.** Two views over the same collection store
   two projections. Sharing would need reference counting on drops. Ceiling:
   share base traces keyed by (collection, projection hash).
5. **The single worker is the concurrency model.** No parallel drains, no
   sharding. Simplicity of every other section depends on this. Ceiling:
   partition the *views* across a small worker pool (each view still has one
   owner) — never concurrent writers to one view's state.
6. **Backfill restarts are coarse.** The per-source cursor resumes scan
   position; everything else re-runs idempotently. No finer checkpointing.
7. **No incremental view-over-view.** The classifier rejects a view as a
   source; a non-materialized or manual materialized view over an
   incremental view covers composition. Ceiling: dependent-dirty propagation
   — source-row changes feeding a dependent view's input queue — plus the
   upstream/downstream closure rules for Flush, Verify, and Repair.
8. **No sync mode.** Every incremental view is asynchronous. A per-view
   synchronous mode (maintained inside the writer's transaction) is possible
   in principle but reintroduces write-path coupling; it is out of scope.
9. **One document transition fits one worker transaction.** A document whose
   projected copies exceed the backend transaction cap degrades the view
   with a reason naming it. Ceiling: phased transitions — chunked projection
   blobs and per-node cursors — if real deployments project multi-megabyte
   documents into views.
10. **Definitions carry no order or windows.** Reading queries order and
    window the complete stored rows with identical semantics. Ceiling:
    definition-level root order/limit via persisted sort tuples and a shared
    comparator at serve time; collection indexes rejoin the fingerprint in
    the same change.
11. **No admission control and no exclusive barrier.** The backlog is
    unbounded; Flush and Verify never stall writers. Ceilings: watermark
    admission with a retryable commit error if unbounded growth proves real;
    an opt-in exclusive flush barrier if a terminating flush under sustained
    write load is ever required.

---

## 17. Package layout

```
internal/dataflow/        generic executor — no GQL, no collections
    delta.go              Sign, Entry, Delta, consolidation
    trace.go              StateStore, trace access, staging
    circuit.go            Node, Circuit, topological Step
    nodes.go              Transform, Arrange
internal/views/           the view engine — GQL-aware
    compile.go            request.Select → Plan (circuit, key rules, fingerprint)
    classify.go           accepted shapes + rejection reasons
    assemble.go           row assembly (uses internal/connor)
    engine.go             worker loop, drain step, flush, status counters
    work.go               dirty dispatch, continuations, row-work cursors
    lifecycle.go          backfill, rebuild, drop, startup
    rows.go               row codec, dirty/trace/row/state helpers
    errors.go
internal/keys/
    datastore_views.go    the seven key families (§6)
internal/query/semantics/
    aggregate.go          shared aggregate fold helpers, deterministic order
internal/datastore/
    txn.go                shared written-doc state and around-commit hook
internal/planner/
    view_incremental.go   serving node: row scan, lifecycle and fingerprint
                          dispatch
internal/db/
    views.go              wiring: engine construction and start/stop, the
                          capture gate + commit-time append, definition-
                          commit notifications, the status/verify/repair/
                          flush entry points
    collection_truncate.go
                          durable collection invalidation before root deletes
```

Dependency rule: `internal/dataflow` imports only the standard library and
`internal/core`; it does not interpret document or collection semantics.
`internal/query/semantics` is a lower-level shared dependency of both planner
and views. `internal/views` imports `client`, `client/request`, `dataflow`,
`internal/core`, `internal/keys`, `internal/connor`, and query semantics —
never planner or db. The db layer injects document reads, short-ID binding,
and collection scans; the planner imports `internal/views` only for the row
codec and serving metadata. The planner already knows how to evaluate a non-materialized
view directly. Lifecycle fallback, forced direct evaluation of an incremental
materialized view, and `VerifyViews` are new db/planner integration work.

---

## 18. Proposed public API

- Existing `@materialized` gains `incremental`, as in
  `@materialized(if: true, incremental: true)`. It persists local
  `CollectionVersion.IsIncremental`, is never synced, and may be enabled by
  local `PatchCollection` as described in §11. `incremental` defaults false.
  Like existing `if`, repeated directives OR their values independently;
  after aggregation, `incremental=true` is rejected on a non-view or when the
  final materialized value is false.
- Existing `RefreshViews` remains for manual materialized views and returns
  no-op success for incremental ones.
- New `ListViewStatus` reports name/version, lifecycle/reason, fingerprint,
  classifier reason, all pending work counts/bytes and oldest age,
  recoverable evaluation-error count, durable step count, and build
  progress.
- New `VerifyViews` evaluates direct and incremental paths in one read
  snapshot without modifying view state (returning retryable
  `client.ErrViewsNotCaughtUp` when that snapshot shows pending work), and
  reports row/nested-value mismatches using §14's multiset-root rule.
- New `RepairViews` schedules wipe + backfill and returns after scheduling;
  "scheduled" means the rebuilding lifecycle is already durable for each
  selected view. Callers use `FlushViews` to wait for the rebuild itself.
- New `FlushViews` waits, lock-free, until the selected views are caught up
  or the context ends. It returns immediately for a degraded selected view.

The four new global worker APIs belong on root-only `client.TxnStore`, not
`client.Store`: `client.Txn` embeds `Store`, and waiting for or controlling the
worker through an open user transaction can deadlock, especially on LevelDB.
HTTP transaction routes reject them. They are also exposed by non-transactional
HTTP and CLI endpoints. All four reuse the existing
`acpTypes.NodeRefreshViewPerm`: they expose or control the same node-wide cache
state as `RefreshViews`. The existing `AddView` API comment must note that
incremental materialization builds asynchronously and can be awaited with
`FlushViews`.

All four alias the existing `GetCollectionsOptions` selection contract. With
no options they select active collection versions only: Flush/Verify/Repair
then keep the incremental views, while `ListViewStatus` keeps all selected
stored views and classifies manual ones on demand. `SetGetInactive(true)` adds
inactive versions; an explicit `VersionID` selects that exact version even if
inactive, matching `GetCollections`. `CollectionName`, `CollectionID`, and
`CollectionSetID` retain their existing meanings. Selecting a stored manual
view for Flush/Verify/Repair returns `client.ErrViewNotIncremental`.

```go
// In client/options.
type ViewOptions = GetCollectionsOptions
type ViewOptionsBuilder = GetCollectionsOptionsBuilder
func Views() *ViewOptionsBuilder

// Methods added to client.TxnStore only.
ListViewStatus(ctx context.Context,
	opts ...options.Enumerable[options.ViewOptions]) ([]client.ViewStatus, error)
VerifyViews(ctx context.Context,
	opts ...options.Enumerable[options.ViewOptions]) ([]client.ViewVerification, error)
RepairViews(ctx context.Context,
	opts ...options.Enumerable[options.ViewOptions]) error
FlushViews(ctx context.Context,
	opts ...options.Enumerable[options.ViewOptions]) error
```

The public result shape is fixed enough for Go mocks and HTTP JSON to agree:

```go
type ViewStatus struct {
	Name             string            `json:"name"`
	CollectionID     string            `json:"collectionID"`
	VersionID        string            `json:"versionID"`
	IsIncremental    bool              `json:"isIncremental"`
	Lifecycle        string            `json:"lifecycle"`
	Reason           string            `json:"reason,omitempty"`
	Fingerprint      string            `json:"fingerprint,omitempty"`
	ClassifierReason string            `json:"classifierReason,omitempty"`
	Pending          ViewPendingWork   `json:"pending"`
	EvaluationErrors uint64            `json:"evaluationErrors"`
	StepCount        uint64            `json:"stepCount"`
	Build            ViewBuildProgress `json:"build"`
}

type ViewPendingWork struct {
	Dirty           uint64 `json:"dirty"`
	Invalidations   uint64 `json:"invalidations"`
	Continuations   uint64 `json:"continuations"`
	Assemblies      uint64 `json:"assemblies"`
	Scans           uint64 `json:"scans"`
	Bytes           uint64 `json:"bytes"`
	OldestUnixMilli int64  `json:"oldestUnixMilli"` // zero means none
}
type ViewBuildProgress struct {
	SourcesDone  uint64 `json:"sourcesDone"`
	SourcesTotal uint64 `json:"sourcesTotal"`
}

// ViewValue's explicit tag is also the JSON representation; Value contains
// only JSON-native scalar/array/object forms, never a Go interface type name.
type ViewValue struct {
	Present bool   `json:"present"`
	Type    string `json:"type,omitempty"`
	Value   any    `json:"value,omitempty"`
}
type ViewMismatch struct {
	Path        string    `json:"path"`
	Direct      ViewValue `json:"direct"`
	Incremental ViewValue `json:"incremental"`
}
type ViewEvaluationError struct {
	Code    string               `json:"code"`
	Path    string               `json:"path,omitempty"`
	Details map[string]ViewValue `json:"details,omitempty"`
}
type ViewVerification struct {
	Name                string               `json:"name"`
	CollectionID        string               `json:"collectionID"`
	VersionID           string               `json:"versionID"`
	DirectRowCount      uint64               `json:"directRowCount"`
	IncrementalRowCount uint64               `json:"incrementalRowCount"`
	DirectError         *ViewEvaluationError `json:"directError,omitempty"`
	IncrementalError    *ViewEvaluationError `json:"incrementalError,omitempty"`
	Mismatches          []ViewMismatch       `json:"mismatches,omitempty"`
}
```

Lifecycle/type/error strings are stable machine-readable codes; new result
fields are additive. Semantic row/error mismatches are verification results,
not transport errors. Public sentinel errors are `client.ErrViewDegraded`,
retryable `client.ErrViewsNotCaughtUp`, and `client.ErrViewNotIncremental`.
HTTP maps lifecycle/selection conflicts to 409, preserving a machine-readable
error code; context cancellation uses the existing timeout mapping.

---

## 19. Non-obvious work items

Called out so they are scoped, not discovered:

1. **Deterministic encodings.** Group keys and trace keys need the
   order-preserving field-value encoding already used for datastore keys;
   row records need a canonical CBOR codec with explicit type tags. Nil
   group-key values must encode distinctly and sort stably.
2. **Filter adapter.** Assembly evaluates request-level filters with
   `internal/connor`, which the planner drives through its own mapping
   layer. A small adapter must normalize request filters onto assembled
   rows exactly as the planner would — this adapter is where filter-parity
   bugs would live, so it gets targeted differential tests.
3. **Ordering contract.** Trace suffixes use encoded document short IDs and
   values retain docIDs. Definitions carry no order (§13), so roots always
   compare as multisets while nested arrays retain document-short-ID order;
   assembly and the planner fold aggregates in that same order (§10).
4. **Projection unions.** The compiler must collect every selected, filtered,
   FK, group, and aggregate-target field for every source role;
   relation paths also synthesize hidden roles/edges, not just leaf fields.
   A test derives the dependency closure independently and compares it.
5. **Self-relations.** A collection can appear as several sources of one view
   (an employee/manager tree). Source plans are per role; a dirty document
   runs every role's diff and resumable affected-key rule.
6. **Transaction budgets, groups, and continuation.** Entry/byte budgets are
   hard; wall time is measured as a soft target. Writer groups are durable
   handoff units, not after-images; row work coalesces across groups.
   Affected-row scans advance in epoch-tagged cursor chunks. A document
   transition must fit one worker transaction; one that cannot — or one
   indivisible trace value or encoded row/outcome over the backend limit —
   degrades the view with a reason naming the culprit. Crash tests stop
   after every commit boundary.
7. **Capture, truncate, and hygiene.** Implement shared `BasicTxn` written-doc
   state and one mode-selecting around-commit coordinator, including mixed
   definition/document transactions. Add capture-group IDs, random work IDs,
   and startup sequence-counter recovery. Truncate tests cover deleting/ready
   promotion after both crash and live ready-write failure, reader blocking
   on the collection lock during truncate, and dependent invalidation after
   docID mappings disappear.
8. **Aggregate parity.** Extract the planner's fold helpers into
   `internal/query/semantics` and standardize document-derived fold order on
   document short ID in both paths. Differential tests cover float32/float64
   rounding, nils, empty groups, and filtered contributions. The planner's
   move to checked exact integer arithmetic is independent follow-up work;
   because the helpers are shared, views inherit it when it lands (§10).
9. **Fingerprint manifest.** Canonically serialize all transitive compile
   inputs and format versions, excluding collection indexes. Tests change
   only a source field/relation, active version, migration, or transform and
   require mismatch plus epoch rebuild; an index-only change must *not*
   change the fingerprint or trigger a rebuild. Crash tests prove old-epoch
   work never executes and degraded epochs do not retain shared dirty
   groups.
10. **Public plumbing.** Extend the GraphQL directive schema/parser and local
    `client.CollectionVersion` persistence; add root `TxnStore` methods,
    options/results/errors, regenerated mocks, HTTP handlers/client and error
    codes, CLI commands, and `NodeRefreshViewPerm` checks. Cover directive
    defaults/OR validation; P2P receive initializes both flags false for synced
    views.
11. **Test harness integration.** A test-matrix flag runs existing view suites
    with incremental maintenance enabled, auto-skipping classifier-rejected
    shapes, and flushes before assertions. Add deterministic tests for both
    capture-gate orderings and mixed exclusive commits, writes through a cloned
    transaction followed by owner commit, identity rereads that absorb later
    writes, immediate Add/Repair→Flush reconciliation, snapshot-consistent
    Verify under concurrent writers, degraded-view fallback reads and
    evaluation-error recovery, synced view local enable, view-source
    rejection, and checked-in property-test seeds.
12. **Backend tests and benchmarks.** Verify user transactions block without
    lock-order deadlock on a truncating collection on every backend, Flush
    covers all work committed before it was called, and soft-target overruns
    are reported. Benchmark capture gate + dirty puts, drain and continuation
    throughput, fan-out, backfill, and serve latency on each backend.

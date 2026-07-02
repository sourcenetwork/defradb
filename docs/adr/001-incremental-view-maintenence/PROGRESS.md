# ADR 001 — Implementation Progress Log

Loop state for the goal-loop executing `IMPLEMENTATION_PLAN.md` per `GOAL_PROTOCOL.md`.

## Phase status board

| Phase | Status | Phase-start SHA | Notes |
|---|---|---|---|
| P0 — Manual-path oracle coverage (T-3) | implementing | c10558c2ce0c9ab24db2fea6719771f18de80c89 | |
| P1 — Delta algebra + state schema | pending | | |
| P2 — Capture-registry generalization | pending | | |
| P3 — Vertical slice: projection/filter | pending | | |
| P4 — Lifecycle framework | pending | | |
| P5 — Relation joins & arrangements | pending | | |
| P6 — Aggregates/groupBy/min-max/order-limit | pending | | |
| P7 — Dependency manager | pending | | |
| P8 — Observability/benchmarks/GA | pending | | |

---

## P0 — Manual-path oracle coverage (T-3 debt)

- **Status:** implementing
- **Phase-start SHA:** `c10558c2ce0c9ab24db2fea6719771f18de80c89`
- **Started:** 2026-07-02

### Execution plan

Tests only — zero production-code change (bug fixes, if any, land as separate clearly-labeled
commits). New suites under `tests/integration/view/`, one package per construct family, running
under both `DEFRA_VIEW_TYPE` values (cacheless + materialized):

1. `aggregates/` — inline child aggregates in view queries: `COUNT`/`SUM`/`AVG`/`MIN`/`MAX`
   over child relations (extends the lone existing `one_to_many/with_count_test.go` coverage),
   aggregates with filters, multiple aggregates per view. Root-level aggregate rejection shape
   documented if it errors.
2. `group_by/` — `groupBy` in view queries with `GROUP` member rendering and grouped
   aggregates.
3. `order/` — definitional `order`, `limit`, `offset` (and combinations) in view queries;
   interaction with user-level order/limit over the view.
4. `similarity/` — constant-vector `SIMILARITY` in view queries.

Conventions validated against the tree (drift check done 2026-07-02):

- Actions are the `tests/action` structs (`AddCollection`/`AddView`/`AddDoc`/`Request`);
  runner is `testUtils.ExecuteTestCase`; aggregate keywords are UPPERCASE on this branch
  (`client/request/consts.go:50-54`); unaliased aggregates in view queries error
  ("aggregate must be provided with a property to aggregate", issue #2113) so view queries
  alias every aggregate.
- View SDL uses `@materialized(if: false)`; the harness rewrites per view type
  (`tests/action/add_view.go:65-144`). Auto-refresh before requests under materialized
  (`tests/action/request.go:124-129`) is the intended manual-path behavior for P0.
- LevelDB auto-skips all `AddView` tests (`tests/integration/utils.go:2397-2427`) — nothing
  to do.
- Oracle definition: view results must match the equivalent direct query over the source
  collection(s). Divergence = manual-path bug → triage per protocol (trivial fix = separate
  commit; non-trivial = documented skip + issue writeup here).

### Execution notes

- Implemented via one Workflow (4 parallel suite-writer agents). 26 new tests across 24 files
  in `tests/integration/view/{aggregates,group_by,order,similarity}/`. All suites green under
  both `DEFRA_VIEW_TYPE` values with `-race -shuffle=on -count=1`; full `make lint` green.
- Environment fixes (not repo changes): `make deps:test` was needed in this worktree (lens WASM
  fixtures unbuilt — pre-existing `view/simple` transform-test failures, not caused by P0);
  `yamllint` installed via nix profile.
- Syntax/SDL shapes discovered (first-ever precedent, relevant to P6 classifier/compiler):
  aggregates and GROUP rendering in view queries MUST be aliased; grouped aggregates use
  `COUNT(GROUP: {})`/`SUM(GROUP: {field: X})`; GROUP members declared via aliased field +
  `interface` child type in view SDL; result typing identical across both view types
  (COUNT→int, SUM/MIN/MAX(Int)→int64, Float aggregates→float64, SIMILARITY→float64).

### Manual-path findings & triage (per protocol bug-triage rule)

1. **Root-level aggregate view query accepted at AddView, fails later** (`collection not found`
   at first query [cacheless] or at create-time refresh [materialized]). Parser wraps top-level
   aggregates in a synthetic Select named `COUNT`, defeating `addView`'s Select guard
   (`internal/request/graphql/parser/query.go:47-58`, `internal/db/view.go:66`). **Verdict:
   document, no fix in P0** — proper rejection at AddView is a production behavior change in
   CON-5 territory (view validation is nearly absent by design today); IVM adds real
   classification at opt-in in P3. Actual behavior encoded in two view-type-pinned tests
   (`view/aggregates/root_level_test.go`). Suggested follow-up: upstream issue for AddView
   rejection of non-Select view queries.
2. **Unaliased `GROUP` rendering in a view query is unusable** — cacheless: auto-generated
   `GROUP` field shadows the SDL-declared one (query-time GraphQL validation error);
   materialized: create-time refresh fails with "group may only be referenced when within a
   groupBy request". Aliased form (`members: GROUP {...}`) works and matches the oracle.
   **Verdict: document, no fix in P0** — same CON-5 reasoning; parallels the known unaliased
   aggregate limitation (issue #2113). Behavior encoded in two view-type-pinned tests
   (`view/group_by/with_group_test.go`).
3. **SIMILARITY in any view query panics on both view types** — `ChildSelect.UnmarshalJSON`
   (`client/request/select.go:216-267`) type-sniffs only `Select` ("Fields") and `Aggregate`
   ("Targets"); a `Similarity` deserializes as a plain `Field`, dropping Vector/Target, and the
   mapper panics (`internal/core/doc.go:208`). The stored view query round-trips through JSON on
   load, so every post-creation use breaks. **Verdict: trivially-scoped pre-existing bug → fixed
   in a separate `fix:` commit in this phase** (adds the missing "Vector" sniff branch +
   round-trip unit test); the 9 skipped similarity tests are un-skipped with the fix.
4. **User-level SIMILARITY over a materialized view's projected array field panics** in
   `core.expandViewItem` (`internal/core/view_item.go:82`) — the user request extends the view's
   DocumentMapping beyond the cached positional item. Adjacent to known issue #3428; rooted in
   the positional view-item encoding that D8 retires for maintained views. **Verdict: document
   as view-type-restricted test, no fix** — non-trivial, touches the positional encoding design.
   Test kept green cacheless-only (`view/similarity/user_level_test.go`).

### Review gate

- (pending)

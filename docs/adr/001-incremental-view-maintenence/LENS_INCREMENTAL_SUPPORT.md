# ADR 001 Addendum — Incremental Maintenance of Lens Transforms

Status: Draft for review (research + requirements; companion to `REQUIREMENTS.md`)
Date: 2026-07-01
Scope: What it would take — on DefraDB, on the Lens project (`github.com/sourcenetwork/lens`),
or both — to lift the Lens exclusion in `REQUIREMENTS.md` (D10, FR-C9) and incrementally
maintain views that use Lens transforms.

This document does **not** modify `REQUIREMENTS.md`; §10 lists the exact amendments it would
make if accepted. All codebase claims below were validated against this worktree and against
the pinned lens engine source (`host-go@v0.11.0` in the module cache) plus the `lens_sdk` 0.8.1
Rust SDK source.

---

## 1. Why Lens is an incrementalization boundary today — precisely

`REQUIREMENTS.md` D10 gives two reasons: opacity and mutable cardinality. Validation sharpens
both into four concrete properties of the current contract:

1. **The ABI is module-pulled streaming.** A lens module exports `memory`, `alloc`,
   `transform` (and optionally `inverse`, `set_param`) and imports exactly one host function,
   `lens.next() -> i32`. The host calls `transform()` once per *output* item it wants; inside
   that call the module pulls zero-to-many *inputs* via `next()`. Items are
   `[type_id i8][len u32 LE][JSON payload]` with type ids: error (−1), nil (0), JSON (1),
   EOS (127) (`engine/module/protocol.go:13-52`, `engine/pipes/fromSource.go:37-145`).
   Consequence: **cardinality (1→0, 1→N, N→1, emit-after-EOS) is entirely under module control
   and invisible to the host.**
2. **Instances are stateful across items and streams.** Linear memory persists across
   `transform()` calls; the engine's own tests demonstrate a counter accumulating across items
   and pipeline stages (`engine/tests/wasm32_pipeline_with_state_test.go`), and the repo
   documents state leakage across pooled reuses (`repository/repository.go:397-402`,
   lens issue #46). `Reset()` is a full re-instantiation in v0.11 (wasmtime
   `runtime.go:209-224`). DefraDB's own fixtures prove both stateful patterns: `std_dev`
   drains the whole input stream in one call and emits a single aggregate row
   (`tests/lenses/rust_wasm32_std_dev/src/lib.rs:26-64`); `prepend` carries a
   `static RwLock<usize>` across calls.
3. **There is no metadata surface at all.** The complete config model is
   `Lens{Lenses []LensModule{Path, Inverse bool, Arguments map[string]any}}`
   (`config/model/lens.go:11-30`); the ABI has no introspection export. Nothing distinguishes
   the per-row `copy` module from the stream-consuming `std_dev` module.
4. **View reads cache lens output; maintenance must therefore produce lens-output deltas.**
   For materialized views, `buildViewCache` runs the plan *including* `lensNode` and caches
   post-transform rows; the lens is never re-run on read (`internal/db/view.go:209-303`,
   `internal/planner/view.go:35-52`). An IVM engine must translate a source-row delta into a
   signed delta of *transformed* rows.

Given (1)+(2), the general lens is a stream-stateful function of the entire input history —
formally not incrementalizable without recomputation. The path forward is therefore not "make
arbitrary lenses incremental" but **carve out a declared, verifiable sub-class that is**, which
is exactly how the rest of the IVM query surface is handled (classifier + support matrix).

## 2. Validated facts that make this tractable

The exploration surfaced several properties that the research docs under-credited:

- **F1 — Determinism is already excellent.** No runtime enables WASI; modules are compiled for
  `wasm32-unknown-unknown`; the only host import is `lens.next`. No clocks, randomness,
  filesystem, or environment (all four runtimes: wasmtime/wazero/wasmer/js). The *only*
  nondeterminism source is retained linear memory + input order.
- **F2 — Single-row invocation is a supported, tested pattern.** The engine's
  `reset_leak_test.go:44-63` runs 2,000 consecutive one-item streams against one instance.
  Feeding one row, collecting 0..k outputs until EOS is mechanically cheap given the per-CID
  instance pool (`repository/repository.go:286-324`, default pool size 5).
- **F3 — Optional capability exports have precedent.** `inverse` is an optional sibling export
  in the same wasm file, selected by export name at instantiation and *probed by the host*
  (missing-export error ⇒ no inverse; `repository.go:199-205`, `engine/engine.go:106-112`).
  A metadata export can use the identical mechanism.
- **F4 — Content addressing already covers all semantics.** The lens store CID hashes the wasm
  bytes *and* `Arguments` *and* `Inverse` flags *and* module order
  (`store/block.go:84-133`; "two identical Lenses will result in the same content ID",
  `store/store.go:31-33`). Views reference transforms by CID (`AddViewOptions.TransformCID`,
  `client/options/store.go:290-296`); binaries live in DefraDB's rootstore and sync over P2P
  by CID (`internal/db/p2p/sync_col_versions.go:180-188`). Classification is therefore a pure,
  cacheable function of the CID.
- **F5 — Parameters are per-instance, not per-item.** `set_param` runs once at instantiation
  (re-applied on Reset) with the JSON-marshaled `Arguments` (`runtimes/wasmtime/runtime.go:115-154`).
  Combined with F4, a (CID)-classified lens has fully pinned semantics.
- **F6 — The SDK owns the streaming driver.** Module authors write
  `try_transform(iter: &mut dyn Iterator<...>) -> Result<StreamOption<T>>` and the
  `lens_sdk::define!` macro generates `alloc`/`transform`/`set_param`/the `next` import glue
  (`lens_sdk-0.8.1/src/lib.rs:353-374, 654-689`). The iterator is handed to author code —
  which is precisely where the opacity comes from, and precisely what a new SDK entry point
  can take away (§4, LR-2).
- **F7 — Inverse is not needed for forward maintenance.** Under REQUIREMENTS.md D1/D4, the old
  input row is available in-transaction; the old *output* rows are `f(old_row)` — computed by
  forward application. Inverses stay a migration concern only.
- **F8 — Both DefraDB evaluation sites share the store.** View transforms
  (`internal/planner/lens.go:56`) and schema migrations (`internal/lens/lens.go:192-217`,
  `internal/lens/fetcher.go`) call the same `store.Transform`/`store.Inverse`; a lens
  classification regime automatically serves both (§7).

## 3. The incrementalizable class: row-local lenses

### 3.1 Definition

A lens pipeline is **row-local (Class RL)** iff it is semantically equivalent to
`T(stream) = concat(f(row) for row in stream)` where `f : row → [0..k rows]` is a
deterministic, stateless-per-row function (parameterized by the instance `Arguments`).
Sub-classes, for tighter contracts and cheaper keying:

- `map` — exactly one output per input (`copy`, `remove`, `set_default`, `increment` fixtures);
- `filter` — zero or one output per input (`filter` fixture);
- `flatmap` — zero..k outputs per input, k bounded and deterministic per row.

Not row-local (Class ST, stream-stateful): `std_dev` (N→1 aggregate), `prepend`
(stream prologue + cross-call state), anything order- or history-dependent. Class ST remains
rejected for incremental opt-in, exactly as today (D10 survives for this class).

Composition: a pipeline of row-local modules is row-local (`flatmap ∘ map ∘ filter` composes;
output ordinals compose as a deterministic flattening of per-stage ordinal paths). One Class ST
module anywhere in the pipeline makes the pipeline Class ST.

### 3.2 The delta rule

For a Class RL pipeline `f` and a source-row delta (REQUIREMENTS.md §5.1):

```
create:  assert  {(o, +1) for o in f(new_row)}
delete:  retract {(o, −1) for o in f(old_row)}
update:  both — retract f(old_row), assert f(new_row)   (consolidate if equal)
```

Output rows are keyed by **(source provenance key, output ordinal)** — stable, derivable
without any reverse-dependency table (the source key is the key prefix), and unaffected by
unrelated rows. Auxiliary state: none beyond the maintained output rows themselves. The delta
cost per changed source row is two pipeline evaluations (old + new), i.e. O(k) `transform()`
calls plus JSON (un)marshaling — independent of view and collection size, satisfying G2.

Lens-emitted special fields carry through as payload: `__deleted: true` maps to row status
Deleted (as `lensNode.toDoc` does today, `internal/planner/lens.go:123-130`); a lens-emitted
`_docID` is payload, **never** the state key (provenance keys are authoritative; module output
cannot be trusted for identity or uniqueness).

### 3.3 Semantics are defined by evaluation discipline — honesty by construction

The pivotal design point: **Class RL semantics are *defined* as per-row evaluation.** The IVM
engine evaluates `f` by feeding exactly one row (then EOS) per logical stream and collecting
outputs until EOS. If backfill (FR-F1) uses the *same* discipline, then maintained state equals
backfill by construction — INV-1 cannot be broken by a mis-declared module, because both sides
use identical semantics. A lying module (declared RL, actually stateful) produces *consistent*
per-row results everywhere; it diverges only from the author's streaming intent and from any
evaluation path still using whole-stream semantics.

That leaves one honesty gap: the non-materialized (`lensNode`) path and migration path stream
whole result sets through one instance. Two complementary mitigations:

1. **Structural honesty (preferred, LR-2):** the SDK generates the streaming driver from a
   per-row function signature — the author's code *never receives the iterator*, so cross-row
   state is unreachable by construction, and the manifest is emitted by the macro rather than
   asserted by the author. For SDK-built modules the declaration cannot lie.
2. **Uniform discipline (DR-6):** for lenses classified RL, all DefraDB evaluation sites
   (maintenance, backfill, `lensNode`, migration fetcher) adopt per-row instance discipline.
   Behavior changes only for modules that lied; honest modules are unaffected. Verification
   mode (paranoid/test builds) may additionally spot-check per-row vs fresh-instance
   equivalence, and the oracle tests (REQUIREMENTS.md T-1) catch drift systemically.

## 4. Requirements on the Lens project (`sourcenetwork/lens`)

- **LR-1 — Manifest export (ABI).** Define a well-known optional export
  (e.g. `lens_meta() -> i32` returning a standard item whose JSON payload is a manifest),
  probed by the host exactly as `inverse` is today (F3). Minimum manifest fields:
  `abi_version`, `class` (`map` | `filter` | `flatmap` | `stream`), optional
  `max_outputs_per_input`, optional declared `reads`/`writes` field sets (enables
  REQUIREMENTS.md FR-B4 no-op elision through the lens), optional `deterministic`
  reassertion. Absent export ⇒ Class ST (today's semantics) — fully backward compatible.
- **LR-2 — SDK per-row entry points.** New macros beside `define!`:
  `define_map!`, `define_filter!`, `define_flatmap!` (or an equivalent typed `define!` variant)
  where the author writes `fn(row, params) -> Option<row> / Vec<row>` and the SDK generates
  (a) the streaming `transform` driver, (b) the `lens_meta` export with the matching class.
  The author never touches the input iterator, making the declaration true by construction
  (§3.3). Existing `define!` keeps producing manifest-less (Class ST) modules.
- **LR-3 — Engine probe + surfaced metadata.** `host-go` probes `lens_meta` at module load
  (Add/Reload), validates the manifest (unknown class ⇒ ST; per-module class recorded), and
  exposes the *pipeline-composed* classification on the store API (e.g.
  `store.Meta(ctx, cid) → PipelineMeta`). Composition rule per §3.1.
- **LR-4 — Single-row evaluation affordance.** A store/engine API optimized for repeated
  one-row invocations against a pooled instance for a given CID (amortizing borrow/reset), e.g.
  `store.TransformRow(ctx, cid, row) → []row` or a resettable session handle. Mechanically this
  is a thin wrapper over what already works (F2); the requirement is that per-row evaluation
  not pay full `Reset()` re-instantiation per row for Class RL modules (contractually stateless
  ⇒ instance reuse without reset is sound; reset remains the ST/defensive path).
- **LR-5 (optional, perf).** Cheaper `Reset()` (e.g. memory-snapshot restore instead of
  re-instantiation) — benefits ST paths and paranoid verification; not required for RL
  correctness. (Relates to lens issues #46/#155/#159.)
- **LR-6 (future, out of scope here) — delta-aware ABI (Class D).** A `transform_delta` style
  contract consuming/emitting weight-tagged items, with host-managed durable state
  (state get/set exports or host KV imports) so stateful transforms could be maintained
  transactionally. Large surface; explicitly deferred — the RL class covers the
  migration-shaped and reshaping transforms views actually use today.

## 5. Requirements on DefraDB

- **DR-1 — Classifier integration.** The IVM classifier (REQUIREMENTS.md component 1) accepts
  a view with a transform iff the pipeline classification (LR-3) for the `TransformCID` is
  Class RL. Otherwise rejection with the existing machine-readable pattern — reason
  `lens_transform` refined to `lens_transform:not_row_local` (and
  `lens_transform:no_manifest` when the export is absent). Classification is cached per CID
  (sound by F4).
- **DR-2 — Maintenance-graph lens stage.** The compiler (component 2) emits a lens stage
  implementing §3.2: per changed source row, evaluate old and new rows via LR-4, emit signed
  output-row deltas keyed `(sourceKey, ordinal)`. Downstream stages and the view-row store
  treat these exactly like any other keyed deltas (support counts unchanged).
- **DR-3 — Keying.** Extend the stable-key strategy (REQUIREMENTS.md FR-D1) with the
  lens-output key form `(source provenance key, output ordinal)`; ordinal assignment is the
  deterministic per-row output order (composed across pipeline stages). Lens-emitted `_docID`
  is payload only (§3.2).
- **DR-4 — Field mapping parity.** The maintenance-side row↔map conversion must match
  `lensNode`'s exactly: input maps built like `DocumentMapping.ToMap` (selected fields only),
  outputs converted with `toDoc` semantics — unknown fields dropped, `__deleted` honored,
  nested maps recursed through child mappings (`internal/planner/lens.go:113-174`). Divergence
  here would break INV-1 against the backfill path. Extract/share the conversion rather than
  reimplement it.
- **DR-5 — Backfill discipline.** `buildViewCache`-based backfill for RL-transformed
  incremental views evaluates the lens per-row (§3.3), not whole-stream, so backfilled and
  maintained rows agree by construction.
- **DR-6 — Uniform evaluation for classified lenses (recommended).** Adopt per-row discipline
  in `lensNode` and the migration fetcher when the lens is Class RL, so virtual reads,
  materialized backfill, and maintenance share one semantics even for dishonest modules.
  Decision point: accept the (theoretical) behavior change for lying modules; honest RL
  modules are unaffected.
- **DR-7 — Instance/pool management under D1.** Maintenance runs inside write transactions;
  lens instances are not thread-safe and pools are per-CID (default 5). The executor must
  bound borrow contention (pool sizing config, per-collection session reuse within a txn) and
  never hold a borrowed instance across transaction boundaries. Add pool-exhaustion and
  borrow-latency metrics to FR-I3.
- **DR-8 — Lifecycle.** Transform CID changes via collection patch re-run classification and
  trigger rebuild (already covered by FR-A5's shape; the patchability is proven by
  `query_source_transform_test.go`). Lens store entries referenced by active incremental views
  must not be evictable (today the store has no delete; if one is added, add a referential
  guard).
- **DR-9 — Migration lenses (ties to OQ-2).** Classification applies to
  `CollectionSource.Transform` migration lenses identically (F8). An incremental view over a
  source whose active version path includes a non-RL migration lens is rejected
  (`lens_transform:migration_not_row_local`); RL migration lenses compose into capture's
  logical-row derivation. This turns OQ-2's "exclude migration-bearing sources" option into a
  precise, per-lens rule instead of a blanket one.
- **DR-10 — Testing.** Fixture matrix: existing `copy`/`remove`/`set_default`/`increment`/
  `filter` rebuilt with LR-2 macros ⇒ must classify RL and pass oracle-equivalence (T-1) under
  all mutation paths; `std_dev`/`prepend` ⇒ must be rejected at opt-in; a deliberately lying
  module (manifest RL, stateful body via raw `define!` + hand-written manifest) ⇒ documents
  the per-row-semantics guarantee (INV-1 holds; results differ from streaming semantics).
  P2P: classification after lens sync by CID must equal local classification.

## 6. Performance model (per changed source row)

| Cost | Today (full refresh) | With RL lens IVM |
|---|---|---|
| Lens invocations | whole view (all rows) per refresh | 2 pipeline evaluations (old+new), ≤ 2·k `transform()` calls |
| Marshaling | every row JSON round-trip per refresh | old+new rows only; inter-stage raw-byte pipe already avoids re-encode (`engine/pipes/fromPipe.go:111-140`) |
| Instance cost | pool borrow per refresh | pool borrow per txn/session (LR-4); no per-row re-instantiation for RL |
| State overhead | none (ordinal cache) | none beyond output rows (key prefix = provenance) |

The wasm boundary cost (~two JSON marshal/unmarshal + calls per delta) is the price of
transform views; it is delta-proportional and consistent with NFR-1's "affected-state lookup"
budget. Benchmarks must cover: single-doc write against an RL-transformed view; fan-out
(flatmap k); pool contention under concurrent writers (DR-7).

## 7. What this deliberately does not solve

- **Class ST transforms** (aggregating/stream-stateful, e.g. `std_dev`) stay excluded from
  incremental opt-in. Their sound incremental form is LR-6 (delta-aware ABI with durable
  host-managed state) — a future lens-project ADR, not a DefraDB workaround. Note the honest
  alternative for aggregation already exists *inside* the query surface: native
  `_count`/`_sum`/`_avg` etc. are incrementally maintained by REQUIREMENTS.md FR-C4, so
  "aggregate via lens" loses most of its motivation once IVM ships.
- **Prologue/constant-row emission** (`prepend`-style) could become a tiny declared class
  later (constant rows keyed by lens CID + ordinal, maintained only on definition change);
  omitted for now to keep the manifest surface minimal.
- **Read/write field-set enforcement.** Manifest `reads`/`writes` (LR-1) are used for pruning
  (FR-B4), not enforced by sandboxing; a wrong declaration degrades pruning, and the paranoid
  mode/oracle tests catch semantic drift. Enforcement (host-side field masking of input maps)
  is a cheap optional hardening: pass the module only its declared `reads` fields.

## 8. Dependency & sequencing reality

DefraDB pins `lens/host-go` (v0.11.0); LR-1..LR-4 are upstream changes released before the
DefraDB side can land (DR-1..DR-10). Interim posture without any lens release: everything in
`REQUIREMENTS.md` stands unchanged (lens views rejected with `lens_transform:no_manifest`).
There is *no* DefraDB-only shortcut worth taking: a config-side "trust me, it's row-local"
assertion was considered and rejected — it would anchor correctness on unverifiable user input,
break the F4 property that classification is a pure function of the CID, and travel poorly
over P2P lens sync. The SDK-generated manifest (LR-2) is the trust anchor.

## 9. Open questions

- **LQ-1.** Manifest transport: probe the wasm export at Add/Reload (favored; single source of
  truth in content-addressed bytes) vs also persisting the parsed manifest in the lens store's
  IPLD blocks (faster Reload, adds a consistency invariant). Lens-project design decision.
- **LQ-2.** DR-6 adoption: unify per-row discipline for RL lenses across `lensNode`/migrations
  (recommended), or maintenance+backfill only. Affects only mis-declared modules; decide with
  the lens team.
- **LQ-3.** `flatmap` ordinal stability across pipeline stages: flatten as base-k path vs
  vector key segments. Pure key-encoding design detail; must be fixed before state layout.
- **LQ-4.** Pool sizing/ownership under concurrent write transactions (DR-7): per-txn session
  vs global pool with borrow queueing; needs a benchmark before choosing.
- **LQ-5.** Whether `inverse` exports of RL lenses should be manifest-classified too, enabling
  incrementally maintained *down*-migration reads (F7 makes this optional; migrations only).

## 10. Proposed amendments to `REQUIREMENTS.md` (if this addendum is accepted)

1. **D10** → "Lens-transformed views may opt in **iff** the transform pipeline is classified
   row-local via the lens manifest contract (see LENS_INCREMENTAL_SUPPORT.md); stream-stateful
   or manifest-less lenses remain rejected."
2. **FR-C9 / Appendix A** → split rejection reason `lens_transform` into
   `lens_transform:no_manifest` / `lens_transform:not_row_local` /
   `lens_transform:migration_not_row_local`; add matrix row: "Row-local lens transform —
   Supported (costed): O(k) wasm calls per changed row; state = output rows keyed
   (srcKey, ordinal)."
3. **§5.3 table** → add the RL lens delta rule row (§3.2 here).
4. **FR-D1** → add the `(source provenance key, output ordinal)` key form.
5. **Non-goal "Incremental maintenance through Lens transforms"** → rescope to Class ST only.
6. **OQ-2** → narrow the migration-lens option per DR-9.

## Appendix — ABI quick reference (validated, host-go v0.11.0)

- Exports: `memory`, `alloc(size)->ptr`, `transform()->ptr`, optional `inverse()->ptr`,
  optional `set_param(ptr)->ptr`; proposed optional `lens_meta()->ptr` (LR-1).
- Import: `lens.next()->ptr` (the only host function; no WASI in any runtime).
- Item wire format: `[type_id i8][len u32 LE][payload]`; type ids: −1 error (payload UTF-8
  message), 0 nil (no len/payload), 1 JSON, 127 EOS (no len/payload; re-observable).
- Streaming: host calls `transform()` per output; module pulls inputs via `next()`; EOS from
  module ends stream. Params: JSON map via `set_param` once per instantiation (and on Reset).
- Pooling: per-CID pipeline pool (default 5) in `repository/`; `Reset()` = full
  re-instantiation in v0.11; instances are not thread-safe.
- DefraDB touch points: `internal/planner/lens.go` (view transform node),
  `internal/lens/lens.go` + `internal/lens/fetcher.go` (migrations, fwd `Transform` / back
  `Inverse`), `internal/db/lens.go` (store access, `AddLens`, `setMigration`),
  `internal/db/view.go:363-381` (`lensCIDExists` validation), lens P2P sync
  `internal/db/p2p/sync_col_versions.go:180-188`.

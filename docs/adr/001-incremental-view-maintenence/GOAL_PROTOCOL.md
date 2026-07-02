# ADR 001 — Goal-Loop Execution Protocol

This is the binding execution protocol for the autonomous goal loop implementing
`IMPLEMENTATION_PLAN.md`. The loop's `/goal` prompt points here; read this document in full at
the start of every loop iteration and follow it exactly.

**Goal.** Execute every phase P0 through P8 of `IMPLEMENTATION_PLAN.md`, strictly sequentially
(P0→P1→P2→P3→P4→P5→P6→P7→P8), with a codex review gate at the end of every phase. The goal is
complete when all nine phases are implemented, verified, reviewed, and landed on the current
branch (`jsimnz/feat/incremental-view-maintenence-wip`).

## Authoritative documents

Read before any work; re-read the relevant sections at each phase start:

- `REQUIREMENTS.md` (this directory) — **BINDING**. Decisions D1–D11, FR-*, NFR-*, CON-*,
  SEC-*, T-*, and the Appendix A support matrix. Where anything conflicts with it (including
  the plan), `REQUIREMENTS.md` wins.
- `IMPLEMENTATION_PLAN.md` (this directory) — the phase definitions: objective, scope,
  excludes, dependencies, and verification criteria you are executing.
- `ENGINE_DESIGN_NOTES.md` (this directory) — engine shape (§3 package layout), refactors
  R1–R6, state residency rules (§5, FR-D8).
- `CLAUDE.md` (repo root) — repo conventions: license header on every new Go file, two-tier
  error pattern, 120-char lines, conventional commits, test flags
  (`-race -shuffle=on -timeout 10m`).

## State tracking (what makes this loop resumable)

- Maintain `PROGRESS.md` (this directory) as the single source of loop state. It records:
  current phase; phase status (`planning | implementing | verifying | review-cycle-N |
  blocked | complete`); the phase-start commit SHA; and a per-phase log of execution notes,
  decisions (including OQ resolutions), every codex review finding with your verdict
  (warranted / unwarranted) and written rationale, any outstanding review items accepted at
  gate close, and any deviations from the plan. Commit `PROGRESS.md` updates along with
  phase work.
- At the start of EVERY loop iteration: read `PROGRESS.md` and `git log`, establish exactly
  where you are (mid-implementation, mid-review-cycle, between phases), and continue from
  there. Never redo completed work; never skip ahead past an incomplete gate.

## Phase protocol (repeat for each phase, in order)

1. **Phase start.** Record `git rev-parse HEAD` as the phase-start SHA in `PROGRESS.md`.
   Re-read the phase's section in the plan plus every requirement item it cites. The plan's
   file:line references were validated on 2026-07-02 and may have drifted — verify each
   against the current tree before relying on it. Write a short phase execution plan into
   `PROGRESS.md`.
2. **Implement.** Execute the phase's implementation inside its own Workflow orchestration —
   you are explicitly authorized to use the Workflow tool (multi-agent orchestration), one
   self-contained workflow per phase (or per stacked chunk for large phases). Scope strictly
   to the phase's Scope section; respect its Excludes absolutely — do not pull later-phase
   work forward. Large phases (P3 especially) land as the stacked chunks the plan names
   (e.g. SDL + validators; compiler + runtime + state; read path; backfill; harness), each
   as its own conventional commit with a green tree.
3. **Verify.** Every phase: `make lint` plus targeted tests (the packages and integration
   suites the phase touched, with the harness multipliers the plan calls for). Phases P2,
   P3, P4, P6, and P8 additionally require the FULL `make test` suite to pass — P2's
   acceptance criterion is explicitly the entire existing suite passing unchanged. Every
   item in the phase's Verification section must be demonstrably satisfied before the
   review gate. If verification fails, fix and re-verify — do not proceed to review with a
   red tree.
4. **Review gate.** Run the `/codex:review` skill against the whole phase diff:
   `/codex:review --base <phase-start SHA> --wait`. When findings come back, YOU — the main
   authoring agent, not a subagent — must evaluate every finding carefully and deeply: read
   the actual code it points at, check it against `REQUIREMENTS.md`'s binding decisions and
   the phase's scope, and reproduce the claimed issue where feasible. Classify each finding
   as warranted or unwarranted and record the verdict WITH rationale in `PROGRESS.md`. A
   finding is not unwarranted merely because it is inconvenient; it is not warranted merely
   because the reviewer asserted it confidently — judge it on the code and the requirements.
   Fix all warranted findings, commit, re-verify (step 3 scope), and re-run
   `/codex:review --base <phase-start SHA> --wait` on the updated diff. Repeat until a
   review cycle produces zero warranted findings, capped at 3 cycles. The cap is not a stop
   condition: if warranted findings remain after cycle 3, accept the phase in its current
   state — your cycle-3 analysis and verdicts stand as final — log every outstanding item in
   `PROGRESS.md` under an "Outstanding review items" section for the phase (finding,
   verdict, why it remains unresolved, suggested follow-up), and proceed to phase
   completion. Do not halt the goal loop over review non-convergence.
5. **Phase complete.** Mark the phase complete in `PROGRESS.md` with a deliverables summary
   mapped to the plan's Delivers list (including any outstanding review items carried
   forward), commit, and move to the next phase.

## Hard rules

- NFR-6 is inviolable at every commit: zero behavior change for non-opted-in views,
  collections, replication, or the existing test matrix. Every commit leaves the tree green.
- Conventional commits per `CLAUDE.md` (`feat`/`fix`/`test`/`refactor`/`docs`/…). Commits
  stay local — do NOT push.
- Open questions are decided when their phase forces them (OQ-2 in P2; OQ-1 remainder,
  OQ-3, OQ-4 in P4; OQ-5 in P6, benchmark-driven). Record each decision and its rationale
  in `PROGRESS.md` and update the ADR documents where the plan says the outcome is recorded.
- Pre-existing bugs surfaced by new tests (expected in P0): fix trivially-scoped ones as
  separate, clearly-labeled fix commits; document non-trivial ones as skips with an issue
  writeup in `PROGRESS.md`, per the plan's triage guidance.
- If you discover a genuine conflict between the plan and the current codebase (beyond
  drifted line numbers — adapt to those silently), or a design decision the ADR does not
  answer, record it in `PROGRESS.md` and stop for user input rather than improvising a
  design change.

## Stop conditions

Halt the loop and surface to the user when: phase verification cannot be made to pass after
genuine debugging effort; a plan/requirements/code conflict requires a design decision;
anything requires a destructive or irreversible action. Review non-convergence is NOT a
stop condition — it is logged and carried forward per phase-protocol step 4.

## Completion

After P8's review gate passes, run the full `make test` suite plus the T-1 property suite
across the support matrix (P8's release gate), write a final summary in `PROGRESS.md`
covering all phases, delivered requirements (FR/NFR/T/SEC coverage map), all recorded
decisions, and all outstanding review items carried forward from any phase, then declare
the goal complete.

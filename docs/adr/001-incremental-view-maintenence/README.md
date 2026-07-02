# ADR: 001 - Incremental View Maintenence

A Incremental View Maintenence engine for DefraDBs query engine, enabling dynamic views that stay up to date in real-time.

Incremental View Maintenance is the problem of keeping a derived result (a materialized view) up to date as its source data changes, without recomputing the view from scratch. When a base table changes by a small delta, the corresponding change to the view should be computable from work proportional to the delta size, not the total data size.

## Documents

- [REQUIREMENTS.md](./REQUIREMENTS.md) — converged requirements & target architecture (authoritative; supersedes the research notes where they conflict — see its Appendix B)
- [IMPLEMENTATION_PLAN.md](./IMPLEMENTATION_PLAN.md) — phased implementation plan: phases P0–P8, dependencies between them, and where each risk/open question is forced (consumes REQUIREMENTS.md as binding input)
- [LENS_INCREMENTAL_SUPPORT.md](./LENS_INCREMENTAL_SUPPORT.md) — addendum: requirements to lift the Lens exclusion (row-local lens class, manifest ABI, changes needed in the lens project vs DefraDB)
- [ENGINE_DESIGN_NOTES.md](./ENGINE_DESIGN_NOTES.md) — addendum: build-vs-buy analysis, relationship to differential dataflow/DBSP (collapse table, refactors R1–R6), engine package shape, state residency (KV vs memory)
- [IVM_RESEARCH_CLAUDE.md](./IVM_RESEARCH_CLAUDE.md) — research notes: theory, delta rules, systems survey, DefraDB mapping
- [IVM_RESEARCH_CODEX.md](./IVM_RESEARCH_CODEX.md) — research notes: landscape + DefraDB architecture investigation
- [IVM_RESEARCH_CODEX_2.md](./IVM_RESEARCH_CODEX_2.md) — research notes: extended systems survey (production IVM implementations) + code-path inventory
- [IVM_RESEARCH_LINKS.md](./IVM_RESEARCH_LINKS.md) — collected source links

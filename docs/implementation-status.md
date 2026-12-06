# Implementation status: per-model reasoning levels

Plan: docs/superpowers/plans/2026-12-06-model-reasoning-levels.md

- [x] Task 1: Reasoning domain unit
- [x] Task 2: Storage (migration 125, both stores)
- [x] Task 3: `/props` probe writes reasoning
- [x] Task 4: Mapping API and MappingForm
- [x] Task 5: Aggregation and model listings
- [x] Task 6: Translate path
- [x] Task 7: Native passthrough
- [x] Task 8: Retire the token switch
- [x] Task 9: Portal chat
- [x] Task 10: gateway-connect reads reasoning
- [ ] Task 11: architecture docs done (ADR-129, 9.2 rewritten); verification, Sonar and cleanup pending (controller)
- [x] Final-review fix wave (final-findings.md): I1 optional default = what runs when nothing is requested (probe stores none, listings omit an empty default, form „Wie Vorlage“, chat label, gateway-connect null default), I2 off to llama.cpp adds top-level `reasoning_effort: "none"`, I3 native always strips effort fields (client enable_thinking false: nothing written; true: level beside it), minors 1-11; docs updated. Report: .superpowers/sdd/2026-12-06-model-reasoning-levels/final-fix-report.md

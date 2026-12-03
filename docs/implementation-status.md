# Implementation status (branch-local)

Plan: docs/superpowers/plans/2026-12-02-gateway-connect.md

- [x] Task 1: Module skeleton and repo wiring
- [x] Task 2: URL rules and domain names (`internal/gwurl`)
- [x] Task 3: Config file (`internal/connectcfg`)
- [x] Task 4: Prompts with masked token input (`internal/prompt`)
- [x] Task 5: Gateway HTTP client (`internal/gatewayapi`)
- [x] Task 6: Transactional private file writes (`internal/fsx`)
- [x] Task 7: Target interface and CLI (`internal/target`, `internal/cli`)
- [x] Task 8: Shared Claude catalog logic (`internal/claudecat`)
- [x] Task 9: Claude Desktop target (`internal/target/claudedesktop`)
- [x] Task 10: Claude Code CLI target — setup and update (`internal/target/claudecode`)
- [x] Task 11: Claude Code CLI on/off (new behaviour)
- [x] Task 12: Codex binary discovery and app-server transport
- [x] Task 13: Codex model catalog
- [x] Task 14: Codex target (setup, on/off, update)
- [x] Task 15: Cross-compile in the agent-builder
- [x] Task 16: Backend download routes
- [x] Task 17: Portal section and macOS hints
- [x] Task 18a: Documentation, user guide, manual end-to-end check against a loopback stub
- [x] Final whole-branch review fix wave (findings 1–13 in
  `.superpowers/sdd/2026-12-02-gateway-connect/final-findings.md`; report
  `final-fix-report.md`)
- [x] SonarQube fix wave: all 51 branch-attributed findings refactored
  (cognitive complexity, duplicated literals, parameter count, String.raw,
  optional chain) without behaviour change; report
  `.superpowers/sdd/2026-12-02-gateway-connect/sonar-fix-report.md`;
  controller re-scan pending
- [ ] Task 18b: Full verification, then removal of docs/superpowers and this file

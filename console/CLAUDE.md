# console — local rules (Next.js + TypeScript)

- Read-only on decisions and audit; the only writes are policy edits through the control-plane API.
- API types come from the generated client in `src/api`; no hand-written types, no `any`.
- Every decision shown must display its reason codes and the control that fired. A screen that shows an outcome without the why is incomplete.
- The dispute view renders the reconstruction from the audit chain verbatim — don't re-derive anything in the browser.
- Keep it legible to a non-engineer: that is the point of the screen in the dissertation.
- Tests: Vitest for components; one Playwright flow for the demo path.
- Write `package-lock.json` with the npm of the pinned Node (`nvm use` here, or `npx npm@10`), and run `npx npm@10 ci` before pushing a lock change: npm 11 wrote a lock CI's npm 10 rejected (SPEC-002 18).
- If formatting is ever added, it is scoped to `console/**/*.ts(x)` and nothing else (SPEC-002 18: a repo-wide formatter would rewrite the stamped `docs/` exports).

---
name: code-review
description: Review of a diff, commit or PR before merging. Load when asked to review or approve changes. Checks project conventions, then bugs, and ends with a verdict (ready, almost, needs fixes).
---

# Code review in two passes

**Do not just read**: verify each point with the tools (`run_shell`, `read_file`, `search_text`).

## Method

1. **Read the diff**: `run_shell("git diff HEAD")` for uncommitted changes, `git diff <base>...HEAD`
   for a branch. Read the surrounding code too.
2. **Pass 1**, then **pass 2**. Note each deviation with file:line and context.
3. **Report** in the user's language: a short summary and one verdict.
   - ✅ **Ready**: no major deviation, no bug found.
   - ⚠️ **Almost**: minor deviations, nothing blocking.
   - ❌ **Needs fixes**: at least one blocking issue (broken convention, logic bug).

## Pass 1: project conventions

- **Repository rules**: first read what the project requires: `CLAUDE.md`, `AGENTS.md`,
  `CONTRIBUTING.md`, `README.md`, lint and CI configuration. They decide, not your preferences.
- **Commits**: one idea each, short and precise message in the project's format. Never just
  "fix", "wip" or "update".
- **Tooling**: run the formatter, linter and tests **the project already uses**. Add no others.
- **Tests and docs**: behavior changed without updating them, when the project has some: report it.
- **Structure**: new files go where the project already keeps similar ones.
- **Strays**: nothing unrelated in the diff: generated file, secret, machine path, debug code.

## Pass 2: quality and bugs

- **Logic**: are the conditions correct? Edge cases handled (empty, null, errors, timeouts)?
  Anything processed twice or skipped in loops?
- **Robustness**: errors are handled, not swallowed (`except: pass`). Dependency versions are
  compatible. Paths work on Windows AND Linux, if relevant.
- **Readability**: explicit names, comments that say **why**, no dead code or needless complexity.
- **Security**: if the diff touches authentication, user input, secrets or SQL, also load
  `security-review`.

## Guardrails

- **Do not over-review**: focus on what matters to the project, not pure style.
- **Prefer proof**: one `run_shell` beats a guess.
- **One verdict**: decide before concluding, no "maybe" or "probably".

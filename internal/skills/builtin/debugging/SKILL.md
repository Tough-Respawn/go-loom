---
name: debugging
description: Debugging method. Load as soon as a bug, failing test or unexpected behavior appears, BEFORE proposing a fix. Reproduce, locate, find the root cause, fix, prove.
---

# Systematic debugging

Random fixes waste time and create new bugs. NEVER fix a symptom: find the **root cause** first,
with the tools, not by guessing.

**Golden rule: no fix until the cause is located.**

## The method, in 6 steps

### 1. Reproduce
Trigger the bug **reliably** before touching the code:
- a failing command → `run_shell` (read the WHOLE error message: file, line, code);
- a web page → `check_page` (console errors), then `check_page` with `steps` (the action that breaks);
- no reliable repro → gather more data, **do not guess**.

No fix without a repro.

### 2. Locate WITH the tools
You have eyes and hands: use them, assume nothing.
- `read_file`: read the file's **actual state** (never from memory or assumption);
- `search_text` / `find_files`: find the definition, the callers, the entry point;
- `run_shell`: run it to **see** the real error, add a temporary log/print if needed;
- `check_page`: **see** the rendered page (console errors, missing elements, hang diagnosis).

Trace the data back to its **source**: where is the bad value born? What produced it?
Fix it at the source, not where it blows up.

### 3. One root cause
State **one** testable hypothesis: "the grid does not show BECAUSE `placeMines` loops forever,
since cells are `null` (falsy) and the condition never places a mine". Not a vague "there is a
rendering issue". If several causes are possible, instrument (logs at boundaries) to decide
before fixing.

### 4. Minimal change
Fix **the cause**, **one thing** at a time. No opportunistic refactoring while debugging: it
blurs the proof.

### 5. Strong proof
Run the repro again and **OBSERVE** success, with runnable proof:
- `check_page` with `steps` and a **real post-condition** (a testable `expect`: the clicked cell
  has class `open`, etc.), not a series of clicks without assertion;
- or the output / exit code of a `run_shell` command.

"It should work" is not proof. Proof without a real assertion does not count.

### 6. Rewrite if the base is rotten
If the starting code piles up related bugs, has no coherent structure, or each fix reveals
another bug: **start over**. A clean rewrite is often safer and faster than patching deeply
broken code. Decide it explicitly instead of stacking patches.

## Guardrails
- A fix that does not work → **back to step 2 (locate)**, never another random patch.
- Change only **one** thing between two proofs, or you will not know what worked.
- Never say "fixed" without having **rerun the repro** and seen the proof pass.
- `check_page` reports that loading did not finish or a script is blocking = probably an infinite
  loop at init: look for a loop (`while`/`for`) with no exit condition, or disable scripts one
  by one to bisect.

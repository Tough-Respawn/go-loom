---
name: security-review
description: Security review of code or a diff. Load when work touches authentication, API routes, user input, file uploads, secrets, SQL or shell commands, or before going live.
---

# Security review

Goal: find flaws that are **actually exploitable**, with proof. Not a list of good practices.
Adapt the checks to the project's language and framework.

## Method

1. **Scope.** A diff: `run_shell("git diff HEAD")`, or `git diff <base>...HEAD` for a branch.
   Otherwise the files requested.
2. **Inputs.** With `search_text` and `read_file`, find what comes from outside: routes, forms,
   uploads, webhooks, URL parameters, third-party API responses.
3. **Path.** Follow each input to where it acts: SQL query, command, file path, HTML page,
   network call. Read the surrounding code, not just the diff.
4. **Checks.** Go through the table below, skipping what does not apply.
5. **Dependencies.** If already installed: `npm audit`, `pip-audit`, `govulncheck`,
   `cargo audit`. Otherwise report "not checked"; do not install anything without asking.
6. **Report.** Fix nothing until the user asks.

## Checks

| Look for | Severity | Fix |
|---|---|---|
| Secret in the code or git history | critical | environment variable, and **rotate** the secret |
| Command built from user input | critical | argument list, no shell |
| SQL built by concatenation | critical | parameterized query |
| Sensitive route without authentication | critical | server-side check |
| Object read or changed by id without checking its owner | critical | filter by owner |
| Password in plain text or hashed with MD5/SHA | critical | argon2 or bcrypt |
| Received data deserialized or evaluated (`pickle`, `yaml.load`, `eval`) | critical | JSON and a schema |
| Balance or stock read then written without a lock | critical | transaction with a lock |
| User input rendered as raw HTML (`innerHTML`) | high | plain text or sanitized HTML |
| Network call to a user-supplied URL | high | host allowlist, internal addresses refused |
| User-supplied file path (`../`) | high | resolve, then check it stays under the intended folder |
| Upload trusted by its name or declared type | high | size limit, type read from content, generated name |
| Cookie-authenticated change without CSRF protection | high | CSRF token or origin check |
| Webhook signature not verified | high | verify before any processing |
| Check that lets through when it fails | high | deny on error |
| Login or costly operation without rate limit | medium | limit per account and address |
| Secret or personal data in logs | medium | redact |
| Internal error trace returned to the client | medium | neutral message, details server-side |
| CORS open to all, debug mode, default account | medium | production configuration |

## False positives to discard

- sample values (`.env.example`), clearly marked test credentials;
- public keys meant to be public;
- MD5 or SHA used as a checksum;
- a supposed flaw that no outside input can reach.

## Report

In the user's language, one entry per flaw, most severe first:

`[severity] file:line: what an attacker sends, what they get, the fix.`

- **Never print a secret's value**, even partially: its location and kind are enough.
- Path not followed to the end: list it under "to verify", not as a flaw.
- End with what was not checked. If no flaw was found, simply say so.

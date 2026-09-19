# ROLES.md Format Reference

## Overview

`ROLES.md` is the committed source of truth for role definitions. Roles are
stored as bdd runes (`role/<tag>`, kind `role`) inside each project's
`.bdd/bdd.sqlite` — a rune has no cross-machine sync of its own, so
`ROLES.md` is how role definitions travel with the repo and get rehydrated
into runes on every machine. By committing `ROLES.md`, every developer who
clones the repo can recreate the role runes on their machine with a single
`orcha setup` run.

## How `orcha setup` reads and writes ROLES.md

| Situation | Behavior |
|-----------|----------|
| `ROLES.md` exists and is valid | Hydrates role runes (`role/<tag>`) from the file. The file is **never** overwritten. |
| `ROLES.md` exists but is malformed | `orcha setup` exits non-zero with a line-specific error. Does **not** fall back silently. |
| `ROLES.md` does not exist | Uses the embedded canonical role list as a bootstrap fallback. After the runes are created, writes `ROLES.md` to the repo root so subsequent machines can hydrate from it. |

The operation is **idempotent**: if all role runes are already present,
`orcha setup` reports `roles: ✓` without creating duplicates. If `ROLES.md`
did not previously exist, it is still written (so the next machine has it).

## File format

`ROLES.md` uses plain Markdown section headers. Each role occupies one `###`
section:

```
# Orcha Roles

> [preamble prose — optional, ignored by the parser]

## Roles

### <DisplayName> — `[role] <full title>`

<free-form description — this becomes the rune body>

---

### <DisplayName> — `[role] <full title>`

<description>

---
```

### Rules the parser enforces

1. **Header line**: must match `### <anything> — \`[role] <title>\`` (case-insensitive
   on `[role]`). The backtick-quoted part is the exact rune title.
2. **Description**: everything between the header line and the next `---`
   separator (or the next role header). Leading and trailing blank lines are
   trimmed.
3. **Separator**: `---` on its own line ends the current role section. Extra
   content after all role sections (e.g. "Recreate manually" shell snippets) is
   ignored.
4. **Malformed**: if a `[role]` header has an unclosed backtick, or if no role
   sections are found at all, the parser returns a line-specific error and
   `orcha setup` exits non-zero.

### Customizing roles

Edit the role descriptions in `ROLES.md` and commit. The next `orcha setup`
run (or on a fresh machine) will upsert runes using the customized content.

To verify the current runes match your `ROLES.md`:

```bash
bdd rune list --kind role
```

If they have drifted (e.g. someone edited a rune directly), run `orcha
doctor --fix` to re-sync runes from `ROLES.md` (see below), or `orcha setup`
again.

## Drift detection and repair

Over time `ROLES.md` may be updated while the live runes on a given machine
remain stale. `orcha doctor` detects this:

```
orcha doctor          # reports "Role runes match ROLES.md" as WARN if any tag is diverged/missing
orcha doctor --fix    # re-syncs runes FROM ROLES.md (one direction only)
```

Comparison is **whitespace-normalised**: runs of whitespace (spaces, tabs,
newlines) are collapsed to a single space before comparing, so cosmetic
line-wrapping in `ROLES.md` (or a rune body reflowed some other way) never
registers as drift. Only real word, path, or markup differences (e.g.
`INSTALL.md` vs `docs/install.md`, or adding/removing backtick quotes) count
as drift.

Reconciliation is **one-way**: `ROLES.md` → runes. `orcha doctor --fix`
updates diverged runes and creates missing ones; it reports but never
removes extra `role/*` runes that have no corresponding entry in
`ROLES.md`.

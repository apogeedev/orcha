This project uses **bdd** for issue tracking. Run `bdd prime` for the command
reference and session-start manifest. Full agent contracts (statuses, labels,
lifecycle diagrams, the daemon's recovery rules) live in
[`docs/WORKFLOW.md`](docs/WORKFLOW.md) — this file is the short version for
implementer/reviewer agents day to day.

## Open-Source Hygiene

This is a public open-source repository. Before adding code, tests,
documentation, fixtures, or examples, replace personal or internal information
with generic values. Never commit credentials, private URLs, local machine
paths, real user data, or other identifying details.

## Per-Task Workflow

For each work card `orcha-AAA`, the daemon has already claimed it and spawned
you in a dedicated worktree before you start.

1. **Worktree.** Work only in the worktree you were spawned in — never share
   it with other agents. Commit there.

2. **Do not claim the card, and do not create or reopen a review card.** The
   daemon owns both: it claimed `orcha-AAA` before kickoff, and it creates the
   linked review card (labeled `review-of:orcha-AAA`) the moment you submit.

3. **Submit for review** once you believe `orcha-AAA` is complete:
   `bdd update orcha-AAA --status awaiting_review`
   This is how you submit completed work. It signals the daemon to free
   your active slot and create/dispatch the review card — skipping it holds
   the slot open and can stall the dispatcher.
   **Exception:** self-test cards (`orcha-selftest` label) follow this same
   step but the daemon treats `awaiting_review` as automatically approved —
   there is no review card and no verdict wait.

4. **Reviewer** works the review card like a PR review:
   - Append feedback with `bdd note <review-id> "..."`.
   - Apply **exactly one** verdict label, then stop — never claim, close, or
     reopen anything yourself:
     - Changes needed: `bdd label add <review-id> review-changes-needed`
     - Approved: `bdd label add <review-id> review-approved`
   - The daemon reads the verdict, closes the review card, and either resumes
     the implementation in its stored worktree (changes needed) or merges and
     closes it (approved). Never review a review card.

5. Rounds repeat until approved. The round count is derived from the review
   card's audit history, not a label — there is no `review-round-N` label to
   set. At **10 rounds** (the default cap, overridable per card with an
   `override-max-rounds:<N>` label — see `docs/WORKFLOW.md`), the daemon
   escalates with `bdd human`; agents don't need to count rounds themselves.

6. The daemon merges directly to `main` after `review-approved`. **No GitHub
   PRs in orcha.** Neither the implementer nor the reviewer ever runs `git
   merge`, `git push`, or `bdd close` — the daemon owns all of that.

## Session Close

Commit your work in the worktree before ending the session. You do not push
or merge — the daemon fast-forwards your branch into local `main` after
approval. Leave notes on the card (`bdd note`) for anything a reviewer or a
resumed session should know.

## Hard Rules

- **Never claim a card, close a card, or create/reopen a review card** — the
  daemon is the only actor that does those things (see `docs/WORKFLOW.md`
  §10). Agents interact with bdd through the CLI only, never the Go API.
- **Verdict labels are the only labels a reviewer sets**: `review-approved`
  or `review-changes-needed`, exactly one per round. There is no
  `merge-ready`, `merge-completed`, or `awaiting-review` mirror label in 2.0 —
  don't set any of those; they don't exist.
- **`human`** — implementers may park as a last resort when completion requires
  a human decision outside their authority. Check the card, notes, runes, docs
  and code and try to resolve the blocker within scope. For ordinary choices,
  choose a sensible option, record it with `bdd note`, and continue.
  Uncertainty, failing tests, preferences and confirmation requests alone do
  not justify parking.
- To park, commit work in progress and run
  `bdd human <id> "<question, what was tried, options, recommendation>"` as
  the last note. End the turn without submitting. The daemon keeps the window,
  session, worktree and claim. A parked worker uses no concurrency slot once
  bootstrap has settled.
- To resume, the human can answer in the window, and the implementer runs
  `bdd update <id> --remove-label human` before continuing. The human can also
  run `bdd note <id> "<decision>"` and then
  `bdd update <id> --remove-label human`. Implementers remove the label only
  after receiving an answer and read the card notes when resuming.
- Use non-interactive flags on every command; `bdd` never prompts.
- **Never run mutating git commands in parallel** (`add`, `commit`, `pull
  --rebase`, `merge`, `push`). Serialize them.
- If `.git/index.lock` appears, assume a live or crashed git writer. Confirm
  it is stale before removing.
- Use `bdd` for all task tracking and `bdd memory` for cross-session notes —
  never TodoWrite/MEMORY.md.
- Your identity is recorded via `BDD_ACTOR` (or `--actor`); set it rather than
  relying on git config defaults if it isn't already exported in your window.

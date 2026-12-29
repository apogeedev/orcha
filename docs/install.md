# Installing orcha on a new machine

This guide assumes **macOS with Homebrew** (Apple Silicon paths shown — Intel
Mac users substitute `/usr/local` for `/opt/homebrew` throughout). The end
goal: `orcha daemon --once` exits 0 in your orcha checkout, proving the
binary, its `bdd` card workspace, and its agent runtimes are all wired up.

`bdd` is a single embedded SQLite file with no server to run — there is no
Dolt, no socket, and no remote database to clone. Everything below is local
to your checkout.

---

## Prerequisites

- **macOS with Homebrew**
- **Go 1.22+**: `brew install go`
- **tmux**: `brew install tmux`
- **Claude Code CLI** (`claude`) on PATH — required to run agents:
  https://claude.com/claude-code. `codex` and `opencode` (2.0.0 or
  later) are optional alternative runtimes.
- **`bdd`**, the card-tracker CLI agents shell out to. Install it:
  ```bash
  go install github.com/apogeedev/bdd/cmd/bdd@latest
  ```
  or build from a clone:
  ```bash
  git clone https://github.com/apogeedev/bdd
  cd bdd
  ./tools/build.sh   # writes bin/bdd
  ```
  Make sure the install location (`$(go env GOPATH)/bin`, typically
  `~/go/bin`, or wherever you copied `bin/bdd`) is on your `PATH`. Verify:
  ```bash
  which bdd
  bdd --version
  ```

---

## Step 1 — Clone the orcha repo

```bash
git clone git@github.com:apogeedev/orcha.git ~/code/orcha   # checkout location is up to you
cd ~/code/orcha
```

There is no separate issue-history database to clone — `orcha init` (Step 3)
creates a fresh `.bdd/bdd.sqlite` workspace for the project directly.

---

## Step 2 — Build and smoke-check orcha

### Building

Use `tools/build.sh` to produce a release binary with the commit SHA embedded:

```bash
tools/build.sh            # builds bin/orcha and prints the version line
```

The script refuses to build if `git status --porcelain` reports any dirty files
(staged, unstaged, or untracked). Commit or stash your changes first.

To install the binary to `~/.local/bin` so `orcha` is on your PATH:

```bash
tools/build.sh --install
```

`--install` fails fast (no copy) if `~/.local/bin` is not already on your
`PATH`. Add it to your shell rc if needed:

```bash
export PATH="$HOME/.local/bin:$PATH"
```

After install, verify with:

```bash
which orcha         # should print ~/.local/bin/orcha
orcha version       # orcha 0.1.0 (commit <sha>)
```

`make build` also works but leaves `commit` as `unknown`; use it for quick
dev/iteration cycles only.

```bash
./bin/orcha version
```

For LLM configuration details see [`docs/config.md`](config.md). For the full
end-to-end test (daemon dispatching a real card to claude in a tmux window),
see `tests/smoke.sh`.

> **Note**: the daemon smoke-check (`orcha daemon --once`) requires a config
> file. Run it in Step 4 **after** `orcha init && orcha setup` create
> `.orcha/config.yaml` and the `.bdd/bdd.sqlite` workspace.

---

## Step 3 — Initialize and configure orcha

With the binary on your PATH, run the two-command bootstrap sequence from your
orcha checkout directory:

```bash
orcha init --name orcha    # creates .orcha/config.yaml, .bdd/bdd.sqlite, and wires the Claude Code hook
orcha setup                # interactive wizard: roles → conventions → model → binary
```

`orcha init` creates a fresh `.bdd/bdd.sqlite` workspace at the project root
if one doesn't already exist (safe to re-run — it leaves an existing
workspace untouched) and prints the workspace's derived ID prefix.

`orcha setup` walks four stages in order, skipping any already complete:

1. **Roles** — detects existing role runes (`role/<tag>`); if any are
   missing, offers to create them (Director, Programmer, IT, QA) from the
   canonical text in `ROLES.md`.
2. **Conventions** — checks whether the `conventions/main` bdd rune exists; if not,
   offers to create usable default team conventions that you can customize later.
3. **Model** — checks whether the configured LLM model file exists on disk; if not,
   offers to download it (~6.7 GB main + ~0.25 GB MTP drafter). MTP speculative
   decoding requires a recent llama.cpp build (PR #22673 or later).
4. **binary** — checks whether `llama-server` is on PATH; if absent, prints
   `brew install llama.cpp` and continues.

Each stage prints `✓` or `✗`; a final summary lists anything still needed. The wizard
is idempotent — safe to re-run. Pass `--yes` to accept all prompts non-interactively
(model download still requires `--pull-model` to avoid surprise ~7 GB transfers).

When the wizard exits cleanly, verify:

```bash
orcha doctor          # should report no errors
orcha daemon --once   # one-pass dispatch; exits 0 with no agents spawned if setup is correct
```

✅ **Success criterion**: `orcha daemon --once` exits 0. You are ready to run agents.

> **Upgrading or reinstalling the `orcha` binary?** `orcha init` writes the
> PreToolUse hook into `.claude/settings.json` as an absolute path to the
> `orcha` binary that was running at the time. Moving the binary (e.g.
> switching install locations) or replacing it at a new path stales that
> absolute path, and a director session will refuse to start until it's
> repaired. Re-run `orcha init` (safe on an already-initialized project — it
> leaves `.orcha/config.yaml` alone but repairs the hook) or `orcha doctor
> --fix` after any reinstall.

---

## Troubleshooting

See [`docs/troubleshooting.md`](troubleshooting.md).

---

## Manual fallback

Use this section only when `orcha setup` is unavailable — for example, when scripting
a non-interactive install, bootstrapping the wizard itself, or debugging a setup failure.

Role definitions live as runes (`role/<tag>`) inside each project's own
`.bdd/bdd.sqlite`, so they do not sync across laptops on their own.
`orcha setup` recreates them automatically on each machine from `ROLES.md`.
If you need to do it by hand, the canonical `bdd rune set` commands are in
[`ROLES.md` — "Recreate roles on a fresh laptop"](../ROLES.md#recreate-roles-on-a-fresh-laptop).

After running those commands manually, create the `conventions/main` rune with
`bdd rune set conventions/main --kind conventions --title "..." --body "..."`,
then run `orcha doctor` to verify.

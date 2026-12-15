# orcha Troubleshooting

## Setup issues

| Symptom | Likely cause / fix |
|---|---|
| `bdd status` → "no such file or directory" for `.bdd/bdd.sqlite` | The workspace hasn't been created yet. Run `orcha init` from the project root, or check `workspace.path` in `.orcha/config.yaml` if the workspace lives somewhere else (see `docs/config.md`). |
| `orcha daemon` fails to load config with a `dolt.connection` or `bd.path` error | Those keys are 1.x leftovers and are rejected at load time. Remove them and set `workspace.path` instead if your `.bdd` workspace isn't at the project root — most projects need no `workspace` block at all. |
| `which bdd` prints nothing | `bdd` isn't installed or isn't on `PATH`. `go install github.com/apogeedev/bdd/cmd/bdd@latest`, or build from a clone with `tools/build.sh`, and make sure the install directory is on `PATH`. |
| `which orcha` prints nothing, or a stale path outside `~/.local/bin` | `~/.local/bin` isn't on `PATH` (`tools/build.sh --install` refuses to copy until it is), or an old `orcha` binary earlier on `PATH` is shadowing the new install — check with `which -a orcha` and remove the stale copy. |
| Intel Mac | Replace every `/opt/homebrew` with `/usr/local`. Everything else is identical. |

## Daemon runtime issues

### LLM endpoint unreachable

`orcha daemon` logs `localllm=unreachable` at startup and `daemon: start llama-server: ...`
if the managed server failed to start. Check:

```bash
cat .orcha/llama-server.log    # llama-server stdout/stderr
orcha doctor                   # checks prerequisites
```

Ensure the model file exists (`orcha model pull`) and `llama-server` is on PATH
(`brew install llama.cpp`). If you manage an external server yourself, set
`llm.manage-server: false` in `.orcha/config.yaml` and verify the server is reachable
at `llm.base-url`.

### tmux session conflict

`orcha daemon` calls `tmux new-session -s <project.name>`. If a session with that name
already exists, the daemon attaches to it rather than creating a new one. If the
existing session is in a broken state, kill it first:

```bash
tmux kill-session -t <project-name>
orcha daemon
```

### `llama-server` binary missing

The daemon logs `daemon: start llama-server: exec: "llama-server": executable file not
found in $PATH` and exits non-zero. Install via Homebrew:

```bash
brew install llama.cpp
```

Then verify:

```bash
which llama-server
orcha doctor
```

### Card stuck — dispatcher not progressing

If `bdd ready`, `bdd list --status in_progress`, or `bdd list --status
awaiting_review` show a card that hasn't moved, use the `debug-daemon` skill
(`.claude/skills/debug-daemon/SKILL.md`) or read `docs/WORKFLOW.md` §8
("Failure recovery") for the full recovery table the daemon itself follows —
every stuck shape it lists is derived purely from the card's status, labels,
`worktree` field, and the matching tmux window, with no separate assignment
file to go stale.

### AskUserQuestion shows as "Tool permission", doesn't appear, or director refuses to start

Claude Code only reports a pending `AskUserQuestion` to the dashboard via the
project's `PreToolUse` hook — it does not flush the tool call to the session
JSONL until the question is answered. If that hook is missing or points at an
orcha executable path that no longer exists (e.g. after moving or
reinstalling the binary — see `docs/install.md`), the dashboard has no way to
know a question is pending and may show a generic "Tool permission" prompt
instead, or nothing at all. To prevent starting a session in that broken
state, `orcha` refuses to spawn a new director session while the hook is in
this condition.

Check:

```bash
orcha doctor
```

Look for a `WARN` on the `PreToolUse hooks (AskUserQuestion, ExitPlanMode,
Write)` check, and check the `AskUserQuestion` entry under
`.claude/settings.json`'s `hooks.PreToolUse`.

Recovery:

```bash
orcha doctor --fix     # or: orcha init (safe to re-run; repairs the hook in place)
```

Then start a new director session.

Claude card workers do not depend on that file: the daemon passes the
`AskUserQuestion` hook to each one with `claude --settings` when it spawns the
window. A worker window opened before the daemon had this behavior shows no
question form on its agent page; answer it in tmux, or recycle the window.

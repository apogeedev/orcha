# orcha Configuration Reference

## Overview

orcha configuration lives at `.orcha/config.yaml` in your repository root. The `agents` block defines which CLI agents the dispatcher can launch, what model and permissions they use, who reviews their work, and what environment variables they receive.

## Full Example

```yaml
default_agent: codex            # optional. default: "claude"
fallback_threshold: 90          # optional. 0-100 or "90%". default: 90
agents:
  - name: claude                # built-in default (overridable)
    model: sonnet
    effort: medium
    permission_mode: yolo         # auto | yolo
    reviewer: codex
    fallback: codex-test        # optional. no default
    envs:
      ANTHROPIC_API_KEY: XXX
      DISABLE_AUTO_COMPACT: "1"
  - name: codex                 # built-in default (overridable)
    model: gpt-6.2-sol
    effort: high
    permission_mode: yolo       # auto | yolo
    reviewer: claude
  - name: codex-test            # user-defined fallback target
    reviewer: claude
  - name: opencode              # opencode-family; no built-in default — must be declared
    model: llamacoder/qwen3-coder-next
    permission_mode: yolo
    reviewer: claude
  - name: claude-pro            # user-defined; must start with "claude", "codex", or "opencode"
    model: opus
    reviewer: claude-pro        # self-review allowed
```

## Root Keys

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `default_agent` | string | `claude` | Name of the default agent. Must be a defined agent. |
| `fallback_threshold` | int or percent string | `90` | Usage percentage at or above which an agent with a `fallback` is replaced by it. Accepts `0`-`100` as a bare integer (`90`) or percent string (`"90%"`); anything else, including an empty or `null` value, is a config error. Bare integers follow YAML notation, so a leading zero means octal (`0100` is 64). `0` means always fall back when a fallback exists. `fallback-threshold` is also accepted. See [Fallback agents](#fallback-agents). |

## Field Reference

| Field | Type | Allowed Values | Default | Validation |
|-------|------|----------------|---------|------------|
| `name` | string | `^(claude\|codex\|opencode)[a-z0-9-]*$` | — | Required. Must match family regex (see below). |
| `model` | string | Family-specific model name | `sonnet` (claude) / `gpt-6.2-sol` (codex) / required (opencode) | Must be valid for the selected runtime/provider. |
| `effort` | string | Family-specific effort or variant value | `medium` (claude) / `high` (codex) / unset (opencode) | Passed to the CLI as the effort/thinking level or opencode variant. |
| `permission_mode` | string | claude-family: `auto`, `yolo`; codex-family: `auto`, `yolo`; opencode-family: `yolo` | `yolo` (claude) / `yolo` (codex/opencode) | Must match the agent's family (see below). Cross-family value is a config error. |
| `reviewer` | string | Any defined agent name (built-in or user-listed) | `codex` (claude) / `claude` (codex) | Must reference an existing agent name. Cycles and self-review are allowed. |
| `fallback` | string | Any defined agent name (built-in or user-listed) | none (not inherited) | Must reference an existing agent name. Cycles, including self-reference, are rejected. See [Fallback agents](#fallback-agents). |
| `envs` | map[string]string | Any key-value pairs | `{}` | String values only. Passed to the spawned tmux window. |

## Built-in Defaults

Four built-in default agents exist implicitly even if the `agents:` list is empty or omits them:

**claude**
- `model: sonnet`
- `effort: medium`
- `permission_mode: yolo`
- `reviewer: codex`

**codex**
- `model: gpt-6.2-sol`
- `effort: high`
- `permission_mode: yolo`
- `reviewer: claude`

**claude-director** (the built-in agent used for director sessions)
- `model: opus`
- `effort: medium`
- `permission_mode: yolo`
- `reviewer: codex`

`claude-director` uses opus (not sonnet) because director sessions involve open-ended planning and card creation where stronger reasoning improves output quality. It is a separate built-in from `claude`; overriding `claude` in `agents:` does not affect `claude-director` defaults.

**codex-director** (the codex analogue of `claude-director`, used for codex-family director sessions)
- `model: gpt-6.2-sol`
- `effort: medium`
- `permission_mode: yolo`
- `reviewer: claude`

`codex-director` uses gpt-6.2-sol, the current codex model choice, for the same reason `claude-director` uses opus over sonnet: open-ended director planning benefits from the stronger model. It is a separate built-in from `codex`; overriding `codex` in `agents:` does not affect `codex-director` defaults.

### Plan-mode permission override

When a director session is launched with `plan_mode=true`, orcha **overrides** the agent's `permission_mode` for the duration of plan mode, always launching Claude with `--permission-mode plan` regardless of the agent's configured steady-state mode. This applies to the built-in `claude-director` (`yolo`) and to any user-defined claude-family agent.

After the user approves the plan and orcha records a `plan_approval` event, the session transitions to the agent's steady-state mode: for `yolo` agents this means the bypass-restore poller starts and the TUI moves into `bypass permissions on`. For `auto` agents the TUI stays in its default mode — no bypass-restore poller is started.

See `docs/WORKFLOW.md` §17 ("Plan Mode Approval Invariant") for the full approval protocol and audit event schema.

If you list an agent in `agents:`, you override only that agent; the other built-in defaults retain their settings. For example, listing only a `claude` entry leaves `codex`, `claude-director`, and `codex-director` with their built-in defaults.

**opencode**

There is no built-in default for `opencode`. Every opencode-family agent must be explicitly declared in `agents:` with at least:

- `model`
- `reviewer`

opencode-family agents are **worker-only in this release**: they are excluded from `GET /api/director/configs` and rejected with a 4xx error if named directly in a Director session-create request. Director sessions support only claude-family and codex-family agents.

## Agent Family Rule

Every agent name must match the regex:

```
^(claude|codex|opencode)[a-z0-9-]*$
```

- Lowercase letters, digits, and hyphens only.
- Must begin with the literal string `claude`, `codex`, or `opencode`.
- Examples: `claude`, `claude-pro`, `codex`, `codex-fast`, `opencode`, `opencode-fast` — all valid.
- `Claude`, `gpt-4`, `my-agent` — all invalid.

**Why this matters:** The prefix tells orcha which CLI binary to launch (`claude`, `codex`, or `opencode`) and which rate-limit detection and ready-detection logic to apply. orcha cannot infer the runtime from any other signal.

## Family Inheritance

A user-defined agent in the `claude` family (name starts with `claude`) inherits the same field defaults as the built-in `claude` agent for any fields you omit. Likewise for the `codex` family. You only need to specify fields that differ from the built-in default.

Example — `claude-pro` with opus model, everything else inherited from built-in claude:

```yaml
agents:
  - name: claude-pro
    model: opus
    # permission_mode: yolo              (inherited)
    # effort: medium                     (inherited)
    # reviewer: codex                    (inherited)
```

## opencode-family Requirements

opencode-family agents have no built-in default. Each one must be declared in `agents:`.

- `model` is required, for example `llamacoder/qwen3-coder-next` or `anthropic/claude-sonnet-4`. orcha refuses to start if it is missing.
- `reviewer` is required. orcha refuses to start if it is missing.
- `permission_mode` accepts only `yolo`, which maps to OpenCode's `--auto` permission flag.
- `effort` is optional. Orcha sends it as the kickoff request's `variant` field. Use a value supported by the selected OpenCode provider and model.

Workers use OpenCode's persistent TUI, verified with OpenCode 1.19.6. For a new
worker, orcha briefly runs `opencode serve` to create a session titled with an
opaque correlation ID. It then opens that session in tmux with
`opencode --session <id> --auto --model <provider/model>`. Continuations open
the existing session directly and keep its title.

Orcha waits for the TUI's auto-mode composer, submits the kickoff text verbatim
through OpenCode's local API, and verifies the user turn in the OpenCode
database. The composer stays available for follow-up messages.

This launch requires tmux pane capture and available TCP ports on
`127.0.0.1`. Orcha binds the bootstrap and TUI API servers to loopback with
mDNS disabled and sets `OPENCODE_SERVER_USERNAME` and
`OPENCODE_SERVER_PASSWORD` for those processes using a generated password.
Set `dispatch.ready-timeout` to give the worker and dispatcher the same
readiness budget. Without that setting, OpenCode workers get 30 seconds and
other workers get 5 seconds.

### OpenCode doctor diagnostics

When at least one opencode-family agent is configured, `orcha doctor` runs the
OpenCode CLI with that agent's `envs` applied. It verifies `opencode --version`,
the TUI flags shown by `opencode --help`, `opencode db path`, and the
configured model in `opencode models`; it never refreshes models or changes
provider settings. `orcha doctor --fix` also makes no OpenCode changes.

- If OpenCode is missing, install it with `npm install -g opencode-ai` and run
  `opencode --version`.
- If the TUI flags are missing, upgrade OpenCode, then run `opencode --help`.
- If the database does not exist, run `opencode` once; if it is inaccessible,
  correct its ownership or permissions and confirm with `opencode db path`.
- If a configured model is absent, run `opencode models` and either configure
  the provider/model there or update `agents[].model` to an advertised entry.
- If authentication cannot be confirmed, run `opencode auth list` and use the
  provider's OpenCode login/configuration flow (or supply its credential via
  that agent's `envs`).

## Workspace location

orcha reads and writes cards through the `bdd` Go library directly — there is
no server process, no socket, and no separate metadata file to configure. By
default the daemon opens the `.bdd/bdd.sqlite` workspace at the project root
(the directory containing `.orcha/`). If your `.bdd` workspace lives
somewhere else, point at it explicitly:

```yaml
workspace:
  path: /path/to/workspace   # directory containing .bdd/bdd.sqlite
```

The legacy `dolt.connection` and `bd.path` keys are rejected at load time
with an error naming their replacement (`workspace.path`) — there is no dolt
server, unix socket, or TCP address to reconcile between two config files
anymore.

## Role definitions (ROLES.md)

`ROLES.md` at the repository root is the canonical source of truth for role
specs. `orcha setup` reads this file and hydrates role runes (`role/<tag>`,
kind `role`) from it on each machine. A rune has no cross-machine sync of its
own, so committing `ROLES.md` is how role definitions travel with the repo.

### ROLES.md format

The parser recognises role sections introduced by a `### <Name> — \`<title>\`` header, where `<title>` must start with `[role]` inside backticks:

```
### Director — `[role] Director — orcha — human interface, task dispatcher`

Freeform markdown description of the role, its scope, and its workflow.

---
```

- The section ends at the next `---` separator (or end of file).
- The description is everything between the header and the separator, trimmed of leading/trailing whitespace.
- Additional `###` sections before the first role header (preamble, "How orcha discovers roles", etc.) are ignored by the parser.
- No additional structure is required inside the description — plain markdown prose is sufficient.

### Drift detection and repair

Over time `ROLES.md` may be updated while the live runes on a given machine remain stale. `orcha doctor` detects this:

```
orcha doctor          # reports a WARN if any role tag is diverged/missing vs ROLES.md
orcha doctor --fix    # re-syncs runes FROM ROLES.md (one direction only)
```

Comparison is **whitespace-normalised**: runs of whitespace (spaces, tabs, newlines) are collapsed to a single space before comparing, so cosmetic line-wrapping in `ROLES.md` never registers as drift. Only real word, path, or markup differences (e.g. `INSTALL.md` vs `docs/install.md`, or adding/removing backtick quotes) count as drift.

Reconciliation is **one-way**: `ROLES.md` → runes. `orcha doctor --fix` updates diverged runes and creates missing ones; it reports but never deletes extra `role/*` runes that have no corresponding entry in `ROLES.md`.

## `role:` / `runtime:` labels

Card titles are plain prose — orcha 2.0 parses nothing from a title or
description. Role and runtime selection read only two labels:

- `role:<name>` selects which role's agent implements the card.
- `runtime:<name>` selects which configured agent runtime dispatches it.

Both are matched case-insensitively against known values. If `runtime:<name>`
doesn't match any configured agent name, the card is **skipped** by the
classifier/dispatcher — same behavior as an unknown runtime today.

The Director sets both labels at creation time
(`bdd create ... --label role:programmer --label runtime:claude`). For cards
missing either label, the local-LLM classifier picks a value and the daemon
persists it as the label, so every dispatched card ends up explicitly
labeled — classification happens at most once per card.

The `reviewer` field on the implementing agent determines which runtime the
review card is labeled with: when the daemon creates a review card, it sets
`runtime:<reviewer-name>` from the implementer's agent config, not from
anything the implementer writes.

## `permission_mode` Values

**claude-family agents:**
| Value | CLI flag |
|-------|----------|
| `auto` | `--permission-mode acceptEdits` |
| `yolo` | `--dangerously-skip-permissions` |

**codex-family agents:**
| Value | CLI flags |
|-------|-----------|
| `auto` | `--sandbox workspace-write --ask-for-approval on-request` |
| `yolo` | `--dangerously-bypass-approvals-and-sandbox` |

**opencode-family agents:**
| Value | CLI flag |
|-------|----------|
| `yolo` | `--auto` |

Using a permission mode on the wrong agent family is a **config error** — orcha will refuse to start.

## `envs` Block

The `envs` field is a YAML map of string keys to string values. These variables are injected into the tmux window spawned for that agent, before the CLI command runs.

```yaml
agents:
  - name: claude
    envs:
      ANTHROPIC_API_KEY: sk-ant-...
      DISABLE_AUTO_COMPACT: "1"
      MY_FEATURE_FLAG: "true"
```

All values must be strings. Numbers or booleans must be quoted.

## `reviewer` Field

The `reviewer` field names the agent that will review this agent's completed work. It must reference a defined agent name — either a built-in or a user-defined entry in `agents:`.

- **Cycles are allowed**: agent A reviews agent B, agent B reviews agent A (the default).
- **Self-review is allowed**: an agent can review its own work (e.g., `reviewer: claude-pro` on the `claude-pro` agent).

## Fallback agents

When the account behind an agent is close to its usage limit, newly launched
workers can start on another agent instead. Set `fallback` on the agent and,
optionally, `fallback_threshold` at the root.

- **Alias semantics.** While an agent's usage is at or above the threshold, it
  acts as an alias of its fallback for **newly launched workers only**. Running
  sessions are untouched.
- **Usage.** An agent's usage is the higher of its 5-hour and 7-day window
  percentages. opencode usage is not tracked, and unknown usage (including a
  failed fetch) never triggers a fallback, even with a threshold of 0.
- **Rate limits.** An agent in a reactive rate-limit backoff counts as over the
  threshold.
- **Chains.** If the fallback is also at or above the threshold and has its own
  `fallback`, the chain is followed. It stops at the first agent that is below
  the threshold or has no `fallback`.
- **Continuations.** Resumed or adopted work keeps the agent it was launched
  with, unless the card's runtime was changed from the dashboard since; see
  [`WORKFLOW.md`](WORKFLOW.md) §11.
- **Recovery.** Once an agent's usage drops below the threshold, new workers use
  the regular agent again.
- **No default.** No agent has a fallback unless you set one, built-ins
  included, and `fallback` is not inherited. For an agent without `fallback`,
  the threshold does nothing.
- **Validation.** `fallback` must name a defined agent; built-ins count even if
  not listed. Cycles (`claude -> claude`, `a -> b -> a`) are rejected at
  startup. Falling back across families, or to an opencode agent, is allowed.
- **Directors.** Director sessions never fall back.

Example: `claude` falls back to `codex-test` at 90% usage.

```yaml
fallback_threshold: 90
agents:
  - name: claude
    fallback: codex-test
  - name: codex-test
    model: gpt-6.2-sol
    reviewer: claude
```

With `claude` at 40% (5h) and 92% (7d), its usage is 92%, so a new
`runtime:claude` worker starts as `codex-test`. `codex-test` has no `fallback`,
so the chain ends there even if it is also near its limit. When `claude` drops
below 90%, new workers start as `claude` again.

## Worked Example

`claude-pro` using opus and reviewing itself, alongside default codex:

```yaml
default_agent: claude-pro
agents:
  - name: claude-pro
    model: opus
    effort: high
    permission_mode: yolo
    reviewer: claude-pro            # self-review
    envs:
      ANTHROPIC_API_KEY: sk-ant-...
      DISABLE_AUTO_COMPACT: "1"
  # codex uses all built-in defaults — no entry needed,
  # but listed here for clarity:
  - name: codex
    model: gpt-6.2-sol
    effort: high
    permission_mode: yolo
    reviewer: claude-pro            # reviewed by claude-pro instead of default claude
```

In this setup, any card labeled `runtime:claude-pro` dispatches to the opus-powered claude agent, and its completed work is reviewed by itself. Any card labeled `runtime:codex` dispatches to the default codex agent, and its completed work is reviewed by `claude-pro`.

`opencode` using a local/provider-backed model and reviewed by claude:

```yaml
default_agent: opencode
agents:
  - name: opencode
    model: llamacoder/qwen3-coder-next
    effort: high
    permission_mode: yolo
    reviewer: claude
```

In this setup, any card labeled `runtime:opencode` dispatches to the explicitly declared opencode agent, and its completed work is reviewed by `claude`.

## Dashboard Email Stamping (`ask_user_email`)

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `ask_user_email` | bool | `false` | When `true`, the dashboard prompts for the user's email on first load and stamps it as the `owner` (`GIT_AUTHOR_EMAIL`) and actor (`BDD_ACTOR`) of every bdd card created in director sessions. |

When enabled and no email has been saved yet, the dashboard shows a **blocking modal** requiring a valid email address before any other action. Once entered, the address is persisted in browser `localStorage` under the key `orcha.userEmail` and the modal never re-appears. To reset (e.g. to change the address), clear `localStorage` manually.

The email is set as per-window environment variables on the tmux window that hosts the director session (`GIT_AUTHOR_EMAIL` and `BDD_ACTOR`). All `bdd create` calls made inside that window inherit these values automatically, since `BDD_ACTOR` is bdd's actor-resolution precedence.

When `ask_user_email` is absent or `false`, the dashboard behavior is unchanged and card ownership defaults to the daemon host's git identity.

**Note:** This key controls dashboard behavior and is intended for project configurations used with a shared orcha daemon. Do not set it in `orcha`'s own `.orcha/config.yaml`.

## Local LLM Configuration (`llm` block)

The `llm` block configures the local llama-server that orcha manages. Key fields:

| Field | Default | Description |
|-------|---------|-------------|
| `model` | `gemma-4-12b-qat` | Model alias sent to the OpenAI-compatible API |
| `hf-repo` | `unsloth/gemma-4-12B-it-qat-GGUF` | Hugging Face repo for `orcha model pull` |
| `model-file` | `gemma-4-12B-it-qat-UD-Q4_K_XL.gguf` | Main GGUF filename (~6.7 GB) |
| `draft-model-file` | `mtp-gemma-4-12B-it.gguf` | MTP drafter GGUF filename (~0.25 GB) |
| `ctx-size` | `131072` | Context window in tokens |
| `min-ram-gb` | `10` | Minimum RAM warning threshold |
| `manage-server` | `true` | Whether orcha starts/stops llama-server |
| `models-dir` | `~/local-llm/models` | Local directory where GGUFs are stored |
| `server-binary` | `llama-server` | llama-server binary name |
| `server-args` | *(see below)* | Extra flags appended to llama-server |

### MTP Speculative Decoding

When `draft-model-file` is set **and** the drafter file exists on disk, orcha automatically appends MTP speculative-decoding flags to llama-server:

```
--model-draft <draftPath> --spec-type draft-mtp --spec-draft-n-max 2
```

When the drafter file is absent, none of these flags are added — existing single-file setups and fresh installs that have not yet pulled the drafter continue to work unchanged.

**Requirements**: MTP requires a recent llama.cpp build that includes PR #22673. Older builds will fail to start when the drafter file is present. To opt out of MTP on an older build, set `draft-model-file: ""` (quoted empty string) in your `.orcha/config.yaml`.

`orcha model pull` downloads both the main model and the drafter (each resumable). Run it again after upgrading llama.cpp to get the drafter if you skipped it initially.

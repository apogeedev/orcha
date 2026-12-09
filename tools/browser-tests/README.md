# browser-tests

Repo-local Playwright tooling for the orcha UI smoke tests. Lives here
so QA / review tasks have a reproducible browser-test setup without
relying on system-wide installs and without polluting the repo root with
`package.json` / `node_modules`.

## One-time setup

```bash
cd tools/browser-tests
npm install
npm run install-browsers    # downloads Chromium into Playwright's user cache
```

`npm install` only pulls the JS deps; `install-browsers` fetches the
Chromium build Playwright drives. Both are required on a fresh checkout.

The Chromium download lands in Playwright's default per-user cache
(`~/Library/Caches/ms-playwright` on macOS) — outside the repo, so
nothing browser-related ends up tracked in git. `node_modules/`,
`test-results/`, and `playwright-report/` are covered by
`.gitignore`.

## Run a smoke test against a running orcha daemon

Start `orcha daemon` in another shell first:

```bash
make run ARGS="daemon --web-addr 127.0.0.1:8090"
```

Then from `tools/browser-tests`:

```bash
npm test                       # all specs in ./tests
npm run smoke                  # just the dashboard smoke spec
```

The smoke spec loads `/`, waits for the React root to mount, and fails
if the page logs any console errors or throws an uncaught exception.

Override the target server with `ORCHA_WEB_URL`:

```bash
ORCHA_WEB_URL=http://127.0.0.1:9000 npm test
```

## Live Claude question test

`director-auq-four-questions.spec.js` answers a real Claude Code
AskUserQuestion form, so it is skipped unless opted in. Run it through its
harness, which starts and tears down an isolated orcha instance:

```bash
TEST_CLAUDE_QUESTIONS=1 bash tests/director_four_questions_e2e.sh   # from the repo root
```

Set `ORCHA_BIN` to test a pre-built orcha binary.

## Live Codex question test

`director-codex-questions-live.spec.js` answers real Codex `request_user_input`
forms and is skipped unless opted in. Run it through its harness (needs an
authenticated `codex`; `ORCHA_BIN` works as above):

```bash
TEST_CODEX_QUESTIONS=1 bash tests/director_codex_questions_e2e.sh   # from the repo root
```

## Notes

- No Go module dependencies are added; this directory is JS-only.
- The repo root stays free of `package.json` and `node_modules`.
- Add new specs as `tests/*.spec.js`.

## Claude usage-limit menu test

`claude-quota-wait.spec.js` runs against a live isolated daemon with fake
`claude` panes and a mocked usage endpoint. It is skipped unless started
through its harness, which also builds the daemon with a mocked usage endpoint
and a short stuck threshold (`go build -overlay`, no repository changes):

```bash
bash tests/claude_quota_wait_e2e.sh   # from the repo root
```

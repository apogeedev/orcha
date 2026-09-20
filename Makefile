APP := orcha

.PHONY: build test smoke smoke-bootstrap smoke-markdown-desc smoke-stuck-paste smoke-conversation \
        smoke-daemon smoke-opencode smoke-working smoke-dirsess smoke-plan-approval \
        e2e run

build: # dev-only: commit will be "unknown"; release builds use tools/build.sh
	go generate ./... && go build -o bin/orcha ./cmd/orcha

test:
	go generate ./... && go test ./...

# Every smoke target runs against an isolated orcha instance under /tmp with
# its own bdd workspace and tmux session — never the live daemon.

smoke: smoke-bootstrap smoke-markdown-desc smoke-daemon smoke-stuck-paste smoke-conversation smoke-opencode # hermetic smokes (fake claude/opencode; LLM optional)

smoke-bootstrap: # orcha init → setup → daemon bootstrap path (requires bdd, git, tmux)
	@bash tests/smoke_bootstrap.sh

smoke-markdown-desc: # markdown description round-trip: CLI → JSON → web API → search → update (bdd orcha-2jfse2)
	@bash tests/markdown_description_smoke.sh

smoke-daemon: # dispatch → awaiting_review → review card → approve → merge → close (fake claude)
	@bash tests/smoke.sh

smoke-stuck-paste: # stuck-kickoff recovery: never-ready runtime → bootstrap.not_ready → card released
	@bash tests/smoke_stuck_paste.sh

smoke-conversation: # conversation history capture, reap, and restart persistence (fake claude)
	@bash scripts/smoke_conversation_history.sh

smoke-opencode: # opencode dispatch → db-verified kickoff → permission prompts → awaiting_review (fake opencode)
	@bash tests/smoke_opencode.sh

smoke-working: # working-indicator e2e (requires the real claude CLI)
	@bash tests/smoke_working_indicator.sh

smoke-dirsess: # /api/director/sessions HTTP surface (requires the real claude CLI)
	@bash tests/director_sessions_smoke.sh

smoke-plan-approval: # director plan-approval + Plan Mode toggle suite (requires the real claude/codex CLI)
	@bash tests/director_plan_approval_dashboard_e2e.sh
	@bash tests/director_plan_approval_tui_e2e.sh
	@bash tests/director_plan_approval_toggle_e2e.sh
	@bash tests/director_plan_approval_dashboard_codex_e2e.sh
	@bash tests/director_plan_approval_tui_codex_e2e.sh
	@bash tests/director_plan_approval_denial_codex_e2e.sh

e2e: # full dogfood: real agent takes a self-test card from create to merged+closed
	@go run ./cmd/orcha-e2e $(ARGS)

run:
	go generate ./... && go run ./cmd/orcha $(ARGS)

# web_ui

Web UI assets for orcha. Each subdirectory is a self-contained app embedded into the Go binary at build time via `web_ui/embed.go` and served by `orcha daemon`.

## Layout

```
web_ui/
  dashboard/             — monitoring dashboard (React 18 UMD + Babel, no build step)
    index.html
    styles.css
    StatusBadge.jsx
    Sidebar.jsx
    AgentPane.jsx
    app.jsx
  conversation_viewer/   — conversation renderer (Vite + TypeScript + React 18)
    src/
    index.html
    vite.config.ts
    tsconfig.json
    package.json
    package-lock.json
    dist/                — compiled output embedded into the Go binary
```

## Dashboard

- React 18 via UMD CDN, JSX compiled in-browser by `@babel/standalone`. No build step.
- Fonts via Google Fonts: IBM Plex Sans (UI), JetBrains Mono (logs / IDs).
- Served at `http://127.0.0.1:8090/`.

## Conversation Viewer

- React 18 + TypeScript built with Vite. Requires Node.js at dev/build time only.
- Served as a placeholder at `http://127.0.0.1:8090/conversation/<bdID>`.
- CSS custom properties (`--accent-success`, `--accent-fail`, `--accent-shell`, `--chrome-dim`) define the Codex-faithful palette for the renderer card.

### Dev loop (hot reload)

```bash
# Terminal 1 — Vite dev server with HMR
npm run dev --prefix web_ui/conversation_viewer

# Terminal 2 — Go API server
go run ./cmd/orcha daemon
```

Vite proxies API calls are not yet configured; for API work use the embedded build below.

### Embedded build (CI / release)

```bash
make web          # npm install + npm run build → writes web_ui/conversation_viewer/dist/
go build ./...    # embeds dist/ into the binary
```

Or combined:

```bash
make web && go run ./cmd/orcha daemon
```

The binary serves the viewer with no Node.js or `node_modules` at runtime.

### Prerequisites

- Node.js 18+ (for `npm install` / `npm run build` / `npm run dev`).
- The `dist/` directory is committed to the repo so `go build` works from a clean checkout without running `make web` first. Run `make web` whenever frontend sources change.

## Adding a new app

1. Create `web_ui/<name>/` with `index.html` and assets.
2. Add an embed variable and handler function in `web_ui/embed.go`.
3. Register the route in `cmd/orcha/web.go`.

## First-pass scope

The current dashboard ships with demo data hardcoded in `app.jsx`. The conversation viewer is a placeholder; the Codex-faithful renderer lands in the follow-up card.

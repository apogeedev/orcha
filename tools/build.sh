#!/usr/bin/env bash
set -euo pipefail

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"

INSTALL=0
for arg in "$@"; do
  case "$arg" in
    --install) INSTALL=1 ;;
    *) echo "Unknown argument: $arg" >&2; exit 1 ;;
  esac
done

if [ -n "$(git status --porcelain)" ]; then
  echo "error: working tree is dirty; commit or stash your changes before building" >&2
  exit 1
fi

COMMIT="$(git rev-parse --short HEAD)"

go generate ./...

go build -ldflags "-X main.Commit=${COMMIT}" -o bin/orcha ./cmd/orcha

echo "Build complete:"
./bin/orcha version

if [ "$INSTALL" -eq 1 ]; then
  DEST_DIR="$HOME/.local/bin"
  case ":$PATH:" in
    *":$DEST_DIR:"*) ;;
    *)
      echo "error: $DEST_DIR is not on your PATH; add 'export PATH=\"\$HOME/.local/bin:\$PATH\"' to your shell rc and restart your shell" >&2
      exit 1
      ;;
  esac
  mkdir -p "$DEST_DIR"
  # Replace the inode so macOS cannot reuse a stale code signature after reinstalling.
  TMP_BIN="$(mktemp "$DEST_DIR/.orcha.XXXXXX")"
  trap 'rm -f "$TMP_BIN"' EXIT
  cp bin/orcha "$TMP_BIN"
  chmod 755 "$TMP_BIN"
  "$TMP_BIN" version >/dev/null
  mv -f "$TMP_BIN" "$DEST_DIR/orcha"
  echo "Installed to $DEST_DIR/orcha"
fi

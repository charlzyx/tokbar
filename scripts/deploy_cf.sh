#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
WORKER_DIR="$ROOT_DIR/cloudflare-worker"
SITE_DIR="$ROOT_DIR/site"
PUBLIC_ORIGIN="${TOKBAR_PUBLIC_ORIGIN:-https://tokbar.litechao.com}"

if [[ ! -f "$SITE_DIR/index.html" ]]; then
  echo "Error: $SITE_DIR/index.html not found." >&2
  exit 1
fi

if [[ ! -f "$SITE_DIR/api/update.json" ]]; then
  echo "Error: $SITE_DIR/api/update.json not found." >&2
  exit 1
fi

if [[ ! -d "$SITE_DIR/releases" ]] || ! compgen -G "$SITE_DIR/releases/tokbar-*.dmg" >/dev/null 2>&1; then
  echo "[deploy] Note: no local DMG in site/releases/; /download/dmg will redirect to githubDmgURL fallback if configured." >&2
fi

WRANGLER_BIN="${WRANGLER_BIN:-$(command -v wrangler 2>/dev/null || true)}"
if [[ -z "$WRANGLER_BIN" && -x "$WORKER_DIR/node_modules/.bin/wrangler" ]]; then
  WRANGLER_BIN="$WORKER_DIR/node_modules/.bin/wrangler"
fi
if [[ -z "$WRANGLER_BIN" ]]; then
  WRANGLER_BIN="$(ls -t "$HOME"/.npm/_npx/*/node_modules/.bin/wrangler 2>/dev/null | head -n 1 || true)"
fi

echo "[deploy] Deploying TokBar Worker Static Assets + Custom Domain (${PUBLIC_ORIGIN})..."
if [[ -n "$WRANGLER_BIN" ]]; then
  (cd "$WORKER_DIR" && CI=true "$WRANGLER_BIN" deploy)
else
  (cd "$WORKER_DIR" && CI=true npx --yes wrangler deploy)
fi

echo ""
echo "Deploy complete!"
echo "  Website  : ${PUBLIC_ORIGIN}"
echo "  Health   : ${PUBLIC_ORIGIN}/health"
echo "  Manifest : ${PUBLIC_ORIGIN}/api/update.json"
echo "  DMG      : ${PUBLIC_ORIGIN}/download/dmg"

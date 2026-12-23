#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
VERSION=""
SKIP_BUILD=0
SKIP_NOTARIZE=0
ALLOW_ADHOC=0
SKIP_DMG=0
PUBLISH_GH=0
UPDATE_BREW=0

while [[ $# -gt 0 ]]; do
  arg="$1"
  shift
  case "$arg" in
    --version)
      VERSION="${1:-}"
      shift || true
      ;;
    --version=*)
      VERSION="${arg#--version=}"
      ;;
    --skip-build) SKIP_BUILD=1 ;;
    --skip-notarize) SKIP_NOTARIZE=1 ;;
    --allow-adhoc) ALLOW_ADHOC=1 ;;
    --skip-dmg) SKIP_DMG=1 ;;
    --github-release) PUBLISH_GH=1 ;;
    --homebrew) UPDATE_BREW=1 ;;
    -h|--help)
      cat << 'EOF'
Usage: bash scripts/release_macos.sh [version | --version <ver>] [options]

Options:
  --skip-build       Reuse existing build/darwin-universal/TokBar.app
  --skip-notarize    Skip Apple notarization & stapling
  --allow-adhoc      Allow ad-hoc signing when Developer ID is unavailable
  --skip-dmg         Build/sign/notarize TokBar.app only without packaging DMG
  --github-release   Create or update GitHub Release in charlzyx/tokbar
  --homebrew         Update Casks/tokbar.rb in charlzyx/homebrew-tap

Environment variables (no secrets stored in repo):
  TOKBAR_SIGN_IDENTITY     Developer ID Application identity (auto-detected from Keychain if unset)
  TOKBAR_TEAM_ID           Optional Apple Team ID filter when multiple identities exist
  TOKBAR_NOTARY_PROFILE    xcrun notarytool keychain profile name
  TOKBAR_ASC_KEY_PATH      Path to external AuthKey_*.p8 (outside repo)
  TOKBAR_ASC_KEY_ID        App Store Connect API Key ID
  TOKBAR_ASC_ISSUER_ID     App Store Connect API Issuer ID
  TOKBAR_NOTARY_DIR        Optional external directory containing notary_meta.txt + AuthKey_<ID>.p8
  TOKBAR_PUBLIC_ORIGIN     Website origin (default: https://tokbar.litechao.com)
  TOKBAR_RELEASE_NOTES     Custom release notes for site/api/update.json
EOF
      exit 0
      ;;
    -*)
      echo "Unknown option: $arg" >&2
      exit 1
      ;;
    *)
      if [[ -z "$VERSION" ]]; then
        VERSION="$arg"
      else
        echo "Unexpected argument: $arg" >&2
        exit 1
      fi
      ;;
  esac
done

if [[ -z "$VERSION" ]]; then
  VERSION="$(node -e 'const fs = require("node:fs"); console.log(JSON.parse(fs.readFileSync(process.argv[1], "utf8")).version || "0.3.0");' "$ROOT_DIR/mygo.json")"
fi
VERSION="${VERSION#v}"
TAG="v${VERSION}"

PUBLIC_ORIGIN="${TOKBAR_PUBLIC_ORIGIN:-https://tokbar.litechao.com}"
GITHUB_REPO="${TOKBAR_GITHUB_REPO:-charlzyx/tokbar}"
BUILD_DIR="$ROOT_DIR/build/darwin-universal"
APP_BUNDLE="$BUILD_DIR/TokBar.app"
DMG_NAME="tokbar-${VERSION}.dmg"
DMG_PATH="$BUILD_DIR/$DMG_NAME"
SITE_RELEASES_DIR="$ROOT_DIR/site/releases"
SITE_API_DIR="$ROOT_DIR/site/api"

DEFAULT_NOTES="TokBar ${TAG} — Native macOS Liquid Glass redesign, Bar-series Tahoe icons, major memory/scan/FTS5 v3 performance optimization, and Apple Developer ID signing & notarization."
RELEASE_NOTES="${TOKBAR_RELEASE_NOTES:-$DEFAULT_NOTES}"

resolve_sign_identity() {
  if [[ -n "${TOKBAR_SIGN_IDENTITY:-}" ]]; then
    printf '%s\n' "$TOKBAR_SIGN_IDENTITY"
    return
  fi

  local identities
  identities="$(security find-identity -v -p codesigning 2>/dev/null | grep "Developer ID Application:" || true)"
  if [[ -n "${TOKBAR_TEAM_ID:-}" ]]; then
    identities="$(printf '%s\n' "$identities" | grep "(${TOKBAR_TEAM_ID})" || true)"
  fi

  printf '%s\n' "$identities" | head -n 1 | sed -E 's/.*"([^"]+)".*/\1/' || true
}

resolve_notary_auth() {
  NOTARY_AUTH_ARGS=()
  NOTARY_AUTH_DESC=""

  if [[ -n "${TOKBAR_NOTARY_PROFILE:-}" ]]; then
    NOTARY_AUTH_ARGS=(--keychain-profile "$TOKBAR_NOTARY_PROFILE")
    NOTARY_AUTH_DESC="keychain profile: $TOKBAR_NOTARY_PROFILE"
    return 0
  fi

  if [[ -n "${TOKBAR_ASC_KEY_PATH:-}" && -n "${TOKBAR_ASC_KEY_ID:-}" && -n "${TOKBAR_ASC_ISSUER_ID:-}" && -f "${TOKBAR_ASC_KEY_PATH}" ]]; then
    NOTARY_AUTH_ARGS=(--key "$TOKBAR_ASC_KEY_PATH" --key-id "$TOKBAR_ASC_KEY_ID" --issuer "$TOKBAR_ASC_ISSUER_ID")
    NOTARY_AUTH_DESC="App Store Connect API key (env)"
    return 0
  fi

  if [[ -n "${TOKBAR_NOTARY_DIR:-}" && -f "${TOKBAR_NOTARY_DIR}/notary_meta.txt" ]]; then
    local real_root real_notary_dir
    real_root="$(cd "$ROOT_DIR" && pwd -P)"
    real_notary_dir="$(cd "$TOKBAR_NOTARY_DIR" && pwd -P)"
    if [[ "$real_notary_dir" == "$real_root" || "$real_notary_dir" == "$real_root/"* ]]; then
      echo "Error: TOKBAR_NOTARY_DIR must point outside the repository ($real_root)." >&2
      return 1
    fi
    local meta_file="${real_notary_dir}/notary_meta.txt"
    local meta_key_id meta_issuer_id meta_key_path
    meta_key_id="$(awk -F= '/^ASC_KEY_ID=/{print $2; exit}' "$meta_file" | tr -d '[:space:]')"
    meta_issuer_id="$(awk -F= '/^ASC_ISSUER_ID=/{print $2; exit}' "$meta_file" | tr -d '[:space:]')"
    meta_key_path="${real_notary_dir}/AuthKey_${meta_key_id}.p8"
    if [[ -n "$meta_key_id" && -n "$meta_issuer_id" && -f "$meta_key_path" ]]; then
      NOTARY_AUTH_ARGS=(--key "$meta_key_path" --key-id "$meta_key_id" --issuer "$meta_issuer_id")
      NOTARY_AUTH_DESC="App Store Connect API key (TOKBAR_NOTARY_DIR)"
      return 0
    fi
  fi

  local default_profile="tokbar-notary"
  if security find-generic-password -s "com.apple.gke.notary.tool.saved-creds.${default_profile}" >/dev/null 2>&1; then
    NOTARY_AUTH_ARGS=(--keychain-profile "$default_profile")
    NOTARY_AUTH_DESC="keychain profile: $default_profile"
    return 0
  fi

  echo "Error: No Apple notarization credentials configured." >&2
  echo "Set TOKBAR_NOTARY_PROFILE, or TOKBAR_ASC_KEY_PATH/TOKBAR_ASC_KEY_ID/TOKBAR_ASC_ISSUER_ID, or TOKBAR_NOTARY_DIR." >&2
  return 1
}

SIGN_IDENTITY="$(resolve_sign_identity)"
if [[ "$ALLOW_ADHOC" -eq 1 && -z "$SIGN_IDENTITY" ]]; then
  SIGN_IDENTITY="-"
fi

if [[ "$ALLOW_ADHOC" -eq 0 && ( -z "$SIGN_IDENTITY" || "$SIGN_IDENTITY" == "-" ) ]]; then
  echo "Error: No valid 'Developer ID Application' identity found in Keychain. Pass --allow-adhoc for local dev builds." >&2
  exit 1
fi

if [[ "$SKIP_BUILD" -eq 0 ]]; then
  echo "[1/5] Building universal TokBar.app (${TAG}) with mygo (sign: ${SIGN_IDENTITY})..."
  (
    cd "$ROOT_DIR"
    go tool mygo build -platform darwin/universal -skip-dmg -version "$VERSION" -sign "$SIGN_IDENTITY"
  )
else
  echo "[1/5] Reusing existing bundle (--skip-build): $APP_BUNDLE"
fi

if [[ ! -d "$APP_BUNDLE" ]]; then
  echo "Error: app bundle not found at $APP_BUNDLE" >&2
  exit 1
fi

echo "[2/5] Verifying code signature on $APP_BUNDLE..."
codesign --verify --deep --strict --verbose=2 "$APP_BUNDLE"
SIGN_INFO="$(codesign -dv --verbose=4 "$APP_BUNDLE" 2>&1 || true)"
if [[ "$ALLOW_ADHOC" -eq 0 ]]; then
  if ! grep -q "Authority=Developer ID Application:" <<< "$SIGN_INFO"; then
    echo "Error: $APP_BUNDLE is not signed with a Developer ID Application certificate." >&2
    echo "$SIGN_INFO" >&2
    exit 1
  fi
  if ! grep -q "runtime" <<< "$SIGN_INFO"; then
    echo "Error: $APP_BUNDLE does not have Hardened Runtime enabled." >&2
    echo "$SIGN_INFO" >&2
    exit 1
  fi
fi

TMP_DIRS=()
cleanup() {
  for d in "${TMP_DIRS[@]}"; do
    [[ -n "$d" ]] && rm -rf "$d"
  done
}
trap cleanup EXIT

NOTARIZED=false
if [[ "$SKIP_NOTARIZE" -eq 0 && "$ALLOW_ADHOC" -eq 0 ]]; then
  echo "[3/5] Notarizing & stapling TokBar.app before DMG packaging..."
  resolve_notary_auth
  TMP_NOTARY_DIR="$(mktemp -d /tmp/tokbar-notary-XXXXXX)"
  TMP_DIRS+=("$TMP_NOTARY_DIR")
  TMP_ZIP="$TMP_NOTARY_DIR/TokBar-notarize.zip"

  /usr/bin/ditto -c -k --sequesterRsrc --keepParent "$APP_BUNDLE" "$TMP_ZIP"
  echo "[notary] Submitting $APP_BUNDLE (${NOTARY_AUTH_DESC})..."
  NOTARY_OK=0
  for attempt in 1 2 3; do
    echo "[notary] Submit attempt ${attempt}/3..."
    if xcrun notarytool submit "$TMP_ZIP" "${NOTARY_AUTH_ARGS[@]}" --wait; then
      NOTARY_OK=1
      break
    fi
    echo "[notary] Attempt ${attempt} failed; retrying in 5s..." >&2
    sleep 5
  done
  if [[ "$NOTARY_OK" -ne 1 ]]; then
    echo "Error: Apple notarization failed for $APP_BUNDLE after 3 attempts." >&2
    exit 1
  fi

  xcrun stapler staple "$APP_BUNDLE"
  xcrun stapler validate "$APP_BUNDLE"
  NOTARIZED=true
else
  echo "[3/5] Skipping TokBar.app notarization."
fi

DMG_SHA256=""
DMG_SIZE_BYTES=""
if [[ "$SKIP_DMG" -eq 0 ]]; then
  echo "[4/5] Creating signed & notarized DMG ($DMG_NAME)..."
  DMG_ENV=()
  if [[ "$ALLOW_ADHOC" -eq 0 ]]; then
    DMG_ENV+=(TOKBAR_REQUIRE_DEVELOPER_ID=1)
  fi
  if [[ "$SKIP_NOTARIZE" -eq 1 || "$ALLOW_ADHOC" -eq 1 ]]; then
    DMG_ENV+=(TOKBAR_SKIP_NOTARIZE=1)
  fi
  if [[ -n "$SIGN_IDENTITY" && "$SIGN_IDENTITY" != "-" ]]; then
    DMG_ENV+=(TOKBAR_SIGN_IDENTITY="$SIGN_IDENTITY")
  fi
  env "${DMG_ENV[@]}" bash "$ROOT_DIR/scripts/create_dmg.sh" "$VERSION" "$APP_BUNDLE" "$DMG_PATH"

  mkdir -p "$SITE_RELEASES_DIR" "$SITE_API_DIR"
  rm -f "$SITE_RELEASES_DIR"/tokbar-*.dmg
  cp "$DMG_PATH" "$SITE_RELEASES_DIR/$DMG_NAME"

  DMG_SHA256="$(shasum -a 256 "$DMG_PATH" | awk '{print $1}')"
  DMG_SIZE_BYTES="$(stat -f%z "$DMG_PATH")"

  if [[ "$SKIP_NOTARIZE" -eq 0 && "$ALLOW_ADHOC" -eq 0 ]]; then
    if xcrun stapler validate "$DMG_PATH" >/dev/null 2>&1; then
      NOTARIZED=true
    fi
  fi

  echo "[5/5] Updating $SITE_API_DIR/update.json..."
  PUBLISHED_AT="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  MIN_SYS_VER="$(/usr/libexec/PlistBuddy -c 'Print :LSMinimumSystemVersion' "$APP_BUNDLE/Contents/Info.plist" 2>/dev/null || echo '13.0')"
  GITHUB_DMG_URL="https://github.com/${GITHUB_REPO}/releases/download/${TAG}/${DMG_NAME}"
  SITE_DMG_URL="${PUBLIC_ORIGIN}/releases/${DMG_NAME}"

  node - "$SITE_API_DIR/update.json" "$VERSION" "$TAG" "$PUBLISHED_AT" "$NOTARIZED" "$MIN_SYS_VER" \
    "$RELEASE_NOTES" "$SITE_DMG_URL" "$GITHUB_DMG_URL" "$DMG_SHA256" "$DMG_SIZE_BYTES" << 'NODE_EOF'
const fs = require("node:fs");
const [
  outPath, version, tag, publishedAt, notarized, minSystemVersion,
  notes, dmgDownloadURL, githubDmgURL, dmgSha256, dmgSizeBytes
] = process.argv.slice(2);

const manifest = {
  version,
  tag,
  publishedAt,
  notarized: notarized === "true",
  minimumSystemVersion: minSystemVersion,
  arch: "universal",
  notes,
  downloadURL: dmgDownloadURL,
  sha256: dmgSha256,
  sizeBytes: Number(dmgSizeBytes),
  dmgDownloadURL,
  githubDmgURL,
  dmgSha256,
  dmgSizeBytes: Number(dmgSizeBytes),
};
fs.writeFileSync(outPath, JSON.stringify(manifest, null, 2) + "\n", "utf8");
NODE_EOF
else
  echo "[4/5] Skipping DMG packaging (--skip-dmg)."
fi

if [[ "$PUBLISH_GH" -eq 1 && -f "$DMG_PATH" ]]; then
  echo "[gh] Publishing GitHub Release ${TAG} to ${GITHUB_REPO}..."
  NOTES_FILE="$BUILD_DIR/release-notes-${TAG}.md"
  cat > "$NOTES_FILE" << EOF
## TokBar ${TAG}

${RELEASE_NOTES}

### macOS Install (Universal · Apple Silicon & Intel)

- **Homebrew (Recommended)**:
  \`\`\`bash
  brew install --cask charlzyx/tap/tokbar
  # Upgrade existing install:
  brew upgrade --cask tokbar
  \`\`\`
- **Direct DMG**: Download \`${DMG_NAME}\` and drag \`TokBar.app\` into \`/Applications\`. (Apple Developer ID signed & notarized.)

SHA-256: \`${DMG_SHA256}\`
EOF
  if gh release view "$TAG" -R "$GITHUB_REPO" >/dev/null 2>&1; then
    gh release upload "$TAG" "$DMG_PATH" -R "$GITHUB_REPO" --clobber
    gh release edit "$TAG" -R "$GITHUB_REPO" --title "TokBar ${TAG}" --notes-file "$NOTES_FILE"
  else
    gh release create "$TAG" "$DMG_PATH" -R "$GITHUB_REPO" --title "TokBar ${TAG}" --notes-file "$NOTES_FILE"
  fi
fi

if [[ "$UPDATE_BREW" -eq 1 && -n "$DMG_SHA256" ]]; then
  echo "[brew] Updating Casks/tokbar.rb in charlzyx/homebrew-tap..."
  TAP_TMP="$(mktemp -d /tmp/tokbar-tap-XXXXXX)"
  TMP_DIRS+=("$TAP_TMP")
  git clone -q https://github.com/charlzyx/homebrew-tap.git "$TAP_TMP"
  mkdir -p "$TAP_TMP/Casks"
  cat > "$TAP_TMP/Casks/tokbar.rb" << EOF
cask "tokbar" do
  version "${VERSION}"
  sha256 "${DMG_SHA256}"

  url "https://github.com/${GITHUB_REPO}/releases/download/v#{version}/tokbar-#{version}.dmg"
  name "TokBar"
  desc "Native macOS menu bar token monitor & Cmd+K session search for 15 AI coding clients"
  homepage "${PUBLIC_ORIGIN}"

  livecheck do
    url :url
    strategy :github_latest
  end

  depends_on macos: ">= :sonoma"

  app "TokBar.app"

  zap trash: [
    "~/Library/Caches/TokBar",
    "~/Library/Caches/agycount",
  ]
end
EOF
  git -C "$TAP_TMP" add Casks/tokbar.rb
  if ! git -C "$TAP_TMP" diff --cached --quiet; then
    git -C "$TAP_TMP" -c user.name="charlzyx" -c user.email="charlzyx@users.noreply.github.com" \
      commit -q -m "chore(cask): release tokbar ${TAG}"
    git -C "$TAP_TMP" push -u origin main
  fi
fi

echo ""
echo "Release build complete!"
echo "  App       : $APP_BUNDLE"
echo "  Notarized : $NOTARIZED"
if [[ -f "$DMG_PATH" ]]; then
  echo "  DMG       : $DMG_PATH (${DMG_SIZE_BYTES} bytes)"
  echo "  Site copy : $SITE_RELEASES_DIR/$DMG_NAME"
  echo "  SHA-256   : $DMG_SHA256"
fi

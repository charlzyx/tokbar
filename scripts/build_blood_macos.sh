#!/usr/bin/env bash
set -euo pipefail

export PATH="$HOME/.blood/bin:$PATH"

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
VERSION=""
ALLOW_ADHOC=0
DO_INSTALL=0
SIGN_IDENTITY_ARG=""

usage() {
  cat << 'EOF'
Usage: bash scripts/build_blood_macos.sh [options]

Build, package, sign, and optionally install the Apple Silicon Blood TokBar.app bundle.

Options:
  --version <ver>    Override CFBundleShortVersionString / CFBundleVersion (default: package.blood)
  --sign <identity>  Explicit codesign identity (or set TOKBAR_SIGN_IDENTITY)
  --allow-adhoc      Fall back to ad-hoc signing (-) if Developer ID is unavailable
  --install          Gracefully stop running TokBar and atomically install into /Applications/TokBar.app
  -h, --help         Show this help message

Environment variables:
  TOKBAR_SIGN_IDENTITY  Developer ID Application identity (auto-detected from Keychain if unset)
  TOKBAR_TEAM_ID        Optional Apple Team ID filter when multiple Developer ID identities exist
EOF
}

while [[ $# -gt 0 ]]; do
  arg="$1"
  shift
  case "$arg" in
    --version)
      if [[ $# -eq 0 ]]; then
        echo "Error: --version requires a value" >&2
        exit 1
      fi
      VERSION="$1"
      shift
      ;;
    --version=*)
      VERSION="${arg#--version=}"
      ;;
    --sign)
      if [[ $# -eq 0 ]]; then
        echo "Error: --sign requires a value" >&2
        exit 1
      fi
      SIGN_IDENTITY_ARG="$1"
      shift
      ;;
    --sign=*)
      SIGN_IDENTITY_ARG="${arg#--sign=}"
      ;;
    --allow-adhoc)
      ALLOW_ADHOC=1
      ;;
    --install)
      DO_INSTALL=1
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown option: $arg" >&2
      usage >&2
      exit 1
      ;;
  esac
done

if ! command -v blood >/dev/null 2>&1; then
  echo "Error: blood compiler not found in PATH ($PATH)." >&2
  exit 1
fi

if [[ -z "$VERSION" ]]; then
  VERSION="$(awk -F'"' '/^[[:space:]]*version:[[:space:]]*"/{print $2; exit}' "$ROOT_DIR/package.blood" || true)"
fi
if [[ -z "$VERSION" ]]; then
  VERSION="0.4.0"
fi
VERSION="${VERSION#v}"

resolve_sign_identity() {
  if [[ -n "$SIGN_IDENTITY_ARG" ]]; then
    printf '%s\n' "$SIGN_IDENTITY_ARG"
    return
  fi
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

SIGN_IDENTITY="$(resolve_sign_identity)"
if [[ "$ALLOW_ADHOC" -eq 1 && -z "$SIGN_IDENTITY" ]]; then
  SIGN_IDENTITY="-"
fi

if [[ "$ALLOW_ADHOC" -eq 0 && ( -z "$SIGN_IDENTITY" || "$SIGN_IDENTITY" == "-" ) ]]; then
  echo "Error: No valid 'Developer ID Application' identity found in Keychain. Pass --allow-adhoc for local dev builds." >&2
  exit 1
fi

BUILD_DIR="$ROOT_DIR/build/blood-arm64"
BIN_PATH="$BUILD_DIR/TokBar"
APP_BUNDLE="$BUILD_DIR/TokBar.app"
CONTENTS_DIR="$APP_BUNDLE/Contents"
MACOS_DIR="$CONTENTS_DIR/MacOS"
RESOURCES_DIR="$CONTENTS_DIR/Resources"

TMP_WORK_DIR=""
cleanup() {
  if [[ -n "$TMP_WORK_DIR" && -d "$TMP_WORK_DIR" ]]; then
    rm -rf "$TMP_WORK_DIR"
  fi
}
trap cleanup EXIT

mkdir -p "$BUILD_DIR"

echo "[1/5] Building release arm64 binary with Blood (${VERSION})..."
(
  cd "$ROOT_DIR"
  blood build -o "$BIN_PATH"
)

if [[ ! -x "$BIN_PATH" ]]; then
  echo "Error: built binary not found at $BIN_PATH" >&2
  exit 1
fi

echo "[2/5] Assembling $APP_BUNDLE..."
rm -rf "$APP_BUNDLE"
mkdir -p "$MACOS_DIR" "$RESOURCES_DIR"
cp "$BIN_PATH" "$MACOS_DIR/TokBar"
chmod 755 "$MACOS_DIR/TokBar"

echo "[3/5] Generating AppIcon.icns and copying resources..."
ICON_SRC="$ROOT_DIR/resources/icon.png"
if [[ ! -f "$ICON_SRC" ]]; then
  echo "Error: missing source icon at $ICON_SRC" >&2
  exit 1
fi

TMP_WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/tokbar-icns-XXXXXX")"
ICONSET_DIR="$TMP_WORK_DIR/AppIcon.iconset"
mkdir -p "$ICONSET_DIR"

sips -z 16 16     "$ICON_SRC" --out "$ICONSET_DIR/icon_16x16.png" >/dev/null
sips -z 32 32     "$ICON_SRC" --out "$ICONSET_DIR/icon_16x16@2x.png" >/dev/null
sips -z 32 32     "$ICON_SRC" --out "$ICONSET_DIR/icon_32x32.png" >/dev/null
sips -z 64 64     "$ICON_SRC" --out "$ICONSET_DIR/icon_32x32@2x.png" >/dev/null
sips -z 128 128   "$ICON_SRC" --out "$ICONSET_DIR/icon_128x128.png" >/dev/null
sips -z 256 256   "$ICON_SRC" --out "$ICONSET_DIR/icon_128x128@2x.png" >/dev/null
sips -z 256 256   "$ICON_SRC" --out "$ICONSET_DIR/icon_256x256.png" >/dev/null
sips -z 512 512   "$ICON_SRC" --out "$ICONSET_DIR/icon_256x256@2x.png" >/dev/null
sips -z 512 512   "$ICON_SRC" --out "$ICONSET_DIR/icon_512x512.png" >/dev/null
sips -z 1024 1024 "$ICON_SRC" --out "$ICONSET_DIR/icon_512x512@2x.png" >/dev/null

iconutil -c icns "$ICONSET_DIR" -o "$RESOURCES_DIR/AppIcon.icns"

for res_file in tray-icon.png icon-dock-light.png icon-dock-dark.png icon.png icon-dark.png; do
  src_file="$ROOT_DIR/resources/$res_file"
  if [[ ! -f "$src_file" ]]; then
    echo "Error: missing required resource $src_file" >&2
    exit 1
  fi
  cp "$src_file" "$RESOURCES_DIR/$res_file"
done

cat > "$CONTENTS_DIR/Info.plist" << EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key>
  <string>zh_CN</string>
  <key>CFBundleDisplayName</key>
  <string>TokBar</string>
  <key>CFBundleExecutable</key>
  <string>TokBar</string>
  <key>CFBundleIconFile</key>
  <string>AppIcon</string>
  <key>CFBundleIdentifier</key>
  <string>dev.tokbar.menubar</string>
  <key>CFBundleInfoDictionaryVersion</key>
  <string>6.0</string>
  <key>CFBundleName</key>
  <string>TokBar</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>${VERSION}</string>
  <key>CFBundleVersion</key>
  <string>${VERSION}</string>
  <key>LSMinimumSystemVersion</key>
  <string>15.0</string>
  <key>LSUIElement</key>
  <true/>
  <key>NSHighResolutionCapable</key>
  <true/>
  <key>NSSupportsAutomaticGraphicsSwitching</key>
  <true/>
</dict>
</plist>
EOF

plutil -lint "$CONTENTS_DIR/Info.plist" >/dev/null

echo "[4/5] Signing $APP_BUNDLE (identity: ${SIGN_IDENTITY})..."
xattr -cr "$APP_BUNDLE" 2>/dev/null || true

if [[ "$SIGN_IDENTITY" == "-" ]]; then
  codesign --force --deep --options runtime --sign - "$APP_BUNDLE"
else
  codesign --force --deep --options runtime --timestamp --sign "$SIGN_IDENTITY" "$APP_BUNDLE"
fi

echo "[5/5] Verifying code signature..."
codesign --verify --deep --strict --verbose=2 "$APP_BUNDLE"

SIGN_INFO="$(codesign -dv --verbose=4 "$APP_BUNDLE" 2>&1 || true)"
if [[ "$ALLOW_ADHOC" -eq 0 && "$SIGN_IDENTITY" != "-" ]]; then
  if ! printf '%s\n' "$SIGN_INFO" | grep -q "Authority=Developer ID Application:"; then
    echo "Error: $APP_BUNDLE is not signed with a Developer ID Application certificate." >&2
    echo "$SIGN_INFO" >&2
    exit 1
  fi
  if ! printf '%s\n' "$SIGN_INFO" | grep -q "runtime"; then
    echo "Error: $APP_BUNDLE does not have Hardened Runtime enabled." >&2
    echo "$SIGN_INFO" >&2
    exit 1
  fi
fi

if [[ "$DO_INSTALL" -eq 1 ]]; then
  TARGET_APP="/Applications/TokBar.app"
  STAGE_APP="/Applications/.TokBar.app.stage.$$"
  BACKUP_APP="/Applications/.TokBar.app.backup.$$"

  echo "[install] Stopping running TokBar (if any)..."
  osascript -e 'tell application id "dev.tokbar.menubar" to quit' >/dev/null 2>&1 || true
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    if ! pgrep -x "TokBar" >/dev/null 2>&1; then
      break
    fi
    sleep 0.2
  done
  if pgrep -x "TokBar" >/dev/null 2>&1; then
    pkill -TERM -x "TokBar" >/dev/null 2>&1 || true
    sleep 0.5
  fi

  echo "[install] Atomically installing to $TARGET_APP..."
  rm -rf "$STAGE_APP" "$BACKUP_APP"
  ditto "$APP_BUNDLE" "$STAGE_APP"

  if [[ -e "$TARGET_APP" ]]; then
    mv "$TARGET_APP" "$BACKUP_APP"
  fi
  if mv "$STAGE_APP" "$TARGET_APP"; then
    rm -rf "$BACKUP_APP"
    echo "[install] Installed $TARGET_APP"
  else
    if [[ -e "$BACKUP_APP" ]]; then
      mv "$BACKUP_APP" "$TARGET_APP" || true
    fi
    rm -rf "$STAGE_APP"
    echo "Error: failed to replace $TARGET_APP" >&2
    exit 1
  fi
fi

echo ""
echo "Build complete!"
echo "  Version  : ${VERSION}"
echo "  App      : ${APP_BUNDLE}"
echo "  Identity : ${SIGN_IDENTITY}"

#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${1:-}"

if [[ -z "$VERSION" ]]; then
  echo "Usage: bash scripts/create_dmg.sh <version> [app_bundle] [output_dmg]" >&2
  echo "Example: TOKBAR_REQUIRE_DEVELOPER_ID=1 bash scripts/create_dmg.sh 0.3.0" >&2
  exit 1
fi

VERSION="${VERSION#v}"
APP_BUNDLE="${2:-$ROOT_DIR/build/darwin-universal/TokBar.app}"
OUT_DMG="${3:-$ROOT_DIR/build/darwin-universal/tokbar-${VERSION}.dmg}"

if [[ ! -d "$APP_BUNDLE" ]]; then
  echo "Error: app bundle not found at $APP_BUNDLE" >&2
  exit 1
fi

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
  echo "Configure one of:" >&2
  echo "  1) TOKBAR_NOTARY_PROFILE=<keychain-profile>  (via: xcrun notarytool store-credentials <profile> ...)" >&2
  echo "  2) TOKBAR_ASC_KEY_PATH + TOKBAR_ASC_KEY_ID + TOKBAR_ASC_ISSUER_ID" >&2
  echo "  3) TOKBAR_NOTARY_DIR=/external/path/outside/repo (with notary_meta.txt + AuthKey_<ID>.p8)" >&2
  return 1
}

echo "[dmg] Verifying source app bundle: $APP_BUNDLE"
codesign --verify --deep --strict "$APP_BUNDLE"

TMP_DIR="$(mktemp -d /tmp/tokbar-dmg-XXXXXX)"
MOUNT_DEV=""

cleanup() {
  if [[ -n "$MOUNT_DEV" ]]; then
    hdiutil detach "$MOUNT_DEV" -quiet >/dev/null 2>&1 \
      || hdiutil detach -force "$MOUNT_DEV" -quiet >/dev/null 2>&1 \
      || true
    MOUNT_DEV=""
  fi
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

STAGING="$TMP_DIR/staging"
mkdir -p "$STAGING/.background"

echo "[dmg] Staging TokBar.app and Applications symlink..."
/usr/bin/ditto --noclone "$APP_BUNDLE" "$STAGING/TokBar.app"
ln -s /Applications "$STAGING/Applications"

BG_SCRIPT="$TMP_DIR/render_dmg_bg.swift"
BG_PNG="$STAGING/.background/bg.png"

cat > "$BG_SCRIPT" << 'SWIFT'
import AppKit
import Foundation

guard CommandLine.arguments.count >= 2 else {
  fputs("Usage: render_dmg_bg.swift <output.png>\n", stderr)
  exit(1)
}

let outputPath = CommandLine.arguments[1]
let widthPt: CGFloat = 540
let heightPt: CGFloat = 360
let scale: CGFloat = 2
let pixelW = Int(widthPt * scale)
let pixelH = Int(heightPt * scale)

guard let rep = NSBitmapImageRep(
  bitmapDataPlanes: nil,
  pixelsWide: pixelW,
  pixelsHigh: pixelH,
  bitsPerSample: 8,
  samplesPerPixel: 4,
  hasAlpha: true,
  isPlanar: false,
  colorSpaceName: .deviceRGB,
  bytesPerRow: 0,
  bitsPerPixel: 0
) else {
  fputs("Error: failed to allocate NSBitmapImageRep\n", stderr)
  exit(1)
}
rep.size = NSSize(width: widthPt, height: heightPt)

NSGraphicsContext.saveGraphicsState()
guard let gctx = NSGraphicsContext(bitmapImageRep: rep) else {
  fputs("Error: failed to create NSGraphicsContext\n", stderr)
  exit(1)
}
NSGraphicsContext.current = gctx
let cg = gctx.cgContext
cg.setAllowsAntialiasing(true)
cg.setShouldAntialias(true)
cg.interpolationQuality = .high

let cs = CGColorSpaceCreateDeviceRGB()

// 1. Clean Glacier Liquid Glass macOS surface gradient (Bar Series)
if let bgGradient = CGGradient(
  colorsSpace: cs,
  colors: [
    CGColor(red: 0.976, green: 0.986, blue: 1.0, alpha: 1.0),
    CGColor(red: 0.935, green: 0.955, blue: 0.988, alpha: 1.0)
  ] as CFArray,
  locations: [0.0, 1.0]
) {
  cg.drawLinearGradient(
    bgGradient,
    start: CGPoint(x: widthPt * 0.5, y: heightPt),
    end: CGPoint(x: widthPt * 0.5, y: 0),
    options: []
  )
}

// 2. Subtle ambient top-center glow for depth
if let glow = CGGradient(
  colorsSpace: cs,
  colors: [
    CGColor(red: 1.0, green: 1.0, blue: 1.0, alpha: 0.72),
    CGColor(red: 1.0, green: 1.0, blue: 1.0, alpha: 0.0)
  ] as CFArray,
  locations: [0.0, 1.0]
) {
  cg.drawRadialGradient(
    glow,
    startCenter: CGPoint(x: widthPt * 0.5, y: 220),
    startRadius: 0,
    endCenter: CGPoint(x: widthPt * 0.5, y: 220),
    endRadius: 270,
    options: [.drawsBeforeStartLocation]
  )
}

// 3. Centered drag-to-Applications arrow between x=150 and x=390 at Finder y=175 (AppKit y=185)
let arrowY: CGFloat = heightPt - 175.0
let arrowStartX: CGFloat = 236.0
let arrowEndX: CGFloat = 304.0
let chevronDx: CGFloat = 9.0
let chevronDy: CGFloat = 8.0

cg.saveGState()
cg.setLineCap(.round)
cg.setLineJoin(.round)
cg.setLineWidth(2.4)

let shaftPath = CGMutablePath()
shaftPath.move(to: CGPoint(x: arrowStartX, y: arrowY))
shaftPath.addLine(to: CGPoint(x: arrowEndX - 1.5, y: arrowY))
cg.addPath(shaftPath)
cg.replacePathWithStrokedPath()
cg.clip()
if let arrowGrad = CGGradient(
  colorsSpace: cs,
  colors: [
    CGColor(red: 0.15, green: 0.39, blue: 0.92, alpha: 0.28),
    CGColor(red: 0.15, green: 0.39, blue: 0.92, alpha: 0.78)
  ] as CFArray,
  locations: [0.0, 1.0]
) {
  cg.drawLinearGradient(
    arrowGrad,
    start: CGPoint(x: arrowStartX, y: arrowY),
    end: CGPoint(x: arrowEndX, y: arrowY),
    options: []
  )
}
cg.restoreGState()

cg.saveGState()
cg.setStrokeColor(CGColor(red: 0.15, green: 0.39, blue: 0.92, alpha: 0.80))
cg.setLineWidth(2.4)
cg.setLineCap(.round)
cg.setLineJoin(.round)
cg.beginPath()
cg.move(to: CGPoint(x: arrowEndX - chevronDx, y: arrowY + chevronDy))
cg.addLine(to: CGPoint(x: arrowEndX, y: arrowY))
cg.addLine(to: CGPoint(x: arrowEndX - chevronDx, y: arrowY - chevronDy))
cg.strokePath()
cg.restoreGState()

// 4. Bottom caption
let caption = "Drag TokBar to Applications" as NSString
let paragraph = NSMutableParagraphStyle()
paragraph.alignment = .center
let attrs: [NSAttributedString.Key: Any] = [
  .font: NSFont.systemFont(ofSize: 12.5, weight: .medium),
  .foregroundColor: NSColor(calibratedRed: 0.24, green: 0.31, blue: 0.43, alpha: 0.78),
  .paragraphStyle: paragraph,
  .kern: 0.15
]
let captionSize = caption.size(withAttributes: attrs)
let captionRect = NSRect(
  x: 0,
  y: 34,
  width: widthPt,
  height: ceil(captionSize.height) + 4
)
caption.draw(in: captionRect, withAttributes: attrs)

NSGraphicsContext.restoreGraphicsState()

guard let pngData = rep.representation(using: .png, properties: [:]) else {
  fputs("Error: failed to encode PNG\n", stderr)
  exit(1)
}
do {
  try pngData.write(to: URL(fileURLWithPath: outputPath))
} catch {
  fputs("Error: failed to write PNG: \(error)\n", stderr)
  exit(1)
}
SWIFT

echo "[dmg] Rendering Retina DMG background (1080x720 @2x -> 540x360 pt)..."
/usr/bin/swift "$BG_SCRIPT" "$BG_PNG"

if [[ ! -s "$BG_PNG" ]]; then
  echo "Error: failed to generate DMG background PNG at $BG_PNG" >&2
  exit 1
fi

VOL_NAME="TokBar ${VERSION}"
RW_DMG="$TMP_DIR/tokbar-${VERSION}-rw.dmg"

echo "[dmg] Creating writable DMG image..."
if ! hdiutil create \
  -volname "$VOL_NAME" \
  -srcfolder "$STAGING" \
  -ov \
  -fs HFS+ \
  -format UDRW \
  "$RW_DMG"
then
  echo "[dmg] HFS+ creation failed; retrying with APFS..." >&2
  hdiutil create \
    -volname "$VOL_NAME" \
    -srcfolder "$STAGING" \
    -ov \
    -fs APFS \
    -format UDRW \
    "$RW_DMG"
fi

echo "[dmg] Mounting writable DMG for Finder layout..."
ATTACH_OUT="$(hdiutil attach -readwrite -noverify -noautoopen "$RW_DMG")"
MOUNT_LINE="$(printf '%s\n' "$ATTACH_OUT" | grep '/Volumes/' | head -n 1 || true)"
MOUNT_DEV="$(printf '%s\n' "$MOUNT_LINE" | awk '{print $1}')"
MOUNT_DIR="$(printf '%s\n' "$MOUNT_LINE" | sed -E 's|^.*(/Volumes/.*)$|\1|' | sed -E 's/[[:space:]]+$//')"

if [[ -z "$MOUNT_DEV" || -z "$MOUNT_DIR" || ! -d "$MOUNT_DIR" ]]; then
  echo "Error: failed to determine mounted DMG device/directory." >&2
  echo "$ATTACH_OUT" >&2
  exit 1
fi

ACTUAL_VOL_NAME="$(basename "$MOUNT_DIR")"
echo "[dmg] Mounted $MOUNT_DEV at $MOUNT_DIR"

chflags hidden "$MOUNT_DIR/.background" 2>/dev/null || true

APP_ICON_ICNS="$APP_BUNDLE/Contents/Resources/AppIcon.icns"
if [[ -f "$APP_ICON_ICNS" ]]; then
  cp "$APP_ICON_ICNS" "$MOUNT_DIR/.VolumeIcon.icns"
  chflags hidden "$MOUNT_DIR/.VolumeIcon.icns" 2>/dev/null || true
  if command -v SetFile >/dev/null 2>&1; then
    SetFile -a C "$MOUNT_DIR" || true
  fi
fi

echo "[dmg] Applying Finder icon-view layout..."
if osascript - "$ACTUAL_VOL_NAME" << 'APPLESCRIPT'
on run argv
  set volName to item 1 of argv
  tell application "Finder"
    tell disk volName
      open
      set current view of container window to icon view
      set toolbar visible of container window to false
      set statusbar visible of container window to false
      try
        set sidebar width of container window to 0
      end try
      set the bounds of container window to {200, 140, 740, 528}
      set viewOptions to the icon view options of container window
      set arrangement of viewOptions to not arranged
      set icon size of viewOptions to 104
      set text size of viewOptions to 13
      set background picture of viewOptions to file ".background:bg.png"
      set position of item "TokBar.app" of container window to {150, 175}
      set position of item "Applications" of container window to {390, 175}
      close
      open
      update without registering applications
      delay 2
      close
    end tell
  end tell
end run
APPLESCRIPT
then
  echo "[dmg] Finder layout applied."
else
  echo "[dmg] Warning: Finder AppleScript layout failed (headless/non-GUI environment?); continuing with default DMG layout." >&2
fi

rm -rf "$MOUNT_DIR/.fseventsd" "$MOUNT_DIR/.Trashes" 2>/dev/null || true
chmod -Rf go-w "$MOUNT_DIR" >/dev/null 2>&1 || true
sync
sleep 1

echo "[dmg] Detaching $MOUNT_DEV..."
DETACHED=0
for _ in 1 2 3 4 5; do
  if hdiutil detach "$MOUNT_DEV" -quiet >/dev/null 2>&1; then
    DETACHED=1
    break
  fi
  sleep 1
done
if [[ "$DETACHED" -ne 1 ]]; then
  hdiutil detach -force "$MOUNT_DEV" -quiet
fi
MOUNT_DEV=""

mkdir -p "$(dirname "$OUT_DMG")"
rm -f "$OUT_DMG"

echo "[dmg] Converting to compressed read-only DMG: $OUT_DMG"
if ! hdiutil convert "$RW_DMG" -format UDZO -imagekey zlib-level=9 -o "$OUT_DMG"; then
  echo "[dmg] hdiutil convert failed; falling back to diskutil image create from (ULMO)..." >&2
  diskutil image create from --format ULMO "$RW_DMG" "$OUT_DMG"
fi

SIGN_IDENTITY="$(resolve_sign_identity)"
if [[ -n "$SIGN_IDENTITY" && "$SIGN_IDENTITY" != "-" ]]; then
  echo "[dmg] Signing $OUT_DMG with: $SIGN_IDENTITY (Timestamp)"
  codesign --force --timestamp --sign "$SIGN_IDENTITY" "$OUT_DMG"
  codesign --verify --verbose=2 "$OUT_DMG"
else
  if [[ "${TOKBAR_REQUIRE_DEVELOPER_ID:-0}" == "1" ]]; then
    echo "Error: No valid 'Developer ID Application' identity found in Keychain (TOKBAR_REQUIRE_DEVELOPER_ID=1)." >&2
    exit 1
  fi
  echo "[dmg] Warning: No Developer ID Application identity found; skipping DMG signing and notarization." >&2
  SHA256="$(shasum -a 256 "$OUT_DMG" | awk '{print $1}')"
  SIZE_BYTES="$(stat -f%z "$OUT_DMG")"
  echo "[dmg] Unsigned DMG ready: $OUT_DMG (${SIZE_BYTES} bytes, SHA-256: ${SHA256})"
  exit 0
fi

if [[ "${TOKBAR_SKIP_NOTARIZE:-0}" != "1" ]]; then
  resolve_notary_auth

  echo "[dmg] Submitting $OUT_DMG to Apple Notary Service (${NOTARY_AUTH_DESC})..."
  NOTARY_OK=0
  for attempt in 1 2 3; do
    echo "[dmg] Notary submit attempt ${attempt}/3..."
    if xcrun notarytool submit "$OUT_DMG" \
      "${NOTARY_AUTH_ARGS[@]}" \
      --wait; then
      NOTARY_OK=1
      break
    fi
    echo "[dmg] Notary attempt ${attempt} failed; retrying in 5s..." >&2
    sleep 5
  done
  if [[ "$NOTARY_OK" -ne 1 ]]; then
    echo "Error: Apple notarization failed for $OUT_DMG after 3 attempts." >&2
    exit 1
  fi

  echo "[dmg] Stapling notarization ticket to $OUT_DMG..."
  xcrun stapler staple "$OUT_DMG"
  xcrun stapler validate "$OUT_DMG"

  echo "[dmg] Assessing DMG with Gatekeeper (spctl)..."
  spctl --assess --type open --context context:primary-signature --verbose=4 "$OUT_DMG" || true
fi

SHA256="$(shasum -a 256 "$OUT_DMG" | awk '{print $1}')"
SIZE_BYTES="$(stat -f%z "$OUT_DMG")"

echo "[dmg] DMG ready:"
echo "  File    : $OUT_DMG (${SIZE_BYTES} bytes)"
echo "  SHA-256 : $SHA256"

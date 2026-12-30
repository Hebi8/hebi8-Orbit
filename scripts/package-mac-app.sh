#!/usr/bin/env bash
# Package hebi8/orbit macOS Desktop Client (hebi8-Orbit.app + DMG + ZIP).
# Works both on GitHub Actions (macos-latest / self-hosted) and locally on a Mac.
# Optional Apple Developer signing & notarization activates automatically when
# APPLE_CERTIFICATE_P12 / APPLE_SIGNING_IDENTITY / APPLE_NOTARY_* are provided.
set -euo pipefail

VERSION="${1:-0.2.0-dev}"
COMMIT="${2:-$(git rev-parse --short HEAD 2>/dev/null || echo none)}"
BUILT="${3:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"
OUT_DIR="${4:-dist/macos}"

CLEAN_VER="${VERSION#v}"
LDFLAGS="-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildDate=${BUILT}"

resolve_scratch_root() {
  local cand="" probe=""
  for cand in "${RUNNER_TEMP:-}" "${TMPDIR:-}" "/private/tmp" "/tmp"; do
    [[ -n "$cand" && "$cand" == /* ]] || continue
    mkdir -p "$cand" >/dev/null 2>&1 || continue
    if probe="$(mktemp "${cand%/}/.h8o-scratch.XXXXXX" 2>/dev/null)"; then
      rm -f "$probe" >/dev/null 2>&1 || true
      (cd "$cand" && pwd -P)
      return 0
    fi
  done
  echo "ERROR: Could not locate a writable absolute scratch directory" >&2
  exit 1
}

SCRATCH_ROOT="$(resolve_scratch_root)"

# Isolate CI builds from host-user ~/Library/Application Support/go/env (macOS TCC)
# and fall back to an absolute writable scratch directory whenever configured Go
# paths are relative, "off", or blocked for background LaunchAgent runners.
if [[ "${GITHUB_ACTIONS:-}" == "true" ]]; then
  export GOENV=off
fi

probe_abs_writable_dir() {
  local dir="$1" probe=""
  [[ -n "$dir" && "$dir" != "off" && "$dir" == /* ]] || return 1
  mkdir -p "$dir" >/dev/null 2>&1 || return 1
  probe="$(mktemp "${dir%/}/.h8o-probe.XXXXXX" 2>/dev/null)" || return 1
  rm -f "$probe" >/dev/null 2>&1 || true
  return 0
}

# Snapshot effective Go paths before any fallback flips GOENV=off, and explicitly
# pin verified paths in the environment so disabling GOENV for one unwritable path
# cannot invalidate another verified path from go/env.
eff_gocache="$(go env GOCACHE 2>/dev/null || true)"
eff_gomodcache="$(go env GOMODCACHE 2>/dev/null || true)"
eff_gotmpdir="${GOTMPDIR:-$(go env GOTMPDIR 2>/dev/null || true)}"

if probe_abs_writable_dir "$eff_gocache"; then
  export GOCACHE="$eff_gocache"
else
  export GOENV=off
  export GOCACHE="${SCRATCH_ROOT%/}/h8o-go-cache"
  mkdir -p "$GOCACHE"
fi

if probe_abs_writable_dir "$eff_gomodcache"; then
  export GOMODCACHE="$eff_gomodcache"
else
  export GOENV=off
  export GOMODCACHE="${SCRATCH_ROOT%/}/h8o-go-mod"
  mkdir -p "$GOMODCACHE"
fi

probe_tmp_target="${eff_gotmpdir:-${TMPDIR:-/private/tmp}}"
if probe_abs_writable_dir "$probe_tmp_target"; then
  if [[ -n "$eff_gotmpdir" ]]; then
    export GOTMPDIR="$eff_gotmpdir"
  fi
else
  export GOENV=off
  export GOTMPDIR="${SCRATCH_ROOT%/}/h8o-go-tmp"
  mkdir -p "$GOTMPDIR"
fi

mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd)"
APP_DIR="${OUT_DIR}/hebi8-Orbit.app"
rm -rf "$APP_DIR"
mkdir -p "${APP_DIR}/Contents/MacOS" "${APP_DIR}/Contents/Resources/bin"

if [[ "${SKIP_WEB_BUILD:-0}" == "1" ]]; then
  echo "==> SKIP_WEB_BUILD=1; reusing existing web/dist"
elif command -v pnpm >/dev/null 2>&1; then
  echo "==> Building embedded Web workbench"
  make build-web
else
  echo "ERROR: pnpm not found; install pnpm to build web/dist or set SKIP_WEB_BUILD=1 to reuse a prebuilt web/dist" >&2
  exit 1
fi
if [[ ! -f "web/dist/index.html" ]] || [[ ! -d "web/dist/assets" ]]; then
  echo "ERROR: web/dist/index.html (or web/dist/assets) missing; aborting packaging" >&2
  exit 1
fi
if [[ ! -f "assets/icons/AppIcon.icns" ]]; then
  echo "ERROR: assets/icons/AppIcon.icns missing; aborting packaging" >&2
  exit 1
fi
ENTITLEMENTS_PLIST="$(pwd)/scripts/macos-entitlements.plist"
if [[ ! -f "$ENTITLEMENTS_PLIST" ]]; then
  echo "ERROR: scripts/macos-entitlements.plist missing; aborting packaging" >&2
  exit 1
fi

echo "==> Building pure-Go desktop client + bundled runtime (darwin/arm64, version=${VERSION})"
(
  cd desktop
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$LDFLAGS" -o "${APP_DIR}/Contents/MacOS/h8o-client" .
)
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$LDFLAGS" -o "${APP_DIR}/Contents/Resources/bin/h8o-hub" ./cmd/h8o-hub
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$LDFLAGS" -o "${APP_DIR}/Contents/Resources/bin/h8o-runner" ./cmd/h8o-runner
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$LDFLAGS" -o "${APP_DIR}/Contents/Resources/bin/h8o" ./cmd/h8o
BUSD_OUT="${APP_DIR}/Contents/Resources/bin/h8o-busd"
(
  cd busd
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$LDFLAGS" -o "$BUSD_OUT" ./cmd/h8o-busd
)
cp "assets/icons/AppIcon.icns" "${APP_DIR}/Contents/Resources/AppIcon.icns"

cat > "${APP_DIR}/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key>
  <string>en</string>
  <key>CFBundleDisplayName</key>
  <string>hebi8/orbit</string>
  <key>CFBundleExecutable</key>
  <string>h8o-client</string>
  <key>CFBundleIconFile</key>
  <string>AppIcon</string>
  <key>CFBundleIdentifier</key>
  <string>io.github.hebi8.h8o-client</string>
  <key>CFBundleInfoDictionaryVersion</key>
  <string>6.0</string>
  <key>CFBundleName</key>
  <string>hebi8/orbit</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>${CLEAN_VER}</string>
  <key>CFBundleVersion</key>
  <string>${CLEAN_VER}</string>
  <key>LSMinimumSystemVersion</key>
  <string>13.0</string>
  <key>NSHighResolutionCapable</key>
  <true/>
  <key>NSMicrophoneUsageDescription</key>
  <string>hebi8/orbit uses the microphone to dictate text into the composer.</string>
  <key>NSSpeechRecognitionUsageDescription</key>
  <string>hebi8/orbit uses Apple speech recognition to transcribe voice dictation into the composer.</string>
</dict>
</plist>
EOF

# Signing: Developer ID if secrets present, otherwise clean ad-hoc signing.
# When touching the user keychain search list, wrap the short codesign critical
# section in a kernel-managed flock (via /usr/bin/lockf -t 120) on a per-UID lock
# file so SIGKILL automatically releases the lock and notarization waits never block peers.
KEYCHAIN=""
TMP_SECRETS=""
DMG_STAGE=""
KEYCHAIN_LOCK_FILE="/private/tmp/h8o-macos-keychain-$(id -u).lock"

cleanup() {
  if [[ -n "$DMG_STAGE" ]]; then
    rm -rf "$DMG_STAGE"
  fi
  if [[ -n "$KEYCHAIN" ]]; then
    security delete-keychain "$KEYCHAIN" >/dev/null 2>&1 || rm -f "$KEYCHAIN" >/dev/null 2>&1 || true
    KEYCHAIN=""
  fi
  if [[ -n "$TMP_SECRETS" ]]; then
    rm -rf "$TMP_SECRETS" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

run_with_signing_keychain() {
  local mode="$1"
  shift
  H8O_KC="$KEYCHAIN" H8O_KC_PASS="$KC_PASS" H8O_CERT_P12="${TMP_SECRETS}/cert.p12" \
  H8O_CERT_PASS="${APPLE_CERTIFICATE_PASSWORD:-}" H8O_MODE="$mode" TMP_SECRETS="$TMP_SECRETS" \
  /usr/bin/lockf -t 120 "$KEYCHAIN_LOCK_FILE" /bin/bash -c '
    set -euo pipefail
    raw_kcs="$(security list-keychains -d user)"
    orig=()
    while IFS= read -r line; do
      clean="$(printf "%s" "$line" | sed -E "s/^[[:space:]]*\"?//; s/\"?[[:space:]]*$//")"
      # Filter out our current temp keychain and any orphaned h8o-sign temp keychains from prior SIGKILLs
      if [[ -n "$clean" && "$clean" != "$H8O_KC" && "$clean" != */h8o-sign.*/h8o-sign.keychain-db ]]; then
        orig+=("$clean")
      fi
    done <<< "$raw_kcs"

    restore_list() {
      if (( ${#orig[@]} > 0 )); then
        security list-keychains -d user -s "${orig[@]}" >/dev/null 2>&1 || true
      fi
    }
    trap restore_list EXIT

    if [[ "$H8O_MODE" == "init_and_sign_app" ]]; then
      security create-keychain -p "$H8O_KC_PASS" "$H8O_KC"
      security set-keychain-settings -lut 21600 "$H8O_KC"
      security unlock-keychain -p "$H8O_KC_PASS" "$H8O_KC"
      security import "$H8O_CERT_P12" -f pkcs12 -k "$H8O_KC" -P "$H8O_CERT_PASS" -T /usr/bin/codesign
      rm -f "$H8O_CERT_P12"
      security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k "$H8O_KC_PASS" "$H8O_KC" >/dev/null 2>&1 || true
    else
      security unlock-keychain -p "$H8O_KC_PASS" "$H8O_KC"
    fi

    if (( ${#orig[@]} > 0 )); then
      security list-keychains -d user -s "$H8O_KC" "${orig[@]}"
    else
      security list-keychains -d user -s "$H8O_KC"
    fi

    "$@"
  ' _ "$@"
}

sign_app_bundle_inner() {
  local app_dir="$1" kc="$2" ident="${3:-}" entitlements="${4:-}"
  if [[ -z "$ident" ]]; then
    ident="$(security find-identity -v -p codesigning "$kc" \
      | grep '"Developer ID Application: ' | head -n 1 | awk '{print $2}' || true)"
  fi
  if [[ -z "$ident" ]]; then
    echo "ERROR: Imported certificate does not contain a Developer ID Application identity" >&2
    exit 1
  fi
  printf '%s\n' "$ident" > "${TMP_SECRETS}/identity.txt"
  for bin in \
    "${app_dir}/Contents/Resources/bin/h8o-hub" \
    "${app_dir}/Contents/Resources/bin/h8o-runner" \
    "${app_dir}/Contents/Resources/bin/h8o" \
    "${app_dir}/Contents/Resources/bin/h8o-busd"; do
    codesign --force --options runtime --timestamp --keychain "$kc" --sign "$ident" "$bin"
  done
  codesign --force --options runtime --timestamp --entitlements "$entitlements" --keychain "$kc" --sign "$ident" "${app_dir}/Contents/MacOS/h8o-client"
  codesign --force --options runtime --timestamp --entitlements "$entitlements" --keychain "$kc" --sign "$ident" "$app_dir"
  codesign --verify --deep --strict "$app_dir"
}

export -f sign_app_bundle_inner

SIGN_IDENTITY=""
KC_PASS=""
if [[ -n "${APPLE_CERTIFICATE_P12:-}" ]]; then
  echo "==> Importing Developer ID certificate and signing hebi8-Orbit.app"
  TMP_SECRETS="$( (umask 077 && mktemp -d "${SCRATCH_ROOT%/}/h8o-sign.XXXXXX") )"
  chmod 700 "$TMP_SECRETS"
  KEYCHAIN="${TMP_SECRETS}/h8o-sign.keychain-db"
  KC_PASS="$(openssl rand -hex 24)"
  (
    umask 077
    printf '%s' "$APPLE_CERTIFICATE_P12" | base64 --decode > "${TMP_SECRETS}/cert.p12"
  )
  run_with_signing_keychain init_and_sign_app sign_app_bundle_inner "$APP_DIR" "$KEYCHAIN" "${APPLE_SIGNING_IDENTITY:-}" "$ENTITLEMENTS_PLIST"
  SIGN_IDENTITY="$(cat "${TMP_SECRETS}/identity.txt")"
else
  echo "==> Ad-hoc signing hebi8-Orbit.app (no Developer ID secrets configured)"
  for bin in \
    "${APP_DIR}/Contents/Resources/bin/h8o-hub" \
    "${APP_DIR}/Contents/Resources/bin/h8o-runner" \
    "${APP_DIR}/Contents/Resources/bin/h8o" \
    "${APP_DIR}/Contents/Resources/bin/h8o-busd"; do
    codesign --force --sign - "$bin"
  done
  codesign --force --entitlements "$ENTITLEMENTS_PLIST" --sign - "${APP_DIR}/Contents/MacOS/h8o-client"
  codesign --force --entitlements "$ENTITLEMENTS_PLIST" --sign - "$APP_DIR"
fi

ZIP_PATH="${OUT_DIR}/h8o-client-${VERSION}-darwin-arm64.zip"
DMG_PATH="${OUT_DIR}/h8o-client-${VERSION}-darwin-arm64.dmg"

NOTARY_ARGS=()
API_KEY_FILE=""
if [[ -n "$SIGN_IDENTITY" ]]; then
  if [[ -n "${APPLE_API_KEY_P8_BASE64:-}" && -n "${APPLE_API_KEY_ID:-}" && -n "${APPLE_API_ISSUER_ID:-}" ]]; then
    API_KEY_FILE="${TMP_SECRETS}/AuthKey_${APPLE_API_KEY_ID}.p8"
    (
      umask 077
      printf '%s' "$APPLE_API_KEY_P8_BASE64" | base64 --decode > "$API_KEY_FILE"
    )
    chmod 600 "$API_KEY_FILE"
    NOTARY_ARGS=(--key "$API_KEY_FILE" --key-id "$APPLE_API_KEY_ID" --issuer "$APPLE_API_ISSUER_ID")
  elif [[ -n "${APPLE_NOTARY_APPLE_ID:-}" && -n "${APPLE_NOTARY_PASSWORD:-}" && -n "${APPLE_NOTARY_TEAM_ID:-}" ]]; then
    NOTARY_ARGS=(--apple-id "$APPLE_NOTARY_APPLE_ID" --password "$APPLE_NOTARY_PASSWORD" --team-id "$APPLE_NOTARY_TEAM_ID")
  fi
fi

package_app_zip() {
  rm -f "$ZIP_PATH"
  ditto -c -k --norsrc --keepParent "$APP_DIR" "$ZIP_PATH"
}

# Both distribution formats must contain the stapled application.
package_app_zip
if (( ${#NOTARY_ARGS[@]} )); then
  echo "==> Notarizing the signed application"
  xcrun notarytool submit "$ZIP_PATH" "${NOTARY_ARGS[@]}" --wait
  xcrun stapler staple "$APP_DIR"
  xcrun stapler validate "$APP_DIR"
  package_app_zip
fi

DMG_STAGE="$(mktemp -d "${SCRATCH_ROOT%/}/h8o-dmg.XXXXXX")"
ditto "$APP_DIR" "${DMG_STAGE}/hebi8-Orbit.app"
ln -s /Applications "${DMG_STAGE}/Applications"
hdiutil create -volname "hebi8-Orbit" -srcfolder "$DMG_STAGE" -ov -format UDZO "$DMG_PATH"
if [[ -n "$SIGN_IDENTITY" ]]; then
  run_with_signing_keychain sign_dmg codesign --force --timestamp --keychain "$KEYCHAIN" --sign "$SIGN_IDENTITY" "$DMG_PATH"
  security delete-keychain "$KEYCHAIN" >/dev/null 2>&1 || rm -f "$KEYCHAIN" >/dev/null 2>&1 || true
  KEYCHAIN=""
fi
if (( ${#NOTARY_ARGS[@]} )); then
  echo "==> Notarizing the signed disk image"
  xcrun notarytool submit "$DMG_PATH" "${NOTARY_ARGS[@]}" --wait
  xcrun stapler staple "$DMG_PATH"
  xcrun stapler validate "$DMG_PATH"
  if [[ -n "$API_KEY_FILE" ]]; then
    rm -f "$API_KEY_FILE"
  fi
fi

echo "==> Packaged:"
ls -lh "$ZIP_PATH" "$DMG_PATH"

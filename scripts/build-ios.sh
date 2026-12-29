#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
IOS_DIR="$ROOT_DIR/ios"
PROJECT="$IOS_DIR/Orbit.xcodeproj"
SCHEME="Orbit"
MODE="${1:-sim}"
DERIVED_DATA="${IOS_DERIVED_DATA:-/private/tmp/hebi8-orbit-ios-derived}"

require_xcode() {
  if ! command -v xcodebuild >/dev/null 2>&1; then
    echo "error: xcodebuild not found (iOS builds require macOS with Xcode installed)" >&2
    exit 1
  fi
}

generate_project_if_available() {
  if command -v xcodegen >/dev/null 2>&1 && [[ -f "$IOS_DIR/project.yml" ]]; then
    (cd "$IOS_DIR" && xcodegen generate --quiet)
  fi
}

pick_simulator_udid() {
  if [[ -n "${IOS_SIMULATOR_UDID:-}" ]]; then
    printf '%s\n' "$IOS_SIMULATOR_UDID"
    return
  fi
  python3 - <<'PY'
import json
import subprocess
import sys

raw = subprocess.check_output(["xcrun", "simctl", "list", "devices", "available", "-j"], text=True)
data = json.loads(raw)
devices_by_runtime = data.get("devices", {})

candidates = []
for runtime, devices in devices_by_runtime.items():
    if "iOS" not in runtime:
        continue
    for d in devices:
        if not d.get("isAvailable", False):
            continue
        name = d.get("name", "")
        if not name.startswith("iPhone"):
            continue
        booted = 1 if d.get("state") == "Booted" else 0
        candidates.append((booted, runtime, name, d["udid"]))

if not candidates:
    sys.exit(1)

candidates.sort(key=lambda item: (item[0], item[1], item[2]), reverse=True)
print(candidates[0][3])
PY
}

require_xcode
mkdir -p "$DERIVED_DATA"

case "$MODE" in
  sim)
    generate_project_if_available
    xcodebuild \
      -project "$PROJECT" \
      -scheme "$SCHEME" \
      -configuration Debug \
      -destination "generic/platform=iOS Simulator" \
      -derivedDataPath "$DERIVED_DATA" \
      CODE_SIGNING_ALLOWED=NO \
      build
    ;;
  test)
    generate_project_if_available
    if [[ -n "${IOS_DESTINATION:-}" ]]; then
      DEST="$IOS_DESTINATION"
    else
      SIM_UDID="$(pick_simulator_udid)" || {
        echo "error: no available iPhone simulator found (install an iOS Simulator runtime in Xcode)" >&2
        exit 1
      }
      DEST="platform=iOS Simulator,id=$SIM_UDID"
    fi
    xcodebuild \
      -project "$PROJECT" \
      -scheme "$SCHEME" \
      -configuration Debug \
      -destination "$DEST" \
      -derivedDataPath "$DERIVED_DATA" \
      CODE_SIGNING_ALLOWED=NO \
      test
    ;;
  device)
    if [[ ! -f "$IOS_DIR/Local.xcconfig" ]]; then
      echo "error: $IOS_DIR/Local.xcconfig not found." >&2
      echo "Copy ios/Local.xcconfig.example to ios/Local.xcconfig and set DEVELOPMENT_TEAM before building for a device." >&2
      exit 1
    fi
    generate_project_if_available
    DEVICE_ID="${2:-${IOS_DEVICE_ID:-}}"
    CONFIGURATION="${IOS_CONFIGURATION:-Release}"
    DEST="generic/platform=iOS"
    if [[ -n "$DEVICE_ID" ]]; then
      DEST="platform=iOS,id=$DEVICE_ID"
    fi
    xcodebuild \
      -project "$PROJECT" \
      -scheme "$SCHEME" \
      -configuration "$CONFIGURATION" \
      -destination "$DEST" \
      -derivedDataPath "$DERIVED_DATA" \
      -allowProvisioningUpdates \
      build
    APP_PATH="$DERIVED_DATA/Build/Products/${CONFIGURATION}-iphoneos/Orbit.app"
    if [[ -n "$DEVICE_ID" && -d "$APP_PATH" ]]; then
      xcrun devicectl device install app --device "$DEVICE_ID" "$APP_PATH"
    else
      echo "Built signed device app at: $APP_PATH"
    fi
    ;;
  *)
    echo "Usage: $0 [sim|test|device [device-udid]]" >&2
    exit 2
    ;;
esac

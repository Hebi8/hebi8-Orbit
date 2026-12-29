# `ios/` — Native iOS Companion Shell (`Orbit`)

Thin zero-dependency SwiftUI + `WKWebView` iOS companion shell (iOS 16.0+, iPhone & iPad universal) that wraps the existing `web/` mobile UI so OS microphone permission persists across cold starts and Voice Mode stays alive when locked or backgrounded.

- Keep all Go targets (`make build`, `make build-desktop`, `make test`) 100% pure Go (`CGO_ENABLED=0`) with zero Xcode/Swift dependency. iOS targets (`make build-ios-sim`, `make test-ios`, `scripts/build-ios.sh`) are strictly opt-in on macOS with Xcode.
- Zero third-party Swift/SPM/CocoaPods dependencies; use Apple system frameworks only (`SwiftUI`, `WebKit`, `AVFAudio`, `UIKit`).
- Regenerate `ios/Orbit.xcodeproj` with `cd ios && xcodegen generate` whenever editing `ios/project.yml` or adding Swift files.

## Contracts & Redlines

- **Reuse `web/` mobile UI**: Native SwiftUI is strictly limited to the Hub setup/switch screen (`HubSetupView.swift`) and the offline load-error overlay (`OrbitApp.swift`). Never duplicate workbench screens in SwiftUI.
- **Persistent Mic Permission & On-Demand Audio Session**:
  - `WKUIDelegate` auto-grants `requestMediaCapturePermissionFor` **only** when `HubConnectionParser.matchesHubOrigin` matches the configured Hub URL; all other origins are denied.
  - `UIBackgroundModes: [audio]` keeps active Voice Mode calls alive in the background. Idle app launch MUST NOT call `AVAudioSession.setActive(true)` or interrupt background music; `AudioSessionCoordinator` activates `.playAndRecord` (`[.defaultToSpeaker, .allowBluetooth, .allowBluetoothA2DP, .mixWithOthers]`) on demand when media capture is requested and overrides to `.speaker` only when active output routes exclusively to `.builtInReceiver`.
- **Shell Isolation (`isIosShell()` vs `isDesktopShell()`)**:
  - Inject `window.__ORBIT_IOS_SHELL__ = true` (`atDocumentStart`, `forMainFrameOnly: true`) and expose the `orbitIos` message handler (via a weak proxy to prevent retain cycles, validating `frameInfo.isMainFrame` and Hub origin).
  - `isDesktopShell()` MUST remain `false` on iOS so desktop window chrome, `/api/local-speech/status`, and the desktop updater never run.
- **External Links & Passkey Guard**:
  - Never run WebAuthn inside `WKWebView`; open `/arm` and `/arm/*` Passkey paths and external links (`navigationType == .linkActivated` or `target="_blank"` outside the Hub origin) via `UIApplication.shared.open`.
- **Public-Repo Signing Hygiene**:
  - Keep `DEVELOPMENT_TEAM =` empty and `PRODUCT_BUNDLE_IDENTIFIER = io.github.hebi8.orbit-ios` in tracked files (`ios/Base.xcconfig`, `ios/Orbit.xcodeproj`). Place real Apple Team IDs strictly in gitignored `ios/Local.xcconfig`.

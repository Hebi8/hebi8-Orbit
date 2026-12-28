# `desktop/` — Pure-Go Desktop Shell (`h8o-client`)

Thin pure-Go (`CGO_ENABLED=0`) desktop client built on `github.com/egoist/mygo` (`WKWebView` / `WebKitGTK` / `WebView2`) inside an independent Go module (`desktop/go.mod`). Read root [../FOCUS.md](../FOCUS.md) and [../AGENTS.md](../AGENTS.md) first, and open the matching L2 specification below before changing startup, windowing, or update behavior.

- Verify changes with `make test-desktop` (`go vet + go test -race ./...` inside `desktop/`), `make build-desktop`, and `make check-test-health`.
- Keep `CGO_ENABLED=0` across `darwin`, `linux`, and `windows` targets (`-H=windowsgui` on Windows).

## 1. Local-First Desktop Contracts & WebView Redlines

- **Loopback Gateway & Zero-Input Local Runtime**: Default startup attaches to or launches a managed local `h8o-hub` / `h8o-runner` over `127.0.0.1` (`desktop/managed.go`, `desktop/loopback_gateway.go`), exchanging a one-time handoff code without prompting for URLs or tokens and persisting gateway metadata atomically.
- **Authoritative Local Identity & Direct IDE Handoff**: Inject authoritative local client/runner identity into the workbench runtime so same-machine sessions open local filesystem paths directly via native editor deep links/binaries (`cursor://`, `vscode://`, `zed://`, `antigravity://`), rewriting to `~/.ssh/config` Remote-SSH URIs strictly for genuinely remote machines.
- **OS Native Notifications Only**: Deliver subscribed-session alerts (`Say`, visible `Detail`/`Response`, blocking `Approval` / `Elicitation`) exclusively via OS native notifications (`mygo.NewNotification`), revoking/replacing notifications immediately when approvals resolve or cancel, with zero duplicate in-WebView toast overlays. Keep `PageOptions.BackgroundThrottling: mygo.ThrottlingOff` on the main workbench window (`resolveDesktopMainWindowOptions`) so background SSE delivery and subscribed notifications are not throttled when minimized or occluded.
- **Hidden-Inset Window Chrome & Pop-Out Allowlist**: Use `mygo.TitleBarHiddenInset`, native launch colors `light-dark(#f6f8fb, #10141c)`, and default disabled `PageOptions.ZoomControl`. Keep native window controls and drag regions unobstructed (`38px` minimum chrome height; `76px + 12px` left clearance on macOS; right-side control insets on Windows/Linux). Same-origin `#/surface/<taskId>/<surfaceRef>` pop-outs open in native hidden-inset `mygo` windows (`resolveDesktopSurfaceWindowOptions` in `desktop/webview_helpers.go`) with standard background throttling; non-surface and cross-origin URLs open externally.
- **macOS `.app` Bundle Integrity**: Inside a signed `.app` bundle (detected via canonical `filepath.EvalSymlinks`), self-update and fleet update must replace the complete `.app` bundle and never overwrite inner binaries in place.
- **Embedded `WKWebView` Hard Redlines**:
  - **Never call WebAuthn (`navigator.credentials`)** inside the embedded third-party `WKWebView` (lacks browser-private entitlements and AASA domain binding; route Passkey setup/elevation externally when needed).
  - **Never reparent `<iframe>` DOM nodes** (`moveBefore` / `appendChild` across containers reloads iframe scripts in WebKit).

## 2. Mandatory Step-In Specification Routing & Canonical Files

| Task / Surface Area | Required L2 Specification (`docs/active/`) | Canonical `desktop/` Files |
|---|---|---|
| Zero-input startup, `hub.lock` attach, `/api/auth/handoff`, local speech/helper loopback proxy | [onboarding-and-machine-setup.md](../docs/active/architecture/onboarding-and-machine-setup.md) & [voice-input-and-asr-plugin-spec.md](../docs/active/ux/voice-input-and-asr-plugin-spec.md) | `main.go`, `managed.go`, `loopback_gateway.go` |
| Window chrome, traffic-light insets, orbital phases, native notification bridge | [ade-a1-visual-and-preview-spec.md](../docs/active/ux/ade-a1-visual-and-preview-spec.md) & [subsession-ux-v4-spec.md](../docs/active/ux/subsession-ux-v4-spec.md) | `main.go`, `webview_helpers.go` |
| `#/surface/<taskId>/<ref>` interactive HTML pop-out window policy | [interactive-html-surface-spec.md](../docs/active/ux/interactive-html-surface-spec.md) | `webview_helpers.go`, `webview_helpers_test.go` |
| Coordinated desktop + fleet updates & signed macOS `.app` bundle replacement | [fleet-update.md](../docs/active/architecture/fleet-update.md) | `managed.go`, `scripts/package-mac-app.sh` |

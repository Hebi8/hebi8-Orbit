# `desktop/` — Pure-Go Desktop Shell (`h8o-client`)

Thin pure-Go (`CGO_ENABLED=0`) desktop client built on `github.com/egoist/mygo` (`WKWebView` / `WebKitGTK` / `WebView2`) inside an independent Go module (`desktop/go.mod`). Read root [../FOCUS.md](../FOCUS.md) and [../AGENTS.md](../AGENTS.md) before modifying desktop behavior.

- Verify changes with `make test-desktop` (`go vet + go test -race ./...` inside `desktop/`) and `make build-desktop`.
- Keep `CGO_ENABLED=0` across `darwin`, `linux`, and `windows` targets (`-H=windowsgui` on Windows).

## Local-First Desktop Contracts

- **Loopback Gateway & Managed Local Runtime**: Default startup runs zero-input against the local loopback gateway (`127.0.0.1`) with managed local `h8o-hub` / `h8o-runner`, persisting gateway metadata atomically.
- **Authoritative Local Identity Injection**: Inject authoritative local client/runner identity into the workbench runtime so same-machine sessions are recognized deterministically without fragile remote hostname inference.
- **Direct Local IDE Handoff vs Remote SSH**: When the session workspace lives on the same machine as `h8o-client`, open local filesystem paths directly via native editor deep links or binaries (`cursor://`, `vscode://`, `zed://`, `antigravity://`). Rewrite to `~/.ssh/config` Remote-SSH URIs strictly when targeting a genuinely remote machine.
- **OS Native Notifications Only**: Deliver subscribed-session alerts (`Say`, non-Say `Response`, blocking `Approval` / `Elicitation`) exclusively through OS native notifications (`mygo.NewNotification`), supporting notification replacement/revocation when approvals are decided or cancelled, with zero duplicate in-WebView toast panels.
- **Hidden-Inset Window Chrome**: Use `mygo.TitleBarHiddenInset` and native launch background `light-dark(#f6f8fb, #10141c)` (see [A1 visual spec](../docs/active/ux/ade-a1-visual-and-preview-spec.md)). Keep native window controls and drag regions unobstructed (`38px` minimum chrome height; `76px` default + `12px` left clearance on macOS; honor right-side control insets on Windows/Linux). User-initiated same-origin `#/surface/<taskId>/<surfaceRef>` pop-outs open in a native hidden-inset `mygo` window (`resolveDesktopSurfaceWindowOptions`), while non-surface and external URLs keep opening externally.
- **macOS `.app` Bundle Integrity**: Inside a signed `.app` bundle (detected via canonical `filepath.EvalSymlinks`), self-update and fleet update replace the complete `.app` bundle and never overwrite individual inner binaries in place (see [fleet-update.md](../docs/active/architecture/fleet-update.md)).

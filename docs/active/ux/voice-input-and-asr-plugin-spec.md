# Voice Input, Pure-Go Native Speech Engine & ASR Plugin Specification

This document specifies the cleanroom voice dictation architecture across `hebi8-Orbit`: the zero-CGO (`purego/objc`) macOS native speech engine, the unified `h8o speech` CLI, Hub network-wide transcription and post-dictation polish APIs, the desktop shell loopback bridge, and non-invasive cross-session frontend dictation.

## 1. Design Boundaries

- **Pure Go (`CGO_ENABLED=0`) everywhere**: Native macOS speech recognition uses `github.com/ebitengine/purego` and `purego/objc` inside `internal/speech/` (`//go:build darwin` + `!darwin` stubs). No standalone helper binary, no `.swift` sources, and no `swiftc` dependency exist anywhere in the repository. All Go binaries (`h8o-hub`, `h8o-runner`, `h8o`, `h8o-busd`, `h8o-client`) cross-compile cleanly with `CGO_ENABLED=0` across `darwin/arm64`, `darwin/amd64`, `linux/amd64`, and `windows/amd64`.
- **Audio terminates at the Composer draft boundary**: Voice dictation produces plain text written into the originating Composer draft (`composerDrafts` / controlled textarea). Raw audio is never attached to task prompts, pending inputs, or Runner frames, and no correction corpus endpoint exists.
- **Zero bundled models**: The Hub and desktop client ship no ML weights. Native mode leverages Apple Speech on macOS (both in-process on `h8o-client` / `h8o` CLI and as a network-wide Hub fallback when `h8o-hub` runs on macOS); external mode forwards to any user-configured OpenAI-compatible ASR/LLM service (local Whisper/MLX/Ollama or remote API).

## 2. Pure-Go Native Speech Engine (`internal/speech/`)

### 2.1 Capability Probe & TCC Safety

- `ProbeStatus() Status` loads `Foundation`, `AVFAudio`, `AVFoundation`, and `Speech` once via `purego.Dlopen` and checks `SFSpeechRecognizer` / `AVAudioEngine` class presence without triggering any TCC authorization prompt.
- macOS TCC crash guard:
  - Authorization status `3` (`Authorized`) runs immediately even without an app bundle `Info.plist`.
  - Authorization status `1` / `2` (`Denied` / `Restricted`) returns typed `ErrNotAllowed`.
  - Authorization status `0` (`NotDetermined`) calls `requestAuthorization:` / `requestAccessForMediaType:completionHandler:` **only** when `AllowAuthPrompt == true` **and** `NSBundle.mainBundle` contains `NSSpeechRecognitionUsageDescription` / `NSMicrophoneUsageDescription`. Otherwise it fails cleanly with `ErrNotAllowed` so headless processes (such as `h8o-hub` or bare CLI binaries) never trigger macOS TCC `SIGABRT`.

### 2.2 ObjC ABI, Memory Hygiene & Concurrency

- `double`-returning ObjC selectors (such as `AVAudioFormat.sampleRate`) use `objc.Send[float64]`; `BOOL` returns use typed `bool` dispatch.
- Every ObjC scope, audio tap callback, and recognition result handler locks the calling goroutine to its OS thread (`runtime.LockOSThread`) across `objc_autoreleasePoolPush` / `objc_autoreleasePoolPop`. All `objc.Block` handles and owned ObjC objects are explicitly released on teardown.
- `SFSpeechRecognizer` always uses a dedicated serial background `NSOperationQueue` (`setQueue:`) so CLI commands and Hub HTTP goroutines never deadlock on `NSOperationQueue.mainQueue`.
- `TranscribeWAVBytes` writes a private `0600` temporary `.wav` file, sanitizes `contextualStrings` (`<= 60` terms, `<= 128` runes each), prefers on-device recognition when supported, and automatically retries once with `requiresOnDeviceRecognition = false` if on-device fails without output.
- `StartLiveStream` and `Manager` strictly serialize microphone ownership across generations in-process:
  - At most one microphone stream is alive at any moment.
  - `Stop` and `Cancel` requests arriving during asynchronous startup are retained and applied as soon as startup settles.
  - `listening` is emitted only after permissions pass and `AVAudioEngine.startAndReturnError:` succeeds.
  - Multi-channel RMS metering supports interleaved and non-interleaved `float` / `int16` / `int32` PCM buffers (~15 Hz `level` events).
  - A `1.5s` zero-frame / silent-peak (`< 1e-6`) watchdog performs one `removeTapOnBus:0` + `engine.stop`/`reset`/`start` self-heal (`fallback: zero_frames_reset`) and emits `error: audio-capture` if silence persists another `1.5s`.
  - `Stop()` removes the tap, stops the engine, calls `endAudio`, waits up to `1.2s` for finalization, and flushes any residual unfinalized segment as `isFinal: true` before emitting `ended`.

## 3. Unified CLI (`h8o speech`)

| Command | Behavior |
|---|---|
| `h8o speech status [--hub <url>] [--json]` | Prints local `speech.ProbeStatus()` and Hub `/api/settings/voice` summary (gracefully displays local status if Hub is offline). |
| `h8o speech transcribe <file \| -> [--lang zh-CN] [--prompt "..."] [--local] [--no-polish] [--json]` | Accepts a file path or `-` (stdin, max `25 MiB`). Defaults to Hub `POST /api/audio/transcribe` (followed by `POST /api/audio/polish` when `polishEnabled` is true and `--no-polish` is omitted), automatically falling back to local native speech when the Hub is unreachable and local speech is available. `--local` runs purely locally. |
| `h8o speech listen [--lang zh-CN] [--prompt "..."] [--ndjson]` (alias `stream`) | Streams local microphone dictation via `speech.Manager`. `--ndjson` writes NDJSON events to stdout and accepts `stop` / `cancel` (or EOF) on stdin. Interactive mode prints status to stderr, stops gracefully on Enter or `SIGINT`, and writes the final transcript to stdout. |
| `h8o speech config [flags] [--json]` | Reads (`GET`) or partially updates (`PATCH`) Hub `/api/settings/voice` (`--provider`, `--endpoint`, `--model`, `--api-key`, `--clear-api-key`, `--vocab`, `--polish on\|off`, `--polish-endpoint`, `--polish-model`). |

## 4. Hub & Desktop APIs

### 4.1 Protocol & Persistence (`hub_settings`)

- Persisted under `hub_settings.key = 'voice_settings'` using atomic `BEGIN IMMEDIATE` transactions.
- `VoiceSettingsView` (also embedded on `BootstrapResponse.voiceSettings`):
  - `provider`: `"native" | "external"` (default `"native"`)
  - `hubNativeAvailable`: dynamic runtime probe from `speech.ProbeStatus().Available`
  - `endpointUrl`, `model`, `hasApiKey` (plaintext `apiKey` is never returned or logged), `customVocabulary`
  - `polishEnabled` (default `false`), `polishEndpointUrl`, `polishModel`
- `PATCH /api/settings/voice` preserves stored `apiKey` when omitted (`nil`), clears it when `""`, validates `http://` / `https://` URLs (permitting `127.0.0.1` / `localhost` / LAN), and enforces worker-bound `ock_` token denial (`403 ERR_WORKER_RESTRICTED`).

### 4.2 Transcription & Unified Polish

- `POST /api/audio/transcribe` (`multipart/form-data`, `file <= 25 MiB` else `413 ERR_AUDIO_TOO_LARGE`, optional `language`, `prompt`, `provider`):
  - `external`: forwards to OpenAI-compatible `/v1/audio/transcriptions` with Bearer auth and redacts `apiKey` from both upstream errors and `200 OK` responses.
  - `native`: executes `speech.TranscribeWAVBytes` directly on a macOS Hub (`AllowAuthPrompt: false`), enabling zero-config network-wide dictation for Linux nodes and browsers without Web Speech API.
- `POST /api/audio/polish` (`{"text", "context"}`, `text <= 8000` runes):
  - Uses `polishEndpointUrl` or derives same-origin `/v1/chat/completions` from `endpointUrl`. Stored `apiKey` is bound to the exact origin (`scheme + host + port`) it was configured against (never leaking a previously saved ASR key to a distinct Polish origin after clearing `endpointUrl`, and stripping `Authorization` across any cross-origin or cross-port HTTP redirect).
  - Defaults an empty `polishModel` directly to `gpt-4o-mini` (never reusing the ASR `model`), redacts `apiKey` from both error and `200 OK` responses, and runs at `temperature: 0` strictly for homophone/code-term correction, spoken self-correction collapse, and filler removal without answering, expanding, or translating.

### 4.3 Desktop Loopback Speech Bridge (`h8o-client`)

- `/api/local-speech/{status,start,stop,cancel}` is served directly in-process on both `LoopbackGateway` and the setup helper server via a shared `*speech.Manager` (`AllowAuthPrompt: true`).
- Enforces same-origin + gateway cookie (or desktop helper origin allowlist), and requires `X-Orbit-Request: 1` + `Content-Type: application/json` on all `POST` requests.
- Window close and gateway shutdown cancel active dictation cleanly.
- `scripts/package-mac-app.sh` writes `NSMicrophoneUsageDescription` and `NSSpeechRecognitionUsageDescription` into `Info.plist`.

## 5. Frontend Cross-Session Dictation & Settings UX

- **Engine priority & true state machine (`idle | starting | listening | stopping | transcribing | polishing`)**:
  - Activating the mic button or `Cmd/Ctrl+Shift+V` enters `starting` (spinner, cancellable via button or `Esc`) and transitions to `listening` only once the desktop `listening` frame, `audioRecorder`, or `SpeechRecognition.start()` succeeds.
  - `?preview=1` runs purely in-memory with zero microphone, `SpeechRecognition`, or network access.
  - `desktopSpeech.ts` probes `/api/local-speech/status` **only** when `hasDesktopLoopbackGateway()` is true outside preview mode (plain browsers hitting a `127.0.0.1` Hub never incur a 404).
  - `native` routing order: (1) desktop native streaming, (2) WebKit `SpeechRecognition` with per-index segment preservation, (3) network-wide Hub native WAV fallback when `hubNativeAvailable` is true.
  - `external` routing uses `audioRecorder.ts` (16 kHz mono WAV + `1.5s` watchdog bare-mic fallback + 3-stage `voiceDsp.ts`) -> `POST /api/audio/transcribe`.
  - Unified post-dictation `Polish` runs for both `native` and `external` when `polishEnabled` is true and an endpoint is configured or derivable, keeping raw text intact if polish fails.
- **Cross-session & visual invariants**:
  - Switching sessions preserves active dictation on scopes backed by `persistentDraftKey`, writing back to `composerDrafts` without adding any microphone indicator to the single-slot Sidebar `StatusMark`.
  - Starting the mic in another session never preempts or rolls back a dictation that is already `stopping` / `transcribing` / `polishing`, and gracefully finishes an active `listening` session before starting the new one.
  - Manually editing the draft while an async WAV transcription is pending preserves manual edits and inserts the completed transcript safely rather than dropping it.
  - Loading-state `disabled` transitions do not cancel active background dictation.
  - `Settings -> 常规 -> 语言与语音` exposes language selection, engine switch (`系统原生` / `外置兼容服务`), external endpoint/model/API key form, custom vocabulary, and one real global `听写文本纠偏 (Polish)` toggle with optional endpoint/model fields.

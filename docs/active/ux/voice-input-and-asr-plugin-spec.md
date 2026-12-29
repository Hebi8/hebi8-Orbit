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
  - `Settings -> 常规 -> 语言与语音` exposes language selection, engine switch (`系统原生` / `外置兼容服务`), external endpoint/model/API key form, custom vocabulary, one global `听写文本纠偏 (Polish)` toggle with optional endpoint/model fields, and a flat `语音播报与纯语音模式 (TTS)` section (enable toggle, spoken language selector, external TTS endpoint URL, model, and voice identifier).

## 6. Claude Duet Pure Voice Mode & Full-Duplex v2 Contract

### 6.1 Zero-Schema Bilingual Protocol, Effort Clamp & `bus_say.spoken`

- **Zero new SQLite tables, columns, or MCP tools**:
  - The existing `bus_say` MCP tool accepts an optional `spoken` string (valid only for `to="user"`, trimmed and capped at `4000` runes). When provided, `protocol.SayPayload` persists `"spoken"` inside `events.payload_json` across both live Hub ingestion and Category A Runner local SQLite outbox fallback. A non-empty `spoken` value prevents `handleRunnerDelegateBusSay` from taking the single-emoji reverse-reaction shortcut.
  - Voice-initiated turns carry `voiceMode: true` on `CreateTaskRequest` and `FollowupTaskRequest` (plus optional `voiceInterrupt: { eventId, heardBody, heardSpoken? }` on `FollowupTaskRequest`), stored inside existing `attempts.trigger_payload_json` and `task_pending_inputs.payload_json`, and projected onto `AttemptView.voiceMode` and `InTurnInput.voiceMode` while keeping user bubble text 100% unmodified.
  - **Full-duplex micro-beats & downward-only temporary `medium` effort clamp**:
    - When an attempt is a human-present turn (`human_present` or `hebi8_human`) with `voiceMode == true`, the scheduler appends micro-beat guidance to `<turn_presence>` and `SystemPromptAppend` (`<=15`-char reflex `bus_say` before tool calls, 1–2 short spoken sentences per bubble targeting `<=45` CJK/Japanese chars or `<=25` English words without code blocks/tables, bilingual `body` + `spoken` instructions when `ttsSpokenLang` differs from written language), covered by `maxTurnPresenceReserveUnits()`.
    - For non-`agy` (`claude` / `codex`) non-rollover `voiceMode == true` human turns whose configured effort is default/empty or higher than `medium` (`high`, `xhigh`, `max`), Hub sets `AttemptDispatchFrame.TemporaryThoughtLevel = "medium"` without mutating `DesiredConfig` or ever raising an explicit `low`/`minimal`/`none`/`off`/`fast` effort; Runner applies and restores it per attempt. `AdapterAgy` strictly keeps `TemporaryThoughtLevel == ""` in Voice Mode to avoid rewriting the Gemini `<system>` header line and busting Prefix KV Cache.
  - **Idempotent `voice_prewarm` silent Standby (`POST /api/tasks/{taskId}/voice-prewarm`)**:
    - `protocol.TriggerVoicePrewarm` (`"voice_prewarm"`) is registered in `AllTriggerKinds` (with automatic SQLite `attempts` `CHECK` rebuild migration for existing v7 databases).
    - Rejects archived tasks (`409 ERR_TASK_ARCHIVED`) and worker-bound `ock_` tokens (`403 ERR_WORKER_RESTRICTED`). Idempotently returns `200 OK {ok: true, prewarmed: false, attemptId}` when the task already has an active attempt, queued `task_pending_inputs`, an active predecessor `after_task_id` wait, a prior `needs_verification` attempt, or routes to `manual`/`ssh_deploy`.
    - On clean idle tasks, preserves sticky `machineId`/`partId`/`locationId`/`isolation`, creates a `TriggerVoicePrewarm` attempt with `Prompt: ""` and `TriggerPayload: {"voiceMode": true, "voicePrewarm": true}`, and dispatches an internal standby prompt (explicitly excluded from `allowGoalFallback` so prior `task.Goal` never replays) instructing the model to skip `bus_say`/business tools and enter `bus_read(wait_ms=45000)` immediately (outputting only `Done.` if `bus_read` returns empty).
    - **Four zero-ghost contracts**:
      1. *Presence & Hebi8 hygiene*: `applyInitiator` classifies `TriggerVoicePrewarm` as `ActorHuman` so `ResolveTurnPresenceMode` returns `human_present` / `hebi8_human` (never zeroed by `isStandbyBlockedPresenceMode`); empty `Prompt` skips `task_context_inputs`, `isHumanInitiatedHebi8Attempt` skips premature Hebi8 unread inbox consumption, and empty succeeded attempts (`pr == ""`) never falsely mark pending Hebi8 fold openings delivered.
      2. *Empty prompt hidden + primary bubble promotion*: `Turn.tsx` suppresses the top empty `.it.u` bubble on `voice_prewarm` turns, and `Segments.tsx` promotes the first `inTurnInputs[0]` to a primary `.it.u` user bubble (without `.u-injected` / `· 已并入`), keeping subsequent `inTurnInputs[1+]` as `.u-injected`.
      3. *`<4`-char `ignore` reuse + non-destructive empty-shell release & hide*: Empty or `<4`-char `ignore` transcripts retain the live prewarm Standby for the next utterance. Mute (`toggleMute` -> `muted=true`) and hangup (`stop(true)`) fire `POST /api/tasks/{taskId}/voice-interrupt` with `{releaseStandby: true}`; Hub atomically releases empty prewarm shells via `Store.ReleaseEmptyVoicePrewarmAttempt` (`cancel_reason_kind = "prewarm_release"`, verifying zero consumed/queued inputs, zero `bus_say`, and zero deliveries/folder changes/approvals inside one write transaction), cancelling only the unused attempt while restoring the task's prior idle state without emitting `task.cancelled`, cascading to pipelines/review gates, or stopping its `h8o-busd` mailbox (falling back to `closeBusReadStandby` when the turn is no longer empty). Silent natural `Done.` timeouts on empty `voice_prewarm` shells likewise skip `human.notify` and participated-summary updates. `SessionConversation.tsx` and `Turn.tsx` hide empty `voice_prewarm` shells (whether live, `cancelled`, or `Done.`-only `succeeded`) completely from the timeline and `Minimap`.
      4. *`inject`-first voice submission*: `Composer.tsx` submits voice utterances with `canInjectInTurn ? 'inject' : (busy ? 'steer' : 'queue')`, and Hub `followupTaskInternal` automatically promotes bus-mirror-eligible `voiceMode` `queue` follow-ups arriving on an active non-cancelling `TriggerVoicePrewarm` attempt into `FollowupModeInject` so prewarm Standby is woken rather than closed.
  - **`editOf`-backed barge-in truncation & LLM context sync**:
    - `POST /api/tasks/{taskId}/voice-interrupt` (`VoiceInterruptRequest`) and bundled `FollowupTaskRequest.voiceInterrupt` call `Store.RecordBusSayToUserInterrupt`, appending an `acp.message_batch` revision (`actorKind="human"`, `actorId="voice_interrupt"`, `editOf=<rootEventId>`, `interrupted=true`) that preserves the target bubble's latest `phase` (`final_answer`) and `replyTo`, supports deterministic idempotent replay, and **never** calls `advanceHumanNotifyTx` (zero unread OS notifications back to the human).
    - Hub injects a compact 1-line `[Voice barge-in: user interrupted your previous Say after hearing: "<heardBody>" ...]` context prefix strictly into LLM-facing prompts — across idle/next-turn/steer/fork dispatch (`buildAttemptDispatchFrameWithMeta`) and all three in-turn `inject` paths (AGY `/api/runner/in-turn/drain`, native `_session/steering` via `AttemptInjectFrame.PromptBody` while keeping `AttemptInjectFrame.Body` and outbox `attempt.input_injected` clean, and `bus_read` mirrors while keeping `receipt.BodySHA256` hashed against the raw user body).

### 6.2 Hub `POST /api/audio/speech` Thin Proxy & CLI

- `VoiceSettingsView` / `UpdateVoiceSettingsRequest` / `hub_settings.key='voice_settings'` extend with `ttsEnabled`, `ttsEndpointUrl`, `ttsModel`, `ttsVoice`, and `ttsSpokenLang` (`""` follow written language, `"ja-JP"`, `"zh-CN"`, `"en-US"`).
- `POST /api/audio/speech` accepts `AudioSpeechRequest` (`input` `1..4000` runes, optional `voice`, `model`, `instructions`, `speed` in `0.25..4.0`), resolves `ttsEndpointUrl` (normalizing `/v1/audio/speech` or deriving same-origin `/v1/audio/speech` from `endpointUrl` when `provider == "external"`, else returning `400 ERR_TTS_NOT_CONFIGURED`), enforces `shouldSendAPIKeyToOrigin`, `resolveBoundAPIKeyOrigin`, cross-origin redirect `Authorization` stripping, `redactSecret`, `25 MiB` audio cap, and worker `ock_` token denial (`403 ERR_WORKER_RESTRICTED`).
- `h8o speech status` and `h8o speech config` support `--tts on|off`, `--tts-endpoint`, `--tts-model`, `--tts-voice`, and `--tts-lang`.

### 6.3 Frontend Full-Duplex Audio, Preemption & Barge-In Truncation (`voiceCall.ts`)

- **Bilingual `Say` & User Voice Bubbles**:
  - Assistant `Say` bubbles carrying `spoken`, belonging to a `voiceMode` attempt, or currently speaking render an inline leading `AudioLines` (`·|·`) playback toggle (subtle `.is-speaking` pulse when active). When `spoken` differs from written `body`, a trailing circular `⌄ / ⌃` disclosure (`aria-expanded`, collapsed by default) expands a `1px` hairline divider and muted spoken subtitle (`.say-spoken-sub`) inside the same bubble.
  - Truncated `bus_say` revisions (`interrupted: true`) fold in place via `editOf` onto the root bubble with `data-interrupted="true"` and render ` · 已打断` (instead of ` · 已编辑`) in `.say-msg-time`. `extractBusReplyCandidates` folds `editOf` revisions onto root `origEventId` so `VoiceCallController` never re-speaks edited or interrupted bubbles.
  - User `.it.u`, `.u-injected`, and queued `.qb` bubbles originated from Voice Mode render an inline `·|·` waveform glyph (`data-voice-origin="true"`).
- **Pure Voice / Duet Mode (`web/src/lib/voiceCall.ts` + `web/src/lib/voice/{earcons,ttsPlayback,vadEngine,speechText}.ts`)**:
  - Exposed via a matching `AudioLines` icon button beside `VoiceInputButton` in `.cfoot-acts` — zero idle DOM overhead so main session and split child drawer `Composer` maintain `Δtop=0px / Δheight=0px`. Mutually exclusive with `voiceDictationController` microphone ownership.
  - **Call-start warm-page keepalive & `150ms` voice prewarm**: On non-preview `start()`, fires `AbortSignal`-bound fire-and-forget warmup probes against configured external TTS (`'はい。'`, discarding the Blob) and external ASR (`0.16s` silent 16 kHz WAV, discarding text) with all errors silently swallowed (zero error toasts) and aborted immediately on `stop()`. While `listening`, unmuted, and idle (`!isBusy()`), continuous active speech reaching `>= 150ms` (`>= 2400` samples / `19` hops at 16 kHz, or PTT held `>= 150ms`) fires one idempotent `POST /api/tasks/{taskId}/voice-prewarm` (zero speculative audio or partial text sent).
  - Active call bar (`.voice-call-bar`) renders real-time level metering, phase label (`倾听中` / `识别中` / `思考中` / `播报中`), an inline high-context `/compact` trigger (`>= 250k` tokens, strictly inside `.voice-call-bar` so zero vertical page space is consumed outside Voice Mode), `免手按 (VAD)` / `按住空格 (PTT)` toggle, mute, and hangup (`Esc` or route/unmount teardown, surfacing a clear toast when route navigation auto-ends an active call or when external TTS falls back to browser speech).
  - **Low-stimulus WebAudio earcons (`web/src/lib/voice/earcons.ts`)**: zero static audio files, skipped in `?preview=1`. Valid committed utterances (`send` / `stop_tts`) play a soft micro-chime (`~75ms`, peak gain `<= 0.035`); while `phase === 'thinking'` with no `bus_say` arriving for `> 2200ms`, a soft low-frequency breath pulse (`gain <= 0.02`, `~60ms`) repeats every `4000ms` and cancels immediately on `speaking`, `bargeIn`, user speech, task idle, or `stop()`.
  - **Tightened VAD (`540ms`), `22`-char lead-in TTS chunking & intra-turn progress preemption (`web/src/lib/voice/{vadEngine,speechText,ttsPlayback}.ts`)**: `VoiceVadEngine` commits utterances after `540ms` silence (`68` hops = `544ms`). `splitSpokenSentences` splits Chunk 0 at the first sentence end or natural clause boundary (`>= 10` chars, capped at `22` chars) for sub-second first audio and caps subsequent chunks at `64` chars with next-chunk prefetch. When a newer `bus_say` arrives while speaking, unplayed non-final progress items are purged from the queue and an active non-final progress bubble finishes only its currently playing short clause before advancing (final `end=true` bubbles are never self-preempted). Committed user utterances advance the timeline seq fence so late pre-utterance `bus_say` bubbles never enqueue.
  - **False-barge-in-safe truncation & `inject`-first dispatch**: VAD (`>= 240ms` voiced) or PTT barge-in snapshots the sub-sentence playback cursor (`computeInterruptedSayPrefix`, skipping near-end `>= 96%` bubbles and mapping bilingual spoken progress onto written `body`) and stops audio in `<100ms`. Follow-up `send` utterances prefer `inject` whenever `canInjectInTurn` is true (else `steer` when busy, `queue` when idle) and attach `voiceInterrupt` to `FollowupTaskRequest`; `stop_tts` keywords (`停` / `别说了` / `stop` / `止めて`) call `POST /api/tasks/{taskId}/voice-interrupt` directly; VAD `<4`-char noise classified as `ignore` discards the pending interrupt without truncating screen text and retains any active `voice_prewarm` standby.
  - `?preview=1` runs 100% in-memory (including `interruptVoiceSay`, `prewarmVoiceTask`, and `followup(..., { voiceInterrupt })`) with zero microphone, network, or `speechSynthesis` calls, and ships a bilingual Duet `Say` example in `web/src/preview/timelines.ts`.

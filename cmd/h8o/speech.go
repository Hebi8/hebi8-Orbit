package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/speech"
)

const maxCLIAudioBytes = 25 << 20 // 25 MiB

// Testable hooks for CLI speech unit tests.
var (
	cliSpeechProbeFn      = speech.ProbeStatus
	cliSpeechTranscribeFn = speech.TranscribeWAVBytes
	cliSpeechNewManagerFn = speech.NewManager
)

func runSpeech(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printSpeechUsage(stdout)
		return nil
	}
	switch args[0] {
	case "status":
		return runSpeechStatus(ctx, args[1:], stdout, stderr)
	case "transcribe":
		return runSpeechTranscribe(ctx, args[1:], stdin, stdout, stderr)
	case "listen", "stream":
		return runSpeechListen(ctx, args[1:], stdin, stdout, stderr)
	case "config":
		return runSpeechConfig(ctx, args[1:], stdout, stderr)
	default:
		printSpeechUsage(stderr)
		return fmt.Errorf("unknown speech subcommand %q", args[0])
	}
}

func printSpeechUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  h8o speech status [--hub <url>] [--json]
      Show local native speech engine capability and connected Hub voice settings.

  h8o speech transcribe <file | -> [--lang zh-CN] [--prompt "term1, term2"] [--local] [--no-polish] [--hub <url>] [--json]
      Transcribe an audio file (or stdin via "-") via Hub /api/audio/transcribe (with optional Hub polish),
      falling back to local native speech when Hub is unreachable, or directly locally with --local.

  h8o speech listen [--lang zh-CN] [--prompt "term1, term2"] [--ndjson]   (alias: stream)
      Live microphone dictation using the local native speech engine.
      With --ndjson, writes NDJSON events to stdout and reads "stop" / "cancel" commands on stdin.

  h8o speech config [--provider native|external] [--endpoint <url>] [--model <name>]
                    [--api-key <key>|--clear-api-key] [--vocab <terms>]
                    [--polish on|off] [--polish-endpoint <url>] [--polish-model <name>]
                    [--tts on|off] [--tts-endpoint <url>] [--tts-model <name>]
                    [--tts-voice <name>] [--tts-lang <""|ja-JP|zh-CN|en-US>]
                    [--hub <url>] [--json]
      View or update Hub /api/settings/voice configuration.`)
}

type speechStatusOutput struct {
	Local        speech.Status               `json:"local"`
	HubURL       string                      `json:"hubUrl,omitempty"`
	HubConnected bool                        `json:"hubConnected"`
	HubError     string                      `json:"hubError,omitempty"`
	HubSettings  *protocol.VoiceSettingsView `json:"hubSettings,omitempty"`
}

func runSpeechStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("speech status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configDir := fs.String("config-dir", "", "config directory")
	hubURLFlag := fs.String("hub", "", "Hub base URL")
	tokenFlag := fs.String("token", "", "Hub auth token")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	localStatus := cliSpeechProbeFn()
	cli := newHubClient(*configDir, "", *hubURLFlag, *tokenFlag)
	cli.http.Timeout = 5 * time.Second

	out := speechStatusOutput{
		Local:  localStatus,
		HubURL: cli.baseURL,
	}

	raw, err := cli.doJSON(ctx, http.MethodGet, "/api/settings/voice", nil)
	if err == nil {
		var view protocol.VoiceSettingsView
		if jErr := json.Unmarshal(raw, &view); jErr == nil {
			out.HubConnected = true
			out.HubSettings = &view
		} else {
			out.HubError = jErr.Error()
		}
	} else {
		out.HubError = err.Error()
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}

	fmt.Fprintf(stdout, "Local native speech:\n")
	fmt.Fprintf(stdout, "  platform:   %s\n", localStatus.Platform)
	fmt.Fprintf(stdout, "  available:  %v\n", localStatus.Available)
	if localStatus.Engine != "" {
		fmt.Fprintf(stdout, "  engine:     %s\n", localStatus.Engine)
	}
	fmt.Fprintf(stdout, "  hotwords:   %v\n", localStatus.SupportsContextualStrings)

	fmt.Fprintf(stdout, "\nHub voice settings (%s):\n", out.HubURL)
	if !out.HubConnected || out.HubSettings == nil {
		fmt.Fprintf(stdout, "  connected:  false (%s)\n", out.HubError)
		return nil
	}
	printVoiceSettingsSummary(stdout, *out.HubSettings)
	return nil
}

func printVoiceSettingsSummary(w io.Writer, v protocol.VoiceSettingsView) {
	fmt.Fprintf(w, "  provider:            %s\n", v.Provider)
	fmt.Fprintf(w, "  hubNativeAvailable:  %v\n", v.HubNativeAvailable)
	if v.EndpointURL != "" {
		fmt.Fprintf(w, "  endpointUrl:         %s\n", v.EndpointURL)
	}
	if v.Model != "" {
		fmt.Fprintf(w, "  model:               %s\n", v.Model)
	}
	fmt.Fprintf(w, "  hasApiKey:           %v\n", v.HasAPIKey)
	if v.CustomVocabulary != "" {
		fmt.Fprintf(w, "  customVocabulary:    %s\n", v.CustomVocabulary)
	}
	fmt.Fprintf(w, "  polishEnabled:       %v\n", v.PolishEnabled)
	if v.PolishEndpointURL != "" {
		fmt.Fprintf(w, "  polishEndpointUrl:   %s\n", v.PolishEndpointURL)
	}
	if v.PolishModel != "" {
		fmt.Fprintf(w, "  polishModel:         %s\n", v.PolishModel)
	}
	fmt.Fprintf(w, "  ttsEnabled:          %v\n", v.TTSEnabled)
	if v.TTSEndpointURL != "" {
		fmt.Fprintf(w, "  ttsEndpointUrl:      %s\n", v.TTSEndpointURL)
	}
	if v.TTSModel != "" {
		fmt.Fprintf(w, "  ttsModel:            %s\n", v.TTSModel)
	}
	if v.TTSVoice != "" {
		fmt.Fprintf(w, "  ttsVoice:            %s\n", v.TTSVoice)
	}
	if v.TTSSpokenLang != "" {
		fmt.Fprintf(w, "  ttsSpokenLang:       %s\n", v.TTSSpokenLang)
	}
}

// reorderTranscribeArgs allows placing <file | -> either before or after flags while preserving "-" as stdin.
func reorderTranscribeArgs(args []string) []string {
	valueFlags := map[string]bool{
		"--lang":       true,
		"-lang":        true,
		"--prompt":     true,
		"-prompt":      true,
		"--hub":        true,
		"-hub":         true,
		"--token":      true,
		"-token":       true,
		"--config-dir": true,
		"-config-dir":  true,
	}
	boolFlags := map[string]bool{
		"--local":     true,
		"-local":      true,
		"--no-polish": true,
		"-no-polish":  true,
		"--json":      true,
		"-json":       true,
	}
	flagsOut := make([]string, 0, len(args))
	posOut := make([]string, 0, 2)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posOut = append(posOut, args[i+1:]...)
			break
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			posOut = append(posOut, a)
			continue
		}
		if strings.Contains(a, "=") || boolFlags[a] {
			flagsOut = append(flagsOut, a)
			continue
		}
		if valueFlags[a] && i+1 < len(args) {
			flagsOut = append(flagsOut, a, args[i+1])
			i++
			continue
		}
		flagsOut = append(flagsOut, a)
	}
	return append(flagsOut, posOut...)
}

func readAudioInput(target string, stdin io.Reader) ([]byte, string, error) {
	if target == "-" {
		if stdin == nil {
			return nil, "", errors.New("stdin unavailable")
		}
		data, err := io.ReadAll(io.LimitReader(stdin, maxCLIAudioBytes+1))
		if err != nil {
			return nil, "", fmt.Errorf("read audio from stdin: %w", err)
		}
		if len(data) == 0 {
			return nil, "", errors.New("stdin audio input is empty")
		}
		if len(data) > maxCLIAudioBytes {
			return nil, "", fmt.Errorf("stdin audio exceeds %d MiB limit", maxCLIAudioBytes>>20)
		}
		return data, "stdin.wav", nil
	}
	info, err := os.Stat(target)
	if err != nil {
		return nil, "", fmt.Errorf("stat audio file %q: %w", target, err)
	}
	if info.Size() == 0 {
		return nil, "", fmt.Errorf("audio file %q is empty", target)
	}
	if info.Size() > maxCLIAudioBytes {
		return nil, "", fmt.Errorf("audio file %q exceeds %d MiB limit", target, maxCLIAudioBytes>>20)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return nil, "", fmt.Errorf("read audio file %q: %w", target, err)
	}
	return data, filepath.Base(target), nil
}

func (c *hubClient) postAudioTranscribe(ctx context.Context, audioBytes []byte, filename, lang, prompt string) (string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(audioBytes); err != nil {
		return "", err
	}
	if strings.TrimSpace(lang) != "" {
		_ = mw.WriteField("language", strings.TrimSpace(lang))
	}
	if strings.TrimSpace(prompt) != "" {
		_ = mw.WriteField("prompt", strings.TrimSpace(prompt))
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/audio/transcribe", &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Orbit-Request", "1")
	if c.clientToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.clientToken)
	} else if c.devToken != "" {
		req.Header.Set("X-Orbit-Dev-Token", c.devToken)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("POST /api/audio/transcribe: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &httpStatusError{
			Method:     http.MethodPost,
			Path:       "/api/audio/transcribe",
			StatusCode: resp.StatusCode,
			Body:       strings.TrimSpace(string(raw)),
		}
	}
	var parsed protocol.AudioTranscribeResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("decode transcribe response: %w", err)
	}
	return strings.TrimSpace(parsed.Text), nil
}

func runSpeechTranscribe(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("speech transcribe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	lang := fs.String("lang", "zh-CN", "recognition language/locale (e.g. zh-CN, en-US, ja-JP)")
	prompt := fs.String("prompt", "", "comma-separated contextual hotwords or prompt hints")
	localOnly := fs.Bool("local", false, "transcribe directly with local native speech engine")
	noPolish := fs.Bool("no-polish", false, "skip Hub post-transcription polish even when enabled")
	configDir := fs.String("config-dir", "", "config directory")
	hubURLFlag := fs.String("hub", "", "Hub base URL")
	tokenFlag := fs.String("token", "", "Hub auth token")
	asJSON := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(reorderTranscribeArgs(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: h8o speech transcribe <file | -> [flags]")
	}
	target := fs.Arg(0)

	audioBytes, filename, err := readAudioInput(target, stdin)
	if err != nil {
		return err
	}

	type transcribeResult struct {
		Text     string `json:"text"`
		Source   string `json:"source"`
		Polished bool   `json:"polished"`
	}

	emit := func(res transcribeResult) error {
		if *asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(res)
		}
		_, err := fmt.Fprintln(stdout, res.Text)
		return err
	}

	runLocal := func() (string, error) {
		return cliSpeechTranscribeFn(ctx, audioBytes, speech.TranscribeOptions{
			Locale:            strings.TrimSpace(*lang),
			ContextualStrings: speech.SplitPromptTerms(*prompt),
			AllowAuthPrompt:   true,
		})
	}

	if *localOnly {
		text, err := runLocal()
		if err != nil {
			return err
		}
		return emit(transcribeResult{Text: strings.TrimSpace(text), Source: "local", Polished: false})
	}

	cli := newHubClient(*configDir, "", *hubURLFlag, *tokenFlag)
	cli.http.Timeout = 60 * time.Second

	text, hubErr := cli.postAudioTranscribe(ctx, audioBytes, filename, *lang, *prompt)
	if hubErr != nil {
		var statusErr *httpStatusError
		// Fall back to local native speech only when Hub is unreachable (transport error),
		// not when Hub explicitly rejected the request (e.g. 400/401/403/413).
		if !errors.As(hubErr, &statusErr) && cliSpeechProbeFn().Available {
			localText, localErr := runLocal()
			if localErr == nil {
				return emit(transcribeResult{Text: strings.TrimSpace(localText), Source: "local", Polished: false})
			}
			return fmt.Errorf("hub transcribe failed (%v); local native fallback failed: %w", hubErr, localErr)
		}
		return hubErr
	}

	polished := false
	if !*noPolish && strings.TrimSpace(text) != "" {
		if rawSettings, sErr := cli.doJSON(ctx, http.MethodGet, "/api/settings/voice", nil); sErr == nil {
			var view protocol.VoiceSettingsView
			if json.Unmarshal(rawSettings, &view) == nil && view.PolishEnabled {
				polishReq := protocol.AudioPolishRequest{
					Text:    text,
					Context: strings.TrimSpace(*prompt),
				}
				if rawPolish, pErr := cli.doJSON(ctx, http.MethodPost, "/api/audio/polish", polishReq); pErr == nil {
					var pResp protocol.AudioPolishResponse
					if json.Unmarshal(rawPolish, &pResp) == nil && strings.TrimSpace(pResp.Text) != "" {
						text = strings.TrimSpace(pResp.Text)
						polished = true
					}
				} else {
					fmt.Fprintf(stderr, "h8o speech: warning: polish skipped (%v)\n", pErr)
				}
			}
		}
	}

	return emit(transcribeResult{Text: strings.TrimSpace(text), Source: "hub", Polished: polished})
}

func parseNDJSONStdinCommand(line string) string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if lower == "stop" || lower == "cancel" {
		return lower
	}
	var obj struct {
		Command string `json:"command"`
		Type    string `json:"type"`
		Action  string `json:"action"`
	}
	if json.Unmarshal([]byte(trimmed), &obj) == nil {
		for _, cand := range []string{obj.Command, obj.Type, obj.Action} {
			c := strings.ToLower(strings.TrimSpace(cand))
			if c == "stop" || c == "cancel" {
				return c
			}
		}
	}
	return ""
}

func runSpeechListen(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("speech listen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	lang := fs.String("lang", "zh-CN", "recognition language/locale")
	prompt := fs.String("prompt", "", "comma-separated contextual hotwords")
	ndjson := fs.Bool("ndjson", false, "emit NDJSON event stream and accept stop/cancel on stdin")
	if err := fs.Parse(args); err != nil {
		return err
	}

	mgr := cliSpeechNewManagerFn()
	defer mgr.Close()

	sessionID := fmt.Sprintf("cli_%d", time.Now().UnixNano())
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	runDone := make(chan struct{})
	listeningCh := make(chan struct{})
	var listeningOnce sync.Once
	markListening := func() {
		listeningOnce.Do(func() { close(listeningCh) })
	}

	// Trigger graceful stop once listening begins; if session terminates before listening, exit cleanly.
	triggerGracefulStop := func() {
		select {
		case <-listeningCh:
			mgr.Stop(sessionID)
		case <-runDone:
		}
	}

	if *ndjson {
		var outMu sync.Mutex
		handle, err := mgr.Begin(ctx, sessionID, speech.StreamOptions{
			Locale:            strings.TrimSpace(*lang),
			ContextualStrings: speech.SplitPromptTerms(*prompt),
			AllowAuthPrompt:   true,
		}, func(ev speech.StreamEvent) {
			raw, mErr := json.Marshal(ev)
			if mErr == nil {
				outMu.Lock()
				_, _ = stdout.Write(append(raw, '\n'))
				outMu.Unlock()
			}
			if ev.Type == "listening" {
				markListening()
			}
		})
		if err != nil {
			return err
		}

		// Session is now synchronously registered on mgr before signal/stdin listeners start.
		go func() {
			select {
			case <-sigCh:
				select {
				case <-listeningCh:
					mgr.Stop(sessionID)
				default:
					mgr.Cancel(sessionID)
				}
			case <-runDone:
			}
		}()

		if stdin != nil {
			go func() {
				scanner := bufio.NewScanner(stdin)
				stopRequested := false
				for scanner.Scan() {
					switch parseNDJSONStdinCommand(scanner.Text()) {
					case "stop":
						stopRequested = true
						go triggerGracefulStop()
					case "cancel":
						mgr.Cancel(sessionID)
						return
					}
				}
				if !stopRequested {
					mgr.Cancel(sessionID)
				}
			}()
		}

		err = handle.Run()
		close(runDone)
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	}

	// Interactive terminal mode: status on stderr, press Enter or Ctrl+C to finish, final text on stdout.
	var (
		textMu     sync.Mutex
		latestText string
		streamErr  string
	)
	handle, err := mgr.Begin(ctx, sessionID, speech.StreamOptions{
		Locale:            strings.TrimSpace(*lang),
		ContextualStrings: speech.SplitPromptTerms(*prompt),
		AllowAuthPrompt:   true,
	}, func(ev speech.StreamEvent) {
		switch ev.Type {
		case "listening":
			fmt.Fprintln(stderr, "Listening... Press Enter or Ctrl+C to stop.")
			markListening()
		case "transcript":
			if strings.TrimSpace(ev.Text) != "" {
				textMu.Lock()
				latestText = strings.TrimSpace(ev.Text)
				textMu.Unlock()
			}
		case "fallback":
			fmt.Fprintf(stderr, "Audio capture reset (%s)...\n", ev.Reason)
		case "error":
			textMu.Lock()
			streamErr = ev.Message
			if streamErr == "" {
				streamErr = ev.Code
			}
			textMu.Unlock()
		}
	})
	if err != nil {
		return err
	}

	// Session is now synchronously registered on mgr before signal/stdin listeners start.
	go func() {
		select {
		case <-sigCh:
			select {
			case <-listeningCh:
				mgr.Stop(sessionID)
			default:
				mgr.Cancel(sessionID)
			}
		case <-runDone:
		}
	}()

	if stdin != nil {
		go func() {
			r := bufio.NewReader(stdin)
			_, readErr := r.ReadString('\n')
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				mgr.Cancel(sessionID)
				return
			}
			triggerGracefulStop()
		}()
	}

	err = handle.Run()
	close(runDone)

	textMu.Lock()
	finalText := latestText
	errMsg := streamErr
	textMu.Unlock()

	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	if errMsg != "" && finalText == "" {
		return errors.New(errMsg)
	}
	if finalText != "" {
		_, _ = fmt.Fprintln(stdout, finalText)
	}
	return nil
}

func parseOnOffBool(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "on", "true", "1", "yes":
		return true, nil
	case "off", "false", "0", "no":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean value %q (use on or off)", raw)
	}
}

func runSpeechConfig(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("speech config", flag.ContinueOnError)
	fs.SetOutput(stderr)
	provider := fs.String("provider", "", "voice provider (native | external)")
	endpoint := fs.String("endpoint", "", "external OpenAI-compatible ASR endpoint URL")
	model := fs.String("model", "", "external ASR model name")
	apiKey := fs.String("api-key", "", "API key for external ASR/polish endpoint")
	clearAPIKey := fs.Bool("clear-api-key", false, "clear stored API key")
	vocab := fs.String("vocab", "", "custom vocabulary hotwords")
	polish := fs.String("polish", "", "enable or disable post-dictation polish (on | off)")
	polishEndpoint := fs.String("polish-endpoint", "", "optional OpenAI-compatible chat endpoint URL for polish")
	polishModel := fs.String("polish-model", "", "optional model name for polish")
	tts := fs.String("tts", "", "enable or disable external TTS playback (on | off)")
	ttsEndpoint := fs.String("tts-endpoint", "", "OpenAI-compatible TTS endpoint URL (e.g. http://127.0.0.1:8766)")
	ttsModel := fs.String("tts-model", "", "TTS model name")
	ttsVoice := fs.String("tts-voice", "", "TTS voice identifier")
	ttsLang := fs.String("tts-lang", "", "TTS spoken language (empty for written language, or ja-JP, zh-CN, en-US)")
	configDir := fs.String("config-dir", "", "config directory")
	hubURLFlag := fs.String("hub", "", "Hub base URL")
	tokenFlag := fs.String("token", "", "Hub auth token")
	asJSON := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}

	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	if visited["api-key"] && *clearAPIKey {
		return errors.New("cannot specify both --api-key and --clear-api-key")
	}

	hasMutation := visited["provider"] || visited["endpoint"] || visited["model"] ||
		visited["api-key"] || *clearAPIKey || visited["vocab"] ||
		visited["polish"] || visited["polish-endpoint"] || visited["polish-model"] ||
		visited["tts"] || visited["tts-endpoint"] || visited["tts-model"] ||
		visited["tts-voice"] || visited["tts-lang"]

	cli := newHubClient(*configDir, "", *hubURLFlag, *tokenFlag)

	var raw []byte
	var err error
	if !hasMutation {
		raw, err = cli.doJSON(ctx, http.MethodGet, "/api/settings/voice", nil)
	} else {
		var req protocol.UpdateVoiceSettingsRequest
		if visited["provider"] {
			p := protocol.VoiceProviderMode(strings.TrimSpace(*provider))
			if !p.IsValid() {
				return fmt.Errorf("invalid --provider %q (use native or external)", *provider)
			}
			req.Provider = &p
		}
		if visited["endpoint"] {
			v := strings.TrimSpace(*endpoint)
			req.EndpointURL = &v
		}
		if visited["model"] {
			v := strings.TrimSpace(*model)
			req.Model = &v
		}
		if *clearAPIKey {
			empty := ""
			req.APIKey = &empty
		} else if visited["api-key"] {
			v := strings.TrimSpace(*apiKey)
			req.APIKey = &v
		}
		if visited["vocab"] {
			v := strings.TrimSpace(*vocab)
			req.CustomVocabulary = &v
		}
		if visited["polish"] {
			b, bErr := parseOnOffBool(*polish)
			if bErr != nil {
				return bErr
			}
			req.PolishEnabled = &b
		}
		if visited["polish-endpoint"] {
			v := strings.TrimSpace(*polishEndpoint)
			req.PolishEndpointURL = &v
		}
		if visited["polish-model"] {
			v := strings.TrimSpace(*polishModel)
			req.PolishModel = &v
		}
		if visited["tts"] {
			b, bErr := parseOnOffBool(*tts)
			if bErr != nil {
				return bErr
			}
			req.TTSEnabled = &b
		}
		if visited["tts-endpoint"] {
			v := strings.TrimSpace(*ttsEndpoint)
			req.TTSEndpointURL = &v
		}
		if visited["tts-model"] {
			v := strings.TrimSpace(*ttsModel)
			req.TTSModel = &v
		}
		if visited["tts-voice"] {
			v := strings.TrimSpace(*ttsVoice)
			req.TTSVoice = &v
		}
		if visited["tts-lang"] {
			v := strings.TrimSpace(*ttsLang)
			req.TTSSpokenLang = &v
		}
		raw, err = cli.doJSON(ctx, http.MethodPatch, "/api/settings/voice", req)
	}
	if err != nil {
		return err
	}

	if *asJSON {
		return writeRawJSON(stdout, raw)
	}
	var view protocol.VoiceSettingsView
	if err := json.Unmarshal(raw, &view); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Hub voice settings (%s):\n", cli.baseURL)
	printVoiceSettingsSummary(stdout, view)
	return nil
}

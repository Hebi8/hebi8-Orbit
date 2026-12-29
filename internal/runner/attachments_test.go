package runner_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

type wireImageCapAgent struct {
	acp.Agent
	imageSupported bool
	audioSupported bool
	mu             sync.Mutex
	receivedBlocks []acp.ContentBlock
}

func (a *wireImageCapAgent) Initialize(context.Context, acp.InitializeRequest) (acp.InitializeResponse, error) {
	return acp.InitializeResponse{
		ProtocolVersion: acp.ProtocolVersionNumber,
		AgentCapabilities: acp.AgentCapabilities{
			PromptCapabilities: acp.PromptCapabilities{
				Image: a.imageSupported,
				Audio: a.audioSupported,
			},
		},
	}, nil
}
func (a *wireImageCapAgent) Authenticate(context.Context, acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	return acp.AuthenticateResponse{}, nil
}
func (a *wireImageCapAgent) NewSession(context.Context, acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{SessionId: "wire-img-ses-1"}, nil
}
func (a *wireImageCapAgent) Cancel(context.Context, acp.CancelNotification) error { return nil }
func (a *wireImageCapAgent) SetSessionMode(context.Context, acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}
func (a *wireImageCapAgent) SetSessionConfigOption(context.Context, acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, nil
}
func (a *wireImageCapAgent) LoadSession(context.Context, acp.LoadSessionRequest) (acp.LoadSessionResponse, error) {
	return acp.LoadSessionResponse{}, nil
}
func (a *wireImageCapAgent) Prompt(_ context.Context, req acp.PromptRequest) (acp.PromptResponse, error) {
	a.mu.Lock()
	a.receivedBlocks = append([]acp.ContentBlock(nil), req.Prompt...)
	a.mu.Unlock()
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
}

func TestAgyAcpDriverCapturesImageCapabilityAndSendsContentBlocks(t *testing.T) {
	t.Parallel()
	for _, imageCap := range []bool{true, false} {
		c2aR, c2aW := io.Pipe()
		a2cR, a2cW := io.Pipe()
		defer c2aR.Close()
		defer c2aW.Close()
		defer a2cR.Close()
		defer a2cW.Close()

		agent := &wireImageCapAgent{imageSupported: imageCap}
		_ = acp.NewAgentSideConnection(agent, a2cW, c2aR)

		drv := runner.NewStreamAcpDriver(runner.AgyDriverConfig{Adapter: protocol.AdapterAgy}, c2aW, a2cR)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		if err := drv.Start(ctx, nil, nil); err != nil {
			t.Fatalf("driver Start: %v", err)
		}
		defer func() { _ = drv.Close(context.Background()) }()

		if drv.SupportsImagePrompt() != imageCap {
			t.Fatalf("SupportsImagePrompt()=%v, want %v", drv.SupportsImagePrompt(), imageCap)
		}
		sess, err := drv.NewSession(ctx, t.TempDir(), "")
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		imgB64 := base64.StdEncoding.EncodeToString([]byte("png-bytes"))
		blocks := []acp.ContentBlock{acp.TextBlock("inspect"), acp.ImageBlock(imgB64, "image/png")}
		if _, err := drv.PromptBlocks(ctx, sess.SessionId, blocks); err != nil {
			t.Fatalf("PromptBlocks: %v", err)
		}
		agent.mu.Lock()
		got := agent.receivedBlocks
		agent.mu.Unlock()
		if len(got) != 2 || got[0].Text == nil || got[1].Image == nil || got[1].Image.Data != imgB64 {
			t.Fatalf("unexpected wire content blocks: %+v", got)
		}
	}
}

func TestRunnerStagesPromptAttachmentsOutsideWorktreeAndVerifiesIntegrity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dataDir := t.TempDir()
	wtDir := filepath.Join(t.TempDir(), "wt-clean")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitEnv := append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester", "GIT_COMMITTER_EMAIL=tester@example.com",
	)
	runGit := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = wtDir
		cmd.Env = gitEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	_ = os.WriteFile(filepath.Join(wtDir, "README.md"), []byte("hello\n"), 0o644)
	runGit("add", ".")
	runGit("commit", "-m", "init")

	pngData := []byte("\x89PNG\r\n\x1a\nrunner-png")
	pdfData := []byte("%PDF-1.4\nrunner-pdf")
	pngSum := sha256.Sum256(pngData)
	pdfSum := sha256.Sum256(pdfData)
	pngSHA := hex.EncodeToString(pngSum[:])
	pdfSHA := hex.EncodeToString(pdfSum[:])

	tamper := false
	blobSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Orbit-Machine-Id") != "mac-node" || r.Header.Get("Authorization") != "Bearer tok-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch strings.TrimPrefix(r.URL.Path, "/api/blobs/") {
		case pngSHA:
			if tamper {
				_, _ = w.Write([]byte("corrupted"))
				return
			}
			_, _ = w.Write(pngData)
		case pdfSHA:
			_, _ = w.Write(pdfData)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer blobSrv.Close()

	drv := NewFakeAcpDriver()
	drv.supportsImage = true

	var (
		mu             sync.Mutex
		captured       []acp.ContentBlock
		stagedReadOnly bool
		stagedOutside  bool
		gitClean       bool
	)
	drv.OnPromptBlocks = func(_ context.Context, _ *FakeAcpDriver, _ acp.SessionId, blocks []acp.ContentBlock) (acp.PromptResponse, error) {
		stageDir := filepath.Join(dataDir, "runtime", "attachments", "att_media_1")
		pPNG := filepath.Join(stageDir, "1-shot.png")
		pPDF := filepath.Join(stageDir, "2-spec.pdf")
		i1, e1 := os.Stat(pPNG)
		i2, e2 := os.Stat(pPDF)
		gotPNG, _ := os.ReadFile(pPNG)
		status := runGit("status", "--porcelain")

		mu.Lock()
		captured = append([]acp.ContentBlock(nil), blocks...)
		stagedReadOnly = e1 == nil && e2 == nil && bytes.Equal(gotPNG, pngData) && i1.Mode().Perm() == 0o444 && i2.Mode().Perm() == 0o444
		stagedOutside = !strings.HasPrefix(pPNG, wtDir)
		gitClean = status == ""
		mu.Unlock()
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r, err := runner.New(ctx, runner.Config{
		MachineID: "mac-node", HubHTTPURL: blobSrv.URL, BearerToken: "tok-123",
		DataDir: dataDir, SocketPath: "none", Driver: drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	dispatch := func(attemptID, lease, prompt string, atts []protocol.PromptAttachment) {
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			Type: protocol.RunnerMsgAttemptDispatch, AttemptID: attemptID, TaskID: "tsk_media_1",
			ProjectID: protocol.ScratchProjectID, LeaseToken: lease, Adapter: protocol.AdapterAgy,
			WBSessionID: "ses_media_1", IsPlainFolder: true, WorktreePath: wtDir,
			Prompt: prompt, Attachments: atts,
		})
		if err := r.WaitAttemptDone(ctx, attemptID); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Image-capable driver with standalone <turn_presence>: read-only stage outside clean worktree,
	// ImageBlock only for PNG, non-empty lead-in + <attached_media> spliced BEFORE <turn_presence>, cleanup on finish.
	standalonePresence := `<turn_presence mode="human_present">active</turn_presence>`
	dispatch("att_media_1", "lease-1", standalonePresence, []protocol.PromptAttachment{
		{SHA256: pngSHA, Name: "../dir/shot.png", MimeType: "image/png", SizeBytes: int64(len(pngData))},
		{SHA256: pdfSHA, Name: "spec.pdf", MimeType: "application/pdf", SizeBytes: int64(len(pdfData))},
	})
	if !stagedReadOnly || !stagedOutside || !gitClean {
		t.Fatalf("staging invariant failed: readOnly=%v outside=%v gitClean=%v", stagedReadOnly, stagedOutside, gitClean)
	}
	if len(captured) != 2 || captured[0].Text == nil {
		t.Fatalf("unexpected manifest block: %+v", captured)
	}
	gotStandalone := captured[0].Text.Text
	openIdx := strings.Index(gotStandalone, "<attached_media>\n")
	closeIdx := strings.Index(gotStandalone, "\n</attached_media>")
	presIdx := strings.Index(gotStandalone, standalonePresence)
	if openIdx <= 0 || closeIdx <= openIdx || presIdx <= closeIdx ||
		strings.TrimSpace(gotStandalone[:openIdx]) == "" ||
		!strings.Contains(gotStandalone[openIdx:closeIdx], "1-shot.png") ||
		!strings.Contains(gotStandalone[openIdx:closeIdx], "2-spec.pdf") ||
		!strings.HasSuffix(gotStandalone, standalonePresence) {
		t.Fatalf("expected non-empty lead-in + balanced <attached_media> before standalone <turn_presence>, got:\n%s", gotStandalone)
	}
	if wantB64 := base64.StdEncoding.EncodeToString(pngData); captured[1].Image == nil || captured[1].Image.Data != wantB64 {
		t.Fatalf("unexpected image block: %+v", captured[1])
	}
	if _, err := os.Stat(filepath.Join(dataDir, "runtime", "attachments", "att_media_1")); !os.IsNotExist(err) {
		t.Fatalf("expected staging dir removed after completion, err=%v", err)
	}

	// 1b. Trailing <turn_presence> with non-empty user text: splice <attached_media> directly between
	// user text and trailing <turn_presence>, keeping <turn_presence> in the final recency slot.
	trailingPrompt := "Check the chart spacing.\n\n" + standalonePresence
	dispatch("att_media_trailing", "lease-1b", trailingPrompt, []protocol.PromptAttachment{
		{SHA256: pdfSHA, Name: "spec.pdf", MimeType: "application/pdf", SizeBytes: int64(len(pdfData))},
	})
	if len(captured) != 1 || captured[0].Text == nil {
		t.Fatalf("unexpected trailing prompt blocks: %+v", captured)
	}
	gotTrailing := captured[0].Text.Text
	openIdx = strings.Index(gotTrailing, "<attached_media>\n")
	closeIdx = strings.Index(gotTrailing, "\n</attached_media>")
	if openIdx <= 0 || closeIdx <= openIdx ||
		strings.TrimSpace(gotTrailing[:openIdx]) != "Check the chart spacing." ||
		!strings.HasSuffix(gotTrailing, "\n</attached_media>\n\n"+standalonePresence) {
		t.Fatalf("expected <attached_media> spliced directly between user text and trailing <turn_presence>, got:\n%s", gotTrailing)
	}

	// 1c. Leading <turn_presence> with non-empty user text: keep user text intact and append <attached_media>.
	leadingPrompt := standalonePresence + "\n\nInspect this diagram."
	dispatch("att_media_leading", "lease-1c", leadingPrompt, []protocol.PromptAttachment{
		{SHA256: pdfSHA, Name: "spec.pdf", MimeType: "application/pdf", SizeBytes: int64(len(pdfData))},
	})
	if len(captured) != 1 || captured[0].Text == nil {
		t.Fatalf("unexpected leading prompt blocks: %+v", captured)
	}
	gotLeading := captured[0].Text.Text
	openIdx = strings.Index(gotLeading, "<attached_media>\n")
	if openIdx <= 0 ||
		strings.TrimSpace(gotLeading[:openIdx]) != leadingPrompt ||
		!strings.HasSuffix(gotLeading, "</attached_media>") {
		t.Fatalf("unexpected leading <turn_presence> attachment formatting:\n%s", gotLeading)
	}

	// 1d. Both leading and trailing <turn_presence> around user text: preserve user text and splice before trailing block.
	bothPrefix := `<turn_presence mode="unattended">lead</turn_presence>` + "\n\nKeep user body."
	bothPrompt := bothPrefix + "\n\n" + standalonePresence
	dispatch("att_media_both", "lease-1d", bothPrompt, []protocol.PromptAttachment{
		{SHA256: pdfSHA, Name: "spec.pdf", MimeType: "application/pdf", SizeBytes: int64(len(pdfData))},
	})
	if len(captured) != 1 || captured[0].Text == nil {
		t.Fatalf("unexpected both-presence prompt blocks: %+v", captured)
	}
	gotBoth := captured[0].Text.Text
	openIdx = strings.Index(gotBoth, "<attached_media>\n")
	closeIdx = strings.Index(gotBoth, "\n</attached_media>")
	if openIdx <= 0 || closeIdx <= openIdx ||
		strings.TrimSpace(gotBoth[:openIdx]) != bothPrefix ||
		!strings.HasSuffix(gotBoth, "\n</attached_media>\n\n"+standalonePresence) {
		t.Fatalf("unexpected both-presence attachment formatting:\n%s", gotBoth)
	}

	// 2. Non-image driver + tampered SHA rejection.
	drv.supportsImage = false
	dispatch("att_media_2", "lease-2", standalonePresence, []protocol.PromptAttachment{{SHA256: pngSHA, Name: "shot.png", MimeType: "image/png"}})
	if len(captured) != 1 || captured[0].Text == nil || !strings.Contains(captured[0].Text.Text, "inline_image=no") {
		t.Fatalf("expected text-only manifest when SupportsImagePrompt=false, got %+v", captured)
	}

	tamper = true
	calledOnTamper := false
	drv.OnPromptBlocks = func(context.Context, *FakeAcpDriver, acp.SessionId, []acp.ContentBlock) (acp.PromptResponse, error) {
		calledOnTamper = true
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}
	dispatch("att_media_tamper", "lease-3", standalonePresence, []protocol.PromptAttachment{{SHA256: pngSHA, Name: "shot.png", MimeType: "image/png"}})
	if calledOnTamper {
		t.Fatalf("PromptBlocks must not run when SHA-256 verification fails")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "runtime", "attachments", "att_media_tamper")); !os.IsNotExist(err) {
		t.Fatalf("expected failed staging dir cleaned up, err=%v", err)
	}
}

func TestAgyAcpDriverCapturesAudioCapabilityAndSendsAudioBlocks(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		imageCap bool
		audioCap bool
	}{
		{name: "audio-only", imageCap: false, audioCap: true},
		{name: "audio-disabled", imageCap: true, audioCap: false},
		{name: "image-and-audio", imageCap: true, audioCap: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c2aR, c2aW := io.Pipe()
			a2cR, a2cW := io.Pipe()
			defer c2aR.Close()
			defer c2aW.Close()
			defer a2cR.Close()
			defer a2cW.Close()

			agent := &wireImageCapAgent{imageSupported: tc.imageCap, audioSupported: tc.audioCap}
			_ = acp.NewAgentSideConnection(agent, a2cW, c2aR)

			drv := runner.NewStreamAcpDriver(runner.AgyDriverConfig{Adapter: protocol.AdapterAgy}, c2aW, a2cR)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			if err := drv.Start(ctx, nil, nil); err != nil {
				t.Fatalf("driver Start: %v", err)
			}
			defer func() { _ = drv.Close(context.Background()) }()

			if drv.SupportsImagePrompt() != tc.imageCap {
				t.Fatalf("SupportsImagePrompt()=%v, want %v", drv.SupportsImagePrompt(), tc.imageCap)
			}
			if drv.SupportsAudioPrompt() != tc.audioCap {
				t.Fatalf("SupportsAudioPrompt()=%v, want %v", drv.SupportsAudioPrompt(), tc.audioCap)
			}

			sess, err := drv.NewSession(ctx, t.TempDir(), "")
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			wavB64 := base64.StdEncoding.EncodeToString([]byte("RIFF\x24\x00\x00\x00WAVEfmt "))
			blocks := []acp.ContentBlock{acp.TextBlock("listen"), acp.AudioBlock(wavB64, "audio/wav")}
			if _, err := drv.PromptBlocks(ctx, sess.SessionId, blocks); err != nil {
				t.Fatalf("PromptBlocks: %v", err)
			}
			agent.mu.Lock()
			got := agent.receivedBlocks
			agent.mu.Unlock()
			if len(got) != 2 || got[0].Text == nil || got[1].Audio == nil ||
				got[1].Audio.Data != wavB64 || got[1].Audio.MimeType != "audio/wav" {
				t.Fatalf("unexpected wire audio content blocks: %+v", got)
			}
		})
	}
}

func TestRunnerAudioAttachmentsEmitAudioBlockOrFallback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dataDir := t.TempDir()
	wtDir := t.TempDir()

	wavData := []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00runner-audio")
	pngData := []byte("\x89PNG\r\n\x1a\nrunner-png")
	aiffData := []byte("FORM\x00\x00\x00\x04AIFF")

	sumHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	wavSHA := sumHex(wavData)
	pngSHA := sumHex(pngData)
	aiffSHA := sumHex(aiffData)
	wavB64 := base64.StdEncoding.EncodeToString(wavData)
	pngB64 := base64.StdEncoding.EncodeToString(pngData)

	blobs := map[string][]byte{
		wavSHA:  wavData,
		pngSHA:  pngData,
		aiffSHA: aiffData,
	}
	blobSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sha := strings.TrimPrefix(r.URL.Path, "/api/blobs/")
		data, ok := blobs[sha]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	}))
	defer blobSrv.Close()

	drv := NewFakeAcpDriver()
	var (
		mu       sync.Mutex
		captured []acp.ContentBlock
	)
	drv.OnPromptBlocks = func(_ context.Context, _ *FakeAcpDriver, _ acp.SessionId, blocks []acp.ContentBlock) (acp.PromptResponse, error) {
		mu.Lock()
		captured = append([]acp.ContentBlock(nil), blocks...)
		mu.Unlock()
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r, err := runner.New(ctx, runner.Config{
		MachineID: "mac-node", HubHTTPURL: blobSrv.URL, BearerToken: "tok-audio",
		DataDir: dataDir, SocketPath: "none", Driver: drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	cases := []struct {
		name              string
		attemptID         string
		supportsImage     bool
		supportsAudio     bool
		attachments       []protocol.PromptAttachment
		wantManifestParts []string
		wantMediaOrder    []string // "image:<mime>" or "audio:<mime>"
	}{
		{
			name:          "wav-inline-supported",
			attemptID:     "att_audio_wav",
			supportsImage: false,
			supportsAudio: true,
			attachments: []protocol.PromptAttachment{
				{SHA256: wavSHA, Name: "voice-1.wav", MimeType: "audio/wav", SizeBytes: int64(len(wavData))},
			},
			wantManifestParts: []string{"1-voice-1.wav", "inline_audio=yes"},
			wantMediaOrder:    []string{"audio:audio/wav"},
		},
		{
			name:          "x-wav-canonicalized-to-audio-wav",
			attemptID:     "att_audio_xwav",
			supportsImage: false,
			supportsAudio: true,
			attachments: []protocol.PromptAttachment{
				{SHA256: wavSHA, Name: "utterance.wav", MimeType: "audio/x-wav; codecs=1", SizeBytes: int64(len(wavData))},
			},
			wantManifestParts: []string{"1-utterance.wav", "inline_audio=yes"},
			wantMediaOrder:    []string{"audio:audio/wav"},
		},
		{
			name:          "wave-canonicalized-to-audio-wav",
			attemptID:     "att_audio_wave",
			supportsImage: false,
			supportsAudio: true,
			attachments: []protocol.PromptAttachment{
				{SHA256: wavSHA, Name: "clip.wav", MimeType: "audio/wave", SizeBytes: int64(len(wavData))},
			},
			wantManifestParts: []string{"1-clip.wav", "inline_audio=yes"},
			wantMediaOrder:    []string{"audio:audio/wav"},
		},
		{
			name:          "audio-unsupported-falls-back-to-staged-path",
			attemptID:     "att_audio_fallback",
			supportsImage: true,
			supportsAudio: false,
			attachments: []protocol.PromptAttachment{
				{SHA256: wavSHA, Name: "voice-2.wav", MimeType: "audio/wav", SizeBytes: int64(len(wavData))},
			},
			wantManifestParts: []string{"1-voice-2.wav", "inline_audio=no"},
			wantMediaOrder:    nil,
		},
		{
			name:          "unsupported-audio-mime-stays-staged-only",
			attemptID:     "att_audio_aiff",
			supportsImage: false,
			supportsAudio: true,
			attachments: []protocol.PromptAttachment{
				{SHA256: aiffSHA, Name: "raw.aiff", MimeType: "audio/aiff", SizeBytes: int64(len(aiffData))},
			},
			wantManifestParts: []string{"1-raw.aiff", "inline_audio=no"},
			wantMediaOrder:    nil,
		},
		{
			name:          "mixed-image-and-audio-preserves-order",
			attemptID:     "att_audio_mixed",
			supportsImage: true,
			supportsAudio: true,
			attachments: []protocol.PromptAttachment{
				{SHA256: pngSHA, Name: "shot.png", MimeType: "image/png", SizeBytes: int64(len(pngData))},
				{SHA256: wavSHA, Name: "voice-mix.wav", MimeType: "audio/x-wav", SizeBytes: int64(len(wavData))},
			},
			wantManifestParts: []string{"1-shot.png", "inline_image=yes", "2-voice-mix.wav", "inline_audio=yes"},
			wantMediaOrder:    []string{"image:image/png", "audio:audio/wav"},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			drv.supportsImage = tc.supportsImage
			drv.supportsAudio = tc.supportsAudio
			mu.Lock()
			captured = nil
			mu.Unlock()

			r.HandleDispatch(protocol.AttemptDispatchFrame{
				Type: protocol.RunnerMsgAttemptDispatch, AttemptID: tc.attemptID, TaskID: "tsk_audio_1",
				ProjectID: protocol.ScratchProjectID, LeaseToken: "lease-audio-" + string(rune('a'+i)),
				Adapter: protocol.AdapterAgy, WBSessionID: "ses_audio_1", IsPlainFolder: true,
				WorktreePath: wtDir, Prompt: "Check pronunciation.", Attachments: tc.attachments,
			})
			if err := r.WaitAttemptDone(ctx, tc.attemptID); err != nil {
				t.Fatalf("WaitAttemptDone: %v", err)
			}

			mu.Lock()
			got := append([]acp.ContentBlock(nil), captured...)
			mu.Unlock()

			if len(got) != 1+len(tc.wantMediaOrder) {
				t.Fatalf("got %d blocks, want %d: %+v", len(got), 1+len(tc.wantMediaOrder), got)
			}
			if got[0].Text == nil {
				t.Fatalf("expected leading text block, got %+v", got[0])
			}
			for _, part := range tc.wantManifestParts {
				if !strings.Contains(got[0].Text.Text, part) {
					t.Fatalf("manifest missing %q:\n%s", part, got[0].Text.Text)
				}
			}
			for idx, spec := range tc.wantMediaOrder {
				block := got[idx+1]
				kind, wantMime, _ := strings.Cut(spec, ":")
				switch kind {
				case "image":
					if block.Image == nil || block.Image.MimeType != wantMime || block.Image.Data != pngB64 {
						t.Fatalf("block[%d] = %+v, want ImageBlock(%s)", idx+1, block, wantMime)
					}
				case "audio":
					if block.Audio == nil || block.Audio.MimeType != wantMime || block.Audio.Data != wavB64 {
						t.Fatalf("block[%d] = %+v, want AudioBlock(%s)", idx+1, block, wantMime)
					}
				}
			}
			if _, err := os.Stat(filepath.Join(dataDir, "runtime", "attachments", tc.attemptID)); !os.IsNotExist(err) {
				t.Fatalf("expected staging dir removed after completion, err=%v", err)
			}
		})
	}
}

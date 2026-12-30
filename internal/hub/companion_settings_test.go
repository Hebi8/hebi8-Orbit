package hub_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestCompanionSettingsNormalizationBlobValidationWSAndWorkerRestriction(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	ctx := context.Background()

	// 1. Default GET /api/settings/companion and GET /api/bootstrap return "Hebi8" with empty avatar.
	code, raw := env.doAPI(t, http.MethodGet, "/api/settings/companion", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/settings/companion = %d: %s", code, string(raw))
	}
	var defView protocol.CompanionSettingsView
	if err := json.Unmarshal(raw, &defView); err != nil {
		t.Fatalf("unmarshal default companion settings: %v", err)
	}
	if defView.DisplayName != protocol.DefaultCompanionDisplayName || defView.AvatarSha256 != "" || defView.WakeBatchThreshold != protocol.DefaultCompanionWakeBatchThreshold {
		t.Fatalf("unexpected default companion settings: %+v", defView)
	}

	bCode, bRaw := env.doAPI(t, http.MethodGet, "/api/bootstrap", nil, nil)
	if bCode != http.StatusOK {
		t.Fatalf("GET /api/bootstrap = %d: %s", bCode, string(bRaw))
	}
	var boot protocol.BootstrapResponse
	_ = json.Unmarshal(bRaw, &boot)
	if boot.CompanionSettings == nil || boot.CompanionSettings.DisplayName != protocol.DefaultCompanionDisplayName || boot.CompanionSettings.WakeBatchThreshold != protocol.DefaultCompanionWakeBatchThreshold {
		t.Fatalf("expected default CompanionSettings in bootstrap, got %+v", boot.CompanionSettings)
	}

	// Subscribe to /ws/client to verify EventCompanionSettingsChanged broadcasts.
	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/ws/client?sinceSeq=0"
	wsConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial /ws/client: %v", err)
	}
	defer wsConn.CloseNow()

	compEvents := make(chan protocol.EventRecord, 16)
	replayDone := make(chan struct{})
	go func() {
		replayed := false
		for {
			_, data, rErr := wsConn.Read(ctx)
			if rErr != nil {
				return
			}
			var frame protocol.WSServerMessage
			if json.Unmarshal(data, &frame) != nil {
				continue
			}
			if frame.Type == protocol.WSMessageReplayEnd && !replayed {
				replayed = true
				close(replayDone)
				continue
			}
			if (frame.Type == protocol.WSMessageEvent || frame.Type == protocol.WSMessageReplay) && frame.Event != nil {
				if frame.Event.Kind == protocol.EventCompanionSettingsChanged {
					compEvents <- *frame.Event
				}
			}
		}
	}()
	select {
	case <-replayDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for /ws/client replay_end")
	}

	// 2. DisplayName normalization: trim, collapse control chars, cap 32 runes, empty -> "Hebi8".
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"trim_and_control", "  \tNova\r\n\x00Prime \x07 ", "Nova Prime"},
		{"truncate_32_runes", strings.Repeat("蛇", 40), strings.Repeat("蛇", 32)},
		{"empty_defaults", "  \n\t\x00  ", protocol.DefaultCompanionDisplayName},
	} {
		in := tc.in
		pCode, pRaw := env.doAPI(t, http.MethodPatch, "/api/settings/companion", protocol.UpdateCompanionSettingsRequest{
			DisplayName: &in,
		}, nil)
		if pCode != http.StatusOK {
			t.Fatalf("%s: PATCH /api/settings/companion = %d: %s", tc.name, pCode, string(pRaw))
		}
		var got protocol.CompanionSettingsView
		_ = json.Unmarshal(pRaw, &got)
		if got.DisplayName != tc.want || utf8.RuneCountInString(got.DisplayName) > 32 {
			t.Fatalf("%s: got displayName=%q want %q", tc.name, got.DisplayName, tc.want)
		}
		select {
		case ev := <-compEvents:
			if ev.Payload["displayName"] != tc.want {
				t.Fatalf("%s: unexpected WS payload %+v", tc.name, ev.Payload)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: timed out waiting for settings.companion_changed WS event", tc.name)
		}
	}

	// 3. Invalid or nonexistent avatarSha256 MUST fail with 400 ERR_INVALID_AVATAR_BLOB.
	missingHex := strings.Repeat("a", 64)
	upperHex := strings.Repeat("A", 64)
	for _, bad := range []string{"not-a-sha", upperHex, missingHex} {
		val := bad
		badCode, badRaw := env.doAPI(t, http.MethodPatch, "/api/settings/companion", protocol.UpdateCompanionSettingsRequest{
			AvatarSha256: &val,
		}, nil)
		if badCode != http.StatusBadRequest || !strings.Contains(string(badRaw), "ERR_INVALID_AVATAR_BLOB") {
			t.Fatalf("bad avatar %q expected 400 ERR_INVALID_AVATAR_BLOB, got %d: %s", bad, badCode, string(badRaw))
		}
	}

	// 4. Upload a real blob via PUT /api/blobs/{sha256}, bind it as avatar, check ref_count & bootstrap, then clear it.
	imgBytes := []byte("\x89PNG\r\n\x1a\nfake-avatar-png")
	sum := sha256.Sum256(imgBytes)
	avatarSha := hex.EncodeToString(sum[:])

	putReq, _ := http.NewRequest(http.MethodPut, env.ts.URL+"/api/blobs/"+avatarSha, bytes.NewReader(imgBytes))
	putReq.Header.Set("X-Orbit-Request", "1")
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatalf("PUT /api/blobs: %v", err)
	}
	putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/blobs status = %d", putResp.StatusCode)
	}

	customName := "Lumi"
	pCode, pRaw := env.doAPI(t, http.MethodPatch, "/api/settings/companion", protocol.UpdateCompanionSettingsRequest{
		DisplayName:  &customName,
		AvatarSha256: &avatarSha,
	}, nil)
	if pCode != http.StatusOK {
		t.Fatalf("PATCH companion with avatar = %d: %s", pCode, string(pRaw))
	}
	var bound protocol.CompanionSettingsView
	_ = json.Unmarshal(pRaw, &bound)
	if bound.DisplayName != "Lumi" || bound.AvatarSha256 != avatarSha {
		t.Fatalf("unexpected bound companion settings: %+v", bound)
	}

	select {
	case ev := <-compEvents:
		if ev.Payload["displayName"] != "Lumi" || ev.Payload["avatarSha256"] != avatarSha {
			t.Fatalf("unexpected avatar WS event payload: %+v", ev.Payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for avatar settings.companion_changed event")
	}

	blobRec, err := env.st.GetBlobRecord(ctx, avatarSha)
	if err != nil || blobRec.RefCount != 1 {
		t.Fatalf("expected avatar blob ref_count=1, got %+v err=%v", blobRec, err)
	}

	bCode, bRaw = env.doAPI(t, http.MethodGet, "/api/bootstrap", nil, nil)
	if bCode != http.StatusOK {
		t.Fatalf("GET /api/bootstrap after update = %d: %s", bCode, string(bRaw))
	}
	var bootAfter protocol.BootstrapResponse
	_ = json.Unmarshal(bRaw, &bootAfter)
	if bootAfter.CompanionSettings == nil || bootAfter.CompanionSettings.DisplayName != "Lumi" || bootAfter.CompanionSettings.AvatarSha256 != avatarSha {
		t.Fatalf("bootstrap missing updated companion settings: %+v", bootAfter.CompanionSettings)
	}

	// Non-empty whitespace-only and whitespace-padded avatarSha256 MUST fail with 400 ERR_INVALID_AVATAR_BLOB
	// and MUST NOT clear or overwrite the existing avatar.
	for _, bad := range []string{"   ", "\t\n", " " + avatarSha + " "} {
		val := bad
		wsCode, wsRaw := env.doAPI(t, http.MethodPatch, "/api/settings/companion", protocol.UpdateCompanionSettingsRequest{
			AvatarSha256: &val,
		}, nil)
		if wsCode != http.StatusBadRequest || !strings.Contains(string(wsRaw), "ERR_INVALID_AVATAR_BLOB") {
			t.Fatalf("whitespace avatar %q expected 400 ERR_INVALID_AVATAR_BLOB, got %d: %s", bad, wsCode, string(wsRaw))
		}
	}
	stillBound, err := env.st.GetCompanionSettings(ctx)
	if err != nil || stillBound.AvatarSha256 != avatarSha {
		t.Fatalf("whitespace avatar PATCH must preserve existing avatar %s, got %+v err=%v", avatarSha, stillBound, err)
	}

	// Clearing avatarSha256 with exact empty string resets avatar and decrements ref_count back to 0.
	empty := ""
	cCode, cRaw := env.doAPI(t, http.MethodPatch, "/api/settings/companion", protocol.UpdateCompanionSettingsRequest{
		AvatarSha256: &empty,
	}, nil)
	if cCode != http.StatusOK {
		t.Fatalf("PATCH clear avatar = %d: %s", cCode, string(cRaw))
	}
	var cleared protocol.CompanionSettingsView
	_ = json.Unmarshal(cRaw, &cleared)
	if cleared.DisplayName != "Lumi" || cleared.AvatarSha256 != "" {
		t.Fatalf("expected cleared avatar keeping displayName=Lumi, got %+v", cleared)
	}
	blobRecAfter, err := env.st.GetBlobRecord(ctx, avatarSha)
	if err != nil || blobRecAfter.RefCount != 0 {
		t.Fatalf("expected avatar blob ref_count=0 after clear, got %+v err=%v", blobRecAfter, err)
	}

	// 4b. WakeBatchThreshold validation (< 1 or > 20 -> 400 ERR_INVALID_INPUT), valid updates persist & broadcast.
	for _, badThresh := range []int{-1, 0, 21} {
		v := badThresh
		badCode, badRaw := env.doAPI(t, http.MethodPatch, "/api/settings/companion", protocol.UpdateCompanionSettingsRequest{
			WakeBatchThreshold: &v,
		}, nil)
		if badCode != http.StatusBadRequest || !strings.Contains(string(badRaw), "ERR_INVALID_INPUT") {
			t.Fatalf("wakeBatchThreshold=%d expected 400 ERR_INVALID_INPUT, got %d: %s", badThresh, badCode, string(badRaw))
		}
	}
	for _, validThresh := range []int{1, 5} {
		v := validThresh
		okCode, okRaw := env.doAPI(t, http.MethodPatch, "/api/settings/companion", protocol.UpdateCompanionSettingsRequest{
			WakeBatchThreshold: &v,
		}, nil)
		if okCode != http.StatusOK {
			t.Fatalf("wakeBatchThreshold=%d expected 200, got %d: %s", validThresh, okCode, string(okRaw))
		}
		var updated protocol.CompanionSettingsView
		_ = json.Unmarshal(okRaw, &updated)
		if updated.WakeBatchThreshold != validThresh {
			t.Fatalf("expected wakeBatchThreshold=%d, got %+v", validThresh, updated)
		}
		// Drain any prior avatar-clear WS event until we see matching wakeBatchThreshold.
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev := <-compEvents:
				if num, ok := ev.Payload["wakeBatchThreshold"].(float64); ok && int(num) == validThresh {
					goto gotBatchEvent
				}
			case <-deadline:
				t.Fatalf("timed out waiting for wakeBatchThreshold=%d WS event", validThresh)
			}
		}
	gotBatchEvent:
	}
	bCode, bRaw = env.doAPI(t, http.MethodGet, "/api/bootstrap", nil, nil)
	var bootBatch protocol.BootstrapResponse
	_ = json.Unmarshal(bRaw, &bootBatch)
	if bCode != http.StatusOK || bootBatch.CompanionSettings == nil || bootBatch.CompanionSettings.WakeBatchThreshold != 5 {
		t.Fatalf("expected bootstrap wakeBatchThreshold=5, got %d %+v", bCode, bootBatch.CompanionSettings)
	}

	// 5. Worker-bound ock_ client token: GET allowed, PATCH rejected with 403 ERR_WORKER_RESTRICTED.
	now := time.Now().UnixMilli()
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO machines (machine_id, transport_mode, status, role, capabilities_json, resources_json, updated_at)
		VALUES ('worker-comp', 'remote_ws', 'online', 'worker', '["aux"]', '{}', ?)
	`, now); err != nil {
		t.Fatalf("insert worker machine: %v", err)
	}
	workerToken, _, err := env.st.CreateClientToken(ctx, "worker-cli", "cli", "worker-comp")
	if err != nil {
		t.Fatalf("CreateClientToken: %v", err)
	}

	gReq := httptest.NewRequest(http.MethodGet, "/api/settings/companion", nil)
	gReq.RemoteAddr = "127.0.0.1:5000"
	gReq.Header.Set("Authorization", "Bearer "+workerToken)
	gRec := httptest.NewRecorder()
	env.srv.Handler().ServeHTTP(gRec, gReq)
	if gRec.Code != http.StatusOK {
		t.Fatalf("worker GET /api/settings/companion expected 200, got %d: %s", gRec.Code, gRec.Body.String())
	}

	wReq := httptest.NewRequest(http.MethodPatch, "/api/settings/companion", strings.NewReader(`{"displayName":"Hijacked"}`))
	wReq.RemoteAddr = "127.0.0.1:5000"
	wReq.Header.Set("Authorization", "Bearer "+workerToken)
	wRec := httptest.NewRecorder()
	env.srv.Handler().ServeHTTP(wRec, wReq)
	if wRec.Code != http.StatusForbidden || !strings.Contains(wRec.Body.String(), "ERR_WORKER_RESTRICTED") {
		t.Fatalf("worker PATCH /api/settings/companion expected 403 ERR_WORKER_RESTRICTED, got %d: %s", wRec.Code, wRec.Body.String())
	}
}

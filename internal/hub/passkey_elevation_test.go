package hub

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func testCBORHdr(major byte, n int) []byte {
	switch {
	case n < 24:
		return []byte{major<<5 | byte(n)}
	case n < 256:
		return []byte{major<<5 | 24, byte(n)}
	default:
		b := make([]byte, 3)
		b[0] = major<<5 | 25
		binary.BigEndian.PutUint16(b[1:], uint16(n))
		return b
	}
}

func testCBORBytes(b []byte) []byte { return append(testCBORHdr(2, len(b)), b...) }
func testCBORText(s string) []byte  { return append(testCBORHdr(3, len(s)), s...) }
func testCBORInt(v int) []byte {
	if v >= 0 {
		return testCBORHdr(0, v)
	}
	return testCBORHdr(1, -1-v)
}

func makeTestAttestationObject(rpID string, credID []byte, pub *ecdsa.PublicKey, flags byte, signCount uint32) []byte {
	x := make([]byte, 32)
	y := make([]byte, 32)
	pub.X.FillBytes(x)
	pub.Y.FillBytes(y)
	var cose []byte
	cose = append(cose, testCBORHdr(5, 5)...)
	cose = append(cose, testCBORInt(1)...)
	cose = append(cose, testCBORInt(2)...)
	cose = append(cose, testCBORInt(3)...)
	cose = append(cose, testCBORInt(-7)...)
	cose = append(cose, testCBORInt(-1)...)
	cose = append(cose, testCBORInt(1)...)
	cose = append(cose, testCBORInt(-2)...)
	cose = append(cose, testCBORBytes(x)...)
	cose = append(cose, testCBORInt(-3)...)
	cose = append(cose, testCBORBytes(y)...)

	rpHash := sha256.Sum256([]byte(rpID))
	var authData []byte
	authData = append(authData, rpHash[:]...)
	authData = append(authData, flags)
	var cnt [4]byte
	binary.BigEndian.PutUint32(cnt[:], signCount)
	authData = append(authData, cnt[:]...)
	authData = append(authData, make([]byte, 16)...) // AAGUID
	var lenBuf [2]byte
	binary.BigEndian.PutUint16(lenBuf[:], uint16(len(credID)))
	authData = append(authData, lenBuf[:]...)
	authData = append(authData, credID...)
	authData = append(authData, cose...)

	var att []byte
	att = append(att, testCBORHdr(5, 2)...)
	att = append(att, testCBORText("fmt")...)
	att = append(att, testCBORText("none")...)
	att = append(att, testCBORText("authData")...)
	att = append(att, testCBORBytes(authData)...)
	return att
}

func makeTestAuthData(rpID string, flags byte, signCount uint32) []byte {
	rpHash := sha256.Sum256([]byte(rpID))
	var authData []byte
	authData = append(authData, rpHash[:]...)
	authData = append(authData, flags)
	var cnt [4]byte
	binary.BigEndian.PutUint32(cnt[:], signCount)
	authData = append(authData, cnt[:]...)
	return authData
}

func signTestAssertion(t *testing.T, priv *ecdsa.PrivateKey, typ, challenge, origin, rpID string, flags byte, signCount uint32) (clientDataB64, authDataB64, sigB64 string) {
	t.Helper()
	cd, err := json.Marshal(map[string]any{
		"type":        typ,
		"challenge":   challenge,
		"origin":      origin,
		"crossOrigin": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	ad := makeTestAuthData(rpID, flags, signCount)
	cdHash := sha256.Sum256(cd)
	msg := sha256.Sum256(append(append([]byte{}, ad...), cdHash[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, priv, msg[:])
	if err != nil {
		t.Fatal(err)
	}
	return armB64.EncodeToString(cd), armB64.EncodeToString(ad), armB64.EncodeToString(sig)
}

func newPasskeyTestServer(t *testing.T, hubOrigin string) (*Server, *store.Store, string, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "orbit.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv, err := NewServer(ctx, ServerOptions{
		Store: st,
		HubConfig: protocol.HubConfig{
			ListenAddr: "127.0.0.1:0",
			DataDir:    tmp,
			HubOrigin:  hubOrigin,
			DevToken:   "dev-secret",
		},
		DisableAutoBus: true,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(srv.Shutdown)

	// Register one full node and one worker node in SQLite.
	if err := st.SyncRegistry(ctx, tmp, protocol.ProjectsConfig{SchemaVersion: 1, Projects: map[string]protocol.ProjectConfig{}}, protocol.MachinesConfig{
		SchemaVersion: 1,
		Machines: map[string]protocol.MachineConfig{
			"full-1": {
				DisplayName: "Full Node",
				Transport:   protocol.TransportRemoteWS,
			},
			"worker-1": {
				DisplayName: "Worker One",
				Transport:   protocol.TransportRemoteWS,
			},
			"worker-2": {
				DisplayName: "Worker Two",
				Transport:   protocol.TransportRemoteWS,
			},
		},
	}); err != nil {
		t.Fatalf("sync registry: %v", err)
	}
	workerRole := protocol.MachineRoleWorker
	if _, err := st.UpdateMachineMetadata(ctx, "worker-1", protocol.UpdateMachineRequest{Role: &workerRole}, "test"); err != nil {
		t.Fatalf("set worker-1 role: %v", err)
	}
	if _, err := st.UpdateMachineMetadata(ctx, "worker-2", protocol.UpdateMachineRequest{Role: &workerRole}, "test"); err != nil {
		t.Fatalf("set worker-2 role: %v", err)
	}
	if err := srv.refreshEffectiveRegistry(ctx); err != nil {
		t.Fatalf("refresh registry: %v", err)
	}

	workerTok, _, err := st.CreateClientToken(ctx, "worker-1 cli", "client", "worker-1")
	if err != nil {
		t.Fatalf("create worker client token: %v", err)
	}
	fullTok, _, err := st.CreateClientToken(ctx, "full-1 cli", "client", "full-1")
	if err != nil {
		t.Fatalf("create full client token: %v", err)
	}
	return srv, st, workerTok, fullTok
}

func doArmReq(t *testing.T, srv *Server, method, path string, body any, cookies []*http.Cookie, headers map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.RemoteAddr = "127.0.0.1:54321"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestPasskeyOriginValidationAndArmPage(t *testing.T) {
	t.Parallel()
	srv, _, _, _ := newPasskeyTestServer(t, "http://127.0.0.1:4310")

	// Standalone /arm page serves cold-moon-rock HTML with strict CSP.
	pageRec, _ := doArmReq(t, srv, http.MethodGet, "/arm", nil, nil, nil)
	if pageRec.Code != http.StatusOK {
		t.Fatalf("GET /arm status=%d", pageRec.Code)
	}
	if csp := pageRec.Header().Get("Content-Security-Policy"); csp == "" {
		t.Fatalf("missing CSP header on /arm")
	}

	// Raw IP literal 127.0.0.1 must be rejected for WebAuthn ceremonies.
	rec, out := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/challenge", map[string]any{
		"purpose": "register",
	}, nil, map[string]string{
		"Origin":          "http://127.0.0.1:4310",
		"X-Orbit-Request": "1",
		"X-Orbit-Dev-Token": "dev-secret",
	})
	if rec.Code != http.StatusBadRequest || out["code"] != "ERR_WEBAUTHN_DOMAIN_REQUIRED" {
		t.Fatalf("expected 400 ERR_WEBAUTHN_DOMAIN_REQUIRED for 127.0.0.1, got %d %v", rec.Code, out)
	}

	// HTTPS Tailscale domain and localhost HTTP are accepted.
	if _, rpID, isHTTPS, code, _ := validateWebAuthnOrigin("https://hub.example.test:8443"); code != "" || !isHTTPS || rpID != "hub.example.test" {
		t.Fatalf("expected HTTPS ts.net valid, got rpID=%s https=%v code=%s", rpID, isHTTPS, code)
	}
	if _, rpID, isHTTPS, code, _ := validateWebAuthnOrigin("http://localhost:4310"); code != "" || isHTTPS || rpID != "localhost" {
		t.Fatalf("expected http://localhost valid, got rpID=%s https=%v code=%s", rpID, isHTTPS, code)
	}
}

func TestPasskeyEnrollmentRotationAndVerification(t *testing.T) {
	t.Parallel()
	const origin = "https://hub.example.test:8443"
	const rpID = "hub.example.test"
	srv, st, workerTok, _ := newPasskeyTestServer(t, origin)

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	credID := []byte("orbit-test-cred-id-0001")
	credIDB64 := armB64.EncodeToString(credID)

	// 1. Setup-token enrollment + atomic 1-time burn.
	setupTok := "setup_tok_once_123456"
	if err := st.CreatePasskeySetupToken(context.Background(), armDigest(setupTok), false, time.Now().Add(5*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	chRec, chOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/challenge", map[string]any{
		"purpose":    "register",
		"setupToken": setupTok,
	}, nil, map[string]string{
		"Origin":          origin,
		"X-Orbit-Request": "1",
	})
	if chRec.Code != http.StatusOK {
		t.Fatalf("register challenge failed: %d %v", chRec.Code, chOut)
	}
	chalCookies := chRec.Result().Cookies()
	cdReg, _ := json.Marshal(map[string]any{
		"type":        "webauthn.create",
		"challenge":   chOut["challenge"].(string),
		"origin":      origin,
		"crossOrigin": false,
	})
	att := makeTestAttestationObject(rpID, credID, &priv.PublicKey, 0x45, 0) // UP=1, UV=1, AT=1
	regRec, regOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/verify", map[string]any{
		"purpose":    "register",
		"setupToken": setupTok,
		"credential": map[string]any{
			"id": credIDB64,
			"response": map[string]any{
				"clientDataJSON":    armB64.EncodeToString(cdReg),
				"attestationObject": armB64.EncodeToString(att),
			},
		},
	}, chalCookies, map[string]string{
		"Origin":          origin,
		"X-Orbit-Request": "1",
	})
	if regRec.Code != http.StatusOK || regOut["passkeyEnrolled"] != true {
		t.Fatalf("register verify failed: %d %v", regRec.Code, regOut)
	}

	// Single-use challenge burn: reusing the same cookie/challenge fails.
	replayRec, _ := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/verify", map[string]any{
		"purpose": "register",
	}, chalCookies, map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
	if replayRec.Code != http.StatusForbidden {
		t.Fatalf("reused challenge must return 403, got %d", replayRec.Code)
	}

	// Reusing burned setup token must fail.
	reuseRec, _ := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/challenge", map[string]any{
		"purpose":    "register",
		"setupToken": setupTok,
	}, nil, map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
	if reuseRec.Code != http.StatusForbidden {
		t.Fatalf("burned setup token must return 403, got %d", reuseRec.Code)
	}

	// Full operator / dev-token cannot overwrite already-enrolled Passkey without --replace setup token.
	overwriteRec, _ := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/challenge", map[string]any{
		"purpose": "register",
	}, nil, map[string]string{
		"Origin":            origin,
		"X-Orbit-Request":   "1",
		"X-Orbit-Dev-Token": "dev-secret",
	})
	if overwriteRec.Code != http.StatusConflict {
		t.Fatalf("overwrite without --replace token must return 409, got %d", overwriteRec.Code)
	}

	// Setup token with allowReplace=false cannot overwrite enrolled credential.
	noRepTok := "setup_tok_no_replace"
	if err := st.CreatePasskeySetupToken(context.Background(), armDigest(noRepTok), false, time.Now().Add(5*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	noRepRec, _ := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/challenge", map[string]any{
		"purpose":    "register",
		"setupToken": noRepTok,
	}, nil, map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
	if noRepRec.Code != http.StatusConflict {
		t.Fatalf("non-replace setup token must return 409, got %d", noRepRec.Code)
	}

	// Omitting X-Orbit-Request: 1 on non-browser POST /api/v1/arm/requests must fail closed with 403.
	noHdrReqRec, noHdrReqOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/requests", map[string]any{
		"ttlSeconds": 1800,
	}, nil, map[string]string{
		"Authorization": "Bearer " + workerTok,
	})
	if noHdrReqRec.Code != http.StatusForbidden || noHdrReqOut["code"] != "ERR_MISSING_REQUEST_HEADER" {
		t.Fatalf("expected 403 ERR_MISSING_REQUEST_HEADER for /api/v1/arm/requests without header, got %d %v", noHdrReqRec.Code, noHdrReqOut)
	}

	// Worker creates an arm request and long-polls.
	reqRec, reqOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/requests", map[string]any{
		"ttlSeconds": 1800,
	}, nil, map[string]string{
		"Authorization":   "Bearer " + workerTok,
		"X-Orbit-Request": "1",
	})
	if reqRec.Code != http.StatusCreated {
		t.Fatalf("create arm request failed: %d %v", reqRec.Code, reqOut)
	}
	requestID := reqOut["requestId"].(string)
	pollToken := reqOut["pollToken"].(string)

	// Worker cannot create arm request for another machine.
	otherRec, _ := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/requests", map[string]any{
		"machineId": "worker-2",
	}, nil, map[string]string{"Authorization": "Bearer " + workerTok, "X-Orbit-Request": "1"})
	if otherRec.Code != http.StatusForbidden {
		t.Fatalf("worker requesting for another machine must fail 403, got %d", otherRec.Code)
	}

	// Worker cannot reject or disarm another machine.
	rejWorkerRec, _ := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/requests/"+requestID+"/reject", map[string]any{}, nil, map[string]string{
		"Authorization":   "Bearer " + workerTok,
		"X-Orbit-Request": "1",
	})
	if rejWorkerRec.Code != http.StatusForbidden {
		t.Fatalf("worker rejecting request must fail 403, got %d", rejWorkerRec.Code)
	}
	disWorkerRec, _ := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/disarm", map[string]any{
		"machineId": "worker-2",
	}, nil, map[string]string{"Authorization": "Bearer " + workerTok, "X-Orbit-Request": "1"})
	if disWorkerRec.Code != http.StatusForbidden {
		t.Fatalf("worker disarming another machine must fail 403, got %d", disWorkerRec.Code)
	}

	// Public GET /api/v1/arm/requests/{id} never leaks pollToken.
	pubRec, pubOut := doArmReq(t, srv, http.MethodGet, "/api/v1/arm/requests/"+requestID, nil, nil, nil)
	if pubRec.Code != http.StatusOK || pubOut["pollToken"] != nil || pubOut["state"] != "pending" {
		t.Fatalf("unexpected public request view: %d %v", pubRec.Code, pubOut)
	}

	// UV=0 and wrong rpIdHash rejected.
	for _, tc := range []struct {
		name  string
		rpID  string
		flags byte
	}{
		{"uv_zero", rpID, 0x01},
		{"up_zero", rpID, 0x04},
		{"wrong_rp", "evil.example.com", 0x05},
	} {
		oRec, oOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/challenge", map[string]any{
			"purpose":   "arm",
			"requestId": requestID,
		}, nil, map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
		if oRec.Code != http.StatusOK {
			t.Fatalf("%s challenge failed: %d", tc.name, oRec.Code)
		}
		cdB, adB, sigB := signTestAssertion(t, priv, "webauthn.get", oOut["challenge"].(string), origin, tc.rpID, tc.flags, 0)
		vRec, _ := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/verify", map[string]any{
			"purpose":   "arm",
			"requestId": requestID,
			"credential": map[string]any{
				"id": credIDB64,
				"response": map[string]any{
					"clientDataJSON":    cdB,
					"authenticatorData": adB,
					"signature":         sigB,
				},
			},
		}, oRec.Result().Cookies(), map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
		if vRec.Code != http.StatusForbidden {
			t.Fatalf("%s should fail 403, got %d", tc.name, vRec.Code)
		}
	}

	// Start long-poll in background and approve with synced signCount 0 -> 0.
	pollDone := make(chan struct{})
	var pollStatus int
	var pollState string
	go func() {
		defer close(pollDone)
		pr, po := doArmReq(t, srv, http.MethodGet, "/api/v1/arm/requests/"+requestID+"?waitMs=5000", nil, nil, map[string]string{
			"X-Orbit-Arm-Poll-Token": pollToken,
		})
		pollStatus = pr.Code
		if s, ok := po["state"].(string); ok {
			pollState = s
		}
	}()
	time.Sleep(30 * time.Millisecond)
	startWake := time.Now()

	aOptRec, aOptOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/challenge", map[string]any{
		"purpose":   "arm",
		"requestId": requestID,
	}, nil, map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
	cdB, adB, sigB := signTestAssertion(t, priv, "webauthn.get", aOptOut["challenge"].(string), origin, rpID, 0x05, 0)
	aVerRec, aVerOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/verify", map[string]any{
		"purpose":   "arm",
		"requestId": requestID,
		"credential": map[string]any{
			"id": credIDB64,
			"response": map[string]any{
				"clientDataJSON":    cdB,
				"authenticatorData": adB,
				"signature":         sigB,
			},
		},
	}, aOptRec.Result().Cookies(), map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
	if aVerRec.Code != http.StatusOK || aVerOut["armed"] != true {
		t.Fatalf("arm verify 0->0 failed: %d %v", aVerRec.Code, aVerOut)
	}

	select {
	case <-pollDone:
	case <-time.After(1 * time.Second):
		t.Fatal("long-poll did not wake up after approval")
	}
	if time.Since(startWake) > 500*time.Millisecond {
		t.Fatalf("long-poll wake took too long: %s", time.Since(startWake))
	}
	if pollStatus != http.StatusOK || pollState != "approved" {
		t.Fatalf("unexpected poll result: status=%d state=%s", pollStatus, pollState)
	}

	// Anti-escalation: even while armed via real Passkey, worker STILL cannot PATCH /api/machines or POST /api/pairing/codes.
	patchRec, patchOut := doArmReq(t, srv, http.MethodPatch, "/api/machines/worker-1", map[string]any{
		"role": "full",
	}, nil, map[string]string{"Authorization": "Bearer " + workerTok})
	if patchRec.Code != http.StatusForbidden || patchOut["code"] != "ERR_WORKER_RESTRICTED" {
		t.Fatalf("armed worker PATCH /api/machines must return 403 ERR_WORKER_RESTRICTED, got %d %v", patchRec.Code, patchOut)
	}
	pairRec, pairOut := doArmReq(t, srv, http.MethodPost, "/api/pairing/codes", map[string]any{
		"scope": "both",
	}, nil, map[string]string{"Authorization": "Bearer " + workerTok})
	if pairRec.Code != http.StatusForbidden || pairOut["code"] != "ERR_WORKER_RESTRICTED" {
		t.Fatalf("armed worker POST /api/pairing/codes must return 403 ERR_WORKER_RESTRICTED, got %d %v", pairRec.Code, pairOut)
	}

	// signCount advance to 5 succeeds, then rollback 5 -> 5 is rejected.
	o5Rec, o5Out := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/challenge", map[string]any{
		"purpose":   "arm",
		"machineId": "worker-1",
	}, nil, map[string]string{"Origin": origin, "X-Orbit-Request": "1", "X-Orbit-Dev-Token": "dev-secret"})
	cd5, ad5, sig5 := signTestAssertion(t, priv, "webauthn.get", o5Out["challenge"].(string), origin, rpID, 0x05, 5)
	v5Rec, _ := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/verify", map[string]any{
		"purpose": "arm",
		"credential": map[string]any{
			"id": credIDB64,
			"response": map[string]any{"clientDataJSON": cd5, "authenticatorData": ad5, "signature": sig5},
		},
	}, o5Rec.Result().Cookies(), map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
	if v5Rec.Code != http.StatusOK {
		t.Fatalf("signCount 0->5 failed: %d", v5Rec.Code)
	}

	o5bRec, o5bOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/challenge", map[string]any{
		"purpose":   "arm",
		"machineId": "worker-1",
	}, nil, map[string]string{"Origin": origin, "X-Orbit-Request": "1", "X-Orbit-Dev-Token": "dev-secret"})
	cd5b, ad5b, sig5b := signTestAssertion(t, priv, "webauthn.get", o5bOut["challenge"].(string), origin, rpID, 0x05, 5)
	v5bRec, v5bOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/verify", map[string]any{
		"purpose": "arm",
		"credential": map[string]any{
			"id": credIDB64,
			"response": map[string]any{"clientDataJSON": cd5b, "authenticatorData": ad5b, "signature": sig5b},
		},
	}, o5bRec.Result().Cookies(), map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
	if v5bRec.Code != http.StatusForbidden || v5bOut["code"] != "ERR_SIGN_COUNT_ROLLBACK" {
		t.Fatalf("signCount 5->5 must fail with 403 ERR_SIGN_COUNT_ROLLBACK, got %d %v", v5bRec.Code, v5bOut)
	}

	// Disarm without X-Orbit-Request: 1 must fail closed with 403.
	noHdrDisRec, noHdrDisOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/disarm", map[string]any{}, nil, map[string]string{
		"Authorization": "Bearer " + workerTok,
	})
	if noHdrDisRec.Code != http.StatusForbidden || noHdrDisOut["code"] != "ERR_MISSING_REQUEST_HEADER" {
		t.Fatalf("expected 403 ERR_MISSING_REQUEST_HEADER for /api/v1/arm/disarm without header, got %d %v", noHdrDisRec.Code, noHdrDisOut)
	}

	// Self-disarm revokes lease immediately.
	dRec, dOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/disarm", map[string]any{}, nil, map[string]string{
		"Authorization":   "Bearer " + workerTok,
		"X-Orbit-Request": "1",
	})
	if dRec.Code != http.StatusOK || dOut["disarmed"] != true {
		t.Fatalf("self disarm failed: %d %v", dRec.Code, dOut)
	}
	if armed, _ := srv.MeshElevationGate().MachineArmStatus("worker-1"); armed {
		t.Fatal("worker-1 should be disarmed after POST /api/v1/arm/disarm")
	}
}

func TestArmTerminalTransitionSerialization(t *testing.T) {
	t.Parallel()
	const origin = "https://hub.example.test:8443"
	const rpID = "hub.example.test"
	srv, st, workerTok, _ := newPasskeyTestServer(t, origin)

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	credID := []byte("orbit-test-cred-serial-01")
	credIDB64 := armB64.EncodeToString(credID)

	// Enroll passkey first.
	rRec, rOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/challenge", map[string]any{
		"purpose": "register",
	}, nil, map[string]string{"Origin": origin, "X-Orbit-Request": "1", "X-Orbit-Dev-Token": "dev-secret"})
	if rRec.Code != http.StatusOK {
		t.Fatalf("register challenge failed: %d %v", rRec.Code, rOut)
	}
	cdBytes, _ := json.Marshal(map[string]any{
		"type":        "webauthn.create",
		"challenge":   rOut["challenge"].(string),
		"origin":      origin,
		"crossOrigin": false,
	})
	cd := armB64.EncodeToString(cdBytes)
	att := armB64.EncodeToString(makeTestAttestationObject(rpID, credID, &priv.PublicKey, 0x45, 0))
	vRec, vOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/verify", map[string]any{
		"purpose": "register",
		"credential": map[string]any{
			"id":       credIDB64,
			"response": map[string]any{"clientDataJSON": cd, "attestationObject": att},
		},
	}, rRec.Result().Cookies(), map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
	if vRec.Code != http.StatusOK {
		t.Fatalf("register verify failed: %d %v", vRec.Code, vOut)
	}

	// (a) Create request #1, mint challenge, reject request #1, then attempt verify -> must return 409 and NOT arm.
	reqRec, reqOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/requests", map[string]any{}, nil, map[string]string{
		"Authorization":   "Bearer " + workerTok,
		"X-Orbit-Request": "1",
	})
	if reqRec.Code != http.StatusCreated {
		t.Fatalf("create arm request failed: %d %v", reqRec.Code, reqOut)
	}
	reqID := reqOut["requestId"].(string)

	cRec, cOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/challenge", map[string]any{
		"purpose":   "arm",
		"requestId": reqID,
	}, nil, map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
	if cRec.Code != http.StatusOK {
		t.Fatalf("arm challenge failed: %d %v", cRec.Code, cOut)
	}

	rejRec, rejOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/requests/"+reqID+"/reject", map[string]any{}, nil, map[string]string{
		"Origin":            origin,
		"X-Orbit-Request":   "1",
		"X-Orbit-Dev-Token": "dev-secret",
	})
	if rejRec.Code != http.StatusOK || rejOut["state"] != "rejected" {
		t.Fatalf("reject pending request failed: %d %v", rejRec.Code, rejOut)
	}

	// Rejecting again returns 409 without emitting a duplicate event.
	eventsBefore, _ := st.ListEventsPageWithWatched(context.Background(), 0, 0, 200, nil)
	rej2Rec, rej2Out := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/requests/"+reqID+"/reject", map[string]any{}, nil, map[string]string{
		"Origin":            origin,
		"X-Orbit-Request":   "1",
		"X-Orbit-Dev-Token": "dev-secret",
	})
	if rej2Rec.Code != http.StatusConflict || rej2Out["code"] != "ERR_ARM_REQUEST_FINALIZED" {
		t.Fatalf("duplicate reject must return 409 ERR_ARM_REQUEST_FINALIZED, got %d %v", rej2Rec.Code, rej2Out)
	}
	eventsAfter, _ := st.ListEventsPageWithWatched(context.Background(), 0, 0, 200, nil)
	if len(eventsAfter) != len(eventsBefore) {
		t.Fatalf("duplicate reject must not emit event: before=%d after=%d", len(eventsBefore), len(eventsAfter))
	}

	// Verifying the challenge after rejection must return 409 and keep worker-1 unarmed.
	cdA, adA, sigA := signTestAssertion(t, priv, "webauthn.get", cOut["challenge"].(string), origin, rpID, 0x05, 1)
	vaRec, vaOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/verify", map[string]any{
		"purpose": "arm",
		"credential": map[string]any{
			"id":       credIDB64,
			"response": map[string]any{"clientDataJSON": cdA, "authenticatorData": adA, "signature": sigA},
		},
	}, cRec.Result().Cookies(), map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
	if vaRec.Code != http.StatusConflict || vaOut["code"] != "ERR_ARM_REQUEST_FINALIZED" {
		t.Fatalf("verify on rejected request must return 409 ERR_ARM_REQUEST_FINALIZED, got %d %v", vaRec.Code, vaOut)
	}
	if armed, _ := srv.MeshElevationGate().MachineArmStatus("worker-1"); armed {
		t.Fatal("worker-1 must remain unarmed after verify on rejected request")
	}

	// (b) Create request #2, approve it, then rejecting the approved request returns 409 and leaves it armed.
	req2Rec, req2Out := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/requests", map[string]any{}, nil, map[string]string{
		"Authorization":   "Bearer " + workerTok,
		"X-Orbit-Request": "1",
	})
	if req2Rec.Code != http.StatusCreated {
		t.Fatalf("create arm request #2 failed: %d %v", req2Rec.Code, req2Out)
	}
	req2ID := req2Out["requestId"].(string)
	c2Rec, c2Out := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/challenge", map[string]any{
		"purpose":   "arm",
		"requestId": req2ID,
	}, nil, map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
	cd2, ad2, sig2 := signTestAssertion(t, priv, "webauthn.get", c2Out["challenge"].(string), origin, rpID, 0x05, 1)
	v2Rec, v2Out := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/verify", map[string]any{
		"purpose": "arm",
		"credential": map[string]any{
			"id":       credIDB64,
			"response": map[string]any{"clientDataJSON": cd2, "authenticatorData": ad2, "signature": sig2},
		},
	}, c2Rec.Result().Cookies(), map[string]string{"Origin": origin, "X-Orbit-Request": "1"})
	if v2Rec.Code != http.StatusOK || v2Out["armed"] != true {
		t.Fatalf("approve request #2 failed: %d %v", v2Rec.Code, v2Out)
	}
	rejAppRec, rejAppOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/requests/"+req2ID+"/reject", map[string]any{}, nil, map[string]string{
		"Origin":            origin,
		"X-Orbit-Request":   "1",
		"X-Orbit-Dev-Token": "dev-secret",
	})
	if rejAppRec.Code != http.StatusConflict || rejAppOut["code"] != "ERR_ARM_REQUEST_FINALIZED" {
		t.Fatalf("rejecting approved request must return 409 ERR_ARM_REQUEST_FINALIZED, got %d %v", rejAppRec.Code, rejAppOut)
	}
	if armed, _ := srv.MeshElevationGate().MachineArmStatus("worker-1"); !armed {
		t.Fatal("worker-1 must remain armed after rejected 409 on approved request")
	}
}

func TestArmApprovalURLCanonicalizesLoopbackAndPersistsEvents(t *testing.T) {
	t.Parallel()
	srv, st, workerTok, _ := newPasskeyTestServer(t, "http://127.0.0.1:4310")

	reqRec, reqOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/requests", map[string]any{}, nil, map[string]string{
		"Authorization":   "Bearer " + workerTok,
		"X-Orbit-Request": "1",
	})
	if reqRec.Code != http.StatusCreated {
		t.Fatalf("create arm request failed: %d %v", reqRec.Code, reqOut)
	}
	approveURL, _ := reqOut["approveUrl"].(string)
	if !strings.HasPrefix(approveURL, "http://localhost:4310/arm/") {
		t.Fatalf("expected loopback 127.0.0.1 origin canonicalized to localhost, got %q", approveURL)
	}

	events, err := st.ListEventsPageWithWatched(context.Background(), 0, 0, 200, nil)
	if err != nil {
		t.Fatalf("ListEventsPageWithWatched failed: %v", err)
	}
	foundRequested := false
	for _, ev := range events {
		if ev.StreamID == "hub:arm" && ev.Kind == "arm.requested" {
			foundRequested = true
			break
		}
	}
	if !foundRequested {
		t.Fatalf("expected persisted arm.requested event in SQLite events table, got %+v", events)
	}
}

func TestArmBroadcastDoesNotDeadlockWithWriteGateLock(t *testing.T) {
	t.Parallel()
	srv, _, workerTok, _ := newPasskeyTestServer(t, "https://hub.example.test:8443")

	// Simulate an in-flight HTTP request already holding s.writeGate.RLock() via fenceRequests,
	// while a concurrent handover blocks trying to acquire s.writeGate.Lock().
	srv.writeGate.RLock()
	lockAttempted := make(chan struct{})
	lockAcquired := make(chan struct{})
	go func() {
		close(lockAttempted)
		srv.writeGate.Lock()
		close(lockAcquired)
		srv.writeGate.Unlock()
	}()
	<-lockAttempted
	time.Sleep(25 * time.Millisecond)

	// Calling broadcastArmUpdate while holding RLock and with a writer queued must NOT deadlock.
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.broadcastArmUpdate(context.Background(), "arm.requested", "worker-1", "req-deadlock-check")
	}()

	select {
	case <-done:
		srv.writeGate.RUnlock()
	case <-time.After(3 * time.Second):
		srv.writeGate.RUnlock()
		t.Fatal("broadcastArmUpdate deadlocked while s.writeGate.Lock() was queued")
	}

	select {
	case <-lockAcquired:
	case <-time.After(3 * time.Second):
		t.Fatal("queued s.writeGate.Lock() never acquired after RUnlock")
	}

	// Sanity check full HTTP route through fenceRequests still completes normally.
	reqRec, reqOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/requests", map[string]any{}, nil, map[string]string{
		"Authorization":   "Bearer " + workerTok,
		"X-Orbit-Request": "1",
	})
	if reqRec.Code != http.StatusCreated {
		t.Fatalf("create arm request failed: %d %v", reqRec.Code, reqOut)
	}
}

func TestArmSetupLinkLifecycleAndAccessControl(t *testing.T) {
	t.Parallel()
	hubOrigin := "https://hub.example.ts.net"
	srv, _, workerTok, fullTok := newPasskeyTestServer(t, hubOrigin)

	// Worker-bound client token must fail closed with 403 ERR_WORKER_RESTRICTED.
	workerRec, workerOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/setup-link", map[string]any{}, nil, map[string]string{
		"Authorization":   "Bearer " + workerTok,
		"Origin":          hubOrigin,
		"X-Orbit-Request": "1",
	})
	if workerRec.Code != http.StatusForbidden || workerOut["code"] != "ERR_WORKER_RESTRICTED" {
		t.Fatalf("expected worker 403 ERR_WORKER_RESTRICTED, got %d %v", workerRec.Code, workerOut)
	}

	// Omitting X-Orbit-Request: 1 must fail closed with 403 ERR_MISSING_REQUEST_HEADER even for ock_ tokens.
	noHdrRec, noHdrOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/setup-link", map[string]any{}, nil, map[string]string{
		"Authorization": "Bearer " + fullTok,
		"Origin":        hubOrigin,
	})
	if noHdrRec.Code != http.StatusForbidden || noHdrOut["code"] != "ERR_MISSING_REQUEST_HEADER" {
		t.Fatalf("expected 403 ERR_MISSING_REQUEST_HEADER without X-Orbit-Request, got %d %v", noHdrRec.Code, noHdrOut)
	}

	// Authenticated full-role human succeeds when no Passkey is enrolled.
	okRec, okOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/setup-link", map[string]any{}, nil, map[string]string{
		"Authorization":   "Bearer " + fullTok,
		"Origin":          hubOrigin,
		"X-Orbit-Request": "1",
	})
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from setup-link, got %d %v", okRec.Code, okOut)
	}
	setupURL, _ := okOut["setupUrl"].(string)
	parsed, err := url.Parse(setupURL)
	if err != nil {
		t.Fatalf("invalid setupUrl %q: %v", setupURL, err)
	}
	if parsed.Scheme+"://"+parsed.Host != hubOrigin || parsed.Path != "/arm" {
		t.Fatalf("unexpected setupUrl %q", setupURL)
	}
	setupTok := parsed.Query().Get("setup")
	if setupTok == "" {
		t.Fatalf("missing setup query token in %q", setupURL)
	}

	// Verify the returned setup token actually completes Passkey enrollment.
	chalRec, chalOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/challenge", map[string]any{
		"purpose":    "register",
		"setupToken": setupTok,
	}, nil, map[string]string{
		"Origin":          hubOrigin,
		"X-Orbit-Request": "1",
	})
	if chalRec.Code != http.StatusOK {
		t.Fatalf("register challenge with setup token failed: %d %v", chalRec.Code, chalOut)
	}
	chal, _ := chalOut["challenge"].(string)
	rpID, _ := chalOut["rpId"].(string)
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	credID := []byte("setup-link-cred-1")
	attObj := makeTestAttestationObject(rpID, credID, &priv.PublicKey, 0x45, 1)
	cdJSON, err := json.Marshal(map[string]any{
		"type":        "webauthn.create",
		"challenge":   chal,
		"origin":      hubOrigin,
		"crossOrigin": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	verRec, verOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/verify", map[string]any{
		"purpose":    "register",
		"setupToken": setupTok,
		"credential": map[string]any{
			"id": armB64.EncodeToString(credID),
			"response": map[string]any{
				"clientDataJSON":    armB64.EncodeToString(cdJSON),
				"attestationObject": armB64.EncodeToString(attObj),
			},
		},
	}, chalRec.Result().Cookies(), map[string]string{
		"Origin":          hubOrigin,
		"X-Orbit-Request": "1",
	})
	if verRec.Code != http.StatusOK {
		t.Fatalf("register verify with setup token failed: %d %v", verRec.Code, verOut)
	}

	// Once a Passkey is enrolled, setup-link must reject with 409 ERR_PASSKEY_ALREADY_ENROLLED.
	dupRec, dupOut := doArmReq(t, srv, http.MethodPost, "/api/v1/arm/setup-link", map[string]any{}, nil, map[string]string{
		"Authorization":   "Bearer " + fullTok,
		"Origin":          hubOrigin,
		"X-Orbit-Request": "1",
	})
	if dupRec.Code != http.StatusConflict || dupOut["code"] != "ERR_PASSKEY_ALREADY_ENROLLED" {
		t.Fatalf("expected 409 ERR_PASSKEY_ALREADY_ENROLLED once enrolled, got %d %v", dupRec.Code, dupOut)
	}
}

func TestArmOriginPrecedenceBehindTailscaleServe(t *testing.T) {
	t.Parallel()
	srv, _, workerTok, fullTok := newPasskeyTestServer(t, "http://127.0.0.1:4310")
	srv.mu.Lock()
	srv.hubCfg.ListenAddr = "127.0.0.1:4310"
	srv.hubCfg.HubOrigin = "http://127.0.0.1:4310"
	srv.dynNet.TailscaleShared = true
	srv.dynNet.TailscaleOrigin = "https://hub.example.ts.net:8443"
	srv.mu.Unlock()

	tsHost := "hub.example.ts.net:8443"
	tsOrigin := "https://" + tsHost

	makeReq := func(path string, body map[string]any, bearer, host, proto, origin, remoteAddr string) (*httptest.ResponseRecorder, map[string]any) {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Host = host
		if remoteAddr != "" {
			req.RemoteAddr = remoteAddr
		}
		req.Header.Set("Content-Type", "application/json")
		if proto != "" {
			req.Header.Set("X-Forwarded-Proto", proto)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.Header.Set("X-Orbit-Request", "1")
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, out
	}

	// Remote proxied POST /api/v1/arm/requests mints Tailscale HTTPS approveUrl.
	reqRec, reqOut := makeReq("/api/v1/arm/requests", map[string]any{}, workerTok, tsHost, "https", "", "192.0.2.9:12345")
	if reqRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 from proxied POST /api/v1/arm/requests, got %d %v", reqRec.Code, reqOut)
	}
	if approveURL, _ := reqOut["approveUrl"].(string); !strings.HasPrefix(approveURL, tsOrigin+"/arm/") {
		t.Fatalf("expected approveUrl with %s prefix, got %q", tsOrigin, approveURL)
	}

	// Remote request with Tailscale Origin mints Tailscale HTTPS setupUrl.
	setupRemoteRec, setupRemoteOut := makeReq("/api/v1/arm/setup-link", map[string]any{}, fullTok, tsHost, "https", tsOrigin, "192.0.2.9:12345")
	if setupRemoteRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from remote POST /api/v1/arm/setup-link, got %d %v", setupRemoteRec.Code, setupRemoteOut)
	}
	if setupURL, _ := setupRemoteOut["setupUrl"].(string); !strings.HasPrefix(setupURL, tsOrigin+"/arm?setup=") {
		t.Fatalf("expected remote setupUrl with %s prefix, got %q", tsOrigin, setupURL)
	}

	// Local desktop request (loopback RemoteAddr + 127.0.0.1 Origin) still prefers active Tailscale HTTPS origin.
	setupLocalRec, setupLocalOut := makeReq("/api/v1/arm/setup-link", map[string]any{}, fullTok, "127.0.0.1:4310", "", "http://127.0.0.1:4310", "127.0.0.1:54321")
	if setupLocalRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from local desktop POST /api/v1/arm/setup-link, got %d %v", setupLocalRec.Code, setupLocalOut)
	}
	setupLocalURL, _ := setupLocalOut["setupUrl"].(string)
	if !strings.HasPrefix(setupLocalURL, tsOrigin+"/arm?setup=") {
		t.Fatalf("expected local desktop setupUrl with %s prefix, got %q", tsOrigin, setupLocalURL)
	}
	parsedLocal, err := url.Parse(setupLocalURL)
	if err != nil {
		t.Fatalf("invalid local setupUrl %q: %v", setupLocalURL, err)
	}
	setupTok := parsedLocal.Query().Get("setup")
	chalRec, chalOut := makeReq("/api/v1/arm/challenge", map[string]any{
		"purpose":    "register",
		"setupToken": setupTok,
	}, fullTok, tsHost, "https", tsOrigin, "192.0.2.9:12345")
	if chalRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from POST /api/v1/arm/challenge with Tailscale origin, got %d %v", chalRec.Code, chalOut)
	}

	// When TailscaleOrigin is empty (pure loopback Hub) and an unallowlisted Host arrives from non-loopback,
	// POST /api/v1/arm/setup-link must reject with 400 ERR_WEBAUTHN_DOMAIN_REQUIRED.
	srv2, _, _, fullTok2 := newPasskeyTestServer(t, "http://127.0.0.1:4310")
	srv2.mu.Lock()
	srv2.hubCfg.ListenAddr = "127.0.0.1:4310"
	srv2.hubCfg.HubOrigin = "http://127.0.0.1:4310"
	srv2.dynNet.TailscaleShared = false
	srv2.dynNet.TailscaleOrigin = ""
	srv2.mu.Unlock()
	b, _ := json.Marshal(map[string]any{})
	badReq := httptest.NewRequest(http.MethodPost, "/api/v1/arm/setup-link", bytes.NewReader(b))
	badReq.Host = "unconfigured.example.ts.net:8443"
	badReq.RemoteAddr = "192.0.2.9:12345"
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("X-Forwarded-Proto", "https")
	badReq.Header.Set("X-Orbit-Request", "1")
	badReq.Header.Set("Authorization", "Bearer "+fullTok2)
	badRec := httptest.NewRecorder()
	srv2.router.ServeHTTP(badRec, badReq)
	var badOut map[string]any
	_ = json.Unmarshal(badRec.Body.Bytes(), &badOut)
	if badRec.Code != http.StatusBadRequest || badOut["code"] != "ERR_WEBAUTHN_DOMAIN_REQUIRED" {
		t.Fatalf("expected 400 ERR_WEBAUTHN_DOMAIN_REQUIRED for unallowlisted Host, got %d %v", badRec.Code, badOut)
	}
}

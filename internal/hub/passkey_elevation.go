package hub

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

//go:embed arm_page.html
var armPageHTML string

var armB64 = base64.RawURLEncoding

const (
	armChallengeCookieName = "orbit_arm_chal"
	armChallengeTTL        = 2 * time.Minute
	armMaxChallenges       = 64
	armRequestDefaultTTL   = 90 * time.Second
	armMaxPendingPerNode   = 5
	armMaxWaitMs           = 25000
)

type armChallengeRecord struct {
	id              string
	challenge       string
	purpose         string // "register" | "arm"
	rpID            string
	expectedOrigin  string
	targetMachineID string
	requestID       string
	setupTokenHash  string
	ttlSeconds      int
	expiresAt       time.Time
}

type armRequestEntry struct {
	requestID   string
	pollToken   string
	machineID   string
	machineName string
	approveURL  string
	state       string // "pending" | "approved" | "rejected" | "expired"
	ttlSeconds  int
	createdAt   time.Time
	expiresAt   time.Time
	done        chan struct{}
	closeOnce   sync.Once
}

func (e *armRequestEntry) signalDone() {
	e.closeOnce.Do(func() {
		close(e.done)
	})
}

type armBroker struct {
	mu         sync.Mutex
	nowFn      func() time.Time
	challenges map[string]*armChallengeRecord
	chalOrder  []string
	requests   map[string]*armRequestEntry
}

func newArmBroker() *armBroker {
	return &armBroker{
		nowFn:      time.Now,
		challenges: map[string]*armChallengeRecord{},
		requests:   map[string]*armRequestEntry{},
	}
}

func (b *armBroker) now() time.Time {
	if b != nil && b.nowFn != nil {
		return b.nowFn()
	}
	return time.Now()
}

func (b *armBroker) pruneLocked(now time.Time) {
	keptOrder := b.chalOrder[:0]
	for _, id := range b.chalOrder {
		rec, ok := b.challenges[id]
		if !ok || !now.Before(rec.expiresAt) {
			delete(b.challenges, id)
			continue
		}
		keptOrder = append(keptOrder, id)
	}
	b.chalOrder = keptOrder

	for id, req := range b.requests {
		if req.state == "pending" && !now.Before(req.expiresAt) {
			req.state = "expired"
			req.signalDone()
		}
		if req.state != "pending" && now.Sub(req.expiresAt) > 10*time.Minute {
			delete(b.requests, id)
		}
	}
}

func (b *armBroker) putChallenge(rec *armChallengeRecord) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	b.pruneLocked(now)
	for len(b.chalOrder) >= armMaxChallenges {
		oldest := b.chalOrder[0]
		b.chalOrder = b.chalOrder[1:]
		delete(b.challenges, oldest)
	}
	b.challenges[rec.id] = rec
	b.chalOrder = append(b.chalOrder, rec.id)
}

func (b *armBroker) consumeChallenge(id string) (*armChallengeRecord, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	b.pruneLocked(now)
	rec, ok := b.challenges[id]
	if ok {
		delete(b.challenges, id)
	}
	if !ok || !now.Before(rec.expiresAt) {
		return nil, false
	}
	return rec, true
}

func (b *armBroker) closeAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, req := range b.requests {
		if req.state == "pending" {
			req.state = "expired"
		}
		req.signalDone()
	}
}

func armRandomToken(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return armB64.EncodeToString(buf)
}

func armDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return armB64.EncodeToString(sum[:])
}

func armEqual(a, b string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// decodeMinimalCBOR decodes the definite-length CBOR subset needed for WebAuthn "none" attestation
// and COSE EC2 P-256 public keys.
func decodeMinimalCBOR(b []byte, depth int) (any, []byte) {
	if len(b) == 0 || depth > 4 {
		return nil, nil
	}
	major, n, b := b[0]>>5, int(b[0]&31), b[1:]
	switch {
	case n < 24:
	case n == 24 && len(b) > 0:
		n, b = int(b[0]), b[1:]
	case n == 25 && len(b) >= 2:
		n, b = int(binary.BigEndian.Uint16(b)), b[2:]
	default:
		return nil, nil
	}
	switch {
	case major == 0:
		return n, b
	case major == 1:
		return -1 - n, b
	case major == 2 && n <= len(b):
		return b[:n:n], b[n:]
	case major == 3 && n <= len(b):
		return string(b[:n]), b[n:]
	case major == 5 && n <= 32:
		m := map[any]any{}
		for range n {
			k, rest := decodeMinimalCBOR(b, depth+1)
			v, tail := decodeMinimalCBOR(rest, depth+1)
			if k == nil || !reflect.TypeOf(k).Comparable() || v == nil || m[k] != nil {
				return nil, nil
			}
			m[k], b = v, tail
		}
		return m, b
	}
	return nil, nil
}

func validateWebAuthnOrigin(rawOrigin string) (normOrigin, rpID string, isHTTPS bool, errCode, errMsg string) {
	norm := normalizeOrigin(rawOrigin)
	if norm == "" {
		return "", "", false, "ERR_WEBAUTHN_DOMAIN_REQUIRED", "WebAuthn Passkey requires an HTTPS domain (e.g. Tailscale Serve *.ts.net) or localhost, not a raw IP address"
	}
	u, err := url.Parse(norm)
	if err != nil {
		return "", "", false, "ERR_WEBAUTHN_DOMAIN_REQUIRED", "invalid origin for WebAuthn Passkey"
	}
	host := u.Hostname()
	if host == "" || net.ParseIP(host) != nil {
		return "", "", false, "ERR_WEBAUTHN_DOMAIN_REQUIRED", "WebAuthn Passkey requires an HTTPS domain (e.g. Tailscale Serve *.ts.net) or localhost, not a raw IP address"
	}
	scheme := strings.ToLower(u.Scheme)
	isLocalhost := strings.EqualFold(host, "localhost")
	if scheme == "https" {
		return norm, strings.ToLower(host), true, "", ""
	}
	if scheme == "http" && isLocalhost {
		return norm, "localhost", false, "", ""
	}
	return "", "", false, "ERR_WEBAUTHN_DOMAIN_REQUIRED", "WebAuthn Passkey requires an HTTPS domain (e.g. Tailscale Serve *.ts.net) or localhost"
}

func webAuthnUsableApproveURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	if _, _, _, cErr := protocol.WebAuthnCompatibleOrigin(u.Scheme + "://" + u.Host); cErr != nil {
		return ""
	}
	return trimmed
}

func (s *Server) resolveArmWebOrigin(r *http.Request, cred *store.PasskeyCredential) (normOrigin, rpID string, isHTTPS bool, err error) {
	if cred != nil && normalizeOrigin(cred.Origin) != "" {
		if n, rp, https, cErr := protocol.WebAuthnCompatibleOrigin(cred.Origin); cErr == nil {
			return n, rp, https, nil
		}
	}
	hdrOrigin := ""
	if r != nil {
		hdrOrigin = strings.TrimSpace(r.Header.Get("Origin"))
	}
	if hdrOrigin != "" && !s.isAllowedOrigin(hdrOrigin, r) {
		return "", "", false, errors.New("origin does not match configured hub origin")
	}
	if hdrOrigin != "" && !isLoopbackOrigin(hdrOrigin) {
		return protocol.WebAuthnCompatibleOrigin(hdrOrigin)
	}
	eff := normalizeOrigin(s.effectiveHubOrigin())
	if eff != "" && !isLoopbackOrigin(eff) {
		if n, rp, https, cErr := protocol.WebAuthnCompatibleOrigin(eff); cErr == nil {
			return n, rp, https, nil
		}
	}
	if r != nil {
		if host := strings.TrimSpace(r.Host); host != "" {
			scheme := "http"
			if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
				scheme = "https"
			}
			cand := normalizeOrigin(scheme + "://" + host)
			if cand != "" && ((!isLoopbackOrigin(cand) && s.isAllowedOrigin(cand, r)) || (isLoopbackOrigin(cand) && isLoopbackAddr(r.RemoteAddr))) {
				if n, rp, https, cErr := protocol.WebAuthnCompatibleOrigin(cand); cErr == nil {
					return n, rp, https, nil
				}
			}
		}
	}
	if hdrOrigin != "" {
		if n, rp, https, cErr := protocol.WebAuthnCompatibleOrigin(hdrOrigin); cErr == nil {
			return n, rp, https, nil
		}
	}
	if eff != "" && (!isLoopbackOrigin(eff) || r == nil || isLoopbackAddr(r.RemoteAddr)) {
		if n, rp, https, cErr := protocol.WebAuthnCompatibleOrigin(eff); cErr == nil {
			return n, rp, https, nil
		}
	}
	return "", "", false, errors.New("WebAuthn Passkey requires an HTTPS domain (e.g. Tailscale Serve *.ts.net) or localhost")
}

func (s *Server) requestOriginForArm(r *http.Request) string {
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		return normalizeOrigin(origin)
	}
	if norm, _, _, err := s.resolveArmWebOrigin(r, nil); err == nil && norm != "" {
		return norm
	}
	if eff := normalizeOrigin(s.effectiveHubOrigin()); eff != "" && !isLoopbackOrigin(eff) {
		return eff
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		scheme = "https"
	}
	if host := strings.TrimSpace(r.Host); host != "" {
		return normalizeOrigin(scheme + "://" + host)
	}
	return normalizeOrigin(s.effectiveHubOrigin())
}

func (s *Server) setArmChallengeCookie(w http.ResponseWriter, value string, isHTTPS bool, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     armChallengeCookieName,
		Value:    value,
		Path:     "/api/v1/arm",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   isHTTPS,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) authenticateArmCaller(r *http.Request) (meshCaller, int, string, string) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	secFetch := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	if origin != "" || secFetch != "" {
		if strings.EqualFold(secFetch, "cross-site") {
			return meshCaller{}, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN", "cross-site request rejected"
		}
		if origin != "" && !s.isAllowedOrigin(origin, r) {
			return meshCaller{}, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN", "origin does not match configured hub origin"
		}
		actor, _, clientMachineID, _, ok := s.authenticate(r)
		if !ok {
			return meshCaller{}, http.StatusUnauthorized, "ERR_UNAUTHORIZED", "authentication required"
		}
		if isWriteMethod(r.Method) && r.Header.Get("X-Orbit-Request") != "1" {
			return meshCaller{}, http.StatusForbidden, "ERR_MISSING_REQUEST_HEADER", "write requests require X-Orbit-Request: 1 header"
		}
		return meshCaller{
			actor:     actor,
			actorKind: protocol.ActorHuman,
			machineID: strings.TrimSpace(clientMachineID),
			isRunner:  false,
		}, http.StatusOK, "", ""
	}
	caller, st, code, msg := s.authenticateMeshCaller(r)
	if st == http.StatusOK && isWriteMethod(r.Method) && r.Header.Get("X-Orbit-Request") != "1" {
		return meshCaller{}, http.StatusForbidden, "ERR_MISSING_REQUEST_HEADER", "write requests require X-Orbit-Request: 1 header"
	}
	return caller, st, code, msg
}

func (s *Server) requireArmFullHuman(r *http.Request) (bool, int, string, string) {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		return false, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN", "cross-site request rejected"
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" && !s.isAllowedOrigin(origin, r) {
		return false, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN", "origin does not match configured hub origin"
	}
	_, _, clientMachineID, _, ok := s.authenticate(r)
	if !ok {
		return false, http.StatusUnauthorized, "ERR_UNAUTHORIZED", "authentication required"
	}
	if isWriteMethod(r.Method) && r.Header.Get("X-Orbit-Request") != "1" {
		return false, http.StatusForbidden, "ERR_MISSING_REQUEST_HEADER", "write requests require X-Orbit-Request: 1 header"
	}
	if clientMachineID != "" {
		role, err := s.lookupMachineRole(r.Context(), clientMachineID)
		if err != nil || role == protocol.MachineRoleWorker {
			return false, http.StatusForbidden, "ERR_WORKER_RESTRICTED", "worker-bound client tokens cannot perform this action"
		}
	}
	return true, http.StatusOK, "", ""
}

func (s *Server) broadcastArmUpdate(ctx context.Context, kind, machineID, requestID string) {
	nowMs := time.Now().UnixMilli()
	payload := map[string]any{
		"kind":      kind,
		"machineId": machineID,
		"requestId": requestID,
	}
	rec := protocol.EventRecord{
		StreamID:   "hub:arm",
		ActorKind:  protocol.ActorSystem,
		ActorID:    "hub",
		Kind:       protocol.EventKind(kind),
		Visibility: protocol.VisibilityAudit,
		Payload:    payload,
		CreatedAt:  nowMs,
	}
	if s.store != nil && !s.fenced.Load() {
		evCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		persisted, err := s.store.AppendEvent(evCtx, store.AppendEventParams{
			StreamID:   rec.StreamID,
			ActorKind:  rec.ActorKind,
			ActorID:    rec.ActorID,
			Kind:       rec.Kind,
			Visibility: rec.Visibility,
			Payload:    payload,
			CreatedAt:  nowMs,
		})
		cancel()
		if err != nil {
			log.Printf("hub: failed to persist %s event: %v", kind, err)
		} else {
			rec = persisted
		}
	}
	if s.broker == nil {
		return
	}
	s.broker.Broadcast(rec)
	s.broker.Notify()
}

func (s *Server) handleArmPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, armPageHTML)
}

func (s *Server) resolveArmTargetMachine(ctx context.Context, ref string) (machineID, machineName string, role protocol.MachineRole, status int, code, msg string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", "", http.StatusBadRequest, "ERR_INVALID_TARGET", "target machine is required"
	}
	boot, err := s.store.Bootstrap(ctx, s.effectiveYAMLMachines())
	if err != nil {
		return "", "", "", http.StatusInternalServerError, "ERR_MACHINE_LOOKUP", err.Error()
	}
	var match *protocol.MachineView
	refLower := strings.ToLower(ref)
	for i := range boot.Machines {
		m := &boot.Machines[i]
		if m.MachineID == ref {
			match = m
			break
		}
	}
	if match == nil {
		var matches []*protocol.MachineView
		for i := range boot.Machines {
			m := &boot.Machines[i]
			if strings.EqualFold(m.MachineID, refLower) ||
				(m.DisplayAlias != "" && strings.EqualFold(m.DisplayAlias, refLower)) ||
				(m.DisplayName != "" && strings.EqualFold(m.DisplayName, refLower)) ||
				(m.Hostname != "" && strings.EqualFold(m.Hostname, refLower)) {
				matches = append(matches, m)
				continue
			}
			if short := shortHostPrefix(m.Hostname); short != "" && strings.EqualFold(short, refLower) {
				matches = append(matches, m)
			}
		}
		if len(matches) == 0 {
			return "", "", "", http.StatusNotFound, "ERR_MACHINE_NOT_FOUND", "target machine not found"
		}
		if len(matches) > 1 {
			return "", "", "", http.StatusConflict, "ERR_AMBIGUOUS_MACHINE", "target machine matches multiple nodes"
		}
		match = matches[0]
	}
	effRole := match.Role
	if !effRole.IsValid() {
		if match.TransportMode == protocol.TransportSSHOutbound {
			effRole = protocol.MachineRoleWorker
		} else {
			effRole = protocol.MachineRoleFull
		}
	}
	name := strings.TrimSpace(match.DisplayAlias)
	if name == "" {
		name = strings.TrimSpace(match.DisplayName)
	}
	if name == "" {
		name = match.MachineID
	}
	return match.MachineID, name, effRole, http.StatusOK, "", ""
}

func (s *Server) handleArmStatus(w http.ResponseWriter, r *http.Request) {
	caller, st, code, msg := s.authenticateArmCaller(r)
	if st != http.StatusOK {
		writeAPIError(w, st, code, msg)
		return
	}
	cred, err := s.store.GetPasskeyCredential(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_PASSKEY_READ", err.Error())
		return
	}
	resp := protocol.ArmStatusResponse{
		PasskeyEnrolled: cred != nil,
	}
	if cred != nil {
		resp.RPID = cred.RPID
		resp.Origin = normalizeOrigin(cred.Origin)
	} else if _, rpID, _, err := s.resolveArmWebOrigin(r, nil); err == nil {
		resp.RPID = rpID
	}
	approveBase, _, _, _ := s.resolveArmWebOrigin(r, cred)

	callerRole := protocol.MachineRoleFull
	if caller.machineID != "" {
		if role, rErr := s.lookupMachineRole(r.Context(), caller.machineID); rErr == nil {
			callerRole = role
		}
	}
	if callerRole == protocol.MachineRoleWorker {
		if s.meshGate != nil {
			armed, exp := s.meshGate.MachineArmStatus(caller.machineID)
			resp.Armed = armed
			resp.ExpiresAt = exp
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	if boot, bErr := s.store.Bootstrap(r.Context(), s.effectiveYAMLMachines()); bErr == nil && s.meshGate != nil {
		for _, m := range boot.Machines {
			if armed, exp := s.meshGate.MachineArmStatus(m.MachineID); armed {
				resp.ArmedMachines = append(resp.ArmedMachines, protocol.ArmedMachineView{
					MachineID: m.MachineID,
					ExpiresAt: exp,
				})
			}
		}
	}

	s.armBroker.mu.Lock()
	now := s.armBroker.now()
	s.armBroker.pruneLocked(now)
	for _, entry := range s.armBroker.requests {
		if entry.state != "pending" {
			continue
		}
		approveURL := ""
		if approveBase != "" {
			approveURL = approveBase + "/arm/" + url.PathEscape(entry.requestID)
		} else {
			approveURL = webAuthnUsableApproveURL(entry.approveURL)
		}
		resp.PendingRequests = append(resp.PendingRequests, protocol.ArmRequestView{
			RequestID:       entry.requestID,
			MachineID:       entry.machineID,
			MachineName:     entry.machineName,
			State:           entry.state,
			ExpiresAt:       entry.expiresAt.UnixMilli(),
			PasskeyEnrolled: cred != nil,
			RPID:            resp.RPID,
			ApproveURL:      approveURL,
		})
	}
	s.armBroker.mu.Unlock()

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCreateArmRequest(w http.ResponseWriter, r *http.Request) {
	caller, st, code, msg := s.authenticateArmCaller(r)
	if st != http.StatusOK {
		writeAPIError(w, st, code, msg)
		return
	}
	var req protocol.CreateArmRequestBody
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
			return
		}
	}

	targetRef := strings.TrimSpace(req.MachineID)
	callerRole := protocol.MachineRoleFull
	if caller.machineID != "" {
		role, err := s.lookupMachineRole(r.Context(), caller.machineID)
		if err != nil {
			writeAPIError(w, http.StatusForbidden, "ERR_WORKER_RESTRICTED", "failed to verify caller machine role")
			return
		}
		callerRole = role
	}

	if callerRole == protocol.MachineRoleWorker {
		if targetRef == "" {
			targetRef = caller.machineID
		} else if !strings.EqualFold(targetRef, caller.machineID) {
			// Verify reference doesn't resolve to a different node.
			resolvedID, _, _, rst, rcode, rmsg := s.resolveArmTargetMachine(r.Context(), targetRef)
			if rst != http.StatusOK {
				writeAPIError(w, rst, rcode, rmsg)
				return
			}
			if resolvedID != caller.machineID {
				writeAPIError(w, http.StatusForbidden, "ERR_WORKER_RESTRICTED", "worker nodes may only request elevation for themselves")
				return
			}
			targetRef = resolvedID
		}
	} else if targetRef == "" {
		targetRef = caller.machineID
	}

	targetID, targetName, targetRole, rst, rcode, rmsg := s.resolveArmTargetMachine(r.Context(), targetRef)
	if rst != http.StatusOK {
		writeAPIError(w, rst, rcode, rmsg)
		return
	}
	if targetRole == protocol.MachineRoleFull {
		writeAPIError(w, http.StatusBadRequest, "ERR_ALREADY_FULL_NODE", "machine already has full role and does not require elevation")
		return
	}

	ttlSeconds := req.TTLSeconds
	if ttlSeconds <= 0 || ttlSeconds > int(DefaultMeshArmHardTTL/time.Second) {
		ttlSeconds = int(DefaultMeshArmHardTTL / time.Second)
	}

	cred, _ := s.store.GetPasskeyCredential(r.Context())
	approveBase, _, _, _ := s.resolveArmWebOrigin(r, cred)
	if approveBase == "" {
		approveBase = strings.TrimRight(strings.TrimSpace(s.requestOriginForArm(r)), "/")
	}
	if approveBase == "" {
		approveBase = strings.TrimRight(strings.TrimSpace(s.effectiveHubOrigin()), "/")
	}

	s.armBroker.mu.Lock()
	now := s.armBroker.now()
	s.armBroker.pruneLocked(now)
	pendingCount := 0
	for _, existing := range s.armBroker.requests {
		if existing.machineID == targetID && existing.state == "pending" {
			pendingCount++
		}
	}
	if pendingCount >= armMaxPendingPerNode {
		s.armBroker.mu.Unlock()
		writeAPIError(w, http.StatusTooManyRequests, "ERR_TOO_MANY_ARM_REQUESTS", "too many pending elevation requests for this machine")
		return
	}
	reqID := "arm_" + armRandomToken(12)
	pollTok := armRandomToken(24)
	exp := now.Add(armRequestDefaultTTL)
	approveURL := approveBase + "/arm/" + reqID
	entry := &armRequestEntry{
		requestID:   reqID,
		pollToken:   pollTok,
		machineID:   targetID,
		machineName: targetName,
		approveURL:  approveURL,
		state:       "pending",
		ttlSeconds:  ttlSeconds,
		createdAt:   now,
		expiresAt:   exp,
		done:        make(chan struct{}),
	}
	s.armBroker.requests[reqID] = entry
	s.armBroker.mu.Unlock()

	s.broadcastArmUpdate(r.Context(), "arm.requested", targetID, reqID)

	writeJSON(w, http.StatusCreated, protocol.CreateArmRequestResponse{
		RequestID:   reqID,
		PollToken:   pollTok,
		MachineID:   targetID,
		MachineName: targetName,
		ApproveURL:  approveURL,
		ExpiresAt:   exp.UnixMilli(),
	})
}

func (s *Server) handleGetArmRequest(w http.ResponseWriter, r *http.Request) {
	reqID := strings.TrimSpace(chi.URLParam(r, "requestId"))
	if reqID == "" {
		writeAPIError(w, http.StatusNotFound, "ERR_ARM_REQUEST_NOT_FOUND", "elevation request not found")
		return
	}
	pollToken := strings.TrimSpace(r.Header.Get("X-Orbit-Arm-Poll-Token"))
	waitMs := 0
	if pollToken != "" {
		if raw := strings.TrimSpace(r.URL.Query().Get("waitMs")); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
				waitMs = min(parsed, armMaxWaitMs)
			}
		}
	}

	s.armBroker.mu.Lock()
	now := s.armBroker.now()
	s.armBroker.pruneLocked(now)
	entry, ok := s.armBroker.requests[reqID]
	if !ok {
		s.armBroker.mu.Unlock()
		writeAPIError(w, http.StatusNotFound, "ERR_ARM_REQUEST_NOT_FOUND", "elevation request not found")
		return
	}
	if pollToken != "" && !armEqual(pollToken, entry.pollToken) {
		s.armBroker.mu.Unlock()
		writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", "invalid poll token")
		return
	}
	state := entry.state
	done := entry.done
	exp := entry.expiresAt
	machineID := entry.machineID
	machineName := entry.machineName
	s.armBroker.mu.Unlock()

	if pollToken != "" && waitMs > 0 && state == "pending" {
		remain := time.Until(exp)
		waitDur := time.Duration(waitMs) * time.Millisecond
		if remain > 0 && remain < waitDur {
			waitDur = remain
		}
		if waitDur > 0 {
			timer := time.NewTimer(waitDur)
			select {
			case <-done:
			case <-timer.C:
			case <-r.Context().Done():
				timer.Stop()
				return
			}
			timer.Stop()
		}
		s.armBroker.mu.Lock()
		now = s.armBroker.now()
		s.armBroker.pruneLocked(now)
		if cur, exists := s.armBroker.requests[reqID]; exists {
			state = cur.state
			exp = cur.expiresAt
		}
		s.armBroker.mu.Unlock()
	}

	cred, _ := s.store.GetPasskeyCredential(r.Context())
	rpID := ""
	if cred != nil {
		rpID = cred.RPID
	}
	approveURL := ""
	if approveBase, _, _, err := s.resolveArmWebOrigin(r, cred); err == nil && approveBase != "" {
		approveURL = approveBase + "/arm/" + url.PathEscape(reqID)
	} else {
		s.armBroker.mu.Lock()
		if cur, exists := s.armBroker.requests[reqID]; exists {
			approveURL = webAuthnUsableApproveURL(cur.approveURL)
		}
		s.armBroker.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, protocol.ArmRequestView{
		RequestID:       reqID,
		MachineID:       machineID,
		MachineName:     machineName,
		State:           state,
		ExpiresAt:       exp.UnixMilli(),
		PasskeyEnrolled: cred != nil,
		RPID:            rpID,
		ApproveURL:      approveURL,
	})
}

func (s *Server) handleRejectArmRequest(w http.ResponseWriter, r *http.Request) {
	ok, st, code, msg := s.requireArmFullHuman(r)
	if !ok {
		writeAPIError(w, st, code, msg)
		return
	}
	reqID := strings.TrimSpace(chi.URLParam(r, "requestId"))
	s.armBroker.mu.Lock()
	s.armBroker.pruneLocked(s.armBroker.now())
	entry, exists := s.armBroker.requests[reqID]
	if !exists {
		s.armBroker.mu.Unlock()
		writeAPIError(w, http.StatusNotFound, "ERR_ARM_REQUEST_NOT_FOUND", "elevation request not found")
		return
	}
	if entry.state != "pending" {
		state := entry.state
		s.armBroker.mu.Unlock()
		writeAPIError(w, http.StatusConflict, "ERR_ARM_REQUEST_FINALIZED", "elevation request is already "+state)
		return
	}
	entry.state = "rejected"
	entry.signalDone()
	machineID := entry.machineID
	machineName := entry.machineName
	state := entry.state
	exp := entry.expiresAt.UnixMilli()
	s.armBroker.mu.Unlock()

	s.broadcastArmUpdate(r.Context(), "arm.rejected", machineID, reqID)

	cred, _ := s.store.GetPasskeyCredential(r.Context())
	rpID := ""
	if cred != nil {
		rpID = cred.RPID
	}
	writeJSON(w, http.StatusOK, protocol.ArmRequestView{
		RequestID:       reqID,
		MachineID:       machineID,
		MachineName:     machineName,
		State:           state,
		ExpiresAt:       exp,
		PasskeyEnrolled: cred != nil,
		RPID:            rpID,
	})
}

func (s *Server) handleArmChallenge(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		writeAPIError(w, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN", "cross-site request rejected")
		return
	}
	if r.Header.Get("X-Orbit-Request") != "1" {
		writeAPIError(w, http.StatusForbidden, "ERR_MISSING_REQUEST_HEADER", "write requests require X-Orbit-Request: 1 header")
		return
	}
	rawOrigin := s.requestOriginForArm(r)
	expectedOrigin, rpID, isHTTPS, errCode, errMsg := validateWebAuthnOrigin(rawOrigin)
	if errCode != "" {
		writeAPIError(w, http.StatusBadRequest, errCode, errMsg)
		return
	}
	if hdrOrigin := strings.TrimSpace(r.Header.Get("Origin")); hdrOrigin != "" {
		normHdr := normalizeOrigin(hdrOrigin)
		if !s.isAllowedOrigin(hdrOrigin, r) {
			cred, _ := s.store.GetPasskeyCredential(r.Context())
			if cred == nil || normalizeOrigin(cred.Origin) != normHdr {
				writeAPIError(w, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN", "origin does not match configured hub origin")
				return
			}
		}
	}

	var req protocol.ArmChallengeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	purpose := strings.TrimSpace(req.Purpose)
	cred, err := s.store.GetPasskeyCredential(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_PASSKEY_READ", err.Error())
		return
	}

	now := s.armBroker.now()
	chalID := armRandomToken(16)
	chal := armRandomToken(32)
	exp := now.Add(armChallengeTTL)
	rec := &armChallengeRecord{
		id:             chalID,
		challenge:      chal,
		purpose:        purpose,
		rpID:           rpID,
		expectedOrigin: expectedOrigin,
		expiresAt:      exp,
	}

	var allowCredID string
	switch purpose {
	case "register":
		setupTok := strings.TrimSpace(req.SetupToken)
		if setupTok != "" {
			tokHash := armDigest(setupTok)
			valid, allowReplace, cErr := s.store.CheckPasskeySetupToken(r.Context(), tokHash, now.UnixMilli())
			if cErr != nil {
				writeAPIError(w, http.StatusInternalServerError, "ERR_PASSKEY_CHECK", cErr.Error())
				return
			}
			if !valid {
				writeAPIError(w, http.StatusForbidden, "ERR_INVALID_SETUP_TOKEN", "invalid or expired passkey setup token")
				return
			}
			if cred != nil && !allowReplace {
				writeAPIError(w, http.StatusConflict, "ERR_PASSKEY_ALREADY_ENROLLED", "passkey is already enrolled; pass --replace to h8o-hub passkey-setup to rotate")
				return
			}
			rec.setupTokenHash = tokHash
		} else {
			if cred != nil {
				writeAPIError(w, http.StatusConflict, "ERR_PASSKEY_ALREADY_ENROLLED", "passkey is already enrolled; use h8o-hub passkey-setup --replace to rotate")
				return
			}
			ok, st, code, msg := s.requireArmFullHuman(r)
			if !ok {
				writeAPIError(w, st, code, msg)
				return
			}
		}

	case "arm":
		if cred == nil {
			writeAPIError(w, http.StatusConflict, "ERR_PASSKEY_NOT_ENROLLED", "passkey is not enrolled yet")
			return
		}
		allowCredID = cred.CredID
		rec.rpID = cred.RPID
		if normalizeOrigin(cred.Origin) != "" {
			rec.expectedOrigin = normalizeOrigin(cred.Origin)
			if hdrOrigin := strings.TrimSpace(r.Header.Get("Origin")); hdrOrigin != "" && normalizeOrigin(hdrOrigin) != rec.expectedOrigin {
				writeAPIError(w, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN", "origin does not match enrolled passkey origin")
				return
			}
		}
		reqID := strings.TrimSpace(req.RequestID)
		if reqID != "" {
			s.armBroker.mu.Lock()
			s.armBroker.pruneLocked(now)
			entry, exists := s.armBroker.requests[reqID]
			if !exists || entry.state != "pending" {
				s.armBroker.mu.Unlock()
				writeAPIError(w, http.StatusNotFound, "ERR_ARM_REQUEST_NOT_FOUND", "pending elevation request not found")
				return
			}
			rec.requestID = reqID
			rec.targetMachineID = entry.machineID
			rec.ttlSeconds = entry.ttlSeconds
			s.armBroker.mu.Unlock()
		} else {
			ok, st, code, msg := s.requireArmFullHuman(r)
			if !ok {
				writeAPIError(w, st, code, msg)
				return
			}
			targetID, _, targetRole, rst, rcode, rmsg := s.resolveArmTargetMachine(r.Context(), req.MachineID)
			if rst != http.StatusOK {
				writeAPIError(w, rst, rcode, rmsg)
				return
			}
			if targetRole == protocol.MachineRoleFull {
				writeAPIError(w, http.StatusBadRequest, "ERR_ALREADY_FULL_NODE", "machine already has full role")
				return
			}
			ttl := req.TTLSeconds
			if ttl <= 0 || ttl > int(DefaultMeshArmHardTTL/time.Second) {
				ttl = int(DefaultMeshArmHardTTL / time.Second)
			}
			rec.targetMachineID = targetID
			rec.ttlSeconds = ttl
		}

	default:
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_PURPOSE", "purpose must be register or arm")
		return
	}

	s.armBroker.putChallenge(rec)
	s.setArmChallengeCookie(w, chalID, isHTTPS, int(armChallengeTTL/time.Second))

	writeJSON(w, http.StatusOK, protocol.ArmChallengeResponse{
		Challenge: chal,
		RPID:      rec.rpID,
		Origin:    rec.expectedOrigin,
		CredID:    allowCredID,
		Purpose:   rec.purpose,
		MachineID: rec.targetMachineID,
		RequestID: rec.requestID,
		ExpiresAt: exp.UnixMilli(),
	})
}

func (s *Server) handleArmVerify(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		writeAPIError(w, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN", "cross-site request rejected")
		return
	}
	if r.Header.Get("X-Orbit-Request") != "1" {
		writeAPIError(w, http.StatusForbidden, "ERR_MISSING_REQUEST_HEADER", "write requests require X-Orbit-Request: 1 header")
		return
	}
	chalCookie, err := r.Cookie(armChallengeCookieName)
	if err != nil || strings.TrimSpace(chalCookie.Value) == "" {
		writeAPIError(w, http.StatusForbidden, "ERR_MISSING_CHALLENGE", "missing WebAuthn challenge cookie")
		return
	}
	rec, ok := s.armBroker.consumeChallenge(chalCookie.Value)
	s.setArmChallengeCookie(w, "", strings.HasPrefix(recOriginOrEmpty(rec), "https://"), -1)
	if !ok {
		writeAPIError(w, http.StatusForbidden, "ERR_INVALID_CHALLENGE", "invalid or expired WebAuthn challenge")
		return
	}

	var req protocol.ArmVerifyRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	if req.Purpose != "" && req.Purpose != rec.purpose {
		writeAPIError(w, http.StatusForbidden, "ERR_INVALID_CHALLENGE", "challenge purpose mismatch")
		return
	}
	if hdrOrigin := strings.TrimSpace(r.Header.Get("Origin")); hdrOrigin != "" && normalizeOrigin(hdrOrigin) != rec.expectedOrigin {
		writeAPIError(w, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN", "origin does not match challenge origin")
		return
	}

	p := req.Credential.Response
	clientBytes, err := armB64.DecodeString(p.ClientDataJSON)
	if err != nil {
		writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "invalid clientDataJSON")
		return
	}
	var cd struct {
		Type        string `json:"type"`
		Challenge   string `json:"challenge"`
		Origin      string `json:"origin"`
		CrossOrigin bool   `json:"crossOrigin"`
	}
	if json.Unmarshal(clientBytes, &cd) != nil ||
		!armEqual(cd.Challenge, rec.challenge) ||
		normalizeOrigin(cd.Origin) != rec.expectedOrigin ||
		cd.CrossOrigin {
		writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "clientDataJSON validation failed")
		return
	}

	nowMs := s.armBroker.now().UnixMilli()
	rpHash := sha256.Sum256([]byte(rec.rpID))

	if rec.purpose == "register" {
		if cd.Type != "webauthn.create" {
			writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "expected webauthn.create")
			return
		}
		rawAtt, e := armB64.DecodeString(p.AttestationObject)
		val, rest := decodeMinimalCBOR(rawAtt, 0)
		att, _ := val.(map[any]any)
		if e != nil || len(rest) != 0 || att["fmt"] != "none" {
			writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "invalid attestationObject (only fmt=none supported)")
			return
		}
		auth, _ := att["authData"].([]byte)
		if len(auth) < 55 || !bytes.Equal(auth[:32], rpHash[:]) || auth[32]&0x05 != 0x05 || auth[32]&0x40 == 0 {
			writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "authenticator data missing required rpIdHash, UP, UV, or AT flags")
			return
		}
		signCount := binary.BigEndian.Uint32(auth[33:37])
		credLen := int(binary.BigEndian.Uint16(auth[53:55]))
		if credLen == 0 || credLen > 1024 || 55+credLen >= len(auth) {
			writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "invalid attested credential ID length")
			return
		}
		credID := armB64.EncodeToString(auth[55 : 55+credLen])
		if req.Credential.ID != credID {
			writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "credential ID mismatch")
			return
		}
		coseVal, coseRest := decodeMinimalCBOR(auth[55+credLen:], 0)
		key, _ := coseVal.(map[any]any)
		x, _ := key[-2].([]byte)
		y, _ := key[-3].([]byte)
		if key[1] != 2 || key[3] != -7 || key[-1] != 1 || len(x) != 32 || len(y) != 32 || (len(coseRest) != 0 && auth[32]&0x80 == 0) {
			writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "only ES256 P-256 COSE public keys are supported")
			return
		}
		pub := make([]byte, 0, 65)
		pub = append(pub, 4)
		pub = append(pub, x...)
		pub = append(pub, y...)
		if _, err := ecdh.P256().NewPublicKey(pub); err != nil {
			writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "invalid P-256 public key")
			return
		}

		setupHash := rec.setupTokenHash
		if setupHash != "" && strings.TrimSpace(req.SetupToken) != "" && !armEqual(armDigest(strings.TrimSpace(req.SetupToken)), setupHash) {
			writeAPIError(w, http.StatusForbidden, "ERR_INVALID_SETUP_TOKEN", "setup token mismatch")
			return
		}
		err := s.store.EnrollPasskeyCredential(r.Context(), store.EnrollPasskeyParams{
			SetupTokenHash: setupHash,
			CredID:         credID,
			PublicKey:      pub,
			SignCount:      signCount,
			RPID:           rec.rpID,
			Origin:         rec.expectedOrigin,
			NowMs:          nowMs,
		})
		if errors.Is(err, store.ErrPasskeyAlreadyEnrolled) {
			writeAPIError(w, http.StatusConflict, "ERR_PASSKEY_ALREADY_ENROLLED", err.Error())
			return
		}
		if errors.Is(err, store.ErrPasskeySetupTokenInvalid) {
			writeAPIError(w, http.StatusForbidden, "ERR_INVALID_SETUP_TOKEN", err.Error())
			return
		}
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "ERR_PASSKEY_ENROLL", err.Error())
			return
		}
		s.broadcastArmUpdate(r.Context(), "arm.passkey_enrolled", "", "")
		writeJSON(w, http.StatusOK, protocol.ArmVerifyResponse{
			OK:              true,
			Purpose:         "register",
			RPID:            rec.rpID,
			PasskeyEnrolled: true,
		})
		return
	}

	// purpose == "arm"
	if cd.Type != "webauthn.get" {
		writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "expected webauthn.get")
		return
	}
	auth, err := armB64.DecodeString(p.AuthenticatorData)
	if err != nil || len(auth) < 37 || !bytes.Equal(auth[:32], rpHash[:]) || auth[32]&0x05 != 0x05 {
		writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "authenticator data missing required rpIdHash, UP, or UV flags")
		return
	}
	sig, err := armB64.DecodeString(p.Signature)
	if err != nil {
		writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "invalid signature encoding")
		return
	}
	cred, err := s.store.GetPasskeyCredential(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_PASSKEY_READ", err.Error())
		return
	}
	if cred == nil {
		writeAPIError(w, http.StatusConflict, "ERR_PASSKEY_NOT_ENROLLED", "passkey not enrolled")
		return
	}
	if req.Credential.ID != cred.CredID {
		writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "credential ID mismatch")
		return
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), cred.PublicKey)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_PASSKEY_READ", "stored public key invalid")
		return
	}
	clientHash := sha256.Sum256(clientBytes)
	signed := make([]byte, 0, len(auth)+len(clientHash))
	signed = append(signed, auth...)
	signed = append(signed, clientHash[:]...)
	msgHash := sha256.Sum256(signed)
	if !ecdsa.VerifyASN1(pub, msgHash[:], sig) {
		writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", "Passkey signature verification failed")
		return
	}
	if rec.requestID != "" {
		s.armBroker.mu.Lock()
		s.armBroker.pruneLocked(s.armBroker.now())
		entry, exists := s.armBroker.requests[rec.requestID]
		if !exists {
			s.armBroker.mu.Unlock()
			writeAPIError(w, http.StatusNotFound, "ERR_ARM_REQUEST_NOT_FOUND", "elevation request not found")
			return
		}
		if entry.state != "pending" {
			state := entry.state
			s.armBroker.mu.Unlock()
			writeAPIError(w, http.StatusConflict, "ERR_ARM_REQUEST_FINALIZED", "elevation request is already "+state)
			return
		}
		s.armBroker.mu.Unlock()
	}
	if _, _, targetRole, rst, rcode, rmsg := s.resolveArmTargetMachine(r.Context(), rec.targetMachineID); rst != http.StatusOK {
		writeAPIError(w, rst, rcode, rmsg)
		return
	} else if targetRole == protocol.MachineRoleFull {
		writeAPIError(w, http.StatusConflict, "ERR_ALREADY_FULL_NODE", "machine already has full role and does not require elevation")
		return
	}

	newCount := binary.BigEndian.Uint32(auth[33:37])
	if err := s.store.VerifyAndAdvancePasskeySignCount(r.Context(), cred.CredID, newCount, nowMs); err != nil {
		if errors.Is(err, store.ErrPasskeySignCountRollback) {
			writeAPIError(w, http.StatusForbidden, "ERR_SIGN_COUNT_ROLLBACK", err.Error())
			return
		}
		writeAPIError(w, http.StatusForbidden, "ERR_WEBAUTHN_INVALID", err.Error())
		return
	}

	hardTTL := time.Duration(rec.ttlSeconds) * time.Second
	if hardTTL <= 0 || hardTTL > DefaultMeshArmHardTTL {
		hardTTL = DefaultMeshArmHardTTL
	}
	s.armBroker.mu.Lock()
	s.armBroker.pruneLocked(s.armBroker.now())
	var entry *armRequestEntry
	if rec.requestID != "" {
		var exists bool
		entry, exists = s.armBroker.requests[rec.requestID]
		if !exists {
			s.armBroker.mu.Unlock()
			writeAPIError(w, http.StatusNotFound, "ERR_ARM_REQUEST_NOT_FOUND", "elevation request not found")
			return
		}
		if entry.state != "pending" {
			state := entry.state
			s.armBroker.mu.Unlock()
			writeAPIError(w, http.StatusConflict, "ERR_ARM_REQUEST_FINALIZED", "elevation request is already "+state)
			return
		}
		entry.state = "approved"
	}
	expiresAt := s.meshGate.ArmMachine(rec.targetMachineID, hardTTL, DefaultMeshArmIdleTTL)
	if entry != nil {
		entry.signalDone()
	}
	s.armBroker.mu.Unlock()

	s.broadcastArmUpdate(r.Context(), "arm.approved", rec.targetMachineID, rec.requestID)

	writeJSON(w, http.StatusOK, protocol.ArmVerifyResponse{
		OK:              true,
		Purpose:         "arm",
		RPID:            cred.RPID,
		MachineID:       rec.targetMachineID,
		RequestID:       rec.requestID,
		Armed:           true,
		ExpiresAt:       expiresAt,
		PasskeyEnrolled: true,
	})
}

func recOriginOrEmpty(rec *armChallengeRecord) string {
	if rec == nil {
		return ""
	}
	return rec.expectedOrigin
}

func (s *Server) handleArmDisarm(w http.ResponseWriter, r *http.Request) {
	caller, st, code, msg := s.authenticateArmCaller(r)
	if st != http.StatusOK {
		writeAPIError(w, st, code, msg)
		return
	}
	var req protocol.ArmDisarmRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
			return
		}
	}

	targetRef := strings.TrimSpace(req.MachineID)
	callerRole := protocol.MachineRoleFull
	if caller.machineID != "" {
		role, err := s.lookupMachineRole(r.Context(), caller.machineID)
		if err != nil {
			writeAPIError(w, http.StatusForbidden, "ERR_WORKER_RESTRICTED", "failed to verify caller machine role")
			return
		}
		callerRole = role
	}

	if callerRole == protocol.MachineRoleWorker {
		if targetRef == "" {
			targetRef = caller.machineID
		} else {
			resolvedID, _, _, rst, rcode, rmsg := s.resolveArmTargetMachine(r.Context(), targetRef)
			if rst != http.StatusOK {
				writeAPIError(w, rst, rcode, rmsg)
				return
			}
			if resolvedID != caller.machineID {
				writeAPIError(w, http.StatusForbidden, "ERR_WORKER_RESTRICTED", "worker nodes may only disarm themselves")
				return
			}
			targetRef = resolvedID
		}
	} else if targetRef == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_TARGET", "machineId is required")
		return
	}

	targetID, _, _, rst, rcode, rmsg := s.resolveArmTargetMachine(r.Context(), targetRef)
	if rst != http.StatusOK {
		writeAPIError(w, rst, rcode, rmsg)
		return
	}

	disarmed := s.meshGate.DisarmMachine(targetID)
	s.broadcastArmUpdate(r.Context(), "arm.disarmed", targetID, "")

	writeJSON(w, http.StatusOK, protocol.ArmDisarmResponse{
		OK:        true,
		MachineID: targetID,
		Disarmed:  disarmed,
	})
}

func (s *Server) handleCreateArmSetupLink(w http.ResponseWriter, r *http.Request) {
	ok, st, code, msg := s.requireArmFullHuman(r)
	if !ok {
		writeAPIError(w, st, code, msg)
		return
	}
	cred, err := s.store.GetPasskeyCredential(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_PASSKEY_READ", err.Error())
		return
	}
	if cred != nil {
		writeAPIError(w, http.StatusConflict, "ERR_PASSKEY_ALREADY_ENROLLED", "passkey is already enrolled; use h8o-hub passkey-setup --replace to rotate")
		return
	}

	normOrigin, _, _, err := s.resolveArmWebOrigin(r, nil)
	if err != nil || normOrigin == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_WEBAUTHN_DOMAIN_REQUIRED", "WebAuthn Passkey requires an HTTPS domain (e.g. Tailscale Serve *.ts.net) or localhost, not a raw IP address")
		return
	}

	tok := armRandomToken(32)
	tokHash := armDigest(tok)
	expiresAt := s.armBroker.now().Add(10 * time.Minute).UnixMilli()
	if err := s.store.CreatePasskeySetupToken(r.Context(), tokHash, false, expiresAt); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_PASSKEY_SETUP", err.Error())
		return
	}

	writeJSON(w, http.StatusOK, protocol.ArmSetupLinkResponse{
		SetupURL:  normOrigin + "/arm?setup=" + url.QueryEscape(tok),
		ExpiresAt: expiresAt,
	})
}


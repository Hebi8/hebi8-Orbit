package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

type meshElevationRequiredError struct {
	msg string
}

func (e *meshElevationRequiredError) Error() string {
	if e.msg != "" {
		return e.msg
	}
	return "worker node requires temporary Passkey elevation (run 'h8o arm')"
}

func setArmAuthHeader(req *http.Request, auth meshCLIAuth) {
	if auth.isRunner {
		req.Header.Set("Authorization", "Bearer "+auth.bearerToken)
		req.Header.Set("X-Orbit-Machine-Id", auth.machineID)
	} else if auth.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+auth.bearerToken)
	} else if auth.devToken != "" {
		req.Header.Set("X-Orbit-Dev-Token", auth.devToken)
	}
}

func doArmJSON(ctx context.Context, client *http.Client, auth meshCLIAuth, method, rawURL string, reqBody, out any, extraHeaders map[string]string) (int, []byte, error) {
	var body io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return 0, nil, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
		req.Header.Set("X-Orbit-Request", "1")
	}
	setArmAuthHeader(req, auth)
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, data, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && out != nil {
		if len(bytes.TrimSpace(data)) == 0 {
			return resp.StatusCode, data, errors.New("unexpected empty JSON response from Hub")
		}
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, data, err
		}
	}
	return resp.StatusCode, data, nil
}

func formatArmAPIError(status int, data []byte) error {
	var apiErr struct {
		Error   string `json:"error"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(data, &apiErr)
	code := strings.TrimSpace(apiErr.Code)
	if code == "" {
		code = strings.TrimSpace(apiErr.Error)
	}
	msg := strings.TrimSpace(apiErr.Message)
	if msg == "" {
		msg = strings.TrimSpace(string(data))
	}
	if code != "" && msg != "" {
		return fmt.Errorf("%s (%d): %s", code, status, msg)
	}
	if msg != "" {
		return fmt.Errorf("HTTP %d: %s", status, msg)
	}
	return fmt.Errorf("HTTP %d", status)
}

const (
	armCreateRequestTimeout = 15 * time.Second
	armDisarmRequestTimeout = 15 * time.Second
)

func requestAndWaitArm(ctx context.Context, auth meshCLIAuth, machineID string, ttl, timeout time.Duration, stderr io.Writer) error {
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	client := newMeshDialHTTPClient()
	baseURL := strings.TrimRight(auth.hubURL, "/")
	if baseURL == "" {
		return errors.New("hub URL is required")
	}

	deadline := time.Now().Add(timeout)
	waitCtx, cancelWait := context.WithDeadline(ctx, deadline)
	defer cancelWait()

	createTimeout := armCreateRequestTimeout
	if rem := time.Until(deadline); rem < createTimeout {
		createTimeout = rem
	}
	if createTimeout <= 0 {
		return errors.New("timed out waiting for Passkey approval")
	}
	createCtx, cancelCreate := context.WithTimeout(waitCtx, createTimeout)
	var created protocol.CreateArmRequestResponse
	status, data, err := doArmJSON(
		createCtx,
		client,
		auth,
		http.MethodPost,
		baseURL+"/api/v1/arm/requests",
		protocol.CreateArmRequestBody{
			MachineID:  strings.TrimSpace(machineID),
			TTLSeconds: int(ttl / time.Second),
		},
		&created,
		nil,
	)
	cancelCreate()
	if err != nil {
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return errors.New("timed out waiting for Passkey approval")
		}
		return err
	}
	if status < 200 || status >= 300 {
		return formatArmAPIError(status, data)
	}

	if stderr != nil {
		fmt.Fprintf(stderr, "Approve with Passkey: %s\n", created.ApproveURL)
	}

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return errors.New("timed out waiting for Passkey approval")
		}
		waitMs := min(int(remaining/time.Millisecond), 20000)
		if waitMs < 50 {
			waitMs = 50
		}
		pollTimeout := time.Duration(waitMs)*time.Millisecond + 5*time.Second
		if remaining < pollTimeout {
			pollTimeout = remaining
		}
		pollCtx, cancelPoll := context.WithTimeout(waitCtx, pollTimeout)
		pollURL := fmt.Sprintf("%s/api/v1/arm/requests/%s?waitMs=%s",
			baseURL,
			url.PathEscape(created.RequestID),
			strconv.Itoa(waitMs),
		)
		var view protocol.ArmRequestView
		st, body, err := doArmJSON(
			pollCtx,
			client,
			auth,
			http.MethodGet,
			pollURL,
			nil,
			&view,
			map[string]string{"X-Orbit-Arm-Poll-Token": created.PollToken},
		)
		cancelPoll()
		if err != nil {
			if errors.Is(waitCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
				return errors.New("timed out waiting for Passkey approval")
			}
			return err
		}
		if st < 200 || st >= 300 {
			return formatArmAPIError(st, body)
		}
		switch view.State {
		case "approved":
			return nil
		case "rejected":
			return errors.New("elevation request was rejected")
		case "expired":
			return errors.New("elevation request expired")
		}
	}
}

func runArm(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("arm", flag.ContinueOnError)
	fs.SetOutput(stderr)
	hubURL := fs.String("hub", "", "Orbit Hub URL")
	configDir := fs.String("config-dir", "", "Orbit config directory")
	dataDir := fs.String("data-dir", "", "Orbit data directory")
	token := fs.String("token", "", "Bearer token or dev token")
	ttl := fs.Duration("ttl", 30*time.Minute, "Elevation lease hard TTL (max 30m)")
	timeout := fs.Duration("timeout", 90*time.Second, "Wait timeout for Passkey approval")
	if err := fs.Parse(args); err != nil {
		return err
	}
	machineID := ""
	if fs.NArg() > 0 {
		machineID = strings.TrimSpace(fs.Arg(0))
	}
	auth, err := resolveMeshCLIAuth(*configDir, *dataDir, *hubURL, *token)
	if err != nil {
		return err
	}
	if err := requestAndWaitArm(ctx, auth, machineID, *ttl, *timeout, stderr); err != nil {
		return err
	}
	target := machineID
	if target == "" {
		target = "this node"
	}
	fmt.Fprintf(stdout, "Armed %s (ttl=%s)\n", target, ttl.String())
	return nil
}

func runDisarm(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("disarm", flag.ContinueOnError)
	fs.SetOutput(stderr)
	hubURL := fs.String("hub", "", "Orbit Hub URL")
	configDir := fs.String("config-dir", "", "Orbit config directory")
	dataDir := fs.String("data-dir", "", "Orbit data directory")
	token := fs.String("token", "", "Bearer token or dev token")
	timeout := fs.Duration("timeout", armDisarmRequestTimeout, "HTTP request timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *timeout <= 0 {
		return fmt.Errorf("--timeout must be > 0")
	}
	machineID := ""
	if fs.NArg() > 0 {
		machineID = strings.TrimSpace(fs.Arg(0))
	}
	auth, err := resolveMeshCLIAuth(*configDir, *dataDir, *hubURL, *token)
	if err != nil {
		return err
	}
	disarmCtx, cancelDisarm := context.WithTimeout(ctx, *timeout)
	defer cancelDisarm()
	client := newMeshDialHTTPClient()
	var res protocol.ArmDisarmResponse
	status, data, err := doArmJSON(
		disarmCtx,
		client,
		auth,
		http.MethodPost,
		strings.TrimRight(auth.hubURL, "/")+"/api/v1/arm/disarm",
		protocol.ArmDisarmRequest{MachineID: machineID},
		&res,
		nil,
	)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return formatArmAPIError(status, data)
	}
	fmt.Fprintf(stdout, "Disarmed %s\n", res.MachineID)
	return nil
}

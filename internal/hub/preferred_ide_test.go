package hub

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestNetworkSettingsPreferredIDEPersistenceAndBootstrapProjection(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)

	// 1. Default state omits preferredIde in both network settings and bootstrap setup.
	var initialNet protocol.NetworkSettingsView
	if err := json.Unmarshal(decodedResponse(t, transportRequest(s, "GET", "/api/network/settings", "")), &initialNet); err != nil {
		t.Fatal(err)
	}
	if initialNet.PreferredIDE != "" {
		t.Fatalf("expected empty default preferredIde, got %q", initialNet.PreferredIDE)
	}
	var initialBoot protocol.BootstrapResponse
	if err := json.Unmarshal(decodedResponse(t, transportRequest(s, "GET", "/api/bootstrap", "")), &initialBoot); err != nil {
		t.Fatal(err)
	}
	if initialBoot.Setup == nil || initialBoot.Setup.PreferredIDE != "" {
		t.Fatalf("expected empty bootstrap preferredIde, got %+v", initialBoot.Setup)
	}

	// 2. PATCH valid values (including trimmed/mixed-case) persists and projects into bootstrap.
	for _, tc := range []struct {
		raw  string
		want protocol.IDEScheme
	}{
		{raw: "vscode", want: protocol.IDEVSCode},
		{raw: "  Cursor  ", want: protocol.IDECursor},
		{raw: "antigravity", want: protocol.IDEAntigravity},
		{raw: "zed", want: protocol.IDEZed},
	} {
		var net protocol.NetworkSettingsView
		raw := decodedResponse(t, transportRequest(s, "PATCH", "/api/network/settings", `{"preferredIde":"`+tc.raw+`"}`))
		if err := json.Unmarshal(raw, &net); err != nil {
			t.Fatal(err)
		}
		if net.PreferredIDE != tc.want {
			t.Fatalf("PATCH preferredIde=%q -> view %q, want %q", tc.raw, net.PreferredIDE, tc.want)
		}
		var boot protocol.BootstrapResponse
		if err := json.Unmarshal(decodedResponse(t, transportRequest(s, "GET", "/api/bootstrap", "")), &boot); err != nil {
			t.Fatal(err)
		}
		if boot.Setup == nil || boot.Setup.PreferredIDE != tc.want {
			t.Fatalf("GET /api/bootstrap preferredIde=%q, want %q", boot.Setup.PreferredIDE, tc.want)
		}
	}

	// 3. Invalid preferredIde returns 400 ERR_INVALID_IDE_SCHEME without clobbering stored value.
	badRec := transportRequest(s, "PATCH", "/api/network/settings", `{"preferredIde":"notepad"}`)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid preferredIde status=%d want 400", badRec.Code)
	}
	badBody := badRec.Body.Bytes()
	if badRec.Header().Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(badRec.Body)
		if err != nil {
			t.Fatal(err)
		}
		badBody, err = io.ReadAll(zr)
		_ = zr.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	var apiErr protocol.APIError
	if err := json.Unmarshal(badBody, &apiErr); err != nil {
		t.Fatal(err)
	}
	if apiErr.Code != "ERR_INVALID_IDE_SCHEME" {
		t.Fatalf("unexpected error code %q, want ERR_INVALID_IDE_SCHEME", apiErr.Code)
	}
	var afterBad protocol.BootstrapResponse
	if err := json.Unmarshal(decodedResponse(t, transportRequest(s, "GET", "/api/bootstrap", "")), &afterBad); err != nil {
		t.Fatal(err)
	}
	if afterBad.Setup.PreferredIDE != protocol.IDEZed {
		t.Fatalf("invalid PATCH mutated stored preferredIde to %q", afterBad.Setup.PreferredIDE)
	}

	// 4. Empty string clears custom preferredIde back to empty.
	var cleared protocol.NetworkSettingsView
	if err := json.Unmarshal(decodedResponse(t, transportRequest(s, "PATCH", "/api/network/settings", `{"preferredIde":""}`)), &cleared); err != nil {
		t.Fatal(err)
	}
	if cleared.PreferredIDE != "" {
		t.Fatalf("expected cleared preferredIde, got %q", cleared.PreferredIDE)
	}
	var afterClear protocol.BootstrapResponse
	if err := json.Unmarshal(decodedResponse(t, transportRequest(s, "GET", "/api/bootstrap", "")), &afterClear); err != nil {
		t.Fatal(err)
	}
	if afterClear.Setup.PreferredIDE != "" {
		t.Fatalf("expected empty bootstrap preferredIde after clear, got %q", afterClear.Setup.PreferredIDE)
	}
}

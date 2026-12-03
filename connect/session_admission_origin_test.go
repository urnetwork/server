package connect

// C4's Origin allowlist (session_admission_origin.go): the key origin is admitted and every other browser origin is
// refused with a 403 before the handler does anything else, a native client's request with no Origin passes as it
// always did, the list is dark by default, and connect.yml names it per environment, a bad entry admitting nothing.
// The key origin here is a synthetic .example one, standing in for ur.io's.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The key origin these tests list, and ur.io's own page origin beside it.
const (
	testSessionKeyOrigin  = "https://sidecar.ur.example"
	testSessionPageOrigin = "https://ur.example"
)

// A WebSocket upgrade request for the H1 handler, with origins as its Origin headers, none for a native client's.
func testSessionUpgradeRequest(origins ...string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	request.Header.Set("Sec-WebSocket-Version", "13")
	request.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	for _, origin := range origins {
		request.Header.Add("Origin", origin)
	}
	return request
}

// The key origin is admitted; ur.io's own origin, another origin, an opaque origin's null, an empty Origin, the key
// origin with a path, a port or an http scheme, and two Origins are refused before any frame, with a 403 and no
// upgrade; a request with no Origin passes the allowlist; and with none listed, the default, the key origin is refused.
func TestSessionAdmissionKeyOriginOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultConnectHandlerSettings()
	settings.SessionAdmissionOrigin = SessionAdmissionOriginSettings{BrowserOrigins: []string{testSessionKeyOrigin}}
	// a closing handler answers 503 to whatever passes the allowlist, so a pass shows here with no store reached
	handler := &ConnectHandler{ctx: ctx, settings: settings, closing: true}
	for _, c := range []struct {
		name     string
		origins  []string
		admitted bool
	}{
		{name: "the key origin", origins: []string{testSessionKeyOrigin}, admitted: true},
		{name: "a native client, no Origin", origins: nil, admitted: true},
		{name: "ur.io's own page", origins: []string{testSessionPageOrigin}},
		{name: "another site", origins: []string{"https://elsewhere.example"}},
		{name: "an opaque origin", origins: []string{"null"}},
		{name: "an empty Origin", origins: []string{""}},
		{name: "the key origin with a path", origins: []string{testSessionKeyOrigin + "/"}},
		{name: "the key origin over http", origins: []string{"http://sidecar.ur.example"}},
		{name: "the key origin with a port", origins: []string{testSessionKeyOrigin + ":8443"}},
		{name: "the key origin in another case", origins: []string{"https://Sidecar.ur.example"}},
		{name: "two Origins", origins: []string{testSessionKeyOrigin, testSessionKeyOrigin}},
	} {
		request := testSessionUpgradeRequest(c.origins...)
		if admits := settings.SessionAdmissionOrigin.admits(request); admits != c.admitted {
			t.Errorf("%s: admitted %t", c.name, admits)
		}
		recorder := httptest.NewRecorder()
		handler.Connect(recorder, testSessionUpgradeRequest(c.origins...))
		want := http.StatusForbidden
		if c.admitted {
			want = http.StatusServiceUnavailable
		}
		if recorder.Code != want {
			t.Errorf("%s: answered %d, want %d", c.name, recorder.Code, want)
		}
		if recorder.Code == http.StatusSwitchingProtocols || recorder.Header().Get("Upgrade") != "" {
			t.Errorf("%s: upgraded", c.name)
		}
	}

	dark := DefaultConnectHandlerSettings()
	if len(dark.SessionAdmissionOrigin.BrowserOrigins) != 0 {
		t.Fatalf("the default handler admits %v", dark.SessionAdmissionOrigin.BrowserOrigins)
	}
	darkHandler := &ConnectHandler{ctx: ctx, settings: dark, closing: true}
	recorder := httptest.NewRecorder()
	darkHandler.Connect(recorder, testSessionUpgradeRequest(testSessionKeyOrigin))
	if recorder.Code != http.StatusForbidden {
		t.Errorf("with no origin listed the key origin answered %d", recorder.Code)
	}
	recorder = httptest.NewRecorder()
	darkHandler.Connect(recorder, testSessionUpgradeRequest())
	if recorder.Code != http.StatusServiceUnavailable {
		t.Errorf("with no origin listed a native client answered %d", recorder.Code)
	}
}

// connect.yml's browser_origins keeps each exact https origin once, dropping a wildcard, a path, http:, a loopback
// host, a default port and an uppercase host; a missing file, a missing key and an unreadable file admit no browser;
// and the run takes the list.
func TestSessionAdmissionOriginsFromConfig(t *testing.T) {
	home := exchangeRecordFormatConfigHome(t)
	if settings := sessionAdmissionOriginSettingsFromConfig(); len(settings.BrowserOrigins) != 0 {
		t.Fatalf("without connect.yml: %v", settings.BrowserOrigins)
	}
	path := filepath.Join(home, connectConfigResourceName)
	for _, c := range []struct {
		config string
		want   []string
	}{
		{config: "", want: []string{}},
		{config: "typed_resident_records: true\n", want: []string{}},
		{config: "browser_origins: [" + testSessionKeyOrigin + "]\n", want: []string{testSessionKeyOrigin}},
		{
			config: "browser_origins:\n" +
				"  - " + testSessionKeyOrigin + "\n" +
				"  - " + testSessionKeyOrigin + "\n" +
				"  - https://*.ur.example\n" +
				"  - " + testSessionKeyOrigin + "/v1/\n" +
				"  - http://sidecar.ur.example\n" +
				"  - https://localhost\n" +
				"  - https://127.0.0.1\n" +
				"  - https://sidecar.ur.example:443\n" +
				"  - https://Sidecar.ur.example\n" +
				"  - https://staging.ur.example:8443\n",
			want: []string{testSessionKeyOrigin, "https://staging.ur.example:8443"},
		},
		// unreadable: no browser
		{config: "browser_origins: [" + testSessionKeyOrigin + "\n", want: []string{}},
		{config: "browser_origins: " + testSessionKeyOrigin + "\n", want: []string{}},
	} {
		if err := os.WriteFile(path, []byte(c.config), 0600); err != nil {
			t.Fatal(err)
		}
		if settings := sessionAdmissionOriginSettingsFromConfig(); !slices.Equal(settings.BrowserOrigins, c.want) {
			t.Errorf("%q: %v, want %v", c.config, settings.BrowserOrigins, c.want)
		}
	}

	if err := os.WriteFile(path, []byte("browser_origins: ["+testSessionKeyOrigin+"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	settings := exchangeSettingsForRun(RunOptions{Port: 443})
	if !slices.Equal(settings.ConnectHandlerSettings.SessionAdmissionOrigin.BrowserOrigins, []string{testSessionKeyOrigin}) {
		t.Errorf("a run did not take connect.yml's browser origins: %v", settings.ConnectHandlerSettings.SessionAdmissionOrigin.BrowserOrigins)
	}
}

package mailcheck

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// An access token that needs no renewal.
func testAccess() *oauth2.Token {
	return &oauth2.Token{AccessToken: testToken, Expiry: time.Now().Add(time.Hour)}
}

// Stands for Microsoft's two addresses: codes that a person confirms at the second look, and refresh tokens that change
// at each use.
type testMicrosoft struct {
	stateLock sync.Mutex
	looks     int
	refresh   string
	uses      int
	// answers every renewal with this error, "" for a token
	refusal string
}

// The newest refresh token.
func (self *testMicrosoft) newest() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.refresh
}

func (self *testMicrosoft) refuse(refusal string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refusal = refusal
}

func (self *testMicrosoft) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	writer.Header().Set("Content-Type", "application/json")
	answer := func(status int, value map[string]any) {
		writer.WriteHeader(status)
		json.NewEncoder(writer).Encode(value)
	}
	if request.ParseForm() != nil || request.Form.Get("client_id") != "our-own-app" {
		answer(http.StatusBadRequest, map[string]any{"error": "unauthorized_client", "error_description": "private words"})
		return
	}
	token := func() {
		self.uses++
		self.refresh = fmt.Sprintf("private-refresh-%d", self.uses)
		answer(http.StatusOK, map[string]any{"access_token": testToken, "token_type": "Bearer", "expires_in": 3600, "refresh_token": self.refresh})
	}
	switch {
	case request.URL.Path == "/devicecode" && strings.Contains(request.Form.Get("scope"), "IMAP.AccessAsUser.All offline_access"):
		answer(http.StatusOK, map[string]any{"device_code": "private-device", "user_code": "ABC-DEF", "verification_uri": "https://page.example/code", "expires_in": 60, "interval": 1})
	case request.URL.Path == "/token" && request.Form.Get("device_code") == "private-device":
		self.looks++
		if self.looks == 1 {
			answer(http.StatusBadRequest, map[string]any{"error": "authorization_pending"})
			return
		}
		token()
	case request.URL.Path == "/token" && request.Form.Get("grant_type") == "refresh_token" && self.refusal == "" && request.Form.Get("refresh_token") == self.refresh:
		token()
	default:
		refusal := self.refusal
		if refusal == "" {
			refusal = "invalid_grant"
		}
		answer(http.StatusBadRequest, map[string]any{"error": refusal, "error_description": "private words about the account"})
	}
}

// One sign-in with a code, kept in a file of this user's alone, opens the mailbox from then on: each renewal's new token
// replaces the old, also after a restart. Neither the token nor Microsoft's words get out.
func TestOutlookSignIn(t *testing.T) {
	mail, settings := newTestMail(t)
	microsoft := &testMicrosoft{}
	server := httptest.NewServer(microsoft)
	defer server.Close()
	settings.OutlookClientId = "our-own-app"
	settings.OutlookDeviceUrl, settings.OutlookTokenUrl = server.URL+"/devicecode", server.URL+"/token"
	read := func(signIn *outlookSignIn) error {
		_, err := newImapMailboxes(settings, signIn).Read(t.Context(), Outlook, []string{testMessageId})
		return err
	}
	if err := read(newOutlookSignIn(settings)); err != errOutlookNoSignIn {
		t.Fatalf("before the sign-in: %v", err)
	}
	told := &bytes.Buffer{}
	if err := settings.LoginOutlook(t.Context(), told); err != nil {
		t.Fatal(err)
	}
	if text := told.String(); !strings.Contains(text, "https://page.example/code") || !strings.Contains(text, "ABC-DEF") || strings.Contains(text, "private") {
		t.Errorf("the person was told %q", text)
	}
	path := filepath.Join(settings.StateFolder, "outlook.json")
	for range 2 {
		// a restart each: only the file is left
		if err := read(newOutlookSignIn(settings)); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("the kept sign-in: %v, %v", info, err)
		}
		kept, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(kept), microsoft.newest()) || strings.Contains(string(kept), testToken) {
			t.Errorf("the kept sign-in isn't the newest alone: %v", err)
		}
	}
	if opened := mail.openedFolders(); len(opened) != 2 {
		t.Errorf("opened %q", opened)
	}
	for refusal, want := range map[string]error{"invalid_grant": errOutlookAgain, "unauthorized_client": errOutlookClient, "temporarily_unavailable": errOutlookAnswer} {
		microsoft.refuse(refusal)
		if err := read(newOutlookSignIn(settings)); err != want {
			t.Errorf("%s: %v", refusal, err)
		}
	}
	server.Close()
	if err := read(newOutlookSignIn(settings)); err != errOutlookAnswer {
		t.Errorf("Microsoft out of reach: %v", err)
	}
	settings.OutlookClientId = "another"
	if err := newOutlookSignIn(settings).Login(t.Context(), io.Discard, func(io.Writer, string, string) { t.Error("a code of nobody's") }); err == nil {
		t.Error("a sign-in with nobody to ask")
	}
}

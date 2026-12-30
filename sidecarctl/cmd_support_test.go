// The support rota uses only a synthetic, in-process transport in these tests.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/feedback"
)

// Record the one request and refuse any additional one, including a redirected write.
type testSupportTransport struct {
	request *http.Request
	body    []byte
	status  int
}

// Read the body before releasing it, as the real transport does.
func (self *testSupportTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	self.request = request
	if request.Body != nil {
		defer request.Body.Close()
		data, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		self.body = data
	}
	header := http.Header{}
	header.Set("Location", "https://other.example/")
	return &http.Response{StatusCode: self.status, Header: header, Body: io.NopCloser(strings.NewReader(`{"entry":"synthetic"}`))}, nil
}

// No shared credential lives in a test binary or the command's flags.
func testSupportCredential(t *testing.T) (*supportCredential, string) {
	t.Helper()
	var key [sha256.Size]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatal(err)
	}
	credential := &supportCredential{Host: "operator.example", Key: base64.RawURLEncoding.EncodeToString(key[:])}
	data, err := json.Marshal(credential)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "credential.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return credential, path
}

// The name and note come from stdin. The key goes only to the credential's TLS host.
func TestSidecarctlSupportReplyAsksForAuthor(t *testing.T) {
	credential, path := testSupportCredential(t)
	settings := defaultSupportCommandSettings()
	args := []string{"245", "--expected-seq=7", "--credential=" + path}
	transport := &testSupportTransport{status: http.StatusCreated}
	var prompts, out bytes.Buffer
	if err := settings.run("reply", args, strings.NewReader(" \nreply"), &prompts, &out, transport); err == nil || transport.request != nil {
		t.Fatal("a blank author reached the service")
	}
	var previous string
	for range 2 {
		prompts.Reset()
		out.Reset()
		if err := settings.run("reply", args, strings.NewReader("Synthetic operator\nNote text\n"), &prompts, &out, transport); err != nil {
			t.Fatal(err)
		}
		request := transport.request
		if request == nil || request.Method != http.MethodPost || request.URL.String() != "https://operator.example/v1/triage/entries/245/notes" ||
			request.Header.Get("Authorization") != feedback.TriageAuthorizationPrefix+credential.Key {
			t.Fatal("write was not pinned to the credential's HTTPS origin")
		}
		key := request.Header.Get("Idempotency-Key")
		write := &feedback.TriageWrite{}
		if len(key) != 32 || key == previous || json.Unmarshal(transport.body, write) != nil || write.ExpectedSeq != 7 ||
			write.Author != "Synthetic operator" || write.Note != "Note text" {
			t.Fatal("write lacked a distinct key or reviewed sequence, author and note")
		}
		previous = key
		if !strings.Contains(prompts.String(), "Author name") || strings.Contains(out.String()+prompts.String(), credential.Key) || !json.Valid(out.Bytes()) {
			t.Fatal("unsafe or missing operator output")
		}
	}
	transport.status = http.StatusTemporaryRedirect
	out.Reset()
	if err := settings.run("reply", args, strings.NewReader("Operator\nNote text"), &prompts, &out, transport); err == nil ||
		strings.Contains(err.Error(), credential.Key) || strings.Contains(err.Error(), "Note text") || out.Len() != 0 {
		t.Fatal("a redirect disclosed content or passed as a success")
	}
}

// Every registered command uses the same credential. A malformed agent scope cannot pause the entire network.
func TestSidecarctlSupportRoutes(t *testing.T) {
	_, path := testSupportCredential(t)
	network := server.NewId().String()
	for _, c := range []struct {
		action string
		args   []string
		target string
	}{
		{action: "list", args: []string{"--after=7", "--status=closed"}, target: "entries?after=7&product=urnetwork&status=closed"},
		{action: "list", args: []string{"--regressed"}, target: "entries?product=urnetwork&regressed=true&status="},
		{action: "show", args: []string{"123", "--after=1"}, target: "entries/123?after=1"},
		{action: "draft", args: []string{"123"}, target: "entries/123/draft"},
		{action: "reply", args: []string{"123", "--expected-seq=1"}, target: "entries/123/notes"},
		{action: "status", args: []string{"123", "closed", "--expected-seq=2", "--reason=answered"}, target: "entries/123/status"},
		{action: "pause", args: []string{network, "--agent=agent"}, target: "pause"},
	} {
		if command, _ := sidecarctlCommands.find([]string{"support", c.action}); command == nil {
			t.Fatalf("%s missing", c.action)
		}
		transport := &testSupportTransport{status: http.StatusOK}
		err := defaultSupportCommandSettings().run(c.action, append(c.args, "--credential="+path), strings.NewReader("Operator\nTest"), io.Discard, io.Discard, transport)
		if err != nil || transport.request == nil || transport.request.URL.RequestURI() != "/v1/triage/"+c.target {
			t.Fatalf("unexpected %s request, error %v", c.action, err)
		}
	}
	transport := &testSupportTransport{status: http.StatusOK}
	err := defaultSupportCommandSettings().run("pause", []string{network, "--agent=", "--credential=" + path}, strings.NewReader("Operator\n"), io.Discard, io.Discard, transport)
	if err == nil || transport.request != nil {
		t.Fatal("empty agent widened a pause")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := defaultSupportCommandSettings().credential(path); err == nil {
		t.Fatal("accepted a public credential")
	}
}

// Answers the duty's list and then its mark, and keeps the requests.
type testSupportDutyTransport struct {
	list     string
	requests []*http.Request
	bodies   []string
}

// Answers a list to a GET and the counts to a POST, and keeps each request with its body.
func (self *testSupportDutyTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	body, answer := []byte{}, self.list
	if request.Body != nil {
		defer request.Body.Close()
		var err error
		if body, err = io.ReadAll(request.Body); err != nil {
			return nil, err
		}
	}
	if request.Method == http.MethodPost {
		answer = `{"read":2,"waiting":1}`
	}
	self.requests, self.bodies = append(self.requests, request), append(self.bodies, string(body))
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer))}, nil
}

// The person on duty sees the messages first and then gives their name, which marks exactly these. Without a name, or
// where no person sits at a terminal, nothing is marked.
func TestSidecarctlSupportDutyMarksWhatWasShown(t *testing.T) {
	_, path := testSupportCredential(t)
	settings := defaultSupportCommandSettings()
	list := `{"waiting":3,"messages":[{"entry":"100171","seq":2,"type":"followup","body":{"text":"synthetic"}},{"entry":"100172","seq":1,"type":"submitted"}]}`
	for _, test := range []struct {
		name  string
		list  string
		input io.Reader
		mark  string
	}{
		{name: "a name", list: list, input: strings.NewReader("Person On Duty\n"),
			mark: `{"author":"Person On Duty","messages":[{"entry":"100171","seq":2},{"entry":"100172","seq":1}]}`},
		{name: "an empty line", list: list, input: strings.NewReader("\n")},
		{name: "no terminal", list: list},
		{name: "nothing waits", list: `{"waiting":0,"messages":[]}`, input: strings.NewReader("Person On Duty\n")},
	} {
		transport := &testSupportDutyTransport{list: test.list}
		var prompts, out bytes.Buffer
		if err := settings.duty([]string{"--credential=" + path}, test.input, &prompts, &out, transport); err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if len(transport.requests) == 0 || transport.requests[0].Method != http.MethodGet || transport.requests[0].URL.Path != "/v1/triage/duty" ||
			!strings.Contains(out.String(), `"waiting"`) {
			t.Fatalf("%s: the list was not read and shown", test.name)
		}
		if test.mark == "" {
			if len(transport.requests) != 1 {
				t.Fatalf("%s: marked %s", test.name, transport.bodies[1])
			}
			continue
		}
		if len(transport.requests) != 2 || transport.requests[1].URL.Path != "/v1/triage/duty/read" || transport.bodies[1] != test.mark {
			t.Fatalf("%s: %q", test.name, transport.bodies)
		}
	}
	if err := settings.duty([]string{"--credential=" + path}, strings.NewReader(strings.Repeat("x", settings.feedback.TriageAuthorMaxLength+8)), io.Discard, io.Discard,
		&testSupportDutyTransport{list: list}); err == nil {
		t.Fatal("a name past the limit was taken")
	}
}

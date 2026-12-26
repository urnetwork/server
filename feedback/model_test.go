// Who runs support's model is a setting, and the signed list says whether a message may go there. No real model is
// called here: each one is an httptest server or a recorded round trip.
package feedback

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

// A signed support line naming companies at hosts.
func testSupportLine(t testing.TB, companies map[string]string) *sidecar.SupportPolicyLine {
	t.Helper()
	line := &sidecar.SupportPolicyLine{Host: "feedback.example.com", Subprocessors: []*sidecar.SupportSubprocessor{}}
	for name, host := range companies {
		line.Subprocessors = append(line.Subprocessors, &sidecar.SupportSubprocessor{Name: name, Purpose: "synthetic triage", Retention: "30 days", Hosts: []string{host}})
	}
	data, err := json.Marshal(line)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := sidecar.ParseSupportPolicyLine(data)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// Answers every request with status and body, and keeps what was asked.
type testModelTransport struct {
	status   int
	header   http.Header
	body     string
	requests []*http.Request
	bodies   []string
}

func (self *testModelTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	data, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	self.requests, self.bodies = append(self.requests, request), append(self.bodies, string(data))
	header := self.header
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{StatusCode: self.status, Header: header, Body: io.NopCloser(strings.NewReader(self.body)), Request: request}, nil
}

const testModelDraft = `{"choices":[{"message":{"role":"assistant","content":"A synthetic draft."}}]}`

var testModelMessages = []*SupportModelMessage{{Role: "user", Content: "A synthetic question"}}

// An open model on our own machines needs its address and name, and nothing in the code.
func TestSupportModelOfOurOwnNeedsOnlyItsSetting(t *testing.T) {
	var path, model, bearer string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		asked := &chatSupportRequest{}
		if json.NewDecoder(request.Body).Decode(asked) != nil {
			t.Error("the request is no chat completion")
		}
		path, model, bearer = request.URL.Path, asked.Model, request.Header.Get("Authorization")
		io.WriteString(writer, testModelDraft)
	}))
	defer server.Close()
	own, err := NewSupportModel(&SupportModelSettings{Address: server.URL + "/v1/", Model: "test-open-model"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	draft, err := own.Answer(t.Context(), testSupportLine(t, nil), testModelMessages)
	if err != nil || draft != "A synthetic draft." || path != "/v1/chat/completions" || model != "test-open-model" || bearer != "" || own.Company() != "" {
		t.Fatalf("%q, %v at %s for %s", draft, err, path, model)
	}
}

// An own model is one inside our own network: a name or an address that leads outside gets nothing, whatever the
// setting calls it.
func TestSupportModelOfOurOwnNeverLeavesOurNetwork(t *testing.T) {
	for address, own := range map[string]bool{
		"10.1.2.3": true, "192.168.1.5": true, "172.16.0.9": true, "127.0.0.1": true, "::1": true, "fd00::1": true, "::ffff:10.0.0.1": true,
		"192.0.2.10": false, "8.8.8.8": false, "2001:db8::1": false, "0.0.0.0": false, "169.254.169.254": false, "::ffff:8.8.8.8": false,
	} {
		if supportModelOwnAddr(netip.MustParseAddr(address)) != own {
			t.Errorf("%s is inside our own network: %v", address, !own)
		}
	}
	// 192.0.2.0/24 is for documentation: the refusal comes before any connection
	outside, err := NewSupportModel(&SupportModelSettings{Address: "http://192.0.2.10:9/v1", Model: "test-open-model"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := outside.Answer(t.Context(), testSupportLine(t, nil), testModelMessages); !errors.Is(err, ErrSupportModelNotCovered) {
		t.Fatalf("an address outside: %v", err)
	}
}

// A company's model gets a message only while the signed list names the company, at a host the list gives for it.
func TestSupportModelOfACompanyNeedsItsPlaceOnTheSignedList(t *testing.T) {
	for _, c := range []struct {
		name    string
		address string
		line    map[string]string
		covered bool
	}{
		{name: "listed", address: "https://model.example.com/v1", line: map[string]string{"Test Company": "model.example.com"}, covered: true},
		{name: "one of two", address: "https://model.example.com/v1", line: map[string]string{"Test Company": "model.example.com", "Other Company": "other.example.com"}, covered: true},
		{name: "an empty list", address: "https://model.example.com/v1"},
		{name: "another company", address: "https://model.example.com/v1", line: map[string]string{"Other Company": "model.example.com"}},
		{name: "another host", address: "https://elsewhere.example.com/v1", line: map[string]string{"Test Company": "model.example.com"}},
		{name: "a host below", address: "https://a.model.example.com/v1", line: map[string]string{"Test Company": "model.example.com"}},
		{name: "another port", address: "https://model.example.com:8443/v1", line: map[string]string{"Test Company": "model.example.com"}},
	} {
		transport := &testModelTransport{status: http.StatusOK, body: testModelDraft}
		model, err := NewSupportModel(&SupportModelSettings{Address: c.address, Model: "test-model", Company: "Test Company", Key: "synthetic"}, transport)
		if err != nil {
			t.Fatal(err)
		}
		_, err = model.Answer(t.Context(), testSupportLine(t, c.line), testModelMessages)
		if c.covered && (err != nil || len(transport.requests) != 1) || !c.covered && (!errors.Is(err, ErrSupportModelNotCovered) || len(transport.requests) != 0) {
			t.Errorf("%s: %v, %d requests", c.name, err, len(transport.requests))
		}
	}
	transport := &testModelTransport{status: http.StatusOK, body: testModelDraft}
	model, err := NewSupportModel(&SupportModelSettings{Address: "https://model.example.com/v1", Model: "test-model", Company: "Test Company"}, transport)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := model.Answer(t.Context(), nil, testModelMessages); !errors.Is(err, ErrSupportModelNotCovered) || len(transport.requests) != 0 {
		t.Fatalf("no signed line: %v", err)
	}
	// a redirect is no answer, and nothing follows it
	transport.status, transport.header = http.StatusTemporaryRedirect, http.Header{"Location": {"https://elsewhere.example.com/"}}
	line := testSupportLine(t, map[string]string{"Test Company": "model.example.com"})
	if _, err := model.Answer(t.Context(), line, testModelMessages); !errors.Is(err, ErrSupportModelUnavailable) || len(transport.requests) != 1 {
		t.Fatalf("a redirect: %v, %d requests", err, len(transport.requests))
	}
}

// No setting has a default that names anybody, and half of one is refused.
func TestSupportModelSettingsAreWholeOrRefused(t *testing.T) {
	for name, settings := range map[string]*SupportModelSettings{
		"nothing":                 nil,
		"empty":                   {},
		"no model":                {Address: "http://10.0.0.5:8000/v1"},
		"no address":              {Model: "test-model"},
		"no host":                 {Address: "https:///v1", Model: "test-model"},
		"another scheme":          {Address: "ftp://10.0.0.5/v1", Model: "test-model"},
		"a company without tls":   {Address: "http://model.example.com/v1", Model: "test-model", Company: "Test Company"},
		"a name in the address":   {Address: "https://user@model.example.com/v1", Model: "test-model", Company: "Test Company"},
		"a company that is a gap": {Address: "https://model.example.com/v1", Model: "test-model", Company: " "},
	} {
		if _, err := NewSupportModel(settings, nil); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}

package router

// A buffered answer declares its exact length (WriteResponse). Each answer is
// sent by a real net/http server through the Router, where an answer past
// the server's first write buffer (2 KB) goes out chunked unless the handler
// declared a length; httptest.ResponseRecorder would not show that. The
// answers here are past 4 KB. A streamed answer is left to net/http, and an
// answer that begins after the handler's own declares no length.

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/server/v2026/session"
)

// A JSON answer of about 8 KB.
type contentLengthTestResult struct {
	Items []string `json:"items"`
}

func newContentLengthTestResult() *contentLengthTestResult {
	items := make([]string, 64)
	for i := range items {
		items[i] = fmt.Sprintf("synthetic-item-%02d-%s", i, strings.Repeat("x", 96))
	}
	return &contentLengthTestResult{Items: items}
}

type contentLengthTestArgs struct {
	Synthetic bool `json:"synthetic"`
}

// A 409 refusal that carries its result (RaiseHttpError's result body).
type contentLengthTestRefusal struct{}

func (self *contentLengthTestRefusal) Error() string {
	return "409 Synthetic refusal."
}

func (self *contentLengthTestRefusal) HttpErrorResultBody() any {
	return newContentLengthTestResult()
}

// Sends method to path with body ("" for none) and headers in name, value
// pairs, and reads the whole answer.
func contentLengthTestSend(t *testing.T, client *http.Client, method string, url string, body string, headers ...string) (*http.Response, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, bodyReader)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	resBody, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, resBody
}

// Fails unless the answer declared exactly length, past 4 KB, and was not
// chunked.
func contentLengthTestDeclared(t *testing.T, name string, res *http.Response, length int) {
	t.Helper()
	if length <= 4096 {
		t.Fatalf("%s: the answer is %d bytes, want one past 4 KB", name, length)
	}
	if res.ContentLength != int64(length) || res.Header.Get("Content-Length") != strconv.Itoa(length) {
		t.Errorf("%s: Content-Length %q (%d), want %d", name, res.Header.Get("Content-Length"), res.ContentLength, length)
	}
	if len(res.TransferEncoding) != 0 {
		t.Errorf("%s: Transfer-Encoding %v, want none", name, res.TransferEncoding)
	}
}

// The default answer of a standard wrapper, without and with input, the JSON
// and conditional formatters' answers, and RaiseHttpError's refusal with its
// result body each declare their length. A HEAD declares the GET's length and
// gets no body.
func TestWrapperAnswerDeclaresItsLength(t *testing.T) {
	impl := func(_ *session.ClientSession) (*contentLengthTestResult, error) {
		return newContentLengthTestResult(), nil
	}
	answer := func(w http.ResponseWriter, r *http.Request) {
		WrapNoAuth(impl, w, r)
	}
	routes := []*Route{
		NewRoute(http.MethodGet, "/content-length-test/answer", answer),
		NewRoute(http.MethodHead, "/content-length-test/answer", answer),
		NewRoute(http.MethodPost, "/content-length-test/input", func(w http.ResponseWriter, r *http.Request) {
			WrapWithInputNoAuth(func(_ *contentLengthTestArgs, _ *session.ClientSession) (*contentLengthTestResult, error) {
				return newContentLengthTestResult(), nil
			}, w, r)
		}),
		NewRoute(http.MethodGet, "/content-length-test/json-formatter", func(w http.ResponseWriter, r *http.Request) {
			WrapNoAuth(impl, w, r, JsonFormatter[*contentLengthTestResult](w))
		}),
		NewRoute(http.MethodGet, "/content-length-test/conditional", func(w http.ResponseWriter, r *http.Request) {
			WrapNoAuth(impl, w, r, ConditionalJsonFormatter[*contentLengthTestResult](w, r, "synthetic"))
		}),
		NewRoute(http.MethodGet, "/content-length-test/refusal", func(w http.ResponseWriter, r *http.Request) {
			WrapNoAuth(func(_ *session.ClientSession) (*contentLengthTestResult, error) {
				return nil, &contentLengthTestRefusal{}
			}, w, r)
		}),
	}
	httpServer := httptest.NewServer(NewRouter(t.Context(), routes))
	defer httpServer.Close()
	client := httpServer.Client()

	var answerLength int
	for _, c := range []struct {
		method string
		path   string
		body   string
		status int
	}{
		{method: http.MethodGet, path: "/content-length-test/answer", status: http.StatusOK},
		{method: http.MethodPost, path: "/content-length-test/input", body: `{"synthetic":true}`, status: http.StatusOK},
		{method: http.MethodGet, path: "/content-length-test/json-formatter", status: http.StatusOK},
		{method: http.MethodGet, path: "/content-length-test/conditional", status: http.StatusOK},
		{method: http.MethodGet, path: "/content-length-test/refusal", status: http.StatusConflict},
	} {
		name := c.method + " " + c.path
		res, body := contentLengthTestSend(t, client, c.method, httpServer.URL+c.path, c.body)
		if res.StatusCode != c.status {
			t.Fatalf("%s: status %d, want %d", name, res.StatusCode, c.status)
		}
		contentLengthTestDeclared(t, name, res, len(body))
		if c.path == "/content-length-test/answer" {
			answerLength = len(body)
		}
	}

	res, body := contentLengthTestSend(t, client, http.MethodHead, httpServer.URL+"/content-length-test/answer", "")
	if res.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("HEAD: status %d with %d body bytes, want 200 with none", res.StatusCode, len(body))
	}
	contentLengthTestDeclared(t, "HEAD", res, answerLength)
}

// A keyed answer declares its length through the gate's recorder, and a repeat
// of the key gets that answer replayed from the record, which keeps no
// Content-Length: the replay declares the length of the body it sends.
func TestIdempotentReplayDeclaresItsLength(t *testing.T) {
	store := &idempotencyMetricsTestStore{values: map[[32]byte][]byte{}}
	policy := &IdempotencyPolicy{Store: store, Scope: IdempotencyScopeRoute, Settings: DefaultIdempotencySettings()}
	var runs atomic.Int32
	route := Idempotent(NewRoute(http.MethodPost, "/content-length-test/idempotent", func(w http.ResponseWriter, r *http.Request) {
		WrapWithInputNoAuth(func(_ *contentLengthTestArgs, _ *session.ClientSession) (*contentLengthTestResult, error) {
			runs.Add(1)
			return newContentLengthTestResult(), nil
		}, w, r)
	}), policy)
	apiRouter := NewRouter(t.Context(), []*Route{route})
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// a synthetic pepper: the test runs without a vault
		ctx := Testing_WithIdempotencyPepper(r.Context(), []byte("synthetic-content-length-test-pepper"))
		apiRouter.ServeHTTP(w, r.WithContext(ctx))
	}))
	defer httpServer.Close()
	client := httpServer.Client()

	url := httpServer.URL + "/content-length-test/idempotent"
	key := "content-length-test-key-0000000001"
	first, firstBody := contentLengthTestSend(t, client, http.MethodPost, url, `{"synthetic":true}`, UrIdempotencyKeyHeader, key)
	if first.StatusCode != http.StatusOK || first.Header.Get(IdempotentReplayedHeader) != "" {
		t.Fatalf("first: status %d, replayed %q", first.StatusCode, first.Header.Get(IdempotentReplayedHeader))
	}
	contentLengthTestDeclared(t, "first", first, len(firstBody))
	repeat, repeatBody := contentLengthTestSend(t, client, http.MethodPost, url, `{"synthetic":true}`, UrIdempotencyKeyHeader, key)
	if repeat.StatusCode != http.StatusOK || repeat.Header.Get(IdempotentReplayedHeader) != "true" {
		t.Fatalf("repeat: status %d, replayed %q, want a replayed 200", repeat.StatusCode, repeat.Header.Get(IdempotentReplayedHeader))
	}
	if string(repeatBody) != string(firstBody) {
		t.Fatalf("the replayed body is not the first answer's")
	}
	if n := runs.Load(); n != 1 {
		t.Fatalf("the route ran %d times, want once", n)
	}
	contentLengthTestDeclared(t, "replay", repeat, len(repeatBody))
}

// A streamed answer, written and flushed in parts, is left to net/http: it
// declares no length and goes out chunked, through the same Router.
func TestStreamedAnswerDeclaresNoLength(t *testing.T) {
	const partCount = 8
	part := "data: " + strings.Repeat("y", 1024) + "\n\n"
	routes := []*Route{
		NewRoute(http.MethodGet, "/content-length-test/events", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			controller := http.NewResponseController(w)
			for range partCount {
				io.WriteString(w, part)
				if err := controller.Flush(); err != nil {
					t.Errorf("flush: %s", err)
					return
				}
			}
		}),
	}
	httpServer := httptest.NewServer(NewRouter(t.Context(), routes))
	defer httpServer.Close()

	res, body := contentLengthTestSend(t, httpServer.Client(), http.MethodGet, httpServer.URL+"/content-length-test/events", "")
	if res.StatusCode != http.StatusOK || string(body) != strings.Repeat(part, partCount) {
		t.Fatalf("status %d with %d body bytes, want 200 with %d", res.StatusCode, len(body), partCount*len(part))
	}
	if res.ContentLength != -1 || res.Header.Get("Content-Length") != "" {
		t.Errorf("Content-Length %q (%d), want none", res.Header.Get("Content-Length"), res.ContentLength)
	}
	if len(res.TransferEncoding) != 1 || res.TransferEncoding[0] != "chunked" {
		t.Errorf("Transfer-Encoding %v, want chunked", res.TransferEncoding)
	}
}

// An answer written after the handler's own answer began, as the router's
// answer to a panic mid-answer is, declares no length: it would cover only the
// last bytes. The recorder's header map stands in for that of a writer that
// sends its head with the first bytes it flushes, as http3's does.
func TestStartedAnswerDeclaresNoLength(t *testing.T) {
	routes := []*Route{
		NewRoute(http.MethodGet, "/content-length-test/started", func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "partial ")
			RaiseHttpError(errors.New("409 Synthetic refusal."), w)
		}),
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/content-length-test/started", nil)
	NewRouter(t.Context(), routes).ServeHTTP(w, r)
	if w.Body.String() != "partial Synthetic refusal.\n" {
		t.Fatalf("body %q", w.Body.String())
	}
	if contentLength := w.Header().Get("Content-Length"); contentLength != "" {
		t.Fatalf("Content-Length %q for a %d byte body, want none", contentLength, w.Body.Len())
	}
}

// A writer that unwraps to the next writer of its chain.
type contentLengthTestUnwrapper struct {
	http.ResponseWriter
	next http.ResponseWriter
}

func (self *contentLengthTestUnwrapper) Unwrap() http.ResponseWriter {
	return self.next
}

// A writer whose Unwrap chain is a cycle, or nests past
// responseStartedUnwrapBound, is answered whole, with its length: the search
// for the metrics writer ends at the bound rather than walking the chain
// forever.
func TestUnwrapCycleIsAnsweredWithItsLength(t *testing.T) {
	cycleRecorder := httptest.NewRecorder()
	cycle := &contentLengthTestUnwrapper{ResponseWriter: cycleRecorder}
	cycle.next = cycle
	deepRecorder := httptest.NewRecorder()
	var deep http.ResponseWriter = deepRecorder
	// far past the bound
	for range 64 {
		deep = &contentLengthTestUnwrapper{ResponseWriter: deep, next: deep}
	}
	for _, c := range []struct {
		name     string
		writer   http.ResponseWriter
		recorder *httptest.ResponseRecorder
	}{
		{name: "cycle", writer: cycle, recorder: cycleRecorder},
		{name: "deep", writer: deep, recorder: deepRecorder},
	} {
		RaiseHttpError(errors.New("503 Synthetic outage."), c.writer)
		body := c.recorder.Body.String()
		if c.recorder.Code != http.StatusServiceUnavailable || body != "Synthetic outage.\n" {
			t.Fatalf("%s: status %d, body %q", c.name, c.recorder.Code, body)
		}
		if contentLength := c.recorder.Header().Get("Content-Length"); contentLength != strconv.Itoa(len(body)) {
			t.Errorf("%s: Content-Length %q, want %d", c.name, contentLength, len(body))
		}
	}
}

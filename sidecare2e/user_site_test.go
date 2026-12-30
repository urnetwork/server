//go:build sidecar_e2e && sidecar_pending && !windows

// CTEST-M13-07's SITE-2 headless cases. The page and Workers are fixture
// assets until the product's compute page Worker and engine ship. The tests
// drive Chromium's real frame messages, Web Locks, CSP, IndexedDB and OPFS.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	sitePageHost       = "page.compute.example"
	siteKeyHost        = "keys.compute.example"
	siteApiHost        = "api.compute.example"
	siteModelChunk     = "synthetic model chunk\n"
	siteBrowserTimeout = 30 * time.Second
)

//go:embed testdata/pagecompute/*.js
var siteBrowserAssets embed.FS

// The fixture origins share one loopback TLS listener. Counts include each
// actual engine start and the browser's authorized artifact fetches.
type siteBrowserRoutes struct {
	port string

	stateLock         sync.Mutex
	requestCounts     map[string]int
	credentialHeaders []string
}

// One synthetic HTTPS origin on the fixture listener.
func (self *siteBrowserRoutes) origin(host string) string {
	return "https://" + host + self.port
}

// Gets the number of requests a particular route received.
func (self *siteBrowserRoutes) count(path string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.requestCounts[path]
}

// Serves fixture assets with separate page and engine policies. Only the
// engine's origin can read the model bytes, and its requests are captured.
func (self *siteBrowserRoutes) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	self.stateLock.Lock()
	self.requestCounts[request.URL.Path]++
	if request.URL.Path == "/model-chunk" {
		for _, header := range []string{"Authorization", "Cookie", "Dpop"} {
			if request.Header.Get(header) != "" {
				self.credentialHeaders = append(self.credentialHeaders, header)
			}
		}
	}
	self.stateLock.Unlock()
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("X-Content-Type-Options", "nosniff")
	pageOrigin := self.origin(sitePageHost)
	keyOrigin := self.origin(siteKeyHost)
	apiOrigin := self.origin(siteApiHost)
	path := request.URL.Path
	asset := ""
	switch request.Host {
	case sitePageHost + self.port:
		response.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; frame-src "+keyOrigin)
		if path == "/app" {
			network := request.URL.Query().Get("network")
			if network != "alpha" && network != "beta" {
				http.NotFound(response, request)
				return
			}
			response.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(response, `<!doctype html><title>Fixture app</title><iframe data-src="%s/frame?network=%s"></iframe><script src="/outer.js" defer></script>`, keyOrigin, network)
			return
		}
		if path == "/outer.js" {
			asset = "outer.js"
		}
	case siteKeyHost + self.port:
		response.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; worker-src 'self'; frame-ancestors "+pageOrigin)
		switch path {
		case "/frame":
			network := request.URL.Query().Get("network")
			if network != "alpha" && network != "beta" {
				http.NotFound(response, request)
				return
			}
			response.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(response, `<!doctype html><title>Fixture key origin</title><body data-page-origin="%s" data-api-origin="%s" data-network="%s"><script src="/frame.js" defer></script></body>`, pageOrigin, apiOrigin, network)
			return
		case "/frame.js", "/page-worker.js":
			asset = path[1:]
		case "/engine-worker.js":
			response.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self' 'wasm-unsafe-eval'; connect-src 'self' "+apiOrigin)
			asset = "engine-worker.js"
		case "/engine.wasm":
			response.Header().Set("Content-Type", "application/wasm")
			// The magic bytes and version of an empty WebAssembly module.
			response.Write([]byte{0, 'a', 's', 'm', 1, 0, 0, 0})
			return
		}
	case siteApiHost + self.port:
		if path == "/model-chunk" && request.Header.Get("Origin") == keyOrigin {
			response.Header().Set("Access-Control-Allow-Origin", keyOrigin)
			response.Header().Set("Content-Type", "application/octet-stream")
			fmt.Fprint(response, siteModelChunk)
			return
		}
	}
	if asset == "" {
		http.NotFound(response, request)
		return
	}
	data, err := siteBrowserAssets.ReadFile("testdata/pagecompute/" + asset)
	if err != nil {
		http.Error(response, err.Error(), http.StatusInternalServerError)
		return
	}
	response.Header().Set("Content-Type", "application/javascript")
	if asset == "engine-worker.js" {
		digest := sha256.Sum256([]byte(siteModelChunk))
		fmt.Fprint(response, strings.Replace(string(data), "<fixture model sha256>", fmt.Sprintf("%x", digest), 1))
		return
	}
	response.Write(data)
}

// One Chromium process and its DevTools transport. Tests issue commands
// serially. The pipe carries null-terminated JSON without opening a debug port.
type siteBrowser struct {
	command  *os.File
	response *bufio.Reader
	nextId   int
	routes   *siteBrowserRoutes
}

// Starts Chromium with a fresh profile. Names and certificate pins belong
// to the fixture, and Chromium's proxy refuses all other destinations.
func newSiteBrowser(t *testing.T) *siteBrowser {
	t.Helper()
	routes := &siteBrowserRoutes{requestCounts: map[string]int{}}
	server := httptest.NewTLSServer(routes)
	t.Cleanup(server.Close)
	routes.port = strings.TrimPrefix(server.URL, "https://127.0.0.1")
	browser := startSiteBrowser(t, server, siteBrowserTimeout, sitePageHost+routes.port, siteKeyHost+routes.port, siteApiHost+routes.port)
	browser.routes = routes
	return browser
}

// Starts Chromium against one listener, which answers for each of the
// authorities and nothing else does. The timeout bounds the browser's life.
func startSiteBrowser(t testing.TB, server *httptest.Server, timeout time.Duration, authorities ...string) *siteBrowser {
	t.Helper()
	return startSiteBrowserOver(t, func(string) (net.Conn, error) {
		return net.DialTimeout("tcp", server.Listener.Addr().String(), timeout)
	}, server.Certificate(), timeout, authorities...)
}

// Starts Chromium with dial as its whole network: it opens each connection to
// one of the authorities. Chromium knows no root of the fixture's: it takes
// certificate from them, and what certificate issued.
func startSiteBrowserOver(t testing.TB, dial func(authority string) (net.Conn, error), certificate *x509.Certificate, timeout time.Duration, authorities ...string) *siteBrowser {
	t.Helper()
	browserPath := os.Getenv("SIDECAR_CHROMIUM")
	if browserPath == "" {
		for _, name := range []string{"chromium", "chromium-browser", "google-chrome"} {
			if path, err := exec.LookPath(name); err == nil {
				browserPath = path
				break
			}
		}
	}
	if browserPath == "" {
		t.Skip("headless Chromium is unavailable; set SIDECAR_CHROMIUM to its executable")
	}
	allowedHosts := make(map[string]bool, len(authorities))
	for _, authority := range authorities {
		allowedHosts[authority] = true
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodConnect || !allowedHosts[request.Host] {
			http.Error(response, "outside the Chromium fixture", http.StatusForbidden)
			return
		}
		upstream, err := dial(request.Host)
		if err != nil {
			http.Error(response, "fixture listener unavailable", http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		client, buffered, err := http.NewResponseController(response).Hijack()
		if err != nil {
			return
		}
		defer client.Close()
		deadline := time.Now().Add(timeout)
		_ = client.SetDeadline(deadline)
		_ = upstream.SetDeadline(deadline)
		if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		if err := buffered.Flush(); err != nil {
			return
		}
		copied := make(chan struct{})
		go func() {
			defer close(copied)
			defer upstream.Close()
			_, _ = io.Copy(upstream, buffered)
		}()
		_, _ = io.Copy(client, upstream)
		_ = client.Close()
		<-copied
	}))
	t.Cleanup(proxy.Close)
	certificatePin := sha256.Sum256(certificate.RawSubjectPublicKeyInfo)
	profile := t.TempDir()
	args := []string{
		"--headless=new", "--remote-debugging-pipe", "--user-data-dir=" + filepath.Join(profile, "profile"),
		"--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
		"--ignore-certificate-errors-spki-list=" + base64.StdEncoding.EncodeToString(certificatePin[:]),
		"--proxy-server=" + proxy.URL, "--proxy-bypass-list=<-loopback>",
		"--disable-background-networking", "--disable-component-update", "--disable-domain-reliability",
		"--disable-extensions", "--disable-gpu", "--disable-sync", "--no-first-run", "--no-default-browser-check",
		"about:blank",
	}
	if os.Getenv("SIDECAR_CHROMIUM_NO_SANDBOX") == "1" {
		args = append([]string{"--no-sandbox"}, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	browserCommand, driverCommand, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { driverCommand.Close() })
	defer browserCommand.Close()
	driverResponse, browserResponse, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { driverResponse.Close() })
	defer browserResponse.Close()
	deadline, _ := ctx.Deadline()
	if err := driverResponse.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := driverCommand.SetWriteDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(profile, "chromium.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Close() })
	cmd := exec.CommandContext(ctx, browserPath, args...)
	cmd.ExtraFiles = []*os.File{browserCommand, browserResponse}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	browser := &siteBrowser{command: driverCommand, response: bufio.NewReader(driverResponse)}
	t.Cleanup(func() {
		// Let Chromium stop its renderers and flush its profile before
		// removing the directory. The command context bounds a failed exit.
		_, _ = driverCommand.Write([]byte("{\"id\":-1,\"method\":\"Browser.close\"}\x00"))
		_ = cmd.Wait()
		driverCommand.Close()
		if t.Failed() {
			data, err := os.ReadFile(log.Name())
			if err == nil && len(data) > 0 {
				t.Logf("Chromium: %s", data)
			}
		}
	})
	return browser
}

// Sends a DevTools command and ignores events while waiting for its answer.
func (self *siteBrowser) call(t testing.TB, sessionId string, method string, params any, result any) {
	t.Helper()
	self.nextId++
	command := struct {
		Id        int    `json:"id"`
		SessionId string `json:"sessionId,omitempty"`
		Method    string `json:"method"`
		Params    any    `json:"params,omitempty"`
	}{Id: self.nextId, SessionId: sessionId, Method: method, Params: params}
	data, err := json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.command.Write(append(data, 0)); err != nil {
		t.Fatalf("Chromium %s: %v", method, err)
	}
	for {
		data, err := self.response.ReadBytes(0)
		if err != nil {
			t.Fatalf("Chromium %s: %v", method, err)
		}
		var reply struct {
			Id     int             `json:"id"`
			Error  json.RawMessage `json:"error"`
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(data[:len(data)-1], &reply); err != nil {
			t.Fatalf("Chromium %s reply: %v", method, err)
		}
		if reply.Id != self.nextId {
			continue
		}
		if len(reply.Error) != 0 {
			t.Fatalf("Chromium %s: %s", method, reply.Error)
		}
		if result != nil {
			if err := json.Unmarshal(reply.Result, result); err != nil {
				t.Fatalf("Chromium %s result: %v", method, err)
			}
		}
		return
	}
}

// Opens a tab to the network's fixture page and attaches its DevTools session.
func (self *siteBrowser) open(t *testing.T, network string) string {
	t.Helper()
	var target struct{ TargetId string }
	self.call(t, "", "Target.createTarget", map[string]string{"url": "about:blank"}, &target)
	var session struct{ SessionId string }
	self.call(t, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetId, "flatten": true}, &session)
	var nav struct{ ErrorText string }
	self.call(t, session.SessionId, "Page.navigate", map[string]string{"url": self.routes.origin(sitePageHost) + "/app?network=" + network}, &nav)
	if nav.ErrorText != "" {
		t.Fatal(nav.ErrorText)
	}
	return session.SessionId
}

// Sends one operation through the tab's frame bridge and decodes its reply.
func (self *siteBrowser) page(t *testing.T, sessionId string, method string, args any, result any) {
	t.Helper()
	request, err := json.Marshal([]any{method, args})
	if err != nil {
		t.Fatal(err)
	}
	expression := `(async () => {
		if (!window.fixture && document.readyState !== 'complete') {
			await new Promise(resolve => window.addEventListener('load', resolve, {once: true}));
		}
		return window.fixture.call(...` + string(request) + `);
	})()`
	var reply struct {
		Result struct {
			Value json.RawMessage
		}
		ExceptionDetails json.RawMessage
	}
	self.call(t, sessionId, "Runtime.evaluate", map[string]any{"expression": expression, "awaitPromise": true, "returnByValue": true}, &reply)
	if len(reply.ExceptionDetails) != 0 {
		t.Fatalf("page %s: %s", method, reply.ExceptionDetails)
	}
	if result != nil {
		if err := json.Unmarshal(reply.Result.Value, result); err != nil {
			t.Fatalf("page %s result: %v", method, err)
		}
	}
}

// What an engine start on a tab says about the lock and current Worker.
type siteEngineStart struct {
	State  string
	Reason string
	Engine string
}

// What a model in the browser still needs of the product, for the reports of a run that cannot reach SITE-2's case.
const site2Missing = "not run: a model in the browser comes after version 1 (CO-145), so ur.io's page runs none of its own. The product has no engine Worker, no WebGPU probe and no ur-models bucket " +
	"(DESIGN-COMPUTE.md 6.5, CO-47, CO-49): sidecar/infer_host_state_js.go gives the page no place for a model, sidecar.ur.io serves no /v1/engine/, " +
	"and the release's infer_manifest.json names no browser model"

// SITE-2's parts that the product has: a model's index, chunks, resume and check, by the native downloader that a page's
// fixture asks. The headless parts drive a browser through pages of the test's own (testdata/pagecompute), which prove
// what the browser does and nothing of ur.io's, so each has its own test and none counts for the case.
func TestE2eUserSite2(t *testing.T) {
	t.Skip(site2Missing)
}

// The parts of SITE-2 that the product has, by its native downloader under Node.
func TestE2eUserSite2Download(t *testing.T) {
	checkSite2Node(t)
}

// The policy the fixture's engine page is held to in a real browser.
func TestE2eSite2EnginePolicy(t *testing.T) {
	checkSiteEnginePolicy(t)
}

// The page Harness under Node beside SITE-3's journey (user_site_harness_test.go), with the page's fixture adapter
// connecting it to a native Harness, its approvals and its continuation.
func TestE2eSitePageHarnessCarrier(t *testing.T) {
	runSiteNode(t, true, "TestPageHarnessUsesCarrierApprovalAndContinuesOnDesktop")
}

// The underlying top-level Go tests drive Node's Go/Wasm runner and host
// adapters within the Sidecar module's fixture package. Check each receipt
// because go test exits successfully for a selector that matches no test.
func runSiteNode(t *testing.T, testHooks bool, names ...string) []byte {
	t.Helper()
	selector := "^(" + strings.Join(names, "|") + ")$"
	args := []string{"test", "-count=1", "-json", "-run", selector}
	if testHooks {
		args = append(args, "-tags=sidecar_testhooks")
	}
	args = append(args, "github.com/urnetwork/sidecar/sidecartest/computetest")
	cmd := exec.CommandContext(t.Context(), "go", args...)
	cmd.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Node page fixture: %v\n%s", err, output)
	}
	testStates := make(map[string]string, len(names))
	for _, name := range names {
		testStates[name] = ""
	}
	events := json.NewDecoder(bytes.NewReader(output))
	for {
		var event struct{ Test, Action string }
		if err := events.Decode(&event); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("malformed Node test receipt: %v\n%s", err, output)
		}
		state, expected := testStates[event.Test]
		if !expected || event.Action == "output" {
			continue
		}
		if !(state == "" && event.Action == "run" || state == "run" && event.Action == "pass") {
			t.Fatalf("unexpected Node test event %s after %q for %s\n%s", event.Action, state, event.Test, output)
		}
		testStates[event.Test] = event.Action
	}
	for _, name := range names {
		if testStates[name] != "pass" {
			t.Fatalf("missing Node test pass for %s\n%s", name, output)
		}
	}
	t.Logf("Node page cases passed: %s", strings.Join(names, ", "))
	return output
}

// Exercises the real Worker CSP and adapter absence in headless Chromium.
func checkSiteEnginePolicy(t *testing.T) {
	t.Helper()
	browser := newSiteBrowser(t)
	tab := browser.open(t, "alpha")
	var started siteEngineStart
	browser.page(t, tab, "startEngine", nil, &started)
	if started.State != "ready" || started.Engine == "" {
		t.Fatalf("engine start: %+v", started)
	}
	var probe struct{ Reason, Alternative string }
	browser.page(t, tab, "probe", nil, &probe)
	if probe.Reason != "webgpu-unavailable" || probe.Alternative != "desktop-app" {
		t.Fatalf("probe with GPU disabled: %+v", probe)
	}
	var cached struct {
		ByteCount int
		Persisted bool
	}
	browser.page(t, tab, "cacheModel", nil, &cached)
	if cached.ByteCount != len(siteModelChunk) || cached.Persisted {
		t.Fatalf("cached model: %+v", cached)
	}
	var violations []string
	browser.page(t, tab, "violations", nil, &violations)
	if len(violations) != 0 {
		t.Fatalf("CSP violations: %v", violations)
	}
	routes := browser.routes
	if routes.count("/engine.wasm") != 1 || routes.count("/model-chunk") != 1 {
		t.Fatal("worker did not fetch the engine and model exactly once")
	}
	routes.stateLock.Lock()
	defer routes.stateLock.Unlock()
	if len(routes.credentialHeaders) != 0 {
		t.Fatalf("model fetch carried credentials: %v", routes.credentialHeaders)
	}
}

// Two tabs on one network relay to one engine. A different network waits
// until the owning frame has terminated its Worker and released the lock.
func TestE2eSite2SharesEngineAcrossTabs(t *testing.T) {
	checkSiteEngineSharing(t)
}

// Checks that the process count and identity change only after releasing
// the first network's lock.
func checkSiteEngineSharing(t *testing.T) {
	t.Helper()
	browser := newSiteBrowser(t)
	owner := browser.open(t, "alpha")
	var first siteEngineStart
	browser.page(t, owner, "startEngine", nil, &first)
	if first.State != "ready" || first.Engine == "" {
		t.Fatalf("owner's engine: %+v", first)
	}
	follower := browser.open(t, "alpha")
	var second siteEngineStart
	browser.page(t, follower, "startEngine", nil, &second)
	if second.State != "shared" || second.Engine != first.Engine {
		t.Fatalf("same network's engine: %+v, want %s", second, first.Engine)
	}
	other := browser.open(t, "beta")
	var third siteEngineStart
	browser.page(t, other, "startEngine", nil, &third)
	if third.State != "waiting" || third.Reason != "model-in-use-in-another-tab" || third.Engine != "" {
		t.Fatalf("other network's engine: %+v", third)
	}
	if starts := browser.routes.count("/engine-worker.js"); starts != 1 {
		t.Fatalf("workers before release = %d, want 1", starts)
	}
	browser.page(t, owner, "stopEngine", nil, nil)
	var nextEngine string
	browser.page(t, other, "waitForEngine", nil, &nextEngine)
	if nextEngine == "" || nextEngine == first.Engine {
		t.Fatalf("other network did not start a fresh engine: %q", nextEngine)
	}
	if starts := browser.routes.count("/engine-worker.js"); starts != 2 {
		t.Fatalf("workers after release = %d, want 2", starts)
	}
}

// Deleting the model's actual OPFS bucket leaves a reload able to read the
// page Worker's default-bucket state from IndexedDB.
func TestE2eSite2ModelEvictionKeepsPageWorkerState(t *testing.T) {
	checkSiteModelEviction(t)
}

// Drives a distinct page Worker after deleting only the model bucket.
func checkSiteModelEviction(t *testing.T) {
	t.Helper()
	browser := newSiteBrowser(t)
	tab := browser.open(t, "alpha")
	const state = "fixture conversation entry"
	browser.page(t, tab, "putPageState", state, nil)
	browser.page(t, tab, "startEngine", nil, nil)
	browser.page(t, tab, "cacheModel", nil, nil)
	var size int
	browser.page(t, tab, "modelSize", nil, &size)
	if size != len(siteModelChunk) {
		t.Fatalf("model size before eviction = %d, want %d", size, len(siteModelChunk))
	}
	browser.page(t, tab, "evictModels", nil, nil)
	browser.page(t, tab, "modelSize", nil, &size)
	if size != 0 {
		t.Fatalf("model size after eviction = %d, want 0", size)
	}
	newTab := browser.open(t, "alpha")
	var got string
	browser.page(t, newTab, "readPageState", nil, &got)
	if got != state {
		t.Fatalf("new page Worker read %q after eviction, want %q", got, state)
	}
}

// A lost-device reply from the fake engine restarts the dedicated Worker.
// The retried turn uses its replacement and leaves the page state readable.
func TestE2eSite2RestartsEngineAfterGpuLoss(t *testing.T) {
	checkSiteEngineRecovery(t)
}

// Exercises the recovery path on an actual Worker lifetime boundary.
func checkSiteEngineRecovery(t *testing.T) {
	t.Helper()
	browser := newSiteBrowser(t)
	tab := browser.open(t, "alpha")
	const state = "fixture conversation before GPU loss"
	browser.page(t, tab, "putPageState", state, nil)
	var started siteEngineStart
	browser.page(t, tab, "startEngine", nil, &started)
	var retried struct{ OldEngine, NewEngine, Answer string }
	browser.page(t, tab, "retryTurnAfterGpuLoss", "fixture prompt", &retried)
	if started.Engine == "" || retried.OldEngine != started.Engine || retried.NewEngine == "" || retried.NewEngine == retried.OldEngine || retried.Answer != "fixture reply to fixture prompt" {
		t.Fatalf("GPU loss recovery: initial %+v, retried %+v", started, retried)
	}
	if starts := browser.routes.count("/engine-worker.js"); starts != 2 {
		t.Fatalf("workers after GPU loss = %d, want 2", starts)
	}
	var pageState string
	browser.page(t, tab, "readPageState", nil, &pageState)
	if pageState != state {
		t.Fatalf("page Worker state after GPU loss = %q, want %q", pageState, state)
	}
}

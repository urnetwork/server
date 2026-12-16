//go:build sidecar_e2e && sidecar_pending && !windows

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

//go:embed testdata/siteonboarding/page_host.mjs
var site1PageHost []byte

const site1Version = "1.2.3-1"

var site1BrowserFiles = []string{"index.html", "loader.js", "worker.js", "sidecar.wasm"}

// Runs the signed production Wasm on Node, using the production frame and
// relay modules and the existing private signed member/EVS fixture.
func TestE2eUserSite1(t *testing.T) {
	testSite1StagedWorker(t, false)
}

// This adds the production page-side client to the existing Worker fixture.
// It is not the canonical public /app, release, or mobile handoff journey.
func TestE2eUserSite1PageClient(t *testing.T) {
	testSite1StagedWorker(t, true)
}

func testSite1StagedWorker(t *testing.T, withPageClient bool) {
	t.Helper()
	frontend := site1Input(t, "UR_SITE1_FRONTEND_ROOT")
	sdkJs := site1Input(t, "UR_SITE1_SDK_JS")
	wasm := site1Input(t, "UR_SITE1_WASM")
	memberBinary := site1Input(t, "UR_SITE1_MEMBER_BINARY")
	site1Private(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	for _, name := range []string{"node", "python3", "ssh-keygen"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("requires %s for the signed browser release fixture", name)
		}
	}
	work := t.TempDir()
	promoted := filepath.Join(work, "promoted", "v1")
	var pageOrigin, keyOrigin, pageHost, keyHost, keyCsp, fingerprint string
	site := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		switch r.URL.Path {
		case "/app":
			if r.Host != pageHost {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; frame-src "+keyOrigin+"; frame-ancestors 'none'; base-uri 'none'")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<!doctype html><title>Sign in fixture</title><iframe src="%s/v1/"></iframe><output id="release-key">%s</output>`, keyOrigin, fingerprint)
		case "/v1/", "/v1/loader.js", "/v1/worker.js", "/v1/sidecar.wasm":
			if r.Host != keyHost {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Security-Policy", keyCsp)
			name := strings.TrimPrefix(r.URL.Path, "/v1/")
			if name == "" {
				name = "index.html"
			}
			file, err := os.Open(filepath.Join(promoted, name))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			defer file.Close()
			if name == "sidecar.wasm" {
				w.Header().Set("Content-Type", "application/wasm")
			}
			http.ServeContent(w, r, name, time.Time{}, file)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(site.Close)
	port := site.Listener.Addr().(*net.TCPAddr).Port
	pageHost = fmt.Sprintf("ur.sidecartest.example:%d", port)
	keyHost = fmt.Sprintf("sidecar.sidecartest.example:%d", port)
	pageOrigin, keyOrigin = "https://"+pageHost, "https://"+keyHost
	keyCsp = "default-src 'none'; script-src 'self' 'wasm-unsafe-eval'; connect-src 'self'"
	for _, service := range []string{"api", "auth", "evs", "gkm"} {
		keyCsp += fmt.Sprintf(" https://%s.sidecartest.example:%d", service, port)
	}
	keyCsp += "; frame-ancestors " + pageOrigin
	staged := site1Stage(t, ctx, frontend, wasm, work, pageOrigin, port)
	release := site1Sign(t, ctx, work, staged, site1BrowserFiles)
	fingerprint = release.fingerprint
	promote := func() ([]byte, error) {
		return exec.CommandContext(ctx, "python3", filepath.Join(frontend, "sidecar.ur.io", "promoted.py"),
			release.public, release.key, release.releases, "--output", filepath.Dir(promoted)).CombinedOutput()
	}
	if output, err := promote(); err != nil {
		t.Fatalf("verify the staged browser promotion: %v\n%s", err, output)
	}
	loaderPath := filepath.Join(staged, "loader.js")
	loader := site1Read(t, loaderPath)
	site1Write(t, loaderPath, append(bytes.Clone(loader), '\n'))
	if output, err := promote(); err == nil || !bytes.Contains(output, []byte("loader.js differs from its promoted checksum")) {
		t.Fatalf("promotion did not reject the changed signed loader: %v\n%s", err, output)
	}
	if !bytes.Equal(site1Read(t, filepath.Join(promoted, "loader.js")), loader) {
		t.Fatal("the failed promotion changed the served loader")
	}
	site.Start()
	client := site.Client()
	app, page := site1Get(t, ctx, client, site.URL+"/app", pageHost)
	if app.Get("Content-Security-Policy") != "default-src 'none'; script-src 'self'; frame-src "+keyOrigin+"; frame-ancestors 'none'; base-uri 'none'" ||
		!bytes.Contains(page, []byte(`src="`+keyOrigin+`/v1/"`)) || !bytes.Contains(page, []byte(fingerprint)) ||
		bytes.Contains(bytes.ToLower(page), []byte("<script")) {
		t.Fatal("the private app host did not keep its script and frame policy or display the test release key fingerprint")
	}
	frame, document := site1Get(t, ctx, client, site.URL+"/v1/", keyHost)
	if frame.Get("Content-Security-Policy") != keyCsp ||
		bytes.Count(document, []byte("<script")) != 1 || !bytes.Contains(document, []byte(`src="loader.js"`)) {
		t.Fatal("the signed key-origin document did not serve only its loader under the private frame policy")
	}
	_, served := site1Get(t, ctx, client, site.URL+"/v1/sidecar.wasm", keyHost)
	if sha256.Sum256(served) != release.digests["sidecar.wasm"] {
		t.Fatal("the served Worker did not match its signed release checksum")
	}
	stagedMember := site1Member(t, ctx, memberBinary, work, port)
	var pageClient string
	if withPageClient {
		pageClient = filepath.Join(frontend, "sidecar.ur.io", "client", "sidecar-client.js")
	}
	driver := site1Node(t, ctx, work, promoted, filepath.Join(sdkJs, "test", "fake_indexeddb.mjs"), site.URL, stagedMember.Backend, pageClient, keyOrigin)
	hello := map[string]any{"id": "hello", "op": "hello", "network_id": stagedMember.Network}
	bad := driver.call("changed", hello, true)
	if bad.Message.Ok || bad.Message.Code != "unverified" || bad.Starts != 0 || bad.Workers != 0 {
		t.Fatalf("the changed Wasm gate returned ok=%t code=%q, worker instances=%d and Wasm starts=%d", bad.Message.Ok, bad.Message.Code, bad.Workers, bad.Starts)
	}
	first := driver.call("first", hello, false)
	second := driver.call("second", hello, false)
	if !first.Message.Ok || first.Message.Hello.State != "unenrolled" || !second.Message.Ok || second.Message.Hello.State != "relay" || second.Starts != 1 {
		t.Fatalf("the two page Workers did not start with one shared holder: %v, %v", first.Message.Hello, second.Message.Hello)
	}
	storage := driver.request(map[string]any{"storage": stagedMember.Network})
	if !storage.Opaque || !slices.Equal(storage.Databases, []string{"urnetwork-sidecar-v1-" + stagedMember.Network}) {
		t.Fatal("the holder did not keep a non-extractable key under its one network database")
	}
	if reply := driver.call("first", map[string]any{"id": "enroll", "op": "enroll", "code": stagedMember.Code}, false); !reply.Message.Ok {
		t.Fatalf("the signed Worker enrollment returned %s", reply.Message.Code)
	}
	view := driver.awaitAdmission(ctx, "second", "waiting")
	if view.SidecarId == "" || view.Safety == "" {
		t.Fatal("the relay did not receive the holder's scoped identity for the person's approval")
	}
	site1Post(t, ctx, stagedMember.Backend+"/approve", map[string]string{"SidecarID": view.SidecarId, "Safety": view.Safety})
	driver.awaitAdmission(ctx, "first", "admitted")
	record := driver.call("second", map[string]any{"id": "read", "op": "record_view", "log_id": stagedMember.Vault}, false)
	// CoordinationBody.text is the only field the fixture's native signer set.
	note := append(binary.AppendUvarint([]byte{0x0a}, uint64(len(stagedMember.Note))), stagedMember.Note...)
	if !record.Message.Ok || record.Message.Record.LogId != stagedMember.Vault ||
		!slices.ContainsFunc(record.Message.Record.Entries, func(entry site1RecordEntry) bool {
			return entry.EntryId == stagedMember.Entry && entry.Kind == "note" && entry.State == "live" && !entry.BodyInvalid && bytes.Equal(entry.Body, note)
		}) {
		t.Fatalf("the approved page could not read its signed fixture vault note: %s", record.Message.Code)
	}
	t.Log("the approved page opened the exact signed vault note through the second tab")
	out := driver.call("second", map[string]any{"id": "out", "op": "sign_out"}, false)
	if !out.Message.Ok || out.Message.SignOut.SidecarId != view.SidecarId || out.Starts != 1 || out.Workers != 2 {
		t.Fatalf("the second tab's sign-out did not retire the shared page session: %s", out.Message.Code)
	}
	for _, tab := range []string{"first", "second"} {
		reply := driver.call(tab, map[string]any{"id": "signed-out", "op": "record_view", "log_id": stagedMember.Vault}, false)
		if reply.Message.Ok || reply.Message.Code != "signed_out" || len(reply.Message.Record.Entries) != 0 {
			t.Fatalf("the %s tab retained vault access after the shared sign-out: %s", tab, reply.Message.Code)
		}
	}
	for _, raw := range driver.replies {
		if raw.TargetOrigin != pageOrigin || bytes.Contains(raw.raw, []byte(stagedMember.Code)) ||
			bytes.Contains(raw.raw, []byte("by_client_jwt")) || bytes.Contains(raw.raw, []byte("private_key")) ||
			bytes.Contains(raw.raw, []byte("close_capability")) {
			t.Fatal("a page reply used the wrong origin or contained a private enrollment value")
		}
	}
	if withPageClient {
		traffic := driver.request(map[string]bool{"routes": true})
		if !slices.Equal(traffic.AuthRoutes, []site1AuthRoute{
			{Method: http.MethodPost, Path: "/auth/code-login", Status: http.StatusOK},
			{Method: http.MethodPost, Path: "/network/auth-client", Status: http.StatusOK},
		}) {
			t.Fatalf("the key origin did not redeem the code and mint the client once in that order: %+v", traffic.AuthRoutes)
		}
		t.Log("the production page client mounted the exact key-origin frame, redeemed one code there and received both tabs' session results")
	}
	t.Log("the signed Wasm enrolled, read its approved vault, and signed both tabs out through one Worker")
}

func site1Input(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		t.Skipf("requires an explicit %s fixture path", name)
	}
	if !filepath.IsAbs(value) {
		t.Fatalf("%s must be an absolute path", name)
	}
	if _, err := os.Stat(value); err != nil {
		t.Fatal(err)
	}
	return value
}

func site1Private(t *testing.T) {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&(net.FlagLoopback|net.FlagUp) != net.FlagLoopback|net.FlagUp {
		t.Fatalf("SITE-1 requires an isolated network namespace with only its active loopback interface: %v", err)
	}
}

func site1Read(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return contents
}

func site1Write(t *testing.T, path string, contents []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
}

func site1Command(t *testing.T, ctx context.Context, name string, args ...string) []byte {
	t.Helper()
	output, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", filepath.Base(name), err, output)
	}
	return output
}

func site1Stage(t *testing.T, ctx context.Context, frontend, wasm, work, pageOrigin string, port int) string {
	t.Helper()
	source := filepath.Join(frontend, "sidecar.ur.io")
	script := filepath.Join(work, "staging", "stage.mjs")
	for _, path := range []string{"stage.mjs", "v1/index.html", "v1/loader.js", "v1/worker.js"} {
		site1Write(t, filepath.Join(work, "staging", path), site1Read(t, filepath.Join(source, path)))
	}
	allowed := fmt.Appendf(nil, `{"environments":{"fixture":{"origins":[%q]}}}`, pageOrigin)
	site1Write(t, filepath.Join(work, "staging", "allowed-origins.json"), allowed)
	hosts := []map[string]any{}
	for _, service := range []string{"api", "auth", "evs", "gkm", "sockets", "dns", "platform"} {
		hosts = append(hosts, map[string]any{"host": service + ".sidecartest.example", "service": service, "tcp": port})
	}
	hostList := filepath.Join(work, "hosts.json")
	hostJson, err := json.Marshal(map[string]any{"hosts": hosts})
	if err != nil {
		t.Fatal(err)
	}
	site1Write(t, hostList, hostJson)
	assetRoot := filepath.Join(work, "releases", site1Version, "ur-browser")
	site1Command(t, ctx, "node", script, assetRoot, wasm, filepath.Join(runtime.GOROOT(), "lib", "wasm", "wasm_exec.js"), hostList, "fixture")
	return filepath.Join(assetRoot, "v1")
}

type site1Release struct {
	public      string
	key         string
	releases    string
	fingerprint string
	digests     map[string][sha256.Size]byte
}

func site1Sign(t *testing.T, ctx context.Context, work, artifacts string, names []string) *site1Release {
	t.Helper()
	key := filepath.Join(work, "fixture-release-key")
	site1Command(t, ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key)
	identity := strings.Fields(string(site1Command(t, ctx, "ssh-keygen", "-lf", key+".pub")))
	if len(identity) < 2 || identity[0] != "256" || !strings.HasPrefix(identity[1], "SHA256:") {
		t.Fatal("the fixture did not mint an Ed25519 release fingerprint")
	}
	public := filepath.Join(work, "public")
	metadata, err := json.MarshalIndent(struct {
		Version   string   `json:"version"`
		Artifacts []string `json:"artifacts"`
	}{Version: site1Version, Artifacts: names}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	metadata = append(metadata, '\n')
	site1Write(t, filepath.Join(public, "latest.json"), metadata)
	digests := map[string][sha256.Size]byte{"ur-release.json": sha256.Sum256(metadata)}
	var sums bytes.Buffer
	fmt.Fprintf(&sums, "%x  ur-release.json\n", digests["ur-release.json"])
	for _, name := range names {
		digests[name] = sha256.Sum256(site1Read(t, filepath.Join(artifacts, name)))
		fmt.Fprintf(&sums, "%x  %s\n", digests[name], name)
	}
	sumPath := filepath.Join(public, site1Version, "SHA256SUMS")
	site1Write(t, sumPath, sums.Bytes())
	site1Command(t, ctx, "ssh-keygen", "-Y", "sign", "-f", key, "-n", "ur-release", sumPath)
	return &site1Release{public: public, key: key + ".pub", releases: filepath.Join(work, "releases"), fingerprint: identity[1], digests: digests}
}

func site1Get(t *testing.T, ctx context.Context, client *http.Client, endpoint, host string) (http.Header, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = host
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	contents, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("read a published SITE-1 asset: %d, %v", response.StatusCode, err)
	}
	return response.Header, contents
}

type site1MemberView struct{ Backend, Network, Vault, Entry, Note, Code string }

func site1Member(t *testing.T, ctx context.Context, binary, work string, port int) *site1MemberView {
	t.Helper()
	ready := filepath.Join(work, "member-ready.json")
	logPath := filepath.Join(work, "member.log")
	log, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	processCtx, stop := context.WithCancel(ctx)
	command := exec.CommandContext(processCtx, binary, "-test.run=^TestStagedBrowserMemberServices$", "-test.v", "-test.timeout=3m")
	command.Env = append(os.Environ(), "PAGESTACK_MEMBER_READY="+ready, "PAGESTACK_PORT="+strconv.Itoa(port))
	command.Stdout, command.Stderr = log, log
	if err := command.Start(); err != nil {
		log.Close()
		stop()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- command.Wait()
		close(done)
		log.Close()
	}()
	member := &site1MemberView{}
	t.Cleanup(func() {
		defer stop()
		if member.Backend != "" && processCtx.Err() == nil {
			finish, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			site1Post(t, finish, member.Backend+"/finish", nil)
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("the signed member fixture failed: %v\n%s", err, site1Read(t, logPath))
				}
				return
			case <-finish.Done():
				t.Error("the signed member fixture did not finish")
			}
		}
		stop()
		if err := <-done; err != nil && !t.Failed() {
			t.Errorf("close the signed member fixture: %v", err)
		}
	})
	poll := time.NewTicker(25 * time.Millisecond)
	defer poll.Stop()
	for {
		data, err := os.ReadFile(ready)
		if err == nil {
			if err := json.Unmarshal(data, member); err != nil {
				t.Fatal(err)
			}
			endpoint, err := url.Parse(member.Backend)
			if err != nil || endpoint.Scheme != "http" || endpoint.Hostname() != "127.0.0.1" || endpoint.Port() == "" || endpoint.User != nil || endpoint.RequestURI() != "/" ||
				member.Network == "" || member.Vault == "" || member.Code == "" {
				t.Fatal("the fixture did not expose a private member endpoint and scoped onboarding code")
			}
			return member
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("the signed member fixture ended before startup: %v\n%s", err, site1Read(t, logPath))
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-poll.C:
		}
	}
}

func site1Post(t *testing.T, ctx context.Context, endpoint string, payload any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	client := &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("the signed member fixture refused %s: %d", request.URL.Path, response.StatusCode)
	}
}

type site1Admission struct {
	State     string `json:"state"`
	SidecarId string `json:"sidecar_id"`
	Safety    string `json:"safety_number"`
}

type site1RecordEntry struct {
	EntryId     string `json:"entry_id"`
	Kind        string `json:"kind"`
	State       string `json:"state"`
	BodyInvalid bool   `json:"body_invalid"`
	Body        []byte `json:"body_base64"`
}

type site1Reply struct {
	TargetOrigin string `json:"targetOrigin"`
	Message      struct {
		Ok        bool
		Code      string
		Hello     site1Admission
		Admission site1Admission
		SignOut   site1Admission `json:"sign_out"`
		Record    struct {
			LogId   string `json:"log_id"`
			Entries []site1RecordEntry
		}
	}
	Workers    int
	Starts     int
	Opaque     bool
	Databases  []string
	AuthRoutes []site1AuthRoute
	Frame      *struct {
		Src            string
		RequestTarget  string
		ReferrerPolicy string
		Hidden         bool
	}
	raw []byte
}

type site1AuthRoute struct {
	Method string
	Path   string
	Status int
}

type site1Driver struct {
	t          *testing.T
	input      *json.Encoder
	output     *bufio.Reader
	replies    []*site1Reply
	pageClient bool
	keyOrigin  string
}

func site1Node(t *testing.T, ctx context.Context, work, origin, indexedDb, site, member, pageClient, keyOrigin string) *site1Driver {
	t.Helper()
	path := filepath.Join(work, "page-host.mjs")
	site1Write(t, path, site1PageHost)
	command := exec.CommandContext(ctx, "node", path, origin, indexedDb, site, member, pageClient)
	command.Stderr = os.Stderr
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		input.Close()
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		input.Close()
		output.Close()
		t.Fatal(err)
	}
	driver := &site1Driver{
		t: t, input: json.NewEncoder(input), output: bufio.NewReader(output),
		pageClient: pageClient != "", keyOrigin: keyOrigin,
	}
	t.Cleanup(func() {
		_ = driver.input.Encode(map[string]bool{"close": true})
		input.Close()
		if err := command.Wait(); err != nil && !t.Failed() && ctx.Err() == nil {
			t.Errorf("the Node page fixture did not exit cleanly: %v", err)
		}
	})
	return driver
}

func (self *site1Driver) call(tab string, message map[string]any, corrupt bool) *site1Reply {
	self.t.Helper()
	reply := self.request(map[string]any{"tab": tab, "message": message, "corrupt": corrupt})
	if self.pageClient && (reply.Frame == nil || reply.Frame.Src != self.keyOrigin+"/v1/" ||
		reply.Frame.RequestTarget != self.keyOrigin || reply.Frame.ReferrerPolicy != "no-referrer" || !reply.Frame.Hidden) {
		self.t.Fatal("the production page client did not mount and address the exact hidden key-origin frame")
	}
	self.replies = append(self.replies, reply)
	return reply
}

func (self *site1Driver) request(input any) *site1Reply {
	self.t.Helper()
	if err := self.input.Encode(input); err != nil {
		self.t.Fatal(err)
	}
	raw, err := self.output.ReadBytes('\n')
	if err != nil {
		self.t.Fatalf("receive the staged page reply: %v", err)
	}
	reply := &site1Reply{raw: raw}
	if err := json.Unmarshal(raw, reply); err != nil {
		self.t.Fatalf("decode the staged page reply: %v", err)
	}
	return reply
}

func (self *site1Driver) awaitAdmission(ctx context.Context, tab, state string) site1Admission {
	self.t.Helper()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		reply := self.call(tab, map[string]any{"id": "state", "op": "admission_status"}, false)
		view := reply.Message.Admission
		if reply.Message.Ok && view.State == state && (state != "waiting" || view.SidecarId != "" && view.Safety != "") {
			return view
		}
		select {
		case <-ctx.Done():
			self.t.Fatalf("the %s tab stayed %q (%s) while waiting for %q", tab, view.State, reply.Message.Code, state)
		case <-poll.C:
		}
	}
}

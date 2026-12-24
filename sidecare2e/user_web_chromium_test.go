//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// The folder of ur.io's /authorize page, its browser driver and Playwright (testdata/web1-browser/stage.sh).
const userWebChromiumStageEnv = "UR_WEB1_CHROMIUM_STAGE"

// Cleo at a real browser: signed out, she opens the app's name, is sent to ur.io's own sign-in page, signs in there with
// her password in the page's dialog, and comes back to the app, its page, its cookie and its WebSocket.
func TestE2eUserWeb1Chromium(t *testing.T) {
	chromium := requireUserWebChromium(t)
	runUserWebWorld(t, newUserVariantRun(t, "WEB-1", userVariantHosted), defaultUserWeb1Settings(), func(ctx context.Context, t testing.TB, world *userWeb1World) {
		app := newUserWeb1App(t, "Dana's laptop", world.privacy.Canary("app-page"), world.run.Seed, world.settings.DownloadByteCount)
		site := world.publish(ctx, t, world.Laptop, userWeb1AppHost, app.target(), sidecar.TlsPublishAudienceMembers)
		if world.run.Chaos {
			// her browser comes by an edge that has just restarted
			if err := world.World.Restart(WorldBlockTlsedge); err != nil {
				t.Fatal(err)
			}
			world.run.AddFaults(1)
		}
		chromium.visitMember(ctx, t, world, site, app)
		if pages, talks := app.servedAt("/"), app.servedAt(userWeb1TalkPath); pages != 1 || talks != 1 {
			t.Errorf("the app served Cleo's browser its page %d times and its WebSocket %d times, not once each", pages, talks)
		}
		world.closing.showedPage("Cleo's browser", app, app.page)
		app.checkCookies(t)
		world.unpublish(ctx, t, site)
		world.namesNobody(ctx, t, site)
	})
}

// What the browser runs from.
type userWebChromium struct {
	dist     string
	node     string
	chromium string
	entry    string
	driver   string
}

// A machine that cannot build the page reports the case as not run.
func requireUserWebChromium(t testing.TB) *userWebChromium {
	t.Helper()
	stage := os.Getenv(userWebChromiumStageEnv)
	if stage == "" {
		t.Skipf("not run: requires ur.io's sign-in page, built by container/make-inputs.py, via %s", userWebChromiumStageEnv)
	}
	assets := &userWebChromium{
		dist:     filepath.Join(stage, "dist"),
		node:     os.Getenv("UR_WEB1_CHROMIUM_NODE"),
		chromium: os.Getenv("UR_WEB1_CHROMIUM_EXECUTABLE"),
		entry:    filepath.Join(stage, "node_modules/playwright/index.mjs"),
		driver:   filepath.Join(stage, "browser-member.mjs"),
	}
	for _, path := range []string{assets.node, assets.chromium, assets.entry, assets.driver, filepath.Join(assets.dist, "authorize.html")} {
		if info, err := os.Stat(path); err != nil || !filepath.IsAbs(path) || !info.Mode().IsRegular() {
			t.Fatalf("the WEB-1 browser has no file at %q: %v", path, err)
		}
	}
	return assets
}

// ur.io as the issuer's front serves it to a browser: the sign-in page and its scripts, and the issuer behind them.
// Answers its address and the root it is trusted by.
func (self *userWebChromium) serveIssuer(t testing.TB, world *userWeb1World) (string, string) {
	t.Helper()
	proxy := &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) { request.SetURL(world.issuer) },
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs: world.issuerRoots, ServerName: world.issuer.Hostname(), MinVersion: tls.VersionTLS12,
		}},
	}
	pages := http.NewServeMux()
	pages.Handle("GET /_astro/", http.FileServer(http.Dir(self.dist)))
	pages.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		http.ServeFile(w, r, filepath.Join(self.dist, "authorize.html"))
	})
	pages.Handle("/", proxy)
	certificate, rootPath := newS5PlatformCertificate(t, t.TempDir(), map[string]bool{world.issuer.Hostname(): true})
	front := httptest.NewUnstartedServer(pages)
	front.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	front.StartTLS()
	t.Cleanup(front.Close)
	return front.Listener.Addr().String(), rootPath
}

// Opens site as Cleo. Chromium trusts the issuer's root and the certificate authority's through its own store and reaches
// the issuer and the site alone; both ends of the journey are checked where they happen, by the browser's own record.
func (self *userWebChromium) visitMember(ctx context.Context, t testing.TB, world *userWeb1World, site *userWeb1Site, app *userWeb1App) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, world.settings.TerminalTimeout)
	defer cancel()
	front, issuerRootPath := self.serveIssuer(t, world)
	published, err := url.Parse(site.origin)
	if err != nil {
		t.Fatal(err)
	}
	issuerTarget := world.issuer.Host
	if world.issuer.Port() == "" {
		issuerTarget = net.JoinHostPort(world.issuer.Hostname(), "443")
	}
	publishedTarget := net.JoinHostPort(published.Hostname(), strconv.Itoa(site.port))

	profile := t.TempDir()
	dataFolder := filepath.Join(profile, "data")
	database := filepath.Join(dataFolder, "pki", "nssdb")
	if err := os.MkdirAll(database, 0o700); err != nil {
		t.Fatal(err)
	}
	siteRootPath := filepath.Join(profile, "authority.pem")
	if err := os.WriteFile(siteRootPath, self.siteRoot(ctx, t, world, site), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, words := range [][]string{
		{"-N", "--empty-password"},
		{"-A", "-a", "-t", "C,,", "-n", "issuer", "-i", issuerRootPath},
		{"-A", "-a", "-t", "C,,", "-n", "certificate authority", "-i", siteRootPath},
	} {
		if output, err := exec.CommandContext(ctx, "certutil", append([]string{"-d", "sql:" + database}, words...)...).CombinedOutput(); err != nil {
			t.Fatalf("give Cleo's browser its roots: %v\n%s", err, output)
		}
	}

	cleo := world.browser(t, "Cleo's browser")
	tunnel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var upstream net.Conn
		var err error
		switch {
		case r.Method != http.MethodConnect:
			http.Error(w, "expected a tunnel", http.StatusForbidden)
			return
		case r.Host == publishedTarget:
			upstream, err = cleo.dial(r.Context(), site.port)
		case r.Host == issuerTarget:
			upstream, err = (&net.Dialer{}).DialContext(r.Context(), "tcp4", front)
		default:
			http.Error(w, "neither the site nor its issuer", http.StatusForbidden)
			return
		}
		if err != nil {
			http.Error(w, "the destination is unavailable", http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		client, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer client.Close()
		if deadline, ok := ctx.Deadline(); ok {
			client.SetDeadline(deadline)
			upstream.SetDeadline(deadline)
		}
		if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || buffered.Flush() != nil {
			return
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			io.Copy(upstream, buffered)
			upstream.Close()
		}()
		io.Copy(client, upstream)
		client.Close()
		<-done
	}))
	defer tunnel.Close()

	pageHash := sha256.Sum256(app.page)
	const words = "a word from Chromium"
	input, err := json.Marshal(map[string]any{
		"issuer":        world.issuer.String(),
		"published":     site.origin,
		"proxy":         tunnel.URL,
		"email":         world.memberEmail,
		"password":      "password", // model.Testing_CreateNetwork's verified account
		"pagePath":      "/",
		"pageBytes":     len(app.page),
		"pageHash":      hex.EncodeToString(pageHash[:]),
		"websocketPath": userWeb1TalkPath,
		"words":         words,
		"answer":        app.name + " heard " + words,
	})
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, self.node, self.driver, self.entry, self.chromium)
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	command.WaitDelay = 3 * time.Second
	command.Env = append(os.Environ(),
		"XDG_DATA_HOME="+dataFolder,
		"XDG_CACHE_HOME="+filepath.Join(profile, "cache"),
		"XDG_CONFIG_HOME="+filepath.Join(profile, "config"),
		"TMPDIR="+profile,
	)
	command.Stdin = bytes.NewReader(input)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("Cleo's browser: %v\n%s\n%s", err, output, world.Laptop.recentLogs())
	}
	if !bytes.Contains(output, []byte(fmt.Sprintf("%d-byte page, and WebSocket.", len(app.page)))) {
		t.Fatalf("Cleo's browser did not say that it finished: %s", output)
	}
	t.Log(string(bytes.TrimSpace(output)))
}

// How many requests for path reached the app.
func (self *userWeb1App) servedAt(path string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := 0
	for _, request := range self.requests {
		if request.path == path {
			count++
		}
	}
	return count
}

// The root of the certificate that site shows, once it is the one Dana's laptop ordered.
func (self *userWebChromium) siteRoot(ctx context.Context, t testing.TB, world *userWeb1World, site *userWeb1Site) []byte {
	t.Helper()
	leaf := world.checkCertificate(ctx, t, site)
	conn, _, err := world.browser(t, "a first look").handshake(ctx, site.serverName, site.port, &tls.Config{})
	if err != nil {
		t.Fatalf("read the site's certificate: %v", err)
	}
	defer conn.Close()
	chains := conn.ConnectionState().VerifiedChains
	if len(chains) == 0 || len(chains[0]) < 2 || !chains[0][0].Equal(leaf) {
		t.Fatal("the site shows no certificate of the laptop's under the authority's root")
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: chains[0][len(chains[0])-1].Raw})
}

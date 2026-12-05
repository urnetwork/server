//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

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
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

const userWebChromiumIssuer = "https://auth.web-fixture.example"

type userWebChromium struct {
	dist       string
	node       string
	chromium   string
	playwright string
	driver     string
	trustRoots string
}

func requireUserWebChromium(t testing.TB) *userWebChromium {
	t.Helper()
	stage := os.Getenv("UR_WEB1_CHROMIUM_STAGE")
	if stage == "" {
		t.Skip("set UR_WEB1_CHROMIUM_STAGE to the offline WEB1 browser stage")
	}
	assets := &userWebChromium{
		dist:       filepath.Join(stage, "browser/astro/dist"),
		node:       os.Getenv("UR_WEB1_CHROMIUM_NODE"),
		chromium:   os.Getenv("UR_WEB1_CHROMIUM_EXECUTABLE"),
		playwright: filepath.Join(stage, "browser/astro/node_modules/playwright/index.mjs"),
		driver:     filepath.Join(stage, "browser-member.mjs"),
		trustRoots: filepath.Join(stage, "trust-chromium-roots"),
	}
	for _, path := range []string{assets.node, assets.chromium, assets.playwright, assets.driver, assets.trustRoots, filepath.Join(assets.dist, "authorize.html")} {
		if !filepath.IsAbs(path) {
			t.Fatal("the WEB1 browser inputs require absolute paths")
		}
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("missing WEB1 browser input %s: %v", path, err)
		}
	}
	return assets
}

func (self *userWebChromium) authorizationPage() http.Handler {
	files := http.FileServer(http.Dir(self.dist))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/authorize" {
			w.Header().Set("X-Frame-Options", "DENY")
			http.ServeFile(w, r, filepath.Join(self.dist, "authorize.html"))
			return
		}
		files.ServeHTTP(w, r)
	})
}

func (self *userWebChromium) visitMember(t testing.TB, parent context.Context, world *World, settings *WorldTlsSettings,
	transport *http.Transport, issuerCaPath, published string, issuer *url.URL, email, guidePath string, guide []byte,
	websocketPath, announcement string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 60*time.Second)
	defer cancel()
	publishedOrigin, err := url.Parse(published)
	if err != nil {
		t.Fatal("invalid published origin")
	}
	publishedTarget := net.JoinHostPort(publishedOrigin.Hostname(), "443")
	issuerTarget := net.JoinHostPort(issuer.Hostname(), "443")

	// Obtain Pebble's root from a verified handshake through the same edge.
	// The existing transport also verifies the served leaf against the native
	// publisher's signed request before exposing the chain here.
	probe, err := transport.DialTLSContext(ctx, "tcp", publishedTarget)
	if err != nil {
		t.Fatalf("read the private publisher's verified certificate chain: %v", err)
	}
	chains := probe.(*tls.Conn).ConnectionState().VerifiedChains
	probe.Close()
	if len(chains) == 0 || len(chains[0]) < 2 {
		t.Fatal("the private publisher had no verified CA chain")
	}
	root := chains[0][len(chains[0])-1]
	profile := t.TempDir()
	dataDir := filepath.Join(profile, "data")
	database := filepath.Join(dataDir, "pki", "nssdb")
	if err := os.MkdirAll(database, 0o700); err != nil {
		t.Fatal(err)
	}
	pebbleCaPath := filepath.Join(profile, "pebble.pem")
	if err := os.WriteFile(pebbleCaPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	trust := exec.CommandContext(ctx, self.trustRoots, "sql:"+database, issuerCaPath, pebbleCaPath)
	if output, err := trust.CombinedOutput(); err != nil {
		t.Fatalf("prepare isolated Chromium certificate trust: %v\n%s", err, output)
	}

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "expected a local TLS tunnel", http.StatusForbidden)
			return
		}
		var upstream net.Conn
		var err error
		switch r.Host {
		case publishedTarget:
			upstream, err = world.DialLb(r.Context(), settings.VisitorAddress, netip.AddrPortFrom(world.settings.LbAddress, worldTlsPort))
		case issuerTarget:
			upstream, err = (&net.Dialer{}).DialContext(r.Context(), "tcp4", "127.0.0.1:443")
		default:
			http.Error(w, "not a WEB1 destination", http.StatusForbidden)
			return
		}
		if err != nil {
			http.Error(w, "private destination unavailable", http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		client, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer client.Close()
		deadline, _ := ctx.Deadline()
		client.SetDeadline(deadline)
		upstream.SetDeadline(deadline)
		if _, err := rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || rw.Flush() != nil {
			return
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			io.Copy(upstream, rw)
			upstream.Close()
		}()
		io.Copy(client, upstream)
		client.Close()
		<-done
	}))
	defer proxy.Close()
	guideHash := sha256.Sum256(guide)
	input, err := json.Marshal(map[string]any{
		"issuer":        issuer.String(),
		"published":     published,
		"proxy":         proxy.URL,
		"email":         email,
		"password":      "password", // model.Testing_CreateNetwork's verified account
		"guidePath":     guidePath,
		"guideBytes":    len(guide),
		"guideHash":     hex.EncodeToString(guideHash[:]),
		"websocketPath": websocketPath,
		"announcement":  announcement,
	})
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, self.node, self.driver, self.playwright, self.chromium)
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	command.WaitDelay = 3 * time.Second
	command.Env = append(os.Environ(),
		"XDG_DATA_HOME="+dataDir,
		"XDG_CACHE_HOME="+filepath.Join(profile, "cache"),
		"XDG_CONFIG_HOME="+filepath.Join(profile, "config"),
		"TMPDIR="+profile,
	)
	command.Stdin = bytes.NewReader(input)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("the authorized Chromium journey failed: %v\n%s", err, output)
	}
	if !bytes.Contains(output, []byte(fmt.Sprintf("%d-byte file, and WebSocket.", len(guide)))) {
		t.Fatal("Chromium did not report the protected journey")
	}
	t.Log(string(bytes.TrimSpace(output)))
}

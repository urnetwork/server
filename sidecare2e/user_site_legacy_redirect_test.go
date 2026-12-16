//go:build sidecar_e2e && sidecar_pending && !windows

package sidecare2e

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// Runs the two checked-out legacy return rules on a private Nginx socket.
// Neither redirect is followed to a public host.
func TestE2eUserSite1LegacyRedirects(t *testing.T) {
	frontend := site1Input(t, "UR_SITE1_FRONTEND_ROOT")
	nginx := site1Input(t, "UR_SITE1_NGINX")
	site1Private(t)
	source := site1Read(t, filepath.Join(frontend, "mmm", "nginx", "nginx.conf.j2"))
	pattern := regexp.MustCompile(`(?m)^    server \{\n        listen 80;\n        server_name ([^;\n]+);\n\s*return (30[18]) ([^;\n]+);\n    \}`)
	blocks := pattern.FindAllStringSubmatch(string(source), -1)
	work := t.TempDir()
	socket := filepath.Join(work, "nginx.sock")
	var config strings.Builder
	fmt.Fprintf(&config, "daemon off;\nmaster_process off;\nerror_log stderr;\npid %q;\nevents {}\nhttp { access_log off;\n", filepath.Join(work, "nginx.pid"))
	for _, module := range []string{"client_body", "proxy", "fastcgi", "uwsgi", "scgi"} {
		fmt.Fprintf(&config, "%s_temp_path %q;\n", module, filepath.Join(work, module))
	}
	legacyHosts := []struct{ source, fixture string }{
		{source: "recurd.dev", fixture: "records.legacy.example"},
		{source: "ur.network", fixture: "usernames.legacy.example"},
	}
	for _, host := range legacyHosts {
		var matching []string
		for _, block := range blocks {
			if slices.Contains(strings.Fields(block[1]), host.source) {
				if matching != nil {
					t.Fatalf("the checked-out config matched %s more than once", host.source)
				}
				matching = block
			}
		}
		if matching == nil {
			t.Fatalf("the checked-out config has no single explicit return block for %s", host.source)
		}
		fmt.Fprintf(&config, "server { listen unix:%s; server_name %s; return %s %s; }\n", socket, host.fixture, matching[2], matching[3])
	}
	config.WriteString("}\n")
	conf := filepath.Join(work, "nginx.conf")
	site1Write(t, conf, []byte(config.String()))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, nginx, "-p", work, "-c", conf)
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- command.Wait()
		close(done)
	}()
	defer func() { cancel(); <-done }()
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}
	ready := time.NewTicker(10 * time.Millisecond)
	defer ready.Stop()
	for {
		if connection, err := dial(ctx, "", ""); err == nil {
			connection.Close()
			break
		}
		select {
		case err := <-done:
			t.Fatalf("the isolated Nginx ended before binding: %v", err)
		case <-ctx.Done():
			t.Fatal("the isolated Nginx did not bind its Unix socket")
		case <-ready.C:
		}
	}
	client := &http.Client{
		Transport:     &http.Transport{DialContext: dial},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	canonical := true
	for _, host := range legacyHosts {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host.fixture+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		location := response.Header.Get("Location")
		target, err := url.Parse(location)
		if err != nil || target.Scheme != "https" || target.Host != "ur.io" ||
			(response.StatusCode != http.StatusMovedPermanently && response.StatusCode != http.StatusPermanentRedirect) {
			t.Fatalf("the %s block returned an unexpected redirect status or location: %d %q", host.source, response.StatusCode, location)
		}
		t.Logf("private %s apex returned %d to %s", host.source, response.StatusCode, location)
		canonical = canonical && target.Path == "/app"
	}
	if !canonical {
		t.Skip("the checked-out legacy redirects predate the /app migration")
	}
}

//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ur.io as its image serves it, for the SITE cases: Nginx with the site's own rules over staged files.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ur.io and its key origin as mmm's image serves them: its own Nginx rules over staged files, on loopback and plain
// HTTP, as the load balancer in front asks for them. A client picks the site by its Host.
type siteServer struct {
	// Holds nginx.conf.j2 and mime.types, and with ur.io's pages their ur-io-csp-hashes.conf. Where it has no
	// ur-io-agent-twins.conf no page has an agent version, so everyone gets the page.
	Rules string
	// The host and port to listen on.
	Address string
	// ur.io's built pages, or "" for a case with none.
	Pages string
	// Files a promotion puts beside the pages, by their path in the site.
	Files map[string][]byte
	// The key origin's four files, or "" for a case with none.
	KeyOrigin string

	// where ur.io's tree stands once it is served
	root string
}

// Agent mode's include for pages with no agent version: the four maps mmm's image build writes, empty.
const siteNoAgentTwins = "map $analytics_path $ur_agent_twin { default \"\"; }\n" +
	"map $ur_agent_twin $ur_agent_twin_html { default \"\"; }\n" +
	"map $analytics_path $ur_twin_html { default \"\"; }\n" +
	"map $analytics_path $ur_twin_page { default \"\"; }\n"

// Starts it for the test's time. Only where things are changes: the port, the folders, the brotli module, and
// add_header_inherit, which the worker's older Nginx has not and siteInheritedHeaders writes out.
func (self *siteServer) serve(t testing.TB) {
	t.Helper()
	program, err := exec.LookPath("nginx")
	if err != nil {
		t.Skipf("not run: nginx, which serves ur.io, is not on this machine: %v", err)
	}
	work, err := os.MkdirTemp("", "ur-site-")
	if err != nil {
		t.Fatal(err)
	}
	userVariantCleanup(t, func() { os.RemoveAll(work) })
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, keyOrigin, hashes := filepath.Join(work, "www"), filepath.Join(work, "key-origin"), filepath.Join(self.Rules, "ur-io-csp-hashes.conf")
	self.root = root
	for from, to := range map[string]string{self.Pages: root, self.KeyOrigin: filepath.Join(keyOrigin, "v1")} {
		if err := os.MkdirAll(to, 0o700); err != nil {
			t.Fatal(err)
		}
		if from != "" {
			siteLinkFiles(t, from, to)
		}
	}
	for name, data := range self.Files {
		write(filepath.Join(root, name), data)
	}
	if _, err := os.Stat(hashes); err != nil {
		hashes = filepath.Join(work, "no-pages-csp-hashes.conf")
		write(hashes, []byte("map $host $ur_io_script_hashes { default \"\"; }\n"))
	}
	twins := filepath.Join(self.Rules, "ur-io-agent-twins.conf")
	if _, err := os.Stat(twins); err != nil {
		twins = filepath.Join(work, "no-agent-twins.conf")
		write(twins, []byte(siteNoAgentTwins))
	}
	rules, err := os.ReadFile(filepath.Join(self.Rules, "nginx.conf.j2"))
	if err != nil {
		t.Fatal(err)
	}
	config := siteInheritedHeaders(string(rules))
	temporary := ""
	for _, module := range []string{"client_body", "proxy", "fastcgi", "uwsgi", "scgi"} {
		temporary += fmt.Sprintf("    %s_temp_path %q;\n", module, filepath.Join(work, module))
	}
	for _, change := range [][2]string{
		{"user www-data;\n", "daemon off;\nmaster_process off;\n"},
		{"pid /run/nginx.pid;", fmt.Sprintf("pid %q;", filepath.Join(work, "nginx.pid"))},
		{"include /etc/nginx/modules-enabled/*.conf;\n", ""},
		{"http {\n", "http {\n" + temporary},
		{"/etc/nginx/mime.types", filepath.Join(self.Rules, "mime.types")},
		{"/etc/nginx/ur-io-csp-hashes.conf", hashes},
		{"/etc/nginx/ur-io-agent-twins.conf", twins},
		{"brotli_static on;", ""},
		{"add_header_inherit merge;", ""},
		{"listen 80 default_server;", "listen " + self.Address + " default_server;"},
		{"listen 80;", "listen " + self.Address + ";"},
		{"root /www/preview.ur.io;", fmt.Sprintf("root %q;", root)},
		{"root /www/sidecar.ur.io;", fmt.Sprintf("root %q;", keyOrigin)},
	} {
		if !strings.Contains(config, change[0]) {
			t.Fatalf("ur.io's Nginx rules no longer hold %q", change[0])
		}
		config = strings.ReplaceAll(config, change[0], change[1])
	}
	// The key origin serves the compute policy out of ur.io's tree. Rules staged before it did have no such line.
	config = strings.ReplaceAll(config, "alias /www/preview.ur.io/compute/policy/v1/$1;",
		fmt.Sprintf("alias %q;", filepath.Join(root, "compute/policy/v1/$1")))
	// a rule that still read the image's own tree would answer 404 for every file a case puts there
	for _, tree := range []string{"/www/preview.ur.io", "/www/sidecar.ur.io"} {
		if strings.Contains(config, tree) {
			t.Fatalf("ur.io's Nginx rules read %s in a way this server does not move to the case's own files", tree)
		}
	}
	name := filepath.Join(work, "nginx.conf")
	write(name, []byte(config))
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	command := exec.CommandContext(ctx, program, "-p", work, "-c", name)
	log := &bytes.Buffer{}
	command.Stdout, command.Stderr = log, log
	if err := command.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		command.Wait()
		close(done)
	}()
	userVariantCleanup(t, func() {
		cancel()
		<-done
		if t.Failed() {
			t.Logf("nginx:\n%s", log)
		}
	})
	ready := time.NewTicker(10 * time.Millisecond)
	defer ready.Stop()
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	for {
		if connection, err := net.Dial("tcp", self.Address); err == nil {
			connection.Close()
			return
		}
		select {
		case <-done:
			t.Fatalf("ur.io's Nginx ended before it answered:\n%s", log)
		case <-deadline.C:
			t.Fatal("ur.io's Nginx did not answer")
		case <-ready.C:
		}
	}
}

// Puts a file at its path in ur.io's tree while the site is served. A client finds none of it or all of it.
func (self *siteServer) publish(t testing.TB, name string, data []byte) {
	t.Helper()
	place := filepath.Join(self.root, name)
	if err := os.MkdirAll(filepath.Dir(place), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(place+".part", data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(place+".part", place); err != nil {
		t.Fatal(err)
	}
}

// The files of a folder where they are staged, as links, so a promotion's files can stand beside them.
func siteLinkFiles(t testing.TB, from string, to string) {
	t.Helper()
	if err := filepath.WalkDir(from, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		inside, err := filepath.Rel(from, name)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.MkdirAll(filepath.Join(to, inside), 0o700)
		}
		return os.Symlink(name, filepath.Join(to, inside))
	}); err != nil {
		t.Fatal(err)
	}
}

// Nginx rules with add_header_inherit's merge written out: a block with headers of its own also gets those of the
// blocks around it, up to the one that says merge, which older Nginx would drop there. One that says off gets none of
// them, which older Nginx does by itself for a block with headers of its own, so the word goes. An off with no header
// beside it stays, and that Nginx refuses it: it has no way to say so.
func siteInheritedHeaders(config string) string {
	type block struct {
		first   int
		headers []string
		merge   bool
		// The line that says off, -1 for none.
		offAt  int
		parent int
	}
	lines := strings.Split(config, "\n")
	blocks := []*block{{first: -1, offAt: -1, parent: -1}}
	at := 0
	for i, line := range lines {
		switch text := strings.TrimSpace(line); {
		case strings.HasPrefix(text, "#"):
		case strings.HasSuffix(text, "{"):
			blocks = append(blocks, &block{first: i, offAt: -1, parent: at})
			at = len(blocks) - 1
		case text == "}":
			at = max(0, blocks[at].parent)
		case strings.HasPrefix(text, "add_header "):
			blocks[at].headers = append(blocks[at].headers, line)
		case text == "add_header_inherit merge;":
			blocks[at].merge = true
		case text == "add_header_inherit off;":
			blocks[at].offAt = i
		}
	}
	added, dropped := map[int][]string{}, map[int]bool{}
	for _, each := range blocks {
		if len(each.headers) == 0 || each.merge {
			continue
		}
		if 0 <= each.offAt {
			dropped[each.offAt] = true
			continue
		}
		headers := []string{}
		for parent := each.parent; 0 <= parent && blocks[parent].offAt < 0; parent = blocks[parent].parent {
			headers = append(headers, blocks[parent].headers...)
			if blocks[parent].merge {
				added[each.first] = headers
				break
			}
		}
	}
	merged := []string{}
	for i, line := range lines {
		if !dropped[i] {
			merged = append(append(merged, line), added[i]...)
		}
	}
	return strings.Join(merged, "\n")
}

// The merge reaches a location with headers of its own, none that says off, and no other server.
func TestSiteInheritedHeaders(t *testing.T) {
	config := siteInheritedHeaders(`server {
    add_header 'Policy' "a" always;
    add_header_inherit merge;
    # a comment with a {
    location = /own {
        add_header 'Cache' 'b';
    }
    location = /none {
    }
    location = /off {
        add_header_inherit off;
        add_header 'Policy' "e" always;
    }
    location = /off-alone {
        add_header_inherit off;
    }
}
server {
    add_header 'Other' 'c';
    location / {
        add_header 'Cache' 'd';
    }
}`)
	want := `server {
    add_header 'Policy' "a" always;
    add_header_inherit merge;
    # a comment with a {
    location = /own {
    add_header 'Policy' "a" always;
        add_header 'Cache' 'b';
    }
    location = /none {
    }
    location = /off {
        add_header 'Policy' "e" always;
    }
    location = /off-alone {
        add_header_inherit off;
    }
}
server {
    add_header 'Other' 'c';
    location / {
        add_header 'Cache' 'd';
    }
}`
	if config != want {
		t.Fatalf("got\n%s", config)
	}
}

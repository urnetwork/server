//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-4 (INTEGRATION.md): the addresses of ur.io and its web app under the site's own rules, and the release files
// that installers and updates read there.

package sidecare2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The web app's one address, where the user root's apex goes.
	attach4App = "https://ur.io/app"
	// Where the release's files were before they moved beside the web app.
	attach4OldFolder = "recurd"
	// The one file of a release that ur.io serves, under the web app's folder: the newest release's statement, which the
	// signed-out page reads. Every other file of a release is at GitHub alone (owner decision 1149).
	attach4Statement = "ur/latest.json"
)

// A site's rules and its built files, as one of the maintainer's local configurations.
type attach4Site struct {
	name    string
	address string
	// what the build serves, by path under the site's root
	files map[string][]byte
}

// The maintainer's build of ur.io's release files from the checkout, the release's statement copied into folder/ur: folder
// is app in the shipped configuration and the old one in the fixture that forgot the move.
func newAttach4Site(t *testing.T, frontend, name, address, folder string, script []byte, release *computetest.FakeRelease) *attach4Site {
	t.Helper()
	published := filepath.Join(frontend, "ur.io", "astro", "public", "app")
	key, err := release.Pair.InstallKeyLine()
	if err != nil {
		t.Fatal(err)
	}
	self := &attach4Site{name: name, address: address, files: map[string][]byte{
		"app/install.sh":      script,
		"app/uninstall.sh":    site1Read(t, filepath.Join(published, "uninstall.sh")),
		"app/uninstall.ps1":   site1Read(t, filepath.Join(published, "uninstall.ps1")),
		"app/hosts/v1.json":   site1Read(t, filepath.Join(published, "hosts", "v1.json")),
		"app/release-key.pub": []byte(key + " ur-install\n"),
	}}
	self.files[folder+"/"+attach4Statement] = release.Statement
	stage := t.TempDir()
	rules := filepath.Join(frontend, "mmm", "nginx")
	site1Write(t, filepath.Join(stage, "dist", "404.html"), []byte("<!doctype html><title>Not found</title>\n"))
	for _, file := range []string{"nginx.conf.j2", "mime.types"} {
		site1Write(t, filepath.Join(stage, file), site1Read(t, filepath.Join(rules, file)))
	}
	// no page is served here, so no page's inline script needs a hash
	site1Write(t, filepath.Join(stage, "ur-io-csp-hashes.conf"), []byte("map $host $ur_io_script_hashes {\n    default \"\";\n}\n"))
	serveInst20Site(t, stage, address, self.files)
	return self
}

// What the site answers one request, following no redirect.
func (self *attach4Site) request(t *testing.T, method, host, path string) (*http.Response, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, "http://"+self.address+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = host
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s: %s %s%s: %v", self.name, method, host, path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, body
}

// The addresses of ur.io this configuration does not answer with the bytes the maintainer means them to have, sorted:
// each release file is plain text, revalidated, never a page and never sniffed.
func (self *attach4Site) mismatches(t *testing.T, wants map[string][]byte) []string {
	t.Helper()
	wrong := []string{}
	for path, want := range wants {
		response, body := self.request(t, http.MethodGet, "ur.io", path)
		if response.StatusCode == http.StatusOK && bytes.Equal(body, want) {
			contentType := response.Header.Get("Content-Type")
			wantType := "text/plain"
			if strings.HasPrefix(path, "/app/hosts/") {
				wantType = "application/json"
			}
			if !strings.HasPrefix(contentType, wantType) || response.Header.Get("Cache-Control") != "no-cache" ||
				response.Header.Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("%s serves %s as %q with %q", self.name, path, contentType, response.Header)
			}
			continue
		}
		// what a careless curl | sh would be handed is one failed command, never the site's page
		if response.StatusCode != http.StatusNotFound || strings.Contains(string(body), "<") {
			t.Errorf("%s answers the missing %s with %s and %q", self.name, path, response.Status, body)
		}
		wrong = append(wrong, path)
	}
	slices.Sort(wrong)
	return wrong
}

// The user root's apex sends every method and path to the web app's one address, and the www hosts still send each path
// to itself on ur.io.
func (self *attach4Site) checkRedirects(t *testing.T) {
	t.Helper()
	paths := []string{"/", "/?x=1", "/app", "/app/", "/app/ur/latest.json", "/app/install.sh", "/status", "/index.html",
		"/legacy/path?smoke=1", "/a/b/c?x=1&y=2", "/.well-known/assetlinks.json", "/%5Cother.example/", "//other.example/x"}
	methods := []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions}
	for _, method := range methods {
		for _, path := range paths {
			for _, host := range []string{"ur.network", "UR.Network"} {
				response, body := self.request(t, method, host, path)
				if response.StatusCode != http.StatusMovedPermanently || response.Header.Get("Location") != attach4App ||
					bytes.Contains(body, []byte("other.example")) {
					t.Errorf("%s: %s %s%s answers %d to %q, want 301 to %s", self.name, method, host, path,
						response.StatusCode, response.Header.Get("Location"), attach4App)
				}
			}
			for _, host := range []string{"www.ur.network", "www.bringyour.com"} {
				response, _ := self.request(t, method, host, path)
				if want := "https://ur.io" + path; response.StatusCode != http.StatusMovedPermanently || response.Header.Get("Location") != want {
					t.Errorf("%s: %s %s%s answers %d to %q, want 301 to %s", self.name, method, host, path,
						response.StatusCode, response.Header.Get("Location"), want)
				}
			}
		}
	}
}

// The site's own step that copies the newest release into what an image serves, mmm's promoted.py, on the builder's
// computer: it asks that computer's ur for the release, and writes its statement to folder/ur. Answers what the image then
// serves of the release, by path under ur.io's root.
func attach4Copy(t *testing.T, on *computetest.FakeReleaseComputer, frontend, folder string) map[string][]byte {
	t.Helper()
	build := on.Home() + "/build-" + folder
	releaseKitSite(t, on, frontend, 0, "--fetch")
	releaseKitSite(t, on, frontend, 0, "--output", build+"/sidecar.ur.io", "--latest", build+"/ur.io/"+folder+"/"+attach4Statement)
	written, err := on.Files(build + "/ur.io")
	if err != nil {
		t.Fatal(err)
	}
	served := map[string][]byte{}
	for path := range written {
		if data, err := on.ReadFile(path); err == nil {
			served[strings.TrimPrefix(path, build+"/ur.io/")] = data
		}
	}
	return served
}

// A web maintainer runs the site's rules over two local builds, the shipped one and one that left the release's statement at
// its old address. The apex goes to the web app from both. The shipped build answers every address of ur.io that the
// install script and ur update read, and the release itself is read at GitHub alone (owner decision 1149). The other's
// mismatch is found by its one missing address, and by an installer that refuses and installs nothing.
func TestE2eUserAttach4(t *testing.T) {
	run := newUserVariantRun(t, "ATTACH-4", "default")
	frontend := site1Input(t, "UR_SITE1_FRONTEND_ROOT")
	requireLoopbackOnly(t, "ATTACH-4")
	published := filepath.Join(frontend, "ur.io", "astro", "public", "app")
	kit := newReleaseKit(t, 134)
	release := kit.promote(t, kit.release(t, releaseKitFirst, func(args *computetest.FakeReleaseArgs) {
		for _, name := range []string{"uninstall.sh", "uninstall.ps1"} {
			args.Files[name] = site1Read(t, filepath.Join(published, name))
		}
		// what the key origin serves of the release, which the site's build copies beside the statement
		for _, name := range releaseKitPageFiles {
			args.Files[name] = []byte("a stand-in for " + name + "\n")
		}
	}))
	script, err := computetest.FakeInstallScript(site1Read(t, filepath.Join(published, "install.sh")), release.Pair)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(kit.Site.PutScript("install.sh", script), kit.Site.Absent("https://ur.io/"+attach4OldFolder+"/")); err != nil {
		t.Fatal(err)
	}
	current := newAttach4Site(t, frontend, "the shipped configuration", net.JoinHostPort(kit.Address, "8080"), "app", script, release)
	old := newAttach4Site(t, frontend, "the old configuration", net.JoinHostPort(kit.Address, "8081"), attach4OldFolder, script, release)

	// 1. Every method and path of the apex, on both.
	current.checkRedirects(t)
	old.checkRedirects(t)

	// 2. A person installs ur and asks for updates. Each address of ur.io that took is one the shipped build answers,
	// with the same bytes, and one it hasn't is no page.
	on := kit.computer(t, computetest.FakeInstallByScript, nil)
	kit.cutInstall(t, run, on, release)
	if result, err := on.Install(t.Context(), release); err != nil {
		t.Fatalf("install from the current paths: %v\n%+v", err, result)
	}
	if words := releaseKitUr(t, on, 0, "update", "--check"); !strings.Contains(words, releaseKitFirst) {
		t.Fatalf("ur update --check says %q", words)
	}
	wants := map[string][]byte{}
	for _, asked := range kit.Site.Requests() {
		if asked.Host != "ur.io" {
			continue
		}
		if !strings.HasPrefix(asked.Path, "/app/") || asked.RawQuery != "" || asked.Method != http.MethodGet {
			t.Fatalf("installing and updating asked ur.io for %s %s?%s", asked.Method, asked.Path, asked.RawQuery)
		}
		if asked.Status == http.StatusOK {
			wants[asked.Path] = current.files[strings.TrimPrefix(asked.Path, "/")]
			continue
		}
		if strings.HasPrefix(asked.Path, "/app/ur/") {
			t.Errorf("installing or updating asked ur.io, not GitHub, for the release's %s", asked.Path)
		}
		if response, body := current.request(t, http.MethodGet, "ur.io", asked.Path); asked.Status != http.StatusNotFound ||
			response.StatusCode != http.StatusNotFound || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/plain") {
			t.Fatalf("the site answered %d for %s, which ur.io's rules answer with %s and %q", asked.Status, asked.Path, response.Status, body)
		}
	}
	if wants["/app/install.sh"] == nil {
		t.Errorf("the installer did not come from /app/install.sh: ur.io was read for %v", slices.Sorted(maps.Keys(wants)))
	}
	read := kit.Site.FilesRead(0)
	for _, name := range append([]string{computetest.FakeReleaseStatementName, "SHA256SUMS", computetest.FakeReleaseInstallSignatureName}, updReads(releaseKitFirst)[:4]...) {
		if !slices.Contains(read, name) {
			t.Errorf("neither the installer nor ur update read the release's %s at GitHub: they read %v", name, read)
		}
	}
	// beside what a computer reads, what a person, a verifier or the signed-out page opens
	for path, content := range current.files {
		wants["/"+path] = content
	}
	if wrong := current.mismatches(t, wants); len(wrong) != 0 {
		t.Errorf("the shipped configuration does not serve %v", wrong)
	}
	if path, ours := strings.CutPrefix(mcp.McpCatalogInstallUrl, "https://ur.io"); !ours || wants[path] == nil {
		t.Errorf("a tool that needs ur installed sends the person to %s, which the build does not have", mcp.McpCatalogInstallUrl)
	}
	hosts, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	embedded, err := hosts.PublishedJson()
	if err != nil {
		t.Fatal(err)
	}
	if !equalAttach4Json(t, embedded, current.files["app/hosts/v1.json"]) {
		t.Errorf("the published host list is not the one ur embeds:\n%s", current.files["app/hosts/v1.json"])
	}
	if response, body := current.request(t, http.MethodGet, "ur.io", "/app/smtpproof/keys/00/keyset.json"); response.StatusCode != http.StatusNotFound || bytes.Contains(body, []byte("<")) {
		t.Errorf("a key set nobody published reads %s and %q", response.Status, body)
	}
	// the site's own step writes the one file of the release that this build serves, with the release's own bytes
	if copied, want := attach4Copy(t, on, frontend, "app"), map[string][]byte{"app/" + attach4Statement: current.files["app/"+attach4Statement]}; !maps.EqualFunc(copied, want, bytes.Equal) {
		t.Errorf("the site's build serves %v of the release, want %v", slices.Sorted(maps.Keys(copied)), slices.Sorted(maps.Keys(want)))
	}

	// The build that kept the old path has its copy there, and exactly the address that the page reads is missing.
	if copied := attach4Copy(t, on, frontend, attach4OldFolder); len(copied) != 1 || !bytes.Equal(copied[attach4OldFolder+"/"+attach4Statement], release.Statement) {
		t.Errorf("a build for the old path serves %v of the release", slices.Sorted(maps.Keys(copied)))
	}
	if wrong, missing := old.mismatches(t, wants), []string{"/app/" + attach4Statement}; !slices.Equal(wrong, missing) {
		t.Errorf("the old build misses %v, want %v", wrong, missing)
	}

	// An install script built with the old path installs nothing.
	const base = "    releases_base=" + computetest.FakeReleaseBaseUrl + "\n"
	if bytes.Count(script, []byte(base)) != 1 {
		t.Fatalf("install.sh does not read its release from %s in one line", computetest.FakeReleaseBaseUrl)
	}
	stale := bytes.Replace(script, []byte(base), fmt.Appendf(nil, "    releases_base=https://ur.io/%s/ur\n", attach4OldFolder), 1)
	if err := kit.Site.PutScript("install.sh", stale); err != nil {
		t.Fatal(err)
	}
	late := kit.computer(t, computetest.FakeInstallByScript, nil)
	bare := releaseKitInstalled(t, late)
	index := len(kit.Site.Requests())
	result, err := late.Install(t.Context(), release)
	if !errors.Is(err, computetest.ErrFakeReleaseInstall) || result == nil || !strings.Contains(result.Stderr, "nothing was installed") {
		t.Fatalf("an installer with the old path answers %v\n%+v", err, result)
	}
	if after := releaseKitInstalled(t, late); !maps.Equal(bare, after) {
		t.Fatal("an installer with the old path changed the computer")
	}
	for _, asked := range kit.Site.RequestsSince(index) {
		if (asked.Host != "ur.io" || asked.Path != "/app/install.sh") && (!strings.HasPrefix(asked.Path, "/"+attach4OldFolder+"/ur/") || asked.Status != http.StatusNotFound) {
			t.Errorf("an installer with the old path read %s%s: %d", asked.Host, asked.Path, asked.Status)
		}
	}
	run.Complete()
}

// Whether two JSON documents say the same.
func equalAttach4Json(t *testing.T, a, b []byte) bool {
	t.Helper()
	texts := [][]byte{}
	for _, document := range [][]byte{a, b} {
		var value any
		if err := json.Unmarshal(document, &value); err != nil {
			t.Fatal(err)
		}
		text, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		texts = append(texts, text)
	}
	return bytes.Equal(texts[0], texts[1])
}

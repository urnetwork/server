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
	"os"
	"os/exec"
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
)

// A site's rules and its built files, as one of the maintainer's local configurations.
type attach4Site struct {
	name    string
	address string
	// what the build serves, by path under the site's root
	files map[string][]byte
}

// The maintainer's build of ur.io's release files from the checkout, the release promoted into folder/ur: folder is app
// in the shipped configuration and the old one in the fixture that forgot the move.
func newAttach4Site(t *testing.T, frontend, name, address, folder string, script []byte, release *computetest.FakeRelease) *attach4Site {
	t.Helper()
	published := filepath.Join(frontend, "ur.io", "astro", "public", "app")
	self := &attach4Site{name: name, address: address, files: map[string][]byte{
		"app/install.sh":        script,
		"app/uninstall.sh":      site1Read(t, filepath.Join(published, "uninstall.sh")),
		"app/uninstall.ps1":     site1Read(t, filepath.Join(published, "uninstall.ps1")),
		"app/hosts/v1.json":     site1Read(t, filepath.Join(published, "hosts", "v1.json")),
		"app/release-key.pub":   []byte(release.Pair.RsaLine() + " ur-release\n"),
		"app/release-key.mldsa": []byte(release.Pair.MldsaLine() + " ur-release\n"),
	}}
	for path, content := range attach4Tree(release) {
		self.files[folder+"/ur/"+path] = content
	}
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

// The release tree a promotion publishes: latest.json, and the version's sums beside their two signatures.
func attach4Tree(release *computetest.FakeRelease) map[string][]byte {
	return map[string][]byte{
		"latest.json":                         release.Statement,
		release.Version + "/SHA256SUMS":       release.Sums,
		release.Version + "/SHA256SUMS.sig":   release.RsaSignature,
		release.Version + "/SHA256SUMS.mldsa": release.MldsaSignature,
	}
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

// The site's own check of what an image serves, mmm's promoted.py, over a build whose release tree is at folder/ur: nil
// where the served metadata is the promotion's.
func attach4CheckBuild(t *testing.T, frontend, folder string, release *computetest.FakeRelease) (string, error) {
	t.Helper()
	work := t.TempDir()
	promotion, served := filepath.Join(work, "promotion"), filepath.Join(work, "build")
	for path, content := range attach4Tree(release) {
		site1Write(t, filepath.Join(promotion, path), content)
		site1Write(t, filepath.Join(served, folder, "ur", path), content)
	}
	key := filepath.Join(work, "RELEASE-KEY.pub")
	site1Write(t, key, []byte(release.Pair.RsaLine()+" ur-release\n"))
	releases := filepath.Join(work, "releases")
	for _, name := range []string{"index.html", "loader.js", "worker.js", "sidecar.wasm"} {
		site1Write(t, filepath.Join(releases, release.Version, "ur-browser", "v1", name), release.Files[name])
	}
	output := filepath.Join(work, "origin")
	command := exec.CommandContext(t.Context(), "python3", "-I", filepath.Join(frontend, "sidecar.ur.io", "promoted.py"),
		promotion, key, releases, "--output", output, "--served", filepath.Join(served, "app", "ur"))
	command.Dir = work
	answer, err := command.CombinedOutput()
	if _, unstaged := os.Stat(output); (err == nil) != (unstaged == nil) {
		t.Errorf("the check of a build at %s/ur answers %v and leaves the staged files %v", folder, err, unstaged)
	}
	return string(answer), err
}

// A web maintainer runs the site's rules over two local builds, the shipped one and one that left the release tree at
// its old address. The apex goes to the web app from both. The shipped build answers every address the install script,
// ur update and the release's verification read. The other's mismatch is found by the site's own build check, by its
// missing addresses, and by an installer that refuses and installs nothing.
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
		if response, body := current.request(t, http.MethodGet, "ur.io", asked.Path); asked.Status != http.StatusNotFound ||
			response.StatusCode != http.StatusNotFound || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/plain") {
			t.Fatalf("the site answered %d for %s, which ur.io's rules answer with %s and %q", asked.Status, asked.Path, response.Status, body)
		}
	}
	for path := range attach4Tree(release) {
		if wants["/app/ur/"+path] == nil {
			t.Errorf("neither the installer nor ur update read /app/ur/%s: they read %v", path, slices.Sorted(maps.Keys(wants)))
		}
	}
	// beside what a computer reads, what a person or a verifier opens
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
	if answer, err := attach4CheckBuild(t, frontend, "app", release); err != nil {
		t.Errorf("the site's check refuses the shipped build: %v\n%s", err, answer)
	}

	// The build that kept the old path: the site's check refuses it, and exactly the release tree is missing.
	answer, err := attach4CheckBuild(t, frontend, attach4OldFolder, release)
	var ended *exec.ExitError
	if !errors.As(err, &ended) || !strings.Contains(answer, "image's published ur metadata differs from the selected promotion") {
		t.Errorf("the site's check takes a build with its release tree at the old path: %v\n%s", err, answer)
	}
	missing := []string{}
	for path := range attach4Tree(release) {
		missing = append(missing, "/app/ur/"+path)
	}
	slices.Sort(missing)
	if wrong := old.mismatches(t, wants); !slices.Equal(wrong, missing) {
		t.Errorf("the old build misses %v, want %v", wrong, missing)
	}

	// An install script built with the old path installs nothing.
	const base = "    release_base=" + attach4App + "/ur\n"
	if bytes.Count(script, []byte(base)) != 1 {
		t.Fatalf("install.sh does not read its release from %s/ur in one line", attach4App)
	}
	stale := bytes.Replace(script, []byte(base), fmt.Appendf(nil, "    release_base=https://ur.io/%s/ur\n", attach4OldFolder), 1)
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
		if asked.Host == "ur.io" && asked.Path != "/app/install.sh" && (!strings.HasPrefix(asked.Path, "/"+attach4OldFolder+"/ur/") || asked.Status != http.StatusNotFound) {
			t.Errorf("an installer with the old path read %s: %d", asked.Path, asked.Status)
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

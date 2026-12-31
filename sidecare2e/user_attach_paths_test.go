//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-4 (INTEGRATION.md): the addresses of ur.io and its web app under the site's own rules, the scripts, the release key
// and the copy of the newest release's statement there, and where installers and updates read a release.

package sidecare2e

import (
	"bytes"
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
	"github.com/urnetwork/sidecar/sidecartest/computer"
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

// Every file of a release that ur.io's build takes for the key origin's folder, as mmm's promoted.py lists them.
var siteReleaseFiles = []string{"index.html", "loader.js", "worker.js", "sidecar.wasm", "sidecar-store.wasm", "sidecar-proof.wasm",
	"sidecar-tuning.wasm", "sidecar-cloud.wasm", "sidecar-whole.wasm", "cloud-return.html", "cloud-return.js"}

// The computer ur.io's image is built on: its own ur, which reaches GitHub, and mmm's promoted.py, which copies the newest
// signed release into what ur.io and its key origin serve, and nothing that ur does not find signed.
type siteBuilder struct {
	*computetest.FakeReleaseComputer
	release *computetest.FakeRelease
}

// A builder that fetched the kit's newest release. frontend is mmm's checkout, or a copy of its sidecar.ur.io.
func newSiteBuilder(t *testing.T, kit *releaseKit, frontend string) *siteBuilder {
	t.Helper()
	self := &siteBuilder{FakeReleaseComputer: kit.computer(t, computetest.FakeInstallByScript, nil), release: kit.Site.Latest()}
	if result, err := self.Install(t.Context(), self.release); err != nil {
		t.Fatalf("the builder's ur: %v\n%+v", err, result)
	}
	if err := self.WriteFile(self.Home()+"/promoted.py", site1Read(t, filepath.Join(frontend, "sidecar.ur.io", "promoted.py")), 0o644); err != nil {
		t.Fatal(err)
	}
	if exit, words := self.promoted(t, "--fetch"); exit != 0 {
		t.Fatalf("the builder did not fetch the release:\n%s", words)
	}
	// a release changed after its download is not installed
	worker := self.Home() + "/releases/ur-site/release/worker.js"
	if err := self.WriteFile(worker, append(bytes.Clone(self.release.Files["worker.js"]), '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	exit, words := self.promoted(t, "--output", self.Home()+"/changed", "--latest", self.Home()+"/changed-pages/app/ur/latest.json")
	if exit == 0 || !strings.Contains(words, "refused: worker.js does not match its signed sum") || !strings.Contains(words, "cannot copy ur's release: the fetched release does not verify") ||
		self.Exists(self.Home()+"/changed") || self.Exists(self.Home()+"/changed-pages") {
		t.Fatalf("a changed Worker was taken for the released one: exit %d\n%s", exit, words)
	}
	if err := self.WriteFile(worker, self.release.Files["worker.js"], 0o644); err != nil {
		t.Fatal(err)
	}
	return self
}

// Runs promoted.py as the image's build does and answers how it ended.
func (self *siteBuilder) promoted(t *testing.T, arguments ...string) (int, string) {
	t.Helper()
	result, err := self.Run(t.Context(), &computer.Command{Dir: self.Home(), Env: self.UrEnviron(),
		Argv: append([]string{"python3", "-I", self.Home() + "/promoted.py", self.UrPath(), self.Home() + "/releases"}, arguments...)})
	if err != nil {
		t.Fatal(err)
	}
	return result.Exit, result.Stdout + result.Stderr
}

// Stages the fetched release for an image whose pages keep the statement's copy in folder/ur, and answers the key
// origin's folder and that copy.
func (self *siteBuilder) stage(t *testing.T, folder string) (string, []byte) {
	t.Helper()
	origin, latest := self.Home()+"/origin-"+folder, self.Home()+"/pages-"+folder+"/"+folder+"/ur/latest.json"
	if exit, words := self.promoted(t, "--output", origin, "--latest", latest); exit != 0 {
		t.Fatalf("the builder did not stage the release:\n%s", words)
	}
	for _, name := range siteReleaseFiles {
		if data, err := self.ReadFile(origin + "/v1/" + name); err != nil || !bytes.Equal(data, self.release.Files[name]) {
			t.Errorf("the key origin's %s is not the release's: %v", name, err)
		}
	}
	statement, err := self.ReadFile(latest)
	if err != nil || !bytes.Equal(statement, self.release.Statement) {
		t.Fatalf("the served latest.json is not the release's statement: %v\n%s", err, statement)
	}
	// which is all that the pages serve of a release: every other file of it is at GitHub alone (owner decision 1149)
	pages, err := self.Files(self.Home() + "/pages-" + folder)
	if err != nil {
		t.Fatal(err)
	}
	for name, held := range pages {
		if name != latest && !strings.HasPrefix(held, "d") {
			t.Errorf("the site's build puts %s beside the release's statement: %s", name, held)
		}
	}
	return self.Host(origin + "/v1"), statement
}

// The maintainer's build of ur.io's files from the checkout, with the copy of the release's statement in folder/ur: folder
// is app in the shipped configuration and the old one in the fixture that forgot the move.
func newAttach4Site(t *testing.T, frontend, name, address, folder string, script []byte, builder *siteBuilder) *attach4Site {
	t.Helper()
	published := filepath.Join(frontend, "ur.io", "astro", "public", "app")
	_, statement := builder.stage(t, folder)
	self := &attach4Site{name: name, address: address, files: map[string][]byte{
		"app/install.sh":           script,
		"app/uninstall.sh":         site1Read(t, filepath.Join(published, "uninstall.sh")),
		"app/uninstall.ps1":        site1Read(t, filepath.Join(published, "uninstall.ps1")),
		"app/hosts/v1.json":        site1Read(t, filepath.Join(published, "hosts", "v1.json")),
		"app/release-key.pub":      []byte(builder.release.Pair.PublicLine() + "\n"),
		folder + "/ur/latest.json": statement,
	}}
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

// A web maintainer runs the site's rules over two local builds, the shipped one and one that left the copy of the release's
// statement at its old address. The apex goes to the web app from both. The shipped build answers every address of
// ur.io's that a person or a tool is sent to, and an installer and ur update take the release itself from GitHub and
// nothing but the script from ur.io. The other's mismatch is found by its missing address, and an installer that still
// reads the old one refuses and installs nothing.
func TestE2eUserAttach4(t *testing.T) {
	run := newUserVariantRun(t, "ATTACH-4", "default")
	seen := newCaseSeen(t, "ATTACH-4")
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
	builder := newSiteBuilder(t, kit, frontend)
	current := newAttach4Site(t, frontend, "the shipped configuration", net.JoinHostPort(kit.Address, "8080"), "app", script, builder)
	old := newAttach4Site(t, frontend, "the old configuration", net.JoinHostPort(kit.Address, "8081"), attach4OldFolder, script, builder)

	// 1. Every method and path of the apex, on both.
	current.checkRedirects(t)
	old.checkRedirects(t)

	// 2. A person installs ur and asks for updates. Of ur.io that takes the script alone, and the rest comes from GitHub.
	on := kit.computer(t, computetest.FakeInstallByScript, nil)
	kit.cutInstall(t, run, on, release)
	index := len(kit.Site.Requests())
	installed, err := on.Install(t.Context(), release)
	if err != nil {
		t.Fatalf("install from the current paths: %v\n%+v", err, installed)
	}
	words := releaseKitUr(t, on, 0, "update", "--check")
	if !strings.Contains(words, releaseKitFirst) {
		t.Fatalf("ur update --check says %q", words)
	}
	seen.Shown("computer", "install.sh", installed.Stdout+installed.Stderr)
	seen.Shown("computer", "ur update --check", words)
	asked, read := []string{}, []string{}
	for _, request := range kit.Site.RequestsSince(index) {
		if request.Host == "ur.io" {
			asked = append(asked, fmt.Sprintf("%s %s?%s %d", request.Method, request.Path, request.RawQuery, request.Status))
		} else if !slices.Contains(releaseKitHosts, request.Host+":443") {
			t.Errorf("installing and updating asked for %s", request.Address())
		} else if request.Status == http.StatusOK {
			read = append(read, filepath.Base(request.Path))
		}
	}
	if want := []string{"GET /app/install.sh? 200"}; !slices.Equal(asked, want) {
		t.Errorf("installing and updating asked ur.io for %q, want %q", asked, want)
	}
	for _, name := range []string{"ur-release.json", "SHA256SUMS", "SHA256SUMS.sig", "SHA256SUMS.sigs", "SHA256SUMS.sshsig", releaseKitArchive(releaseKitFirst)} {
		if !slices.Contains(read, name) {
			t.Errorf("neither the installer nor ur update read the release's %s at GitHub: they read %v", name, read)
		}
	}
	wants := map[string][]byte{}
	// what a computer, a person, a tool or a page of the web app opens
	for path, content := range current.files {
		wants["/"+path] = content
	}
	if wrong := current.mismatches(t, wants); len(wrong) != 0 {
		t.Errorf("the shipped configuration does not serve %v", wrong)
	}
	if path, ours := strings.CutPrefix(mcp.McpCatalogInstallUrl, "https://ur.io"); !ours || wants[path] == nil {
		t.Errorf("a tool that needs ur installed sends the person to %s, which the build does not have", mcp.McpCatalogInstallUrl)
	}
	// ur.io's list is that of the ur a release builds, which embeds the table in Sidecar's sources. This program and its ur
	// are built with the test worlds' table in that one's place, so the list is held to the sources' table and not to theirs.
	hosts, err := sidecar.ParseSidecarHostList(site1Read(t, filepath.Join("..", "..", "sidecar", "api_hosts_v1.json")))
	if err != nil {
		t.Fatal(err)
	}
	released, err := hosts.PublishedJson()
	if err != nil {
		t.Fatal(err)
	}
	if published := current.files["app/hosts/v1.json"]; !bytes.Equal(published, released) {
		t.Errorf("the published host list is not the one a release's ur embeds:\n%s\nwant\n%s", published, released)
	}
	if response, body := current.request(t, http.MethodGet, "ur.io", "/app/smtpproof/keys/00/keyset.json"); response.StatusCode != http.StatusNotFound || bytes.Contains(body, []byte("<")) {
		t.Errorf("a key set nobody published reads %s and %q", response.Status, body)
	}
	// what else a release holds is on GitHub alone
	for _, name := range []string{"SHA256SUMS", "SHA256SUMS.sig", "SHA256SUMS.sigs", "SHA256SUMS.sshsig"} {
		if response, body := current.request(t, http.MethodGet, "ur.io", "/app/ur/"+release.Version+"/"+name); response.StatusCode != http.StatusNotFound || bytes.Contains(body, []byte("<")) {
			t.Errorf("ur.io answers for the release's %s with %s and %q", name, response.Status, body)
		}
	}

	// The build that kept the old path: exactly the statement's copy is missing.
	if wrong, missing := old.mismatches(t, wants), []string{"/app/ur/latest.json"}; !slices.Equal(wrong, missing) {
		t.Errorf("the old build misses %v, want %v", wrong, missing)
	}

	// An install script built with the old path installs nothing.
	const base = "    releases_base=" + computetest.FakeReleaseUrl + "\n"
	if bytes.Count(script, []byte(base)) != 1 {
		t.Fatalf("install.sh does not read its release from %s in one line", computetest.FakeReleaseUrl)
	}
	stale := bytes.Replace(script, []byte(base), fmt.Appendf(nil, "    releases_base=https://ur.io/%s/ur\n", attach4OldFolder), 1)
	if err := kit.Site.PutScript("install.sh", stale); err != nil {
		t.Fatal(err)
	}
	late := kit.computer(t, computetest.FakeInstallByScript, nil)
	bare := releaseKitInstalled(t, late)
	index = len(kit.Site.Requests())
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

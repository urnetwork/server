//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	inst20Guide = "/docs/cli-install"
	inst20Shell = "/app/uninstall.sh"
	inst20Power = "/app/uninstall.ps1"
)

// The locales a visitor's browser asks for: the 30 the product is written in. The guide itself is in English alone, so
// what a locale must not do is lose, translate or turn around a command.
var inst20Locales = []string{
	"en", "ar", "cs", "de", "el", "es", "es-419", "es-MX", "fa", "fr", "he", "hi", "id", "it", "ja", "ko", "nl", "pl", "pt", "pt-BR",
	"pt-PT", "ru", "sv", "sw", "th", "tr", "uk", "vi", "zh", "zh-HK",
}

// What testdata/inst20/visit.mjs says a page showed.
type inst20Part struct {
	Status   int
	Path     string
	Lang     string
	Dir      string
	Text     string
	Commands []string
	Links    []struct {
		Href string
		Text string
	}
	Seen *bool
}

type inst20Script struct {
	Status      int
	Type        string
	Disposition string
	Sniff       string
	Body        string
	Shown       string
	Downloads   []string
}

type inst20Visit struct {
	Guide   *inst20Part
	Scripts map[string]*inst20Script
	Pages   map[string]*struct {
		inst20Part
		Box *inst20Part
	}
	Locales map[string]*inst20Part
}

// Serves the staged ur.io (testdata/inst20/stage.sh) through its own Nginx rules, with the release's scripts and sums
// where a promotion puts them, and answers its host and port. Only where things are changes: the port, the folders, the
// brotli module and add_header_inherit, which the worker's older Nginx has not. So the policy header of a location that
// sets headers of its own is not here, and is not this test's.
func serveInst20Site(t *testing.T, site string, address string, files map[string][]byte) {
	t.Helper()
	work := t.TempDir()
	root := filepath.Join(work, "www")
	dist := filepath.Join(site, "dist")
	// the pages where they are staged, and beside them the release's files, which only a promotion adds
	if err := filepath.WalkDir(dist, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		inside, err := filepath.Rel(dist, name)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.MkdirAll(filepath.Join(root, inside), 0o700)
		}
		return os.Symlink(name, filepath.Join(root, inside))
	}); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		site1Write(t, filepath.Join(root, name), data)
	}
	config := string(site1Read(t, filepath.Join(site, "nginx.conf.j2")))
	temporary := ""
	for _, module := range []string{"client_body", "proxy", "fastcgi", "uwsgi", "scgi"} {
		temporary += fmt.Sprintf("    %s_temp_path %q;\n", module, filepath.Join(work, module))
	}
	for _, change := range [][2]string{
		{"user www-data;\n", "daemon off;\nmaster_process off;\n"},
		{"pid /run/nginx.pid;", fmt.Sprintf("pid %q;", filepath.Join(work, "nginx.pid"))},
		{"include /etc/nginx/modules-enabled/*.conf;\n", ""},
		{"http {\n", "http {\n" + temporary},
		{"/etc/nginx/mime.types", filepath.Join(site, "mime.types")},
		{"/etc/nginx/ur-io-csp-hashes.conf", filepath.Join(site, "ur-io-csp-hashes.conf")},
		{"brotli_static on;", ""},
		{"add_header_inherit merge;", ""},
		{"listen 80 default_server;", "listen " + address + " default_server;"},
		{"listen 80;", "listen " + address + ";"},
		{"root /www/preview.ur.io;", fmt.Sprintf("root %q;", root)},
	} {
		if !strings.Contains(config, change[0]) {
			t.Fatalf("ur.io's Nginx rules no longer hold %q", change[0])
		}
		config = strings.ReplaceAll(config, change[0], change[1])
	}
	name := filepath.Join(work, "nginx.conf")
	site1Write(t, name, []byte(config))
	program, err := exec.LookPath("nginx")
	if err != nil {
		t.Skipf("not run: nginx, which serves ur.io, is not on this machine: %v", err)
	}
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
	t.Cleanup(func() {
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
		if connection, err := net.Dial("tcp", address); err == nil {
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

// What ur.io answers a path, following no redirect.
func getInst20(t *testing.T, address string, path string) (*http.Response, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = "ur.io"
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, string(body)
}

// The visitor reads the guide and follows its links, in a browser or with none, as the variant says.
func visitInst20(t *testing.T, site string, variant string, address string) *inst20Visit {
	t.Helper()
	recipe, err := filepath.Abs(filepath.Join("testdata", "inst20", "visit.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("not run: node, the visitor, is not on this machine: %v", err)
	}
	argv := []string{recipe, variant, address}
	if variant == "headless" {
		argv = append(argv, filepath.Join(site, "node_modules", "playwright", "index.mjs"), site1Input(t, "SIDECAR_CHROMIUM"))
	}
	asked, err := json.Marshal(map[string]any{"guide": inst20Guide, "scripts": []string{inst20Shell, inst20Power}, "pages": []string{"/install", "/cli"}, "locales": inst20Locales})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, node, argv...)
	command.Stdin = bytes.NewReader(asked)
	said := &bytes.Buffer{}
	command.Stderr = said
	output, err := command.Output()
	if err != nil {
		t.Fatalf("the visitor: %v\n%s", err, said)
	}
	visit := &inst20Visit{}
	if err := json.Unmarshal(output, visit); err != nil || visit.Guide == nil {
		t.Fatalf("the visitor said %v: %.2000s", err, output)
	}
	return visit
}

// INST-20 (INTEGRATION.md 10.10): the install guide shows how to uninstall ur, ur.io answers both scripts as text, and
// each is the copy the newest release's signed sums list.
func TestE2eUserInst20(t *testing.T) {
	run := newUserVariantRun(t, "INST-20", "node", "headless")
	site := site1Input(t, "UR_INST20_SITE")
	requireLoopbackOnly(t, "INST-20")
	kit := newReleaseKit(t, 120)
	power, err := kit.Ur.Script("uninstall.ps1")
	if err != nil {
		t.Fatal(err)
	}
	add := func(version string, extra string) *computetest.FakeRelease {
		return kit.promote(t, kit.release(t, version, func(args *computetest.FakeReleaseArgs) {
			args.Files["uninstall.sh"] = append(slices.Clone(args.Files["uninstall.sh"]), extra...)
			args.Files["uninstall.ps1"] = append(slices.Clone(power), extra...)
		}))
	}
	older := add(releaseKitFirst, "# An older release's copy.\n")
	newest := add(releaseKitSecond, "")
	address := net.JoinHostPort(kit.Address, "8080")
	files := map[string][]byte{
		"app/uninstall.sh": newest.Files["uninstall.sh"], "app/uninstall.ps1": newest.Files["uninstall.ps1"],
		"app/ur/latest.json": newest.Statement,
	}
	for _, release := range []*computetest.FakeRelease{older, newest} {
		folder := "app/ur/" + release.Version + "/"
		files[folder+"SHA256SUMS"], files[folder+"SHA256SUMS.sig"], files[folder+"SHA256SUMS.mldsa"] = release.Sums, release.RsaSignature, release.MldsaSignature
	}
	serveInst20Site(t, site, address, files)
	visit := visitInst20(t, site, run.Variant, address)

	// 1. The guide's Uninstall part.
	guide := visit.Guide
	if guide.Status != http.StatusOK || guide.Path != inst20Guide || !strings.HasPrefix(guide.Text, "Uninstall ") || (guide.Seen != nil && !*guide.Seen) {
		t.Fatalf("the install guide shows no Uninstall part: %+v", guide)
	}
	for _, command := range []string{
		"curl -fsSL https://ur.io/app/uninstall.sh | sh", "irm https://ur.io/app/uninstall.ps1 | iex",
		"curl -fsSL https://ur.io/app/uninstall.sh | sh -s -- --dry-run", "sh uninstall.sh --dry-run", `.\uninstall.ps1 -DryRun`,
	} {
		if !slices.Contains(guide.Commands, command) {
			t.Fatalf("the guide does not show %q: %q", command, guide.Commands)
		}
	}
	links := map[string]string{}
	for _, link := range guide.Links {
		links[link.Href] = link.Text
	}
	if !strings.Contains(links[inst20Shell], "uninstall.sh") || !strings.Contains(links[inst20Power], "uninstall.ps1") || !strings.Contains(links["#verify"], "signed sums") {
		t.Fatalf("the guide links to its scripts and how to check them as %q", links)
	}

	// 2. Each link is the script as text: not a download, not a page, and not the web app's.
	for path, name := range map[string]string{inst20Shell: "uninstall.sh", inst20Power: "uninstall.ps1"} {
		script := visit.Scripts[path]
		if script == nil || script.Status != http.StatusOK || !strings.HasPrefix(strings.ToLower(script.Type), "text/plain; ") || script.Disposition != "" || script.Sniff != "nosniff" || len(script.Downloads) != 0 {
			t.Fatalf("ur.io answered %s with %+v", path, script)
		}
		if script.Body != string(newest.Files[name]) || script.Shown != script.Body {
			t.Fatalf("ur.io's %s is not the newest release's: %d bytes, shown as %d, want %d", path, len(script.Body), len(script.Shown), len(newest.Files[name]))
		}
	}
	page, body := getInst20(t, address, "/app/account/devices-of-mine")
	if page.StatusCode == http.StatusOK || strings.Contains(body, "#!/bin/sh") {
		t.Fatalf("ur.io answers an address of the web app's with %s", page.Status)
	}
	page, body = getInst20(t, address, "/app/account")
	if page.StatusCode != http.StatusOK || !strings.HasPrefix(page.Header.Get("Content-Type"), "text/html") || !strings.Contains(body, "<html") {
		t.Fatalf("the web app's own routes are gone behind the scripts': %s %s", page.Status, page.Header.Get("Content-Type"))
	}

	// 3. The visitor checks what the links answered against the newest release's signed sums.
	requireInst20Sums(t, kit, address, visit)

	// The Install page stays as it is, and the CLI page's install box has install.sh's line and then ur setup's.
	for path, page := range visit.Pages {
		if page.Status != http.StatusOK || strings.Contains(strings.ToLower(page.Text), "uninstall") {
			t.Fatalf("%s: status %d, and its text: %q", path, page.Status, page.Text)
		}
	}
	if box := visit.Pages["/cli"].Box; box == nil || !slices.Equal(box.Commands, []string{"curl -fsSL https://ur.io/app/install.sh | sh ur setup"}) || strings.Contains(strings.ToLower(box.Text), "uninstall") {
		t.Fatalf("the CLI page's install box shows %+v", box)
	}
	runInst20Commands(t, kit, newest, guide.Commands)

	// Also: a visitor of any locale gets the same page, and no command of it changes.
	if len(visit.Locales) != len(inst20Locales) {
		t.Fatalf("the guide opened in %d of %d locales", len(visit.Locales), len(inst20Locales))
	}
	for _, locale := range inst20Locales {
		read := visit.Locales[locale]
		if read.Status != http.StatusOK || read.Path != inst20Guide || read.Lang != guide.Lang || read.Dir != guide.Dir || read.Text != guide.Text ||
			!slices.Equal(read.Commands, guide.Commands) || !reflect.DeepEqual(read.Links, guide.Links) {
			t.Fatalf("in %s the guide shows %+v", locale, read)
		}
	}
	run.Complete()
}

// Step 3 as the guide has it: the newest release's version from latest.json, its sums and their signature from ur.io,
// ssh-keygen -Y verify under the published key, and the script's own SHA-256 against its line.
func requireInst20Sums(t *testing.T, kit *releaseKit, address string, visit *inst20Visit) {
	t.Helper()
	fetch := func(path string) string {
		response, body := getInst20(t, address, path)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("ur.io answers %s with %s", path, response.Status)
		}
		return body
	}
	var statement struct {
		Version string
	}
	if err := json.Unmarshal([]byte(fetch("/app/ur/latest.json")), &statement); err != nil || statement.Version != releaseKitSecond {
		t.Fatalf("ur.io's newest release is %q, %v", statement.Version, err)
	}
	folder := "/app/ur/" + statement.Version + "/"
	sums := fetch(folder + "SHA256SUMS")
	work := t.TempDir()
	signers, signature := filepath.Join(work, "signers"), filepath.Join(work, "SHA256SUMS.sig")
	site1Write(t, signers, []byte(kit.pair(t, 1).SignerLine()+"\n"))
	site1Write(t, signature, []byte(fetch(folder+"SHA256SUMS.sig")))
	verify := func(sums string) (string, error) {
		command := exec.CommandContext(t.Context(), "ssh-keygen", "-Y", "verify", "-f", signers, "-I", "ur-release", "-n", "ur-release", "-s", signature)
		command.Stdin = strings.NewReader(sums)
		output, err := command.CombinedOutput()
		return string(output), err
	}
	if output, err := verify(sums); err != nil {
		t.Fatalf("the newest release's sums do not verify: %v\n%s", err, output)
	}
	var ended *exec.ExitError
	if output, err := verify(sums + "\n"); !errors.As(err, &ended) {
		t.Fatalf("other sums verify too: %v\n%s", err, output)
	}
	for path, name := range map[string]string{inst20Shell: "uninstall.sh", inst20Power: "uninstall.ps1"} {
		digest := sha256.Sum256([]byte(visit.Scripts[path].Body))
		if line := hex.EncodeToString(digest[:]) + "  " + name; !slices.Contains(strings.Split(sums, "\n"), line) {
			t.Fatalf("the signed sums do not list %q:\n%s", line, sums)
		}
	}
}

var inst20Switch = regexp.MustCompile(`\[switch\]\$(\w+)`)

// Every command the guide shows is one the scripts and ur take. The shell's are run, in the guide's order, on a computer
// that has the newest release, and the last removes it; PowerShell's switches are held against the script's own list,
// since there is no PowerShell to run them here.
func runInst20Commands(t *testing.T, kit *releaseKit, release *computetest.FakeRelease, commands []string) {
	t.Helper()
	on := kit.computer(t, computetest.FakeInstallByScript, nil)
	bare := releaseKitInstalled(t, on)
	if result, err := on.Install(t.Context(), release); err != nil {
		t.Fatalf("%v\n%+v", err, result)
	}
	do := func(command string, exit int) string {
		result, err := on.Run(t.Context(), &computer.Command{Argv: []string{"/bin/sh", "-c", command}, Env: on.UrEnviron()})
		if err != nil || result.Exit != exit {
			t.Fatalf("%s: %v, exit %d, want %d\n%s\n%s", command, err, result.Exit, exit, result.Stdout, result.Stderr)
		}
		return result.Stdout + result.Stderr
	}
	// at a terminal, with the person's answer to the one question
	answer := func(command string, typed string) string {
		terminal, err := on.OpenTerminal(&computer.Command{Argv: []string{"/bin/sh", "-c", command}, Env: on.UrEnviron()})
		if err != nil {
			t.Fatal(err)
		}
		defer terminal.Close()
		if err := terminal.Expect(t.Context(), "Remove ur from this computer? [y/N] "); err != nil {
			t.Fatalf("%s: %v", command, err)
		}
		if err := terminal.Type(typed + "\n"); err != nil {
			t.Fatal(err)
		}
		result, err := terminal.Wait(t.Context())
		if err != nil || result.Exit != 0 {
			t.Fatalf("%s: %v\n%+v", command, err, result)
		}
		return result.Stdout
	}
	installed := releaseKitInstalled(t, on)
	kept := func(command string) {
		if now := releaseKitInstalled(t, on); !reflect.DeepEqual(now, installed) {
			t.Fatalf("%s: changed what is installed", command)
		}
	}
	switches := []string{}
	for _, match := range inst20Switch.FindAllStringSubmatch(string(release.Files["uninstall.ps1"]), -1) {
		switches = append(switches, match[1])
	}
	removals := 0
	for index, command := range commands {
		switch command {
		case "curl -fsSL https://ur.io/app/uninstall.sh -o uninstall.sh":
			do(command, 0)
			if saved, err := on.ReadFile(on.Home() + "/uninstall.sh"); err != nil || !bytes.Equal(saved, release.Files["uninstall.sh"]) {
				t.Fatalf("the saved copy is not the newest release's: %d bytes, %v", len(saved), err)
			}
			// "check it against the signed sums", as the guide's own part says
			do("for name in SHA256SUMS SHA256SUMS.sig SHA256SUMS.mldsa; do curl -fsSLO https://ur.io/app/ur/"+release.Version+"/$name || exit; done", 0)
			if said := do("ur release verify .", 0); !regexp.MustCompile(`(?m)^.*uninstall\.sh.*\bgood\b|^.*\bgood\b.*uninstall\.sh`).MatchString(said) {
				t.Fatalf("ur does not say that the saved copy is good:\n%s", said)
			}
		case "less uninstall.sh":
			if !on.Exists(on.Home() + "/uninstall.sh") {
				t.Fatal("the guide reads the copy before it is saved")
			}
		case "sh uninstall.sh --dry-run", "curl -fsSL https://ur.io/app/uninstall.sh | sh -s -- --dry-run":
			said := do(command, 0)
			if !strings.Contains(said, "Remove /usr/local/bin/ur (script install)") || !strings.HasSuffix(said, "Dry run. Nothing changed.\n") {
				t.Fatalf("%s:\n%s", command, said)
			}
			kept(command)
		case "sh uninstall.sh":
			if said := answer(command, "n"); !strings.Contains(said, "Nothing changed.") {
				t.Fatalf("%s:\n%s", command, said)
			}
			kept(command)
		case "curl -fsSL https://ur.io/app/uninstall.sh | sh":
			if slices.Contains(commands[:index], command) {
				continue
			}
			// what the guide lists later needs ur still, so it is asked now
			for _, option := range []string{"--yes", "--purge"} {
				if !slices.Contains(commands, option) {
					t.Fatalf("the guide does not say %s: %q", option, commands)
				}
				do("sh uninstall.sh --dry-run "+option, 0)
			}
			if said := do("ur uninstall-daemon --help", 0); !strings.Contains(said, "--purge") {
				t.Fatalf("ur uninstall-daemon takes no --purge:\n%s", said)
			}
			kept(command)
			if said := answer(command, "y"); !strings.Contains(said, "Removed the selected URnetwork installation.") {
				t.Fatalf("%s:\n%s", command, said)
			}
			for name, file := range releaseKitInstalled(t, on) {
				if bare[name] != file {
					t.Fatalf("%s: left %s", command, name)
				}
			}
			removals += 1
		case "ur uninstall --dry-run":
			do(command, 0)
			kept(command)
		case "ur uninstall", "ur uninstall --project":
			words := strings.Fields(command)
			if said := do("ur uninstall --help", 0); !strings.Contains(said, words[len(words)-1]) {
				t.Fatalf("ur takes no %q:\n%s", command, said)
			}
		case `.\uninstall.ps1 -DryRun`, "-Yes", "-Purge":
			words := strings.Fields(command)
			if name := strings.TrimPrefix(words[len(words)-1], "-"); !slices.Contains(switches, name) {
				t.Fatalf("uninstall.ps1 takes %q, not %s", switches, name)
			}
		case "--yes", "--purge", "ur uninstall-daemon --purge", "ur",
			"Invoke-WebRequest https://ur.io/app/uninstall.ps1 -OutFile uninstall.ps1", `Get-Content .\uninstall.ps1`, `.\uninstall.ps1`,
			"irm https://ur.io/app/uninstall.ps1 | more", "irm https://ur.io/app/uninstall.ps1 | iex":
		default:
			t.Fatalf("the guide shows a command this test does not know: %q", command)
		}
	}
	if removals != 1 {
		t.Fatalf("the guide's own command removed ur %d times", removals)
	}
}

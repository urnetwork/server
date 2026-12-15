//go:build sidecar_e2e && sidecar_pending && linux

package sidecare2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Verifies the installed artifact and the smaller in-process CLI scope cases.
func TestE2eUserSite1SignedInstaller(t *testing.T) {
	cliTests := site1Input(t, "UR_SITE1_MEMBER_BINARY")
	installSite1Cli(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	login := site1Command(t, ctx, cliTests, "-test.v", "-test.run=^(TestUrcliLoginGetsAKeyThroughOneAdminCommand|TestDeviceGrantDropsToken)$")
	for _, name := range []string{"TestUrcliLoginGetsAKeyThroughOneAdminCommand", "TestDeviceGrantDropsToken"} {
		if !bytes.Contains(login, []byte("--- PASS: "+name+" (")) {
			t.Fatalf("the local CLI fixture did not verify %s", name)
		}
	}
	t.Log("the CLI's private login fixtures verified a single scoped key command and credential erasure")
}

// Checks the native installer input at the release verification boundary in DESIGN §4.10.
func TestE2eUserSite1ReleaseVerification(t *testing.T) {
	cli := site1Input(t, "UR_SITE1_CLI")
	site1Private(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	site1Command(t, ctx, cli, "--version")

	fixture := t.TempDir()
	command := exec.CommandContext(ctx, cli, "release", "verify", fixture)
	command.Dir = fixture
	command.Env = []string{"XDG_CONFIG_HOME=" + fixture, "XDG_STATE_HOME=" + fixture, "XDG_RUNTIME_DIR=" + fixture}
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	var exit *exec.ExitError
	diagnostic, usage, _ := strings.Cut(stderr.String(), "\n")
	if errors.As(err, &exit) && exit.ExitCode() == 2 && stdout.Len() == 0 &&
		diagnostic == `ur: no command "release"` &&
		slices.Contains(strings.Split(usage, "\n"), "Usage: ur [--instance=<name>] <command> [options]") {
		t.Skip("native ur returned usage exit 2 for the unregistered release command. SITE-1 requires RSA-4096 and ML-DSA-87 verification.")
	}
	if err != nil {
		t.Fatalf("ur release verify needs its signed release fixture or returned an unexpected error: %v\n%s", err, stderr.String())
	}
	t.Fatal("ur release verify reported success for an empty release directory")
}

// Runs the real release installer with a fresh test signer, private HTTPS
// server and unprivileged prefix. Returns the byte-verified installed CLI.
func installSite1Cli(t *testing.T) string {
	t.Helper()
	frontend := site1Input(t, "UR_SITE1_FRONTEND_ROOT")
	cli := site1Input(t, "UR_SITE1_CLI")
	site1Private(t)
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("the Linux installer distributes amd64 and arm64")
	}
	for _, name := range []string{"curl", "ssh-keygen", "tar"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("requires %s for the signed CLI installer fixture", name)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	work := t.TempDir()
	artifact := "ur-" + site1Version + "-linux-" + runtime.GOARCH + ".tar.gz"
	archive := filepath.Join(work, artifact)
	packSite1Cli(t, cli, archive)
	release := site1Sign(t, ctx, work, work, []string{artifact})
	allowedSigner := strings.Fields(string(site1Read(t, release.key)))
	if len(allowedSigner) < 2 || allowedSigner[0] != "ssh-ed25519" {
		t.Fatal("the fixture release key is not Ed25519")
	}
	var corrupt atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app":
			fmt.Fprintf(w, `<a href="/install.sh">Verified CLI installer</a><output id="release-key">%s</output>`, release.fingerprint)
		case "/releases/latest.json":
			http.ServeFile(w, r, filepath.Join(release.public, "latest.json"))
		case "/releases/" + site1Version + "/SHA256SUMS", "/releases/" + site1Version + "/SHA256SUMS.sig":
			http.ServeFile(w, r, filepath.Join(release.public, site1Version, filepath.Base(r.URL.Path)))
		case "/archives/v" + site1Version + "/" + artifact:
			if corrupt.Load() {
				fmt.Fprint(w, "modified fixture archive")
				return
			}
			http.ServeFile(w, r, archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	root := filepath.Join(work, "test-ca.pem")
	site1Write(t, root, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	_, app := site1Get(t, ctx, server.Client(), server.URL+"/app", "")
	if !bytes.Contains(app, []byte(release.fingerprint)) {
		t.Fatal("the installer fixture page omitted its release-key fingerprint")
	}
	// The installer expects sudo when it is run by an ordinary user. This
	// fixture's copy commands target a directory that user already owns.
	tools := filepath.Join(work, "tools")
	sudo := filepath.Join(tools, "sudo")
	site1Write(t, sudo, []byte("#!/bin/sh\nexec \"$@\"\n"))
	if err := os.Chmod(sudo, 0o700); err != nil {
		t.Fatal(err)
	}
	script := string(site1Read(t, filepath.Join(frontend, "ur.io", "astro", "public", "install.sh")))
	set := func(source, field, value string) string {
		t.Helper()
		pattern := regexp.MustCompile(`(?m)^    ` + regexp.QuoteMeta(field) + `=.*$`)
		hits := pattern.FindAllStringIndex(source, -1)
		if len(hits) != 1 {
			t.Fatalf("the checked-in installer does not set %s exactly once", field)
		}
		start, end := hits[0][0], hits[0][1]
		return source[:start] + "    " + field + "='" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" + source[end:]
	}
	script = set(script, "release_signer", `ur-release namespaces="ur-release" ssh-ed25519 `+allowedSigner[1])
	script = set(script, "release_base", server.URL+"/releases")
	script = set(script, "artifact_base", server.URL+"/archives")
	script = set(script, "key_published", server.URL+"/app")
	run := func(prefix string) ([]byte, error) {
		path := filepath.Join(prefix, "install-fixture.sh")
		site1Write(t, path, []byte(set(script, "prefix", prefix)))
		command := exec.CommandContext(ctx, "sh", path)
		command.Env = append(os.Environ(), "PATH="+tools+":"+os.Getenv("PATH"), "CURL_CA_BUNDLE="+root, "NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1")
		return command.CombinedOutput()
	}
	installation := filepath.Join(work, "verified")
	output, err := run(installation)
	if err != nil || !bytes.Contains(output, []byte("ur's release key is "+release.fingerprint)) || !bytes.Contains(output, []byte("installed ur "+site1Version)) {
		t.Fatalf("the release installer did not verify and install using the page's fingerprint: %v\n%s", err, output)
	}
	installed := filepath.Join(installation, "bin", "ur")
	if cliSha := sha256.Sum256(site1Read(t, cli)); sha256.Sum256(site1Read(t, installed)) != cliSha {
		t.Fatal("the installed executable did not match the signed archive's CLI")
	}
	site1Command(t, ctx, installed, "--version")
	if target, err := os.Readlink(filepath.Join(installation, "bin", "git-remote-ur")); err != nil || target != "ur" {
		t.Fatalf("the installer omitted its local git entry point: %q, %v", target, err)
	}
	corrupt.Store(true)
	refused := filepath.Join(work, "refused")
	if output, err := run(refused); err == nil || !bytes.Contains(output, []byte("does not match ur "+site1Version+"'s signed SHA256SUMS")) {
		t.Fatalf("the installer did not reject altered archive content: %v\n%s", err, output)
	}
	if _, err := os.Stat(filepath.Join(refused, "bin", "ur")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused installer left an executable: %v", err)
	}
	t.Log("the Linux installer verified the displayed fixture fingerprint, installed the signed CLI, and refused an altered archive")
	return installed
}

func packSite1Cli(t *testing.T, binary, archive string) {
	t.Helper()
	input, err := os.Open(binary)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	size, err := input.Stat()
	if err != nil {
		t.Fatal(err)
	}
	output, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	zip, err := gzip.NewWriterLevel(output, gzip.BestSpeed)
	if err != nil {
		output.Close()
		t.Fatal(err)
	}
	ar := tar.NewWriter(zip)
	if err := ar.WriteHeader(&tar.Header{Name: "ur", Mode: 0o755, Size: size.Size()}); err != nil {
		ar.Close()
		zip.Close()
		output.Close()
		t.Fatal(err)
	}
	_, copied := io.Copy(ar, input)
	if err := errors.Join(copied, ar.Close(), zip.Close(), output.Close()); err != nil {
		t.Fatal(err)
	}
}

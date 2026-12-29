//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SITE-1's release: the key origin's files as a promotion installs them, and the terminal that runs the page's command.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Installs a release's browser files as mmm's image build does (promoted.py), which takes them only from the release that
// the builder's own ur finds true, and answers the folder the key origin serves with the statement ur.io serves.
func promoteSitePage(t *testing.T, kit *releaseKit, inputs string, release *computetest.FakeRelease) (string, []byte) {
	t.Helper()
	builder := kit.computer(t, computetest.FakeInstallByScript, nil)
	if result, err := builder.Install(t.Context(), release); err != nil {
		t.Fatalf("%v\n%+v", err, result)
	}
	build := builder.Home() + "/build"
	stage := []string{"--output", build + "/sidecar.ur.io", "--latest", build + "/preview.ur.io/app/ur/latest.json"}
	releaseKitSite(t, builder, inputs, 0, "--fetch")
	// a Worker other than the signed one is not installed
	worker := builder.Home() + "/releases/ur-site/release/worker.js"
	if err := builder.WriteFile(worker, append(bytes.Clone(release.Files["worker.js"]), '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if said := releaseKitSite(t, builder, inputs, 1, stage...); !strings.Contains(said, "refused: worker.js does not match its signed sum") ||
		!strings.Contains(said, "the fetched release does not verify") || builder.Exists(build+"/sidecar.ur.io") {
		t.Fatalf("a changed Worker was taken for the released one:\n%s", said)
	}
	releaseKitSite(t, builder, inputs, 0, "--fetch")
	releaseKitSite(t, builder, inputs, 0, stage...)
	// taken from the builder and not copied: the page's programs are 550 MB, and the worker's disk has 3 GB
	origin := filepath.Join(t.TempDir(), "v1")
	if err := os.Rename(builder.Host(build+"/sidecar.ur.io/v1"), origin); err != nil {
		t.Fatal(err)
	}
	for _, name := range siteKeyOriginFiles {
		if _, err := os.Stat(filepath.Join(origin, name)); err != nil {
			t.Errorf("the site's build does not serve the release's %s: %v", name, err)
		}
	}
	statement, err := builder.ReadFile(build + "/preview.ur.io/app/ur/latest.json")
	if err != nil {
		t.Fatal(err)
	}
	releaseKitDiscard(t, builder)
	return origin, statement
}

// Each of the release's two signatures, as `ur release verify` finds it.
var siteSumsVerdict = regexp.MustCompile(`(?m)^SHA256SUMS: (Ed25519|ML-DSA-87) signature good$`)

// Dana's terminal: the command the page showed her, the release's two signatures as its ur reads them, the key origin's
// files against the same sums, and her sign-in with that ur. Answers her computer.
func runSiteInstall(ctx context.Context, t testing.TB, world *userOffWorld, command string, address string, served map[string][]byte) *userOffComputer {
	t.Helper()
	on := world.LayOut(t, "terminal", computetest.FakeInstallByScript, nil)
	said := on.Do(ctx, t, 0, "/bin/sh", "-c", command)
	// a binary names its release yyyy.m.d+code, whose tag and files are yyyy.m.d-code
	if version, want := on.Do(ctx, t, 0, "ur", "version"), computetest.FakeReleaseBinaryVersion(world.release.Version); !strings.Contains(version, want) {
		t.Errorf("the page's command installed %q, not %s", version, want)
	}
	requireSiteFingerprint(ctx, t, on, address, said, world.release)
	on.Do(ctx, t, 0, "/bin/sh", "-c", "mkdir release && cd release && for name in "+strings.Join(updReads(world.release.Version)[:4], " ")+
		"; do curl -fsSLO "+computetest.FakeReleaseBaseUrl+"/latest/download/$name || exit; done")
	for _, name := range siteKeyOriginFiles {
		if err := on.WriteFile(on.Home()+"/release/"+name, served[name], 0o644); err != nil {
			t.Fatal(err)
		}
	}
	said = on.Do(ctx, t, 0, "ur", "release", "verify", "release")
	if signatures := siteSumsVerdict.FindAllString(said, -1); len(signatures) != 2 || signatures[0] == signatures[1] {
		t.Errorf("ur does not find both of the release's signatures true:\n%s", said)
	}
	for _, name := range siteKeyOriginFiles {
		if !strings.Contains(said, name+": good\n") {
			t.Errorf("ur does not find the key origin's %s to be the released one:\n%s", name, said)
		}
	}
	on.SignIn(ctx, t)
	approveUserStartSelectionDevice(ctx, t, world.Owner, on.Binding, world.Network.MemberId())
	on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	return on
}

// What Dana compares: the fingerprint that the page's install command printed is that of the key ur.io publishes, and
// OpenSSH's own check finds the release's sums signed by it.
func requireSiteFingerprint(ctx context.Context, t testing.TB, on *userOffComputer, address string, said string, release *computetest.FakeRelease) {
	t.Helper()
	work := t.TempDir()
	response, key := getSite(ctx, t, address, "ur.io", "/app/release-key.pub")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("ur.io answers its release key with %s", response.Status)
	}
	read := func(name string) []byte {
		on.Do(ctx, t, 0, "/bin/sh", "-c", "curl -fsSL -o downloaded "+computetest.FakeReleaseBaseUrl+"/latest/download/"+name)
		data, err := on.ReadFile(on.Home() + "/downloaded")
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	sums := read("SHA256SUMS")
	if !bytes.Equal(sums, release.Sums) {
		t.Errorf("the sums at GitHub are not the release's: %.200s", sums)
	}
	signer := fmt.Appendf(nil, "%s namespaces=%q ", computetest.FakeInstallNamespace, computetest.FakeInstallNamespace)
	for name, data := range map[string][]byte{"key.pub": key, "signature": read(computetest.FakeReleaseInstallSignatureName), "signers": append(signer, key...)} {
		site1Write(t, filepath.Join(work, name), data)
	}
	shown, err := exec.CommandContext(ctx, "ssh-keygen", "-l", "-f", filepath.Join(work, "key.pub")).CombinedOutput()
	if fields := strings.Fields(string(shown)); err != nil || len(fields) < 2 || fields[0] != "256" || !strings.Contains(said, "ur's release key is "+fields[1]+"\n") {
		t.Errorf("ur.io's key is %s (%v), and the install command said:\n%s", shown, err, said)
	}
	verify := exec.CommandContext(ctx, "ssh-keygen", "-Y", "verify", "-f", filepath.Join(work, "signers"), "-I", computetest.FakeInstallNamespace, "-n", computetest.FakeInstallNamespace, "-s", filepath.Join(work, "signature"))
	verify.Stdin = bytes.NewReader(sums)
	if output, err := verify.CombinedOutput(); err != nil {
		t.Errorf("the release's sums are not signed by the key ur.io publishes: %v\n%s", err, output)
	}
}

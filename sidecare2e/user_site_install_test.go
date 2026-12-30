//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SITE-1's release: the key that signed it, and the terminal that runs the page's command.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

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
	requireSiteReleaseKey(ctx, t, on, address, said, world.release)
	if _, latest := getSite(ctx, t, address, "ur.io", "/app/ur/latest.json"); !bytes.Equal(latest, world.release.Statement) {
		t.Errorf("ur.io's latest.json is not the release's statement: %.200s", latest)
	}
	on.Do(ctx, t, 0, "/bin/sh", "-c", "mkdir release && cd release && for name in "+strings.Join(updChecked, " ")+
		"; do curl -fsSLO "+computetest.FakeReleaseUrl+"/latest/download/$name || exit; done")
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

// What Dana compares and an install checks: the key that ur.io publishes is the release's, the page's install command
// printed its fingerprint, and OpenSSH's own check finds the sums that GitHub holds signed by it.
func requireSiteReleaseKey(ctx context.Context, t testing.TB, on *userOffComputer, address string, said string, release *computetest.FakeRelease) {
	t.Helper()
	work := t.TempDir()
	response, key := getSite(ctx, t, address, "ur.io", "/app/release-key.pub")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("ur.io answers its release key with %s", response.Status)
	}
	read := func(name string) []byte {
		on.Do(ctx, t, 0, "/bin/sh", "-c", "curl -fsSL -o downloaded "+computetest.FakeReleaseUrl+"/latest/download/"+name)
		data, err := on.ReadFile(on.Home() + "/downloaded")
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	sums := read("SHA256SUMS")
	if !bytes.Equal(sums, release.Sums) {
		t.Errorf("GitHub's sums are not the release's: %.200s", sums)
	}
	signer := fmt.Appendf(nil, "%s namespaces=%q ", computetest.FakeInstallNamespace, computetest.FakeInstallNamespace)
	for name, data := range map[string][]byte{"key.pub": key, "signature": read(computetest.FakeReleaseSshsigName), "signers": append(signer, key...)} {
		site1Write(t, filepath.Join(work, name), data)
	}
	shown, err := exec.CommandContext(ctx, "ssh-keygen", "-l", "-f", filepath.Join(work, "key.pub")).CombinedOutput()
	if fields := strings.Fields(string(shown)); err != nil || len(fields) < 2 || fields[0] != "256" || fields[1] != release.Pair.Fingerprint() {
		t.Errorf("ur.io's key is %s, and the release's is %s: %v", shown, release.Pair.Fingerprint(), err)
	}
	if !strings.Contains(said, "ur's release key is "+release.Pair.Fingerprint()+"\n") {
		t.Errorf("the install command does not print the release key's fingerprint, %s:\n%s", release.Pair.Fingerprint(), said)
	}
	verify := exec.CommandContext(ctx, "ssh-keygen", "-Y", "verify", "-f", filepath.Join(work, "signers"), "-I", computetest.FakeInstallNamespace,
		"-n", computetest.FakeInstallNamespace, "-s", filepath.Join(work, "signature"))
	verify.Stdin = bytes.NewReader(sums)
	if output, err := verify.CombinedOutput(); err != nil {
		t.Errorf("the release's sums are not signed by the key ur.io publishes: %v\n%s", err, output)
	}
}

//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SITE-1's release: the key origin's files as a promotion installs them, and the terminal that runs the page's command.

package sidecare2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Installs a promoted release's four browser files as mmm's image build does (promoted.py), which takes them only by
// the release's signed sums, and answers the folder the key origin serves.
func promoteSitePage(t *testing.T, inputs string, release *computetest.FakeRelease, publicKey []byte) string {
	t.Helper()
	work := t.TempDir()
	write := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	key := write("release-key.pub", publicKey)
	write("public/latest.json", release.Statement)
	write("public/"+release.Version+"/SHA256SUMS", release.Sums)
	write("public/"+release.Version+"/SHA256SUMS.sig", release.RsaSignature)
	for _, name := range siteKeyOriginFiles {
		write("releases/"+release.Version+"/ur-browser/v1/"+name, release.Files[name])
	}
	origin := filepath.Join(work, "origin")
	promote := func() ([]byte, error) {
		return exec.CommandContext(t.Context(), "python3", filepath.Join(inputs, "sidecar.ur.io", "promoted.py"), filepath.Join(work, "public"), key,
			filepath.Join(work, "releases"), "--output", origin).CombinedOutput()
	}
	// a Worker other than the signed one is not installed
	changed := "releases/" + release.Version + "/ur-browser/v1/worker.js"
	write(changed, append(bytes.Clone(release.Files["worker.js"]), '\n'))
	if output, err := promote(); err == nil || !bytes.Contains(output, []byte("worker.js differs from its promoted checksum")) {
		t.Fatalf("a changed Worker was taken for the released one: %v\n%s", err, output)
	}
	write(changed, release.Files["worker.js"])
	if output, err := promote(); err != nil {
		t.Fatalf("install the released key origin: %v\n%s", err, output)
	}
	return filepath.Join(origin, "v1")
}

// Each of the release's two signatures, as `ur release verify` finds it.
var siteSumsVerdict = regexp.MustCompile(`(?m)^SHA256SUMS: (RSA-4096|ML-DSA-87) signature good$`)

// Dana's terminal: the command the page showed her, the release's two signatures as its ur reads them, the key origin's
// four files against the same sums, and her sign-in with that ur. Answers her computer.
func runSiteInstall(ctx context.Context, t testing.TB, world *userOffWorld, command string, address string, served map[string][]byte) *userOffComputer {
	t.Helper()
	on := world.LayOut(t, "terminal", computetest.FakeInstallByScript, nil)
	on.Do(ctx, t, 0, "/bin/sh", "-c", command)
	// a binary names its release yyyy.m.d+code, whose tag and files are yyyy.m.d-code
	if version, want := on.Do(ctx, t, 0, "ur", "version"), computetest.FakeReleaseBinaryVersion(world.release.Version); !strings.Contains(version, want) {
		t.Errorf("the page's command installed %q, not %s", version, want)
	}
	_, sums := getSite(ctx, t, address, "ur.io", "/app/ur/"+world.release.Version+"/SHA256SUMS")
	if !bytes.Equal(sums, world.release.Sums) {
		t.Errorf("ur.io's sums are not the release's: %.200s", sums)
	}
	on.Do(ctx, t, 0, "/bin/sh", "-c", "mkdir release && cd release && for name in SHA256SUMS SHA256SUMS.sig SHA256SUMS.mldsa; do curl -fsSLO "+
		computetest.FakeReleaseStatementUrl+"/"+world.release.Version+"/$name || exit; done")
	for _, name := range siteKeyOriginFiles {
		if err := on.WriteFile(on.Home()+"/release/"+name, served[name], 0o644); err != nil {
			t.Fatal(err)
		}
	}
	said := on.Do(ctx, t, 0, "ur", "release", "verify", "release")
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

// The install's signature against the key whose fingerprint the page shows, with OpenSSH's own check, and the archive
// Dana's machine took against those sums.
func requireSiteFingerprint(ctx context.Context, t testing.TB, address string, fingerprint string, release *computetest.FakeRelease) {
	t.Helper()
	work := t.TempDir()
	_, key := getSite(ctx, t, address, "ur.io", "/app/release-key.pub")
	_, sums := getSite(ctx, t, address, "ur.io", "/app/ur/"+release.Version+"/SHA256SUMS")
	_, signature := getSite(ctx, t, address, "ur.io", "/app/ur/"+release.Version+"/SHA256SUMS.sig")
	for name, data := range map[string][]byte{"key.pub": key, "signature": signature, "signers": append([]byte(`ur-release namespaces="ur-release" `), key...)} {
		if err := os.WriteFile(filepath.Join(work, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	shown, err := exec.CommandContext(ctx, "ssh-keygen", "-l", "-f", filepath.Join(work, "key.pub")).CombinedOutput()
	if fields := strings.Fields(string(shown)); err != nil || len(fields) < 2 || fields[0] != "4096" || fields[1] != fingerprint {
		t.Errorf("the page shows %s and ur.io's key is %s: %v", fingerprint, shown, err)
	}
	verify := exec.CommandContext(ctx, "ssh-keygen", "-Y", "verify", "-f", filepath.Join(work, "signers"), "-I", "ur-release", "-n", "ur-release", "-s", filepath.Join(work, "signature"))
	verify.Stdin = bytes.NewReader(sums)
	if output, err := verify.CombinedOutput(); err != nil {
		t.Errorf("the release's sums are not signed by the key on the page: %v\n%s", err, output)
	}
}

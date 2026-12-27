// Operator controls must fail before opening the database on a bad command.
package main

import (
	"bytes"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"golang.org/x/crypto/ssh"
)

// Status must not conflate the last signer answer, a primary stop and what was already signed.
func TestComputeChainsStatus(t *testing.T) {
	var out bytes.Buffer
	if err := writeComputeChainsStatus(&out, &model.ComputeChainStopState{Revision: 3, SignerRevision: 2, RecordedBy: "ops", Reason: "unknown transfer"}); err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"platform=stopped", "search_signer_operator_stop=running", "acknowledgment_pending=true", "Signatures already made remain valid."} {
		if !strings.Contains(out.String(), word) {
			t.Fatalf("missing %q in %s", word, out.String())
		}
	}
}

// A bad stop, a clear with only half a signature and a status taking a reason never open the primary.
func TestComputeChainsArguments(t *testing.T) {
	settings := defaultComputeChainsSettings()
	settings.open = func(env string) (*computeservice.ComputeChainStop, error) {
		t.Fatal("invalid command reached the primary")
		return nil, errors.New("no primary")
	}
	for _, line := range [][]string{{"stop", "test", "--by=ops"}, {"stop", "test", "--reason=broken"}, {"clear", "test", "--challenge=a", "--ssh=b"}, {"status", "test", "--reason=oops"}} {
		if err := runComputeChains(line[0], line[1:], settings, io.Discard); err == nil {
			t.Fatalf("accepted %q", line)
		}
	}
}

// Temporary private keys live in memory. Only the two public keys enter the roster.
type testChainOperator struct {
	sshSigner ssh.Signer
	mldsaKey  *mldsa.PrivateKey
}

// Assemble the same public key lines as ssh-keygen and ur-sign.
func newTestChainOperator(t testing.TB) *testChainOperator {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	ml, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		t.Fatal(err)
	}
	return &testChainOperator{sshSigner: signer, mldsaKey: ml}
}

// A single YAML operator entry with both public keys.
func (self *testChainOperator) entry(name string) string {
	return fmt.Sprintf("  %s:\n    rsa: %s\n    mldsa: ml-dsa-87 %s ur-release\n", name, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(self.sshSigner.PublicKey()))), base64.StdEncoding.EncodeToString(self.mldsaKey.PublicKey().Bytes()))
}

// One signed challenge and two detached signatures, as clear reads them.
func (self *testChainOperator) sign(t testing.TB, message []byte) []string {
	t.Helper()
	sshSig, err := sidecar.ComputeSshsigSign(rand.Reader, self.sshSigner, "ur-release", message)
	if err != nil {
		t.Fatal(err)
	}
	ml, err := self.mldsaKey.Sign(nil, message, &mldsa.Options{Context: "ur-release"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, data := range map[string][]byte{"challenge": message, "ssh": sshSig, "mldsa": []byte("ml-dsa-87 ur-release " + base64.StdEncoding.EncodeToString(ml) + "\n")} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"test", "--challenge=" + filepath.Join(dir, "challenge"), "--ssh=" + filepath.Join(dir, "ssh"), "--mldsa=" + filepath.Join(dir, "mldsa")}
}

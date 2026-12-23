package main

// Tests of the key file commands against temporary files, the create-only
// first write, the public name's certificate copy, the check of a vault as a
// front starts from it, the records and the bundle they print, and a probe
// of a local edge that serves the file's keys as the front does
// (nginx.NewEchKeySet), with a synthetic authority.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026/nginx"
)

const testPublicName = "public.ech-test.example"

// Runs one command over a fixed clock and roots, returning its output.
func runTestCommand(t *testing.T, roots *x509.CertPool, args ...string) (string, error) {
	t.Helper()
	var output bytes.Buffer
	err := runCommand(context.Background(), args, &output, commandDependencies{
		now: func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) },
		roots: func() (*x509.CertPool, error) {
			return roots, nil
		},
	})
	return output.String(), err
}

// The checked contents of the file at path.
func testKeyFile(t *testing.T, path string) *nginx.EchKeyFileContents {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	contents, err := nginx.ParseEchKeyFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	return contents
}

// Fails if output carries any private key of the file at path.
func assertNoPrivateKey(t *testing.T, path string, output string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if privateKey, ok := strings.CutPrefix(strings.TrimSpace(line), "private_key: "); ok && strings.Contains(output, privateKey) {
			t.Fatalf("the output carries a private key")
		}
	}
}

// generate creates the file with one key, accepted only, adds a second with
// another id, publish advertises one and accepts the rest, and retire removes
// an accepted key and refuses the advertised one. Every step leaves a file
// the front loads, private to its owner, and prints no private key.
func TestKeyFileCommandsKeepTheFileLoadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ech.yml")
	output, err := runTestCommand(t, nil, "generate", "--file="+path, "--public-name="+testPublicName)
	if err != nil {
		t.Fatal(err)
	}
	assertNoPrivateKey(t, path, output)
	contents := testKeyFile(t, path)
	if len(contents.Keys) != 1 || contents.Keys[0].Retry || contents.Keys[0].Config.MaximumNameLength != 32 {
		t.Fatalf("after one generate: %+v", contents.Keys)
	}
	if !contents.Keys[0].Created.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("created %s", contents.Keys[0].Created)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v, %v, want 0600", info.Mode(), err)
	}

	output, err = runTestCommand(t, nil, "generate", "--file="+path, "--public-name="+testPublicName)
	if err != nil {
		t.Fatal(err)
	}
	assertNoPrivateKey(t, path, output)
	contents = testKeyFile(t, path)
	if len(contents.Keys) != 2 || contents.Keys[0].Config.ConfigId == contents.Keys[1].Config.ConfigId {
		t.Fatalf("after two generates: %+v", contents.Keys)
	}
	firstId := int(contents.Keys[0].Config.ConfigId)
	secondId := int(contents.Keys[1].Config.ConfigId)

	if _, err := runTestCommand(t, nil, "publish", "--file="+path, "--config-id="+strconv.Itoa(firstId)); err != nil {
		t.Fatal(err)
	}
	contents = testKeyFile(t, path)
	if !contents.Keys[0].Retry || contents.Keys[1].Retry {
		t.Fatalf("after publish: %+v", contents.Keys)
	}
	if _, err := runTestCommand(t, nil, "retire", "--file="+path, "--config-id="+strconv.Itoa(firstId)); err == nil {
		t.Fatal("the advertised key was retired")
	}
	if _, err := runTestCommand(t, nil, "retire", "--file="+path, "--config-id="+strconv.Itoa(secondId)); err != nil {
		t.Fatal(err)
	}
	contents = testKeyFile(t, path)
	if len(contents.Keys) != 1 || int(contents.Keys[0].Config.ConfigId) != firstId {
		t.Fatalf("after retire: %+v", contents.Keys)
	}
	output, err = runTestCommand(t, nil, "status", "--file="+path)
	if err != nil || !strings.Contains(output, "advertised") {
		t.Fatalf("status %q, %v", output, err)
	}
	assertNoPrivateKey(t, path, output)
	if _, err := runTestCommand(t, nil, "publish", "--file="+path, "--config-id=300"); err == nil {
		t.Fatal("an id outside 0 to 255 was taken")
	}
	if _, err := runTestCommand(t, nil, "generate", "--file="+path, "--public-name=localhost"); err == nil {
		t.Fatal("an undotted public name was taken")
	}
}

// records prints the advertised list as an HTTPS record per host, in zone
// file form and as a Route 53 change batch; bundle prints the sdk's entry.
// Neither prints a private key, and both refuse a file with no advertised
// key.
func TestRecordsAndBundlePrintTheAdvertisedList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ech.yml")
	if _, err := runTestCommand(t, nil, "generate", "--file="+path, "--public-name="+testPublicName); err != nil {
		t.Fatal(err)
	}
	if _, err := runTestCommand(t, nil, "records", "--file="+path, "--host=api.ech-test.example"); err == nil {
		t.Fatal("records printed with no advertised key")
	}
	contents := testKeyFile(t, path)
	if _, err := runTestCommand(t, nil, "publish", "--file="+path, "--config-id="+strconv.Itoa(int(contents.Keys[0].Config.ConfigId))); err != nil {
		t.Fatal(err)
	}
	configList, err := connect.MarshalEchConfigList([][]byte{contents.Keys[0].Config.Raw})
	if err != nil {
		t.Fatal(err)
	}
	encoded := connect.EncodeEchConfigList(configList)

	output, err := runTestCommand(t, nil, "records", "--file="+path, "--host=api.ech-test.example", "--host=Connect.Ech-Test.example.", "--ttl=600")
	if err != nil {
		t.Fatal(err)
	}
	assertNoPrivateKey(t, path, output)
	for _, host := range []string{"api.ech-test.example", "connect.ech-test.example"} {
		if want := host + `. 600 IN HTTPS 1 . ech="` + encoded + `"`; !strings.Contains(output, want) {
			t.Fatalf("records %q lack %q", output, want)
		}
	}
	_, changeBatchJson, ok := strings.Cut(output, "; Route 53 change batch\n")
	if !ok {
		t.Fatalf("no change batch in %q", output)
	}
	var changeBatch struct {
		Changes []struct {
			Action            string
			ResourceRecordSet struct {
				Name            string
				Type            string
				TTL             int
				ResourceRecords []struct{ Value string }
			}
		}
	}
	if err := json.Unmarshal([]byte(changeBatchJson), &changeBatch); err != nil {
		t.Fatal(err)
	}
	if len(changeBatch.Changes) != 2 || changeBatch.Changes[1].ResourceRecordSet.Name != "connect.ech-test.example." ||
		changeBatch.Changes[0].ResourceRecordSet.Type != "HTTPS" || changeBatch.Changes[0].Action != "UPSERT" ||
		changeBatch.Changes[0].ResourceRecordSet.ResourceRecords[0].Value != `1 . ech="`+encoded+`"` {
		t.Fatalf("change batch %+v", changeBatch)
	}

	output, err = runTestCommand(t, nil, "bundle", "--file="+path, "--space-host=space.ech-test.example")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, `"space.ech-test.example": "`+encoded+`",`) {
		t.Fatalf("bundle %q", output)
	}
	if _, err := connect.DecodeEchConfigList(encoded); err != nil {
		t.Fatal(err)
	}
}

// A synthetic authority and a leaf it issues for each name.
func newTestAuthority(t *testing.T, names ...string) (*x509.CertPool, map[string][]byte, map[string][]byte) {
	t.Helper()
	now := time.Now()
	authorityKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authorityTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "echctl test authority"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	authorityDer, err := x509.CreateCertificate(rand.Reader, authorityTemplate, authorityTemplate, &authorityKey.PublicKey, authorityKey)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := x509.ParseCertificate(authorityDer)
	if err != nil {
		t.Fatal(err)
	}
	certificatePems := map[string][]byte{}
	keyPems := map[string][]byte{}
	for i, name := range names {
		leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leafDer, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
			SerialNumber: big.NewInt(int64(2 + i)),
			Subject:      pkix.Name{CommonName: name},
			DNSNames:     []string{name},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}, authority, &leafKey.PublicKey, authorityKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDer, err := x509.MarshalPKCS8PrivateKey(leafKey)
		if err != nil {
			t.Fatal(err)
		}
		certificatePems[name] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDer})
		keyPems[name] = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDer})
	}
	roots := x509.NewCertPool()
	roots.AddCert(authority)
	return roots, certificatePems, keyPems
}

// A probe of a local edge that serves the file's keys reports the key it
// accepted, before it is advertised as after; a probe with a config the edge
// can't open reports what the edge advertises instead.
func TestProbeReportsWhatTheEdgeDid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ech.yml")
	if _, err := runTestCommand(t, nil, "generate", "--file="+path, "--public-name="+testPublicName); err != nil {
		t.Fatal(err)
	}
	contents := testKeyFile(t, path)
	edgeName := "api.ech-test.example"
	roots, certificatePems, keyPems := newTestAuthority(t, edgeName, testPublicName)
	keySet, err := nginx.NewEchKeySet(contents, map[string][]byte{testPublicName: certificatePems[testPublicName]}, map[string][]byte{testPublicName: keyPems[testPublicName]})
	if err != nil {
		t.Fatal(err)
	}
	edgeCertificate, err := tls.X509KeyPair(certificatePems[edgeName], keyPems[edgeName])
	if err != nil {
		t.Fatal(err)
	}
	publicCertificate, err := tls.X509KeyPair(certificatePems[testPublicName], keyPems[testPublicName])
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	keys := []tls.EncryptedClientHelloKey{}
	for _, key := range contents.Keys {
		keys = append(keys, tls.EncryptedClientHelloKey{Config: key.Config.Raw, PrivateKey: key.PrivateKey, SendAsRetry: true})
	}
	tlsListener := tls.NewListener(listener, &tls.Config{
		EncryptedClientHelloKeys: keys,
		NextProtos:               []string{"h2", "http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if hello.ServerName == testPublicName {
				return &publicCertificate, nil
			}
			return &edgeCertificate, nil
		},
	})
	go func() {
		for {
			conn, err := tlsListener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				conn.(*tls.Conn).Handshake()
				conn.Read(make([]byte, 1))
			}()
		}
	}()
	if keySet.EncodedConfigList() != "" {
		t.Fatal("a new key was advertised before publish")
	}

	output, err := runTestCommand(t, roots, "probe", "--file="+path, "--address="+listener.Addr().String(), "--server-name="+edgeName)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "accepted: ech true for "+edgeName) {
		t.Fatalf("probe %q", output)
	}

	staleConfig, _, err := connect.GenerateEchKey(contents.Keys[0].Config.ConfigId+1, testPublicName, 32)
	if err != nil {
		t.Fatal(err)
	}
	staleList, err := connect.MarshalEchConfigList([][]byte{staleConfig})
	if err != nil {
		t.Fatal(err)
	}
	output, err = runTestCommand(t, roots, "probe", "--config-list="+connect.EncodeEchConfigList(staleList), "--address="+listener.Addr().String(), "--server-name="+edgeName)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "rejected; the edge advertises "+strconv.Itoa(int(contents.Keys[0].Config.ConfigId))+" ("+testPublicName+")") {
		t.Fatalf("stale probe %q", output)
	}
}

// A synthetic authority's leaf for name, valid from notBefore to notAfter,
// as PEM: the leaf then the authority, as lego's chain is, and its key.
func newTestCertificatePair(t *testing.T, name string, notBefore time.Time, notAfter time.Time) ([]byte, []byte) {
	t.Helper()
	authorityKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authorityTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "echctl test issuer"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	authorityDer, err := x509.CreateCertificate(rand.Reader, authorityTemplate, authorityTemplate, &authorityKey.PublicKey, authorityKey)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := x509.ParseCertificate(authorityDer)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafDer, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, authority, &leafKey.PublicKey, authorityKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDer, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDer}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: authorityDer})...)
	return pemBytes, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDer})
}

// Writes a pair as `warpctl certs issue --names=<name>` leaves it in
// all/tls.pending: <tree>/<version>/<name>/<name>.pem and .key.
func writeTestPendingPair(t *testing.T, tree string, version string, name string, pemBytes []byte, keyBytes []byte) {
	t.Helper()
	dir := filepath.Join(tree, version, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".pem"), pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".key"), keyBytes, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Fails unless the file at path has mode perm.
func assertMode(t *testing.T, path string, perm os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != perm {
		t.Fatalf("%s has mode %v, want %v", path, info.Mode().Perm(), perm)
	}
}

// The first generate creates the key file, and the vault folder it sits in,
// create-only: the folder 0700, the file 0600. A file another run created
// is never written over by a create, which fails and leaves it as it was.
func TestGenerateCreatesTheKeyFileCreateOnly(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "main", "ech")
	path := filepath.Join(folder, "ech.yml")
	output, err := runTestCommand(t, nil, "generate", "--file="+path, "--public-name="+testPublicName)
	if err != nil {
		t.Fatalf("generate into a missing folder: %v", err)
	}
	if !strings.Contains(output, "created "+path) {
		t.Fatalf("generate %q", output)
	}
	assertNoPrivateKey(t, path, output)
	assertMode(t, folder, 0o700)
	assertMode(t, path, 0o600)
	if contents := testKeyFile(t, path); len(contents.Keys) != 1 {
		t.Fatalf("created with %d keys", len(contents.Keys))
	}

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := createPrivateFile(path, []byte("public_names: []\n")); err == nil {
		t.Fatal("a create wrote over an existing key file")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("a refused create changed the key file")
	}
}

// certificate copies the public name's pair beside the key file, where the
// front looks first: from a tls.pending tree it takes the pair valid
// longest that covers the name, create-only and 0600, and prints no key. A
// renewal replaces the pair only with one valid longer; a name the file
// does not list, or a tree with no usable pair, is refused.
func TestCertificateCopiesThePublicNamePair(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	folder := filepath.Join(t.TempDir(), "ech")
	path := filepath.Join(folder, "ech.yml")
	if _, err := runTestCommand(t, nil, "generate", "--file="+path, "--public-name="+testPublicName); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(t.TempDir(), "tls.pending")
	shortPem, shortKey := newTestCertificatePair(t, testPublicName, now.Add(-time.Hour), now.Add(30*24*time.Hour))
	longPem, longKey := newTestCertificatePair(t, testPublicName, now.Add(-time.Hour), now.Add(90*24*time.Hour))
	otherPem, otherKey := newTestCertificatePair(t, "other.ech-test.example", now.Add(-time.Hour), now.Add(120*24*time.Hour))
	writeTestPendingPair(t, pending, "2026.11.30", testPublicName, shortPem, shortKey)
	writeTestPendingPair(t, pending, "2026.12.1", testPublicName, longPem, longKey)
	// a pair under the name's folder that covers another name is refused
	writeTestPendingPair(t, pending, "2026.12.2", testPublicName, otherPem, otherKey)

	output, err := runTestCommand(t, nil, "certificate", "--file="+path, "--public-name="+testPublicName, "--from="+pending)
	if err != nil {
		t.Fatal(err)
	}
	pemPath := filepath.Join(folder, testPublicName+".pem")
	keyPath := filepath.Join(folder, testPublicName+".key")
	for _, copied := range []struct {
		path string
		want []byte
	}{
		{path: pemPath, want: longPem},
		{path: keyPath, want: longKey},
	} {
		got, err := os.ReadFile(copied.path)
		if err != nil || !bytes.Equal(got, copied.want) {
			t.Fatalf("%s is not the pair valid longest: %v", copied.path, err)
		}
		assertMode(t, copied.path, 0o600)
	}
	if strings.Contains(output, "PRIVATE KEY") || !strings.Contains(output, "2026.12.1") {
		t.Fatalf("certificate %q", output)
	}

	if _, err := runTestCommand(t, nil, "certificate", "--file="+path, "--public-name="+testPublicName, "--from="+pending); err == nil {
		t.Fatal("a pair valid no longer replaced the copy")
	}
	renewedPem, renewedKey := newTestCertificatePair(t, testPublicName, now.Add(-time.Hour), now.Add(150*24*time.Hour))
	writeTestPendingPair(t, pending, "2027.1.30", testPublicName, renewedPem, renewedKey)
	if output, err := runTestCommand(t, nil, "certificate", "--file="+path, "--public-name="+testPublicName, "--from="+pending); err != nil || !strings.Contains(output, "replaced") {
		t.Fatalf("a renewal: %q, %v", output, err)
	}
	if got, err := os.ReadFile(keyPath); err != nil || !bytes.Equal(got, renewedKey) {
		t.Fatalf("the renewal did not replace the key: %v", err)
	}
	assertMode(t, pemPath, 0o600)

	if _, err := runTestCommand(t, nil, "certificate", "--file="+path, "--public-name=other.ech-test.example", "--from="+pending); err == nil {
		t.Fatal("a pair for a name the file does not list was copied")
	}
	if _, err := runTestCommand(t, nil, "certificate", "--file="+path, "--public-name="+testPublicName, "--from="+t.TempDir()); err == nil {
		t.Fatal("a folder with no pair was taken")
	}
}

// check loads a vault's key file and certificates as a front of the env
// starts from them: the pair beside the file, else a tls/ pair covering the
// name, and it reports what would fail connect's start. A vault without the
// file serves no ECH, which is no error. It prints no private key.
func TestCheckLoadsTheVaultAsTheFrontStarts(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	vault := t.TempDir()
	output, err := runTestCommand(t, nil, "check", "--vault="+vault, "--env=main")
	if err != nil || !strings.Contains(output, "serve no ECH") {
		t.Fatalf("a vault without the key file: %q, %v", output, err)
	}

	path := filepath.Join(vault, "main", "ech", "ech.yml")
	if _, err := runTestCommand(t, nil, "generate", "--file="+path, "--public-name="+testPublicName); err != nil {
		t.Fatal(err)
	}
	if _, err := runTestCommand(t, nil, "check", "--vault="+vault, "--env=main"); err == nil || !strings.Contains(err.Error(), "would fail to start") {
		t.Fatalf("a public name without a certificate: %v, want the start's failure", err)
	}

	// a tls/ pair covering the name, a wildcard over its domain
	wildcardPem, wildcardKey := newTestCertificatePair(t, "*.ech-test.example", now.Add(-time.Hour), now.Add(60*24*time.Hour))
	writeTestPendingPair(t, filepath.Join(vault, "all", "tls"), "2026.11.30", "star.ech-test.example", wildcardPem, wildcardKey)
	output, err = runTestCommand(t, nil, "check", "--vault="+vault, "--env=main")
	if err != nil || !strings.Contains(output, "certificate the tls/ tree's pair") || !strings.Contains(output, "ok: a front of main starts with 1 keys, 0 advertised") {
		t.Fatalf("with a tls/ wildcard: %q, %v", output, err)
	}

	// the pair beside the file comes first, and one lapsing soon is flagged
	soonPem, soonKey := newTestCertificatePair(t, testPublicName, now.Add(-time.Hour), now.Add(10*24*time.Hour))
	for name, fileBytes := range map[string][]byte{testPublicName + ".pem": soonPem, testPublicName + ".key": soonKey} {
		if err := os.WriteFile(filepath.Join(vault, "main", "ech", name), fileBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	output, err = runTestCommand(t, nil, "check", "--vault="+vault, "--env=main")
	if err != nil || !strings.Contains(output, "certificate "+filepath.Join(vault, "main", "ech", testPublicName+".pem")) || !strings.Contains(output, "warning: under 21 days") {
		t.Fatalf("with the pair beside the file: %q, %v", output, err)
	}
	assertNoPrivateKey(t, path, output)
	if strings.Contains(output, "PRIVATE KEY") {
		t.Fatal("check printed a certificate key")
	}
	if _, err := runTestCommand(t, nil, "check", "--vault="+vault, "--env=../main"); err == nil {
		t.Fatal("an env outside the vault was taken")
	}
}

// A rotation needs no config id: publish --newest advertises the key
// created last and accepts the rest, and retire --older then removes every
// key accepted only that is older than the advertised one, keeping a newer
// one. retire --all, the rollback, removes every key and keeps the public
// name. Each refuses what it can't decide: no advertised key, no older key,
// or two selectors at once.
func TestRotationByNewestAndOlder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ech.yml")
	clock := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	run := func(args ...string) (string, error) {
		var output bytes.Buffer
		err := runCommand(context.Background(), args, &output, commandDependencies{
			now:   func() time.Time { return clock },
			roots: func() (*x509.CertPool, error) { return nil, nil },
		})
		return output.String(), err
	}
	if _, err := run("generate", "--file="+path, "--public-name="+testPublicName); err != nil {
		t.Fatal(err)
	}
	if _, err := run("retire", "--file="+path, "--older"); err == nil {
		t.Fatal("retire --older ran with no advertised key")
	}
	if _, err := run("publish", "--file="+path, "--newest"); err != nil {
		t.Fatal(err)
	}
	first := testKeyFile(t, path).Keys[0].Config.ConfigId

	// a month later: the next key, accepted only, then advertised
	clock = clock.Add(30 * 24 * time.Hour)
	if _, err := run("generate", "--file="+path, "--public-name="+testPublicName); err != nil {
		t.Fatal(err)
	}
	if _, err := run("retire", "--file="+path, "--older"); err == nil {
		t.Fatal("retire --older removed a key newer than the advertised one")
	}
	if _, err := run("publish", "--file="+path, "--newest", "--config-id=1"); err == nil {
		t.Fatal("publish took both selectors")
	}
	output, err := run("publish", "--file="+path, "--newest")
	if err != nil {
		t.Fatal(err)
	}
	contents := testKeyFile(t, path)
	second := contents.Keys[1].Config.ConfigId
	if contents.Keys[0].Retry || !contents.Keys[1].Retry || !strings.Contains(output, "key "+strconv.Itoa(int(second))+" is the advertised key") {
		t.Fatalf("after publish --newest: %+v, %q", contents.Keys, output)
	}

	// the following rotation's key exists before the overlap ends; only the
	// first key goes
	clock = clock.Add(7 * 24 * time.Hour)
	if _, err := run("generate", "--file="+path, "--public-name="+testPublicName); err != nil {
		t.Fatal(err)
	}
	output, err = run("retire", "--file="+path, "--older")
	if err != nil {
		t.Fatal(err)
	}
	contents = testKeyFile(t, path)
	if len(contents.Keys) != 2 || contents.Keys[0].Config.ConfigId != second || !contents.Keys[0].Retry || contents.Keys[1].Retry || output != "keys "+strconv.Itoa(int(first))+" removed\n" {
		t.Fatalf("after retire --older: %+v, %q", contents.Keys, output)
	}
	assertNoPrivateKey(t, path, output)

	// the rollback: every key goes, the advertised one included, and the
	// public name stays, so the fronts still answer it
	if _, err := run("retire", "--file="+path, "--all", "--older"); err == nil {
		t.Fatal("retire took two selectors")
	}
	if _, err := run("retire", "--file="+path, "--all"); err != nil {
		t.Fatal(err)
	}
	contents = testKeyFile(t, path)
	if len(contents.Keys) != 0 || len(contents.PublicNames) != 1 || contents.PublicNames[0] != testPublicName {
		t.Fatalf("after retire --all: %+v", contents)
	}
}

// A local edge that holds the keys of the file at path as a front does,
// every one advertised, and serves edgeName with the public name's
// certificate for a rejection. Returns its address and the roots that verify
// it.
func startTestProbeEdge(t *testing.T, path string, edgeName string) (string, *x509.CertPool) {
	t.Helper()
	contents := testKeyFile(t, path)
	roots, certificatePems, keyPems := newTestAuthority(t, edgeName, testPublicName)
	edgeCertificate, err := tls.X509KeyPair(certificatePems[edgeName], keyPems[edgeName])
	if err != nil {
		t.Fatal(err)
	}
	publicCertificate, err := tls.X509KeyPair(certificatePems[testPublicName], keyPems[testPublicName])
	if err != nil {
		t.Fatal(err)
	}
	keys := []tls.EncryptedClientHelloKey{}
	for _, key := range contents.Keys {
		keys = append(keys, tls.EncryptedClientHelloKey{Config: key.Config.Raw, PrivateKey: key.PrivateKey, SendAsRetry: true})
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	tlsListener := tls.NewListener(listener, &tls.Config{
		EncryptedClientHelloKeys: keys,
		NextProtos:               []string{"h2", "http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if hello.ServerName == testPublicName {
				return &publicCertificate, nil
			}
			return &edgeCertificate, nil
		},
	})
	go func() {
		for {
			conn, err := tlsListener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				conn.(*tls.Conn).Handshake()
				conn.Read(make([]byte, 1))
			}()
		}
	}()
	return listener.Addr().String(), roots
}

// generate makes a key of the hybrid kem MLKEM768-X25519 (0x647a), the kem
// of the edge's keys, and says so, as status does; --kem=x25519 makes an
// X25519 key, the way back, and any other kem is refused with the file
// unchanged.
func TestGenerateMakesHybridKeysAndX25519OnRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ech.yml")
	output, err := runTestCommand(t, nil, "generate", "--file="+path, "--public-name="+testPublicName)
	if err != nil {
		t.Fatal(err)
	}
	contents := testKeyFile(t, path)
	if len(contents.Keys) != 1 || contents.Keys[0].Config.KemId != 0x647a || len(contents.Keys[0].Config.PublicKey) != 1216 {
		t.Fatalf("generate made kem %#04x with a %d byte public key, want MLKEM768-X25519 (0x647a) with 1216 bytes", contents.Keys[0].Config.KemId, len(contents.Keys[0].Config.PublicKey))
	}
	if !strings.Contains(output, "kem 0x647a (mlkem768x25519)") {
		t.Fatalf("generate %q does not name the kem", output)
	}
	assertNoPrivateKey(t, path, output)

	output, err = runTestCommand(t, nil, "generate", "--file="+path, "--public-name="+testPublicName, "--kem=x25519")
	if err != nil {
		t.Fatal(err)
	}
	contents = testKeyFile(t, path)
	if len(contents.Keys) != 2 || contents.Keys[1].Config.KemId != 0x0020 || len(contents.Keys[1].Config.PublicKey) != 32 || !strings.Contains(output, "kem 0x0020 (x25519)") {
		t.Fatalf("generate --kem=x25519 made %+v: %q", contents.Keys[1].Config, output)
	}
	assertNoPrivateKey(t, path, output)

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, kem := range []string{"p256", "mlkem768", "0x647a", ""} {
		if _, err := runTestCommand(t, nil, "generate", "--file="+path, "--public-name="+testPublicName, "--kem="+kem); err == nil {
			t.Fatalf("generate --kem=%q made a key", kem)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("a refused generate changed the file: %v", err)
	}

	output, err = runTestCommand(t, nil, "status", "--file="+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range contents.Keys {
		want := fmt.Sprintf("key %d: %s, accepted only, created 2026-12-01T10:00:00Z, kem %#04x (%s)", key.Config.ConfigId, testPublicName, key.Config.KemId, map[uint16]string{0x647a: "mlkem768x25519", 0x0020: "x25519"}[key.Config.KemId])
		if !strings.Contains(output, want) {
			t.Fatalf("status %q, want %q", output, want)
		}
	}
}

// The edge's switch from an X25519 key to the hybrid kem is a rotation:
// generate adds the hybrid key, accepted only; probe --newest offers that
// key, where a probe of the whole file offers the X25519 key, listed first,
// which Go's client picks; publish --newest advertises the hybrid key and
// retire --older removes the X25519 one, leaving a file the front loads with
// the hybrid key alone. An X25519 key never advertised, as the first keys of
// 2026-12-07 were, can go at once instead: retire --all, then generate.
func TestKemSwitchFromX25519IsARotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ech.yml")
	clock := time.Date(2026, 12, 7, 17, 0, 0, 0, time.UTC)
	run := func(roots *x509.CertPool, args ...string) string {
		t.Helper()
		var output bytes.Buffer
		err := runCommand(context.Background(), args, &output, commandDependencies{
			now:   func() time.Time { return clock },
			roots: func() (*x509.CertPool, error) { return roots, nil },
		})
		if err != nil {
			t.Fatalf("%s: %v", args[0], err)
		}
		return output.String()
	}
	run(nil, "generate", "--file="+path, "--public-name="+testPublicName, "--kem=x25519")
	x25519Id := testKeyFile(t, path).Keys[0].Config.ConfigId
	clock = clock.Add(2 * 24 * time.Hour)
	run(nil, "generate", "--file="+path, "--public-name="+testPublicName)
	contents := testKeyFile(t, path)
	hybridId := contents.Keys[1].Config.ConfigId
	if contents.Keys[0].Config.KemId != 0x0020 || contents.Keys[1].Config.KemId != 0x647a || contents.Keys[0].Retry || contents.Keys[1].Retry {
		t.Fatalf("after generate: %+v", contents.Keys)
	}

	edgeName := "api.ech-test.example"
	address, roots := startTestProbeEdge(t, path, edgeName)
	output := run(roots, "probe", "--file="+path, "--newest", "--address="+address, "--server-name="+edgeName)
	if !strings.Contains(output, fmt.Sprintf("offering key %d (%s), kem 0x647a (mlkem768x25519)", hybridId, testPublicName)) || !strings.Contains(output, "accepted: ech true for "+edgeName) {
		t.Fatalf("probe --newest %q, want the hybrid key accepted", output)
	}
	output = run(roots, "probe", "--file="+path, "--config-id="+strconv.Itoa(int(x25519Id)), "--address="+address, "--server-name="+edgeName)
	if !strings.Contains(output, fmt.Sprintf("offering key %d (%s), kem 0x0020 (x25519)", x25519Id, testPublicName)) || !strings.Contains(output, "accepted: ech true for "+edgeName) {
		t.Fatalf("probe --config-id %q, want the X25519 key accepted", output)
	}
	if output := run(roots, "probe", "--file="+path, "--address="+address, "--server-name="+edgeName); !strings.Contains(output, fmt.Sprintf("offering key %d ", x25519Id)) {
		t.Fatalf("probe of the whole file %q, want the first key offered", output)
	}
	if _, err := runTestCommand(t, roots, "probe", "--file="+path, "--newest", "--config-id=1", "--address="+address, "--server-name="+edgeName); err == nil {
		t.Fatal("probe took both selectors")
	}

	run(nil, "publish", "--file="+path, "--newest")
	output = run(nil, "retire", "--file="+path, "--older")
	contents = testKeyFile(t, path)
	if len(contents.Keys) != 1 || contents.Keys[0].Config.ConfigId != hybridId || contents.Keys[0].Config.KemId != 0x647a || !contents.Keys[0].Retry || output != fmt.Sprintf("keys %d removed\n", x25519Id) {
		t.Fatalf("after publish --newest and retire --older: %+v, %q", contents.Keys, output)
	}

	// a never advertised X25519 key goes at once
	path = filepath.Join(t.TempDir(), "ech.yml")
	run(nil, "generate", "--file="+path, "--public-name="+testPublicName, "--kem=x25519")
	run(nil, "retire", "--file="+path, "--all")
	run(nil, "generate", "--file="+path, "--public-name="+testPublicName)
	contents = testKeyFile(t, path)
	if len(contents.Keys) != 1 || contents.Keys[0].Config.KemId != 0x647a || contents.Keys[0].Retry || len(contents.PublicNames) != 1 {
		t.Fatalf("after retire --all and generate: %+v", contents)
	}
}

// The ECH enclave set (nginx/ech_split.go; sidecar DESIGN-MCP.md §51.10):
// generate into ech/enclave.yml takes no config id of the edge's ech.yml
// beside it, publish --newest --each-kem advertises the newest key of each
// kem, the list offers the hybrid first and X25519 second (Q-AG-21), and
// check loads it as a front does, even with no edge set.
func TestEnclaveSetOffersTheHybridFirstWithItsOwnConfigIds(t *testing.T) {
	vault := t.TempDir()
	edgePath := filepath.Join(vault, "main", "ech", "ech.yml")
	splitPath := filepath.Join(vault, "main", "ech", "enclave.yml")
	output, err := runTestCommand(t, nil, "check", "--vault="+vault, "--env=main")
	if err != nil || !strings.Contains(output, "the ECH split step stays off") {
		t.Fatalf("a vault without either file: %q, %v", output, err)
	}
	for i := 0; i < 3; i += 1 {
		if _, err := runTestCommand(t, nil, "generate", "--file="+edgePath, "--public-name="+testPublicName); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runTestCommand(t, nil, "generate", "--file="+splitPath, "--public-name=mcp.bringyour.com", "--kem=x25519"); err != nil {
		t.Fatal(err)
	}
	if _, err := runTestCommand(t, nil, "publish", "--file="+splitPath, "--newest", "--each-kem"); err == nil || !strings.Contains(err.Error(), "no hybrid key") {
		t.Fatalf("x25519 alone: %v, want the hybrid asked for", err)
	}
	if _, err := runTestCommand(t, nil, "generate", "--file="+splitPath, "--public-name=mcp.bringyour.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := runTestCommand(t, nil, "publish", "--file="+splitPath, "--each-kem"); err == nil {
		t.Fatal("--each-kem without --newest was taken")
	}
	output, err = runTestCommand(t, nil, "publish", "--file="+splitPath, "--newest", "--each-kem")
	if err != nil || !strings.Contains(output, "kem mlkem768x25519, is advertised") || !strings.Contains(output, "kem x25519, is advertised") {
		t.Fatalf("publish --each-kem: %q, %v", output, err)
	}
	assertNoPrivateKey(t, splitPath, output)

	edgeIds := []uint8{}
	for _, key := range testKeyFile(t, edgePath).Keys {
		edgeIds = append(edgeIds, key.Config.ConfigId)
	}
	raw, err := os.ReadFile(splitPath)
	if err != nil {
		t.Fatal(err)
	}
	contents, err := nginx.ParseEchSplitKeyFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range contents.Keys {
		for _, edgeId := range edgeIds {
			if key.Config.ConfigId == edgeId {
				t.Fatalf("enclave key %d takes an edge config id", edgeId)
			}
		}
	}
	keySet, err := nginx.NewEchSplitKeySet(contents)
	if err != nil {
		t.Fatal(err)
	}
	configs, err := connect.ParseEchConfigList(keySet.ConfigList())
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 2 || configs[0].KemId != connect.EchKemMlkem768X25519 || configs[1].KemId != connect.EchKemX25519HkdfSha256 {
		t.Fatal("the enclave list is not the hybrid then x25519")
	}
	output, err = runTestCommand(t, nil, "records", "--file="+splitPath, "--host=mcp.netx.ur.network")
	if err != nil || !strings.Contains(output, keySet.EncodedConfigList()) {
		t.Fatalf("records: %q, %v; want the hybrid-first list", output, err)
	}

	// check: the edge set without a certificate fails as before, so check
	// the enclave set alone
	if err := os.Remove(edgePath); err != nil {
		t.Fatal(err)
	}
	output, err = runTestCommand(t, nil, "check", "--vault="+vault, "--env=main")
	if err != nil || !strings.Contains(output, "enclave set: 2 keys, 2 advertised, for public names mcp.bringyour.com") {
		t.Fatalf("check of the enclave set: %q, %v", output, err)
	}
	assertNoPrivateKey(t, splitPath, output)
}

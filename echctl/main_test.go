package main

// Tests of the key file commands against temporary files, the records and
// the bundle they print, and a probe of a local edge that serves the file's
// keys as the front does (nginx.NewEchKeySet), with a synthetic authority.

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
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server/nginx"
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

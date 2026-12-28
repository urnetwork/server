// `sidecarctl searchsigner keygen` and `certs` (cmd_searchsigner_keys.go): what each writes is what the signer and the
// compute block read, and neither writes over a file.

package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// Runs one command line of the binary: its exit code, its output and its errors.
func runSidecarctlTestLine(args ...string) (int, string, string) {
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	code := sidecarctlCommands.run(args, stdout, stderr)
	return code, stdout.String(), stderr.String()
}

// The keys' file holds two private keys, readable by its owner alone, and the output says their public halves and
// neither key; a second run leaves the first file as it was.
func TestSearchSignerKeygenWritesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "searchsigner-keys.yml")
	code, out, errOut := runSidecarctlTestLine("searchsigner", "keygen", "--out="+path)
	if code != 0 || !strings.Contains(out, "payer: 0x") || !strings.Contains(out, "signer_key: ") {
		t.Fatalf("exit %d, %q %q", code, out, errOut)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the file is %v (%v)", info, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	file := map[string]string{}
	if err := yaml.Unmarshal(data, &file); err != nil || len(file) != 2 || file["payer_key"] == "" || file["signer_key"] == "" {
		t.Fatalf("the file holds %d keys (%v)", len(file), err)
	}
	for name, key := range file {
		if strings.Contains(out, key) {
			t.Fatalf("the output holds %s", name)
		}
	}
	if code, _, errOut := runSidecarctlTestLine("searchsigner", "keygen", "--out="+path); code != 1 || !strings.Contains(errOut, "never writes over a file") {
		t.Fatalf("a second run: exit %d, %q", code, errOut)
	}
	if again, err := os.ReadFile(path); err != nil || !bytes.Equal(again, data) {
		t.Fatalf("a second run changed the file (%v)", err)
	}
	if code, _, _ := runSidecarctlTestLine("searchsigner", "keygen"); code != 2 {
		t.Fatalf("no --out: exit %d", code)
	}
}

// The mapping of one of certs' files.
type searchSignerCertTestFile struct {
	Urls        []string `yaml:"urls"`
	Certificate string   `yaml:"certificate"`
	Key         string   `yaml:"key"`
	Ca          string   `yaml:"ca"`
}

// A certificate file as the signer's or the compute block's host reads it: its fields, its key pair, and its CA alone in a
// pool.
func readSearchSignerCertTestFile(t *testing.T, path string) (*searchSignerCertTestFile, tls.Certificate, *x509.CertPool) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	file := &searchSignerCertTestFile{}
	if err := yaml.Unmarshal(data, file); err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(file.Certificate), []byte(file.Key))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(file.Ca)) {
		t.Fatal("the file holds no ca")
	}
	return file, pair, pool
}

// A listener with the server's file takes the client's file and nobody else: not a caller with no certificate, nor one
// that shows the server's own.
func TestSearchSignerCertsServeEachOther(t *testing.T) {
	folder := t.TempDir()
	serverPath := filepath.Join(folder, "searchsigner-server.yml")
	clientPath := filepath.Join(folder, "compute-searchsigner-client.yml")
	code, out, errOut := runSidecarctlTestLine("searchsigner", "certs", "--name=127.0.0.1", "--name=signer-2.example",
		"--url=https://127.0.0.1:9443", "--url=https://signer-2.example:9443", "--server-out="+serverPath, "--client-out="+clientPath)
	if code != 0 || !strings.Contains(out, time.Now().UTC().Add(searchSignerCertLife).Format("2006")) {
		t.Fatalf("exit %d, %q %q", code, out, errOut)
	}
	serverFile, serverPair, serverCas := readSearchSignerCertTestFile(t, serverPath)
	clientFile, clientPair, clientCas := readSearchSignerCertTestFile(t, clientPath)
	if len(serverFile.Urls) != 0 || strings.Join(clientFile.Urls, " ") != "https://127.0.0.1:9443 https://signer-2.example:9443" || serverFile.Key == clientFile.Key {
		t.Fatalf("the files name %v and %v", serverFile.Urls, clientFile.Urls)
	}
	if err := func() error {
		leaf, err := x509.ParseCertificate(serverPair.Certificate[0])
		if err != nil {
			return err
		}
		return leaf.VerifyHostname("signer-2.example")
	}(); err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "signer")
	})}}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{serverPair}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: serverCas, MinVersion: tls.VersionTLS13}
	server.StartTLS()
	defer server.Close()
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	ask := func(certificates []tls.Certificate) error {
		client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{Certificates: certificates, RootCAs: clientCas, MinVersion: tls.VersionTLS13}}}
		defer client.CloseIdleConnections()
		response, err := client.Get(base.String())
		if err != nil {
			return err
		}
		defer response.Body.Close()
		_, err = io.ReadAll(response.Body)
		return err
	}
	if err := ask([]tls.Certificate{clientPair}); err != nil {
		t.Fatalf("the compute block was refused: %v", err)
	}
	if err := ask(nil); err == nil {
		t.Fatal("a caller with no certificate was served")
	}
	if err := ask([]tls.Certificate{serverPair}); err == nil {
		t.Fatal("a caller with the signer's own certificate was served")
	}
}

// A line whose certificate no client could use, or that names one file twice, writes nothing.
func TestSearchSignerCertsRefuse(t *testing.T) {
	folder := t.TempDir()
	serverOut := "--server-out=" + filepath.Join(folder, "server.yml")
	clientOut := "--client-out=" + filepath.Join(folder, "client.yml")
	for _, c := range []struct {
		title string
		args  []string
		says  string
	}{
		{title: "no name", args: []string{"--url=https://a.example:9443", serverOut, clientOut}, says: "--name"},
		{title: "no url", args: []string{"--name=a.example", serverOut, clientOut}, says: "--url"},
		{title: "a url of another host", args: []string{"--name=a.example", "--url=https://b.example:9443", serverOut, clientOut}, says: "no --name covers"},
		{title: "a url without a port", args: []string{"--name=a.example", "--url=https://a.example", serverOut, clientOut}, says: "https://<host>:<port>"},
		{title: "a plain url", args: []string{"--name=a.example", "--url=http://a.example:9443", serverOut, clientOut}, says: "https://<host>:<port>"},
		{title: "a name with a port", args: []string{"--name=a.example:9443", "--url=https://a.example:9443", serverOut, clientOut}, says: "no address or DNS name"},
		{title: "one file for both", args: []string{"--name=a.example", "--url=https://a.example:9443", serverOut, "--client-out=" + filepath.Join(folder, "server.yml")}, says: "one file"},
	} {
		code, _, errOut := runSidecarctlTestLine(append([]string{"searchsigner", "certs"}, c.args...)...)
		if code != 2 || !strings.Contains(errOut, c.says) {
			t.Errorf("%s: exit %d, %q", c.title, code, errOut)
		}
	}
	entries, err := os.ReadDir(folder)
	if err != nil || len(entries) != 0 {
		t.Fatalf("the refusals left %d files (%v)", len(entries), err)
	}
}

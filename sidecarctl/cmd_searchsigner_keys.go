// `sidecarctl searchsigner keygen` and `sidecarctl searchsigner certs`: the search signer's own files that no seller or
// console gives, made on the machine of the person who installs them (xops' COMPUTE-OPERATIONS.md, "The search signer's
// hosts").
//
//   - keygen draws the key that pays for searches and the key devices seal payees to, writes both as
//     searchsigner-keys.yml, and prints what the signed policy's search line says of them: the payer's address and the
//     signer's public key. Whoever holds the file can spend what the payer holds, so it goes to the signer's hosts alone.
//   - certs makes the pair of certificates by which the compute block and the signer know each other: the listener's, for
//     every host of the signer at once (searchsigner-server.yml), and the block's client's with the signer's URLs
//     (compute-searchsigner-client.yml). Both come from an authority made for this run, whose key is never written: a new
//     pair is this command again, then both files installed, the signer's first.
//
// Neither reaches an env, a network or a vault. Each writes every file or none, readable by its owner alone, and never
// over a file that exists.

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/searchsigner"
)

// The commands' registration. It is the only change to the binary they need.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "searchsigner keygen",
		usage:   "--out=<searchsigner-keys.yml>",
		summary: "Make the search signer's two keys as its vault file, and print the payer's address and the signer's public key for the signed policy.",
		run:     runSearchSignerKeygen,
	})
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "searchsigner certs",
		usage:   "--name=<address or DNS name of a signer host> [--name=...] --url=https://<host>:<port> [--url=...] --server-out=<searchsigner-server.yml> --client-out=<compute-searchsigner-client.yml>",
		summary: "Make the certificates by which the compute block and the search signer know each other, as each side's vault file.",
		run:     runSearchSignerCerts,
	})
}

// The mode of the files made: their owner alone may read them.
const searchSignerFileMode os.FileMode = 0o600

// How long the certificates stand: about two years, so that a run each year leaves a year's room.
const searchSignerCertLife = 2 * 365 * 24 * time.Hour

// A flag that may stand more than once.
type sidecarctlListFlag []string

// The values given so far, as flag.Value shows them.
func (self *sidecarctlListFlag) String() string {
	return strings.Join(*self, ",")
}

// Another value, for each time the flag stands on the line.
func (self *sidecarctlListFlag) Set(value string) error {
	*self = append(*self, value)
	return nil
}

// A flag's file, as a usage error where it names none or another flag.
func checkSidecarctlFileFlag(flagName string, path string) error {
	if path == "" {
		return sidecarctlUsageErrorf("%s names no file", flagName)
	}
	if strings.HasPrefix(path, "-") {
		return sidecarctlUsageErrorf("%s=%q looks like a flag; name a file beginning with - as ./%s", flagName, path, path)
	}
	return nil
}

// `sidecarctl searchsigner keygen`.
func runSearchSignerKeygen(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("searchsigner keygen", flag.ContinueOnError)
	outFlag := flags.String("out", "", "")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return sidecarctlUsageErrorf("takes flags only, each value after an =, as --out=<file>; got %q", positionals)
	}
	if err := checkSidecarctlFileFlag("--out", *outFlag); err != nil {
		return err
	}
	keys, err := searchsigner.NewSearchSignerKeys()
	if err != nil {
		return fmt.Errorf("nothing was written: %w", err)
	}
	if err := writeSidecarctlKeyFiles([]*abuseMailboxKeygenFile{{flagName: "--out", path: *outFlag, data: keys.File}}, searchSignerFileMode); err != nil {
		return err
	}
	fmt.Fprintf(out, "wrote %s, readable by its owner alone: whoever holds it can spend what the payer holds\n", *outFlag)
	fmt.Fprintf(out, "for the signed policy's search line:\n")
	fmt.Fprintf(out, "  payer: %s\n", keys.Payer.Hex())
	fmt.Fprintf(out, "  signer_key: %s\n", keys.SignerPublicKeyHex)
	fmt.Fprintf(out, "the payer in the form wallets show, for Coinbase's allowlist: %s\n", keys.Payer.ChecksumHex())
	fmt.Fprintf(out, "place the file in the vault as %s for the signer's hosts alone, never for the compute block\n", searchsigner.SearchSignerKeysFileName)
	return nil
}

// Both files of a run of certs, and when their certificates end.
type searchSignerCertFiles struct {
	server   []byte
	client   []byte
	notAfter time.Time
}

// `sidecarctl searchsigner certs`.
func runSearchSignerCerts(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("searchsigner certs", flag.ContinueOnError)
	names := &sidecarctlListFlag{}
	urls := &sidecarctlListFlag{}
	flags.Var(names, "name", "")
	flags.Var(urls, "url", "")
	serverOutFlag := flags.String("server-out", "", "")
	clientOutFlag := flags.String("client-out", "", "")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return sidecarctlUsageErrorf("takes flags only, each value after an =, as --name=<address>; got %q", positionals)
	}
	if err := checkSidecarctlFileFlag("--server-out", *serverOutFlag); err != nil {
		return err
	}
	if err := checkSidecarctlFileFlag("--client-out", *clientOutFlag); err != nil {
		return err
	}
	serverAbsPath, err := filepath.Abs(*serverOutFlag)
	if err != nil {
		return err
	}
	clientAbsPath, err := filepath.Abs(*clientOutFlag)
	if err != nil {
		return err
	}
	if serverAbsPath == clientAbsPath {
		return sidecarctlUsageErrorf("--server-out and --client-out name one file, and neither side holds the other's key")
	}
	if err := checkSearchSignerCertHosts(*names, *urls); err != nil {
		return err
	}
	files, err := newSearchSignerCertFiles(*names, *urls, time.Now())
	if err != nil {
		return fmt.Errorf("nothing was written: %w", err)
	}
	if err := writeSidecarctlKeyFiles([]*abuseMailboxKeygenFile{
		{flagName: "--server-out", path: *serverOutFlag, data: files.server},
		{flagName: "--client-out", path: *clientOutFlag, data: files.client},
	}, searchSignerFileMode); err != nil {
		return err
	}
	fmt.Fprintf(out, "wrote %s, readable by its owner alone: the vault's %s, for the signer's hosts\n", *serverOutFlag, searchsigner.SearchSignerServerFileName)
	fmt.Fprintf(out, "wrote %s, readable by its owner alone: the vault's %s, for the compute block\n", *clientOutFlag, computeservice.ComputeSearchSignerClientFileName)
	fmt.Fprintf(out, "both stand until %s; run this again before then, and install the signer's file first\n", files.notAfter.UTC().Format(time.DateOnly))
	return nil
}

// Refuses hosts the certificate or the client couldn't use: at least one of each, a url https with a host that a name
// covers, since the client checks the certificate against its url's host.
func checkSearchSignerCertHosts(names []string, urls []string) error {
	if len(names) == 0 {
		return sidecarctlUsageErrorf("--name names no host of the signer")
	}
	if len(urls) == 0 {
		return sidecarctlUsageErrorf("--url names no host of the signer")
	}
	for index, name := range names {
		if name == "" || strings.ContainsAny(name, "/:@ ") && net.ParseIP(name) == nil {
			return sidecarctlUsageErrorf("--name=%q is no address or DNS name", name)
		}
		if slices.Contains(names[:index], name) {
			return sidecarctlUsageErrorf("--name=%s stands twice", name)
		}
	}
	for index, value := range urls {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.Port() == "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
			return sidecarctlUsageErrorf("--url=%q is not https://<host>:<port>", value)
		}
		if !slices.Contains(names, parsed.Hostname()) {
			return sidecarctlUsageErrorf("--url=%s names a host that no --name covers, so the client would refuse its certificate", value)
		}
		if slices.Contains(urls[:index], value) {
			return sidecarctlUsageErrorf("--url=%s stands twice", value)
		}
	}
	return nil
}

// A new authority, the two certificates it signs and both sides' files, read back as each side reads them. The
// authority's key ends with the call.
func newSearchSignerCertFiles(names []string, urls []string, now time.Time) (*searchSignerCertFiles, error) {
	notBefore := now.Add(-1 * time.Hour)
	notAfter := now.Add(searchSignerCertLife)
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTemplate := &x509.Certificate{
		Subject:   pkix.Name{CommonName: "search signer authority"},
		NotBefore: notBefore, NotAfter: notAfter,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
	}
	if caTemplate.SerialNumber, err = newSearchSignerCertSerial(); err != nil {
		return nil, err
	}
	caDer, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, caKey.Public(), caKey)
	if err != nil {
		return nil, err
	}
	ca, err := x509.ParseCertificate(caDer)
	if err != nil {
		return nil, err
	}
	caPem := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDer}))
	// one leaf: its certificate and its key, in PEM
	leaf := func(name string, usage x509.ExtKeyUsage, hosts []string) (string, string, error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return "", "", err
		}
		template := &x509.Certificate{
			Subject:   pkix.Name{CommonName: name},
			NotBefore: notBefore, NotAfter: notAfter,
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, BasicConstraintsValid: true,
		}
		if template.SerialNumber, err = newSearchSignerCertSerial(); err != nil {
			return "", "", err
		}
		for _, host := range hosts {
			if address := net.ParseIP(host); address != nil {
				template.IPAddresses = append(template.IPAddresses, address)
			} else {
				template.DNSNames = append(template.DNSNames, host)
			}
		}
		der, err := x509.CreateCertificate(rand.Reader, template, ca, key.Public(), caKey)
		if err != nil {
			return "", "", err
		}
		keyDer, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return "", "", err
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
			string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDer})), nil
	}
	serverCertificate, serverKey, err := leaf("search signer", x509.ExtKeyUsageServerAuth, names)
	if err != nil {
		return nil, err
	}
	clientCertificate, clientKey, err := leaf("compute block", x509.ExtKeyUsageClientAuth, nil)
	if err != nil {
		return nil, err
	}
	if err := checkSearchSignerCertPair(ca, serverCertificate, serverKey, x509.ExtKeyUsageServerAuth, names); err != nil {
		return nil, err
	}
	if err := checkSearchSignerCertPair(ca, clientCertificate, clientKey, x509.ExtKeyUsageClientAuth, nil); err != nil {
		return nil, err
	}
	files := &searchSignerCertFiles{notAfter: notAfter}
	if files.server, err = yaml.Marshal(map[string]any{"certificate": serverCertificate, "key": serverKey, "ca": caPem}); err != nil {
		return nil, err
	}
	if files.client, err = yaml.Marshal(map[string]any{"urls": urls, "certificate": clientCertificate, "key": clientKey, "ca": caPem}); err != nil {
		return nil, err
	}
	return files, nil
}

// A certificate's number: 127 random bits, never zero.
func newSearchSignerCertSerial() (*big.Int, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	return serial.Add(serial, big.NewInt(1)), nil
}

// Whether a certificate and key pair, chain to ca for usage and hold for each host.
func checkSearchSignerCertPair(ca *x509.Certificate, certificate string, key string, usage x509.ExtKeyUsage, hosts []string) error {
	pair, err := tls.X509KeyPair([]byte(certificate), []byte(key))
	if err != nil {
		return errors.New("a certificate does not pair with its key")
	}
	parsed, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	if _, err := parsed.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: parsed.NotBefore.Add(1 * time.Hour), KeyUsages: []x509.ExtKeyUsage{usage}}); err != nil {
		return err
	}
	for _, host := range hosts {
		if err := parsed.VerifyHostname(host); err != nil {
			return err
		}
	}
	return nil
}

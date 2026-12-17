package sitewatch

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A signed InRelease as an apt repository serves it, its signature made up.
const testInRelease = `-----BEGIN PGP SIGNED MESSAGE-----
Hash: SHA512

Origin: Example
Label: Example
Suite: stable
Codename: stable
Date: Wed, 02 Dec 2026 04:25:50 UTC
Architectures: amd64 arm64
Components: main
Description: Example packages
MD5Sum:
 0f9093396f2dbeb0de24ca927ed7e0a9     2394 main/binary-amd64/Packages
SHA256:
 a65ba93f1b406d83083722832b01af8a4840880a06ee7e45af52f2ffa70bcddb     2394 main/binary-amd64/Packages
-----BEGIN PGP SIGNATURE-----

iHUEARYKAB0WIQRleGFtcGxlZXhhbXBsZWV4YW1wbGVleGFtcGxlAAoJEGV4YW1w
bGVleGFtcGxlZXhhbXBsZQ==
=s6sx
-----END PGP SIGNATURE-----
`

// A cleartext-signed release file passes, with or without armor headers,
// with CRLF line ends, and with a codename but no suite.
func TestCheckAptInReleaseAcceptsASignedReleaseFile(t *testing.T) {
	for _, body := range []string{
		testInRelease,
		strings.Replace(testInRelease, "Hash: SHA512\n", "", 1),
		strings.ReplaceAll(testInRelease, "\n", "\r\n"),
		strings.Replace(testInRelease, "Suite: stable\n", "", 1),
		strings.Replace(testInRelease, "-----BEGIN PGP SIGNATURE-----\n", "-----BEGIN PGP SIGNATURE-----\nVersion: Example 1\n", 1),
	} {
		if err := CheckAptInRelease([]byte(body)); err != nil {
			t.Errorf("%q: %s", body, err)
		}
	}
}

// What is not a signed InRelease fails: a plain Release, an HTML page, an
// empty body, one cut off inside its signature or before it, signed text
// that is not a release file, an empty signature, and text after the
// signature.
func TestCheckAptInReleaseRefusesWhatIsNotOne(t *testing.T) {
	unsigned, _, _ := strings.Cut(strings.TrimPrefix(testInRelease, "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\n"), "-----BEGIN PGP SIGNATURE-----")
	for _, c := range []struct {
		name string
		body string
	}{
		{name: "unsigned release", body: unsigned},
		{name: "html page", body: "<!doctype html><html><title>Not Found</title></html>"},
		{name: "empty", body: ""},
		{name: "leading text", body: "\n" + testInRelease},
		{name: "cut inside the signature", body: testInRelease[:strings.Index(testInRelease, "=s6sx")]},
		{name: "cut before the signature", body: testInRelease[:strings.Index(testInRelease, "-----BEGIN PGP SIGNATURE-----")]},
		{name: "no suite or codename", body: strings.Replace(strings.Replace(testInRelease, "Suite: stable\n", "", 1), "Codename: stable\n", "", 1)},
		{name: "no sha256 index", body: strings.Replace(testInRelease, "SHA256:\n", "SHA1:\n", 1)},
		{name: "armor header that is not one", body: strings.Replace(testInRelease, "Hash: SHA512\n", "Hash SHA512\n", 1)},
		{name: "empty signature", body: "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\nSuite: stable\nSHA256:\n x 1 y\n-----BEGIN PGP SIGNATURE-----\n\n-----END PGP SIGNATURE-----\n"},
		{name: "text after the signature", body: testInRelease + "<script></script>\n"},
	} {
		if err := CheckAptInRelease([]byte(c.body)); err == nil {
			t.Errorf("%s passed", c.name)
		}
	}
}

// Every default target is an HTTPS URL on the host it is named for, with a
// status to answer, and the names are unique, since they label the series.
// Exactly one target is checked as an InRelease, and it is one.
func TestDefaultTargetsAreHttpsKeyUrls(t *testing.T) {
	targets := DefaultTargets()
	if len(targets) == 0 {
		t.Fatal("no default targets")
	}
	names := map[string]bool{}
	inReleases := 0
	for _, target := range targets {
		parsed, err := url.Parse(target.Url)
		if err != nil {
			t.Fatalf("%s: %s", target.Name, err)
		}
		if parsed.Scheme != "https" || parsed.Hostname() != target.Name || target.Status != http.StatusOK || names[target.Name] {
			t.Errorf("target %+v", *target)
		}
		names[target.Name] = true
		switch target.Body {
		case BodyCheckAptInRelease:
			inReleases += 1
			if !strings.HasSuffix(parsed.Path, "/InRelease") {
				t.Errorf("%s checks %s as an InRelease", target.Name, target.Url)
			}
		case BodyCheckNone:
		default:
			t.Errorf("%s has body check %q", target.Name, target.Body)
		}
	}
	if inReleases != 1 {
		t.Errorf("%d InRelease targets, want 1", inReleases)
	}
}

// A check's client stops each request at the request timeout and answers a
// redirect as is, on a clone of the transport it is given with keep-alives
// off, leaving that transport as it was.
func TestNewHttpClientAnswersRedirectsAndDialsEachCheck(t *testing.T) {
	transport := &http.Transport{}
	client := NewHttpClient(&CheckSettings{RequestTimeout: 7 * time.Second, MaxBodyBytes: 1}, transport)
	if client.Timeout != 7*time.Second {
		t.Fatalf("timeout = %s", client.Timeout)
	}
	if err := client.CheckRedirect(&http.Request{}, nil); err != http.ErrUseLastResponse {
		t.Fatalf("a redirect is followed: %v", err)
	}
	checkTransport, ok := client.Transport.(*http.Transport)
	if !ok || checkTransport == transport || !checkTransport.DisableKeepAlives || transport.DisableKeepAlives {
		t.Fatalf("transport = %+v, given %+v", client.Transport, transport)
	}
}

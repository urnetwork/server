// Package sitewatch checks the key URL of each of our public sites over HTTPS
// for the taskworker's site watch (taskworker/work/site_watch.go; CLOUDFLARE.md
// G14 in the xops repo). The package knows nothing of where it runs: the watch
// checks every target each run and keeps what this package finds.
//
// A check is one GET of the target's URL, with no redirect followed, within the
// request timeout. It passes when the URL answers the target's status and, for
// the apt repository's InRelease, a body that is a cleartext-signed release
// file. Whatever the outcome, it records the status, how long the exchange
// took, and the expiry of the leaf certificate the site presented, verified or
// not, so a certificate that has expired still says when.
//
// The targets live in code (DefaultTargets): a new site, a moved key URL, or a
// key URL that starts to redirect is a change here first.
//
// The checks run from our own hosts. They catch a site, its vendor or
// Cloudflare failing, not our own network being down: a host that reaches
// nothing cannot push its result either.
package sitewatch

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// The User-Agent of every check, which names the watch to the sites and to
// Cloudflare.
const UserAgent = "urnetwork-site-watch/1"

// What a target's body must be, besides any body at all.
type BodyCheck string

const (
	BodyCheckNone BodyCheck = ""
	// an apt repository's InRelease: a cleartext-signed release file
	// (CheckAptInRelease)
	BodyCheckAptInRelease BodyCheck = "apt_inrelease"
)

// One site's key URL and what it must answer.
type Target struct {
	// the label of the target's series, fixed in code
	Name string
	Url  string
	// the status the URL must answer; a redirect is answered as is, not
	// followed
	Status int
	Body   BodyCheck
}

// The sites the watch checks, from CLOUDFLARE.md G14's outside probe list
// (ur.io, ur.xyz, the apt InRelease, status.ur.io) plus the AltStore source,
// the other release channel with no origin but R2 (G16), and the api front:
//   - ur.io and ur.xyz: the web fronts, proxied by Cloudflare to main-lb;
//   - apt.ur.io and altstore.ur.io: R2 custom domains behind Cloudflare;
//   - status.ur.io: the status page, a DNS-only CNAME to UptimeRobot;
//   - api.bringyour.com: Route 53 to main-lb, with its Let's Encrypt
//     certificate; /health is the network status that ur.io shows, which the
//     api answers from Redis.
func DefaultTargets() []*Target {
	return []*Target{
		{Name: "ur.io", Url: "https://ur.io/", Status: http.StatusOK},
		{Name: "ur.xyz", Url: "https://ur.xyz/", Status: http.StatusOK},
		{Name: "apt.ur.io", Url: "https://apt.ur.io/dists/stable/InRelease", Status: http.StatusOK, Body: BodyCheckAptInRelease},
		{Name: "altstore.ur.io", Url: "https://altstore.ur.io/source.json", Status: http.StatusOK},
		{Name: "status.ur.io", Url: "https://status.ur.io/", Status: http.StatusOK},
		{Name: "api.bringyour.com", Url: "https://api.bringyour.com/health", Status: http.StatusOK},
	}
}

// The tunables of a check.
type CheckSettings struct {
	// The longest one check may take, from the dial to the end of the body. A
	// site slower than this counts as down (outcome timeout).
	RequestTimeout time.Duration
	// The most body bytes a check reads: a longer body is read that far, and
	// the body check judges that much. Every key URL's body is far smaller.
	MaxBodyBytes int64
}

func DefaultCheckSettings() *CheckSettings {
	return &CheckSettings{
		RequestTimeout: 15 * time.Second,
		MaxBodyBytes:   1024 * 1024,
	}
}

// The outcomes of a check, the watch's counter label values.
const (
	OutcomeOk = "ok"
	// the URL answered another status
	OutcomeStatus = "status"
	// the URL answered its status with a body that failed its check
	OutcomeBody = "body"
	// no complete answer within the request timeout
	OutcomeTimeout = "timeout"
	// the TLS handshake failed, or the certificate did not verify
	OutcomeTls = "tls"
	// the name did not resolve, the connection failed, or the exchange broke
	OutcomeNetwork = "network"
)

func Outcomes() []string {
	return []string{OutcomeOk, OutcomeStatus, OutcomeBody, OutcomeTimeout, OutcomeTls, OutcomeNetwork}
}

// What one check found.
type Result struct {
	Outcome string
	// the status answered, 0 when none was
	StatusCode int
	// from the request to the end of the body, or to the failure
	Latency time.Duration
	// the expiry of the leaf certificate the site presented, verified or not;
	// zero when it presented none
	CertificateNotAfter time.Time
	// why the check failed, for the log
	Detail string
}

func (self *Result) Ok() bool {
	return self.Outcome == OutcomeOk
}

// A client for checks, on a clone of transport: each request stops at the
// request timeout, a redirect is answered as is rather than followed, and
// every check opens its own connection, so each one sees the certificate the
// site presents now.
func NewHttpClient(settings *CheckSettings, transport *http.Transport) *http.Client {
	checkTransport := transport.Clone()
	checkTransport.DisableKeepAlives = true
	return &http.Client{
		Transport: checkTransport,
		Timeout:   settings.RequestTimeout,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// GETs the target's URL once and judges the answer. The latency is measured
// with clock. A check cut short by ctx returns ctx's error rather than a
// result, so the caller can tell a canceled run from a site that failed; so
// does a target whose URL cannot make a request, which is the code's error.
func Check(ctx context.Context, client *http.Client, target *Target, settings *CheckSettings, clock func() time.Time) (*Result, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.Url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", UserAgent)

	result := &Result{}
	// a certificate that did not verify still tells its expiry
	unverifiedNotAfter := func(err error) time.Time {
		var verificationErr *tls.CertificateVerificationError
		if errors.As(err, &verificationErr) && 0 < len(verificationErr.UnverifiedCertificates) {
			return verificationErr.UnverifiedCertificates[0].NotAfter
		}
		return time.Time{}
	}
	start := clock()
	response, err := client.Do(request)
	if err != nil {
		result.Latency = clock().Sub(start)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		result.Outcome = outcomeOfError(err)
		result.Detail = err.Error()
		result.CertificateNotAfter = unverifiedNotAfter(err)
		return result, nil
	}
	defer response.Body.Close()
	result.StatusCode = response.StatusCode
	if response.TLS != nil && 0 < len(response.TLS.PeerCertificates) {
		result.CertificateNotAfter = response.TLS.PeerCertificates[0].NotAfter
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, settings.MaxBodyBytes))
	result.Latency = clock().Sub(start)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		result.Outcome = outcomeOfError(err)
		result.Detail = "the body broke off: " + err.Error()
		return result, nil
	}
	if response.StatusCode != target.Status {
		result.Outcome = OutcomeStatus
		result.Detail = fmt.Sprintf("answered %d, want %d", response.StatusCode, target.Status)
		// who answered: a redirect's target, Cloudflare or the origin, and a
		// challenge Cloudflare put in front of the site
		for _, header := range []string{"Location", "Server", "Cf-Mitigated"} {
			if value := response.Header.Get(header); value != "" {
				result.Detail += ", " + strings.ToLower(header) + " " + value
			}
		}
		return result, nil
	}
	if target.Body == BodyCheckAptInRelease {
		if err := CheckAptInRelease(body); err != nil {
			result.Outcome = OutcomeBody
			result.Detail = "not a signed InRelease: " + err.Error()
			return result, nil
		}
	}
	result.Outcome = OutcomeOk
	return result, nil
}

// The outcome of an exchange that failed: a timeout first, since a handshake
// can time out too, then TLS, and anything else is the network's.
func outcomeOfError(err error) string {
	var netErr net.Error
	if (errors.As(err, &netErr) && netErr.Timeout()) || errors.Is(err, context.DeadlineExceeded) {
		return OutcomeTimeout
	}
	var verificationErr *tls.CertificateVerificationError
	var alertErr tls.AlertError
	var recordHeaderErr tls.RecordHeaderError
	var unknownAuthorityErr x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var invalidErr x509.CertificateInvalidError
	switch {
	case errors.As(err, &verificationErr),
		errors.As(err, &alertErr),
		errors.As(err, &recordHeaderErr),
		errors.As(err, &unknownAuthorityErr),
		errors.As(err, &hostnameErr),
		errors.As(err, &invalidErr):
		return OutcomeTls
	}
	return OutcomeNetwork
}

// The armor lines of a cleartext-signed message (RFC 4880 §7).
const (
	beginSignedMessageLine = "-----BEGIN PGP SIGNED MESSAGE-----"
	beginSignatureLine     = "-----BEGIN PGP SIGNATURE-----"
	endSignatureLine       = "-----END PGP SIGNATURE-----"
)

// Whether body looks like an apt repository's InRelease: a cleartext-signed
// message whose armor headers are "Key: value" lines, whose signed text is a
// release file naming its suite or codename with a SHA256 index, and which
// ends in one armored signature. A plain Release, an HTML page or a truncated
// file fails. The signature itself is not verified: that needs the archive
// key's fingerprint pinned, which is CLOUDFLARE.md G4.
func CheckAptInRelease(body []byte) error {
	lines := strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n")
	if len(lines) == 0 || lines[0] != beginSignedMessageLine {
		return errors.New("it does not begin with " + beginSignedMessageLine)
	}
	index := 1
	// the armor headers (Hash: ...) end at the first empty line
	for ; index < len(lines) && lines[index] != ""; index += 1 {
		if key, _, found := strings.Cut(lines[index], ": "); !found || key == "" || strings.Contains(key, " ") {
			return fmt.Errorf("armor header line %d is not a header", index+1)
		}
	}
	if len(lines) <= index {
		return errors.New("it holds no signed text")
	}
	index += 1
	signedFields := map[string]bool{}
	for ; index < len(lines) && lines[index] != beginSignatureLine; index += 1 {
		if field, _, found := strings.Cut(lines[index], ":"); found && field != "" && !strings.HasPrefix(field, " ") {
			signedFields[field] = true
		}
	}
	if len(lines) <= index {
		return errors.New("it holds no " + beginSignatureLine)
	}
	if !signedFields["Suite"] && !signedFields["Codename"] {
		return errors.New("the signed text names no Suite or Codename")
	}
	if !signedFields["SHA256"] {
		return errors.New("the signed text holds no SHA256 index")
	}
	// the signature's radix-64 lines, its armor headers and empty lines aside
	radix64Lines := 0
	for index += 1; index < len(lines) && lines[index] != endSignatureLine; index += 1 {
		line := strings.TrimSpace(lines[index])
		if line != "" && strings.Trim(line, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=") == "" {
			radix64Lines += 1
		}
	}
	if len(lines) <= index {
		return errors.New("the signature has no " + endSignatureLine)
	}
	if radix64Lines == 0 {
		return errors.New("the signature is empty")
	}
	for _, line := range lines[index+1:] {
		if strings.TrimSpace(line) != "" {
			return errors.New("text follows the signature")
		}
	}
	return nil
}

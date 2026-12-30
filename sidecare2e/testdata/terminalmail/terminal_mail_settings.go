// A file go build -overlay adds to ur's package for the end-to-end test (sidecare2e's
// user_terminal_mail_internet_test.go): no build of ur without that option holds it. The test's DNS and mail servers are
// not the internet's, so this ur
//
//	asks DNS  at the test's own DoH address, and trusts the test's own root
//	asks ns1  and ns2 through the test's relay, which leads to its dns edge
//	receives  on a key published for a second, not ten minutes
//
// Everything else is ur as it is released, its prover too: each mail to the internet is really proven.

package cli

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/sidecar"
)

const (
	terminalMailDohEnv    = "UR_E2E_DOH"
	terminalMailAnchorEnv = "UR_E2E_DNS_ANCHOR"
	terminalMailNsEnv     = "UR_E2E_DNS_AUTHORITY"
)

func init() {
	urMailSettings = func() *sidecar.MailSettings {
		settings := sidecar.DefaultMailSettings()
		settings.CheckInterval, settings.UnboundCheckInterval = 2*time.Second, time.Second
		receiver := settings.Receive.Receiver
		receiver.TlsaTtl, receiver.TlsaLiveTtlCount = time.Second, 1
		receiver.ListenRetryInterval, receiver.PublishRetryInterval, receiver.ApprovalRetryInterval = time.Second, time.Second, time.Second
		settings.Receive.ResolverFactory = func() (*sidecar.MailReceiverResolver, error) {
			anchors, err := terminalMailAnchors()
			return &sidecar.MailReceiverResolver{Doh: terminalMailDoh{}, Anchors: anchors, DialAuthority: dialTerminalMailAuthority}, err
		}
		settings.Send.ResolverFactory = func() (*sidecar.MailSenderResolver, error) {
			anchors, err := terminalMailAnchors()
			return &sidecar.MailSenderResolver{Doh: terminalMailDoh{}, Anchors: anchors, DialAuthority: dialTerminalMailAuthority}, err
		}
		return settings
	}
}

func terminalMailAnchors() (*sidecar.SmtpDnssecAnchors, error) {
	wire, err := hex.DecodeString(os.Getenv(terminalMailAnchorEnv))
	if err != nil {
		return nil, err
	}
	return sidecar.NewSmtpDnssecAnchors(wire)
}

// See sidecar.MailAuthorityDial: the test's relay on loopback, told in one line which name server is asked over what.
func dialTerminalMailAuthority(ctx context.Context, network string, endpoint string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", os.Getenv(terminalMailNsEnv))
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(conn, network+" "+endpoint+"\n"); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// The test's DNS over HTTP on loopback.
type terminalMailDoh struct{}

// See sidecar.MailDohForwarder and sidecar.SmtpDohForwarder.
func (self terminalMailDoh) Forward(ctx context.Context, qType dnsmessage.Type, domain string) ([]byte, bool) {
	return self.ask(ctx, qType, domain, false)
}

// See sidecar.DnsWatchDnssecForwarder.
func (self terminalMailDoh) ForwardDnssec(ctx context.Context, qType dnsmessage.Type, domain string) ([]byte, bool) {
	return self.ask(ctx, qType, domain, true)
}

func (self terminalMailDoh) ask(ctx context.Context, qType dnsmessage.Type, domain string, dnssec bool) ([]byte, bool) {
	query := url.Values{"type": {strconv.Itoa(int(qType))}, "name": {domain}, "do": {strconv.FormatBool(dnssec)}}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, os.Getenv(terminalMailDohEnv)+"?"+query.Encode(), nil)
	if err != nil {
		return nil, false
	}
	// loopback alone, never through the test's platform proxy
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 15 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return nil, false
	}
	defer response.Body.Close()
	var answer bytes.Buffer
	if _, err := io.Copy(&answer, io.LimitReader(response.Body, 65536)); err != nil || response.StatusCode != http.StatusOK {
		return nil, false
	}
	return answer.Bytes(), true
}

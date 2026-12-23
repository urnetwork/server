// Test MTA-STS policy and SMTP transport from the sender's perspective without submitting mail.
package model

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"strings"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mxedgeservice"
)

// The sender path uses the same validators as the record check. It follows no
// redirect and sends no envelope. A private name never reaches this transport.
type mailDnsSender struct {
	limits    *MailDnsSettings
	transport http.RoundTripper
	dial      func(context.Context, string, string) (net.Conn, error)
	roots     *x509.CertPool
}

// Limit connections to mail and HTTPS ports on public addresses returned by the configured validator.
func (self *mailDnsReader) sender(policyAlias string) *mailDnsSender {
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || port != "25" && port != "443" {
			return nil, ErrMailDnsRefused
		}
		connect := self.dial
		if connect == nil {
			dialer := net.Dialer{Timeout: self.limits.effective().CheckTimeout}
			connect = dialer.DialContext
		}
		// Resolve only the address here. The request host remains the
		// customer's name for the certificate check and policy fetch.
		alias := ""
		if port == "443" && strings.HasPrefix(host, "mta-sts.") {
			alias = policyAlias
		}
		for _, rrtype := range []uint16{dns.TypeA, dns.TypeAAAA} {
			addresses, err := self.addresses(ctx, host, alias, rrtype)
			if err != nil {
				return nil, err
			}
			for _, ip := range addresses {
				if conn, err := connect(ctx, network, net.JoinHostPort(ip, port)); err == nil {
					return conn, nil
				}
			}
		}
		return nil, errors.New("no reachable mail host")
	}
	// A dial outlives the request that asked for it, so only this timeout ends
	// the connection to a policy host that never finishes its handshake.
	transport := &http.Transport{DialContext: dial, DisableKeepAlives: true, TLSHandshakeTimeout: self.limits.effective().CheckTimeout}
	if self.roots != nil {
		transport.TLSClientConfig = &tls.Config{RootCAs: self.roots, MinVersion: tls.VersionTLS12}
	}
	return &mailDnsSender{limits: self.limits, dial: dial, roots: self.roots, transport: transport}
}

// Read a bounded policy from the domain's MTA-STS host and check its hosts and lifetime.
func (self *mailDnsSender) policy(ctx context.Context, domain string, hosts []string, maxAge time.Duration) string {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://mta-sts."+domain+"/.well-known/mta-sts.txt", nil)
	if err != nil {
		return "policy_url"
	}
	response, err := self.transport.RoundTrip(request)
	if err != nil {
		return "policy_tls"
	}
	defer response.Body.Close()
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || response.StatusCode != http.StatusOK || media != "text/plain" {
		return "policy_type"
	}
	policyLimit := self.limits.effective().PolicyMaxBytes
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(policyLimit)+1))
	if err != nil || len(body) > policyLimit {
		return "policy_size"
	}
	policy, err := sidecar.ParseSmtpMtaStsPolicy(body)
	if err != nil || policy.Mode != sidecar.SmtpMtaStsModeEnforce || policy.MaxAge != maxAge {
		return "policy_contents"
	}
	for _, host := range hosts {
		if !policy.MatchesMx(strings.TrimSuffix(host, ".")) {
			return "policy_mx"
		}
	}
	return ""
}

// The reason a check gives when the router closed the handshake because no
// receiver took it. That is the network's coverage and says nothing about
// the record (§15.6, §15.9.1).
const mailDnsNoReceiver = "no_receiver"

// The reason a check gives when a handshake got no answer within the check's
// time. The router waits longer for a receiver that left without a word and is
// still registered, so this too says nothing about the record.
const mailDnsNoAnswer = "mx_timeout"

// Upgrade the SMTP connection and return the chain the mail host presents. The
// caller judges it, since DANE and MTA-STS ask for different things. The
// session closes before MAIL.
func (self *mailDnsSender) handshake(ctx context.Context, host string) ([]*x509.Certificate, string) {
	conn, err := self.dial(ctx, "tcp", net.JoinHostPort(host, "25"))
	if err != nil {
		return nil, "mx_unreachable"
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, mailDnsNoAnswer
		}
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return nil, "mx_banner"
	}
	defer client.Close()
	if err := client.Hello("monitor.invalid"); err != nil {
		return nil, "mx_ehlo"
	}
	if err := client.StartTLS(&tls.Config{ServerName: host, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}); err != nil {
		// crypto/tls hands a peer's alert over in this error alone, with an
		// unexported type, so its text is compared with the same alert's.
		var remote *net.OpError
		if errors.As(err, &remote) && remote.Op == "remote error" && remote.Err != nil &&
			remote.Err.Error() == tls.AlertError(mxedgeservice.MxTlsAlertInternalError).Error() {
			return nil, mailDnsNoReceiver
		}
		var unanswered net.Error
		if errors.As(err, &unanswered) && unanswered.Timeout() {
			return nil, mailDnsNoAnswer
		}
		return nil, "mx_starttls"
	}
	state, ok := client.TLSConnectionState()
	if !ok || len(state.PeerCertificates) == 0 {
		return nil, "mx_certificate"
	}
	return state.PeerCertificates, ""
}

// Check that the mail host serves a key its TLSA records name. A `3 1 1`
// record judges the key alone (RFC 7672 section 3.1.1), so a receiver still on
// its self-signed certificate passes, as it does with a sender.
func (self *mailDnsSender) startTls(ctx context.Context, host string, tlsa string) string {
	chain, reason := self.handshake(ctx, strings.TrimSuffix(host, "."))
	if reason != "" {
		return reason
	}
	digest := sha256.Sum256(chain[0].RawSubjectPublicKeyInfo)
	for _, record := range strings.Split(tlsa, "\n") {
		if strings.EqualFold(record, "3 1 1 "+hex.EncodeToString(digest[:])) {
			return ""
		}
	}
	return "mx_tlsa"
}

// Check the policy as an MTA-STS sender applies it: the file, then a trusted
// certificate with its own name on each mail host (RFC 8461 section 4.2). What
// else stops a mail host's handshake is its TLSA row's finding.
func (self *mailDnsSender) mtaSts(ctx context.Context, domain string, hosts []string, maxAge time.Duration) string {
	reason := self.policy(ctx, domain, hosts, maxAge)
	if reason != "" && reason != "policy_tls" {
		return reason
	}
	if reason != "" && ctx.Err() != nil {
		return mailDnsNoAnswer
	}
	for _, host := range hosts {
		host = strings.TrimSuffix(host, ".")
		chain, stopped := self.handshake(ctx, host)
		if reason != "" {
			// The network's receivers serve the policy too, so with none
			// online its fetch fails for that reason alone.
			if stopped == mailDnsNoReceiver || stopped == mailDnsNoAnswer {
				return stopped
			}
			return reason
		}
		if stopped != "" {
			continue
		}
		options := x509.VerifyOptions{DNSName: host, Roots: self.roots, Intermediates: x509.NewCertPool()}
		for _, certificate := range chain[1:] {
			options.Intermediates.AddCert(certificate)
		}
		if _, err := chain[0].Verify(options); err != nil {
			return "mx_certificate"
		}
	}
	return reason
}

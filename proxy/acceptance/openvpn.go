package acceptance

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

// newOpenVPNTransport establishes the profile's userspace OpenVPN session and
// a gVisor netstack behind it, as newWireGuardTransport does for WireGuard: no
// root, no route changes and no openvpn binary. Its requests resolve names
// with the resolver the server pushed, through the tunnel, never with the
// host's. The api issues a profile a moment before the proxy host holds it,
// and a server that does not hold a profile gives no answer, so attempts
// repeat until connectWindow passes.
func newOpenVPNTransport(
	ctx context.Context,
	profile *openVPNProfile,
	settings openVPNClientSettings,
	connectWindow time.Duration,
	progress func(string, ...any),
) (*wireGuardDiagnosticTransport, func(), error) {
	label := profile.label()
	started := time.Now()
	deadline := started.Add(connectWindow)
	var session *openVPNSession
	for attempt := 1; ; attempt++ {
		attemptDeadline := deadline
		if limit := time.Now().Add(settings.handshakeTimeout); limit.Before(attemptDeadline) {
			attemptDeadline = limit
		}
		var err error
		session, err = dialOpenVPN(ctx, profile, settings, attemptDeadline)
		if err == nil {
			if progress != nil {
				progress(
					"%s session established after %d attempt(s) in %s (%s, %s)",
					label,
					attempt,
					time.Since(started).Round(time.Millisecond),
					tls.CipherSuiteName(session.tlsState.CipherSuite),
					session.tlsState.CurveID,
				)
			}
			break
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		var retryable *openVPNRetryableError
		if !errors.As(err, &retryable) {
			return nil, nil, fmt.Errorf("%s session failed: %w", label, err)
		}
		if !time.Now().Add(readinessRetryInterval).Before(deadline) {
			return nil, nil, fmt.Errorf("%s session did not establish within %s (%d attempts): %w", label, connectWindow, attempt, err)
		}
		if err := waitForProbeInterval(ctx, readinessRetryInterval); err != nil {
			return nil, nil, err
		}
	}

	push := session.push
	stack, err := newWireGuardStack(session.ctx, push.address, push.mtu, session.tun)
	if err != nil {
		session.Close()
		return nil, nil, fmt.Errorf("create %s netstack: %w", label, err)
	}
	stack.tunnel = label
	stack.dnsServer = push.dns[0]
	stack.resolver = &net.Resolver{PreferGo: true, Dial: stack.dialDNSContext}
	session.startIP()

	transport := &wireGuardDiagnosticTransport{
		Transport: &http.Transport{
			DialContext: func(dialCtx context.Context, network string, address string) (net.Conn, error) {
				// a session the server ended fails at once, with why
				if err := session.endError(); err != nil {
					return nil, fmt.Errorf("the %s session ended: %w", label, err)
				}
				return stack.DialContext(dialCtx, network, address)
			},
		},
		stack: stack,
		link:  session,
	}
	var closeOnce sync.Once
	closeClient := func() {
		closeOnce.Do(func() {
			transport.CloseIdleConnections()
			session.Close()
			stack.Close()
		})
	}
	go func() {
		<-session.ctx.Done()
		closeClient()
	}()
	return transport, closeClient, nil
}

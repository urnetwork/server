package acceptance

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/urnetwork/proxy/v2026"
)

// The OpenVPN rows of the campaign. They run on a second temporary proxy,
// since a proxy carries WireGuard or OpenVPN, not both. The api creates it
// with a UDP profile; the profile route then gives it a TCP one, as a person
// who switches transport gets one, and the UDP profile goes on working beside
// it. Cleanup revokes both through the api before it removes the proxy.

// openVPNUnavailableError is the api's answer that no proxy host serves
// OpenVPN (no block announces it), or that the proxy's host does not. Unless
// OpenVPN is required its rows are SKIP, not FAIL.
type openVPNUnavailableError struct {
	message string
}

func (e *openVPNUnavailableError) Error() string {
	return "unavailable: " + e.message
}

// openVPNRowTransport is the transport of an OpenVPN row, openvpn-udp or
// openvpn-tcp.
func openVPNRowTransport(name string) string {
	return strings.TrimPrefix(name, "openvpn-")
}

// openVPNFixture is a repetition's OpenVPN proxy.
type openVPNFixture struct {
	provisioned provisionResult
	// the rows that can run, in order
	ready []string
	// why the other rows cannot: a provisioning failure, or the api's
	// unavailable answer
	errors map[string]error
	// the profiles issued, which cleanup revokes
	profileIDs []string
	// the proxy while its campaigns run
	device *campaignDevice
}

// provisionOpenVPN creates the OpenVPN proxy with its UDP profile, then gives
// it a TCP profile with the profile route.
func (r *runner) provisionOpenVPN(ctx context.Context, jwt string) *openVPNFixture {
	fixture := &openVPNFixture{errors: map[string]error{}}
	fail := func(names []string, err error) {
		for _, name := range names {
			fixture.errors[name] = r.openVPNRowError(err)
		}
	}
	if err := ctx.Err(); err != nil {
		fail(openVPNProtocolNames, err)
		return fixture
	}
	// As for the first proxy, a create that started finishes, so cleanup
	// knows the client id it made.
	provisionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	provisioned, err := r.provisionOpenVPNProxy(provisionCtx, jwt)
	cancel()
	fixture.provisioned = provisioned
	r.redactProvisioned(provisioned)
	if err != nil {
		fail(openVPNProtocolNames, err)
		return fixture
	}
	config := provisioned.ProxyConfigResult
	config.openVPNProfiles = map[string]*openVPNProfileResult{proxy.OpenVpnTransportUdp: config.OpenVPNProfile}
	fixture.profileIDs = append(fixture.profileIDs, config.OpenVPNProfile.ProfileID)
	fixture.ready = append(fixture.ready, "openvpn-udp")
	r.progressf("temporary OpenVPN client assigned to proxy host %s block %s", config.ProxyHost, config.Block)

	if err := ctx.Err(); err != nil {
		fail([]string{"openvpn-tcp"}, err)
	} else {
		profileCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		tcpProfile, err := r.createOpenVPNProfile(profileCtx, jwt, provisioned.ClientID, proxy.OpenVpnTransportTcp)
		cancel()
		r.redactor.addOpenVPNProfile(tcpProfile)
		if err != nil {
			fail([]string{"openvpn-tcp"}, err)
		} else {
			config.openVPNProfiles[proxy.OpenVpnTransportTcp] = tcpProfile
			fixture.profileIDs = append(fixture.profileIDs, tcpProfile.ProfileID)
			fixture.ready = append(fixture.ready, "openvpn-tcp")
		}
	}
	r.progressf(
		"temporary OpenVPN client public ports http=%s socks=%s openvpn=%d",
		urlPort(config.HTTPProxyURL),
		urlPort(config.SocksProxyURL),
		config.OpenVPNProfile.Port,
	)
	return fixture
}

// openVPNRowError is a provisioning error as an OpenVPN row reports it: with
// OpenVPN required, the api's unavailable answer is a failure too.
func (r *runner) openVPNRowError(err error) error {
	var unavailable *openVPNUnavailableError
	if r.opts.RequireOpenVPN && errors.As(err, &unavailable) {
		return fmt.Errorf("OpenVPN is required, and the api answered %w", err)
	}
	return err
}

// provisionOpenVPNProxy creates the OpenVPN proxy (POST /network/auth-client
// with enable_openvpn) and returns it with its UDP profile.
func (r *runner) provisionOpenVPNProxy(ctx context.Context, jwt string) (provisionResult, error) {
	var result provisionResult
	err := r.api.post(ctx, "/network/auth-client", map[string]any{
		"description": "URnetwork proxy acceptance (OpenVPN)",
		"device_spec": runtime.GOOS + "/" + runtime.GOARCH,
		"proxy_config": map[string]any{
			"lock_caller_ip":    false,
			"enable_openvpn":    true,
			"openvpn_transport": proxy.OpenVpnTransportUdp,
			"initial_device_state": map[string]any{
				"country_code": "us",
			},
		},
	}, jwt, &result)
	if err != nil {
		return result, fmt.Errorf("provision OpenVPN proxy client: %w", err)
	}
	if result.Error != nil {
		if result.Error.OpenVPNUnavailable {
			return result, &openVPNUnavailableError{message: result.Error.Message}
		}
		return result, fmt.Errorf("provision OpenVPN proxy client: %s", result.Error.Message)
	}
	if result.ClientID == "" {
		return result, errors.New("provision OpenVPN proxy client: response contained no client ID")
	}
	if result.ProxyConfigResult == nil || result.ProxyConfigResult.OpenVPNProfile == nil {
		return result, errors.New("provision OpenVPN proxy client: response contained no OpenVPN profile")
	}
	return result, nil
}

// createOpenVPNProfile gives the proxy a new profile on the transport
// (POST /network/proxy/openvpn-profile). The profile is returned with an
// error too, when the answer had one, so it is redacted.
func (r *runner) createOpenVPNProfile(ctx context.Context, jwt string, clientID string, transport string) (*openVPNProfileResult, error) {
	var result struct {
		OpenVPNProfile *openVPNProfileResult `json:"openvpn_profile,omitempty"`
		Error          *apiError             `json:"error,omitempty"`
	}
	label := openVPNTransportLabel(transport)
	err := r.api.post(ctx, "/network/proxy/openvpn-profile", map[string]any{
		"client_id": clientID,
		"transport": transport,
	}, jwt, &result)
	if err != nil {
		return result.OpenVPNProfile, fmt.Errorf("new %s profile: %w", label, err)
	}
	if result.Error != nil {
		if result.Error.Unavailable {
			return result.OpenVPNProfile, &openVPNUnavailableError{message: result.Error.Message}
		}
		return result.OpenVPNProfile, fmt.Errorf("new %s profile: %s", label, result.Error.Message)
	}
	if result.OpenVPNProfile == nil {
		return nil, fmt.Errorf("new %s profile: response contained no profile", label)
	}
	return result.OpenVPNProfile, nil
}

// revokeOpenVPNProfiles revokes every profile of the proxy
// (POST /network/proxy/openvpn-profile/revoke) and checks that the answer
// names each one issued.
func (r *runner) revokeOpenVPNProfiles(ctx context.Context, jwt string, clientID string, profileIDs []string) error {
	var result struct {
		RevokedProfileIDs []string  `json:"revoked_profile_ids"`
		Error             *apiError `json:"error,omitempty"`
	}
	if err := r.api.post(ctx, "/network/proxy/openvpn-profile/revoke", map[string]any{"client_id": clientID}, jwt, &result); err != nil {
		return err
	}
	if result.Error != nil {
		return errors.New(result.Error.Message)
	}
	revoked := map[string]bool{}
	for _, profileID := range result.RevokedProfileIDs {
		revoked[strings.ToLower(profileID)] = true
	}
	named := 0
	for _, profileID := range profileIDs {
		if revoked[strings.ToLower(profileID)] {
			named++
		}
	}
	if named != len(profileIDs) {
		return fmt.Errorf("the revoke named %d of the %d profiles issued", named, len(profileIDs))
	}
	return nil
}

// cleanupOpenVPN revokes the OpenVPN proxy's profiles and removes the proxy.
// The removal goes ahead after a failed revoke: it takes the profiles with it.
func (r *runner) cleanupOpenVPN(jwt string, fixture *openVPNFixture) error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var errs []error
	if 0 < len(fixture.profileIDs) {
		if err := r.revokeOpenVPNProfiles(ctx, jwt, fixture.provisioned.ClientID, fixture.profileIDs); err != nil {
			errs = append(errs, fmt.Errorf("revoke temporary OpenVPN profiles: %w", err))
		}
	}
	if err := r.remove(ctx, jwt, fixture.provisioned.ClientID); err != nil {
		errs = append(errs, fmt.Errorf("remove temporary OpenVPN client: %w", err))
	}
	return errors.Join(errs...)
}

// openVPNProbe is an OpenVPN row's campaign: the profile the api issued on
// the row's transport, parsed strictly, carries the same HTTPS campaign as
// WireGuard's through a userspace client and netstack.
func (r *runner) openVPNProbe(config *proxyConfigResult, name string) protocolProbe {
	return func(ctx context.Context) error {
		transport := openVPNRowTransport(name)
		issued := config.openVPNProfiles[transport]
		if issued == nil {
			return fmt.Errorf("%s profile is unavailable", openVPNTransportLabel(transport))
		}
		profile, err := parseIssuedOpenVPNProfile(issued, transport)
		if err != nil {
			return err
		}
		openVPNTransport, closeClient, err := newOpenVPNTransport(ctx, profile, defaultOpenVPNClientSettings(), r.opts.ProbeTimeout, r.progressf)
		if err != nil {
			return err
		}
		defer func() {
			openVPNTransport.CloseIdleConnections()
			closeClient()
		}()
		_, err = probeHTTPSCampaign(
			ctx,
			profile.label(),
			r.opts.TargetURL,
			withFlowTrace(config, "openvpn", openVPNTransport),
			r.opts.ProbeTimeout,
			r.opts.SoakDuration,
			r.opts.SoakInterval,
			waitForProbeInterval,
			r.progressf,
			collectLocalNetworkFailureDiagnostic,
		)
		return err
	}
}

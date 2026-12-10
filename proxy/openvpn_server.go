package proxy

// The OpenVPN bridge on a proxy host (proxy repo openvpn.go), beside the
// WireGuard server: its profiles come from the same proxy client deliveries,
// and each client's tunnel goes into its proxy's hosted device through the
// device's WireGuard receive path, so the device's source NAT rewrites the
// tunnel address before any packet reaches a provider (ProxyDevice
// SetReceiveForAddress, natRewriteEgress). The bridge carries no address of
// its own to providers: it hands the device the session's random tunnel
// address and the device does the rest, whatever NAT it holds.
//
// The bridge runs only on a block that has the OpenVPN service port
// (InternalOpenVpnPort, services.yml) and a vault with openvpn.yml. It tells
// the api so (model.AnnounceProxyOpenVpnCapability), with the fingerprints of
// the trust it serves with, and the api places OpenVPN proxies only there.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/proxy"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The OpenVPN port, udp and tcp on one number (services.yml public_ports
// 8085: ovpn).
const InternalOpenVpnPort = 8085

var (
	openVpnSessionsGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "openvpn_sessions",
		Help:      "OpenVPN sessions on this instance, established or in their handshake",
	})
	openVpnProfilesGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "openvpn_profiles",
		Help:      "OpenVPN profiles this instance accepts",
	})
	openVpnEventsGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "openvpn_events",
		Help:      "OpenVPN bridge counts since this instance started, by event (established, renegotiation, control_resend, client_exit, revoked, replaced)",
	}, []string{"event"})
	openVpnRefusalsGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "openvpn_refusals",
		Help:      "OpenVPN connections refused since this instance started, by bounded reason",
	}, []string{"reason"})
	openVpnKeyExchangesGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "openvpn_key_exchanges",
		Help:      "OpenVPN TLS handshakes since this instance started, by key exchange group (X25519MLKEM768, X25519): how many clients could not do the post-quantum group",
	}, []string{"group"})
	openVpnTlsSuitesGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "openvpn_tls_suites",
		Help:      "OpenVPN TLS handshakes since this instance started, by TLS 1.3 suite",
	}, []string{"suite"})
	openVpnPacketsGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "openvpn_packets",
		Help:      "OpenVPN data packets since this instance started, by direction (from_client, to_tunnel, to_client)",
	}, []string{"direction"})
)

func init() {
	prometheus.MustRegister(
		openVpnSessionsGauge,
		openVpnProfilesGauge,
		openVpnEventsGauge,
		openVpnRefusalsGauge,
		openVpnKeyExchangesGauge,
		openVpnTlsSuitesGauge,
		openVpnPacketsGauge,
	)
}

type openVpnServer struct {
	ctx                context.Context
	proxyDeviceManager *ProxyDeviceManager
	settings           *ProxySettings
	openVpnProxy       *proxy.OpenVpnProxy
	fingerprints       []string

	// the profiles of each proxy in its newest read
	viewLock sync.Mutex
	views    map[server.Id]openVpnProxyView
}

type openVpnProxyView struct {
	readTime   time.Time
	profileIds []proxy.OpenVpnProfileId
}

// NewOpenVpnServer starts the bridge. Nil, with one line, on a block without
// the OpenVPN port or a vault without openvpn.yml: the rest of the proxy runs
// as before.
func NewOpenVpnServer(
	ctx context.Context,
	proxyDeviceManager *ProxyDeviceManager,
	settings *ProxySettings,
) *openVpnServer {
	if !server.HasPort(settings.OpenVpnPort) {
		glog.Infof("[ovpn]no openvpn port on this block; not serving openvpn\n")
		return nil
	}
	config, err := model.LoadOpenVpnVaultConfig()
	if err != nil {
		glog.Infof("[ovpn]not serving openvpn: %s\n", err)
		return nil
	}
	serverKeyPems := make([][]byte, 0, len(config.TlsCryptV2ServerKeys))
	for _, keyPem := range config.TlsCryptV2ServerKeys {
		serverKeyPems = append(serverKeyPems, []byte(keyPem))
	}
	certificate, clientCas, serverKeys, fingerprints, err := proxy.OpenVpnServerTrust(
		[]byte(config.CaCert),
		[]byte(config.ServerCert),
		[]byte(config.ServerKey),
		serverKeyPems...,
	)
	if err != nil {
		// a vault that does not hold together is an operator's to fix; the
		// other ingresses go on
		glog.Errorf("[ovpn]openvpn.yml does not hold together; not serving openvpn: %s\n", err)
		return nil
	}

	s := &openVpnServer{
		ctx:                ctx,
		proxyDeviceManager: proxyDeviceManager,
		settings:           settings,
		fingerprints:       fingerprints,
		views:              map[server.Id]openVpnProxyView{},
	}

	ovpnSettings := proxy.DefaultOpenVpnProxySettings()
	ovpnSettings.Certificate = certificate
	ovpnSettings.ClientCas = clientCas
	ovpnSettings.TlsCryptV2ServerKeys = serverKeys
	// the key exchange is the bridge's own (proxy DefaultOpenVpnProxySettings):
	// X25519MLKEM768 first, X25519 from a client without it, each counted in
	// urnetwork_proxy_openvpn_key_exchanges
	ovpnSettings.Tls13CipherSuite = config.PinnedTls13CipherSuite()
	ovpnSettings.FirewallMark = server.RequireFwMark()
	// silent, as the WireGuard device is: the bridge names no client in any
	// line, and its counts are metrics
	ovpnSettings.Log = connect.NewNoopLogger()
	ovpnSettings.AuthorizeClient = s.authorizeClient
	ovpnSettings.SessionEstablished = s.sessionEstablished
	s.openVpnProxy = proxy.NewOpenVpnProxy(ctx, ovpnSettings)

	go server.HandleError(s.run)
	go server.HandleError(s.runMetrics)
	return s
}

func (self *openVpnServer) run() {
	listenIpv4, listenIpv6, listenPort := server.RequireListenIpPort(self.settings.OpenVpnPort)
	glog.Infof("[ovpn]listen udp and tcp %s %s :%d, key exchange %v\n", listenIpv4, listenIpv6, listenPort, self.fingerprints)
	if err := self.openVpnProxy.ListenAndServe(listenIpv4, listenIpv6, listenPort); err != nil {
		glog.Errorf("[ovpn]stopped: %s\n", err)
	}
}

// The proxy of a client: its ProxyKey is the proxy id.
func openVpnClientProxyId(client *proxy.OpenVpnClient) (server.Id, error) {
	return server.ParseId(client.ProxyKey)
}

// The plan, on every key of a session: OpenVPN is Pro only. Its error is the
// client's AUTH_FAILED reason.
func (self *openVpnServer) authorizeClient(client *proxy.OpenVpnClient) error {
	proxyId, err := openVpnClientProxyId(client)
	if err != nil {
		return errors.New("this profile's proxy is unknown")
	}
	ctx, cancel := context.WithTimeout(self.ctx, 10*time.Second)
	defer cancel()
	allowed := true
	if r := server.HandleError(func() {
		allowed = model.ProxyFeatureAllowed(ctx, proxyId, model.FeatureOpenVpnProxy)
	}); r != nil {
		return errors.New("this proxy's plan could not be read; try again")
	}
	if !allowed {
		return errors.New("OpenVPN is a UR Pro feature, and this proxy's network does not have UR Pro")
	}
	return nil
}

// A session that opened a tunnel is an OpenVPN use, for the Pro features
// notice.
func (self *openVpnServer) sessionEstablished(client *proxy.OpenVpnClient) {
	if proxyId, err := openVpnClientProxyId(client); err == nil {
		self.proxyDeviceManager.noteFeatureUse(proxyId, model.FeatureOpenVpnProxy, time.Now())
	}
}

// The OpenVPN clients of the proxies' profiles at now.
func (self *openVpnServer) clientsOf(proxyClients []*model.ProxyClient, now time.Time) []*proxy.OpenVpnClient {
	var clients []*proxy.OpenVpnClient
	for _, proxyClient := range proxyClients {
		if proxyClient == nil {
			continue
		}
		for _, profile := range proxyClient.HostOpenVpnProfiles(now) {
			client := &proxy.OpenVpnClient{
				ProfileId:         proxy.OpenVpnProfileId(profile.ProfileId.Bytes()),
				CertificateSha256: profile.CertificateSha256,
				ProxyKey:          proxyClient.ProxyId.String(),
				Tun:               openVpnTunFactory(self.proxyDeviceManager, proxyClient.ProxyId),
			}
			if profile.ExpireTime != nil {
				client.ExpireTime = *profile.ExpireTime
			}
			clients = append(clients, client)
		}
	}
	return clients
}

// A delivery of new and changed proxy clients: their profiles are added, and
// the profiles a newer read no longer lists are revoked.
func (self *openVpnServer) AddProxyClients(proxyClients ...*model.ProxyClient) error {
	now := server.NowUtc()
	var ended []proxy.OpenVpnProfileId
	var current []*model.ProxyClient
	func() {
		self.viewLock.Lock()
		defer self.viewLock.Unlock()
		for _, proxyClient := range proxyClients {
			// a read that did not load the profiles says nothing about them
			if proxyClient == nil || !proxyClient.OpenVpnProfilesLoaded() {
				continue
			}
			readTime := proxyClient.WgPeersReadTime()
			view := self.views[proxyClient.ProxyId]
			if readTime.IsZero() || readTime.Before(view.readTime) {
				// an older read than one already applied
				continue
			}
			current = append(current, proxyClient)
			var profileIds []proxy.OpenVpnProfileId
			for _, profile := range proxyClient.HostOpenVpnProfiles(now) {
				profileIds = append(profileIds, proxy.OpenVpnProfileId(profile.ProfileId.Bytes()))
			}
			for _, profileId := range view.profileIds {
				if !slices.Contains(profileIds, profileId) {
					ended = append(ended, profileId)
				}
			}
			self.views[proxyClient.ProxyId] = openVpnProxyView{readTime: readTime, profileIds: profileIds}
		}
	}()
	if clients := self.clientsOf(current, now); 0 < len(clients) {
		self.openVpnProxy.AddClients(clients...)
	}
	if 0 < len(ended) {
		self.openVpnProxy.RemoveClients(ended...)
	}
	return nil
}

// The full set of the block's proxy clients read at syncStartTime.
func (self *openVpnServer) SyncProxyClients(proxyClients []*model.ProxyClient, syncStartTime time.Time) {
	now := server.NowUtc()
	clients := self.clientsOf(proxyClients, now)
	if len(clients) == 0 && 0 < self.openVpnProxy.ClientCount() {
		// as for the WireGuard peers: an empty full set with live profiles is
		// more likely a sync issue than a mass revocation
		glog.Infof("[ovpn]sync returned no profiles with %d held; skipping removals\n", self.openVpnProxy.ClientCount())
		return
	}
	self.openVpnProxy.SyncClients(clients, syncStartTime)
	held := map[server.Id]bool{}
	for _, proxyClient := range proxyClients {
		if proxyClient != nil && proxyClient.OpenVpnProfilesLoaded() {
			held[proxyClient.ProxyId] = true
		}
	}
	self.viewLock.Lock()
	defer self.viewLock.Unlock()
	for proxyId, view := range self.views {
		if !held[proxyId] && view.readTime.Before(syncStartTime) {
			delete(self.views, proxyId)
		}
	}
}

// WatchProxyClients registers the bridge with the block's proxy client
// notification, as the WireGuard server registers. Returns the unsubscribe.
func (self *openVpnServer) WatchProxyClients(notification *proxyClientNotification) func() {
	unsubscribe := notification.AddProxyClientsCallback(func(proxyClients []*model.ProxyClient) error {
		return self.AddProxyClients(proxyClients...)
	})
	unsubscribeFullSync := notification.AddProxyClientsFullSyncCallback(func(proxyClients []*model.ProxyClient, syncStartTime time.Time) {
		self.SyncProxyClients(proxyClients, syncStartTime)
	})
	return func() {
		unsubscribe()
		unsubscribeFullSync()
	}
}

// AnnounceCapability tells the api, until ctx ends, that this block serves
// OpenVPN with its trust. Started once the block takes new sessions, ended when
// it drains, as for the WireGuard secret capability.
func (self *openVpnServer) AnnounceCapability(ctx context.Context) {
	settings := model.DefaultProxyOpenVpnSettings()
	block := server.RequireBlock()
	hosts := proxyOwnHosts()
	for {
		for _, host := range hosts {
			server.HandleError(func() {
				model.AnnounceProxyOpenVpnCapability(ctx, host, block, self.fingerprints, settings.HostCapabilityTtl)
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(max(time.Second, settings.HostCapabilityInterval)):
		}
	}
}

// Tells every client to reconnect, at the end of the drain: their new
// sockets reach the new instance, as the WireGuard handoff brings its peers.
func (self *openVpnServer) CloseForExit(ctx context.Context) {
	_ = self.openVpnProxy.Close()
}

func (self *openVpnServer) runMetrics() {
	for {
		stats := self.openVpnProxy.Stats()
		openVpnSessionsGauge.Set(float64(stats.Sessions))
		openVpnProfilesGauge.Set(float64(self.openVpnProxy.ClientCount()))
		openVpnEventsGauge.WithLabelValues("established").Set(float64(stats.Established))
		openVpnEventsGauge.WithLabelValues("renegotiation").Set(float64(stats.Renegotiations))
		openVpnEventsGauge.WithLabelValues("control_resend").Set(float64(stats.ControlResends))
		openVpnEventsGauge.WithLabelValues("client_exit").Set(float64(stats.ClientExits))
		openVpnEventsGauge.WithLabelValues("revoked").Set(float64(stats.Revoked))
		openVpnEventsGauge.WithLabelValues("replaced").Set(float64(stats.Replaced))
		for reason, count := range stats.Refusals {
			openVpnRefusalsGauge.WithLabelValues(reason).Set(float64(count))
		}
		for group, count := range stats.KeyExchanges {
			openVpnKeyExchangesGauge.WithLabelValues(group).Set(float64(count))
		}
		for suite, count := range stats.CipherSuites {
			openVpnTlsSuitesGauge.WithLabelValues(suite).Set(float64(count))
		}
		openVpnPacketsGauge.WithLabelValues("from_client").Set(float64(stats.PacketsFromClient))
		openVpnPacketsGauge.WithLabelValues("to_tunnel").Set(float64(stats.PacketsToTunnel))
		openVpnPacketsGauge.WithLabelValues("to_client").Set(float64(stats.PacketsToClient))
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
	}
}

// The device of a proxy for its OpenVPN sessions, as wgTunFactory opens it for
// a WireGuard peer: one open at a time and a bounded cooldown after a failure.
// A proxy that no longer exists ends the session (proxy.ErrOpenVpnClientGone).
func openVpnTunFactory(opener wgProxyDeviceOpener, proxyId server.Id) func() (proxy.WgTun, error) {
	var stateLock sync.Mutex
	var opening bool
	var retryAfter time.Time
	var lastErr error
	return func() (tun proxy.WgTun, err error) {
		stateLock.Lock()
		if opening {
			stateLock.Unlock()
			return nil, errWgTunOpening
		}
		if time.Now().Before(retryAfter) {
			err = lastErr
			stateLock.Unlock()
			return nil, err
		}
		opening = true
		stateLock.Unlock()

		defer func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			opening = false
			lastErr = err
			if err != nil {
				retryAfter = time.Now().Add(wgTunRetryTimeout)
			} else {
				retryAfter = time.Time{}
			}
		}()
		if r := server.HandleError(func() {
			tun, err = opener.openProxyDeviceFor(proxyDeviceCaller{path: proxyDevicePathOpenVpn}, proxyId)
		}); r != nil {
			if rErr, ok := r.(error); ok {
				err = rErr
			} else {
				err = fmt.Errorf("open proxy device: %v", r)
			}
		}
		if errors.Is(err, errProxyDeviceNotFound) {
			err = errors.Join(proxy.ErrOpenVpnClientGone, err)
		}
		return
	}
}

package proxy

// The OpenVPN bridge on a proxy host (proxy repo openvpn.go), beside the
// WireGuard server: its profiles come from the same proxy client deliveries,
// and each client's tunnel goes into its proxy's hosted device through the
// device's WireGuard receive path, so the device's source NAT rewrites the
// tunnel address before any packet reaches a provider (ProxyDevice
// SetReceiveForAddress). The bridge carries no address of its own to
// providers: it hands the device the proxy's random tunnel address and the
// device does the rest, whatever NAT it holds. With the privacy NAT (connect
// tunnel_nat.go), SetReceiveForAddress maps that address to one of the
// reserved list; the bridge draws its addresses outside the list
// (proxy repo newOvpnTunnelAddrs), and one address per proxy, so a device
// maps one address however often its client reconnects.
//
// The bridge runs only on a block that has the OpenVPN service port
// (InternalOpenVpnPort, services.yml) and a vault with openvpn.yml. It tells
// the api so (model.AnnounceProxyOpenVpnCapability), with the fingerprints of
// the trust it serves with, and the api places OpenVPN proxies only there.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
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
	// the device of a proxy for its sessions: openVpnTunFactory on the
	// manager; tests give a stand-in
	tunFactory func(proxyId server.Id) func() (proxy.WgTun, error)

	// the profiles of each proxy in its newest read; written only through
	// setViewWithLock and deleteViewWithLock, which keep clientViewProxyIds
	viewLock sync.Mutex
	views    map[server.Id]openVpnProxyView
	// The proxies with a view, by client. Every proxy process hears every
	// client removal of the platform, hundreds a second, nearly all of them of
	// clients it holds nothing of, so a removal reads only its client's views
	// (on 2026-12-13 a scan of every view was 38-54% of each block's CPU).
	clientViewProxyIds map[server.Id][]server.Id
}

// Sets the proxy's view and keeps it in the client index. Under viewLock.
func (self *openVpnServer) setViewWithLock(proxyId server.Id, view openVpnProxyView) {
	previous, ok := self.views[proxyId]
	if !ok || previous.clientId != view.clientId {
		if ok {
			self.unindexViewWithLock(previous.clientId, proxyId)
		}
		if self.clientViewProxyIds == nil {
			self.clientViewProxyIds = map[server.Id][]server.Id{}
		}
		self.clientViewProxyIds[view.clientId] = append(self.clientViewProxyIds[view.clientId], proxyId)
	}
	self.views[proxyId] = view
}

// Deletes the proxy's view and its place in the client index. Under viewLock.
func (self *openVpnServer) deleteViewWithLock(proxyId server.Id) {
	view, ok := self.views[proxyId]
	if !ok {
		return
	}
	self.unindexViewWithLock(view.clientId, proxyId)
	delete(self.views, proxyId)
}

func (self *openVpnServer) unindexViewWithLock(clientId server.Id, proxyId server.Id) {
	proxyIds := self.clientViewProxyIds[clientId]
	if i := slices.Index(proxyIds, proxyId); 0 <= i {
		proxyIds = slices.Delete(proxyIds, i, i+1)
	}
	if len(proxyIds) == 0 {
		delete(self.clientViewProxyIds, clientId)
	} else {
		self.clientViewProxyIds[clientId] = proxyIds
	}
}

type openVpnProxyView struct {
	readTime   time.Time
	clientId   server.Id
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
	s, err := newOpenVpnServer(ctx, proxyDeviceManager, settings, config, func(ovpnSettings *proxy.OpenVpnProxySettings) {
		ovpnSettings.FirewallMark = server.RequireFwMark()
	})
	if err != nil {
		// a vault that does not hold together is an operator's to fix; the
		// other ingresses go on
		glog.Errorf("[ovpn]openvpn.yml does not hold together; not serving openvpn: %s\n", err)
		return nil
	}
	go server.HandleError(s.run)
	return s
}

// The bridge on the vault's trust, not yet serving. configure, if given,
// changes the bridge's settings before it starts.
func newOpenVpnServer(
	ctx context.Context,
	proxyDeviceManager *ProxyDeviceManager,
	settings *ProxySettings,
	config *model.OpenVpnVaultConfig,
	configure func(*proxy.OpenVpnProxySettings),
) (*openVpnServer, error) {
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
		return nil, err
	}

	s := &openVpnServer{
		ctx:                ctx,
		proxyDeviceManager: proxyDeviceManager,
		settings:           settings,
		fingerprints:       fingerprints,
		views:              map[server.Id]openVpnProxyView{},
	}
	s.tunFactory = func(proxyId server.Id) func() (proxy.WgTun, error) {
		return openVpnTunFactory(proxyDeviceManager, proxyId)
	}

	ovpnSettings := proxy.DefaultOpenVpnProxySettings()
	ovpnSettings.Certificate = certificate
	ovpnSettings.ClientCas = clientCas
	ovpnSettings.TlsCryptV2ServerKeys = serverKeys
	// the key exchange is the bridge's own (proxy DefaultOpenVpnProxySettings):
	// X25519MLKEM768 first, X25519 from a client without it, each counted in
	// urnetwork_proxy_openvpn_key_exchanges
	ovpnSettings.Tls13CipherSuite = config.PinnedTls13CipherSuite()
	// silent, as the WireGuard device is: the bridge names no client in any
	// line, and its counts are metrics
	ovpnSettings.Log = connect.NewNoopLogger()
	ovpnSettings.AuthorizeClient = s.authorizeClient
	ovpnSettings.SessionEstablished = s.sessionEstablished
	if configure != nil {
		configure(ovpnSettings)
	}
	s.openVpnProxy = proxy.NewOpenVpnProxy(ctx, ovpnSettings)

	if proxyDeviceManager != nil {
		// a removal of a proxy's client ends its sessions within seconds,
		// with the removal notice that closes its device
		removeHolder := proxyDeviceManager.addClientRemovedHolder(s)
		go server.HandleError(func() {
			<-ctx.Done()
			removeHolder()
		})
	}
	go server.HandleError(s.runMetrics)
	return s, nil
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
				Tun:               self.tunFactory(proxyClient.ProxyId),
			}
			if profile.ExpireTime != nil {
				client.ExpireTime = *profile.ExpireTime
			}
			clients = append(clients, client)
		}
	}
	return clients
}

// The ids of the proxy's profiles a host serves at now.
func openVpnProfileIdsOf(proxyClient *model.ProxyClient, now time.Time) []proxy.OpenVpnProfileId {
	var profileIds []proxy.OpenVpnProfileId
	for _, profile := range proxyClient.HostOpenVpnProfiles(now) {
		profileIds = append(profileIds, proxy.OpenVpnProfileId(profile.ProfileId.Bytes()))
	}
	return profileIds
}

// Takes the reads of the proxies that are not older than the reads already
// applied as each proxy's view, and returns them, with the profiles the views
// held that the newer reads no longer list. A read that did not load the
// profiles says nothing about them.
func (self *openVpnServer) applyViews(proxyClients []*model.ProxyClient, now time.Time) (current []*model.ProxyClient, ended []proxy.OpenVpnProfileId) {
	self.viewLock.Lock()
	defer self.viewLock.Unlock()
	for _, proxyClient := range proxyClients {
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
		profileIds := openVpnProfileIdsOf(proxyClient, now)
		for _, profileId := range view.profileIds {
			if !slices.Contains(profileIds, profileId) {
				ended = append(ended, profileId)
			}
		}
		self.setViewWithLock(proxyClient.ProxyId, openVpnProxyView{
			readTime:   readTime,
			clientId:   proxyClient.ClientId,
			profileIds: profileIds,
		})
	}
	return
}

// A delivery of new and changed proxy clients: their profiles are added, and
// the profiles a newer read no longer lists are revoked.
func (self *openVpnServer) AddProxyClients(proxyClients ...*model.ProxyClient) error {
	now := server.NowUtc()
	current, ended := self.applyViews(proxyClients, now)
	if clients := self.clientsOf(current, now); 0 < len(clients) {
		self.openVpnProxy.AddClients(clients...)
	}
	if 0 < len(ended) {
		self.openVpnProxy.RemoveClients(ended...)
	}
	return nil
}

// The full set of the block's proxy clients read at syncStartTime. A proxy
// whose newer read a delivery already applied keeps that read: the sync does
// not bring back a profile the delivery revoked.
func (self *openVpnServer) SyncProxyClients(proxyClients []*model.ProxyClient, syncStartTime time.Time) {
	now := server.NowUtc()
	if len(self.clientsOf(proxyClients, now)) == 0 && 0 < self.openVpnProxy.ClientCount() {
		// as for the WireGuard peers: an empty full set with live profiles is
		// more likely a sync issue than a mass revocation
		glog.Infof("[ovpn]sync returned no profiles with %d held; skipping removals\n", self.openVpnProxy.ClientCount())
		return
	}
	current, _ := self.applyViews(proxyClients, now)
	// a proxy left out (its read is older than one a delivery applied) had its
	// profiles added after syncStartTime, by that delivery, and they stay
	self.openVpnProxy.SyncClients(self.clientsOf(current, now), syncStartTime)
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
			self.deleteViewWithLock(proxyId)
		}
	}
}

// A removal of a client ends the sessions of its proxies (clientRemovedHolder),
// with the notice that closes their devices: the client is told the proxy was
// removed, and the proxies' profiles get no answer. Without it, a session whose
// device had closed idle would serve on until the next full sync.
//
// Each proxy keeps its view, with no profiles and the removal as its read, so
// a read from before the removal that arrives after it does not bring the
// profiles back; the next full sync drops the view. A read stamps its time
// before it queries (model GetProxyClientsSince), so a read stamped after now
// saw the removal.
//
// The client's views come from the client index, never from reading every
// view: this runs for every removal of the platform.
func (self *openVpnServer) endRemovedClient(clientId server.Id) int {
	now := server.NowUtc()
	var proxyKeys []string
	func() {
		self.viewLock.Lock()
		defer self.viewLock.Unlock()
		for _, proxyId := range self.clientViewProxyIds[clientId] {
			view := self.views[proxyId]
			proxyKeys = append(proxyKeys, proxyId.String())
			if view.readTime.Before(now) {
				view.readTime = now
			}
			view.profileIds = nil
			// the same client, so the index is unchanged
			self.setViewWithLock(proxyId, view)
		}
	}()
	if len(proxyKeys) == 0 {
		return 0
	}
	return self.openVpnProxy.RemoveProxies(proxyKeys...)
}

// The clients of the proxies with sessions.
func (self *openVpnServer) removedHeldClientIds() []server.Id {
	proxyKeys := self.openVpnProxy.SessionProxyKeys()
	if len(proxyKeys) == 0 {
		return nil
	}
	self.viewLock.Lock()
	defer self.viewLock.Unlock()
	held := map[server.Id]bool{}
	for _, proxyKey := range proxyKeys {
		proxyId, err := server.ParseId(proxyKey)
		if err != nil {
			continue
		}
		if view, ok := self.views[proxyId]; ok && view.clientId != (server.Id{}) {
			held[view.clientId] = true
		}
	}
	return slices.Collect(maps.Keys(held))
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
// A proxy that is gone for good ends the session (proxy.ErrOpenVpnClientGone).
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
		// a removed configuration, or a client no longer active: nothing brings
		// either back (proxy_gone.go)
		if proxyDeviceGone(err) {
			err = errors.Join(proxy.ErrOpenVpnClientGone, err)
		}
		return
	}
}

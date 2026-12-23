package proxy

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Every proxy process hears every client removal of the platform, hundreds a
// second, and nearly all of them are of clients it holds nothing of. A block
// holds a view of each of its proxies, tens of thousands of them, OpenVPN or
// not. A removal finds its client's views through the client index and reads
// no other view. On 2026-12-13 a removal read every view, and that scan was
// 38-54% of each proxy block's CPU with no OpenVPN session anywhere.

// The probe is a view that names the removed client but that no delivery
// made, so the client index does not hold it: only a scan of every view finds
// it, and the removal must leave it as it was.
func TestOpenVpnServerRemovalReadsOnlyItsClientsViews(t *testing.T) {
	pki := newOpenVpnTestPki(t)
	s := newOpenVpnTestServer(t, pki)
	// well before the removal
	readTime := server.NowUtc().Add(-time.Second)
	clientId := server.NewId()
	proxyIds := []server.Id{server.NewId(), server.NewId()}
	proxyClients := []*model.ProxyClient{}
	for _, proxyId := range proxyIds {
		proxyClients = append(proxyClients, model.Testing_NewProxyClientWithOpenVpnProfiles(
			model.ProxyClient{ProxyId: proxyId, ClientId: clientId},
			readTime,
			openVpnTestProfileKey(server.NewId(), nil),
		))
	}
	// the block's other proxies, without profiles, as nearly all are
	for range 1000 {
		proxyClients = append(proxyClients, model.Testing_NewProxyClientWithOpenVpnProfiles(
			model.ProxyClient{ProxyId: server.NewId(), ClientId: server.NewId()},
			readTime,
		))
	}
	connect.AssertEqual(t, s.AddProxyClients(proxyClients...), nil)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 2)

	probeProxyId := server.NewId()
	probe := openVpnProxyView{readTime: readTime, clientId: clientId}
	func() {
		s.viewLock.Lock()
		defer s.viewLock.Unlock()
		s.views[probeProxyId] = probe
	}()

	// no session was open
	connect.AssertEqual(t, s.endRemovedClient(clientId), 0)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 0)

	s.viewLock.Lock()
	defer s.viewLock.Unlock()
	for _, proxyId := range proxyIds {
		// ended: no profiles, and read at the removal
		view := s.views[proxyId]
		connect.AssertEqual(t, len(view.profileIds), 0)
		connect.AssertEqual(t, readTime.Before(view.readTime), true)
	}
	connect.AssertEqual(t, s.views[probeProxyId], probe)
	connect.AssertEqual(t, len(s.views), len(proxyClients)+1)
}

// The client index names exactly the proxies with a view, by each view's
// client, through deliveries, a newer read that names another client, a
// removal, and the full syncs that retire views.
func TestOpenVpnServerClientIndexFollowsViews(t *testing.T) {
	pki := newOpenVpnTestPki(t)
	s := newOpenVpnTestServer(t, pki)
	sortIds := func(ids []server.Id) []server.Id {
		ids = slices.Clone(ids)
		slices.SortFunc(ids, func(a server.Id, b server.Id) int { return a.Cmp(b) })
		return ids
	}
	// the index, and the index the views make
	indexes := func() (index map[server.Id][]server.Id, fromViews map[server.Id][]server.Id) {
		s.viewLock.Lock()
		defer s.viewLock.Unlock()
		index = map[server.Id][]server.Id{}
		for clientId, proxyIds := range s.clientViewProxyIds {
			index[clientId] = sortIds(proxyIds)
		}
		fromViews = map[server.Id][]server.Id{}
		for proxyId, view := range s.views {
			fromViews[view.clientId] = append(fromViews[view.clientId], proxyId)
		}
		for clientId, proxyIds := range fromViews {
			fromViews[clientId] = sortIds(proxyIds)
		}
		return
	}
	requireIndex := func(expected map[server.Id][]server.Id) {
		t.Helper()
		for clientId, proxyIds := range expected {
			expected[clientId] = sortIds(proxyIds)
		}
		index, fromViews := indexes()
		connect.AssertEqual(t, index, fromViews)
		connect.AssertEqual(t, index, expected)
	}
	proxyClient := func(proxyId server.Id, clientId server.Id, readTime time.Time, profiles ...*model.ProxyOpenVpnProfileKey) *model.ProxyClient {
		return model.Testing_NewProxyClientWithOpenVpnProfiles(model.ProxyClient{ProxyId: proxyId, ClientId: clientId}, readTime, profiles...)
	}
	clientA, clientB, clientC := server.NewId(), server.NewId(), server.NewId()
	proxyA1, proxyA2, proxyB1, proxyC1 := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	// well before the removal
	readTime := server.NowUtc().Add(-time.Minute)

	connect.AssertEqual(t, s.AddProxyClients(
		proxyClient(proxyA1, clientA, readTime),
		proxyClient(proxyA2, clientA, readTime, openVpnTestProfileKey(server.NewId(), nil)),
		proxyClient(proxyB1, clientB, readTime),
		proxyClient(proxyC1, clientC, readTime),
	), nil)
	requireIndex(map[server.Id][]server.Id{
		clientA: {proxyA1, proxyA2},
		clientB: {proxyB1},
		clientC: {proxyC1},
	})

	// a newer read of a proxy that names another client moves it
	connect.AssertEqual(t, s.AddProxyClients(proxyClient(proxyB1, clientC, readTime.Add(time.Second))), nil)
	requireIndex(map[server.Id][]server.Id{
		clientA: {proxyA1, proxyA2},
		clientC: {proxyB1, proxyC1},
	})

	// a removal keeps its client's views, with no profiles
	connect.AssertEqual(t, s.endRemovedClient(clientA), 0)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 0)
	requireIndex(map[server.Id][]server.Id{
		clientA: {proxyA1, proxyA2},
		clientC: {proxyB1, proxyC1},
	})

	// a full sync after the removal, which no longer lists them, retires them
	syncStart := server.NowUtc().Add(time.Second)
	s.SyncProxyClients([]*model.ProxyClient{
		proxyClient(proxyB1, clientC, syncStart),
		proxyClient(proxyC1, clientC, syncStart),
	}, syncStart)
	requireIndex(map[server.Id][]server.Id{
		clientC: {proxyB1, proxyC1},
	})

	// a full sync of an empty block retires every view
	s.SyncProxyClients(nil, syncStart.Add(time.Second))
	requireIndex(map[server.Id][]server.Id{})
}

// One removal notice of a client the block holds nothing of, with as many
// views as a block held on 2026-12-13: about 37k on an edge, 92k on crisp and
// fireside.
func BenchmarkOpenVpnServerRemovalNotice(b *testing.B) {
	for _, viewCount := range []int{37_000, 92_000} {
		b.Run(fmt.Sprintf("views=%d", viewCount), func(b *testing.B) {
			pki := newOpenVpnTestPki(b)
			s := newOpenVpnTestServer(b, pki)
			readTime := server.NowUtc()
			proxyClients := make([]*model.ProxyClient, 0, viewCount)
			for range viewCount {
				proxyClients = append(proxyClients, model.Testing_NewProxyClientWithOpenVpnProfiles(
					model.ProxyClient{ProxyId: server.NewId(), ClientId: server.NewId()},
					readTime,
				))
			}
			if err := s.AddProxyClients(proxyClients...); err != nil {
				b.Fatal(err)
			}
			// a fixed set of removed clients, so the removal times stay few
			clientIds := make([]server.Id, 1024)
			for i := range clientIds {
				clientIds[i] = server.NewId()
			}
			b.ResetTimer()
			for i := 0; b.Loop(); i += 1 {
				s.endRemovedClient(clientIds[i%len(clientIds)])
			}
		})
	}
}

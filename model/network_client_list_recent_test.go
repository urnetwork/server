package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A network whose devices a test makes and lists.
type clientListRecentWorld struct {
	t       testing.TB
	ctx     context.Context
	session *session.ClientSession
	start   time.Time
	// the seconds after start that the next device signs in at
	seconds int
}

func newClientListRecentWorld(t testing.TB, name string) *clientListRecentWorld {
	ctx := context.Background()
	return &clientListRecentWorld{
		t:       t,
		ctx:     ctx,
		session: testProFeaturesNetwork(t, ctx, name),
		start:   server.NowUtc().Add(-30 * 24 * time.Hour).Truncate(time.Second),
	}
}

// Adds a device that signed in after those before it.
func (self *clientListRecentWorld) add(name string, description string, spec string, connected bool) server.Id {
	clientId := server.NewId()
	Testing_CreateDevice(self.ctx, self.session.ByJwt.NetworkId, server.NewId(), clientId, name, spec)
	self.seconds += 1
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`UPDATE network_client SET description = $2, auth_time = $3 WHERE client_id = $1`,
			clientId,
			description,
			self.start.Add(time.Duration(self.seconds)*time.Second),
		))
	})
	if connected {
		self.connect(clientId)
	}
	return clientId
}

func (self *clientListRecentWorld) connect(clientId server.Id) {
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`
				INSERT INTO network_client_connection (client_id, connection_id, connected, connect_time, connection_host, connection_service, connection_block)
				VALUES ($1, $2, true, $3, 'connect.example', 'connect', 'test')
			`,
			clientId,
			server.NewId(),
			server.NowUtc(),
		))
	})
}

func (self *clientListRecentWorld) exec(sql string, args ...any) {
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, sql, args...))
	})
}

func (self *clientListRecentWorld) page(args ListNetworkClientsArgs) *NetworkClientsResult {
	self.t.Helper()
	args.Order = NetworkClientsOrderRecent
	result, err := ListNetworkClients(&args, self.session)
	if err != nil {
		self.t.Fatalf("%+v: %s", args, err)
	}
	return result
}

// Walks a list to its end. afterPage runs after each page that has a next one.
func (self *clientListRecentWorld) walk(args ListNetworkClientsArgs, settings *NetworkClientListRecentSettings, afterPage func(pageCount int)) (clientIds []server.Id, pageCount int) {
	self.t.Helper()
	args.Order = NetworkClientsOrderRecent
	for {
		result, err := listRecentNetworkClients(&args, self.session, settings)
		if err != nil {
			self.t.Fatalf("%+v: %s", args, err)
		}
		if (result.Counts != nil) != (pageCount == 0) {
			self.t.Fatalf("page %d counts = %+v, want them on the first page alone", pageCount, result.Counts)
		}
		pageCount += 1
		clientIds = append(clientIds, listedClientIds(result)...)
		if result.NextCursor == nil {
			return
		}
		if 1000 < pageCount || *result.NextCursor == args.Cursor {
			self.t.Fatalf("%+v: the walk doesn't end", args)
		}
		args.Cursor = *result.NextCursor
		if afterPage != nil {
			afterPage(pageCount)
		}
	}
}

func listedClientIds(result *NetworkClientsResult) []server.Id {
	clientIds := []server.Id{}
	for _, clientInfo := range result.Clients {
		clientIds = append(clientIds, clientInfo.ClientId)
	}
	return clientIds
}

func reversedIds(clientIds ...server.Id) []server.Id {
	reversed := slices.Clone(clientIds)
	slices.Reverse(reversed)
	return reversed
}

// The connected devices come first, then the others, each the last signed in
// first, whatever the page size; the first page alone has the counts. No child
// client, proxy, inactive client or other network's device is listed or counted.
func TestRecentNetworkClientsOrderAndCounts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		testProFeaturesWgAddresses(t, context.Background())
		world := newClientListRecentWorld(t, "recentorder")
		others, connected := []server.Id{}, []server.Id{}
		for i := range 9 {
			clientId := world.add(fmt.Sprintf("device %d", i), "", "", i%3 == 0)
			if i%3 == 0 {
				connected = append(connected, clientId)
			} else {
				others = append(others, clientId)
			}
		}
		// two connections of a device are one device
		world.connect(connected[0])
		// a connection that ended is none
		world.exec(`
			INSERT INTO network_client_connection (client_id, connection_id, connected, connect_time, disconnect_time, connection_host, connection_service, connection_block)
			VALUES ($1, $2, false, $3, $3, 'connect.example', 'connect', 'test')
		`, others[0], server.NewId(), server.NowUtc())
		child := world.add("child", "", "", true)
		world.exec(`UPDATE network_client SET source_client_id = $2 WHERE client_id = $1`, child, others[0])
		inactive := world.add("inactive", "", "", true)
		world.exec(`UPDATE network_client SET active = false WHERE client_id = $1`, inactive)
		proxy, _ := testProFeaturesProxy(t, world.session, "proxy", false)
		world.connect(proxy)
		newClientListRecentWorld(t, "recentorderother").add("device other", "", "", true)

		want := append(reversedIds(connected...), reversedIds(others...)...)
		for _, limit := range []int{1, 2, 3, 4, 9, 10, 100} {
			got, _ := world.walk(ListNetworkClientsArgs{Limit: fmt.Sprint(limit)}, DefaultNetworkClientListRecentSettings(), nil)
			connect.AssertEqual(t, got, want)
			got, _ = world.walk(ListNetworkClientsArgs{Limit: fmt.Sprint(limit), Show: NetworkClientsShowConnected}, DefaultNetworkClientListRecentSettings(), nil)
			connect.AssertEqual(t, got, reversedIds(connected...))
		}
		connect.AssertEqual(t, world.page(ListNetworkClientsArgs{Limit: "2"}).Counts, &NetworkClientCounts{Total: 9, Connected: 3, Matching: 9})
		connect.AssertEqual(t, world.page(ListNetworkClientsArgs{Show: NetworkClientsShowConnected}).Counts, &NetworkClientCounts{Total: 9, Connected: 3, Matching: 3})
		connect.AssertEqual(t, world.page(ListNetworkClientsArgs{Search: "DEVICE 1"}).Counts, &NetworkClientCounts{Total: 9, Connected: 3, Matching: 1})

		// a row is the whole one that the list has without an order
		for _, clientInfo := range world.page(ListNetworkClientsArgs{}).Clients {
			alone, err := ListNetworkClients(&ListNetworkClientsArgs{ClientId: clientInfo.ClientId.String()}, world.session)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, clientInfo, alone.Clients[0])
		}
	})
}

// A search is a text within the name, the description or the system and model,
// whatever its case, whose wildcards stand for themselves; or a whole client id.
func TestRecentNetworkClientsSearch(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newClientListRecentWorld(t, "recentsearch")
		named := world.add("Büro 100% rechts", "", "", false)
		described := world.add("", "Kitchen_tablet", "", true)
		plain := world.add("Kitchen tablet", "", "", false)
		slashed := world.add(`a\b`, "", "", false)
		specified := world.add("", "", "Pixel 9 android", false)
		for _, c := range []struct {
			search string
			want   []server.Id
		}{
			{"100%", []server.Id{named}},
			{"büro", []server.Id{named}},
			{"%", []server.Id{named}},
			{"_", []server.Id{described}},
			{"KITCHEN", []server.Id{described, plain}},
			{"kitchen_", []server.Id{described}},
			{`\`, []server.Id{slashed}},
			{`a\b`, []server.Id{slashed}},
			{"  pixel 9 ", []server.Id{specified}},
			{"' OR true --", []server.Id{}},
			{plain.String(), []server.Id{plain}},
			{server.NewId().String(), []server.Id{}},
			{"   ", []server.Id{described, specified, slashed, plain, named}},
		} {
			result := world.page(ListNetworkClientsArgs{Search: c.search})
			if got := listedClientIds(result); !slices.Equal(got, c.want) || result.Counts.Matching != int64(len(c.want)) || result.NextCursor != nil {
				t.Errorf("search %q: %v, counts %+v, want %v", c.search, got, result.Counts, c.want)
			}
		}
		// with the filter, both hold
		connect.AssertEqual(t, listedClientIds(world.page(ListNetworkClientsArgs{Search: "kitchen", Show: NetworkClientsShowConnected})), []server.Id{described})
	})
}

// However few devices a request looks at, a walk reaches each of them once, and
// the counts say that there are more.
func TestRecentNetworkClientsScanIsBounded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		testProFeaturesWgAddresses(t, context.Background())
		// two proxies, more than the free plan has
		defer Testing_SetProxyClientLimits(0, 0)()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		world := newClientListRecentWorld(t, "recentscan")
		oldest := world.add("needle", "", "", true)
		clientIds := []server.Id{}
		for range 11 {
			clientIds = append(clientIds, world.add("hay", "", "", false))
		}
		// proxies are looked at too, and stand in the way of nothing
		for range 2 {
			testProFeaturesProxy(t, world.session, "proxy", false)
		}
		want := append([]server.Id{oldest}, reversedIds(clientIds...)...)
		for _, scanLimit := range []int{1, 2, 3, 5, 12, 14, 15} {
			settings := &NetworkClientListRecentSettings{ScanLimit: scanLimit, SearchMaxLength: 100}
			for _, limit := range []int{1, 4, 100} {
				got, _ := world.walk(ListNetworkClientsArgs{Limit: fmt.Sprint(limit)}, settings, nil)
				connect.AssertEqual(t, got, want)
				got, _ = world.walk(ListNetworkClientsArgs{Limit: fmt.Sprint(limit), Search: "needle"}, settings, nil)
				connect.AssertEqual(t, got, []server.Id{oldest})
			}
			first, err := listRecentNetworkClients(&ListNetworkClientsArgs{Search: "needle"}, world.session, settings)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, first.Counts.More, scanLimit < 14)
		}
	})
}

// Devices that are removed, added, connected and signed in during a walk: no
// device is listed twice, and each that stays where it is is listed.
func TestRecentNetworkClientsWalkUnderChanges(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newClientListRecentWorld(t, "recentchanges")
		clientIds := []server.Id{}
		for i := range 12 {
			clientIds = append(clientIds, world.add("device", "", "", 10 <= i))
		}
		// read in this order: 11 10 | 9 8 7 6 5 4 3 2 1 0
		var added server.Id
		got, _ := world.walk(ListNetworkClientsArgs{Limit: "3"}, DefaultNetworkClientListRecentSettings(), func(pageCount int) {
			if pageCount != 1 {
				return
			}
			// the row that the cursor names, and one ahead
			world.exec(`UPDATE network_client SET active = false WHERE client_id = ANY($1::uuid[])`, []server.Id{clientIds[9], clientIds[5]})
			added = world.add("device", "", "", false)
			// one that was listed goes offline, and one ahead connects
			world.exec(`UPDATE network_client_connection SET connected = false WHERE client_id = $1`, clientIds[11])
			world.connect(clientIds[3])
		})
		seen := map[server.Id]int{}
		for _, clientId := range got {
			seen[clientId] += 1
			// it went offline before the cursor passed its new place
			if 1 < seen[clientId] {
				t.Errorf("%s is listed twice", clientId)
			}
		}
		for _, i := range []int{11, 10, 9, 8, 7, 6, 4, 2, 1, 0} {
			if seen[clientIds[i]] != 1 {
				t.Errorf("device %d is listed %d times", i, seen[clientIds[i]])
			}
		}
		if seen[clientIds[5]] != 0 || seen[added] != 0 {
			t.Errorf("a removed device or one before the cursor is listed: %v", got)
		}
		// the next read has the added one, and the connected one first
		again := listedClientIds(world.page(ListNetworkClientsArgs{}))
		connect.AssertEqual(t, again[:3], []server.Id{clientIds[10], clientIds[3], added})
	})
}

// What a list by order refuses with a 400.
func TestRecentNetworkClientsRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newClientListRecentWorld(t, "recentrefusals")
		world.add("a", "", "", false)
		world.add("b", "", "", false)
		next := world.page(ListNetworkClientsArgs{Limit: "1"}).NextCursor
		if next == nil {
			t.Fatal("no next page")
		}
		for _, args := range []ListNetworkClientsArgs{
			{Order: "name"},
			{Search: "a"},
			{Show: NetworkClientsShowConnected},
			{Order: NetworkClientsOrderRecent, ClientId: server.NewId().String()},
			{Order: NetworkClientsOrderRecent, Show: "offline"},
			{Order: NetworkClientsOrderRecent, Search: strings.Repeat("ü", 101)},
			{Order: NetworkClientsOrderRecent, Search: "a\x00b"},
			{Order: NetworkClientsOrderRecent, Search: "\xff"},
			{Order: NetworkClientsOrderRecent, Limit: "0"},
			{Order: NetworkClientsOrderRecent, Limit: "501"},
			{Order: NetworkClientsOrderRecent, Cursor: "AAAA"},
			{Order: NetworkClientsOrderRecent, Cursor: *next, Show: NetworkClientsShowConnected},
			// the cursor of the list by client id
			{Order: NetworkClientsOrderRecent, Cursor: encodeIdListPageCursor(server.NewId())},
		} {
			if _, err := ListNetworkClients(&args, world.session); err == nil || !strings.HasPrefix(err.Error(), "400 ") {
				t.Errorf("%+v: %v, want a 400", args, err)
			}
		}
		connect.AssertEqual(t, len(world.page(ListNetworkClientsArgs{Search: strings.Repeat("ü", 100)}).Clients), 0)
	})
}

// The first page says when the network has more devices than are shown to each
// other live.
func TestRecentNetworkClientsPeersOff(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		Testing_ClearNetworkPeersEnabledCache()
		defer Testing_ClearNetworkPeersEnabledCache()
		world := newClientListRecentWorld(t, "recentpeersoff")
		world.add("first", "", "", false)
		connect.AssertEqual(t, world.page(ListNetworkClientsArgs{}).PeersOff, false)

		networkId := world.session.ByJwt.NetworkId
		for range NetworkPeersMaxRecentClients + 1 {
			Testing_CreateDevice(world.ctx, networkId, server.NewId(), server.NewId(), "many", "")
		}
		Testing_ClearNetworkPeersEnabledCache()
		first := world.page(ListNetworkClientsArgs{Limit: "1"})
		connect.AssertEqual(t, first.PeersOff, true)
		connect.AssertEqual(t, first.Counts.Total, int64(NetworkPeersMaxRecentClients+2))
		connect.AssertEqual(t, world.page(ListNetworkClientsArgs{Limit: "1", Cursor: *first.NextCursor}).PeersOff, false)
	})
}

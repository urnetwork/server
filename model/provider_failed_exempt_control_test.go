// The control of the failed providers' exemption
// (provider_failed_exempt_control.go): which values turn it on, the address
// groups' lots, and that a connection it doesn't cover is decided exactly as
// without the exemption.
package model

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// A synthetic address group with the lot.
func testingProviderFailedExemptAddressGroup(lot int) string {
	addressHash := make([]byte, 32)
	// what stands before the lot has no part in it
	binary.BigEndian.PutUint32(addressHash, uint32(lot)*2654435761)
	binary.BigEndian.PutUint16(addressHash[30:], uint16(lot))
	return hex.EncodeToString(addressHash)
}

// Both fields must be there and parse. Anything else allows nothing.
func TestProviderFailedExemptControlIsOffUnlessBothFieldsParse(t *testing.T) {
	addressGroup := testingProviderFailedExemptAddressGroup(0)
	for _, c := range []struct {
		connectGroups string
		share         string
	}{
		{},
		{connectGroups: "g1"},
		{share: "100"},
		{connectGroups: "off", share: "100"},
		{connectGroups: " , ", share: "100"},
		{connectGroups: "g1", share: "0"},
		{connectGroups: "g1", share: "-1"},
		{connectGroups: "g1", share: "101"},
		{connectGroups: "g1", share: "20%"},
		{connectGroups: "g1", share: "20.5"},
		{connectGroups: "g1", share: "all"},
		{connectGroups: "all", share: ""},
	} {
		control := parseProviderIntentControl(c.connectGroups, c.share)
		if control.Allows("g1", addressGroup) || control.SharePercent != 0 || control.String() != "off" {
			t.Errorf("groups %q share %q: %s", c.connectGroups, c.share, control)
		}
	}

	control := parseProviderIntentControl("g3, g1", " 100 ")
	connect.AssertEqual(t, control.Allows("g1", addressGroup), true)
	connect.AssertEqual(t, control.Allows("g3", addressGroup), true)
	connect.AssertEqual(t, control.Allows("g2", addressGroup), false)
	connect.AssertEqual(t, control.Allows("", addressGroup), false)
	connect.AssertEqual(t, control.Allows("g1", ""), false)
	connect.AssertEqual(t, control.Allows("g1", "a1b2"), false)
	connect.AssertEqual(t, control.String(), "connect groups g1, g3, 100% of the address groups")

	control = parseProviderIntentControl("all", "100")
	connect.AssertEqual(t, control.Allows("beta", addressGroup), true)
	// a process without a connect group is in none
	connect.AssertEqual(t, control.Allows("", addressGroup), false)
	connect.AssertEqual(t, control.String(), "all connect groups, 100% of the address groups")
}

// A share takes exactly its percent of the lots, a larger share keeps every
// address group of a smaller one, and the lot is the last two bytes of the
// address hash.
func TestProviderFailedExemptShareIsNested(t *testing.T) {
	counts := map[int]int{}
	for lot := range providerFailedExemptLotCount {
		addressGroup := testingProviderFailedExemptAddressGroup(lot)
		if got, ok := providerFailedExemptLot(addressGroup); !ok || got != lot {
			t.Fatalf("lot %d read as %d, %t", lot, got, ok)
		}
		allowed := false
		for _, sharePercent := range []int{1, 20, 50, 100} {
			control := ProviderIntentControl{AllConnectGroups: true, SharePercent: sharePercent}
			allows := control.Allows("g1", addressGroup)
			if allowed && !allows {
				t.Fatalf("lot %d left at %d%%", lot, sharePercent)
			}
			allowed = allows
			if allows {
				counts[sharePercent] += 1
			}
		}
	}
	for sharePercent, count := range counts {
		// a lot is either in or out, so a count is within one of its percent
		if exact := float64(providerFailedExemptLotCount*sharePercent) / 100; float64(count) < exact || exact+1 <= float64(count) {
			t.Errorf("%d%%: %d lots", sharePercent, count)
		}
	}
	connect.AssertEqual(t, counts[100], providerFailedExemptLotCount)
}

// Setting and removing the control touches its two fields only, reads them
// back, and refuses values that would turn it off.
func TestProviderFailedExemptControlTouchesOnlyItsFields(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		others := map[string]string{ConnectMoveControlFieldMode: "dry_run", ConnectMoveControlFieldLocalTransport: "g4"}
		connect.AssertEqual(t, SetConnectMoveControl(ctx, others), nil)
		fields := func() (fields map[string]string) {
			server.Redis(ctx, func(r server.RedisClient) {
				var err error
				fields, err = r.HGetAll(ctx, connectMoveControlKey).Result()
				server.Raise(err)
			})
			return
		}

		control, err := GetProviderFailedExemptControl(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, control.String(), "off")

		control, err = SetProviderFailedExemptControl(ctx, "g1", 20)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, control.String(), "connect groups g1, 20% of the address groups")
		for _, refused := range []struct {
			connectGroups string
			sharePercent  int
		}{{"g1", 0}, {"g1", 101}, {"", 20}, {"off", 20}} {
			if _, err := SetProviderFailedExemptControl(ctx, refused.connectGroups, refused.sharePercent); err == nil {
				t.Fatalf("set %+v", refused)
			}
		}
		connect.AssertEqual(t, fields(), map[string]string{
			ConnectMoveControlFieldMode:                      "dry_run",
			ConnectMoveControlFieldLocalTransport:            "g4",
			ConnectMoveControlFieldProviderFailedExempt:      "g1",
			ConnectMoveControlFieldProviderFailedExemptShare: "20",
		})

		control, err = RemoveProviderFailedExemptControl(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, control.String(), "off")
		connect.AssertEqual(t, fields(), others)
	})
}

// Three failed providers of one site on a network with one normal slot, decided
// without the exemption: the first takes the slot and the others are over the
// limit. Whatever leaves a connection outside the control decides the same,
// down to the record: no field, a broken one, a connect group or an address
// group that isn't in it.
func TestProviderFailedExemptControlOffDecidesAsWithoutIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		now := server.NowUtc()
		addressGroup := testingProviderFailedExemptAddressGroup(providerFailedExemptLotCount / 2)

		decide := func(connectGroup string, addressGroup string) (states []ProviderIntentState) {
			networkId := testingProviderIntentNetwork(ctx)
			for range 3 {
				clientId := testingProviderIntentFailedClient(t, ctx, networkId, now)
				result := connectProviderIntent(ctx, networkId, clientId, "", addressGroup, connectGroup, 10*time.Minute, now, DefaultProviderIntentSettings())
				state := *result.State
				// where it connected is recorded either way
				state.ConnectGroup, state.AddressGroup = "", ""
				states = append(states, state)
			}
			normalCount, providerIntentCount := getNetworkConnectedClientCountsAt(ctx, networkId, now)
			connect.AssertEqual(t, normalCount, 3)
			connect.AssertEqual(t, providerIntentCount, 0)
			return
		}

		RemoveProviderFailedExemptControl(ctx)
		today := decide("", "")
		connect.AssertEqual(t, []ProviderIntentStatus{today[0].Status, today[1].Status, today[2].Status}, []ProviderIntentStatus{ProviderIntentStatusNormal, ProviderIntentStatusOverLimit, ProviderIntentStatusOverLimit})
		connect.AssertEqual(t, len(today[1].LimitHolds), 1)

		for name, fields := range map[string]map[string]string{
			"no field":             {},
			"no share":             {ConnectMoveControlFieldProviderFailedExempt: "g1"},
			"no connect groups":    {ConnectMoveControlFieldProviderFailedExemptShare: "100"},
			"a broken share":       {ConnectMoveControlFieldProviderFailedExempt: "g1", ConnectMoveControlFieldProviderFailedExemptShare: "20%"},
			"off":                  {ConnectMoveControlFieldProviderFailedExempt: "off", ConnectMoveControlFieldProviderFailedExemptShare: "100"},
			"other connect groups": {ConnectMoveControlFieldProviderFailedExempt: "g2 g3", ConnectMoveControlFieldProviderFailedExemptShare: "100"},
			"other address groups": {ConnectMoveControlFieldProviderFailedExempt: "g1", ConnectMoveControlFieldProviderFailedExemptShare: "50"},
		} {
			RemoveProviderFailedExemptControl(ctx)
			connect.AssertEqual(t, SetConnectMoveControl(testingContextWithDeadline(t, ctx), fields), nil)
			if states := decide("g1", addressGroup); fmt.Sprintf("%+v", states) != fmt.Sprintf("%+v", today) {
				t.Errorf("%s: %+v, without the exemption %+v", name, states, today)
			}
		}

		// the same connections with the control on them
		defer testingAllowProviderFailedExempt(t, "g1", 51)()
		networkId := testingProviderIntentNetwork(ctx)
		for i := range 3 {
			clientId := testingProviderIntentFailedClient(t, ctx, networkId, now)
			state := connectProviderIntent(ctx, networkId, clientId, "", addressGroup, "g1", 10*time.Minute, now, DefaultProviderIntentSettings()).State
			connect.AssertEqual(t, state.GroupExempt, i < providerIntentFailedExemptPerAddressGroup)
		}
	})
}

// A context with the deadline a control write needs.
func testingContextWithDeadline(t testing.TB, ctx context.Context) context.Context {
	deadlineCtx, cancel := context.WithTimeout(ctx, time.Minute)
	t.Cleanup(cancel)
	return deadlineCtx
}

// An exemption ends where the control ends: at the holder's next observation
// after the control no longer covers it, and at a connection to another connect
// group. A control that can't be read grants none and takes none away.
func TestProviderFailedExemptionEndsWithTheControl(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId := testingProviderIntentNetwork(ctx)
		now := server.NowUtc()
		presenceTimeout := 10 * time.Minute
		testingProviderIntentConnectedClient(ctx, networkId)
		addressGroup := testingProviderFailedExemptAddressGroup(7)
		connectOn := func(clientId server.Id, connectGroup string) *ProviderIntentState {
			return connectProviderIntent(ctx, networkId, clientId, "", addressGroup, connectGroup, presenceTimeout, now, DefaultProviderIntentSettings()).State
		}

		defer testingAllowProviderFailedExempt(t, "g1", 20)()
		clientId := testingProviderIntentFailedClient(t, ctx, networkId, now)
		testingRequireProviderIntentGroupExempt(t, connectOn(clientId, "g1"), "on g1")
		testingRequireProviderIntentGroupExempt(t, observeProviderIntentAt(ctx, networkId, clientId, presenceTimeout, now), "observed on g1")

		// its latest connection reached a group outside the control
		connect.AssertEqual(t, connectOn(clientId, "g2").Status, ProviderIntentStatusOverLimit)
		testingRequireProviderIntentGroupExempt(t, connectOn(clientId, "g1"), "back on g1")

		// unreadable: the key is no hash
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Set(ctx, connectMoveControlKey, "broken", 0).Err())
		})
		if _, err := GetProviderFailedExemptControl(ctx); err == nil {
			t.Fatal("read a control that is no hash")
		}
		testingRequireProviderIntentGroupExempt(t, observeProviderIntentAt(ctx, networkId, clientId, presenceTimeout, now), "observed without a readable control")
		otherId := testingProviderIntentFailedClient(t, ctx, networkId, now)
		connect.AssertEqual(t, connectOn(otherId, "g1").Status, ProviderIntentStatusOverLimit)
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, connectMoveControlKey).Err())
		})

		// off: the connection connects again, which decides its slot
		if state := observeProviderIntentAt(ctx, networkId, clientId, presenceTimeout, now); state != nil {
			t.Fatalf("observed %+v with the control off", state)
		}
		connect.AssertEqual(t, connectOn(clientId, "g1").Status, ProviderIntentStatusOverLimit)
	})
}

// The provider status is told which providers the limit turned away: by their
// live record alone, across more clients than one read asks for. While the
// limit is only counted, it turned nobody away.
func TestProviderIntentClientLimitedIds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		networkId := testingProviderIntentNetwork(ctx)
		now := server.NowUtc()
		settings := DefaultProviderIntentSettings()
		clientIds := []server.Id{}
		for _, status := range []ProviderIntentStatus{ProviderIntentStatusPending, ProviderIntentStatusQualified, ProviderIntentStatusNormal, ProviderIntentStatusOverLimit} {
			clientId := server.NewId()
			testingSetProviderIntentState(t, ctx, networkId, clientId, &ProviderIntentState{Status: status, AttemptTime: now, CheckTime: now.Add(settings.AttemptAllowance)}, 0, now)
			clientIds = append(clientIds, clientId)
		}
		overLimitId := clientIds[3]
		for range providerIntentClientLimitedReadCount {
			clientIds = append(clientIds, server.NewId())
		}
		connect.AssertEqual(t, getProviderIntentClientLimitedIds(ctx, networkId, clientIds), map[server.Id]bool{overLimitId: true})
		connect.AssertEqual(t, getProviderIntentClientLimitedIds(ctx, networkId, nil), map[server.Id]bool{})

		restore := Testing_SetEnforceConcurrentClients(false)
		connect.AssertEqual(t, getProviderIntentClientLimitedIds(ctx, networkId, clientIds), map[server.Id]bool{})
		restore()
	})
}

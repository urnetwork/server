//go:build sidecar_pending

package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// GET /network/bridge/shares (decision 1438), which needs MG6: whose shares it
// lists, what it tells each side, and what it keeps from the other.

// The list as side reads it, and its JSON.
func bridgeShareTestList(t testing.TB, side *bridgeShareTestSide) (*NetworkBridgeSharesResult, string) {
	t.Helper()
	shares, err := GetNetworkBridgeSharesForSidecar(side.clientSession)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	body, err := json.Marshal(shares)
	if err != nil {
		t.Fatal(err)
	}
	return shares, string(body)
}

// Includes shares in every network's plan but the ones a test's row leaves out.
func bridgeShareTestPlans(t testing.TB) {
	t.Helper()
	t.Cleanup(Testing_SetEnforceSidecarLimits(true))
	t.Cleanup(Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{networkAclShareLimitKey: 1}))
}

// Takes shares out of networkId's plan until the returned restore.
func bridgeShareTestLapse(t testing.TB, ctx context.Context, networkId server.Id) (restore func()) {
	t.Helper()
	if err := SetNetworkSidecarLimit(ctx, networkId, networkAclShareLimitKey, 0, "a lapsed plan"); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := ClearNetworkSidecarLimit(ctx, networkId, networkAclShareLimitKey); err != nil {
			t.Fatal(err)
		}
	}
}

// Each network lists the shares it is a side of and no other's, by both networks'
// names, in id order and with no table; an open invite's uses and end are the
// sharing side's to see alone, and a client that is no sidecar lists nothing.
func TestNetworkBridgeSharesListsOwnSidesAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x, y, z := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		Testing_CreateNetwork(ctx, x.networkId, "sharing-network", server.NewId())
		Testing_CreateNetwork(ctx, y.networkId, "invited-network", server.NewId())
		accepted, targetTable, aliasTable := bridgeShareTestAccepted(t, ctx, x, y, NetworkBridgeShareAcceptStatusActive)
		_, codeHash, half, _ := aclShareTestInvite(t, x, 3, 0)
		if _, err := aclShareTestClaim(y, codeHash); err != nil {
			t.Fatal(err)
		}
		_, _, open, _ := aclShareTestInvite(t, x, 1, 0)
		_, expiredHash, expired, _ := aclShareTestInvite(t, x, 1, 0)
		aclShareTestExpire(t, ctx, expiredHash)

		xShares, xBody := bridgeShareTestList(t, x)
		yShares, yBody := bridgeShareTestList(t, y)
		zShares, zBody := bridgeShareTestList(t, z)
		if len(zShares.Shares) != 0 || zBody != `{"shares":[],"cut":false}` {
			t.Errorf("a third network lists %s", zBody)
		}
		for name, body := range map[string]string{"x": xBody, "y": yBody} {
			for table, tableBytes := range map[string][]byte{"targets": targetTable, "aliases": aliasTable} {
				encoded, _ := json.Marshal(tableBytes)
				if strings.Contains(body, strings.Trim(string(encoded), `"`)) {
					t.Errorf("%s's list holds the %s", name, table)
				}
			}
			if strings.Contains(body, "_table\"") {
				t.Errorf("%s's list names a table: %s", name, body)
			}
		}
		items := func(shares *NetworkBridgeSharesResult) map[server.Id]*NetworkBridgeShareListItem {
			byId := map[server.Id]*NetworkBridgeShareListItem{}
			for i, item := range shares.Shares {
				if 0 < i && 0 <= bytes.Compare(shares.Shares[i-1].ShareId.Bytes(), item.ShareId.Bytes()) {
					t.Errorf("the list is not in share id order")
				}
				byId[item.ShareId] = item
			}
			return byId
		}
		xItems, yItems := items(xShares), items(yShares)
		if len(xItems) != 4 || len(yItems) != 2 || yItems[open.ShareId] != nil || yItems[expired.ShareId] != nil {
			t.Fatalf("x lists %s, y lists %s", xBody, yBody)
		}
		for name, item := range map[string]*NetworkBridgeShareListItem{"x": xItems[accepted], "y": yItems[accepted]} {
			if item.NetworkId != x.networkId || item.NetworkName != "sharing-network" || item.InvitedNetworkId == nil ||
				*item.InvitedNetworkId != y.networkId || item.InvitedNetworkName != "invited-network" ||
				item.AcceptStatus != NetworkBridgeShareAcceptStatusActive || item.TargetTableVersion != 1 || item.AliasTableVersion != 1 ||
				item.UseCount != nil || item.ExpireTime != nil || item.Paused != "" {
				t.Errorf("%s's accepted share: %+v", name, item)
			}
		}
		if item := xItems[open.ShareId]; item.InvitedNetworkId != nil || item.UseCount == nil || *item.UseCount != 1 || item.ExpireTime == nil || !item.ExpireTime.Equal(open.ExpireTime) {
			t.Errorf("x's open invite: %+v", item)
		}
		if item := xItems[half.ShareId]; item.UseCount == nil || *item.UseCount != 2 {
			t.Errorf("x's invite with uses left: %+v", item)
		}
		if item := xItems[expired.ShareId]; item.UseCount != nil || item.ExpireTime != nil {
			t.Errorf("x's closed invite: %+v", item)
		}
		if strings.Contains(yBody, "use_count") || strings.Contains(yBody, "expire_time") {
			t.Errorf("y reads x's invite: %s", yBody)
		}
		// the names go with one share's row too
		if row, err := GetNetworkBridgeShareForSidecar(accepted, y.clientSession); err != nil || row.NetworkName != "sharing-network" || row.InvitedNetworkName != "invited-network" {
			t.Errorf("the row's names: %+v, %v", row, err)
		}

		appClientId := server.NewId()
		app := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: x.networkId, ClientId: &appClientId})
		if _, err := GetNetworkBridgeSharesForSidecar(app); bridgeShareTestStatus(err) != "403" {
			t.Errorf("a list by no sidecar: %v", err)
		}
	})
}

// A share pauses while either side's plan leaves shares out or the sharing side's
// standing refuses them, and comes back with it. Each side is told its own reason;
// of the other's it reads the same bytes whichever reason it is.
func TestNetworkBridgeSharesNeverTellsTheOtherSidesReason(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestPlans(t)
		bridgeShareTestAllowOutbound(t)
		x, y := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		// only a network that exists has a limit of its own, which is how a plan lapses here
		Testing_CreateNetwork(ctx, x.networkId, "sharing-network", server.NewId())
		Testing_CreateNetwork(ctx, y.networkId, "invited-network", server.NewId())
		bridgeShareTestAccepted(t, ctx, x, y, NetworkBridgeShareAcceptStatusActive)
		held := func(networkId server.Id, checkErr error) (restore func()) {
			return Testing_SetNetworkBridgeShareOutboundCheck(func(ctx context.Context, askedNetworkId server.Id) (bool, error) {
				if askedNetworkId == networkId {
					return checkErr != nil, checkErr
				}
				return true, nil
			})
		}
		_, xClear := bridgeShareTestList(t, x)
		_, yClear := bridgeShareTestList(t, y)
		bodies := map[string]string{}
		for _, c := range []struct {
			name             string
			pause            func() (restore func())
			xPaused, yPaused NetworkBridgeSharePaused
		}{
			{"x's plan", func() func() { return bridgeShareTestLapse(t, ctx, x.networkId) }, NetworkBridgeSharePausedOwnPlan, NetworkBridgeSharePausedOtherNetwork},
			{"x's standing", func() func() { return held(x.networkId, nil) }, NetworkBridgeSharePausedOwnStanding, NetworkBridgeSharePausedOtherNetwork},
			{"x's standing unread", func() func() { return held(x.networkId, errors.New("unreadable")) }, NetworkBridgeSharePausedOwnStanding, NetworkBridgeSharePausedOtherNetwork},
			{"y's plan", func() func() { return bridgeShareTestLapse(t, ctx, y.networkId) }, NetworkBridgeSharePausedOtherNetwork, NetworkBridgeSharePausedOwnPlan},
			// y shares nothing outbound here, so its standing pauses nothing
			{"y's standing", func() func() { return held(y.networkId, nil) }, "", ""},
		} {
			restore := c.pause()
			xShares, _ := bridgeShareTestList(t, x)
			yShares, yBody := bridgeShareTestList(t, y)
			if xPaused, yPaused := xShares.Shares[0].Paused, yShares.Shares[0].Paused; xPaused != c.xPaused || yPaused != c.yPaused {
				t.Errorf("%s: x reads %q, y reads %q", c.name, xPaused, yPaused)
			}
			bodies[c.name] = yBody
			restore()
			if _, xBody := bridgeShareTestList(t, x); xBody != xClear {
				t.Errorf("after %s came back x reads %s", c.name, xBody)
			}
			if _, yBody := bridgeShareTestList(t, y); yBody != yClear {
				t.Errorf("after %s came back y reads %s", c.name, yBody)
			}
		}
		if bodies["x's plan"] != bodies["x's standing"] || bodies["x's plan"] != bodies["x's standing unread"] {
			t.Errorf("y tells x's reasons apart: %v", bodies)
		}
	})
}

// The invited side reads which of the sharing network's hosts let it in now, by
// the contract gate's own reading: not one whose rule ended, was revoked or names
// another network, nothing while the sharing network's state is not loaded, and an
// empty list once it is and lets it nowhere. The sharing side is told none of it.
func TestNetworkBridgeSharesGrantedIsWhatTheGateLetsIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		bridgeShareTestAllowOutbound(t)
		states := newBridgeShareTestStates(t)
		networks := newBridgeShareTestNetworks(t, ctx, states, 3)
		x, y, z := networks[0], networks[1], networks[2]
		xDevice := x.device(x.owner, x.admit(x.memberId), false)
		yDevice := y.device(y.owner, y.admit(y.memberId), false)
		zDevice := z.device(z.owner, z.admit(z.memberId), false)
		shareId, _, _ := bridgeShareTestAccepted(t, ctx, xDevice, yDevice, NetworkBridgeShareAcceptStatusActive)
		bridgeShareTestAccepted(t, ctx, xDevice, zDevice, NetworkBridgeShareAcceptStatusActive)

		shares, body := bridgeShareTestList(t, yDevice)
		if len(shares.Shares) != 1 || shares.Shares[0].Granted != nil || strings.Contains(body, "granted") {
			t.Errorf("with x's state not loaded y reads %s", body)
		}

		now := server.NowUtc()
		later := now.Add(time.Hour).UnixMilli()
		atom := sidecar.AclDerivedAtom(sidecar.AclDerivedAtomNetwork, y.networkId.Bytes())
		x.rows.Atoms = append(x.rows.Atoms, &protocol.AclAtom{Atom: atom.Bytes(), NetworkIds: [][]byte{y.networkId.Bytes()}})
		allow := func(sidecarId sidecar.Id, expiresMs int64) {
			x.rows.Rules = append(x.rows.Rules, &protocol.AclRule{
				RuleId:   sidecar.NewId().Bytes(),
				SrcAtoms: [][]byte{atom.Bytes()},
				Targets:  []*protocol.AclTarget{{SidecarId: sidecarId.Bytes()}},
				Actions:  []uint32{uint32(protocol.AclAction_ACL_ACTION_DIAL)},
				Expires:  expiresMs,
			})
		}
		standing, ending, twice, ended, revoked := x.admit(x.memberId), x.admit(x.memberId), x.admit(x.memberId), x.admit(x.memberId), x.admit(x.memberId)
		allow(standing, 0)
		allow(ending, later)
		allow(twice, later)
		allow(twice, later+1000)
		allow(ended, now.Add(-time.Minute).UnixMilli())
		allow(revoked, 0)
		x.view.Revoke(revoked)
		x.install()

		want := map[server.Id]int64{server.Id(standing): 0, server.Id(ending): later, server.Id(twice): later + 1000}
		shares, body = bridgeShareTestList(t, yDevice)
		if len(shares.Shares) != 1 || shares.Shares[0].ShareId != shareId || shares.Shares[0].Granted == nil || len(*shares.Shares[0].Granted) != len(want) {
			t.Fatalf("y reads %s", body)
		}
		for i, host := range *shares.Shares[0].Granted {
			if expiresMs, found := want[host.SidecarId]; !found || host.ExpiresMs != expiresMs {
				t.Errorf("a granted host: %+v, want %d", host, expiresMs)
			}
			if 0 < i && 0 <= bytes.Compare((*shares.Shares[0].Granted)[i-1].SidecarId.Bytes(), host.SidecarId.Bytes()) {
				t.Error("the hosts are not in id order")
			}
		}
		if _, body := bridgeShareTestList(t, zDevice); !strings.Contains(body, `"granted":[]`) {
			t.Errorf("z, let nowhere, reads %s", body)
		}
		if _, body := bridgeShareTestList(t, xDevice); strings.Contains(body, "granted") {
			t.Errorf("x reads %s", body)
		}
	})
}

// A network with more shares than an answer holds gets the first, in order, and is
// told there are more.
func TestNetworkBridgeSharesIsBounded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x, y := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		maxCount := DefaultNetworkBridgeShareSettings().ListMaxCount
		file := func(sharing *bridgeShareTestSide, invited *bridgeShareTestSide, count int) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_bridge_share (share_id, network_id, invited_network_id, target_table, target_table_version)
						SELECT gen_random_uuid(), $1, $2, '\x01', 1
						FROM generate_series(1, $3::int)
					`,
					sharing.networkId,
					invited.networkId,
					count,
				))
			})
		}
		file(x, y, maxCount-1)
		file(y, x, 1)
		if shares, _ := bridgeShareTestList(t, x); len(shares.Shares) != maxCount || shares.Cut {
			t.Errorf("%d shares, cut %t", len(shares.Shares), shares.Cut)
		}
		file(y, x, 1)
		shares, _ := bridgeShareTestList(t, x)
		if len(shares.Shares) != maxCount || !shares.Cut {
			t.Errorf("one share more: %d shares, cut %t", len(shares.Shares), shares.Cut)
		}
		for i := 1; i < len(shares.Shares); i += 1 {
			if 0 <= bytes.Compare(shares.Shares[i-1].ShareId.Bytes(), shares.Shares[i].ShareId.Bytes()) {
				t.Fatal("the list is not in share id order")
			}
		}
	})
}

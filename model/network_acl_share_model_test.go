//go:build sidecar_pending

package model

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// §8.11's invites (ACL-M6-03), which need MG6: the code hashed and never stored
// in the clear, uses counted, a window past 7 days refused, the row serving no
// new network past its last use and gone at its window's close, a look that takes
// nothing (decision 1438), a claim and its completion, the tier and sidecar
// checks, and the row going with its network. Run through
// .stack/server-test.sh. The target and alias tables are bridge_share's
// stand-in seals: api never opens one.

// A fresh 256-bit code and its hash.
func aclShareTestCode(t testing.TB) ([]byte, []byte) {
	t.Helper()
	code := make([]byte, 32)
	if _, err := rand.Read(code); err != nil {
		t.Fatal(err)
	}
	codeHash := sha256.Sum256(code)
	return code, codeHash[:]
}

// x's invite of useCount uses through the route, its code and the answer.
func aclShareTestInvite(t testing.TB, x *bridgeShareTestSide, useCount int, windowSeconds int64) ([]byte, []byte, *AclInviteResult, []byte) {
	t.Helper()
	code, codeHash := aclShareTestCode(t)
	targetTable := bridgeShareTestSeal(t, []byte("targets of the invite"))
	result, err := AclInvite(&AclInviteArgs{
		CodeHash:           codeHash,
		UseCount:           useCount,
		WindowSeconds:      windowSeconds,
		TargetTable:        targetTable,
		TargetTableVersion: 1,
	}, x.clientSession)
	if err != nil {
		t.Fatalf("invite: %v", err)
	}
	return code, codeHash, result, targetTable
}

// y's claim through the route.
func aclShareTestClaim(y *bridgeShareTestSide, codeHash []byte) (*NetworkBridgeShareResult, error) {
	return AclAcceptInvite(&AclAcceptInviteArgs{CodeHash: codeHash}, y.clientSession)
}

// Every byte string any row of network_acl_share or network_bridge_share holds.
func aclShareTestStoredBytes(t testing.TB, ctx context.Context) [][]byte {
	t.Helper()
	stored := [][]byte{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT code_hash, network_id::text, share_id::text FROM network_acl_share`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var codeHash []byte
				var networkId, shareId string
				server.Raise(result.Scan(&codeHash, &networkId, &shareId))
				stored = append(stored, codeHash, []byte(networkId), []byte(shareId))
			}
		})
		result, err = conn.Query(ctx, `SELECT target_table, COALESCE(alias_table, ''::bytea) FROM network_bridge_share`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var targetTable, aliasTable []byte
				server.Raise(result.Scan(&targetTable, &aliasTable))
				stored = append(stored, targetTable, aliasTable)
			}
		})
	})
	return stored
}

// The code's hash is what api keeps, and the code itself is in no row.
func TestNetworkAclInviteKeepsOnlyTheCodesHash(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x := newBridgeShareTestSide(t, ctx)
		code, codeHash, result, targetTable := aclShareTestInvite(t, x, 1, 0)

		invite := GetNetworkAclInvite(ctx, codeHash)
		if invite == nil || invite.NetworkId != x.networkId || invite.ShareId != result.ShareId || invite.UseCount != 1 {
			t.Fatalf("the invite's row: %+v", invite)
		}
		share, err := GetNetworkBridgeShare(ctx, result.ShareId)
		if err != nil || !bytes.Equal(share.TargetTable, targetTable) || share.InvitedNetworkId != nil || share.AcceptStatus != "" {
			t.Fatalf("the invite's share: %+v, %v", share, err)
		}
		for _, value := range aclShareTestStoredBytes(t, ctx) {
			if bytes.Contains(value, code) {
				t.Fatal("a row holds the code in the clear")
			}
		}
		if GetNetworkAclInvite(ctx, code) != nil {
			t.Error("the code itself finds the invite")
		}
		// a code filed again is refused, and leaves no second share
		_, err = AclInvite(&AclInviteArgs{CodeHash: codeHash, UseCount: 1, TargetTable: targetTable, TargetTableVersion: 1}, x.clientSession)
		if status := bridgeShareTestStatus(err); status != "400" {
			t.Errorf("a code filed again: %s", status)
		}
		for name, codeHash := range map[string][]byte{"short": codeHash[:31], "none": nil} {
			_, err := AclInvite(&AclInviteArgs{CodeHash: codeHash, UseCount: 1, TargetTable: targetTable, TargetTableVersion: 1}, x.clientSession)
			if status := bridgeShareTestStatus(err); status != "400" {
				t.Errorf("a %s code hash: %s", name, status)
			}
		}
		var shareCount int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM network_bridge_share WHERE network_id = $1`, x.networkId).Scan(&shareCount))
		})
		if shareCount != 1 {
			t.Errorf("%d shares for one invite", shareCount)
		}
	})
}

// Each claim takes one use: the first binds the invite's own share, a later
// one a new share of the same targets, and a repeat takes none. Past the last use
// the code serves no other network, while the networks that claimed it still find
// their own share by it: the row stands at no uses until its window closes
// (decision 1438, so an accept that was cut off is finished; before it the row
// went at the last use).
func TestNetworkAclInviteCountsItsUses(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x := newBridgeShareTestSide(t, ctx)
		y1, y2, y3 := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		_, codeHash, invited, targetTable := aclShareTestInvite(t, x, 2, 0)

		first, err := aclShareTestClaim(y1, codeHash)
		if err != nil || first.ShareId != invited.ShareId || first.NetworkId != x.networkId || first.InvitedNetworkId == nil ||
			*first.InvitedNetworkId != y1.networkId || !bytes.Equal(first.TargetTable, targetTable) || first.AcceptStatus != "" {
			t.Fatalf("the first claim: %+v, %v", first, err)
		}
		if invite := GetNetworkAclInvite(ctx, codeHash); invite == nil || invite.UseCount != 1 {
			t.Fatalf("after the first claim: %+v", invite)
		}
		// y1's lost answer, claimed again: the same share, no use taken
		again, err := aclShareTestClaim(y1, codeHash)
		if err != nil || again.ShareId != first.ShareId {
			t.Fatalf("y1's repeat: %+v, %v", again, err)
		}
		if invite := GetNetworkAclInvite(ctx, codeHash); invite == nil || invite.UseCount != 1 {
			t.Fatalf("after y1's repeat: %+v", invite)
		}

		second, err := aclShareTestClaim(y2, codeHash)
		if err != nil || second.ShareId == first.ShareId || second.NetworkId != x.networkId || *second.InvitedNetworkId != y2.networkId ||
			!bytes.Equal(second.TargetTable, targetTable) || second.TargetTableVersion != 1 {
			t.Fatalf("the second claim: %+v, %v", second, err)
		}
		for range 2 {
			if invite := GetNetworkAclInvite(ctx, codeHash); invite == nil || invite.UseCount != 0 {
				t.Fatalf("after the last use: %+v", invite)
			}
			if _, err := aclShareTestClaim(y3, codeHash); bridgeShareTestStatus(err) != "404" {
				t.Errorf("a claim past the last use: %v", err)
			}
		}
		for y, claimed := range map[*bridgeShareTestSide]server.Id{y1: first.ShareId, y2: second.ShareId} {
			if again, err := aclShareTestClaim(y, codeHash); err != nil || again.ShareId != claimed {
				t.Errorf("a repeat past the last use: %+v, %v", again, err)
			}
		}
		// y3's refusal took nothing from the networks that hold shares of it
		for name, repeat := range map[string]struct {
			side  *bridgeShareTestSide
			share server.Id
		}{"y1": {side: y1, share: first.ShareId}, "y2": {side: y2, share: second.ShareId}} {
			if again, err := aclShareTestClaim(repeat.side, codeHash); err != nil || again.ShareId != repeat.share {
				t.Errorf("%s's repeat past the last use: %+v, %v", name, again, err)
			}
		}
		if invite := GetNetworkAclInvite(ctx, codeHash); invite == nil || invite.UseCount != 0 {
			t.Errorf("after the last use: %+v", invite)
		}
		// each share is its own network's: y1's is not y2's to read
		if _, err := GetNetworkBridgeShareForSidecar(second.ShareId, y1.clientSession); bridgeShareTestStatus(err) != "404" {
			t.Errorf("y1 reading y2's share: %v", err)
		}
	})
}

// A code for several networks ends with any share claimed with it, the first
// claim's or a later one's, that the sharing network ends: the network whose share
// ended binds itself to no new one with the uses left. Where the invited network
// ends its share the code stands for the others it was given to (decision 1438).
// The other networks' shares and the sharing network's other codes stand.
func TestEndingAShareOfAnyClaimDecidesItsCode(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		for name, ending := range map[string]struct {
			later     bool
			byInvited bool
		}{
			"the first claim's, by the sharing network": {},
			"the first claim's, by the invited network": {byInvited: true},
			"a later claim's, by the sharing network":   {later: true},
			"a later claim's, by the invited network":   {later: true, byInvited: true},
		} {
			x := newBridgeShareTestSide(t, ctx)
			y, z := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
			_, codeHash, _, _ := aclShareTestInvite(t, x, 3, 0)
			_, otherHash, _, _ := aclShareTestInvite(t, x, 1, 0)
			first, err := aclShareTestClaim(y, codeHash)
			if err != nil {
				t.Fatalf("%s: the first claim: %v", name, err)
			}
			second, err := aclShareTestClaim(z, codeHash)
			if err != nil || second.ShareId == first.ShareId {
				t.Fatalf("%s: the second claim: %+v, %v", name, second, err)
			}
			ended, endedSide, kept, keptSide := first, y, second, z
			if ending.later {
				ended, endedSide, kept, keptSide = second, z, first, y
			}
			by := x
			if ending.byInvited {
				by = endedSide
			}
			if err := EndNetworkBridgeShare(ctx, ended.ShareId, by.networkId); err != nil {
				t.Fatalf("%s: the end: %v", name, err)
			}
			invite := GetNetworkAclInvite(ctx, codeHash)
			if ending.byInvited {
				if invite == nil || invite.UseCount != 1 || invite.ShareId == ended.ShareId {
					t.Errorf("%s: the sharing network's code: %+v", name, invite)
				}
			} else {
				if again, err := aclShareTestClaim(endedSide, codeHash); bridgeShareTestStatus(err) != "404" {
					t.Errorf("%s: the ended share's network claimed the code again: %+v, %v", name, again, err)
				}
				if invite != nil {
					t.Errorf("%s: the ended share's code still admits a network: %+v", name, invite)
				}
			}
			if share, err := GetNetworkBridgeShareForSidecar(kept.ShareId, keptSide.clientSession); err != nil || share.ShareId != kept.ShareId {
				t.Errorf("%s: the other network's share: %+v, %v", name, share, err)
			}
			if invite := GetNetworkAclInvite(ctx, otherHash); invite == nil || invite.UseCount != 1 {
				t.Errorf("%s: the sharing network's other code: %+v", name, invite)
			}
		}
	})
}

// A code for one network, as an invite's is unless it says more: the claim whose
// answer was lost, or whose accept a kill cut off, is repeated and answers the
// share, before and after its completion, until the window closes; then the row
// goes and nobody claims it.
func TestNetworkAclInviteOfOneUseAnswersItsHolderAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x := newBridgeShareTestSide(t, ctx)
		y, other := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		_, codeHash, invited, targetTable := aclShareTestInvite(t, x, 1, 0)
		now := server.NowUtc()

		if first, err := aclShareTestClaim(y, codeHash); err != nil || first.ShareId != invited.ShareId {
			t.Fatalf("the claim: %+v, %v", first, err)
		}
		again, err := aclShareTestClaim(y, codeHash)
		if err != nil || again.ShareId != invited.ShareId || !bytes.Equal(again.TargetTable, targetTable) || again.AcceptStatus != "" {
			t.Fatalf("the claim repeated: %+v, %v", again, err)
		}
		if _, err := aclShareTestClaim(other, codeHash); bridgeShareTestStatus(err) != "404" {
			t.Errorf("another network's claim of a code that is used up: %v", err)
		}
		if _, err := AclAcceptInvite(&AclAcceptInviteArgs{
			ShareId: &invited.ShareId, AliasTable: bridgeShareTestSeal(t, []byte("aliases")), AliasTableVersion: 1,
			AcceptStatus: NetworkBridgeShareAcceptStatusActive,
		}, y.clientSession); err != nil {
			t.Fatal(err)
		}
		if again, err := aclShareTestClaim(y, codeHash); err != nil || again.AcceptStatus != NetworkBridgeShareAcceptStatusActive {
			t.Errorf("the claim repeated once completed: %+v, %v", again, err)
		}
		if removed := RemoveExpiredNetworkAclInvites(ctx, now.Add(7*24*time.Hour+time.Minute)); removed != 1 || GetNetworkAclInvite(ctx, codeHash) != nil {
			t.Errorf("the sweep past the window removed %d", removed)
		}
		if _, err := aclShareTestClaim(y, codeHash); bridgeShareTestStatus(err) != "404" {
			t.Errorf("a claim past the window: %v", err)
		}
	})
}

// A window past 7 days is refused, none takes 7 days, and a claim after the
// window closes is refused and removes the row; the sweep removes the rest.
func TestNetworkAclInviteWindowIsSevenDaysAtMost(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x := newBridgeShareTestSide(t, ctx)
		y := newBridgeShareTestSide(t, ctx)
		week := int64(7 * 24 * time.Hour / time.Second)
		_, codeHash := aclShareTestCode(t)
		_, err := AclInvite(&AclInviteArgs{
			CodeHash: codeHash, UseCount: 1, WindowSeconds: week + 1,
			TargetTable: bridgeShareTestSeal(t, []byte("targets")), TargetTableVersion: 1,
		}, x.clientSession)
		if status := bridgeShareTestStatus(err); status != "400" {
			t.Errorf("a window past 7 days: %s", status)
		}
		if GetNetworkAclInvite(ctx, codeHash) != nil {
			t.Error("a refused window left a row")
		}
		now := server.NowUtc()
		_, codeHash, result, _ := aclShareTestInvite(t, x, 1, 0)
		if window := result.ExpireTime.Sub(now); window < 7*24*time.Hour-time.Minute || 7*24*time.Hour+time.Minute < window {
			t.Errorf("no window took %v", window)
		}
		_, shortHash, _, _ := aclShareTestInvite(t, x, 1, 60)

		// the window's close, at the claim and at the sweep
		later := now.Add(7*24*time.Hour + time.Hour)
		if _, err := ClaimNetworkAclInvite(ctx, y.networkId, codeHash, nil, later); !errors.Is(err, ErrNetworkAclShareNotFound) {
			t.Errorf("a claim after the window: %v", err)
		}
		if GetNetworkAclInvite(ctx, codeHash) != nil {
			t.Error("a closed window's row outlived its claim")
		}
		if removed := RemoveExpiredNetworkAclInvites(ctx, now.Add(time.Hour)); removed != 1 {
			t.Errorf("the sweep removed %d", removed)
		}
		if GetNetworkAclInvite(ctx, shortHash) != nil {
			t.Error("the sweep left a closed window")
		}
	})
}

// Y completes the share it claimed once, with its aliases and status; a retry
// of the same bytes answers as the first, other bytes are refused, and a share
// Y did not claim is none of Y's.
func TestNetworkAclInviteCompletion(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x := newBridgeShareTestSide(t, ctx)
		y, z := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		_, codeHash, _, _ := aclShareTestInvite(t, x, 1, 0)
		claimed, err := aclShareTestClaim(y, codeHash)
		if err != nil {
			t.Fatal(err)
		}
		aliasTable := bridgeShareTestSeal(t, []byte("aliases"))
		complete := &AclAcceptInviteArgs{ShareId: &claimed.ShareId, AliasTable: aliasTable, AliasTableVersion: 1, AcceptStatus: NetworkBridgeShareAcceptStatusActive}

		if _, err := AclAcceptInvite(complete, z.clientSession); bridgeShareTestStatus(err) != "404" {
			t.Errorf("z completing y's share: %v", err)
		}
		if _, err := AclAcceptInvite(complete, x.clientSession); bridgeShareTestStatus(err) != "404" {
			t.Errorf("x completing its own share: %v", err)
		}
		completed, err := AclAcceptInvite(complete, y.clientSession)
		if err != nil || !bytes.Equal(completed.AliasTable, aliasTable) || completed.AcceptStatus != NetworkBridgeShareAcceptStatusActive || completed.AliasTableVersion != 1 {
			t.Fatalf("y's completion: %+v, %v", completed, err)
		}
		if retried, err := AclAcceptInvite(complete, y.clientSession); err != nil || retried.AcceptStatus != NetworkBridgeShareAcceptStatusActive {
			t.Errorf("a retried completion: %+v, %v", retried, err)
		}
		other := *complete
		other.AliasTable = bridgeShareTestSeal(t, []byte("other aliases"))
		if _, err := AclAcceptInvite(&other, y.clientSession); bridgeShareTestStatus(err) != "409" {
			t.Errorf("a second completion: %v", err)
		}
		for name, bad := range map[string]*AclAcceptInviteArgs{
			"no table":     {ShareId: &claimed.ShareId, AliasTableVersion: 1, AcceptStatus: NetworkBridgeShareAcceptStatusActive},
			"no status":    {ShareId: &claimed.ShareId, AliasTable: aliasTable, AliasTableVersion: 1},
			"a version 0":  {ShareId: &claimed.ShareId, AliasTable: aliasTable, AcceptStatus: NetworkBridgeShareAcceptStatusActive},
			"tables alone": {AliasTable: aliasTable, AliasTableVersion: 1, AcceptStatus: NetworkBridgeShareAcceptStatusActive},
		} {
			if _, err := AclAcceptInvite(bad, y.clientSession); bridgeShareTestStatus(err) != "400" {
				t.Errorf("%s: %v", name, err)
			}
		}
		// a refusal is a completion too
		_, refusedHash, _, _ := aclShareTestInvite(t, x, 1, 0)
		refused, err := aclShareTestClaim(z, refusedHash)
		if err != nil {
			t.Fatal(err)
		}
		shortfall := bridgeShareTestSeal(t, []byte("shortfall"))
		result, err := AclAcceptInvite(&AclAcceptInviteArgs{ShareId: &refused.ShareId, AliasTable: shortfall, AliasTableVersion: 1, AcceptStatus: NetworkBridgeShareAcceptStatusRefusedNoSpace}, z.clientSession)
		if err != nil || result.AcceptStatus != NetworkBridgeShareAcceptStatusRefusedNoSpace {
			t.Errorf("a refusal: %+v, %v", result, err)
		}
	})
}

// A network claims nothing of its own invite, a bearer that is no sidecar
// files and claims nothing, and a plan without acl_network_shares refuses both
// sides.
func TestNetworkAclInviteRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x := newBridgeShareTestSide(t, ctx)
		y := newBridgeShareTestSide(t, ctx)
		_, codeHash, _, targetTable := aclShareTestInvite(t, x, 1, 0)
		if _, err := aclShareTestClaim(x, codeHash); bridgeShareTestStatus(err) != "400" {
			t.Errorf("x claiming its own invite: %v", err)
		}

		appClientId := server.NewId()
		app := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: y.networkId, ClientId: &appClientId})
		if _, err := aclShareTestClaim(&bridgeShareTestSide{networkId: y.networkId, clientSession: app}, codeHash); bridgeShareTestStatus(err) != "403" {
			t.Errorf("a claim by no sidecar: %v", err)
		}
		_, otherHash := aclShareTestCode(t)
		if _, err := AclInvite(&AclInviteArgs{CodeHash: otherHash, UseCount: 1, TargetTable: targetTable, TargetTableVersion: 1}, app); bridgeShareTestStatus(err) != "403" {
			t.Errorf("an invite by no sidecar: %v", err)
		}
		for name, useCount := range map[string]int{"no use": 0, "past the most": DefaultNetworkAclShareSettings().UseMaxCount + 1} {
			_, hash := aclShareTestCode(t)
			if _, err := AclInvite(&AclInviteArgs{CodeHash: hash, UseCount: useCount, TargetTable: targetTable, TargetTableVersion: 1}, x.clientSession); bridgeShareTestStatus(err) != "400" {
				t.Errorf("%s: %v", name, err)
			}
		}

		// §21.7's standing refuses x's invite and a claim of an invite x filed
		restore := Testing_SetNetworkBridgeShareOutboundCheck(func(ctx context.Context, networkId server.Id) (bool, error) {
			return networkId != x.networkId, nil
		})
		_, standingHash := aclShareTestCode(t)
		if _, err := AclInvite(&AclInviteArgs{CodeHash: standingHash, UseCount: 1, TargetTable: targetTable, TargetTableVersion: 1}, x.clientSession); bridgeShareTestStatus(err) != "403" {
			t.Errorf("an invite under probation: %v", err)
		}
		if _, err := aclShareTestClaim(y, codeHash); bridgeShareTestStatus(err) != "403" {
			t.Errorf("a claim of an invite under probation: %v", err)
		}
		restore()

		// a plan that includes no shares
		defer Testing_SetEnforceSidecarLimits(true)()
		defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{networkAclShareLimitKey: 0})()
		defer Testing_SetSidecarLimits(NetworkTierPro, map[string]int64{networkAclShareLimitKey: 0})()
		defer Testing_SetSidecarLimits(NetworkTierTeam, map[string]int64{networkAclShareLimitKey: 0})()
		_, tierHash := aclShareTestCode(t)
		if _, err := AclInvite(&AclInviteArgs{CodeHash: tierHash, UseCount: 1, TargetTable: targetTable, TargetTableVersion: 1}, x.clientSession); bridgeShareTestStatus(err) != "403" {
			t.Errorf("an invite on a plan without shares: %v", err)
		}
		if _, err := aclShareTestClaim(y, codeHash); bridgeShareTestStatus(err) != "403" {
			t.Errorf("a claim on a plan without shares: %v", err)
		}
		if invite := GetNetworkAclInvite(ctx, codeHash); invite == nil || invite.UseCount != 1 {
			t.Errorf("a refused claim took a use: %+v", invite)
		}
	})
}

// y's look through the route.
func aclShareTestLook(y *bridgeShareTestSide, codeHash []byte) (*AclLookInviteResult, error) {
	return AclLookInvite(&AclAcceptInviteArgs{CodeHash: codeHash, Look: true}, y.clientSession)
}

// Every column of every invite and share, as text, for a call that may write
// nothing.
func aclShareTestRows(t testing.TB, ctx context.Context) string {
	t.Helper()
	rows := ""
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT
				COALESCE((SELECT string_agg(network_acl_share::text, E'\n' ORDER BY code_hash) FROM network_acl_share), '') ||
				E'\n\n' ||
				COALESCE((SELECT string_agg(network_bridge_share::text, E'\n' ORDER BY share_id) FROM network_bridge_share), '')
		`).Scan(&rows))
	})
	return rows
}

// Closes the code's window a minute ago.
func aclShareTestExpire(t testing.TB, ctx context.Context, codeHash []byte) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_acl_share SET expire_time = $2 WHERE code_hash = $1`, codeHash, server.NowUtc().Add(-time.Minute)))
	})
}

// A look shows what a claim would bind and who offers it, and however often and
// by however many it is made it takes no use, binds nobody and changes no row.
func TestNetworkAclLookTakesNoUseAndBindsNobody(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x := newBridgeShareTestSide(t, ctx)
		y, z := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		Testing_CreateNetwork(ctx, x.networkId, "sharing-network", server.NewId())
		_, codeHash, invited, targetTable := aclShareTestInvite(t, x, 1, 0)

		before := aclShareTestRows(t, ctx)
		for _, side := range []*bridgeShareTestSide{y, z, y} {
			look, err := aclShareTestLook(side, codeHash)
			if err != nil || look.NetworkId != x.networkId || look.NetworkName != "sharing-network" ||
				!bytes.Equal(look.TargetTable, targetTable) || look.TargetTableVersion != 1 || !look.ExpireTime.Equal(invited.ExpireTime) {
				t.Fatalf("a look: %+v, %v", look, err)
			}
		}
		if after := aclShareTestRows(t, ctx); after != before {
			t.Fatalf("a look changed a row:\n%s\nwas\n%s", after, before)
		}
		if claimed, err := aclShareTestClaim(y, codeHash); err != nil || claimed.ShareId != invited.ShareId {
			t.Errorf("the claim after the looks: %+v, %v", claimed, err)
		}
	})
}

// A code that is unknown, spent, expired or withdrawn, and one whose network's
// standing refuses outbound shares or does not read, all answer a look with the
// same bytes, and none of those looks changes a row.
func TestNetworkAclLookAnswersEveryDeadCodeAlike(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		x, held, unread := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		y, z := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		allow := Testing_SetNetworkBridgeShareOutboundCheck(func(ctx context.Context, networkId server.Id) (bool, error) {
			return true, nil
		})
		defer allow()
		_, unknown := aclShareTestCode(t)
		_, spent, _, _ := aclShareTestInvite(t, x, 1, 0)
		if _, err := aclShareTestClaim(z, spent); err != nil {
			t.Fatal(err)
		}
		_, expired, _, _ := aclShareTestInvite(t, x, 1, 0)
		aclShareTestExpire(t, ctx, expired)
		_, withdrawn, invited, _ := aclShareTestInvite(t, x, 1, 0)
		if !RemoveNetworkBridgeShare(ctx, invited.ShareId) {
			t.Fatal("no share to withdraw")
		}
		_, heldHash, _, _ := aclShareTestInvite(t, held, 1, 0)
		_, unreadHash, _, _ := aclShareTestInvite(t, unread, 1, 0)
		Testing_SetNetworkBridgeShareOutboundCheck(func(ctx context.Context, networkId server.Id) (bool, error) {
			if networkId == unread.networkId {
				return true, errors.New("standing unreadable")
			}
			return networkId != held.networkId, nil
		})

		before := aclShareTestRows(t, ctx)
		_, want := aclShareTestLook(y, unknown)
		if bridgeShareTestStatus(want) != "404" {
			t.Fatalf("an unknown code: %v", want)
		}
		for name, codeHash := range map[string][]byte{
			"spent": spent, "expired": expired, "withdrawn": withdrawn, "of a held network": heldHash, "of a network that does not read": unreadHash,
		} {
			look, err := aclShareTestLook(y, codeHash)
			if look != nil || err == nil || err.Error() != want.Error() {
				t.Errorf("a code %s answers %+v, %v; an unknown one %v", name, look, err, want)
			}
		}
		if after := aclShareTestRows(t, ctx); after != before {
			t.Errorf("a refused look changed a row:\n%s\nwas\n%s", after, before)
		}
	})
}

// A look is a sidecar's, of a network whose plan includes shares, and of another
// network's code; a body that also claims or completes is refused, and a look that
// reaches the claim's handler is never taken for a claim.
func TestNetworkAclLookRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x, y := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		_, codeHash, invited, _ := aclShareTestInvite(t, x, 1, 0)
		_, unknown := aclShareTestCode(t)
		before := aclShareTestRows(t, ctx)

		if _, err := aclShareTestLook(x, codeHash); bridgeShareTestStatus(err) != "400" {
			t.Errorf("x's look at its own code: %v", err)
		}
		appClientId := server.NewId()
		app := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: y.networkId, ClientId: &appClientId})
		if _, err := aclShareTestLook(&bridgeShareTestSide{networkId: y.networkId, clientSession: app}, codeHash); bridgeShareTestStatus(err) != "403" {
			t.Errorf("a look by no sidecar: %v", err)
		}
		tableSha256 := sha256.Sum256([]byte("a table"))
		for name, bad := range map[string]*AclAcceptInviteArgs{
			"no code":         {Look: true},
			"a short code":    {Look: true, CodeHash: codeHash[:31]},
			"a table's hash":  {Look: true, CodeHash: codeHash, TargetTableSha256: tableSha256[:]},
			"a share":         {Look: true, CodeHash: codeHash, ShareId: &invited.ShareId},
			"an alias table":  {Look: true, CodeHash: codeHash, AliasTable: []byte{1}},
			"a version":       {Look: true, CodeHash: codeHash, AliasTableVersion: 1},
			"a status":        {Look: true, CodeHash: codeHash, AcceptStatus: NetworkBridgeShareAcceptStatusActive},
			"no look at all":  {CodeHash: codeHash},
			"no body to read": nil,
		} {
			if _, err := AclLookInvite(bad, y.clientSession); bridgeShareTestStatus(err) != "400" {
				t.Errorf("a look with %s: %v", name, err)
			}
		}
		if _, err := AclAcceptInvite(&AclAcceptInviteArgs{CodeHash: codeHash, Look: true}, y.clientSession); bridgeShareTestStatus(err) != "400" {
			t.Errorf("a look at the claim's handler: %v", err)
		}

		// the caller's plan is read before the code, so it learns of no code
		defer Testing_SetEnforceSidecarLimits(true)()
		defer Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{networkAclShareLimitKey: 0})()
		_, liveErr := aclShareTestLook(y, codeHash)
		_, unknownErr := aclShareTestLook(y, unknown)
		if bridgeShareTestStatus(liveErr) != "403" || unknownErr == nil || liveErr.Error() != unknownErr.Error() {
			t.Errorf("a plan without shares: a live code %v, an unknown one %v", liveErr, unknownErr)
		}
		if after := aclShareTestRows(t, ctx); after != before {
			t.Errorf("a refused look changed a row:\n%s\nwas\n%s", after, before)
		}
	})
}

// An accept that was cut off is finished: the network that claimed a code's last
// use still looks at it and claims the same share again, completed or not, while
// any other network finds nothing. Once the share is ended, or the window closed,
// the claimer finds nothing either.
func TestNetworkAclLookServesACutOffAccept(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		for _, end := range []string{"the share's end", "the window's close"} {
			x := newBridgeShareTestSide(t, ctx)
			y, z := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
			_, codeHash, _, targetTable := aclShareTestInvite(t, x, 1, 0)
			_, unknown := aclShareTestCode(t)
			first, err := aclShareTestLook(y, codeHash)
			if err != nil {
				t.Fatal(err)
			}
			claimed, err := aclShareTestClaim(y, codeHash)
			if err != nil {
				t.Fatal(err)
			}
			serves := func(when string) {
				t.Helper()
				look, err := aclShareTestLook(y, codeHash)
				if err != nil || look.NetworkId != first.NetworkId || !bytes.Equal(look.TargetTable, targetTable) || !look.ExpireTime.Equal(first.ExpireTime) {
					t.Errorf("y's look %s: %+v, %v", when, look, err)
				}
				if again, err := aclShareTestClaim(y, codeHash); err != nil || again.ShareId != claimed.ShareId {
					t.Errorf("y's claim %s: %+v, %v", when, again, err)
				}
				if _, err := aclShareTestLook(z, codeHash); bridgeShareTestStatus(err) != "404" {
					t.Errorf("z's look %s: %v", when, err)
				}
			}
			serves("after its claim")
			if _, err := AclAcceptInvite(&AclAcceptInviteArgs{
				ShareId: &claimed.ShareId, AliasTable: bridgeShareTestSeal(t, []byte("aliases")), AliasTableVersion: 1, AcceptStatus: NetworkBridgeShareAcceptStatusActive,
			}, y.clientSession); err != nil {
				t.Fatal(err)
			}
			serves("after its completion")

			if end == "the window's close" {
				aclShareTestExpire(t, ctx, codeHash)
			} else if !RemoveNetworkBridgeShare(ctx, claimed.ShareId) {
				t.Fatal("no share to end")
			}
			_, want := aclShareTestLook(y, unknown)
			if _, err := aclShareTestLook(y, codeHash); err == nil || err.Error() != want.Error() {
				t.Errorf("y's look after %s: %v, want %v", end, err, want)
			}
			if _, err := aclShareTestClaim(y, codeHash); bridgeShareTestStatus(err) != "404" {
				t.Errorf("y's claim after %s: %v", end, err)
			}
		}
	})
}

// A claim that names the hash of another table than the invite's is refused and
// takes no use, so what a person looked at is what they accept; the right hash
// claims, and no hash asks nothing.
func TestNetworkAclClaimOfAnotherTableTakesNoUse(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x, y := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		_, codeHash, invited, targetTable := aclShareTestInvite(t, x, 2, 0)
		other := sha256.Sum256(bridgeShareTestSeal(t, []byte("other targets")))
		right := sha256.Sum256(targetTable)

		before := aclShareTestRows(t, ctx)
		if _, err := AclAcceptInvite(&AclAcceptInviteArgs{CodeHash: codeHash, TargetTableSha256: other[:]}, y.clientSession); bridgeShareTestStatus(err) != "409" {
			t.Errorf("a claim of another table: %v", err)
		}
		if _, err := AclAcceptInvite(&AclAcceptInviteArgs{CodeHash: codeHash, TargetTableSha256: right[:31]}, y.clientSession); bridgeShareTestStatus(err) != "400" {
			t.Errorf("a claim with a short hash: %v", err)
		}
		if after := aclShareTestRows(t, ctx); after != before {
			t.Fatalf("a refused claim changed a row:\n%s\nwas\n%s", after, before)
		}
		claimed, err := AclAcceptInvite(&AclAcceptInviteArgs{CodeHash: codeHash, TargetTableSha256: right[:]}, y.clientSession)
		if err != nil || claimed.ShareId != invited.ShareId {
			t.Fatalf("a claim of the table looked at: %+v, %v", claimed, err)
		}
		// a repeat is held to it too, and a completion names no table's hash
		if _, err := AclAcceptInvite(&AclAcceptInviteArgs{CodeHash: codeHash, TargetTableSha256: other[:]}, y.clientSession); bridgeShareTestStatus(err) != "409" {
			t.Errorf("a repeat of another table: %v", err)
		}
		if _, err := AclAcceptInvite(&AclAcceptInviteArgs{
			ShareId: &claimed.ShareId, AliasTable: bridgeShareTestSeal(t, []byte("aliases")), AliasTableVersion: 1,
			AcceptStatus: NetworkBridgeShareAcceptStatusActive, TargetTableSha256: right[:],
		}, y.clientSession); bridgeShareTestStatus(err) != "400" {
			t.Errorf("a completion with a table's hash: %v", err)
		}
		if invite := GetNetworkAclInvite(ctx, codeHash); invite == nil || invite.UseCount != 1 {
			t.Errorf("the uses left: %+v", invite)
		}
	})
}

// An invite and a claim that find x's standing still being read wait for it rather than refuse (NET-4).
func TestNetworkAclInviteAndClaimWaitForTheStanding(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		x := newBridgeShareTestSide(t, ctx)
		y := newBridgeShareTestSide(t, ctx)
		unknownCount := 0
		defer Testing_SetNetworkBridgeShareOutboundCheck(func(context.Context, server.Id) (bool, error) {
			if 0 < unknownCount {
				unknownCount -= 1
				return false, ErrAbuseStandingUnknown
			}
			return true, nil
		})()
		_, codeHash := aclShareTestCode(t)
		unknownCount = 2
		if _, err := CreateNetworkAclInvite(ctx, x.networkId, codeHash, 1, 0, bridgeShareTestSeal(t, []byte("targets of the invite")), 1, server.NowUtc()); err != nil || unknownCount != 0 {
			t.Fatalf("an invite ahead of its standing, %d asks unanswered: %v", unknownCount, err)
		}
		unknownCount = 2
		if share, err := ClaimNetworkAclInvite(ctx, y.networkId, codeHash, nil, server.NowUtc()); err != nil || share.NetworkId != x.networkId || unknownCount != 0 {
			t.Fatalf("a claim ahead of the standing, %d asks unanswered: %+v, %v", unknownCount, share, err)
		}
	})
}

// The invites a network filed go with it.
func TestNetworkAclInviteGoesWithItsNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestAllowOutbound(t)
		x := newBridgeShareTestSide(t, ctx)
		other := newBridgeShareTestSide(t, ctx)
		_, codeHash, _, _ := aclShareTestInvite(t, x, 3, 0)
		_, otherHash, _, _ := aclShareTestInvite(t, other, 3, 0)
		server.Tx(ctx, func(tx server.PgTx) {
			removeNetworkAclSharesInTx(ctx, tx, x.networkId)
		})
		if GetNetworkAclInvite(ctx, codeHash) != nil {
			t.Error("x's invite outlived x")
		}
		if GetNetworkAclInvite(ctx, otherHash) == nil {
			t.Error("another network's invite went with x")
		}
	})
}

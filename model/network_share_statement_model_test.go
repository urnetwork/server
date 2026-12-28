//go:build sidecar_pending

package model

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// What each network signs of a share (network_share_statement_model.go), for networks whose own devices hold their logs:
// api has nothing of theirs but these statements to judge a connection by.

// What a device of side's network says of the share: devices have a part in it until end.
type shareStatementTest struct {
	share      *NetworkBridgeShare
	given      bool
	logVersion uint64
	issueTime  time.Time
	end        time.Time
	devices    []server.Id
}

// The statement signed by signer's identity key, after edit.
func (self *shareStatementTest) signed(t testing.TB, signer *bridgeShareTestSide, edit func(statement *bridge.BridgeShareStatement)) []byte {
	t.Helper()
	key := bridge.TestSigningKey("remove-signed " + signer.sidecarId.String())
	keyHash := bridge.SigningKeyHash(key.PublicKey())
	statement := &bridge.BridgeShareStatement{
		ShareId: self.share.ShareId.Bytes(), Side: bridge.BridgeShareSide_BRIDGE_SHARE_SIDE_GIVEN,
		NetworkId: self.share.NetworkId.Bytes(), OtherNetworkId: self.share.InvitedNetworkId.Bytes(),
		TargetTableSha256: sidecar.BridgeShareTableSha256(self.share.TargetTable), AliasTableSha256: sidecar.BridgeShareTableSha256(self.share.AliasTable),
		LogVersion: self.logVersion, IssuedMs: self.issueTime.UnixMilli(),
		Vouchers: []*bridge.BridgeShareVoucher{{SidecarId: signer.sidecarId.Bytes(), IdentityKeySha256: keyHash[:]}},
	}
	if !self.given {
		statement.Side, statement.Vouchers = bridge.BridgeShareSide_BRIDGE_SHARE_SIDE_TAKEN, nil
		statement.NetworkId, statement.OtherNetworkId = statement.OtherNetworkId, statement.NetworkId
	}
	devices := slices.Clone(self.devices)
	slices.SortFunc(devices, func(a server.Id, b server.Id) int { return slices.Compare(a.Bytes(), b.Bytes()) })
	for _, device := range devices {
		statement.Devices = append(statement.Devices, &bridge.BridgeShareDevice{SidecarId: device.Bytes(), EndsMs: self.end.UnixMilli()})
	}
	if edit != nil {
		edit(statement)
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(statement)
	if err != nil {
		t.Fatal(err)
	}
	signature, err := key.SigningKey().Sign(bridge.SignedPurposeBridge, bridge.SignedType_SIGNED_SHARE_STATEMENT, body)
	if err != nil {
		t.Fatal(err)
	}
	signedBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(&bridge.Signed{
		Body: body, SignerId: signer.sidecarId.Bytes(), Signature: signature,
		Type: uint32(bridge.SignedType_SIGNED_SHARE_STATEMENT), PublicKey: key.PublicKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return signedBytes
}

func shareStatementTestPut(share *NetworkBridgeShare, side *bridgeShareTestSide, signedBytes []byte) error {
	_, err := PutNetworkShareStatementForSidecar(share.ShareId, &PutNetworkShareStatementArgs{Statement: signedBytes}, side.clientSession)
	return err
}

// The rows of both statement tables for the share.
func shareStatementTestRows(ctx context.Context, shareId server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT
					(SELECT COUNT(*) FROM network_bridge_share_statement WHERE share_id = $1) +
					(SELECT COUNT(*) FROM network_bridge_share_device WHERE share_id = $1)
			`,
			shareId,
		).Scan(&count))
	})
	return
}

// A connection between two networks whose own devices hold their logs is the share's exactly while each network's admin's
// device says so: the host by the one, the device that dials by the other, each until its end. With no word, or one of
// the two, nothing passes; and the share's end takes both words with it.
func TestAShareBetweenNetworksThatHoldTheirOwnLogs(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		bridgeShareTestAllowOutbound(t)
		networks := newBridgeShareTestNetworks(t, ctx, newBridgeShareTestStates(t), 3)
		x, y, z := networks[0], networks[1], networks[2]
		for _, network := range networks {
			if local, _, err := NetworkLogLocal(ctx, network.networkId); err != nil || !local {
				t.Fatalf("a network's log is not its own: %t, %v", local, err)
			}
		}
		xDevice := x.device(x.owner, x.admit(x.memberId), false)
		yDevice := y.device(y.owner, y.admit(y.memberId), false)
		zDevice := z.device(z.owner, z.admit(z.memberId), false)
		shareId, _, _ := bridgeShareTestAccepted(t, ctx, xDevice, yDevice, NetworkBridgeShareAcceptStatusActive)
		share, err := GetNetworkBridgeShare(ctx, shareId)
		if err != nil {
			t.Fatal(err)
		}
		host, dialer := server.NewId(), server.NewId()
		now := server.NowUtc()
		covers := func(host *server.Id, device *server.Id, at time.Time) bool {
			return NetworkBridgeShareCovers(ctx, &NetworkBridgeSharePair{SharingNetworkId: x.networkId, InvitedNetworkId: y.networkId, Host: host, Device: device}, at)
		}
		given := &shareStatementTest{share: share, given: true, logVersion: 7, issueTime: now, end: now.Add(time.Hour), devices: []server.Id{host, server.NewId()}}
		taken := &shareStatementTest{share: share, logVersion: 3, issueTime: now, end: now.Add(2 * time.Hour), devices: []server.Id{dialer}}

		if covers(&host, &dialer, now) || covers(&host, nil, now) || covers(nil, &dialer, now) {
			t.Error("a share nobody said a word of covers a pair")
		}
		if err := shareStatementTestPut(share, xDevice, given.signed(t, xDevice, nil)); err != nil {
			t.Fatalf("x's word: %v", err)
		}
		if covers(&host, &dialer, now) || !covers(&host, nil, now) {
			t.Error("x's word alone: it stands for x and for nobody else")
		}
		if err := shareStatementTestPut(share, yDevice, taken.signed(t, yDevice, nil)); err != nil {
			t.Fatalf("y's word: %v", err)
		}
		if !covers(&host, &dialer, now) || !covers(&host, &dialer, now.Add(59*time.Minute)) {
			t.Error("both words cover no pair")
		}
		stranger := server.NewId()
		if covers(&stranger, &dialer, now) || covers(&host, &stranger, now) || covers(&dialer, &host, now) || covers(&host, &dialer, now.Add(61*time.Minute)) {
			t.Error("a device neither names, or one whose end has come, is covered")
		}
		if NetworkBridgeShareCovers(ctx, &NetworkBridgeSharePair{SharingNetworkId: y.networkId, InvitedNetworkId: x.networkId, Host: &dialer, Device: &host}, now) {
			t.Error("the share covers the other way")
		}

		// x never learns which of y's devices use the share
		xShares, _ := bridgeShareTestList(t, xDevice)
		yShares, _ := bridgeShareTestList(t, yDevice)
		if len(xShares.Shares) != 1 || xShares.Shares[0].GivenStatement == nil || xShares.Shares[0].TakenStatement != nil {
			t.Errorf("x lists %+v", xShares.Shares[0])
		}
		if len(yShares.Shares) != 1 || yShares.Shares[0].GivenStatement == nil || yShares.Shares[0].TakenStatement == nil {
			t.Errorf("y lists %+v", yShares.Shares[0])
		}
		if brief, err := GetNetworkBridgeSharesForSidecar(false, yDevice.clientSession); err != nil || len(brief.Shares) != 1 || brief.Shares[0].GivenStatement != nil || brief.Shares[0].TakenStatement != nil {
			t.Errorf("y's list without the statements: %+v, %v", brief, err)
		}

		// a word that takes the host off is the newer one's
		off := *given
		off.logVersion, off.devices = 8, nil
		if err := shareStatementTestPut(share, xDevice, off.signed(t, xDevice, nil)); err != nil || covers(&host, &dialer, now) {
			t.Errorf("x took its host off: %v", err)
		}
		if err := shareStatementTestPut(share, xDevice, given.signed(t, xDevice, nil)); bridgeShareTestStatus(err) != "409" || shareStatementTestCode(t, err) != networkShareStatementCodeOld || covers(&host, &dialer, now) {
			t.Errorf("the older word again: %v", err)
		}
		if err := shareStatementTestPut(share, zDevice, given.signed(t, zDevice, nil)); bridgeShareTestStatus(err) != "404" {
			t.Errorf("a third network's word: %v", err)
		}

		if rows := shareStatementTestRows(ctx, shareId); rows == 0 {
			t.Fatal("no row of the statements")
		}
		if err := EndNetworkBridgeShare(ctx, shareId, y.networkId); err != nil {
			t.Fatal(err)
		}
		if rows := shareStatementTestRows(ctx, shareId); rows != 0 || covers(nil, &dialer, now) {
			t.Errorf("%d rows after the end", rows)
		}
		if err := shareStatementTestPut(share, yDevice, taken.signed(t, yDevice, nil)); bridgeShareTestStatus(err) != "404" {
			t.Errorf("a word on an ended share: %v", err)
		}
	})
}

// The code a statement's refusal answers its body with, "" for one with none.
func shareStatementTestCode(t testing.TB, err error) string {
	t.Helper()
	return aclShareTestRefusalCode(t, err)
}

// A word counts only from a device of an Owner or Admin, signed by its own key, about its own side of this very share as
// it stands; and only while that device stands. One that is gone keeps no other from speaking.
func TestWhoseWordOfAShareCounts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		bridgeShareTestAllowOutbound(t)
		networks := newBridgeShareTestNetworks(t, ctx, newBridgeShareTestStates(t), 2)
		x, y := networks[0], networks[1]
		first, second := x.device(x.owner, x.admit(x.memberId), false), x.device(x.owner, x.admit(x.memberId), false)
		yDevice := y.device(y.owner, y.admit(y.memberId), false)
		shareId, _, _ := bridgeShareTestAccepted(t, ctx, first, yDevice, NetworkBridgeShareAcceptStatusActive)
		otherId, _, _ := bridgeShareTestAccepted(t, ctx, first, yDevice, NetworkBridgeShareAcceptStatusActive)
		refusedId, _, _ := bridgeShareTestAccepted(t, ctx, first, yDevice, NetworkBridgeShareAcceptStatusRefusedNoSpace)
		read := func(shareId server.Id) *NetworkBridgeShare {
			share, err := GetNetworkBridgeShare(ctx, shareId)
			if err != nil {
				t.Fatal(err)
			}
			return share
		}
		share := read(shareId)
		host, now := server.NewId(), server.NowUtc()
		covers := func() bool {
			return NetworkBridgeShareCovers(ctx, &NetworkBridgeSharePair{SharingNetworkId: x.networkId, InvitedNetworkId: y.networkId, Host: &host}, now)
		}
		word := &shareStatementTest{share: share, given: true, logVersion: 1000, issueTime: now, end: now.Add(time.Hour), devices: []server.Id{host}}

		agent := x.device(x.owner, x.admit(x.view.AddMember(bridge.MemberRole_MEMBER_ROLE_OWNER)), false)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client_owner SET tagged = true WHERE client_id = $1`, *agent.clientSession.ByJwt.ClientId))
		})
		if err := shareStatementTestPut(share, agent, word.signed(t, agent, nil)); bridgeShareTestStatus(err) != "403" {
			t.Errorf("an agent's word: %v", err)
		}
		tampered := word.signed(t, first, nil)
		tampered[len(tampered)/2] ^= 1
		other, late := *word, *word
		other.share = read(otherId)
		late.issueTime = now.Add(time.Hour)
		for name, signedBytes := range map[string][]byte{
			"nothing":                    nil,
			"bytes changed on the way":   tampered,
			"another device's word":      word.signed(t, second, nil),
			"a word on another share":    other.signed(t, first, nil),
			"a word dated in an hour":    late.signed(t, first, nil),
			"the other network's side":   (&shareStatementTest{share: share, logVersion: 1, issueTime: now, end: now.Add(time.Hour)}).signed(t, first, nil),
			"a table the share had once": word.signed(t, first, func(statement *bridge.BridgeShareStatement) { statement.AliasTableSha256 = make([]byte, 32) }),
		} {
			if err := shareStatementTestPut(share, first, signedBytes); bridgeShareTestStatus(err) != "409" || shareStatementTestCode(t, err) != networkShareStatementCodeRefused || covers() {
				t.Errorf("%s: %v", name, err)
			}
		}
		refused := *word
		refused.share = read(refusedId)
		if err := shareStatementTestPut(refused.share, first, refused.signed(t, first, nil)); bridgeShareTestStatus(err) != "409" {
			t.Errorf("a word on a share the other side refused: %v", err)
		}

		// signed once: another signature of the same word is other bytes
		firstWord := word.signed(t, first, nil)
		for range 2 {
			// the same bytes again are no second word
			if err := shareStatementTestPut(share, first, firstWord); err != nil || !covers() {
				t.Fatalf("the first device's word: %v", err)
			}
		}
		behind := *word
		behind.logVersion = 12
		if err := shareStatementTestPut(share, second, behind.signed(t, second, nil)); bridgeShareTestStatus(err) != "409" {
			t.Errorf("a device behind the first one: %v", err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE sidecar_identity SET status = 'revoked' WHERE sidecar_id = $1`, first.sidecarId))
		})
		if covers() {
			t.Error("the word of a device that is gone still counts")
		}
		if err := shareStatementTestPut(share, second, behind.signed(t, second, nil)); err != nil || !covers() {
			t.Errorf("the second device's word after the first one is gone: %v", err)
		}
	})
}

// A network that shares, or takes a share, is asked for its plan and its standing, and never for where its log is: an
// invite, a look and a claim go through with either's storage at home, and a move there later ends and pauses nothing.
func TestNetworkAclSharesGoWhereverTheLogsAre(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestPlans(t)
		bridgeShareTestAllowOutbound(t)
		t.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{MoveHome: true}))
		x, y := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		for name, side := range map[string]*bridgeShareTestSide{"share-home-x": x, "share-home-y": y} {
			Testing_CreateNetwork(ctx, side.networkId, name, server.NewId())
			testingLogMoved(t, ctx, side.networkId)
			if local, _, err := NetworkLogLocal(ctx, side.networkId); err != nil || !local {
				t.Fatalf("%s's log is not its own: %t, %v", name, local, err)
			}
		}
		_, codeHash, _, _ := aclShareTestInvite(t, x, 1, 0)
		if _, err := aclShareTestLook(y, codeHash); err != nil {
			t.Errorf("a look: %v", err)
		}
		if _, err := aclShareTestClaim(y, codeHash); err != nil {
			t.Errorf("a claim: %v", err)
		}
		bridgeShareTestAccepted(t, ctx, x, y, NetworkBridgeShareAcceptStatusActive)
		for name, side := range map[string]*bridgeShareTestSide{"x": x, "y": y} {
			shares, body := bridgeShareTestList(t, side)
			if len(shares.Shares) != 2 || strings.Contains(body, "paused") {
				t.Errorf("%s lists %s", name, body)
			}
		}
		if err := CheckNetworkShareCarries(ctx, x.networkId, y.networkId); err != nil {
			t.Errorf("the share's contract: %v", err)
		}
		if err := shareStatementTestPut(&NetworkBridgeShare{ShareId: server.NewId()}, x, nil); bridgeShareTestStatus(err) != "404" || errors.Is(err, ErrNetworkShareStatementRefused) {
			t.Errorf("a word on a share that never was: %v", err)
		}
	})
}

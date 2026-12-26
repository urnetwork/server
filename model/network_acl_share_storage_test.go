//go:build sidecar_pending

package model

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// The code a refusal answers its body with, "" for one with none.
func aclShareTestRefusalCode(t testing.TB, err error) string {
	t.Helper()
	var body interface{ HttpErrorResultBody() any }
	if !errors.As(err, &body) {
		return ""
	}
	encoded, marshalErr := json.Marshal(body.HttpErrorResultBody())
	refusal := struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}{}
	if marshalErr != nil || json.Unmarshal(encoded, &refusal) != nil || refusal.Error == "" {
		t.Fatalf("the refusal's body: %s", encoded)
	}
	return refusal.Code
}

// The contract gate judges a share by both networks' logs as api holds them, and api holds nothing of a network whose
// own devices keep its log, on Pro as on Community. So such a network makes no invite, and looks at and claims none,
// with its reason; nothing is filed and no use is taken. One that moves its log home later keeps its shares, paused:
// it is told why, the other network only that it is the other side's, and its open invites are no live ones.
func TestNetworkAclSharesNeedTheLogWithUs(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		bridgeShareTestPlans(t)
		t.Cleanup(Testing_SetSidecarLimits(NetworkTierPro, map[string]int64{networkAclShareLimitKey: 1}))
		bridgeShareTestAllowOutbound(t)
		side := func(name string, pro bool, held bool) *bridgeShareTestSide {
			side := newBridgeShareTestSide(t, ctx)
			Testing_CreateNetwork(ctx, side.networkId, name, server.NewId())
			if pro {
				testingAddProSubscriptionBalance(ctx, side.networkId, now.Add(-time.Hour), now.AddDate(1, 0, 0))
				UpdateProNetwork(ctx, side.networkId)
			}
			if held {
				chain := sha256.Sum256([]byte(name))
				if _, err := AdvanceNetworkAclHead(ctx, side.networkId, 1, chain[:], false); err != nil {
					t.Fatal(err)
				}
			}
			return side
		}
		x, y := side("share-held-x", true, true), side("share-held-y", false, true)
		t.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true, MoveHome: true}))
		_, codeHash, _, targetTable := aclShareTestInvite(t, x, 1, 0)

		for name, home := range map[string]*bridgeShareTestSide{
			"Community": side("share-home-free", false, false),
			"Pro":       side("share-home-pro", true, false),
		} {
			_, homeHash := aclShareTestCode(t)
			_, inviteErr := AclInvite(&AclInviteArgs{CodeHash: homeHash, UseCount: 1, TargetTable: targetTable, TargetTableVersion: 1}, home.clientSession)
			_, lookErr := aclShareTestLook(home, codeHash)
			_, claimErr := aclShareTestClaim(home, codeHash)
			for act, err := range map[string]error{"invite": inviteErr, "look": lookErr, "claim": claimErr} {
				if bridgeShareTestStatus(err) != "403" || !errors.Is(err, ErrNetworkAclShareOwnStorage) || aclShareTestRefusalCode(t, err) != networkAclShareCodeOwnStorage {
					t.Errorf("%s's %s: %v", name, act, err)
				}
			}
			if invite := GetNetworkAclInvite(ctx, homeHash); invite != nil {
				t.Errorf("%s's invite was filed: %+v", name, invite)
			}
		}
		if invite := GetNetworkAclInvite(ctx, codeHash); invite == nil || invite.UseCount != 1 {
			t.Errorf("the refused claims left %+v", invite)
		}
		if _, err := aclShareTestLook(y, codeHash); err != nil {
			t.Errorf("y's look: %v", err)
		}

		bridgeShareTestAccepted(t, ctx, x, y, NetworkBridgeShareAcceptStatusActive)
		paused := func(side *bridgeShareTestSide) NetworkBridgeSharePaused {
			shares, _ := bridgeShareTestList(t, side)
			for _, share := range shares.Shares {
				if share.InvitedNetworkId != nil {
					return share.Paused
				}
			}
			t.Fatal("the share is not listed")
			return ""
		}
		if xPaused, yPaused := paused(x), paused(y); xPaused != "" || yPaused != "" {
			t.Errorf("before the move x reads %q, y reads %q", xPaused, yPaused)
		}
		testingLogMoved(t, ctx, x.networkId)
		if xPaused, yPaused := paused(x), paused(y); xPaused != NetworkBridgeSharePausedOwnStorage || yPaused != NetworkBridgeSharePausedOtherNetwork {
			t.Errorf("after x's move x reads %q, y reads %q", xPaused, yPaused)
		}
		_, unknownHash := aclShareTestCode(t)
		_, unknownErr := aclShareTestLook(y, unknownHash)
		_, lookErr := aclShareTestLook(y, codeHash)
		_, claimErr := aclShareTestClaim(y, codeHash)
		if unknownErr == nil || lookErr == nil || claimErr == nil || lookErr.Error() != unknownErr.Error() || claimErr.Error() != unknownErr.Error() {
			t.Errorf("x's invite after its move: a look %v, a claim %v, an unknown code %v", lookErr, claimErr, unknownErr)
		}
	})
}

// A refusal that is the caller's own network's names its reason, and the other network's never does.
func TestNetworkAclShareRefusalsNameTheCallersReason(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bridgeShareTestPlans(t)
		allowed := true
		t.Cleanup(Testing_SetNetworkBridgeShareOutboundCheck(func(ctx context.Context, networkId server.Id) (bool, error) {
			return allowed, nil
		}))
		x, y := newBridgeShareTestSide(t, ctx), newBridgeShareTestSide(t, ctx)
		_, codeHash, _, targetTable := aclShareTestInvite(t, x, 1, 0)
		invite := func() error {
			_, hash := aclShareTestCode(t)
			_, err := AclInvite(&AclInviteArgs{CodeHash: hash, UseCount: 1, TargetTable: targetTable, TargetTableVersion: 1}, x.clientSession)
			return err
		}
		allowed = false
		if err := invite(); bridgeShareTestStatus(err) != "403" || aclShareTestRefusalCode(t, err) != networkAclShareCodeStanding {
			t.Errorf("an invite under probation: %v", err)
		}
		if _, err := aclShareTestClaim(y, codeHash); bridgeShareTestStatus(err) != "403" || aclShareTestRefusalCode(t, err) != "" {
			t.Errorf("a claim of an invite under probation: %v", err)
		}
		allowed = true
		restore := bridgeShareTestLapse(t, ctx, x.networkId)
		if err := invite(); bridgeShareTestStatus(err) != "403" || aclShareTestRefusalCode(t, err) != networkAclShareCodePlan {
			t.Errorf("an invite on a plan without shares: %v", err)
		}
		restore()
		if err := invite(); err != nil {
			t.Errorf("an invite after the plan is back: %v", err)
		}
	})
}

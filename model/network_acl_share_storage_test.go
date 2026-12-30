//go:build sidecar_pending

package model

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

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
		// only a network that exists has a limit of its own, which is how a plan lapses here
		Testing_CreateNetwork(ctx, x.networkId, "sharing-network", server.NewId())
		Testing_CreateNetwork(ctx, y.networkId, "invited-network", server.NewId())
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

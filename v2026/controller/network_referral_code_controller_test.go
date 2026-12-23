package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A network without a referral code is given one at its first read, the
// code a network create gives every network, rather than answered 500. A
// network created by a path that made no code (a guest network from before
// guest sign-up was retired, a lag guest) reads it as every other network
// does: the same code on every read, and one the sign-up check accepts.
func TestGetNetworkReferralCodeCreatesAMissingCode(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "nocode", networkId)
		connect.AssertEqual(t, model.GetNetworkReferralCode(ctx, networkId), (*model.NetworkReferralCode)(nil))

		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
		})
		result, err := GetNetworkReferralCode(clientSession)
		connect.AssertEqual(t, err, nil)
		if result == nil || result.ReferralCode == nil || *result.ReferralCode == "" {
			t.Fatalf("a network without a referral code read none: %+v", result)
		}

		stored := model.GetNetworkReferralCode(ctx, networkId)
		if stored == nil || stored.ReferralCode != *result.ReferralCode {
			t.Fatalf("the code read is not the network's stored code: %+v", stored)
		}
		again, err := GetNetworkReferralCode(clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *again.ReferralCode, *result.ReferralCode)
		connect.AssertEqual(t, model.ValidateReferralCode(ctx, *result.ReferralCode).Valid, true)
	})
}

// A network that is gone is given no code: its read answers 404, and nothing
// is left behind that its deletion's cleanup would not find.
func TestGetNetworkReferralCodeOfAGoneNetworkMakesNone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
		})
		result, err := GetNetworkReferralCode(clientSession)
		if err == nil || !strings.HasPrefix(err.Error(), "404 ") || result != nil {
			t.Fatalf("the read of a gone network answered %+v, %v; want a 404", result, err)
		}
		connect.AssertEqual(t, model.GetNetworkReferralCode(ctx, networkId), (*model.NetworkReferralCode)(nil))
	})
}

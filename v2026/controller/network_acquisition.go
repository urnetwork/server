package controller

// Where a sign-up came from: a network create's `acquisition`, normalized to
// its allowlist (model/network_acquisition_model.go) and kept once for the
// network the create made, whichever sign-in method made it: an email or
// phone, Google, Apple or Microsoft, a wallet, or the instant seed-phrase
// account. Written after the network committed, as the mail context is, and
// never failing the sign-up.

import (
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Keeps a committed sign-up's acquisition for its network: one that waits for
// its verification has its network too. Nothing for a create without one, or
// with nothing allowlisted.
func recordNetworkCreateAcquisitionPostPrimary(
	result *model.NetworkCreateResult,
	networkCreate *model.NetworkCreateArgs,
	clientSession *session.ClientSession,
) {
	if result == nil || result.Network == nil || result.Network.NetworkId == (server.Id{}) {
		return
	}
	acquisition := model.NormalizeNetworkAcquisition(networkCreate.Acquisition)
	if acquisition == nil {
		return
	}
	networkId := result.Network.NetworkId
	runPostPrimaryOnboarding(clientSession, func(postSession *session.ClientSession) {
		defer func() {
			if r := recover(); r != nil {
				glog.Errorf("[net]acquisition failed for network %s: %v\n", networkId, r)
			}
		}()
		model.SetNetworkAcquisition(postSession.Ctx, networkId, acquisition, server.NowUtc())
	})
}

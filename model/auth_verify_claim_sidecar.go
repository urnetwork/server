package model

// The sidecar's half of a take-over (auth_verify_claim.go): a sign-up handed to the verifier of its address keeps no
// credential made before. §7.8's auth keys are such credentials, as API keys are: no rotation ends one, and one left
// would go on enrolling devices in the verifier's network for up to its 90 days.

import (
	"context"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Ends, in tx, the take-over's own transaction, what networkId's keys leave: the auth codes of the API keys the
// take-over deleted, with their roles (§2.8 api-11), and every auth key userId made in the network, as a revocation
// ends one, with one auth key notice listing them. Each key ended, an API key or an auth key, records its admin event
// (§7.11), naming the system as its actor, since no credential of the account asked for it, and the verification's
// request. A personal network's keys are all its admin user's. The network's event chain lock is taken last, and held
// to the commit. Nothing is read or written of a migration group the binary does not link.
func endTakenOverKeysInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	userId server.Id,
	deletedApiKeyIds []server.Id,
	at time.Time,
) {
	takeOverEvent := &AdminEvent{
		NetworkId: networkId,
		ActorKind: AdminEventActorSystem,
	}
	if requestId, ok := session.RequestIdFromContext(ctx); ok {
		takeOverEvent.RequestId = &requestId
	}
	for _, apiKeyId := range deletedApiKeyIds {
		if server.SidecarMg0Linked() {
			removeApiKeyAuthCodesInTx(ctx, tx, apiKeyId)
		}
		targetId := apiKeyId
		AddAdminEventInTx(ctx, tx, &AdminEvent{
			NetworkId:  networkId,
			ActorKind:  takeOverEvent.ActorKind,
			Action:     AdminEventActionApiKeyDelete,
			TargetKind: AdminEventTargetApiKey,
			TargetId:   &targetId,
			Result:     AdminEventResultOk,
			RequestId:  takeOverEvent.RequestId,
		})
	}
	endNetworkMemberAuthKeysInTx(ctx, tx, networkId, userId, takeOverEvent, at)
}

package model

// A start of the network's indexer enclave that no person asked for (DESIGN-COMPUTE 11.10): its keeper, a device of an
// Owner or Admin, starts it again by itself. Which device the network chose as the keeper stands where no server reads
// it, so the server cannot tell the keeper from another such device. The network's Owners and Admins are told of each
// start instead, with the device that made it: by a mail, and by an event of the network's admin log. Both are written in
// the transaction that starts it, and unlike a security notice they never let it pass without them.
//
// The mail names the device by its id, since the server holds no device's name, and it holds no name of the network or a
// member and nothing of the network's mail.

import (
	"context"
	"strconv"
	"time"

	"github.com/urnetwork/server"
)

// The notice's template; the controller's template of the same name renders it.
const IndexerRestartedTemplateName = "indexer_restarted"

const (
	AdminEventActionComputeIndexerRestart = "compute.indexer_restart"
	// a compute enclave, by enclave_id
	AdminEventTargetEnclave = "enclave"
)

// One such start.
type IndexerRestarted struct {
	StartTime time.Time `json:"start_time"`
	EnclaveId server.Id `json:"enclave_id"`
	// the device that started it
	SidecarId server.Id `json:"sidecar_id"`
}

// Tells networkId's Owners and Admins of restart, the start of the enclave's incarnation given, once each, and logs it.
// False when none of them has an address.
func AddIndexerRestartedInTx(ctx context.Context, tx server.PgTx, networkId server.Id, incarnation int64, restart *IndexerRestarted) bool {
	recipients := securityNoticeAuthorityRecipientsInTx(ctx, tx, networkId)
	addTeamNoticeInTx(ctx, tx, networkId, IndexerRestartedTemplateName, restart.EnclaveId.String()+"/"+strconv.FormatInt(incarnation, 10), recipients, restart)
	AddAdminEventInTx(ctx, tx, &AdminEvent{
		NetworkId:  networkId,
		ActorKind:  AdminEventActorSidecar,
		ActorId:    &restart.SidecarId,
		Action:     AdminEventActionComputeIndexerRestart,
		TargetKind: AdminEventTargetEnclave,
		TargetId:   &restart.EnclaveId,
		Result:     AdminEventResultOk,
	})
	return 0 < len(recipients)
}

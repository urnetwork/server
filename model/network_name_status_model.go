package model

// What GET /network/name shows a network of its name (sidecar DESIGN-NAMES.md section 1 and DESIGN-UI.md's Name page):
// how it has it, its own claim, a claim against it, a name that went, its public address, and its cases. The claims and
// cases are for whoever decides about the name; a member who doesn't sees the name and its addresses.

import (
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

type NetworkNameStatus struct {
	NetworkName string
	CanAct      bool
	// the address that never changes, "" while the network has none
	LabelHost string
	Binding   *NetworkNameBinding
	// the network's own claim, and one against its name. One that ended shows for 30 days
	Claim    *NetworkNameClaim
	Notice   *NetworkNameClaim
	Moved    *NetworkNameMoved
	Address  *NetworkNameAddress
	Retiring []*NetworkNameAddress
	Cases    []*NetworkNameCaseView
}

type NetworkNameMoved struct {
	Name       string
	MoveTime   time.Time
	FreeRename bool
}

const networkNameEndedShown = 30 * 24 * time.Hour

func GetNetworkNameStatus(clientSession *session.ClientSession, now time.Time) (*NetworkNameStatus, error) {
	if !server.NetworkNamesLinked() {
		return nil, networkNameRefusal(NetworkNameErrorUnavailable)
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	status := &NetworkNameStatus{CanAct: networkNameActs(ctx, clientSession)}
	root := ""
	if server.SidecarMg2Linked() {
		root = dnsLabelRoot(DnsUserRoot())
	}
	server.Db(ctx, func(conn server.PgConn) {
		status.NetworkName = getNetworkNameInTx(ctx, conn, networkId)
		if status.NetworkName == "" {
			return
		}
		if binding := getNetworkNameBindingInTx(ctx, conn, status.NetworkName, now); binding != nil && binding.NetworkId != nil && *binding.NetworkId == networkId {
			status.Binding = binding
		}
		if root != "" {
			if label := getNetworkLabelInTx(ctx, conn, networkId, root); label != "" {
				status.LabelHost = label + "." + dnsHostRoot(root)
			}
			status.Address, status.Retiring = getNetworkNameAddressesInTx(ctx, conn, root, networkId, status.NetworkName, now)
		}
		if !status.CanAct {
			if status.Binding != nil && !status.Binding.ShowHandle {
				status.Binding.XHandle = ""
			}
			return
		}
		since := now.Add(-networkNameEndedShown).UTC()
		// the network took the name it claimed: that is its binding's to say
		status.Claim = getNetworkNameClaimInTx(
			ctx, conn,
			`WHERE claimant_network_id = $1 AND (end_time IS NULL OR $2 < end_time) ORDER BY end_time IS NOT NULL, create_time DESC LIMIT 1`,
			networkId, since,
		)
		status.Notice = getNetworkNameClaimInTx(
			ctx, conn,
			`WHERE holder_network_id = $1 AND (end_time IS NULL OR ($2 < end_time AND state = $3)) ORDER BY end_time IS NOT NULL, create_time DESC LIMIT 1`,
			networkId, since, NetworkNameClaimMoved,
		)
		if moved := getNetworkNameMovedInTx(ctx, conn, networkId, now); moved != nil {
			status.Moved = &NetworkNameMoved{Name: moved.name, MoveTime: moved.moveTime, FreeRename: moved.freeRename}
		}
		status.Cases = getNetworkNameCaseViewsInTx(ctx, conn, networkId, now)
	})
	if status.NetworkName == "" {
		return nil, networkNameRefusal(NetworkNameErrorNotAllowed)
	}
	return status, nil
}

// The network's own name, for the offer of a claim.
func GetNetworkNameAddressEnd(clientSession *session.ClientSession, now time.Time) (name string, mailUntil time.Time) {
	status, err := GetNetworkNameStatus(clientSession, now)
	if err != nil {
		return "", time.Time{}
	}
	if status.Address != nil && (status.Address.State == NetworkNameAddressOn || status.Address.State == NetworkNameAddressOpening) {
		mailUntil = now.Add(DefaultDnsAliasSettings().RetiringWindow)
	}
	return status.NetworkName, mailUntil
}

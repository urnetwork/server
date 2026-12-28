package model

// Where a person's assistants reach the private tools: the computers of
// theirs that serve them now, a cloud computer of theirs included, and their
// network's MCP enclave (sidecar assistant_address.go; owner decisions 1596,
// 1597 and 1613).
//
// Read from the live names of the network and from whose device each one is,
// so no app reports it and nothing is stored. A name is live only while its
// computer holds the lease, so a computer that sleeps, is off or stopped
// serving isn't listed. A person gets their own computers alone: a
// colleague's is no address for them.

import (
	"context"
	"slices"
	"strings"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// Where the private tools answer for one person of a network now.
type AssistantAddresses struct {
	// https://assistant-<h>[.<scope>].<net>.<root>/mcp of each computer, sorted
	Computers []string
	// https://mcp.<net>.<root>/mcp, "" while no enclave serves there
	Enclave string
}

// The network's MCP enclave's name in the listing.
const assistantEnclaveLiveName = socketLiveTlsPrefix + "443/mcp"

// The names of computers that serve, as the listing begins them.
const assistantComputerLivePrefix = socketLiveTlsPrefix + "443/assistant-"

// See AssistantAddresses. Empty where the network has no name in this root,
// which no address can be made of.
func GetAssistantAddresses(ctx context.Context, networkId server.Id, userId server.Id) (*AssistantAddresses, error) {
	addresses := &AssistantAddresses{}
	root := strings.TrimSuffix(DnsUserRoot(), ".")
	if root == "" {
		return addresses, nil
	}
	label := GetNetworkLabel(ctx, networkId, root)
	if label == "" {
		return addresses, nil
	}
	store := NewSocketStore(nil, nil)
	names, err := store.liveNamesFrom(ctx, connect.Id(networkId), assistantComputerLivePrefix)
	if err != nil {
		return nil, err
	}
	if 0 < len(names) {
		own := map[string]bool{}
		for _, sidecarId := range getSidecarsOfUser(ctx, networkId, userId) {
			own[sidecar.AssistantLabel(sidecar.Id(networkId), sidecar.Id(sidecarId))] = true
		}
		for _, name := range names {
			host := strings.TrimPrefix(name, socketLiveTlsPrefix+"443/")
			if hostLabel, _, ok := sidecar.ParseAssistantHost(host); ok && own[hostLabel] {
				addresses.Computers = append(addresses.Computers, "https://"+host+"."+label+"."+root+sidecar.AssistantMcpPath)
			}
		}
		slices.Sort(addresses.Computers)
	}
	enclaves, err := store.liveNamesFrom(ctx, connect.Id(networkId), assistantEnclaveLiveName)
	if err != nil {
		return nil, err
	}
	if slices.Contains(enclaves, assistantEnclaveLiveName) {
		addresses.Enclave = "https://mcp." + label + "." + root + sidecar.AssistantMcpPath
	}
	return addresses, nil
}

// The live edge names that begin prefix, at most LiveNamesMaxCount.
func (self *SocketStore) liveNamesFrom(ctx context.Context, networkId connect.Id, prefix string) ([]string, error) {
	names := []string{}
	err := self.eachLiveName(ctx, networkId, prefix, func(name string) error {
		if self.settings.LiveNamesMaxCount <= len(names) {
			return ErrSocketStoreTooManyLiveNames
		}
		names = append(names, name)
		return nil
	})
	return names, err
}

// The devices of the network that the user signed in themself, by each one's
// current binding, and the tagged ones that they sponsor: a cloud computer
// serves on its sponsor's yes, and no other tagged device can hold such a name.
func getSidecarsOfUser(ctx context.Context, networkId server.Id, userId server.Id) (sidecarIds []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT sidecar_identity.sidecar_id
				FROM sidecar_identity
				INNER JOIN sidecar_identity_binding ON sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
				INNER JOIN network_client_owner ON network_client_owner.client_id = sidecar_identity_binding.client_id
				WHERE
					sidecar_identity.network_id = $1 AND
					(
						NOT network_client_owner.tagged AND network_client_owner.owner_user_id = $2 OR
						network_client_owner.tagged AND network_client_owner.sponsor_user_id = $2
					) AND
					sidecar_identity_binding.generation = (
						SELECT MAX(current_binding.generation)
						FROM sidecar_identity_binding current_binding
						WHERE current_binding.sidecar_id = sidecar_identity.sidecar_id
					)
			`,
			networkId,
			userId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var sidecarId server.Id
				server.Raise(result.Scan(&sidecarId))
				sidecarIds = append(sidecarIds, sidecarId)
			}
		})
	})
	return
}

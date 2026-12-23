// Client close (CLIENTCLOSE.md). Two per-client Redis keys:
//   - `{<clientId>}c_removed` is set after an api removal commits, and the
//     client's removal notice follows it (client_removed_notice.go). Each
//     connect process closes the client's transports, and each proxy process
//     closes the client's devices, on the notice.
//   - `{<clientId>}c_close` holds close requests for the client: contracts
//     whose other party sent its final close, and peers removed through the
//     api. The process that hosts the client's resident takes them, on the
//     sender's wake (client_close_wake.go) or on the key's keyspace event as
//     for the stream hop set (`clientStreamHopsKey`), and sends the client one
//     `CloseSequences`.
//
// Both are best effort. A lost write, notice, wake or event leaves the contracts
// to the expiry sweep and the transports to the authorization recheck, as before.
// Nothing reads the removed flag's keyspace events.
package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
)

// Renewed by each add. A client that does not connect in this time never
// takes its requests, and its contracts close at their deadline.
const ClientCloseTtl = 15 * time.Minute

// the most open contracts, per direction, whose counterparties a removal asks
// to close
const clientRemovedOpenContractLimit = 4096

// Removals waiting for their open contracts to be read. A removal that finds
// the queue full is left to the sweep.
const clientRemovedQueueSize = 4096
const clientRemovedWorkerCount = 4
const clientRemovedReadTimeout = 30 * time.Second

const clientRemovedKeySuffix = "c_removed"
const clientCloseKeySuffix = "c_close"

const clientCloseContractPrefix = "c:"
const clientClosePeerPrefix = "p:"

func clientRemovedKey(clientId server.Id) string {
	return fmt.Sprintf("{%s}%s", clientId, clientRemovedKeySuffix)
}

func clientCloseKey(clientId server.Id) string {
	return fmt.Sprintf("{%s}%s", clientId, clientCloseKeySuffix)
}

// The psubscribe pattern for the keyspace channels of every client's close
// requests on a db.
func ClientCloseKeyEventPattern(db int) string {
	return fmt.Sprintf("__keyspace@%d__:{*}%s", db, clientCloseKeySuffix)
}

// The client id of a keyspace channel matching `ClientCloseKeyEventPattern`.
func ParseClientCloseKeyEvent(channel string) (server.Id, bool) {
	return parseClientKeyEvent(channel, clientCloseKeySuffix)
}

func parseClientKeyEvent(channel string, suffix string) (clientId server.Id, ok bool) {
	i := strings.Index(channel, ":{")
	if i < 0 {
		return
	}
	rest := channel[i+len(":{"):]
	end := "}" + suffix
	if !strings.HasSuffix(rest, end) {
		return
	}
	clientId, err := server.ParseId(rest[:len(rest)-len(end)])
	if err != nil {
		return
	}
	ok = true
	return
}

// Sets the removed flag of each client and sends each client's removal notice
// on its bucket channel.
func SetClientsRemoved(ctx context.Context, clientIds []server.Id) {
	setClientsRemoved(ctx, clientIds, DefaultClientRemovedSendSettings(), setClientRemovedFlags, sendClientRemovedNotices)
}

// Sets the removed flag of each client and sends each client's removal notices
// where the routes say (ClientRemovedRoutes).
func setClientsRemovedRouted(ctx context.Context, clientIds []server.Id, routes *ClientRemovedRoutes) {
	setClientsRemoved(ctx, clientIds, DefaultClientRemovedSendSettings(), setClientRemovedFlags, func(ctx context.Context, clientIds []server.Id, settings *ClientRemovedSendSettings) {
		sendClientRemovedNoticesOn(ctx, routes.notices(clientIds), settings)
	})
}

type clientRemovedOwnRetirementKey struct{}

// Marks the removals made with the context as a hosted proxy's retirements of
// its own window clients (localclient.Authority.RemoveNetworkClient). Their
// notices go only to the connect processes the clients are connected to, and
// not on the bucket channels the proxies read: the local authority retires
// only children it owns, the window clients it minted, and no proxy holds a
// window client as a device. About half of all removals were these (CPUOPT20
// proxy 4). The flags are written as for any removal, so a proxy's checks
// would still find them.
func WithClientRemovedOwnRetirement(ctx context.Context) context.Context {
	return context.WithValue(ctx, clientRemovedOwnRetirementKey{}, true)
}

// The routes of a removal made with the context, to the processes its clients
// are connected to.
func clientRemovedRoutesOf(ctx context.Context, processChannels map[server.Id][]string) *ClientRemovedRoutes {
	ownRetirement, _ := ctx.Value(clientRemovedOwnRetirementKey{}).(bool)
	return &ClientRemovedRoutes{
		ProcessChannels: processChannels,
		Buckets:         !ownRetirement,
	}
}

// The channels of the connect processes each client has a live connection to,
// read in the removal's transaction after the clients' rows are locked and
// their revocation records written. A transport whose connection row commits
// after this read passed its final admission check before those records, and
// its lease's recheck closes it, as after any lost notice.
func clientRemovedProcessChannelsInTx(ctx context.Context, tx server.PgTx, clientIds []server.Id) (map[server.Id][]string, error) {
	processChannels := map[server.Id][]string{}
	if len(clientIds) == 0 {
		return processChannels, nil
	}
	result, err := tx.Query(
		ctx,
		`
			SELECT DISTINCT client_id, connection_host, connection_service, connection_block
			FROM network_client_connection
			WHERE
				client_id = ANY($1) AND
				connected = true
		`,
		clientIds,
	)
	if err != nil {
		return nil, err
	}
	defer result.Close()
	for result.Next() {
		var clientId server.Id
		var host, service, block string
		if err := result.Scan(&clientId, &host, &service, &block); err != nil {
			return nil, err
		}
		processChannels[clientId] = append(processChannels[clientId], ClientRemovedProcessChannel(host, service, block))
	}
	return processChannels, result.Err()
}

// A chunk's notices follow its flags (client_removed_notice.go has why). They
// go out when a flag write raises too: the removal has committed, and the
// write may have set the chunk's other flags. The raise then goes on.
func setClientsRemoved(
	ctx context.Context,
	clientIds []server.Id,
	settings *ClientRemovedSendSettings,
	setFlags func(ctx context.Context, clientIds []server.Id, settings *ClientRemovedSendSettings),
	sendNotices func(ctx context.Context, clientIds []server.Id, settings *ClientRemovedSendSettings),
) {
	forEachReapedClientRedisChunk(clientIds, func(chunk []server.Id) {
		defer sendNotices(ctx, chunk, settings)
		setFlags(ctx, chunk, settings)
	})
}

// Each SET is one slot.
func setClientRemovedFlags(ctx context.Context, clientIds []server.Id, settings *ClientRemovedSendSettings) {
	removeTimeMillis := server.NowUtc().UnixMilli()
	server.Redis(ctx, func(r server.RedisClient) {
		_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for _, clientId := range clientIds {
				pipe.Set(ctx, clientRemovedKey(clientId), removeTimeMillis, settings.FlagTtl)
			}
			return nil
		})
		server.Raise(err)
	})
}

// Whether the client's removed flag is set. A process that may have missed
// the removal's notice checks the clients it holds.
func IsClientRemoved(ctx context.Context, clientId server.Id) (removed bool) {
	server.Redis(ctx, func(r server.RedisClient) {
		count, err := r.Exists(ctx, clientRemovedKey(clientId)).Result()
		server.Raise(err)
		removed = 0 < count
	})
	return
}

type ClientCloseRequests struct {
	ContractIds []server.Id
	PeerIds     []server.Id
}

func (self *ClientCloseRequests) Empty() bool {
	return len(self.ContractIds) == 0 && len(self.PeerIds) == 0
}

// Adds close requests for the client and renews the requests' ttl, in one
// script on the client's slot. Only the set's keyspace event tells of them: a
// sender goes through ClientCloseSender, which also wakes the client's process.
func AddClientCloseRequests(ctx context.Context, clientId server.Id, contractIds []server.Id, peerIds []server.Id) {
	if len(contractIds) == 0 && len(peerIds) == 0 {
		return
	}
	args := make([]any, 0, 1+len(contractIds)+len(peerIds))
	args = append(args, ClientCloseTtl.Milliseconds())
	for _, contractId := range contractIds {
		args = append(args, clientCloseContractPrefix+contractId.String())
	}
	for _, peerId := range peerIds {
		args = append(args, clientClosePeerPrefix+peerId.String())
	}
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.Eval(ctx, `
			for i = 2, #ARGV do
				redis.call('SADD', KEYS[1], ARGV[i])
			end
			redis.call('PEXPIRE', KEYS[1], ARGV[1])
			return 0
		`, []string{clientCloseKey(clientId)}, args...).Err())
	})
}

// Takes up to `limit` close requests of the client. SPOP gives each request to
// exactly one taker.
func TakeClientCloseRequests(ctx context.Context, clientId server.Id, limit int) *ClientCloseRequests {
	requests := &ClientCloseRequests{}
	server.RedisDoOnce(ctx, func(r server.RedisClient) {
		members, err := r.SPopN(ctx, clientCloseKey(clientId), int64(limit)).Result()
		if err == redis.Nil {
			return
		}
		server.Raise(err)
		for _, member := range members {
			switch {
			case strings.HasPrefix(member, clientCloseContractPrefix):
				if contractId, err := server.ParseId(member[len(clientCloseContractPrefix):]); err == nil {
					requests.ContractIds = append(requests.ContractIds, contractId)
				}
			case strings.HasPrefix(member, clientClosePeerPrefix):
				if peerId, err := server.ParseId(member[len(clientClosePeerPrefix):]); err == nil {
					requests.PeerIds = append(requests.PeerIds, peerId)
				}
			}
		}
	})
	return requests
}

// After the sender's final close commits, asks the destination to send its
// final for the contract (CLIENTCLOSE.md section 3).
func addClientCloseRelayPostCommit(ctx context.Context, tx server.PgTx, destinationId server.Id, contractId server.Id) {
	server.AddTxPostCommit(tx, "client_close_relay/"+contractId.String(), func() any {
		relayCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), server.TxPostCommitTimeout)
		defer cancel()
		DefaultClientCloseSender().Send(relayCtx, &ClientCloseRequest{
			ClientId:    destinationId,
			ContractIds: []server.Id{contractId},
		})
		return nil
	})
}

// After an api removal commits, sets the removed flags, sends the removal
// notices to the connect processes the clients are connected to
// (processChannels, clientRemovedProcessChannelsInTx) and, unless the context
// marks a hosted proxy's retirement of its own window client, on the bucket
// channels, and queues the read that asks the clients' counterparties to close
// their open contracts with them (CLIENTCLOSE.md section 4).
func addClientsRemovedPostCommit(ctx context.Context, tx server.PgTx, clientIds []server.Id, processChannels map[server.Id][]string) {
	removedClientIds := slices.Clone(clientIds)
	routes := clientRemovedRoutesOf(ctx, processChannels)
	server.AddTxPostCommit(tx, "client_close_removed/"+server.NewId().String(), func() any {
		removedCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), server.TxPostCommitTimeout)
		defer cancel()
		server.HandleError(func() {
			setClientsRemovedRouted(removedCtx, removedClientIds, routes)
		})
		for _, clientId := range removedClientIds {
			queueClientRemovedClose(clientId)
		}
		return nil
	})
}

var clientRemovedQueue = sync.OnceValue(func() chan server.Id {
	queue := make(chan server.Id, clientRemovedQueueSize)
	for range clientRemovedWorkerCount {
		go func() {
			for clientId := range queue {
				server.HandleError(func() {
					ctx, cancel := context.WithTimeout(context.Background(), clientRemovedReadTimeout)
					defer cancel()
					RequestRemovedClientContractCloses(ctx, clientId)
				})
			}
		}()
	}
	return queue
})

func queueClientRemovedClose(clientId server.Id) {
	select {
	case clientRemovedQueue() <- clientId:
	default:
		glog.V(1).Infof("[ccm]removal close queue full; contracts left to the sweep\n")
	}
}

// The removed client $1's open contracts, at most $2 in each direction, each
// with its counterparty. Each arm is a range of its endpoint's unresolved pair
// index bounded as every hot read of unexpired contracts is
// (unexpiredContractIdBoundSql), so on partitioned contract tables each reads
// only the partitions of its days. An open contract older than the bound is
// past its deadline, and closing it belongs to the force-close sweep, as when a
// full queue drops this read. A counterparty with a live sequence with the
// client holds an open contract inside the bound, so it is still asked to
// close every sequence with the client (C1 readiness, 2026-11-17).
var removedClientOpenContractsSql = `
	(
		SELECT contract_id, destination_id
		FROM transfer_contract
		WHERE
			(CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
			` + unexpiredContractIdBoundSql("contract_id") + ` AND
			source_id = $1 AND
			destination_id IS NOT NULL
		LIMIT $2
	)
	UNION ALL
	(
		SELECT contract_id, source_id
		FROM transfer_contract
		WHERE
			(CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
			` + unexpiredContractIdBoundSql("contract_id") + ` AND
			destination_id = $1 AND
			source_id IS NOT NULL
		LIMIT $2
	)
`

// Asks each counterparty of the removed client's open contracts to close
// them, and every sequence with the client. Reads at most
// `clientRemovedOpenContractLimit` contracts in each direction.
func RequestRemovedClientContractCloses(ctx context.Context, clientId server.Id) {
	peerContractIds := map[server.Id][]server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			unexpiredContractDaysAt(server.NowUtc()).render(removedClientOpenContractsSql),
			clientId,
			clientRemovedOpenContractLimit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var contractId server.Id
				var peerId server.Id
				server.Raise(result.Scan(&contractId, &peerId))
				peerContractIds[peerId] = append(peerContractIds[peerId], contractId)
			}
		})
	})
	requests := []*ClientCloseRequest{}
	for peerId, contractIds := range peerContractIds {
		if peerId == clientId {
			continue
		}
		requests = append(requests, &ClientCloseRequest{
			ClientId:    peerId,
			ContractIds: contractIds,
			PeerIds:     []server.Id{clientId},
		})
	}
	DefaultClientCloseSender().Send(ctx, requests...)
}

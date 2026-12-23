package model

// Which client tokens come from a device adoption (device_association_model.go).
//
// An adopted device gets a client of the network that adopts it, to use the
// network. Nothing says the device is the network's own app, so its client
// token administers neither the network nor the account, on any network, as an
// Embed network's client tokens do not (AUTHZ1.md §14). The token names the
// adopted client, a client it creates descends from the adopted client, and a
// renewed token names the same client. So the client's ancestry decides for
// all of them, and nothing the token can write changes it.
//
// DeviceConfirmAdopt records the client it adopts in device_adopt.client_id,
// in the transaction that creates the client. An adoption confirmed before it
// did so names no client. Its client is one of the top-level clients the
// network opened while the adopt code was live, and each of those counts as
// adopted: a device's name and spec can change after the adoption, so they do
// not tell it apart. An app of the network's own opened in those minutes still
// administers the network with the network credential, as the apps do, and a
// client opened by signing in again is not counted.

import (
	"context"
	"sync"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// ClientDescendsFromAdoption reports whether the token's client was created by
// a device adoption, or descends from a client that was. A network credential
// names no client and does not.
func ClientDescendsFromAdoption(ctx context.Context, byJwt *session.ByJwt) bool {
	if byJwt == nil || byJwt.ClientId == nil {
		return false
	}
	clientId := *byJwt.ClientId
	if adopted, ok := deviceAdoptLineageLocal.Get(clientId); ok {
		return adopted
	}
	var adopted bool
	server.Db(ctx, func(conn server.PgConn) {
		adopted = readClientDescendsFromAdoption(ctx, conn, byJwt.NetworkId, clientId)
	})
	deviceAdoptLineageLocal.Put(clientId, adopted)
	return adopted
}

func readClientDescendsFromAdoption(ctx context.Context, query server.PgCanQuery, networkId server.Id, clientId server.Id) bool {
	// almost every network has never adopted a device, and reads no ancestry.
	// A client's adoption commits with the client, so none is missed here
	networkAdopted := false
	result, err := query.Query(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1 FROM device_adopt
				WHERE owner_network_id = $1 AND confirmed
			)
		`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&networkAdopted))
		}
	})
	if !networkAdopted {
		return false
	}

	// the ancestry is bounded as session.ResolveClientRootInTx bounds it. A
	// client whose ancestry does not end at a top-level client of the network
	// has no known origin and counts as adopted
	adopted := true
	result, err = query.Query(
		ctx,
		`
			WITH RECURSIVE chain AS (
				SELECT client_id, source_client_id, network_id, create_time, 1 AS depth
				FROM network_client
				WHERE client_id = $2
				UNION ALL
				SELECT
					network_client.client_id,
					network_client.source_client_id,
					network_client.network_id,
					network_client.create_time,
					chain.depth + 1
				FROM network_client
				INNER JOIN chain ON network_client.client_id = chain.source_client_id
				WHERE chain.depth < $3
			)
			SELECT
				NOT EXISTS (
					SELECT 1 FROM chain
					WHERE source_client_id IS NULL AND network_id = $1
				) OR
				EXISTS (
					SELECT 1 FROM device_adopt
					INNER JOIN chain ON
						device_adopt.client_id = chain.client_id OR
						(
							device_adopt.client_id IS NULL AND
							chain.source_client_id IS NULL AND
							chain.create_time BETWEEN device_adopt.create_time AND device_adopt.expire_time
						)
					WHERE device_adopt.owner_network_id = $1 AND device_adopt.confirmed
				)
		`,
		networkId,
		clientId,
		session.ClientAncestryDepthLimit,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&adopted))
		}
	})
	return adopted
}

// Where a client comes from never changes: its ancestry is written when it is
// created, and so is its adoption. So the answer is kept until the cache is
// full. A full cache restarts rather than growing; misses reload from the db.
const deviceAdoptLineageLocalCacheMaxSize = 65536

type deviceAdoptLineageLocalCache struct {
	stateLock sync.Mutex
	// adopted, by client id
	entries map[server.Id]bool
}

func newDeviceAdoptLineageLocalCache() *deviceAdoptLineageLocalCache {
	return &deviceAdoptLineageLocalCache{
		entries: map[server.Id]bool{},
	}
}

func (self *deviceAdoptLineageLocalCache) Get(clientId server.Id) (adopted bool, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	adopted, ok = self.entries[clientId]
	return
}

func (self *deviceAdoptLineageLocalCache) Put(clientId server.Id, adopted bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if _, ok := self.entries[clientId]; !ok && deviceAdoptLineageLocalCacheMaxSize <= len(self.entries) {
		clear(self.entries)
	}
	self.entries[clientId] = adopted
}

func (self *deviceAdoptLineageLocalCache) Clear() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	clear(self.entries)
}

var deviceAdoptLineageLocal = newDeviceAdoptLineageLocalCache()

// Testing_ClearDeviceAdoptLineageCache drops this process's cached answers, so
// a test reads as another api process does.
func Testing_ClearDeviceAdoptLineageCache() {
	deviceAdoptLineageLocal.Clear()
}

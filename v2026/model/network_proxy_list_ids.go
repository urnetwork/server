package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The proxies list (GET /network/proxies) finds a network's proxies by reading
// every active client of the network and keeping those with a proxy device
// config. A hosted proxy network's active clients are mostly its proxies'
// windows, so on Main each call read the network's other clients to list about
// 300 proxies: 8.5k to 12.6k buffer hits and 16-25 ms a call, at 34-55 calls a
// second, most of them repeats of an unchanged list (CPUOPT20).
//
// Each api process keeps the client ids of the proxies it last listed for a
// network, with the network's proxies revision it read before that list. A
// later list at the same revision reads those clients by id only, with every
// test of the full read (the network, active, a proxy device config), so each
// listed row is read fresh, a removed or deactivated proxy leaves the list at
// once, and the network's other clients are not read. A network that listed
// no proxy answers empty with no read.
//
// The revision changes after every commit that makes a client one of the
// network's proxies (bumpNetworkProxyListRevision): a new proxy is listed by
// the next call. A path that adds a proxy without a bump is listed once the
// ids are networkProxyListIdsMaxAge old, as is any list whose revision cannot
// be read (which then always reads in full).

// how long a process lists a network's proxies by the ids it last read
const networkProxyListIdsMaxAge = 60 * time.Second

// the most client ids the process keeps over all networks (16 bytes each);
// past it the kept ids are dropped and lists read in full again
const networkProxyListIdsMaxCount = 1 << 20

// the revision key's lifetime from its last bump; a key that expires reads as
// a new revision, so the next list reads in full
const networkProxyListRevisionTtl = 7 * 24 * time.Hour

type networkProxyListIdsEntry struct {
	revision  string
	clientIds []server.Id
	readTime  time.Time
}

type networkProxyListIdsCache struct {
	stateLock sync.Mutex
	entries   map[server.Id]*networkProxyListIdsEntry
	count     int
}

var networkProxyListIds = &networkProxyListIdsCache{
	entries: map[server.Id]*networkProxyListIdsEntry{},
}

// The ids the process last listed for the network at this revision, if they
// are younger than networkProxyListIdsMaxAge at now.
func (self *networkProxyListIdsCache) get(networkId server.Id, revision string, now time.Time) ([]server.Id, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entry, ok := self.entries[networkId]
	if !ok || entry.revision != revision || networkProxyListIdsMaxAge <= now.Sub(entry.readTime) || now.Before(entry.readTime) {
		return nil, false
	}
	return slices.Clone(entry.clientIds), true
}

func (self *networkProxyListIdsCache) put(networkId server.Id, revision string, clientIds []server.Id, readTime time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if previous, ok := self.entries[networkId]; ok {
		self.count -= len(previous.clientIds)
		delete(self.entries, networkId)
	}
	if networkProxyListIdsMaxCount < self.count+len(clientIds) {
		clear(self.entries)
		self.count = 0
	}
	if networkProxyListIdsMaxCount < len(clientIds) {
		return
	}
	self.entries[networkId] = &networkProxyListIdsEntry{
		revision:  revision,
		clientIds: slices.Clone(clientIds),
		readTime:  readTime,
	}
	self.count += len(clientIds)
}

// one key per network, tagged by the network so the keys spread across slots
func networkProxyListRevisionKey(networkId server.Id) string {
	return fmt.Sprintf("{nprl_%s}", networkId)
}

// The network's proxies revision: "" before the first bump. Not ok when it
// cannot be read, and the list then reads in full.
func readNetworkProxyListRevision(ctx context.Context, networkId server.Id) (revision string, ok bool) {
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			value, err := r.Get(ctx, networkProxyListRevisionKey(networkId)).Result()
			switch {
			case err == nil:
				revision = value
				ok = true
			case errors.Is(err, redis.Nil):
				revision = ""
				ok = true
			default:
				glog.Infof("[nc][%s]proxies revision unread, listing in full: %s\n", networkId, err)
			}
		})
	})
	return
}

// Moves the network's proxies revision on, so every process lists the
// network's proxies in full at its next list. Call it after the commit that
// made a client one of the network's proxies: a list that read the revision
// before the bump and the rows before the commit then keeps the old revision.
// A failure is logged; the new proxy is then listed within
// networkProxyListIdsMaxAge.
func bumpNetworkProxyListRevision(ctx context.Context, networkId server.Id) {
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			key := networkProxyListRevisionKey(networkId)
			_, err := r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.Incr(ctx, key)
				pipe.Expire(ctx, key, networkProxyListRevisionTtl)
				return nil
			})
			if err != nil {
				glog.Infof("[nc][%s]proxies revision not moved on, a new proxy lists within %s: %s\n", networkId, networkProxyListIdsMaxAge, err)
			}
		})
	})
}

// The proxies list of the session's network (GetNetworkProxies before its
// proxy details), by the ids last listed at the same revision when there are
// any (networkProxyListIdsCache), else in full.
func getNetworkProxyList(clientSession *session.ClientSession) (*NetworkClientsResult, error) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	revision, revisionOk := readNetworkProxyListRevision(ctx, networkId)
	if revisionOk {
		if clientIds, ok := networkProxyListIds.get(networkId, revision, server.NowUtc()); ok {
			if len(clientIds) == 0 {
				return newNetworkClientsResult([]*NetworkClientInfo{}), nil
			}
			return getNetworkClientList(clientSession, networkClientListProxies, &networkClientListFilter{
				clientIds: clientIds,
			})
		}
	}
	readTime := server.NowUtc()
	result, err := getNetworkClientList(clientSession, networkClientListProxies, nil)
	if err == nil && result != nil && revisionOk {
		clientIds := make([]server.Id, 0, len(result.Clients))
		for _, client := range result.Clients {
			clientIds = append(clientIds, client.ClientId)
		}
		networkProxyListIds.put(networkId, revision, clientIds, readTime)
	}
	return result, err
}

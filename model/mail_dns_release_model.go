// The rota's answer to a tripped repair breaker (§15.9.1). Every pass counts the same networks again, so a blocked kind
// stays blocked. Once the shared fault is found, an operator lets one pass make the repairs of that kind, for no more
// networks than the page counted.
package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/miekg/dns"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server"
)

// The key of one kind's release, until the pass that spends it or its timeout. It holds a count of networks.
const mailDnsReleaseKeyPrefix = "{mail_dns}repair_release:"

// A release of a kind no network waits for, or for fewer networks than wait.
var ErrMailDnsRelease = errors.New("maildns: no such repairs to release")

// The records a network's own set can write, each by its place in the zone and its type, as the breaker names them.
func MailDnsRepairKinds() []string {
	const apex = "apex."
	kinds := []string{}
	for _, key := range dnsZoneSystemKeys(apex) {
		kinds = append(kinds, strings.TrimSuffix(key.Owner, apex)+dns.TypeToString[key.Type])
	}
	return kinds
}

// Lets the next pass make the repairs of kind for up to networks networks, and makes the networks that wait for it due
// at now. The count is the one the page gave: with more waiting than that the fault still spreads, and nothing is
// released. Returns how many networks it made due.
func ReleaseMailDnsRepairs(ctx context.Context, root string, kind string, networks int, now time.Time, settings *MailDnsSettings) (int, error) {
	if !server.SidecarMailDnsLinked() {
		return 0, ErrDnsUnlinked
	}
	if !slices.Contains(MailDnsRepairKinds(), kind) || networks <= 0 {
		return 0, fmt.Errorf("%w: %q for %d networks", ErrMailDnsRelease, kind, networks)
	}
	root = dnsLabelRoot(root)
	split := strings.LastIndex(kind, ".") + 1
	place, rrtype := kind[:split], kind[split:]
	var waiting []server.Id
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT DISTINCT network_id FROM mail_dns_check JOIN network_dns_zone USING (network_id)
			WHERE root = $1 AND reason = 'hosted_drift' AND rrtype = $2 AND owner = $3 || domain || '.' AND depart_time IS NULL
		`, root, rrtype, place)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				waiting = append(waiting, networkId)
			}
		})
	})
	if len(waiting) == 0 || networks < len(waiting) {
		return 0, fmt.Errorf("%w: %d networks wait for %s, not %d", ErrMailDnsRelease, len(waiting), kind, networks)
	}
	server.Redis(ctx, func(client server.RedisClient) {
		server.Raise(client.Set(ctx, mailDnsReleaseKeyPrefix+root+":"+kind, networks, settings.RepairReleaseTimeout).Err())
	})
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			UPDATE network_dns_zone SET mail_records_due = $2 WHERE root = $1 AND network_id = ANY($3)
		`, root, now.UTC(), waiting))
	})
	return len(waiting), nil
}

// Spends kind's release: true once, for a pass in which no more networks need the repair than it allows.
func takeMailDnsRelease(ctx context.Context, root string, kind string, count int) bool {
	var value string
	var err error
	server.Redis(ctx, func(client server.RedisClient) {
		value, err = client.GetDel(ctx, mailDnsReleaseKeyPrefix+root+":"+kind).Result()
	})
	if errors.Is(err, redis.Nil) {
		return false
	}
	server.Raise(err)
	networks, err := strconv.Atoi(value)
	return err == nil && count <= networks
}

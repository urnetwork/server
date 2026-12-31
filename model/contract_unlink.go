// The unlink at the close: the write that sets a contract's outcome takes its
// user out of the row.
//
// The user's device and account, and the account that paid, become the zero id
// in the same row version as the outcome, so the unlink writes nothing that the
// close does not write anyway. What stays names the provider, the bytes and the
// times. What still asks about the user afterwards has its answer already: the
// weekly settlement and the judge in the usage answer
// (contract_usage_answer.go, contract_user_judge.go), return traffic in the
// return list until the contract's deadline (contract_origin_linger.go).
//
// What keeps a name:
//   - a contract in dispute, until its resolution writes the outcome;
//   - the user of a contract whose close has no answer for the settlement: a
//     legacy direction, a snapshot that does not decode or one of too many
//     providers. contractNamedCloses counts them;
//   - the payer of a contract with a share of a platform endpoint, or of one
//     that somebody else than the user pays: the epoch counts distinct payers,
//     and nothing else would tell that one;
//   - the payer of the prober's own contracts, which the prober finds its
//     finished work by. The prober is nobody's device.
package model

import (
	"context"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
)

// A share of an endpoint registered while a closing process uses an older set
// is answered without its payer (stEpochAmendedUsage.add counts such payers as
// one).
var contractPlatformEndpoints = newContractTxCache(defaultContractTxCacheSettings(), readStPlatformEndpoints)

// What an outcome write takes out of the row.
type contractUnlink struct {
	user bool
	// only with user: the payer's name stays
	keepPayer bool
}

// The unlink of a close with these provider shares and this answer, nil when it
// has none.
func contractUnlinkInTx(ctx context.Context, tx server.PgTx, providers []contractProviderUsage, answer *contractUsageAnswer) contractUnlink {
	if !contractUserCuts.get(ctx, tx).UnlinkAtClose || keepsProviderWorkOriginals(ctx) {
		return contractUnlink{}
	}
	return contractUnlinkOf(providers, answer, func() StPlatformEndpointSet {
		return contractPlatformEndpoints.get(ctx, tx)
	})
}

// contractUnlinkInTx with the unlink on. platformEndpoints is asked only for a
// contract whose payer a platform endpoint's share could keep. Pure.
func contractUnlinkOf(providers []contractProviderUsage, answer *contractUsageAnswer, platformEndpoints func() StPlatformEndpointSet) (unlink contractUnlink) {
	if answer == nil {
		for _, provider := range providers {
			if provider.ByteCount != 0 {
				return
			}
		}
		// Nothing was delivered: no reader asks whose it was.
		unlink.user = true
		return
	}
	unlink.user = true
	if answer.funding == contractUsageFunded && answer.ownShares == 0 {
		endpoints := platformEndpoints()
		for _, provider := range providers {
			if 0 < len(endpoints[provider.ClientId]) {
				unlink.keepPayer = true
			}
		}
	}
	return
}

// The assignments of an outcome write that take the user out of the row; the
// parameter keepPayer leaves the payer. Every expression reads the row as it
// was before the write.
func contractUnlinkAssignmentsSql(keepPayer string) string {
	zero := fmt.Sprintf(`'%s'::uuid`, server.Id{})
	own := `usage_origin_is_source IS NOT NULL AND source_network_id = destination_network_id`
	source := `(usage_origin_is_source OR ` + own + `)`
	destination := `(NOT usage_origin_is_source OR ` + own + `)`
	origin := `CASE WHEN usage_origin_is_source THEN source_network_id WHEN NOT usage_origin_is_source THEN destination_network_id END`
	return `
                source_id = CASE WHEN ` + source + ` THEN ` + zero + ` ELSE source_id END,
                source_network_id = CASE WHEN ` + source + ` THEN ` + zero + ` ELSE source_network_id END,
                destination_id = CASE WHEN ` + destination + ` THEN ` + zero + ` ELSE destination_id END,
                destination_network_id = CASE WHEN ` + destination + ` THEN ` + zero + ` ELSE destination_network_id END,
                payer_network_id = CASE WHEN
                    NOT ` + keepPayer + `::boolean AND
                    payer_network_id = ` + origin + ` AND
                    NOT EXISTS (SELECT 1 FROM prober_shard_run WHERE prober_shard_run.network_id = transfer_contract.payer_network_id) AND
                    NOT EXISTS (SELECT 1 FROM prober_identity WHERE prober_identity.singleton AND prober_identity.network_id = transfer_contract.payer_network_id)
                THEN ` + zero + ` ELSE payer_network_id END`
}

// Closed contracts that still name a user.
var contractNamedCloses = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_contract_named_closes",
	Help: "Of a sample of contracts that closed a while ago, those whose row still names their user's device or account (user) or, that one gone, the account that paid (payer), and the size of the sample (sampled). With the unlink at the close on, user is 0.",
}, []string{"named"})

var contractNamedClosesTime = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "urnetwork_contract_named_closes_timestamp_seconds",
	Help: "When this process last sampled the closed contracts (urnetwork_contract_named_closes). Few processes do at a time, and the others keep an old sample.",
})

func init() {
	prometheus.MustRegister(contractNamedCloses, contractNamedClosesTime)
}

type ContractNamedClosesSettings struct {
	// How often one process looks at the closes.
	Interval time.Duration
	// How long ago a sampled contract closed, at least: past its deadline, so
	// that the return list no longer names it either.
	MinAge time.Duration
	// The sample is what closed within this span before that, at most Limit.
	Span  time.Duration
	Limit int
}

func DefaultContractNamedClosesSettings() *ContractNamedClosesSettings {
	return &ContractNamedClosesSettings{
		Interval: 5 * time.Minute,
		MinAge:   75 * time.Minute,
		Span:     time.Minute,
		Limit:    5000,
	}
}

type ContractNamedCloses struct {
	Sampled int64
	User    int64
	Payer   int64
}

// Looks at the contracts that closed in a short span a while ago: one range of
// the close time index. Prober contracts are left out.
func GetContractNamedCloses(ctx context.Context, now time.Time, settings *ContractNamedClosesSettings) (named *ContractNamedCloses) {
	end := now.UTC().Add(-settings.MinAge)
	server.Db(ctx, func(conn server.PgConn) {
		named = &ContractNamedCloses{}
		server.Raise(conn.QueryRow(ctx, `
			SELECT
				count(*),
				count(*) FILTER (WHERE user_named),
				count(*) FILTER (WHERE NOT user_named AND payer_named)
			FROM (
				SELECT
					CASE
						WHEN usage_origin_is_source THEN source_id <> $4 OR source_network_id <> $4
						WHEN NOT usage_origin_is_source THEN destination_id <> $4 OR destination_network_id <> $4
						ELSE true
					END AS user_named,
					COALESCE(payer_network_id <> $4, false) AS payer_named
				FROM (
					SELECT source_id, source_network_id, destination_id, destination_network_id, payer_network_id, usage_origin_is_source
					FROM transfer_contract
					WHERE outcome IS NOT NULL AND $1 <= close_time AND close_time < $2
					LIMIT $3
				) AS closed
				WHERE NOT EXISTS (
					SELECT 1 FROM prober_shard_run WHERE prober_shard_run.network_id = closed.payer_network_id
				)
			) AS sampled
		`, end.Add(-settings.Span), end, settings.Limit, server.Id{}).Scan(&named.Sampled, &named.User, &named.Payer))
	})
	return
}

// Publishes GetContractNamedCloses.
func CollectContractNamedCloses(ctx context.Context, settings *ContractNamedClosesSettings) {
	named := GetContractNamedCloses(ctx, server.NowUtc(), settings)
	contractNamedCloses.WithLabelValues("sampled").Set(float64(named.Sampled))
	contractNamedCloses.WithLabelValues("user").Set(float64(named.User))
	contractNamedCloses.WithLabelValues("payer").Set(float64(named.Payer))
	contractNamedClosesTime.Set(float64(server.NowUtc().Unix()))
}

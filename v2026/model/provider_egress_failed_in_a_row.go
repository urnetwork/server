package model

import (
	"context"
	"maps"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// A provider that stops carrying traffic keeps a passing share of its last
// eight hours for as long as the runs before it stopped outweigh those since:
// with a clean record, five failures out of about twenty runs. The newest runs
// say it sooner. Each score export counts the providers whose newest runs of the
// general catalog carried nothing, by country. Where the Online URL ratio
// applies and the deployment asks for it (EgressIndexSettings.OnlineMaxFailedInARow),
// a provider that failed three times in a row leaves every bucket, Online
// included, as one below the ratio does and under the same reason, and the
// first run that carries brings it back on the next pass, if its share allows.
//
// Three in a row is an answer about the provider and not about a site or a
// moment: each run draws its site anew, the second look
// (provider_url_probe_second_look.go) spaces the three at least 90 seconds
// apart, and a provider that carries nine of ten runs fails three in a row once
// in a thousand runs. A run whose IPv4 HTTPS leg loaded its page carried
// (failed_later_legs).
//
// Three runs can lie within minutes, where a share takes hours to fall, so a
// disturbance of our own must not pass for the providers'. Runs the overload
// judge discounted are not in the window at all. One it does not see, such as
// a single prober host whose every turn fails, shows as many providers stopping
// at once: when more than one in ten of the measured providers at the ratio
// have stopped, the pass takes none of them out, and publishes that with its
// guard (providerOnlineSuccessBaseline.maxFailedInARow), so every reader decides
// as it did. An exempt country keeps its providers, and the country floor may
// keep the best of a small one, as with the share.
//
// While the rule is off, no reader asks for the runs in a row. The score export
// counts them once its lists are published, in a read with bounds of its own
// (runProviderFailedInARowCount).
const ProviderOnlineMaxFailedInARow = 3

// One in this many of the measured providers at the ratio, stopped at the same
// time, is still the providers' own; more is not.
const providerOnlineStoppedMaxShareDivisor = 10

// The time the count has for its read while the rule is off.
const providerFailedInARowReadTimeout = 5 * time.Second

// Counts the general runs since the newest that carried, up to
// ProviderOnlineMaxFailedInARow, for the providers whose newest run did not
// (ProviderEgressHealthCounts.stoppedCarrying):
// a bounded index read each, so the window's aggregate stays free of any order.
// The rows are the window's own general ones (providerOnlineUrlEvidenceSql), so a
// run the window leaves out neither counts nor ends a row.
func addProviderEgressFailedInARow(ctx context.Context, query server.PgCanQuery, healthCounts map[server.Id]ProviderEgressHealthCounts, windowEnd time.Time) {
	clientIds, carriedAts := []server.Id{}, []time.Time{}
	for clientId, counts := range healthCounts {
		if !counts.stoppedCarrying {
			continue
		}
		carriedAt := windowEnd.Add(-ProviderEgressHealthMaxAge)
		if !counts.carriedAt.IsZero() {
			carriedAt = counts.carriedAt
		}
		clientIds = append(clientIds, clientId)
		carriedAts = append(carriedAts, carriedAt.UTC())
	}
	if len(clientIds) == 0 {
		return
	}
	result, err := query.Query(ctx, `
		SELECT stopped.client_id, failed.run_count
		FROM unnest($1::uuid[], $2::timestamp[]) AS stopped(client_id, carried_at)
		CROSS JOIN LATERAL (
			SELECT COUNT(*) AS run_count FROM (
				SELECT 1 FROM provider_egress_health_history AS history
				WHERE history.client_id = stopped.client_id
				AND history.measured_at > stopped.carried_at AND history.measured_at <= $3
				AND `+providerOnlineUrlEvidenceSql("history")+`
				ORDER BY history.measured_at DESC LIMIT $4
			) AS newest
		) AS failed`, clientIds, carriedAts, windowEnd.UTC(), ProviderOnlineMaxFailedInARow)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var clientId server.Id
			var failedInARow int
			server.Raise(result.Scan(&clientId, &failedInARow))
			counts, ok := healthCounts[clientId]
			if !ok {
				continue
			}
			counts.FailedInARow = failedInARow
			if counts.General != nil {
				counts.General.FailedInARow = failedInARow
			}
			healthCounts[clientId] = counts
		}
	})
}

// Providers of a country at the Online URL ratio whose newest runs, this many
// of them in a row, carried nothing.
type providerFailedInARowCount struct {
	countryCode  string
	failedInARow int
}

// Counts the pass's measured providers at the ratio, the ones whose share alone
// keeps them in Online.
func (self *providerOnlineSuccessBaseline) countFailedInARow(filter providerCountFilter, clientIdCountryCodes map[server.Id]string, settings *EgressIndexSettings) {
	self.failedInARowCounts = map[providerFailedInARowCount]int{}
	for clientId, countryCode := range clientIdCountryCodes {
		if filter.hasCommonGateFailure(clientId) {
			continue
		}
		counts, urlIndex := filter.onlineUrlIndex(clientId, settings)
		if urlIndex.Evidence && 0 < counts.OKCount && !providerBelowOnlineUrlRatio(counts, urlIndex, self.urlSuccessRatio) {
			self.failedInARowCounts[providerFailedInARowCount{countryCode: countryCode, failedInARow: counts.FailedInARow}] += 1
		}
	}
}

// The measured providers at the ratio, and those of them that stopped: whose
// newest runs carried nothing at least maxFailed times in a row.
func (self *providerOnlineSuccessBaseline) stoppedCarrying(maxFailed int) (standing int, stopped int) {
	for count, providers := range self.failedInARowCounts {
		standing += providers
		if maxFailed <= count.failedInARow {
			stopped += providers
		}
	}
	return
}

// Puts the rule in force with maxFailed runs in a row, zero for off, unless too
// many providers stopped at once.
func (self *providerOnlineSuccessBaseline) decideFailedInARow(maxFailed int) {
	countedMaxFailed := maxFailed
	if countedMaxFailed <= 0 {
		countedMaxFailed = ProviderOnlineMaxFailedInARow
	}
	standing, stopped := self.stoppedCarrying(countedMaxFailed)
	self.stoppedTooMany = standing < stopped*providerOnlineStoppedMaxShareDivisor
	if !self.stoppedTooMany {
		self.maxFailedInARow = max(0, maxFailed)
	}
}

var clientScoreFailedInARowProviders = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_client_score_failed_in_a_row_providers",
	Help: "Providers of a country at the Online URL ratio by how many of their newest general URL runs, one after another, carried nothing (at most 3), in this process's last score export; counted whether or not online_max_failed_in_a_row takes them out. exempt is true for a country whose providers the ratio, and so this rule, keeps",
}, []string{"country", "failed", "exempt"})

var clientScoreStoppedTooMany = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "urnetwork_client_score_stopped_too_many",
	Help: "1 while more than one in ten of the providers at the Online URL ratio stopped carrying at the same time, by this process's last score export: online_max_failed_in_a_row takes nobody out then",
})

var clientScoreFailedInARowReads = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_client_score_failed_in_a_row_reads_total",
	Help: "Score exports by how the count of the URL runs in a row without traffic ended: complete, or failed (nothing is counted; the export stands)",
}, []string{"outcome"})

func init() {
	prometheus.MustRegister(clientScoreFailedInARowProviders, clientScoreStoppedTooMany, clientScoreFailedInARowReads)
}

// Counts a score export's providers by their runs in a row without traffic. It
// runs once the lists are published and changes none of them, so nothing here
// may fail or hold up the export: with the rule off its read is its own, and
// has a deadline, and whatever goes wrong is a pass without the count. With the
// rule on, the pass has the runs already.
func runProviderFailedInARowCount(ctx context.Context, filter providerCountFilter, clientIdCountryCodes map[server.Id]string, settings *EgressIndexSettings) {
	outcome := "failed"
	server.HandleError(func() {
		counted := *filter.onlineSuccessBaseline
		if settings.OnlineMaxFailedInARow == 0 {
			filter.healthCounts = maps.Clone(filter.healthCounts)
			if err := readProviderEgressFailedInARow(ctx, filter.healthCounts, filter.healthWindowEnd); err != nil {
				glog.Errorf("[nclm]read the url runs in a row without traffic: %s\n", err)
				return
			}
			counted.countFailedInARow(filter, clientIdCountryCodes, settings)
			counted.decideFailedInARow(0)
		}
		counted.publishFailedInARow()
		outcome = "complete"
		standing, stopped := counted.stoppedCarrying(ProviderOnlineMaxFailedInARow)
		glog.Infof("[nclm]stopped carrying: %d of %d providers at the online url ratio, too many at once %t\n", stopped, standing, counted.stoppedTooMany)
	})
	if outcome == "failed" {
		// no figure is better than the last pass's
		clientScoreFailedInARowProviders.Reset()
		clientScoreStoppedTooMany.Set(0)
	}
	clientScoreFailedInARowReads.WithLabelValues(outcome).Inc()
}

func readProviderEgressFailedInARow(ctx context.Context, healthCounts map[server.Id]ProviderEgressHealthCounts, windowEnd time.Time) (returnErr error) {
	readCtx, cancel := context.WithTimeout(ctx, providerFailedInARowReadTimeout)
	defer cancel()
	server.HandleError(func() {
		server.Db(readCtx, func(conn server.PgConn) {
			tx, err := conn.BeginTx(readCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
			server.Raise(err)
			defer func() {
				cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
				defer cleanupCancel()
				_ = tx.Rollback(cleanupCtx)
			}()
			// the database's own bound, for a cancellation that is lost
			_, err = tx.Exec(readCtx, `SELECT set_config('statement_timeout', $1, true)`, strconv.FormatInt(providerFailedInARowReadTimeout.Milliseconds(), 10))
			server.Raise(err)
			addProviderEgressFailedInARow(readCtx, tx, healthCounts, windowEnd)
		}, server.OptNoRetry())
	}, func(err error) { returnErr = err })
	return
}

// Publishes the count of a score export's own guard.
func (self *providerOnlineSuccessBaseline) publishFailedInARow() {
	clientScoreFailedInARowProviders.Reset()
	for count, providers := range self.failedInARowCounts {
		clientScoreFailedInARowProviders.WithLabelValues(count.countryCode, strconv.Itoa(count.failedInARow),
			strconv.FormatBool(!self.urlRatioAppliesIn(count.countryCode))).Set(float64(providers))
	}
	tooMany := 0.0
	if self.stoppedTooMany {
		tooMany = 1
	}
	clientScoreStoppedTooMany.Set(tooMany)
}

// Whether the provider leaves every bucket because its newest runs, one after
// another, carried nothing: measured by current evidence, as often in a row as
// the guard says, in a country where the Online URL ratio applies.
func (self *providerOnlineSuccessBaseline) stoppedCarryingIn(counts ProviderEgressHealthCounts, urlIndex EgressIndex, countryCode string) bool {
	return self.urlRatioAppliesIn(countryCode) && urlIndex.Evidence &&
		0 < self.maxFailedInARow && self.maxFailedInARow <= counts.FailedInARow
}

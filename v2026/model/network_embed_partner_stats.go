package model

// Embed partner stats for the Embed partners dashboard
// (grafana/dashboards/embed-partners.json), published by
// controller/embed_partner_metrics_controller.go after each subscription
// snapshot (SubscriptionMetricsSync: one taskworker, every 15 minutes).
//
// The measures (EMBED1.md):
//   - A partner is a network that was ever Embed-enabled, a network_embed row
//     (§5). It is enabled while the row has no disable time. A self-serve
//     request (embed_request, §7) is not a partner until its pack starts; the
//     requests are counted by status.
//   - Its installations are what the Embed client allowance counts
//     (countNetworkActiveTopLevelClients, §1): active top-level clients that
//     are neither provider installs nor hosted proxies, one per running copy
//     of the partner's app. An installation is a user in a window when its
//     last-seen contract marker (network_client.contract_time, stamped at most
//     hourly when it pays for a contract) is inside the window.
//   - Its data is billable bytes (§2): the used bytes of the settled contracts
//     with escrow that the partner network's clients paid for, counted for
//     the paying client's top-level client in network_client_data_usage. That
//     table keeps each UTC month per client, the current month and the one
//     before, so both month totals are read exactly. Every top-level client of
//     the network counts, its hosted proxies included.
//   - A rolling window's bytes (24h, 7d, 30d) come from a running total kept
//     per partner in Redis: each refresh adds what the month totals grew by
//     since the last refresh and stores a (time, total) reading, for 31 days.
//     A window's bytes are the newest total less the total at the window's
//     start, interpolated between the two readings around it. A window is
//     known when the readings reach back to its start, or, for a partner first
//     read within an hour of its first enable, back to that first reading:
//     nothing before the enable is partner data. Otherwise (a partner enabled
//     before this release, a history restarted after a Redis loss or a month
//     without a refresh) the window is unknown and not reported, never
//     guessed.
//   - Pack: the partner's Embed monthly grant term (network_embed_grant, §6)
//     covers now. Paying: the partner holds a paid balance that covers now
//     (transfer_balance.paid, a Pro subscription or a data purchase). The pack
//     is a free grant (GrantKindEmbed), so it never makes a partner paying.
//
// The reads are index-backed and short. The partner list and the request
// counts read tables of a row per partner or requester. Each partner then
// costs two reads: its installations (network_client_network_id_top_level),
// and its month totals (network_client_network_id_client_id, then
// network_client_data_usage's primary key). Each read is its own read-only
// transaction under the statement timeout, so none holds a long snapshot. A
// failed read fails the refresh, and the caller keeps the previous snapshot.

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

// A rolling window of the stats, by the label the dashboard reads.
type EmbedPartnerStatsWindow struct {
	Name     string
	Duration time.Duration
}

// The rolling windows, shortest first.
func EmbedPartnerStatsWindows() []EmbedPartnerStatsWindow {
	return []EmbedPartnerStatsWindow{
		{Name: "24h", Duration: 24 * time.Hour},
		{Name: "7d", Duration: 7 * 24 * time.Hour},
		{Name: "30d", Duration: 30 * 24 * time.Hour},
	}
}

// The embed_request statuses the stats count, in the order of the pipeline.
func EmbedRequestStatuses() []string {
	return []string{
		EmbedRequestPending,
		EmbedRequestApproved,
		EmbedRequestDeclined,
		EmbedRequestAccepted,
	}
}

type EmbedPartnerStatsSettings struct {
	// The bound of each read, in its own transaction. A read that runs out
	// fails the refresh.
	StatementTimeout time.Duration
	// How long a partner's usage readings are kept. At least the longest
	// window plus MaxReadingGap, so the longest window's start always has a
	// reading before it once the history is that old.
	HistoryRetention time.Duration
	// The widest gap between the two readings a window's start is
	// interpolated between. A window whose start falls in a wider gap (no
	// refresh for that long) is unknown until the gap leaves it.
	MaxReadingGap time.Duration
	// A partner whose first reading came at most this long after its first
	// enable counts its bytes from that reading: a window that starts before
	// it is known.
	HistoryStartGrace time.Duration
}

func DefaultEmbedPartnerStatsSettings() *EmbedPartnerStatsSettings {
	return &EmbedPartnerStatsSettings{
		// a partner's read walks its installations: about a second at 100,000
		StatementTimeout: 10 * time.Second,
		// the 30-day window, its start's gap, and a day to spare
		HistoryRetention: 31 * 24 * time.Hour,
		// the refresh runs every 15 minutes; a few missed runs still
		// interpolate
		MaxReadingGap: 2 * time.Hour,
		// the refresh after an enable comes within 15 minutes
		HistoryStartGrace: time.Hour,
	}
}

// One refresh of the stats.
type EmbedPartnerStats struct {
	// when the stats were read
	Time time.Time
	// self-serve requests by embed_request status, every status present
	RequestCounts map[string]int64
	// every partner, in network id order
	Partners []*EmbedPartnerStat
}

// One partner's stats.
type EmbedPartnerStat struct {
	NetworkId   server.Id
	NetworkName string
	// no disable time: the Embed APIs serve the network
	Enabled bool
	// the first enable
	EnableTime time.Time
	// an Embed monthly grant term covers now
	Pack bool
	// a paid balance covers now
	Paying bool
	// the installations the Embed client allowance counts
	Installations int64
	// installations with a contract in each window, by window name
	WindowUsers map[string]int64
	// billable bytes of the current UTC month
	MonthByteCount ByteCount
	// billable bytes of the previous UTC month
	PreviousMonthByteCount ByteCount
	// billable bytes of each known window, by window name; an unknown window
	// is absent
	WindowByteCounts map[string]ByteCount
}

// Reads one refresh of the stats at now, and advances each partner's usage
// history. Raises on a failed read; nothing it publishes is partial.
func LoadEmbedPartnerStats(ctx context.Context, now time.Time, settings *EmbedPartnerStatsSettings) *EmbedPartnerStats {
	now = now.UTC()
	windows := EmbedPartnerStatsWindows()
	stats := &EmbedPartnerStats{
		Time:          now,
		RequestCounts: map[string]int64{},
		Partners:      []*EmbedPartnerStat{},
	}
	for _, status := range EmbedRequestStatuses() {
		stats.RequestCounts[status] = 0
	}

	embedPartnerStatsRead(ctx, settings, func(tx server.PgTx) {
		result, err := tx.Query(ctx, embedPartnerListSql, now)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				partner := &EmbedPartnerStat{
					WindowUsers:      map[string]int64{},
					WindowByteCounts: map[string]ByteCount{},
				}
				server.Raise(result.Scan(
					&partner.NetworkId,
					&partner.Enabled,
					&partner.EnableTime,
					&partner.NetworkName,
					&partner.Pack,
					&partner.Paying,
				))
				stats.Partners = append(stats.Partners, partner)
			}
		})
	})
	embedPartnerStatsRead(ctx, settings, func(tx server.PgTx) {
		result, err := tx.Query(ctx, `SELECT status, COUNT(*) FROM embed_request GROUP BY status`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var status string
				var count int64
				server.Raise(result.Scan(&status, &count))
				if _, ok := stats.RequestCounts[status]; ok {
					stats.RequestCounts[status] = count
				}
			}
		})
	})

	monthStart := clientDataCapMonthStart(now)
	previousMonthStart := monthStart.AddDate(0, -1, 0)
	usersSql := embedPartnerUsersSql(windows)
	for _, partner := range stats.Partners {
		embedPartnerStatsRead(ctx, settings, func(tx server.PgTx) {
			args := []any{partner.NetworkId}
			for _, window := range windows {
				args = append(args, now.Add(-window.Duration))
			}
			counts := make([]int64, 1+len(windows))
			targets := make([]any, len(counts))
			for i := range counts {
				targets[i] = &counts[i]
			}
			server.Raise(tx.QueryRow(ctx, usersSql, args...).Scan(targets...))
			partner.Installations = counts[0]
			for i, window := range windows {
				partner.WindowUsers[window.Name] = counts[1+i]
			}
		})
		embedPartnerStatsRead(ctx, settings, func(tx server.PgTx) {
			partner.MonthByteCount = 0
			partner.PreviousMonthByteCount = 0
			result, err := tx.Query(ctx, embedPartnerMonthBytesSql, partner.NetworkId, monthStart, previousMonthStart)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var periodStart time.Time
					var byteCount ByteCount
					server.Raise(result.Scan(&periodStart, &byteCount))
					if periodStart.Equal(monthStart) {
						partner.MonthByteCount = byteCount
					} else if periodStart.Equal(previousMonthStart) {
						partner.PreviousMonthByteCount = byteCount
					}
				}
			})
		})
		partner.WindowByteCounts = advanceEmbedPartnerUsage(ctx, partner, now, monthStart, windows, settings)
	}
	return stats
}

// The partners with their enable state, name, pack and paying flags. The name
// is a subquery and each flag a lateral read with a limit, so each is always
// a per-partner lookup by the partner's network id (network's and
// network_embed_grant's primary keys, a transfer_balance index on network_id
// and the time range), never a join or a hashed subplan over every network or
// every balance that covers now.
const embedPartnerListSql = `
	SELECT
		network_embed.network_id,
		network_embed.disable_time IS NULL,
		network_embed.enable_time,
		COALESCE((
			SELECT network.network_name
			FROM network
			WHERE network.network_id = network_embed.network_id
		), ''),
		COALESCE(pack.found, false),
		COALESCE(paying.found, false)
	FROM network_embed
	LEFT JOIN LATERAL (
		SELECT true AS found
		FROM network_embed_grant
		WHERE
			network_embed_grant.network_id = network_embed.network_id AND
			network_embed_grant.start_time <= $1 AND
			$1 < network_embed_grant.end_time
		LIMIT 1
	) pack ON true
	LEFT JOIN LATERAL (
		SELECT true AS found
		FROM transfer_balance
		WHERE
			transfer_balance.network_id = network_embed.network_id AND
			transfer_balance.start_time <= $1 AND
			$1 < transfer_balance.end_time AND
			transfer_balance.paid
		LIMIT 1
	) paying ON true
	ORDER BY network_embed.network_id
`

// One partner's installations, and of them those with a contract since each
// window's start ($2 on). The population is countNetworkActiveTopLevelClients',
// read through the partial index network_client_network_id_top_level.
func embedPartnerUsersSql(windows []EmbedPartnerStatsWindow) string {
	columns := []string{"COUNT(*)"}
	for i := range windows {
		columns = append(columns, fmt.Sprintf("COUNT(*) FILTER (WHERE $%d <= top_level.contract_time)", 2+i))
	}
	return fmt.Sprintf(`
		SELECT %s
		FROM network_client top_level
		WHERE
			top_level.network_id = $1 AND
			top_level.active = true AND
			top_level.source_client_id IS NULL AND
			NOT EXISTS (
				SELECT 1 FROM network_client_provider_intent
				WHERE network_client_provider_intent.client_id = top_level.client_id
			) AND
			NOT EXISTS (
				SELECT 1 FROM proxy_device_config
				WHERE proxy_device_config.client_id = top_level.client_id
			)
	`, strings.Join(columns, ", "))
}

// One partner's billable bytes of the current ($2) and the previous ($3) UTC
// month. Its clients come from network_client_network_id_client_id, and each
// one's month rows from network_client_data_usage's primary key: the lateral
// read is fenced (OFFSET 0), so the usage rows are always read per client and
// never by month across every network. Only top-level clients have usage
// rows, and a row keeps its network.
const embedPartnerMonthBytesSql = `
	SELECT
		client_usage.period_start,
		SUM(client_usage.used_byte_count)::bigint
	FROM network_client
	CROSS JOIN LATERAL (
		SELECT
			network_client_data_usage.period_start,
			network_client_data_usage.used_byte_count
		FROM network_client_data_usage
		WHERE
			network_client_data_usage.client_id = network_client.client_id AND
			network_client_data_usage.period_start IN ($2, $3) AND
			network_client_data_usage.network_id = $1
		OFFSET 0
	) client_usage
	WHERE network_client.network_id = $1
	GROUP BY client_usage.period_start
`

// Runs a read in its own short read-only transaction under the statement
// timeout. No retry: a read that ran out would run out again.
func embedPartnerStatsRead(ctx context.Context, settings *EmbedPartnerStatsSettings, read func(tx server.PgTx)) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(`SET LOCAL statement_timeout = %d`, max(int64(1), settings.StatementTimeout.Milliseconds()))))
		read(tx)
	}, server.TxReadCommitted, pgx.ReadOnly, server.OptNoRetry())
}

// A partner's usage reading: the month totals one refresh read, and the
// running total of billable bytes since the partner's history began.
type embedPartnerUsageReading struct {
	Time                   time.Time
	MonthStart             time.Time
	MonthByteCount         ByteCount
	PreviousMonthByteCount ByteCount
	TotalByteCount         ByteCount
}

// The member a reading is stored as, scored by its time in milliseconds.
func (self *embedPartnerUsageReading) member() string {
	return fmt.Sprintf(
		"%d:%d:%d:%d:%d",
		self.Time.UnixMilli(),
		self.MonthStart.Unix(),
		self.MonthByteCount,
		self.PreviousMonthByteCount,
		self.TotalByteCount,
	)
}

func parseEmbedPartnerUsageReading(member string) (*embedPartnerUsageReading, bool) {
	parts := strings.Split(member, ":")
	if len(parts) != 5 {
		return nil, false
	}
	values := make([]int64, len(parts))
	for i, part := range parts {
		value, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, false
		}
		values[i] = value
	}
	return &embedPartnerUsageReading{
		Time:                   time.UnixMilli(values[0]).UTC(),
		MonthStart:             time.Unix(values[1], 0).UTC(),
		MonthByteCount:         values[2],
		PreviousMonthByteCount: values[3],
		TotalByteCount:         values[4],
	}, true
}

// The next reading after last, from the month totals read at now. Each month
// total adds what it grew by. A total that fell (a reaped client's usage goes
// with it) adds nothing, and its next growth counts from the lower value.
// After a month rollover the previous month total continues last's current
// one. restart is true when last cannot be continued: there is none, it is
// from a later month (the clock went back), or from before the previous month,
// whose rest is no longer kept; the history then starts again at zero. A last
// reading at or after now is returned unchanged.
func nextEmbedPartnerUsageReading(
	last *embedPartnerUsageReading,
	now time.Time,
	monthStart time.Time,
	monthByteCount ByteCount,
	previousMonthByteCount ByteCount,
) (next embedPartnerUsageReading, restart bool) {
	next = embedPartnerUsageReading{
		Time:                   now,
		MonthStart:             monthStart,
		MonthByteCount:         monthByteCount,
		PreviousMonthByteCount: previousMonthByteCount,
	}
	growth := func(from ByteCount, to ByteCount) ByteCount {
		return max(0, to-from)
	}
	switch {
	case last == nil:
		return next, true
	case !last.Time.Before(now):
		return *last, false
	case last.MonthStart.Equal(monthStart):
		next.TotalByteCount = last.TotalByteCount +
			growth(last.MonthByteCount, monthByteCount) +
			growth(last.PreviousMonthByteCount, previousMonthByteCount)
		return next, false
	case last.MonthStart.Equal(monthStart.AddDate(0, -1, 0)):
		next.TotalByteCount = last.TotalByteCount +
			growth(last.MonthByteCount, previousMonthByteCount) +
			monthByteCount
		return next, false
	default:
		return next, true
	}
}

// The running total at a window's start, and whether it is known. before is
// the newest reading at or before the start, after the oldest one after it.
// Between two readings the total is interpolated, unless they are more than
// MaxReadingGap apart. With no reading before the start, the history began
// inside the window: the window counts from the first reading when that came
// within HistoryStartGrace of the partner's first enable, and is unknown
// otherwise.
func embedPartnerWindowBase(
	start time.Time,
	before *embedPartnerUsageReading,
	after *embedPartnerUsageReading,
	enableTime time.Time,
	settings *EmbedPartnerStatsSettings,
) (base ByteCount, ok bool) {
	switch {
	case before != nil && after != nil:
		gap := after.Time.Sub(before.Time)
		if settings.MaxReadingGap < gap {
			return 0, false
		}
		if gap <= 0 {
			return before.TotalByteCount, true
		}
		fraction := float64(start.Sub(before.Time)) / float64(gap)
		growth := float64(after.TotalByteCount - before.TotalByteCount)
		return before.TotalByteCount + ByteCount(math.Round(fraction*growth)), true
	case before != nil:
		if settings.MaxReadingGap < start.Sub(before.Time) {
			return 0, false
		}
		return before.TotalByteCount, true
	case after != nil:
		if enableTime.Add(settings.HistoryStartGrace).Before(after.Time) {
			return 0, false
		}
		return after.TotalByteCount, true
	default:
		return 0, false
	}
}

// The Redis sorted set of a partner's usage readings, scored by time in
// milliseconds.
func embedPartnerUsageKey(networkId server.Id) string {
	return fmt.Sprintf("embed_partner_usage.{%s}", networkId)
}

// Adds this refresh's reading to the partner's history, trims what is past
// the retention, and returns the bytes of each known window. The reading is
// computed from the newest one kept and written whole, so a retried write
// writes the same reading. The task runs once at a time
// (SubscriptionMetricsSync), so one refresh writes at a time.
func advanceEmbedPartnerUsage(
	ctx context.Context,
	partner *EmbedPartnerStat,
	now time.Time,
	monthStart time.Time,
	windows []EmbedPartnerStatsWindow,
	settings *EmbedPartnerStatsSettings,
) map[string]ByteCount {
	key := embedPartnerUsageKey(partner.NetworkId)
	windowByteCounts := map[string]ByteCount{}
	server.Redis(ctx, func(r server.RedisClient) {
		var last *embedPartnerUsageReading
		members, err := r.ZRevRange(ctx, key, 0, 0).Result()
		server.Raise(err)
		if len(members) == 1 {
			last, _ = parseEmbedPartnerUsageReading(members[0])
		}
		next, restart := nextEmbedPartnerUsageReading(last, now, monthStart, partner.MonthByteCount, partner.PreviousMonthByteCount)
		_, err = r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			if restart {
				pipe.Del(ctx, key)
			}
			pipe.ZAdd(ctx, key, redis.Z{
				Score:  float64(next.Time.UnixMilli()),
				Member: next.member(),
			})
			pipe.ZRemRangeByScore(ctx, key, "-inf", fmt.Sprintf("(%d", now.Add(-settings.HistoryRetention).UnixMilli()))
			pipe.Expire(ctx, key, settings.HistoryRetention+24*time.Hour)
			return nil
		})
		server.Raise(err)

		type bracket struct {
			before *redis.StringSliceCmd
			after  *redis.StringSliceCmd
		}
		brackets := make([]bracket, len(windows))
		_, err = r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for i, window := range windows {
				startMilli := now.Add(-window.Duration).UnixMilli()
				brackets[i].before = pipe.ZRevRangeByScore(ctx, key, &redis.ZRangeBy{
					Max:   strconv.FormatInt(startMilli, 10),
					Min:   "-inf",
					Count: 1,
				})
				brackets[i].after = pipe.ZRangeByScore(ctx, key, &redis.ZRangeBy{
					Min:   fmt.Sprintf("(%d", startMilli),
					Max:   "+inf",
					Count: 1,
				})
			}
			return nil
		})
		server.Raise(err)
		reading := func(cmd *redis.StringSliceCmd) *embedPartnerUsageReading {
			members, err := cmd.Result()
			server.Raise(err)
			if len(members) == 0 {
				return nil
			}
			reading, ok := parseEmbedPartnerUsageReading(members[0])
			if !ok {
				return nil
			}
			return reading
		}
		for i, window := range windows {
			base, ok := embedPartnerWindowBase(
				now.Add(-window.Duration),
				reading(brackets[i].before),
				reading(brackets[i].after),
				partner.EnableTime,
				settings,
			)
			if ok {
				windowByteCounts[window.Name] = max(0, next.TotalByteCount-base)
			}
		}
	})
	return windowByteCounts
}

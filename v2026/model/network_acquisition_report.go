package model

// Sign-ups and Pro per acquisition (bringyourctl acquisition report): the
// network_acquisition rows grouped by their channel and utm_* values, each
// group with how many of its networks have Pro and how many of those paid.
// Counts only: no network id, user or address leaves the query.

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// One group of sign-ups: networks whose acquisition has these values.
type NetworkAcquisitionReportRow struct {
	Channel     string
	UtmSource   string
	UtmMedium   string
	UtmCampaign string
	UtmContent  string
	// networks created with this acquisition
	Signups int
	// of them, networks with a supporter (Pro) window that earned revenue
	Paid int
	// of them, networks with supporter windows but none that earned revenue:
	// a trial not yet paid, or a free window
	ProUnpaid  int
	FirstTime  time.Time
	LatestTime time.Time
}

// The groups for one utm_campaign, or for every acquisition when campaign is
// "". Ordered by campaign, channel, source, medium and content.
func NetworkAcquisitionReport(ctx context.Context, campaign string) (rows []*NetworkAcquisitionReportRow) {
	server.Db(ctx, func(conn server.PgConn) {
		rows = []*NetworkAcquisitionReportRow{}
		result, err := conn.Query(
			ctx,
			`
			WITH acquisition AS (
				SELECT
					network_id,
					channel,
					utm_source,
					utm_medium,
					utm_campaign,
					utm_content,
					create_time
				FROM network_acquisition
				WHERE $1 = '' OR utm_campaign = $1
			),
			pro AS (
				SELECT
					subscription_renewal.network_id,
					bool_or(0 < subscription_renewal.net_revenue_nano_cents) AS paid
				FROM subscription_renewal
				INNER JOIN acquisition ON acquisition.network_id = subscription_renewal.network_id
				WHERE subscription_renewal.subscription_type = $2
				GROUP BY subscription_renewal.network_id
			)
			SELECT
				acquisition.channel,
				acquisition.utm_source,
				acquisition.utm_medium,
				acquisition.utm_campaign,
				acquisition.utm_content,
				count(*),
				count(*) FILTER (WHERE pro.paid),
				count(*) FILTER (WHERE pro.network_id IS NOT NULL AND NOT pro.paid),
				min(acquisition.create_time),
				max(acquisition.create_time)
			FROM acquisition
			LEFT JOIN pro ON pro.network_id = acquisition.network_id
			GROUP BY 1, 2, 3, 4, 5
			ORDER BY 4, 1, 2, 3, 5
			`,
			campaign,
			SubscriptionTypeSupporter,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				row := &NetworkAcquisitionReportRow{}
				server.Raise(result.Scan(
					&row.Channel,
					&row.UtmSource,
					&row.UtmMedium,
					&row.UtmCampaign,
					&row.UtmContent,
					&row.Signups,
					&row.Paid,
					&row.ProUnpaid,
					&row.FirstTime,
					&row.LatestTime,
				))
				rows = append(rows, row)
			}
		})
	})
	return
}

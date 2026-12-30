package model

import (
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A day of the trial's tally is dropped once no judgement can read it, and not
// before: at any time of a day, the first day a judgement reads is kept and the
// day before it has expired.
func TestCountryTrialDaysOutliveTheJudgementsThatReadThem(t *testing.T) {
	family := providerEgressCountryTrialPartitionFamily
	midnight := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	for _, now := range []time.Time{midnight, midnight.Add(3 * time.Hour), midnight.Add(24*time.Hour - time.Microsecond)} {
		first := now.Add(-ProviderEgressCountrySiteWindow)
		if family.IsExpired(t.Context(), now, family.RangeAt(first)) {
			t.Errorf("%s: %s is still read and has expired", now, first)
		}
		if unread := first.AddDate(0, 0, -1); !family.IsExpired(t.Context(), now, family.RangeAt(unread)) {
			t.Errorf("%s: %s is read no more and is kept", now, unread)
		}
	}
	if family.RangeAt(ProviderEgressCountrySiteRecentStart(midnight)).Lower.Before(midnight.Add(-ProviderEgressCountrySiteWindow)) {
		t.Error("the recent days begin before the window")
	}
}

// The migration's days are the registry's own, so the registry's first pass finds
// its days ahead made and makes none twice. The days it makes itself and the drop
// of one work on a key that is a date, not a timestamp.
func TestCountryTrialMigrationMakesTheRegistrysDays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		family := providerEgressCountryTrialPartitionFamily
		// the days in order, each a day of the registry's right after the one before
		listDays := func(want int) []server.PartitionLeaf {
			var leaves []server.PartitionLeaf
			server.Db(ctx, func(conn server.PgConn) {
				var err error
				leaves, err = family.ListLeaves(ctx, conn, providerEgressCountryTrialTallyTable)
				server.Raise(err)
			})
			if len(leaves) != want {
				t.Fatalf("%d days, want %d", len(leaves), want)
			}
			for i, leaf := range leaves {
				if !leaf.Canonical || leaf.Name != family.LeafName(providerEgressCountryTrialTallyTable, leaf.Range) {
					t.Errorf("%s over %s is not a day of the registry", leaf.Name, leaf.Range.Lower)
				}
				if 0 < i && !leaf.Range.Lower.Equal(leaves[i-1].Range.Upper) {
					t.Errorf("%s does not follow %s", leaf.Name, leaves[i-1].Name)
				}
			}
			return leaves
		}
		leaves := listDays(10)
		// the migration's own day, which a kept test database may have run on
		// earlier than today
		migrated := leaves[1].Range.Lower
		report := family.EnsureRunway(ctx, migrated)
		if 0 < len(report.Errors) || 0 < len(report.Created) || !report.CurrentCovered {
			t.Fatalf("the registry's pass on the migration's day: %+v", report)
		}
		last := leaves[len(leaves)-1].Range.Upper
		if report := family.EnsureRunway(ctx, last); 0 < len(report.Errors) || len(report.Created) != providerEgressCountryTrialAheadDays+1 {
			t.Fatalf("the registry's pass once the migration's days are over: %+v", report)
		}
		made := listDays(10 + providerEgressCountryTrialAheadDays + 1)
		if _, err := family.DropRange(ctx, made[0].Range); err != nil {
			t.Fatal(err)
		}
		left := listDays(len(made) - 1)
		if left[0].Name != made[1].Name || left[len(left)-1].Name != made[len(made)-1].Name {
			t.Fatalf("%s to %s are left, want every day but the oldest", left[0].Name, left[len(left)-1].Name)
		}
		var dropped bool
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT to_regclass($1) IS NULL`, made[0].Name).Scan(&dropped))
		})
		if !dropped {
			t.Fatalf("%s is detached and not dropped", made[0].Name)
		}
	})
}

// The drawn sites' tally expires in statements of a bounded size, and a pass has
// a bound of its own; the days a judgement can read stay.
func TestCountrySiteTallyExpiresInBatches(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		today := server.NowUtc().Truncate(24 * time.Hour)
		server.Tx(ctx, func(tx server.PgTx) {
			for _, day := range []time.Time{today.AddDate(0, 0, -10), today.AddDate(0, 0, -9), today} {
				for range 5 {
					server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_egress_country_site_tally
						(tally_day, name, country_code, client_id, network_id, update_time) VALUES ($1::date, 'de-site', 'de', $2, $3, $1::timestamp)`,
						day, server.NewId(), server.NewId()))
				}
			}
		})
		settings := &ProviderEgressCountrySiteTallyExpirySettings{BatchSize: 3, BatchPause: time.Millisecond, BatchCount: 2}
		before := today.AddDate(0, 0, -8)
		if counts := removeExpiredProviderEgressCountrySiteTallies(ctx, before, settings); !slices.Equal(counts, []int64{3, 3}) {
			t.Fatalf("the first pass deleted %v, want two statements of three", counts)
		}
		if counts := removeExpiredProviderEgressCountrySiteTallies(ctx, before, settings); !slices.Equal(counts, []int64{3, 1}) {
			t.Fatalf("the second pass deleted %v, want the four left", counts)
		}
		var kept, expired int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FILTER (WHERE tally_day = $1), count(*) FILTER (WHERE tally_day < $1) FROM provider_egress_country_site_tally`, today).Scan(&kept, &expired))
		})
		if kept != 5 || expired != 0 {
			t.Fatalf("%d rows of today and %d expired ones are left, want 5 and 0", kept, expired)
		}
	})
}

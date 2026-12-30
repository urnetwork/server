package controller

// Finds what the server kept of a synthetic card: nothing of a card is kept on
// our servers (owner, 2026-12-22), so a test that ran a card through a flow
// searches the whole test database and Redis for it, not only the places the
// flow writes today.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// stripeCardKeptIn is where one of details is kept: the Redis keys whose name,
// member, field or value has it, and the tables with a row that has it.
func stripeCardKeptIn(t testing.TB, ctx context.Context, details []string) (places []string) {
	t.Helper()
	has := func(place string, text string) {
		for _, detail := range details {
			if strings.Contains(text, detail) {
				places = append(places, fmt.Sprintf("%s has %q", place, detail))
			}
		}
	}
	server.Redis(ctx, func(r server.RedisClient) {
		keys, err := r.Keys(ctx, "*").Result()
		connect.AssertEqual(t, err, nil)
		for _, key := range keys {
			kind, err := r.Type(ctx, key).Result()
			connect.AssertEqual(t, err, nil)
			var content any
			switch kind {
			case "string":
				content, err = r.Get(ctx, key).Result()
			case "hash":
				content, err = r.HGetAll(ctx, key).Result()
			case "list":
				content, err = r.LRange(ctx, key, 0, -1).Result()
			case "set":
				content, err = r.SMembers(ctx, key).Result()
			case "zset":
				content, err = r.ZRange(ctx, key, 0, -1).Result()
			case "stream":
				content, err = r.XRange(ctx, key, "-", "+").Result()
			case "none":
				// it expired since
				continue
			default:
				t.Fatalf("the redis key %s is a %s, which this search does not read", key, kind)
			}
			if err != nil && err != server.RedisNil {
				t.Fatal(err)
			}
			has("the redis key "+key, key+" "+fmt.Sprint(content))
		}
	})
	server.Db(ctx, func(conn server.PgConn) {
		tables := []string{}
		result, err := conn.Query(ctx, `
			SELECT format('%I.%I', schemaname, tablename)
			FROM pg_tables
			WHERE schemaname NOT IN ('pg_catalog', 'information_schema')
		`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var table string
				server.Raise(result.Scan(&table))
				tables = append(tables, table)
			}
		})
		for _, table := range tables {
			for _, detail := range details {
				result, err := conn.Query(ctx, fmt.Sprintf(`SELECT 1 FROM %s kept WHERE strpos(kept::text, $1) > 0 LIMIT 1`, table), detail)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						places = append(places, fmt.Sprintf("the table %s has %q", table, detail))
					}
				})
			}
		}
	})
	return places
}

// The search sees each kind of Redis value and a table's row, so an empty answer
// means something.
func TestStripeCardKeptInSeesWhatIsKept(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		const detail = "fp_syntheticsearch"
		connect.AssertEqual(t, len(stripeCardKeptIn(t, ctx, []string{detail})), 0)
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Set(ctx, "synthetic_string", "a "+detail, 0).Err())
			server.Raise(r.HSet(ctx, "synthetic_hash", detail, "1").Err())
			server.Raise(r.RPush(ctx, "synthetic_list", detail).Err())
			server.Raise(r.SAdd(ctx, "synthetic_set", detail).Err())
			server.Raise(r.Set(ctx, "synthetic_"+detail, "1", 0).Err())
		})
		network := newStripeCardCheckDbNetwork(t, ctx, "cardkept")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network SET network_name = $2 WHERE network_id = $1`, network.networkId, detail))
		})
		places := stripeCardKeptIn(t, ctx, []string{detail})
		if len(places) != 6 {
			t.Fatalf("the search sees %q, want the five redis keys and the network", places)
		}
	})
}

// Cards declined in one Checkout session until it closes: the guard counts them,
// and neither Redis, nor the database, nor the log has anything of them. Redis
// kept each card's fingerprint for a day.
func TestTheDeclinedCardsOfACheckoutAreKeptNowhere(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newStripeCardCheckFake(t)
		network := newStripeCardCheckDbNetwork(t, ctx, "cardsnowhere")
		fake.addOpenCheckout("cs_test_nowhere", "subscription", network.networkId, "cus_nowhere", "nowhere@example.com", "")
		cards := []string{"syntheticfirst", "syntheticsecond", "syntheticthird"}
		log := captureStripeErrorTextTestLog(t, func() {
			for i, card := range cards {
				deliverStripeCheckoutDecline(t, ctx, fake, fmt.Sprintf("evt_nowhere_%d", i), "cus_nowhere", "pi_nowhere", card, "issuer_declined", "do_not_honor")
			}
		})
		connect.AssertEqual(t, fake.expired(), []string{"cs_test_nowhere"})
		// the fingerprints and the payment method ids both end so
		for _, place := range stripeCardKeptIn(t, ctx, cards) {
			t.Error(place)
		}
		for _, card := range cards {
			if strings.Contains(log, card) {
				t.Errorf("the log has %q: %s", card, log)
			}
		}
		if !strings.Contains(log, "cs_test_nowhere expired") {
			t.Errorf("the log does not name the closed session: %s", log)
		}
	})
}

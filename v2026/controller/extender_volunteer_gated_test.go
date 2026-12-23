package controller

// The volunteer share of the gated tier and the gated routes' kill switch
// (connect/EXTENDER.md R1; owner 2026-12-12, "Half gated, then more"). The
// share picks keys by a position that depends on the key alone, so no
// restart, deploy or root key rotation moves an extender between tiers, and a
// larger share picks every key a smaller one does. The store's half is in
// model/network_extender_volunteer_gated_test.go.

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Root cause guarded: a position that changed between builds would move
// extenders between tiers at a deploy. These are the positions of three fixed
// keys and the split of 4,000 keys at a share of a half, computed apart from
// this code.
func TestExtenderVolunteerGatedPositionIsPinned(t *testing.T) {
	zeros := make([]byte, 32)
	counting := make([]byte, 32)
	ones := make([]byte, 32)
	for i := range 32 {
		counting[i] = byte(i)
		ones[i] = 0xff
	}
	for _, c := range []struct {
		name     string
		key      []byte
		position uint64
	}{
		{"zeros", zeros, 32780640348709},
		{"counting", counting, 3063269133766254},
		{"ones", ones, 2239379630585679},
	} {
		if got, want := ExtenderVolunteerGatedPosition(c.key), float64(c.position)/(1<<53); got != want {
			t.Fatalf("%s: position %v, want %v", c.name, got, want)
		}
	}
	selected := 0
	for i := range 4000 {
		key := sha256.Sum256([]byte(fmt.Sprintf("k%d", i)))
		if ExtenderVolunteerGatedSelects(key[:], 0.5) {
			selected += 1
		}
	}
	if selected != 2005 {
		t.Fatalf("a share of a half selects %d of 4000 keys, want 2005", selected)
	}
}

// A larger share selects every key a smaller one does, so raising the share
// only adds keys. A share at or below 0, or not a number, selects none, and
// one at or above 1 selects every key.
func TestExtenderVolunteerGatedSelectsIsMonotonicAndBounded(t *testing.T) {
	shares := []float64{0.01, 0.1, 0.25, 0.5, 0.75, 0.9, 0.99}
	for i := range 2000 {
		key := sha256.Sum256([]byte(fmt.Sprintf("monotonic %d", i)))
		position := ExtenderVolunteerGatedPosition(key[:])
		if position < 0 || 1 <= position || position != ExtenderVolunteerGatedPosition(key[:]) {
			t.Fatalf("key %d: position %v", i, position)
		}
		selected := false
		for _, share := range shares {
			now := ExtenderVolunteerGatedSelects(key[:], share)
			if selected && !now {
				t.Fatalf("key %d: selected below a share of %v and not at it", i, share)
			}
			selected = now
		}
		for _, share := range []float64{math.NaN(), math.Inf(-1), -1, 0} {
			if ExtenderVolunteerGatedSelects(key[:], share) {
				t.Fatalf("key %d: a share of %v selects it", i, share)
			}
		}
		for _, share := range []float64{1, 1.5, math.Inf(1)} {
			if !ExtenderVolunteerGatedSelects(key[:], share) {
				t.Fatalf("key %d: a share of %v leaves it out", i, share)
			}
		}
	}
}

// The directory block's share and kill switch as extender.yml carries them:
// unset is no share with the routes on, and the share is bounded to [0, 1].
func TestExtenderConfigReadsTheVolunteerShareAndTheKillSwitch(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, c := range []struct {
			lines    []string
			share    float64
			disabled bool
		}{
			{nil, 0, false},
			{[]string{"  volunteer_gated_share: 0.5"}, 0.5, false},
			{[]string{"  volunteer_gated_share: 2"}, 1, false},
			{[]string{"  volunteer_gated_share: -0.5"}, 0, false},
			{[]string{"  release_disabled: true"}, 0, true},
			{[]string{"  volunteer_gated_share: 0.25", "  release_disabled: false"}, 0.25, false},
		} {
			installTestReleaseConfig(t, c.lines...)
			config, err := EnvExtenderConfig()
			if err != nil {
				t.Fatal(err)
			}
			if config.VolunteerGatedShare() != c.share || config.ReleaseDisabled() != c.disabled {
				t.Fatalf("%v: share %v, disabled %v; want %v, %v", c.lines, config.VolunteerGatedShare(), config.ReleaseDisabled(), c.share, c.disabled)
			}
		}
	})
}

// Root cause guarded: the gated routes had no way off but a deploy. With
// directory.release_disabled a release answers unavailable with the six-hour
// retry time the sdk keeps and a block report is not recorded, and neither
// writes a row. Off again, the same identity is released its record.
func TestExtenderReleaseDisabledAnswersUnavailableAndKeepsNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestReleaseConfig(t, "  release_disabled: true")
		keyHex, _ := createTestReleaseExtender(t, ctx, 0)
		clientSession := newTestReleaseSession(t, ctx, false)
		rows := func(table string) int {
			t.Helper()
			count := 0
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx, `SELECT COUNT(*) FROM `+table)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						server.Raise(result.Scan(&count))
					}
				})
			})
			return count
		}

		released, err := ExtenderRelease(&ExtenderReleaseArgs{}, clientSession)
		if err != nil {
			t.Fatal(err)
		}
		if released.Outcome != connect.ExtenderReleaseOutcomeUnavailable || len(released.Records) != 0 ||
			released.Error != ExtenderReleaseDisabledMessage ||
			released.RetryAfterSeconds != int(ExtenderReleaseDisabledRetryAfter/time.Second) {
			t.Fatalf("a release with the switch on = %+v", released)
		}
		reported, err := ExtenderBlockReport(&ExtenderBlockReportArgs{PublicKeyHex: keyHex}, clientSession)
		if err != nil {
			t.Fatal(err)
		}
		if reported.Recorded || reported.Error != ExtenderReleaseDisabledMessage {
			t.Fatalf("a block report with the switch on = %+v", reported)
		}
		for _, table := range []string{
			"network_extender_release",
			"network_extender_release_request",
			"network_extender_release_country",
			"network_extender_block_report",
			"network_extender_block_country",
		} {
			if count := rows(table); count != 0 {
				t.Fatalf("%s holds %d rows with the switch on", table, count)
			}
		}

		// a build with receipts gets the same answer while the switch is on
		released, err = ExtenderRelease(&ExtenderReleaseArgs{KeepsReceipts: true}, clientSession)
		if err != nil {
			t.Fatal(err)
		}
		if released.Outcome != connect.ExtenderReleaseOutcomeUnavailable || len(released.Records) != 0 ||
			released.Error != ExtenderReleaseDisabledMessage {
			t.Fatalf("a release with receipts with the switch on = %+v", released)
		}

		// the switch off: the same identity is released the record
		installTestReleaseConfig(t)
		released, err = ExtenderRelease(&ExtenderReleaseArgs{KeepsReceipts: true}, clientSession)
		if err != nil {
			t.Fatal(err)
		}
		if released.Outcome != connect.ExtenderReleaseOutcomeOk || len(released.Records) != 1 {
			t.Fatalf("a release with the switch off = %+v", released)
		}
	})
}

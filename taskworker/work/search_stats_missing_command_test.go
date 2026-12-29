//go:build sidecar_pending

package work

import (
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// DB-backed: the task that removes the old rolled-up counts removes the missing commands' past their 400 days too, and
// keeps the later ones.
func TestRemoveOldSearchProviderStatsRemovesOldMissingCommands(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		now := server.NowUtc()
		retentionDays := model.DefaultMissingCommandTallySettings().RetentionDays
		model.AddMissingCommands(ctx, now, map[string]int64{"ffmpeg": 1})
		// a day of margin, should the day turn while the test runs
		model.AddMissingCommands(ctx, now.AddDate(0, 0, 1-retentionDays), map[string]int64{"jq": 1})
		model.AddMissingCommands(ctx, now.AddDate(0, 0, -1-retentionDays), map[string]int64{"make": 1})
		if _, err := RemoveOldSearchProviderStats(&RemoveOldSearchProviderStatsArgs{}, clientSession); err != nil {
			t.Fatal(err)
		}
		tallies := model.GetMissingCommandTallies(ctx, now.AddDate(-3, 0, 0), now.Add(24*time.Hour))
		if len(tallies) != 2 || tallies[0].Name != "ffmpeg" || tallies[1].Name != "jq" {
			t.Fatalf("the run left %d names", len(tallies))
		}
	})
}

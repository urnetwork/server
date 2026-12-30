//go:build sidecar_pending

package controller

// The missing commands' report on Postgres and Redis, on a build that links its table (SHL-11).

import (
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// One address's reports are limited, whatever they hold, and a refused one adds nothing. Another address, and an address
// that can't be read, have limits of their own.
func TestReportMissingCommandsIsLimitedPerAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultMissingCommandsSettings()
		settings.AddressLimit = 2
		// addresses of this run's own, in two networks, since addresses are limited by prefix
		idBytes := server.NewId().Bytes()
		group := func(i int) uint16 { return uint16(idBytes[i])<<8 | uint16(idBytes[i+1]) }
		callerAddress := fmt.Sprintf("[2001:db8:%x:%x::1]:1", group(12), group(14))
		otherAddress := fmt.Sprintf("[2001:db8:%x:%x::1]:1", group(12)^0xffff, group(14))
		report := func(address string, args *MissingCommandsArgs) error {
			clientSession := session.NewLocalClientSession(ctx, address, nil)
			defer clientSession.Cancel()
			_, err := reportMissingCommands(args, clientSession, missingCommandTestKnown, settings)
			return err
		}
		ffmpeg := &MissingCommandsArgs{Commands: []MissingCommandCount{{Name: "ffmpeg", Count: 1}}}
		if err := report(callerAddress, ffmpeg); err != nil {
			t.Fatal(err)
		}
		if err := report(callerAddress, &MissingCommandsArgs{Other: -1}); err == nil || !strings.HasPrefix(err.Error(), "400 ") {
			t.Fatalf("a malformed report answered %v", err)
		}
		for range 2 {
			if err := report(callerAddress, ffmpeg); err == nil || !strings.HasPrefix(err.Error(), "429 ") {
				t.Fatalf("past the limit: %v", err)
			}
		}
		if err := report(otherAddress, ffmpeg); err != nil {
			t.Fatalf("another address: %v", err)
		}
		for i := range 3 {
			if err := report("not-an-address", ffmpeg); (err == nil) != (i < 2) {
				t.Fatalf("report %d of no address: %v", i+1, err)
			}
		}
		now := server.NowUtc()
		tallies := model.GetMissingCommandTallies(ctx, now.AddDate(0, 0, -1), now)
		if len(tallies) != 1 || *tallies[0] != (model.MissingCommandTally{Name: "ffmpeg", MissingCount: 4, ReportCount: 4}) {
			t.Fatalf("the tally holds %d names, the first %+v", len(tallies), tallies)
		}
	})
}

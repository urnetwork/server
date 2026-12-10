package main

// `bringyourctl payins`: the operator tools of the weekly pay-in sweep
// (controller/payin_sweep.go). Nothing here prints an address, a key or a
// secret: the status is the sweep's amounts and decisions, and the approval
// hash is a digest of the config.
//
//	payins status          what the config decides now, and each mode's state
//	payins approve-config  the hash a live config needs in approved_config_sha256
//	payins release         the owner's go for what a coin's week held over its cap

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/controller"
)

// payinsCommand runs one payins subcommand and returns the exit code.
func payinsCommand(opts docopt.Opts, out io.Writer) int {
	ctx := context.Background()
	if status, _ := opts.Bool("status"); status {
		status, err := controller.GetPayinSweepStatus(ctx)
		if err != nil {
			fmt.Fprintf(out, "payins status: %s\n", err)
			return 1
		}
		encoded, err := json.MarshalIndent(status, "", "  ")
		if err != nil {
			fmt.Fprintf(out, "payins status: %s\n", err)
			return 1
		}
		fmt.Fprintln(out, string(encoded))
		return 0
	}
	if approve, _ := opts.Bool("approve-config"); approve {
		hash, err := controller.PayinSweepApprovalHash()
		if err != nil {
			fmt.Fprintf(out, "payins approve-config: %s\n", err)
			return 1
		}
		fmt.Fprintln(out, hash)
		fmt.Fprintln(out, "This hashes the start, the coins, the ZEC deposit address, the demand USDC wallet, the swap venue's addresses and the pay-ins key's name. Review them, then set payins.approved_config_sha256 to it; any change to them needs a new approval.")
		return 0
	}
	if release, _ := opts.Bool("release"); release {
		week, _ := opts.String("--week")
		coin, _ := opts.String("--coin")
		week, coin = strings.TrimSpace(week), strings.TrimSpace(coin)
		micro, err := controller.ReleasePayinSweepHeld(ctx, week, coin)
		if err != nil {
			fmt.Fprintf(out, "payins release: %s\n", err)
			return 1
		}
		if micro == 0 {
			fmt.Fprintf(out, "the %s week holds no %s over its cap\n", week, coin)
			return 0
		}
		fmt.Fprintf(out, "released the %s week's %s held over its cap ($%d.%06d when held): the next run takes it uncapped\n", week, coin, micro/1_000_000, micro%1_000_000)
		return 0
	}
	fmt.Fprintln(out, "payins: status, approve-config or release")
	return 1
}

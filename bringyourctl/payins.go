package main

// `bringyourctl payins`: the operator tools of the weekly pay-in sweep
// (controller/payin_sweep.go). Nothing here prints an address, a key or a
// secret: the status is the sweep's amounts and decisions, and the approval
// hash is a digest of the config.
//
//	payins status          what the config decides now, and each mode's state
//	payins approve-config  the hash a live config needs in approved_config_sha256
//	payins release         the owner's go for what a coin's week held over its cap
//	payins pause           the owner's stop: the live sweep starts nothing and cancels what rests
//	payins resume          the end of the pause
//	payins settle          a wallet send whose outcome the wallet's history never showed
//	payins settle-swap     a verified venue withdrawal for a sent xmr transfer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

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
		approval, err := controller.GetPayinSweepApproval(ctx)
		if err != nil {
			fmt.Fprintf(out, "payins approve-config: %s\n", err)
			return 1
		}
		fmt.Fprintln(out, approval.Hash)
		start := approval.Start.Format(time.RFC3339)
		if approval.StartAutomatic {
			start += ", which the sweep set at its first run"
		}
		fmt.Fprintf(out, "This hashes the start (%s), the coins, the ZEC deposit address, the demand USDC wallet, the swap venue's addresses and the pay-ins key's name. Review them, then set payins.approved_config_sha256 to it; any change to them needs a new approval.\n", start)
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
	pause, _ := opts.Bool("pause")
	if resume, _ := opts.Bool("resume"); pause || resume {
		changed, err := controller.SetPayinSweepPaused(ctx, pause)
		switch {
		case err != nil && pause:
			fmt.Fprintf(out, "payins pause: %s\nNOT paused. To stop it now, delete the pay-ins key at the exchange and cancel its open orders there.\n", err)
			return 1
		case err != nil:
			fmt.Fprintf(out, "payins resume: %s\n", err)
			return 1
		case !changed && pause:
			fmt.Fprintln(out, "the live sweep is paused already")
		case !changed:
			fmt.Fprintln(out, "the live sweep is not paused")
		case pause:
			fmt.Fprintln(out, "paused: the next run, within 5 minutes, cancels what rests at the exchange, and nothing new is sold or sent until payins resume")
		default:
			fmt.Fprintln(out, "resumed: the next run goes on from where the pause left it")
		}
		return 0
	}
	if settle, _ := opts.Bool("settle"); settle {
		transferId, _ := opts.String("--transfer")
		txId, _ := opts.String("--sent")
		notSent, _ := opts.Bool("--not-sent")
		transferId, txId = strings.TrimSpace(transferId), strings.TrimSpace(txId)
		if err := controller.SettlePayinSweepTransfer(ctx, transferId, txId, notSent); err != nil {
			fmt.Fprintf(out, "payins settle: %s\n", err)
			return 1
		}
		if notSent {
			fmt.Fprintf(out, "settled %s as never sent: its amount goes with the next week's transfer, and the coin's transfers run again\n", transferId)
		} else {
			fmt.Fprintf(out, "settled %s as sent in %s: the coin's transfers run again\n", transferId, txId)
		}
		return 0
	}
	if swap, _ := opts.Bool("settle-swap"); swap {
		transferId, _ := opts.String("--transfer")
		txId, _ := opts.String("--btc-tx")
		amount, _ := opts.String("--btc-amount")
		if err := controller.SettlePayinSweepSwap(ctx, strings.TrimSpace(transferId), strings.TrimSpace(txId), strings.TrimSpace(amount)); err != nil {
			fmt.Fprintf(out, "payins settle-swap: %s\n", err)
			return 1
		}
		fmt.Fprintln(out, "Recorded the swap withdrawal. The sweep will wait for its matching completed BTC deposit.")
		return 0
	}
	fmt.Fprintln(out, "payins: status, approve-config, release, pause, resume, settle or settle-swap")
	return 1
}

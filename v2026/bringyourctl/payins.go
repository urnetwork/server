package main

// `bringyourctl payins`: the operator tools of the weekly pay-in sweep
// (controller/payin_sweep.go). Nothing here prints a key or a secret: the status
// is the sweep's amounts and decisions, and the approval is a digest of the
// config with what it covers in words. Its one address is the wallet the USDC
// goes to, which the approver has to compare.
//
//	payins status          what the config decides now, and each mode's state
//	payins events          the ledger, a line for each step, newest first
//	payins approve-config  the hash a live config needs in approved_config_sha256, and what it approves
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

	"github.com/urnetwork/server/v2026/controller"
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
		writePayinsApproval(out, approval)
		return 0
	}
	if events, _ := opts.Bool("events"); events {
		live, _ := opts.Bool("live")
		limit := 50
		if opts["--limit"] != nil {
			n, err := opts.Int("--limit")
			if err != nil || n < 1 || 10_000 < n {
				fmt.Fprintln(out, "payins events: --limit is not between 1 and 10000")
				return 1
			}
			limit = n
		}
		for _, event := range controller.GetPayinSweepEvents(ctx, live, limit) {
			data, err := json.Marshal(event.Data)
			if err != nil {
				fmt.Fprintf(out, "payins events: %s\n", err)
				return 1
			}
			fmt.Fprintf(out, "%s %s %s %s\n", event.EventTime.Format(time.RFC3339), event.Mode, event.Kind, data)
		}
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
	fmt.Fprintln(out, "payins: status, events, approve-config, release, pause, resume, settle or settle-swap")
	return 1
}

// writePayinsApproval prints the hash and, in words, what it approves.
func writePayinsApproval(out io.Writer, approval *controller.PayinSweepApproval) {
	fmt.Fprintln(out, approval.Hash)
	fmt.Fprintf(out, "This approves:\n  USDC goes to: %s\n", approval.Destination)
	start := approval.Start.Format(time.RFC3339)
	if approval.StartAutomatic {
		start += ", which the sweep set at its first run"
	}
	fmt.Fprintf(out, "  pay-ins since: %s\n", start)
	for _, coin := range approval.Coins {
		if micro, ok := approval.WeeklyCapMicro[coin]; ok {
			fmt.Fprintf(out, "  %s: at most $%d a week\n", coin, micro/1_000_000)
		} else {
			fmt.Fprintf(out, "  %s: at most twice the shadow week (payins status shows it once that week is over)\n", coin)
		}
	}
	if approval.Key {
		fmt.Fprintln(out, "  the pay-ins key: present")
	} else {
		fmt.Fprintln(out, "  the pay-ins key: MISSING. Its name is part of the approval, so this hash ends when the key is added.")
	}
	fmt.Fprintln(out, "The addresses of the wallet coins and of the swap venue are in the hash too, when they are configured. Compare all of it, then set payins.approved_config_sha256 to the hash; any change needs a new approval.")
}

// `bringyourctl network appsumo-pro` (model/appsumo_pro_mark_model.go): marks one
// named, unused AppSumo balance of one network as Pro, as if its code had been
// redeemed while codes still conferred Pro.
package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Prints the plan and returns the exit code: 0 for a dry run that can mark or found
// the mark made, and for a commit that marked or found the mark made with its digest;
// 1 for a refusal or a failure, which write nothing; 2 for an id that does not parse.
// A dry run that can mark ends with the command that marks exactly what it printed.
func networkAppSumoProCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	networkIdValue, _ := opts.String("--network_id")
	balanceIdValue, _ := opts.String("--balance_id")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")

	networkId, err := server.ParseId(networkIdValue)
	if err != nil {
		fmt.Fprintf(stderr, "network appsumo-pro: --network_id %q: %s\n", networkIdValue, err)
		return 2
	}
	balanceId, err := server.ParseId(balanceIdValue)
	if err != nil {
		fmt.Fprintf(stderr, "network appsumo-pro: --balance_id %q: %s\n", balanceIdValue, err)
		return 2
	}

	ctx := context.Background()
	var plan *model.AppSumoProMarkPlan
	if commit {
		plan, err = model.CommitAppSumoProMark(ctx, networkId, balanceId, expect)
	} else {
		// the dry run's process is read only, so PostgreSQL refuses any write
		server.RequirePgReadOnly()
		plan, err = model.PlanAppSumoProMark(ctx, networkId, balanceId)
	}
	if plan != nil {
		fmt.Fprint(stdout, appSumoProMarkText(plan, commit))
	}
	if err == nil && plan.State == model.AppSumoProMarkStateRefused {
		err = model.ErrAppSumoProMarkRefused
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	if plan.Committed {
		// the audit line, also in the process log
		line := fmt.Sprintf(
			"audit %s event_id=%s network_id=%s balance_id=%s balance_code_id=%s digest=%s",
			model.AuditEventTypeAppSumoProMarked,
			model.AppSumoProMarkEventId(balanceId),
			networkId,
			balanceId,
			plan.Mark.BalanceCodeId,
			plan.Digest,
		)
		fmt.Fprintf(stdout, "%s\n", line)
		glog.Infof("[network]%s\n", line)
	} else if !commit && plan.State == model.AppSumoProMarkStateMark {
		fmt.Fprintf(
			stdout,
			"to mark exactly this: bringyourctl network appsumo-pro --network_id=%s --balance_id=%s --commit --expect=%s\n",
			networkId,
			balanceId,
			plan.Digest,
		)
	}
	return 0
}

func appSumoProMarkText(plan *model.AppSumoProMarkPlan, commit bool) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339Nano)
	}
	b := &strings.Builder{}
	mode := "dry run (read only)"
	if commit {
		mode = "commit"
	}
	fmt.Fprintf(b, "network appsumo-pro: %s at %s\n", mode, formatTime(plan.Time))
	fmt.Fprintf(b, "network %s\n", plan.NetworkId)
	fmt.Fprintf(b, "  pro before: %t\n", plan.NetworkPro)
	fmt.Fprintf(b, "balance %s\n", plan.BalanceId)
	if mark := plan.Mark; mark != nil {
		fmt.Fprintf(b, "  code %s, created %s, redeemed %s\n", mark.BalanceCodeId, formatTime(mark.CodeCreateTime), formatTime(mark.RedeemTime))
		fmt.Fprintf(b, "  window %s to %s\n", formatTime(mark.StartTime), formatTime(mark.EndTime))
		fmt.Fprintf(
			b,
			"  bytes %d of %d left (%s)\n",
			mark.BalanceByteCount,
			mark.StartBalanceByteCount,
			model.ByteCountHumanReadable(mark.BalanceByteCount),
		)
		fmt.Fprintf(b, "  revenue %.2f USD\n", model.NanoCentsToUsd(mark.NetRevenue))
		fmt.Fprintf(b, "  use: %d unsettled escrows, %d debit journal rows\n", plan.EscrowCount, plan.DebitJournalCount)
	}
	fmt.Fprintf(b, "state %s\n", plan.State)
	for _, refusal := range plan.Refusals {
		fmt.Fprintf(b, "  refused: %s\n", refusal)
	}
	if plan.MarkedTime != nil {
		fmt.Fprintf(b, "  already marked at %s; a commit with this digest writes nothing\n", formatTime(*plan.MarkedTime))
	}
	if plan.Digest != "" {
		fmt.Fprintf(b, "digest %s\n", plan.Digest)
	}
	if plan.Committed {
		fmt.Fprintf(b, "marked: the balance is Pro until %s\n", formatTime(plan.Mark.EndTime))
		if plan.NetworkProAfter != nil {
			fmt.Fprintf(b, "  pro after: %t (cache refreshed)\n", *plan.NetworkProAfter)
		}
		if plan.ProCacheError != "" {
			fmt.Fprintf(b, "  pro cache not refreshed (it refreshes within %s): %s\n", model.ProCacheTtl, plan.ProCacheError)
		}
	}
	return b.String()
}

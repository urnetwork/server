// `bringyourctl network embed-starter` sets up an Embed plan with a monthly
// data allowance in one step (model/network_embed_grant_model.go, EMBED1.md
// §6): it enables Embed for the network, sets its client allowance (the
// top-level client limit and the concurrent connection limit), and sets the
// monthly allowance for a term of whole months, granting the current month at
// once. The hourly sweep grants each later month at its start. A rerun
// changes the allowance, the client allowance or the term, from the next
// month; --stop ends the term now.
//
// Without --commit the command is a dry run in a read-only process, so
// PostgreSQL refuses any write on its path. It prints the network's Embed
// state, its allowance and the current month's grant, what a commit writes,
// and the digest a commit must name. The digest binds the inputs, the month,
// and the network's Embed flag, client allowance and allowance row, so a
// month granted in between, any change to them or a new month makes a stale
// dry run write nothing, and so does a repeated commit.
//
// A commit takes the network's lifecycle lock (model.LockPaymentNetworkInTx),
// reads the state again under it, and refuses unless the digest is the
// expected one. It then writes everything, the month's grant and an
// audit_network_event in one transaction. Without an action the command only
// shows the network's state.
package main

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The term when --months is not given.
const networkEmbedStarterDefaultMonths = 12

// The time of a dry run or a commit; replaced by tests.
var networkEmbedStarterNow = server.NowUtc

func networkEmbedStarterCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	networkIdValue, _ := opts.String("--network_id")
	monthlyBytesValue, _ := opts.String("--monthly-bytes")
	clientLimitValue, _ := opts.String("--client-limit")
	monthsValue, _ := opts.String("--months")
	stop, _ := opts.Bool("--stop")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	// The dry run writes nothing: its process is read only, so PostgreSQL
	// refuses any write on its path.
	if !commit {
		server.RequirePgReadOnly()
	}
	return runNetworkEmbedStarter(context.Background(), stdout, stderr, networkIdValue, monthlyBytesValue, clientLimitValue, monthsValue, stop, commit, expect)
}

// The action and its arguments from the command line, or an error for an
// argument that does not parse.
func parseNetworkEmbedStarterArgs(
	networkIdValue string,
	monthlyBytesValue string,
	clientLimitValue string,
	monthsValue string,
	stop bool,
) (model.NetworkEmbedStarterArgs, error) {
	args := model.NetworkEmbedStarterArgs{Action: model.NetworkEmbedStarterShow}
	networkId, err := server.ParseId(networkIdValue)
	if err != nil {
		return args, fmt.Errorf("--network_id %q: %s", networkIdValue, err)
	}
	args.NetworkId = networkId
	switch {
	case stop:
		args.Action = model.NetworkEmbedStarterStop
	case monthlyBytesValue != "":
		args.Action = model.NetworkEmbedStarterSet
		args.MonthlyByteCount, err = model.ParseByteCount(monthlyBytesValue)
		if err != nil {
			return args, fmt.Errorf("--monthly-bytes %q: %s (use 1tib, 500gib or a byte count)", monthlyBytesValue, err)
		}
		args.ClientLimit, err = strconv.Atoi(clientLimitValue)
		if err != nil {
			return args, fmt.Errorf("--client-limit %q: %s", clientLimitValue, err)
		}
		args.Months = networkEmbedStarterDefaultMonths
		if monthsValue != "" {
			args.Months, err = strconv.Atoi(monthsValue)
			if err != nil {
				return args, fmt.Errorf("--months %q: %s", monthsValue, err)
			}
		}
	}
	return args, nil
}

// Prints the plan and returns the exit code: 0 for a show, for a dry run that
// can write and for a commit that wrote; 1 for a refusal or a failure, which
// write nothing; 2 for an argument that does not parse. A dry run that can
// write ends with the command that writes exactly what it printed.
func runNetworkEmbedStarter(
	ctx context.Context,
	stdout io.Writer,
	stderr io.Writer,
	networkIdValue string,
	monthlyBytesValue string,
	clientLimitValue string,
	monthsValue string,
	stop bool,
	commit bool,
	expect string,
) int {
	args, err := parseNetworkEmbedStarterArgs(networkIdValue, monthlyBytesValue, clientLimitValue, monthsValue, stop)
	if err != nil {
		fmt.Fprintf(stderr, "embed-starter: %s\n", err)
		return 2
	}
	if commit && args.Action == model.NetworkEmbedStarterShow {
		fmt.Fprintf(stderr, "embed-starter: --commit needs --monthly-bytes and --client-limit, or --stop\n")
		return 2
	}

	var plan *model.NetworkEmbedStarterPlan
	if commit {
		plan, err = model.CommitNetworkEmbedStarterAt(ctx, args, expect, networkEmbedStarterNow())
	} else {
		server.HandleError(func() {
			plan = model.PlanNetworkEmbedStarterAt(ctx, args, networkEmbedStarterNow())
		}, func(planErr error) {
			err = planErr
		})
	}
	if plan != nil {
		fmt.Fprint(stdout, networkEmbedStarterText(ctx, plan, commit))
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	if plan == nil {
		fmt.Fprintf(stderr, "embed-starter: no plan; nothing was written\n")
		return 1
	}
	if args.Action == model.NetworkEmbedStarterShow {
		return 0
	}
	if 0 < len(plan.Refusals) {
		fmt.Fprintf(stderr, "%s\n", model.ErrNetworkEmbedStarterRefused)
		return 1
	}
	if commit {
		if !plan.Committed || plan.AuditEventId == nil {
			fmt.Fprintf(stderr, "embed-starter: the commit reported nothing written\n")
			return 1
		}
		monthBalanceId := "none"
		if plan.MonthGrant != nil {
			monthBalanceId = plan.MonthGrant.BalanceId.String()
		}
		// the audit line, also in the process log
		line := fmt.Sprintf(
			"audit %s event_id=%s network_id=%s action=%s monthly_byte_count=%d months=%d client_limit=%d start_time=%s end_time=%s month_balance_id=%s digest=%s",
			model.AuditEventTypeNetworkEmbedStarter,
			*plan.AuditEventId,
			args.NetworkId,
			args.Action,
			plan.NextGrant.MonthlyByteCount,
			args.Months,
			args.ClientLimit,
			plan.NextGrant.StartTime.UTC().Format(time.RFC3339Nano),
			plan.NextGrant.EndTime.UTC().Format(time.RFC3339Nano),
			monthBalanceId,
			plan.Digest,
		)
		fmt.Fprintf(stdout, "%s\n", line)
		glog.Infof("[embed]%s\n", line)
		return 0
	}
	fmt.Fprintf(stdout, "to write exactly this: %s --commit --expect=%s\n", networkEmbedStarterCommandLine(args), plan.Digest)
	return 0
}

// The command line of the plan's action, as the dry run's last line repeats it.
func networkEmbedStarterCommandLine(args model.NetworkEmbedStarterArgs) string {
	switch args.Action {
	case model.NetworkEmbedStarterSet:
		return fmt.Sprintf(
			"bringyourctl network embed-starter --network_id=%s --monthly-bytes=%d --client-limit=%d --months=%d",
			args.NetworkId,
			args.MonthlyByteCount,
			args.ClientLimit,
			args.Months,
		)
	case model.NetworkEmbedStarterStop:
		return fmt.Sprintf("bringyourctl network embed-starter --network_id=%s --stop", args.NetworkId)
	default:
		return fmt.Sprintf("bringyourctl network embed-starter --network_id=%s", args.NetworkId)
	}
}

func networkEmbedStarterFormatBytes(byteCount model.ByteCount) string {
	return fmt.Sprintf("%d (%s)", byteCount, model.ByteCountHumanReadable(byteCount))
}

func networkEmbedStarterFormatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// The allowance row as the command prints it.
func networkEmbedStarterGrantText(grant *model.NetworkEmbedGrant, now time.Time) string {
	if grant == nil {
		return "none"
	}
	state := "running"
	if now.Before(grant.StartTime) {
		state = "not started"
	} else if !now.Before(grant.EndTime) {
		state = "ended"
	}
	lastMonth := "none"
	if grant.CycleStartTime != nil {
		lastMonth = grant.CycleStartTime.UTC().Format("2006-01")
	}
	return fmt.Sprintf(
		"%s a month, term %s to %s (%s), last month granted %s",
		networkEmbedStarterFormatBytes(grant.MonthlyByteCount),
		networkEmbedStarterFormatTime(grant.StartTime),
		networkEmbedStarterFormatTime(grant.EndTime),
		state,
		lastMonth,
	)
}

func networkEmbedStarterText(ctx context.Context, plan *model.NetworkEmbedStarterPlan, commit bool) string {
	b := &strings.Builder{}
	mode := "dry run (read only)"
	if commit {
		mode = "commit"
	} else if plan.Args.Action == model.NetworkEmbedStarterShow {
		mode = "show (read only)"
	}
	fmt.Fprintf(b, "embed-starter: %s at %s\n", mode, networkEmbedStarterFormatTime(plan.Time))
	if plan.NetworkExists {
		fmt.Fprintf(b, "network %s\n", plan.Args.NetworkId)
	} else {
		fmt.Fprintf(b, "network %s (no such network)\n", plan.Args.NetworkId)
	}
	embedState := "not enabled"
	if plan.EmbedEnabled {
		embedState = "enabled"
	} else if plan.EmbedEverEnabled {
		embedState = "disabled (was enabled)"
	}
	clientLimitSource := "default"
	if plan.ClientLimitOverride {
		clientLimitSource = "Embed plan"
	}
	fmt.Fprintf(b, "  embed %s, client limit %d (%s)\n", embedState, plan.ClientLimit, clientLimitSource)
	fmt.Fprintf(b, "  monthly allowance: %s\n", networkEmbedStarterGrantText(plan.Grant, plan.Time))
	if plan.NetworkExists {
		b.WriteString(networkEmbedNoCountryText(model.GetNetworkEmbedRequestCountryCode(ctx, plan.Args.NetworkId)))
	}
	if plan.Grant != nil && plan.Grant.BalanceId != nil {
		// what the last month's grant has left, for the operator only
		balance := model.GetNetworkEmbedGrantBalance(ctx, *plan.Grant.BalanceId)
		if balance == nil {
			fmt.Fprintf(b, "  last grant: balance %s (gone)\n", *plan.Grant.BalanceId)
		} else {
			fmt.Fprintf(
				b,
				"  last grant: balance %s, %s to %s, %s of %s left\n",
				balance.BalanceId,
				networkEmbedStarterFormatTime(balance.StartTime),
				networkEmbedStarterFormatTime(balance.EndTime),
				networkEmbedStarterFormatBytes(balance.BalanceByteCount),
				networkEmbedStarterFormatBytes(balance.StartBalanceByteCount),
			)
		}
	}

	switch plan.Args.Action {
	case model.NetworkEmbedStarterSet:
		fmt.Fprintf(b, "a commit writes, in one transaction:\n")
		fmt.Fprintf(b, "  embed enabled\n")
		fmt.Fprintf(b, "  client limit %d (the top-level client limit and the concurrent connection limit)\n", plan.Args.ClientLimit)
		if next := plan.NextGrant; next != nil {
			startTime := networkEmbedStarterFormatTime(next.StartTime)
			if plan.Grant == nil || !next.StartTime.Equal(plan.Grant.StartTime) {
				startTime = "the commit's time"
			}
			fmt.Fprintf(
				b,
				"  monthly allowance %s a month, term %s to %s (%d months, the current month first)\n",
				networkEmbedStarterFormatBytes(next.MonthlyByteCount),
				startTime,
				networkEmbedStarterFormatTime(next.EndTime),
				plan.Args.Months,
			)
		}
		if plan.GrantsMonth {
			startTime := networkEmbedStarterFormatTime(plan.MonthGrantStartTime)
			if plan.NextGrant != nil && plan.MonthGrantStartTime.Equal(plan.Time) {
				startTime = "the commit's time"
			}
			fmt.Fprintf(
				b,
				"  this month's grant: %s, %s to %s\n",
				networkEmbedStarterFormatBytes(plan.Args.MonthlyByteCount),
				startTime,
				networkEmbedStarterFormatTime(plan.MonthGrantEndTime),
			)
		} else if plan.NextGrant != nil {
			fmt.Fprintf(b, "  no grant this month: %s is granted already; the new amount applies from the next month\n", plan.MonthStartTime.Format("2006-01"))
		}
	case model.NetworkEmbedStarterStop:
		fmt.Fprintf(b, "a commit ends the term now: no later month is granted; this month's grant runs to its end\n")
	}
	if plan.Args.Action != model.NetworkEmbedStarterShow {
		state := "write"
		if 0 < len(plan.Refusals) {
			state = "refused"
		}
		fmt.Fprintf(b, "state %s\n", state)
	}
	for _, refusal := range plan.Refusals {
		if plan.Args.Action == model.NetworkEmbedStarterShow {
			fmt.Fprintf(b, "  %s\n", refusal)
		} else {
			fmt.Fprintf(b, "  refused: %s\n", refusal)
		}
	}
	if plan.Digest != "" {
		fmt.Fprintf(b, "digest %s\n", plan.Digest)
	}
	if plan.Committed {
		if plan.MonthGrant != nil {
			fmt.Fprintf(
				b,
				"granted: balance %s, %s, %s to %s\n",
				plan.MonthGrant.BalanceId,
				networkEmbedStarterFormatBytes(plan.MonthGrant.BalanceByteCount),
				networkEmbedStarterFormatTime(plan.MonthGrant.StartTime),
				networkEmbedStarterFormatTime(plan.MonthGrant.EndTime),
			)
		}
		fmt.Fprintf(b, "written\n")
	} else if commit {
		fmt.Fprintf(b, "nothing was written\n")
	}
	return b.String()
}

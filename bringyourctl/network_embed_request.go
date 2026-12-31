// The owner's self-serve Embed commands (model/network_embed_request_model.go,
// EMBED1.md §7): `bringyourctl network embed-requests` lists the requests,
// `network embed-approve` stores an offer on one, and `network embed-decline`
// declines one. The network then accepts the offered terms at ur.io, which
// starts its pack.
//
// Without --commit, approve and decline are dry runs in a read-only process,
// so PostgreSQL refuses any write on their path. A dry run prints the request,
// what a commit writes, and the digest a commit must name. The digest binds
// the inputs and the request's state, so an edit, another decision or an
// acceptance in between makes a stale dry run write nothing, and so does a
// repeated commit. A commit locks the request's row, reads it again, refuses
// unless the digest is the expected one, and writes the decision with an
// audit_network_event in one transaction.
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

// The time of a dry run or a commit; replaced by tests.
var networkEmbedDecisionNow = server.NowUtc

func networkEmbedRequestsCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	status, _ := opts.String("--status")
	// a list writes nothing: its process is read only
	server.RequirePgReadOnly()
	return runNetworkEmbedRequests(context.Background(), stdout, stderr, status)
}

func networkEmbedDecisionCommand(opts docopt.Opts, action model.NetworkEmbedDecisionAction, stdout io.Writer, stderr io.Writer) int {
	networkIdValue, _ := opts.String("--network_id")
	clientLimitValue, _ := opts.String("--client-limit")
	monthlyBytesValue, _ := opts.String("--monthly-bytes")
	monthsValue, _ := opts.String("--months")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	// The dry run writes nothing: its process is read only, so PostgreSQL
	// refuses any write on its path.
	if !commit {
		server.RequirePgReadOnly()
	}
	return runNetworkEmbedDecision(context.Background(), stdout, stderr, action, networkIdValue, clientLimitValue, monthlyBytesValue, monthsValue, commit, expect)
}

// The statuses the list filters on: embed_request.status.
var networkEmbedRequestStatuses = []string{
	model.EmbedRequestPending,
	model.EmbedRequestApproved,
	model.EmbedRequestDeclined,
	model.EmbedRequestAccepted,
}

// Prints the requests and returns the exit code: 0, or 2 for a status that
// does not parse.
func runNetworkEmbedRequests(ctx context.Context, stdout io.Writer, stderr io.Writer, status string) int {
	if status != "" && !strings.Contains(" "+strings.Join(networkEmbedRequestStatuses, " ")+" ", " "+status+" ") {
		fmt.Fprintf(stderr, "embed-requests: --status %q: use one of %s\n", status, strings.Join(networkEmbedRequestStatuses, ", "))
		return 2
	}
	records := model.ListNetworkEmbedRequests(ctx, status)
	fmt.Fprint(stdout, networkEmbedRequestsText(records, status))
	return 0
}

func networkEmbedRequestsText(records []*model.NetworkEmbedRequestRecord, status string) string {
	b := &strings.Builder{}
	filter := "every status"
	if status != "" {
		filter = "status " + status
	}
	fmt.Fprintf(b, "embed-requests: %d with %s\n", len(records), filter)
	for _, record := range records {
		fmt.Fprintf(b, "%s\n", networkEmbedRequestText(record))
	}
	return b.String()
}

// One request as the commands print it.
func networkEmbedRequestText(record *model.NetworkEmbedRequestRecord) string {
	b := &strings.Builder{}
	account := record.AccountUserAuth
	if account == "" {
		account = "no email login"
	}
	request := record.Request
	fmt.Fprintf(b, "network %s %q (%s): %s, requested %s\n", record.NetworkId, record.NetworkName, account, record.Status, networkEmbedDecisionFormatTime(request.RequestedAt))
	fmt.Fprintf(b, "  app %q, website %s\n", request.AppName, request.Website)
	contactEmail := request.ContactEmail
	if contactEmail == "" {
		contactEmail = "not given"
	}
	fmt.Fprintf(b, "  country: %s, contact email: %s\n", model.EmbedRequestCountryText(request.CountryCode), contactEmail)
	fmt.Fprintf(b, "  expected %d monthly users and %s a month\n", request.ExpectedMonthlyUsers, networkEmbedDecisionFormatBytes(request.ExpectedMonthlyBytes))
	fmt.Fprintf(b, "  use case: %s\n", strings.Join(strings.Fields(request.UseCase), " "))
	if record.Offer != nil {
		fmt.Fprintf(b, "  offer: %s\n", networkEmbedOfferText(record.Offer))
	}
	if record.DecisionTime != nil {
		fmt.Fprintf(b, "  decided %s\n", networkEmbedDecisionFormatTime(*record.DecisionTime))
	}
	if record.AcceptTime != nil {
		fmt.Fprintf(b, "  accepted %s\n", networkEmbedDecisionFormatTime(*record.AcceptTime))
	}
	if 0 < record.EarlierRequestCount {
		fmt.Fprintf(b, "  earlier requests: %d (declined, kept in embed_request_history)\n", record.EarlierRequestCount)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func networkEmbedOfferText(offer *model.NetworkEmbedOffer) string {
	return fmt.Sprintf(
		"client limit %d, %s a month, %d months from acceptance, terms %s",
		offer.ClientLimit,
		networkEmbedDecisionFormatBytes(offer.MonthlyBytes),
		offer.Months,
		offer.TermsVersion,
	)
}

// A byte count with its decimal reading, as Embed offers state data.
func networkEmbedDecisionFormatBytes(byteCount model.ByteCount) string {
	return fmt.Sprintf("%d (%s)", byteCount, model.FormatDecimalByteCount(byteCount))
}

func networkEmbedDecisionFormatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// Parses an offer's monthly data: a byte count, or a decimal amount with a
// tb or gb suffix (10tb is 10,000,000,000,000 bytes). Binary suffixes are
// refused: Embed offers state decimal data.
func parseNetworkEmbedOfferByteCount(value string) (model.ByteCount, error) {
	lower := strings.ToLower(strings.TrimSpace(value))
	for _, unit := range []struct {
		suffix string
		size   float64
	}{
		{suffix: "tb", size: 1e12},
		{suffix: "gb", size: 1e9},
	} {
		if strings.HasSuffix(lower, unit.suffix) && !strings.HasSuffix(lower, "i"+unit.suffix[1:]) {
			count, err := strconv.ParseFloat(strings.TrimSuffix(lower, unit.suffix), 64)
			if err != nil {
				return 0, err
			}
			return model.ByteCount(count * unit.size), nil
		}
	}
	count, err := strconv.ParseInt(lower, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("use a byte count, or a decimal amount such as 10tb or 500gb")
	}
	return model.ByteCount(count), nil
}

// The decision and its arguments from the command line, or an error for an
// argument that does not parse. An approval's offer defaults to the owner's:
// 100,000 clients, 10 TB a month, 3 months.
func parseNetworkEmbedDecisionArgs(
	action model.NetworkEmbedDecisionAction,
	networkIdValue string,
	clientLimitValue string,
	monthlyBytesValue string,
	monthsValue string,
) (model.NetworkEmbedDecisionArgs, error) {
	args := model.NetworkEmbedDecisionArgs{Action: action}
	networkId, err := server.ParseId(networkIdValue)
	if err != nil {
		return args, fmt.Errorf("--network_id %q: %s", networkIdValue, err)
	}
	args.NetworkId = networkId
	if action != model.NetworkEmbedDecisionApprove {
		return args, nil
	}
	args.ClientLimit = model.DefaultEmbedOfferClientLimit
	if clientLimitValue != "" {
		args.ClientLimit, err = strconv.Atoi(clientLimitValue)
		if err != nil {
			return args, fmt.Errorf("--client-limit %q: %s", clientLimitValue, err)
		}
	}
	args.MonthlyByteCount = model.DefaultEmbedOfferMonthlyByteCount
	if monthlyBytesValue != "" {
		args.MonthlyByteCount, err = parseNetworkEmbedOfferByteCount(monthlyBytesValue)
		if err != nil {
			return args, fmt.Errorf("--monthly-bytes %q: %s", monthlyBytesValue, err)
		}
	}
	args.Months = model.DefaultEmbedOfferMonths
	if monthsValue != "" {
		args.Months, err = strconv.Atoi(monthsValue)
		if err != nil {
			return args, fmt.Errorf("--months %q: %s", monthsValue, err)
		}
	}
	return args, nil
}

// The command line of a decision, as the dry run's last line repeats it.
func networkEmbedDecisionCommandLine(args model.NetworkEmbedDecisionArgs) string {
	if args.Action == model.NetworkEmbedDecisionApprove {
		return fmt.Sprintf(
			"bringyourctl network embed-approve --network_id=%s --client-limit=%d --monthly-bytes=%d --months=%d",
			args.NetworkId,
			args.ClientLimit,
			args.MonthlyByteCount,
			args.Months,
		)
	}
	return fmt.Sprintf("bringyourctl network embed-%s --network_id=%s", args.Action, args.NetworkId)
}

// Prints the plan and returns the exit code: 0 for a dry run that can write
// and for a commit that wrote; 1 for a refusal or a failure, which write
// nothing; 2 for an argument that does not parse. A dry run that can write
// ends with the command that writes exactly what it printed.
func runNetworkEmbedDecision(
	ctx context.Context,
	stdout io.Writer,
	stderr io.Writer,
	action model.NetworkEmbedDecisionAction,
	networkIdValue string,
	clientLimitValue string,
	monthlyBytesValue string,
	monthsValue string,
	commit bool,
	expect string,
) int {
	name := "embed-" + action
	args, err := parseNetworkEmbedDecisionArgs(action, networkIdValue, clientLimitValue, monthlyBytesValue, monthsValue)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %s\n", name, err)
		return 2
	}

	var plan *model.NetworkEmbedDecisionPlan
	if commit {
		server.HandleError(func() {
			plan, err = model.CommitNetworkEmbedDecisionAt(ctx, args, expect, networkEmbedDecisionNow())
		}, func(commitErr error) {
			err = commitErr
		})
	} else {
		server.HandleError(func() {
			plan = model.PlanNetworkEmbedDecisionAt(ctx, args, networkEmbedDecisionNow())
		}, func(planErr error) {
			err = planErr
		})
	}
	if plan != nil {
		fmt.Fprint(stdout, networkEmbedDecisionText(plan, commit))
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	if plan == nil {
		fmt.Fprintf(stderr, "%s: no plan; nothing was written\n", name)
		return 1
	}
	if 0 < len(plan.Refusals) {
		fmt.Fprintf(stderr, "%s\n", model.ErrNetworkEmbedDecisionRefused)
		return 1
	}
	if commit {
		if !plan.Committed || plan.AuditEventId == nil {
			fmt.Fprintf(stderr, "%s: the commit reported nothing written\n", name)
			return 1
		}
		eventType := model.AuditEventTypeNetworkEmbedDecline
		offer := "none"
		if action == model.NetworkEmbedDecisionApprove {
			eventType = model.AuditEventTypeNetworkEmbedApprove
			offer = fmt.Sprintf("%d/%d/%d/%s", plan.Offer.ClientLimit, plan.Offer.MonthlyBytes, plan.Offer.Months, plan.Offer.TermsVersion)
		}
		// the audit line, also in the process log
		line := fmt.Sprintf("audit %s event_id=%s network_id=%s offer=%s digest=%s", eventType, *plan.AuditEventId, args.NetworkId, offer, plan.Digest)
		fmt.Fprintf(stdout, "%s\n", line)
		glog.Infof("[embed]%s\n", line)
		return 0
	}
	fmt.Fprintf(stdout, "to write exactly this: %s --commit --expect=%s\n", networkEmbedDecisionCommandLine(args), plan.Digest)
	return 0
}

func networkEmbedDecisionText(plan *model.NetworkEmbedDecisionPlan, commit bool) string {
	b := &strings.Builder{}
	mode := "dry run (read only)"
	if commit {
		mode = "commit"
	}
	fmt.Fprintf(b, "embed-%s: %s at %s\n", plan.Args.Action, mode, networkEmbedDecisionFormatTime(plan.Time))
	if plan.Request == nil {
		fmt.Fprintf(b, "network %s: no Embed request\n", plan.Args.NetworkId)
	} else {
		fmt.Fprintf(b, "%s\n", networkEmbedRequestText(plan.Request))
	}
	fmt.Fprintf(b, "  status %s\n", plan.Status)
	switch plan.Args.Action {
	case model.NetworkEmbedDecisionApprove:
		if plan.Offer != nil {
			fmt.Fprintf(b, "a commit approves the request with the offer: %s\n", networkEmbedOfferText(plan.Offer))
			fmt.Fprintf(b, "  the network accepts the terms at ur.io to start the pack\n")
		}
	case model.NetworkEmbedDecisionDecline:
		fmt.Fprintf(b, "a commit declines the request and clears any offer\n")
	}
	for _, refusal := range plan.Refusals {
		fmt.Fprintf(b, "refused: %s\n", refusal)
	}
	if 0 < len(plan.Refusals) {
		fmt.Fprintf(b, "nothing was written\n")
	} else if commit && plan.Committed {
		fmt.Fprintf(b, "written\n")
	} else if commit {
		fmt.Fprintf(b, "nothing was written\n")
	}
	return b.String()
}

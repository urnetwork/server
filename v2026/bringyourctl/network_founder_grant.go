// `bringyourctl network founder --grant` puts a network on the Pro (Founder)
// plan (owner, 2026-12-17: "just add the buyers who asked to the founders
// plan"; model/network_founder_model.go). It writes the owner's grant: an
// active network_founder row, basis owner_grant, with the Founders' cap
// (model.NetworkFounderGrantProxyLimit, 1000 active hosted proxies) and the
// cutoff's time, so the network holds Pro (Founder) whenever it is Pro and
// follows a Founder's lapse rules: without Pro for longer than the lapse grace,
// the sweep marks the row lost.
//
// Refused, writing nothing:
//   - the id is not a live network;
//   - the network already has a row, in any state: the grant never replaces
//     one, and a lost row never comes back;
//   - the network is not a Pro buyer: it does not hold Pro now, or it has no
//     paid Pro period (model.NetworkFounderGrantFacts: a Stripe invoice that
//     charged, an App Store transaction with a price, a Play window that
//     charged, a crypto, Gamma or x402 payment, or a redeemed code that was
//     sold and whose balance is Pro, the lifetime-deal code (owner,
//     2026-12-17: "Yes, codes count"); a trial, a hold, a comp, a gift year, a
//     refunded period, a free code or a data-only code is not one).
//
// Without --commit the command is a dry run in a read-only process, so
// PostgreSQL refuses any write on its path. It prints:
//   - the network;
//   - whether it holds Pro now, and its paid Pro periods;
//   - its row, if any;
//   - the row a commit writes;
//   - the digest a commit must name.
//
// The digest binds the network, the row to write, whether the network holds
// Pro and each paid period, so a change between the dry run and the commit
// refuses the commit, and a repeated commit is refused by the row it wrote.
//
// A commit takes the lock every credit path takes (model.LockPaymentNetworkInTx),
// reads again in its transaction, refuses unless the digest is the expected
// one, writes the row, and prints the audit line, also in the process log.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	// a commit can write the row
	networkFounderGrantStateGrant = "grant"
	// a check failed; nothing will be written
	networkFounderGrantStateRefused = "refused"
)

var errNetworkFounderGrantRefused = errors.New("network founder --grant: refused; nothing was written")

var errNetworkFounderGrantDigestMismatch = errors.New("network founder --grant: --expect is not the digest of this grant and the network's Pro and paid periods now; nothing was written; run the dry run again")

type networkFounderGrantPlan struct {
	Time      time.Time
	NetworkId server.Id
	State     string
	// why the grant is refused; empty unless the state is refused
	Refusals []string

	NetworkName string
	// the network holds Pro at Time
	Pro bool
	// its paid Pro periods that started by Time, oldest first
	PaidPeriods []*model.NetworkFounderPaidPeriod
	// its row, whatever its state; nil when it has none
	Current *model.NetworkFounder
	// the row a commit writes
	Basis      string
	ProxyLimit int
	CutoffTime time.Time
	// set when the state is grant
	Digest string

	// a commit: the row it wrote
	Written *model.NetworkFounder
}

func (self *networkFounderGrantPlan) refuse(format string, args ...any) {
	self.Refusals = append(self.Refusals, fmt.Sprintf(format, args...))
}

func networkFounderGrantCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	networkIdValue, _ := opts.String("--network_id")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	// The dry run writes nothing: its process is read only, so PostgreSQL
	// refuses any write on its path.
	if !commit {
		server.RequirePgReadOnly()
	}
	return runNetworkFounderGrant(context.Background(), stdout, stderr, networkIdValue, commit, expect)
}

// Prints the plan and returns the exit code: 0 for a dry run that can grant
// and for a commit that granted; 1 for a refusal or a failure, which write
// nothing; 2 for an argument that does not parse. A dry run that can grant
// ends with the command that writes exactly what it printed.
func runNetworkFounderGrant(
	ctx context.Context,
	stdout io.Writer,
	stderr io.Writer,
	networkIdValue string,
	commit bool,
	expect string,
) int {
	networkId, err := server.ParseId(strings.TrimSpace(networkIdValue))
	if err != nil {
		fmt.Fprintf(stderr, "network founder --grant: --network_id %q: %s\n", networkIdValue, err)
		return 2
	}

	var plan *networkFounderGrantPlan
	if commit {
		plan, err = commitNetworkFounderGrant(ctx, networkId, strings.TrimSpace(expect))
	} else {
		plan, err = planNetworkFounderGrant(ctx, networkId)
	}
	if plan != nil {
		fmt.Fprint(stdout, networkFounderGrantText(plan, commit))
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	if plan == nil {
		fmt.Fprintf(stderr, "network founder --grant: no plan; nothing was written\n")
		return 1
	}
	if plan.State == networkFounderGrantStateRefused {
		fmt.Fprintf(stderr, "%s\n", errNetworkFounderGrantRefused)
		return 1
	}
	if commit {
		if plan.Written == nil {
			fmt.Fprintf(stderr, "network founder --grant: the commit reported no row\n")
			return 1
		}
		// the audit line, also in the process log
		line := fmt.Sprintf(
			"audit network_founder_grant network_id=%s state=%s basis=%s proxy_limit=%d cutoff=%s paid_periods=%d digest=%s",
			plan.Written.NetworkId,
			plan.Written.State,
			plan.Written.Basis,
			plan.Written.ProxyLimit,
			plan.Written.CutoffTime.UTC().Format(time.RFC3339),
			len(plan.PaidPeriods),
			plan.Digest,
		)
		fmt.Fprintf(stdout, "%s\n", line)
		glog.Infof("[network-founder-grant]%s\n", line)
		return 0
	}
	fmt.Fprintf(
		stdout,
		"to write exactly this: bringyourctl network founder --network_id=%s --grant --commit --expect=%s\n",
		plan.NetworkId,
		plan.Digest,
	)
	return 0
}

// The dry run: the plan in one read-only transaction.
func planNetworkFounderGrant(ctx context.Context, networkId server.Id) (plan *networkFounderGrantPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan = readNetworkFounderGrant(ctx, tx, networkId, server.NowUtc(), false)
		}, pgx.ReadOnly)
	}, func(err error) {
		returnErr = err
	})
	return
}

// Writes the row when its digest is expect. Returns the plan it read under the
// lock, and an error when it refuses or fails, in which case nothing was
// written.
func commitNetworkFounderGrant(ctx context.Context, networkId server.Id, expect string) (plan *networkFounderGrantPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan, returnErr = commitNetworkFounderGrantInTx(ctx, tx, networkId, expect, server.NowUtc())
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		if plan != nil {
			plan.Written = nil
		}
		returnErr = err
	})
	return
}

// The body of a commit, in a read-committed no-retry transaction. Every
// refusal returns before the write, so the transaction ends having written
// nothing.
func commitNetworkFounderGrantInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	expect string,
	now time.Time,
) (*networkFounderGrantPlan, error) {
	// no credit, end or delete of the network interleaves with the read; a
	// missing network is the plan's refusal
	if err := model.LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
		if !errors.Is(err, model.ErrPaymentNetworkNotFound) {
			return nil, err
		}
	}
	plan := readNetworkFounderGrant(ctx, tx, networkId, now, true)
	if plan.State == networkFounderGrantStateRefused {
		return plan, errNetworkFounderGrantRefused
	}
	if plan.Digest != expect {
		return plan, errNetworkFounderGrantDigestMismatch
	}
	written, err := model.AddNetworkFounderGrantInTx(ctx, tx, networkId, now)
	if err != nil {
		return plan, err
	}
	plan.Written = written
	return plan, nil
}

// Reads the network, whether it holds Pro, its paid periods and its row, and
// decides the state.
func readNetworkFounderGrant(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time, forUpdate bool) *networkFounderGrantPlan {
	plan := &networkFounderGrantPlan{
		Time:        now,
		NetworkId:   networkId,
		State:       networkFounderGrantStateRefused,
		PaidPeriods: []*model.NetworkFounderPaidPeriod{},
		Basis:       model.NetworkFounderBasisOwnerGrant,
		ProxyLimit:  model.NetworkFounderGrantProxyLimit,
		CutoffTime:  server.NetworkFounderCutoffTime(),
	}
	if refusal := model.LiveNetworkRefusal(ctx, tx, networkId); refusal != "" {
		plan.refuse("%s", refusal)
		return plan
	}
	plan.NetworkName, _, _ = model.GetNetworkAdminUserAuthInTx(ctx, tx, networkId)

	facts := model.ReadNetworkFounderGrantFactsInTx(ctx, tx, networkId, now, forUpdate)
	plan.Pro = facts.Pro
	plan.PaidPeriods = facts.PaidPeriods
	plan.Current = facts.Row
	if plan.Current != nil {
		plan.refuse("the network already has a Pro (Founder) row (state %s, basis %s): the grant never replaces one", plan.Current.State, plan.Current.Basis)
	}
	if !plan.Pro {
		plan.refuse("the network does not hold Pro now: a Founder row would hold nothing, and would lapse")
	}
	if len(plan.PaidPeriods) == 0 {
		plan.refuse("the network has no paid Pro period: it did not buy Pro (a trial, a hold, a comp, a gift year, a refunded period, a free code or a data-only code is not a purchase)")
	}

	if len(plan.Refusals) == 0 {
		plan.State = networkFounderGrantStateGrant
		plan.Digest = networkFounderGrantDigest(plan)
	}
	return plan
}

// The sha256, in hex, of the grant's canonical text: the network, the row to
// write, whether it holds Pro and one line per paid period.
func networkFounderGrantDigest(plan *networkFounderGrantPlan) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339Nano)
	}
	lines := []string{
		"urnetwork network founder grant v1",
		"network " + plan.NetworkId.String(),
		"basis " + plan.Basis,
		fmt.Sprintf("proxy limit %d", plan.ProxyLimit),
		"cutoff " + formatTime(plan.CutoffTime),
		fmt.Sprintf("pro %t", plan.Pro),
	}
	for _, period := range plan.PaidPeriods {
		lines = append(lines, fmt.Sprintf("paid %s %s %s", period.Market, formatTime(period.StartTime), formatTime(period.EndTime)))
	}
	if plan.Current != nil {
		lines = append(lines, fmt.Sprintf("current %s %s", plan.Current.State, plan.Current.Basis))
	} else {
		lines = append(lines, "current none")
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

func networkFounderGrantText(plan *networkFounderGrantPlan, commit bool) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339)
	}
	b := &strings.Builder{}
	mode := "dry run (read only)"
	if commit {
		mode = "commit"
	}
	fmt.Fprintf(b, "network founder --grant: %s at %s\n", mode, formatTime(plan.Time))
	if plan.NetworkName != "" {
		fmt.Fprintf(b, "network %s (%s)\n", plan.NetworkId, plan.NetworkName)
	} else {
		fmt.Fprintf(b, "network %s (not a live network)\n", plan.NetworkId)
	}
	fmt.Fprintf(b, "pro now: %t\n", plan.Pro)
	fmt.Fprintf(b, "paid Pro periods: %d\n", len(plan.PaidPeriods))
	for _, period := range plan.PaidPeriods {
		fmt.Fprintf(b, "  %s %s to %s\n", period.Market, formatTime(period.StartTime), formatTime(period.EndTime))
	}
	if plan.Current != nil {
		fmt.Fprintf(b, "founder row: %s (basis %s, proxy limit %d)\n", plan.Current.State, plan.Current.Basis, plan.Current.ProxyLimit)
	} else {
		fmt.Fprintf(b, "founder row: none\n")
	}
	fmt.Fprintf(
		b,
		"write a founder row: state %s, basis %s, proxy limit %d, cutoff %s\n",
		model.NetworkFounderStateActive,
		plan.Basis,
		plan.ProxyLimit,
		formatTime(plan.CutoffTime),
	)
	fmt.Fprintf(b, "state %s\n", plan.State)
	for _, refusal := range plan.Refusals {
		fmt.Fprintf(b, "  refused: %s\n", refusal)
	}
	if plan.Digest != "" {
		fmt.Fprintf(b, "digest %s\n", plan.Digest)
	}
	return b.String()
}

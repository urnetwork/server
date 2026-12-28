// `bringyourctl upgrade-plan` grants a network Pro by hand: one manual
// supporter renewal (market manual, no revenue) of --days days, 365 unless
// given, and the Pro cycle it makes due, as every credit path grants it
// (controller.AddRefreshTransferBalanceInTx). Support grants paid years that
// a payment path could not deliver, and make-good years, with it.
//
// Every grant names its kind, and there is no default:
//   - --given-back: the network paid for these days, or is owed them. They
//     count as paid for (the renewal's transaction id is
//     makegood:upgrade-plan:<audit event id>), so a plan bought later starts
//     after them, a gift year waits behind them, and a card or store plan that
//     renews over them gives them back again (model/store_overlap_model.go).
//   - --free-gift: a present. Nobody paid for these days, so they delay
//     nothing: a plan bought later starts at once and runs beside them.
//
// The id must name a live network (model.LiveNetworkRefusal). On 2025-09-14 a
// paid year was granted to a user's id, which shares its leading digits with
// its network's: the command wrote a renewal and a balance for any id, and
// the customer never got Pro. A refusal of a user's id names the network the
// user administers.
//
// A grant stacks: when the network's paid Pro runs past now (the end of its
// latest paid period, as the cycle grant reads its renewals), the new window
// starts there, so it adds to what the network has instead of overlapping
// it. Otherwise it starts at the commit's time. The window is the days, then
// a day of grace in which the renewal still holds Pro.
//
// Without --commit the command is a dry run in a read-only process, so
// PostgreSQL refuses any write on its path. It prints the network (id, name,
// admin sign-in), its open supporter renewals, its paid Pro end, the window a
// commit writes, and the digest a commit must name. The digest binds the
// network, the kind, the days, the window's start (the paid Pro end, or "the
// commit's time") and the identity of each open supporter renewal, so a renewal
// that lands, ends or moves between the dry run and the commit changes it, and a
// stale dry run or a repeated commit writes nothing.
//
// A commit takes the lock every credit path takes before it writes
// (model.LockPaymentNetworkInTx), so the network cannot be deleted under it,
// reads the plan again in its transaction, and refuses unless the digest is
// the expected one. It then writes the renewal, the due Pro cycle and an
// audit_network_event in one transaction, and refreshes the Pro cache.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// The audit_network_event type of a commit, recorded on the network.
const auditEventTypeUpgradePlanGranted model.AuditEventType = "upgrade_plan_granted"

// What the granted days are.
type upgradePlanKind string

const (
	// days the network paid for or is owed: they count as paid for
	upgradePlanKindGivenBack upgradePlanKind = "given-back"
	// days nobody paid for: they delay nothing
	upgradePlanKindFreeGift upgradePlanKind = "free-gift"
)

// What the kind means for a plan bought later, for the printed plan.
func (self upgradePlanKind) text() string {
	if self == upgradePlanKindGivenBack {
		return "days given back: a plan bought later starts after them"
	}
	return "free gift: a plan bought later starts at once, beside it"
}

// The command's tunables.
type upgradePlanSettings struct {
	// The length of the grant when --days is not given: a year.
	DefaultDays int
	// The longest grant: ten years. A longer --days is refused.
	MaxDays int
	// How long past its paid end the renewal holds Pro, so a renewal
	// processed late never drops the network out of Pro.
	Grace time.Duration
}

// A new instance on every call.
func defaultUpgradePlanSettings() *upgradePlanSettings {
	return &upgradePlanSettings{
		DefaultDays: 365,
		MaxDays:     3660,
		Grace:       24 * time.Hour,
	}
}

const (
	// a commit can write the grant
	upgradePlanStateGrant = "grant"
	// a check failed; nothing will be written
	upgradePlanStateRefused = "refused"
)

var errUpgradePlanRefused = errors.New("upgrade-plan: refused; nothing was written")

var errUpgradePlanDigestMismatch = errors.New("upgrade-plan: --expect is not the digest of this grant and the network's renewals now; nothing was written; run the dry run again")

// One open supporter renewal of the network.
type upgradePlanRenewal struct {
	Market      string
	StartTime   time.Time
	EndTime     time.Time
	PaidEndTime *time.Time
	NetRevenue  model.NanoCents
	// "" when the row has none
	TransactionId string
}

type upgradePlanPlan struct {
	Time      time.Time
	NetworkId server.Id
	Kind      upgradePlanKind
	Days      int
	State     string
	// why the grant is refused; empty unless the state is refused
	Refusals []string

	NetworkName   string
	AdminUserAuth string
	// open at Time, oldest first
	Renewals []*upgradePlanRenewal
	// the end of the latest paid period; zero when none runs past Time
	ProEnd time.Time
	// whether the network holds a Pro balance at Time
	Pro bool

	// the window a commit writes: from the paid Pro end when Stacked, else
	// from the commit's time (Time in a plan)
	Stacked     bool
	StartTime   time.Time
	PaidEndTime time.Time
	EndTime     time.Time
	// set when the state is grant
	Digest string

	// a commit: whether this run wrote the grant, whether it granted a Pro
	// cycle, the audit event, and what the services read after
	Committed    bool
	CycleGranted bool
	AuditEventId *server.Id
	ProAfter     bool
}

func (self *upgradePlanPlan) refuse(format string, args ...any) {
	self.Refusals = append(self.Refusals, fmt.Sprintf(format, args...))
}

// The audit_network_event details of a commit.
type upgradePlanAudit struct {
	Command     string          `json:"command"`
	Digest      string          `json:"digest"`
	Kind        upgradePlanKind `json:"kind"`
	Days        int             `json:"days"`
	Stacked     bool            `json:"stacked"`
	StartTime   time.Time       `json:"start_time"`
	PaidEndTime time.Time       `json:"paid_end_time"`
	EndTime     time.Time       `json:"end_time"`
}

func upgradePlanCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	networkIdValue, _ := opts.String("--network_id")
	kind := upgradePlanKind("")
	if givenBack, _ := opts.Bool("--given-back"); givenBack {
		kind = upgradePlanKindGivenBack
	} else if freeGift, _ := opts.Bool("--free-gift"); freeGift {
		kind = upgradePlanKindFreeGift
	}
	daysValue, _ := opts.String("--days")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	// The dry run writes nothing: its process is read only, so PostgreSQL
	// refuses any write on its path.
	if !commit {
		server.RequirePgReadOnly()
	}
	return runUpgradePlan(context.Background(), stdout, stderr, defaultUpgradePlanSettings(), networkIdValue, kind, daysValue, commit, expect)
}

// Prints the plan and returns the exit code: 0 for a dry run that can grant
// and for a commit that granted; 1 for a refusal or a failure, which write
// nothing; 2 for an argument that does not parse. A dry run that can grant
// ends with the command that grants exactly what it printed.
func runUpgradePlan(
	ctx context.Context,
	stdout io.Writer,
	stderr io.Writer,
	settings *upgradePlanSettings,
	networkIdValue string,
	kind upgradePlanKind,
	daysValue string,
	commit bool,
	expect string,
) int {
	networkId, err := server.ParseId(strings.TrimSpace(networkIdValue))
	if err != nil {
		fmt.Fprintf(stderr, "upgrade-plan: --network_id %q: %s\n", networkIdValue, err)
		return 2
	}
	if kind != upgradePlanKindGivenBack && kind != upgradePlanKindFreeGift {
		fmt.Fprintf(stderr, "upgrade-plan: name the days: --given-back (paid for or owed) or --free-gift (a present)\n")
		return 2
	}
	days := settings.DefaultDays
	if daysValue != "" {
		days, err = strconv.Atoi(strings.TrimSpace(daysValue))
		if err != nil {
			fmt.Fprintf(stderr, "upgrade-plan: --days %q: %s\n", daysValue, err)
			return 2
		}
	}

	var plan *upgradePlanPlan
	if commit {
		plan, err = commitUpgradePlan(ctx, settings, networkId, kind, days, expect)
	} else {
		plan, err = planUpgradePlan(ctx, settings, networkId, kind, days)
	}
	if plan != nil {
		fmt.Fprint(stdout, upgradePlanText(plan, commit))
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	if plan == nil {
		fmt.Fprintf(stderr, "upgrade-plan: no plan; nothing was written\n")
		return 1
	}
	if plan.State == upgradePlanStateRefused {
		fmt.Fprintf(stderr, "%s\n", errUpgradePlanRefused)
		return 1
	}
	if commit {
		if !plan.Committed || plan.AuditEventId == nil {
			fmt.Fprintf(stderr, "upgrade-plan: the commit reported no grant\n")
			return 1
		}
		// the audit line, also in the process log
		line := fmt.Sprintf(
			"audit %s event_id=%s network_id=%s kind=%s days=%d stacked=%t start_time=%s paid_end_time=%s end_time=%s digest=%s",
			auditEventTypeUpgradePlanGranted,
			*plan.AuditEventId,
			plan.NetworkId,
			plan.Kind,
			plan.Days,
			plan.Stacked,
			plan.StartTime.UTC().Format(time.RFC3339Nano),
			plan.PaidEndTime.UTC().Format(time.RFC3339Nano),
			plan.EndTime.UTC().Format(time.RFC3339Nano),
			plan.Digest,
		)
		fmt.Fprintf(stdout, "%s\n", line)
		glog.Infof("[upgrade-plan]%s\n", line)
		return 0
	}
	fmt.Fprintf(
		stdout,
		"to grant exactly this: bringyourctl upgrade-plan --network_id=%s --%s --days=%d --commit --expect=%s\n",
		plan.NetworkId,
		plan.Kind,
		plan.Days,
		plan.Digest,
	)
	return 0
}

// The dry run: the plan in one read-only transaction.
func planUpgradePlan(
	ctx context.Context,
	settings *upgradePlanSettings,
	networkId server.Id,
	kind upgradePlanKind,
	days int,
) (plan *upgradePlanPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan = readUpgradePlan(ctx, tx, settings, networkId, kind, days, server.NowUtc())
		}, pgx.ReadOnly)
	}, func(err error) {
		returnErr = err
	})
	return
}

// Writes the grant when its digest is expect. Returns the plan it read under
// the lock, and an error when it refuses or fails, in which case nothing was
// written.
func commitUpgradePlan(
	ctx context.Context,
	settings *upgradePlanSettings,
	networkId server.Id,
	kind upgradePlanKind,
	days int,
	expect string,
) (plan *upgradePlanPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan, returnErr = commitUpgradePlanInTx(ctx, tx, settings, networkId, kind, days, expect, server.NowUtc())
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		if plan != nil {
			plan.Committed = false
			plan.CycleGranted = false
			plan.AuditEventId = nil
		}
		returnErr = err
	})
	if returnErr != nil || plan == nil || !plan.Committed {
		return
	}
	if plan.CycleGranted {
		// the Pro grant is committed: refresh the entitlement so the services
		// see it at once, not after the Pro cache's ttl
		model.UpdateProNetwork(ctx, networkId)
	}
	plan.ProAfter = model.IsProNetwork(ctx, networkId)
	return
}

// The body of a commit, in a read-committed no-retry transaction. Every
// refusal returns before the first write, so the transaction ends having
// written nothing; any failure after the first write raises, which rolls the
// whole grant back.
func commitUpgradePlanInTx(
	ctx context.Context,
	tx server.PgTx,
	settings *upgradePlanSettings,
	networkId server.Id,
	kind upgradePlanKind,
	days int,
	expect string,
	now time.Time,
) (*upgradePlanPlan, error) {
	// the network cannot be deleted before this transaction ends; a missing
	// one is the plan's refusal
	if err := model.LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
		if !errors.Is(err, model.ErrPaymentNetworkNotFound) {
			return nil, err
		}
	}
	plan := readUpgradePlan(ctx, tx, settings, networkId, kind, days, now)
	if plan.State == upgradePlanStateRefused {
		return plan, errUpgradePlanRefused
	}
	if plan.Digest != expect {
		return plan, errUpgradePlanDigestMismatch
	}

	eventId := server.NewId()
	transactionId := ""
	if kind == upgradePlanKindGivenBack {
		// what makes the days count as paid for (model/pro_paid_cover_model.go)
		transactionId = model.MakeGoodTransactionId("upgrade-plan", eventId)
	}
	paidEndTime := plan.PaidEndTime
	server.Raise(model.AddSubscriptionRenewalInTx(tx, ctx, &model.SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          plan.StartTime,
		EndTime:            plan.EndTime,
		NetRevenue:         0,
		SubscriptionMarket: model.SubscriptionMarketManual,
		TransactionId:      transactionId,
		// the period the Pro cycles are cut from
		PaidEndTime: &paidEndTime,
	}))
	// the cycle due now: the new window's first when it starts now, the
	// running chain's when it is stacked; the sweep grants the later ones
	cycleGranted, err := controller.AddRefreshTransferBalanceInTx(tx, ctx, networkId)
	server.Raise(err)

	// the audit line, in the same transaction as the grant
	details, err := json.Marshal(&upgradePlanAudit{
		Command:     "bringyourctl upgrade-plan",
		Digest:      plan.Digest,
		Kind:        plan.Kind,
		Days:        plan.Days,
		Stacked:     plan.Stacked,
		StartTime:   plan.StartTime,
		PaidEndTime: plan.PaidEndTime,
		EndTime:     plan.EndTime,
	})
	server.Raise(err)
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO audit_network_event (
				event_id,
				event_time,
				network_id,
				event_type,
				event_details
			)
			VALUES ($1, $2, $3, $4, $5)
		`,
		eventId,
		now,
		networkId,
		auditEventTypeUpgradePlanGranted,
		string(details),
	))

	plan.Committed = true
	plan.CycleGranted = cycleGranted
	plan.AuditEventId = &eventId
	return plan, nil
}

// Reads the network, its open supporter renewals and its paid Pro at now, and
// decides the state and the window.
func readUpgradePlan(
	ctx context.Context,
	tx server.PgTx,
	settings *upgradePlanSettings,
	networkId server.Id,
	kind upgradePlanKind,
	days int,
	now time.Time,
) *upgradePlanPlan {
	plan := &upgradePlanPlan{
		Time:      now,
		NetworkId: networkId,
		Kind:      kind,
		Days:      days,
		State:     upgradePlanStateRefused,
		Renewals:  []*upgradePlanRenewal{},
	}
	if refusal := model.LiveNetworkRefusal(ctx, tx, networkId); refusal != "" {
		plan.refuse("%s", refusal)
	} else {
		plan.NetworkName, plan.AdminUserAuth, _ = model.GetNetworkAdminUserAuthInTx(ctx, tx, networkId)
	}
	if days < 1 || settings.MaxDays < days {
		plan.refuse("the grant must be 1 to %d days, not %d", settings.MaxDays, days)
	}

	result, err := tx.Query(
		ctx,
		`
			SELECT
				COALESCE(market, ''),
				start_time,
				end_time,
				paid_end_time,
				net_revenue_nano_cents,
				COALESCE(transaction_id, '')
			FROM subscription_renewal
			WHERE
				network_id = $1 AND
				subscription_type = $2 AND
				$3 < end_time
			ORDER BY start_time, end_time, COALESCE(market, ''), COALESCE(transaction_id, '')
		`,
		networkId,
		model.SubscriptionTypeSupporter,
		now,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			renewal := &upgradePlanRenewal{}
			server.Raise(result.Scan(
				&renewal.Market,
				&renewal.StartTime,
				&renewal.EndTime,
				&renewal.PaidEndTime,
				&renewal.NetRevenue,
				&renewal.TransactionId,
			))
			plan.Renewals = append(plan.Renewals, renewal)
		}
	})

	periods, pro := model.ReadProPaidStateInTx(tx, ctx, networkId, now)
	plan.Pro = pro
	for _, period := range periods {
		if now.Before(period.EndTime) && plan.ProEnd.Before(period.EndTime) {
			plan.ProEnd = period.EndTime
		}
	}

	plan.StartTime = now
	if !plan.ProEnd.IsZero() {
		plan.Stacked = true
		plan.StartTime = plan.ProEnd
	}
	plan.PaidEndTime = plan.StartTime.Add(time.Duration(days) * 24 * time.Hour)
	plan.EndTime = plan.PaidEndTime.Add(settings.Grace)

	if len(plan.Refusals) == 0 {
		plan.State = upgradePlanStateGrant
		plan.Digest = upgradePlanDigest(plan, settings)
	}
	return plan
}

// The sha256, in hex, of the grant's canonical text: the inputs, the window's
// start, then one line per open supporter renewal. A start at the commit's
// time is digested as such, not as a time.
func upgradePlanDigest(plan *upgradePlanPlan, settings *upgradePlanSettings) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339Nano)
	}
	start := "now"
	if plan.Stacked {
		start = formatTime(plan.StartTime)
	}
	lines := []string{
		"urnetwork upgrade-plan v2",
		"network " + plan.NetworkId.String(),
		"kind " + string(plan.Kind),
		fmt.Sprintf("days %d", plan.Days),
		fmt.Sprintf("grace %s", settings.Grace),
		"start " + start,
		"market " + model.SubscriptionMarketManual,
	}
	for _, renewal := range plan.Renewals {
		paidEnd := "none"
		if renewal.PaidEndTime != nil {
			paidEnd = formatTime(*renewal.PaidEndTime)
		}
		lines = append(lines, fmt.Sprintf(
			"renewal %s %s %s %s %d %s",
			renewal.Market,
			formatTime(renewal.StartTime),
			formatTime(renewal.EndTime),
			paidEnd,
			renewal.NetRevenue,
			renewal.TransactionId,
		))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

func upgradePlanText(plan *upgradePlanPlan, commit bool) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339)
	}
	b := &strings.Builder{}
	mode := "dry run (read only)"
	if commit {
		mode = "commit"
	}
	fmt.Fprintf(b, "upgrade-plan: %s at %s\n", mode, formatTime(plan.Time))
	if plan.NetworkName != "" {
		adminUserAuth := plan.AdminUserAuth
		if adminUserAuth == "" {
			adminUserAuth = "no email or phone sign-in"
		}
		fmt.Fprintf(b, "network %s (%s), admin %s\n", plan.NetworkId, plan.NetworkName, adminUserAuth)
	} else {
		fmt.Fprintf(b, "network %s (not a live network)\n", plan.NetworkId)
	}
	fmt.Fprintf(b, "open supporter renewals: %d\n", len(plan.Renewals))
	for _, renewal := range plan.Renewals {
		paidEnd := "not recorded"
		if renewal.PaidEndTime != nil {
			paidEnd = formatTime(*renewal.PaidEndTime)
		}
		market := renewal.Market
		if market == "" {
			market = "none"
		}
		fmt.Fprintf(
			b,
			"  %s %s to %s, paid to %s, revenue %d nano cents",
			market,
			formatTime(renewal.StartTime),
			formatTime(renewal.EndTime),
			paidEnd,
			renewal.NetRevenue,
		)
		if renewal.TransactionId != "" {
			fmt.Fprintf(b, ", transaction %s", renewal.TransactionId)
		}
		fmt.Fprintf(b, "\n")
	}
	if plan.ProEnd.IsZero() {
		fmt.Fprintf(b, "paid Pro: none runs past now; pro now %t\n", plan.Pro)
	} else {
		fmt.Fprintf(b, "paid Pro through %s; pro now %t\n", formatTime(plan.ProEnd), plan.Pro)
	}
	start := "the commit's time"
	if plan.Stacked {
		start = formatTime(plan.StartTime) + ", the paid Pro end"
	}
	fmt.Fprintf(b, "insert one manual supporter renewal of %d days, no revenue:\n", plan.Days)
	fmt.Fprintf(b, "  %s\n", plan.Kind.text())
	fmt.Fprintf(b, "  from %s\n", start)
	fmt.Fprintf(b, "  paid to %s, Pro to %s with its grace\n", formatTime(plan.PaidEndTime), formatTime(plan.EndTime))
	fmt.Fprintf(b, "state %s\n", plan.State)
	for _, refusal := range plan.Refusals {
		fmt.Fprintf(b, "  refused: %s\n", refusal)
	}
	if plan.Digest != "" {
		fmt.Fprintf(b, "digest %s\n", plan.Digest)
	}
	if plan.Committed {
		fmt.Fprintf(
			b,
			"granted: renewal %s to %s on network %s; Pro cycle granted now %t; pro now %t\n",
			formatTime(plan.StartTime),
			formatTime(plan.EndTime),
			plan.NetworkId,
			plan.CycleGranted,
			plan.ProAfter,
		)
	} else if commit {
		fmt.Fprintf(b, "nothing was written\n")
	}
	return b.String()
}

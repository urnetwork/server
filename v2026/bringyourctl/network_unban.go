// `bringyourctl network unban` lifts a network's ban (model/network_ban_model.go)
// when the ban has the reason the operator names (owner, 2026-12-19: "Add an
// unban command first"). In one transaction the ban's row goes and an
// audit_network_event network_unbanned records the ban, the command and the
// digest (model.UnbanNetworkInTx). The network signs in again at once: every
// mint reads network_ban in its own transaction, and nothing caches it. The
// hosted proxies the ban removed stay removed, and a hosted proxy that sends
// to SMTP's port 25 again bans the network again.
//
// Refused, writing nothing: the network has no ban, or its ban has another
// reason.
//
// Without --commit the command is a dry run in a read-only process, so
// PostgreSQL refuses any write on its path. It prints the network, its ban,
// its active hosted proxies, what a commit removes and the digest a commit
// must name, which binds the network, the reason and the ban's time, so a ban
// lifted and recorded again between the dry run and the commit refuses the
// commit, and a repeated commit is refused by the ban it removed.
//
// A commit reads the ban again under its row lock, refuses unless the digest
// is the expected one, removes the row and records the audit event, then
// prints what it removed and the audit line, also in the process log.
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
	// a commit can lift the ban
	networkUnbanStateUnban = "unban"
	// a check failed; nothing will be written
	networkUnbanStateRefused = "refused"
)

// The command recorded in the audit event.
const networkUnbanCommandName = "bringyourctl network unban"

var errNetworkUnbanRefused = errors.New("network unban: refused; nothing was written")

var errNetworkUnbanDigestMismatch = errors.New("network unban: --expect is not the digest of the network's ban now; nothing was written; run the dry run again")

type networkUnbanPlan struct {
	Time      time.Time
	NetworkId server.Id
	Reason    string
	State     string
	// why the unban is refused; empty unless the state is refused
	Refusals []string

	NetworkExists bool
	NetworkName   string
	// the network's ban, whatever its reason; nil when it has none
	Ban *model.NetworkBan
	// the network's active hosted proxies, which an unban does not restore
	ActiveHostedProxyCount int
	// set when the state is unban
	Digest string

	// a commit: what it removed and its audit event
	Unbanned *model.NetworkUnbanned
}

func (self *networkUnbanPlan) refuse(format string, args ...any) {
	self.Refusals = append(self.Refusals, fmt.Sprintf(format, args...))
}

func networkUnbanCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	networkIdValue, _ := opts.String("--network_id")
	reason, _ := opts.String("--reason")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	// The dry run writes nothing: its process is read only, so PostgreSQL
	// refuses any write on its path.
	if !commit {
		server.RequirePgReadOnly()
	}
	return runNetworkUnban(context.Background(), stdout, stderr, networkIdValue, reason, commit, expect)
}

// Prints the plan and returns the exit code: 0 for a dry run that can lift the
// ban and for a commit that lifted it; 1 for a refusal or a failure, which
// write nothing; 2 for an argument that does not parse. A dry run that can
// lift the ban ends with the command that lifts exactly what it printed.
func runNetworkUnban(
	ctx context.Context,
	stdout io.Writer,
	stderr io.Writer,
	networkIdValue string,
	reasonValue string,
	commit bool,
	expect string,
) int {
	networkId, err := server.ParseId(strings.TrimSpace(networkIdValue))
	if err != nil {
		fmt.Fprintf(stderr, "network unban: --network_id %q: %s\n", networkIdValue, err)
		return 2
	}
	reason := strings.TrimSpace(reasonValue)
	if reason == "" {
		fmt.Fprintf(stderr, "network unban: --reason is empty; name the ban's reason, e.g. %s\n", model.NetworkBanReasonHostedProxySmtp)
		return 2
	}

	var plan *networkUnbanPlan
	if commit {
		plan, err = commitNetworkUnban(ctx, networkId, reason, strings.TrimSpace(expect))
	} else {
		plan, err = planNetworkUnban(ctx, networkId, reason)
	}
	if plan != nil {
		fmt.Fprint(stdout, networkUnbanText(plan, commit))
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	if plan == nil {
		fmt.Fprintf(stderr, "network unban: no plan; nothing was written\n")
		return 1
	}
	if plan.State == networkUnbanStateRefused {
		fmt.Fprintf(stderr, "%s\n", errNetworkUnbanRefused)
		return 1
	}
	if commit {
		if plan.Unbanned == nil {
			fmt.Fprintf(stderr, "network unban: the commit reported no ban removed\n")
			return 1
		}
		// the audit line, also in the process log
		line := fmt.Sprintf(
			"audit %s event_id=%s network_id=%s reason=%s ban_time=%s digest=%s",
			model.AuditEventTypeNetworkUnbanned,
			plan.Unbanned.AuditEventId,
			plan.Unbanned.Ban.NetworkId,
			plan.Unbanned.Ban.Reason,
			plan.Unbanned.Ban.BanTime.UTC().Format(time.RFC3339Nano),
			plan.Digest,
		)
		fmt.Fprintf(stdout, "%s\n", line)
		glog.Infof("[network-unban]%s\n", line)
		return 0
	}
	fmt.Fprintf(
		stdout,
		"to lift exactly this ban: bringyourctl network unban --network_id=%s --reason=%s --commit --expect=%s\n",
		plan.NetworkId,
		plan.Reason,
		plan.Digest,
	)
	return 0
}

// The dry run: the plan in one read-only transaction.
func planNetworkUnban(ctx context.Context, networkId server.Id, reason string) (plan *networkUnbanPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan = readNetworkUnban(ctx, tx, networkId, reason, server.NowUtc(), false)
		}, pgx.ReadOnly)
	}, func(err error) {
		returnErr = err
	})
	return
}

// Lifts the ban when its digest is expect. Returns the plan it read under the
// ban's row lock, and an error when it refuses or fails, in which case nothing
// was written.
func commitNetworkUnban(ctx context.Context, networkId server.Id, reason string, expect string) (plan *networkUnbanPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan, returnErr = commitNetworkUnbanInTx(ctx, tx, networkId, reason, expect, server.NowUtc())
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		if plan != nil {
			plan.Unbanned = nil
		}
		returnErr = err
	})
	return
}

// The body of a commit, in a read-committed no-retry transaction. Every
// refusal returns before the write, so the transaction ends having written
// nothing; a failure after it raises, which rolls the removal and its audit
// event back together.
func commitNetworkUnbanInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	reason string,
	expect string,
	now time.Time,
) (*networkUnbanPlan, error) {
	plan := readNetworkUnban(ctx, tx, networkId, reason, now, true)
	if plan.State == networkUnbanStateRefused {
		return plan, errNetworkUnbanRefused
	}
	if plan.Digest != expect {
		return plan, errNetworkUnbanDigestMismatch
	}
	unbanned := model.UnbanNetworkInTx(ctx, tx, networkId, reason, model.NetworkUnbanSource{
		Command: networkUnbanCommandName,
		Digest:  plan.Digest,
	})
	// the row is locked since the read, so the removal is the ban read
	if unbanned == nil || !unbanned.Ban.BanTime.Equal(plan.Ban.BanTime) {
		server.Raise(errors.New("network unban: the removal is not the ban read under its lock; nothing was written"))
	}
	plan.Unbanned = unbanned
	return plan, nil
}

// Reads the network, its ban (locked with lock) and its active hosted proxies,
// and decides the state.
func readNetworkUnban(ctx context.Context, tx server.PgTx, networkId server.Id, reason string, now time.Time, lock bool) *networkUnbanPlan {
	plan := &networkUnbanPlan{
		Time:      now,
		NetworkId: networkId,
		Reason:    reason,
		State:     networkUnbanStateRefused,
	}
	result, err := tx.Query(
		ctx,
		`SELECT network_name FROM network WHERE network_id = $1`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&plan.NetworkName))
			plan.NetworkExists = true
		}
	})
	plan.Ban = model.GetNetworkBanInTx(ctx, tx, networkId, lock)
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT count(*)
			FROM network_client
			INNER JOIN proxy_client ON proxy_client.client_id = network_client.client_id
			WHERE
				network_client.network_id = $1 AND
				network_client.active = true
		`,
		networkId,
	).Scan(&plan.ActiveHostedProxyCount))

	switch {
	case plan.Ban == nil:
		plan.refuse("the network has no ban")
	case plan.Ban.Reason != reason:
		plan.refuse("the network's ban has reason %s, not %s", plan.Ban.Reason, reason)
	}
	if len(plan.Refusals) == 0 {
		plan.State = networkUnbanStateUnban
		plan.Digest = networkUnbanDigest(plan.NetworkId, plan.Ban)
	}
	return plan
}

// The first 16 hex digits of the sha256 of the network, the ban's reason and
// the ban's time.
func networkUnbanDigest(networkId server.Id, ban *model.NetworkBan) string {
	lines := []string{
		"urnetwork network unban v1",
		"network " + networkId.String(),
		"reason " + ban.Reason,
		"ban_time " + ban.BanTime.UTC().Format(time.RFC3339Nano),
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

func networkUnbanText(plan *networkUnbanPlan, commit bool) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339Nano)
	}
	b := &strings.Builder{}
	mode := "dry run (read only)"
	if commit {
		mode = "commit"
	}
	fmt.Fprintf(b, "network unban: %s at %s\n", mode, formatTime(plan.Time))
	if plan.NetworkExists {
		fmt.Fprintf(b, "network %s (%s)\n", plan.NetworkId, plan.NetworkName)
	} else {
		fmt.Fprintf(b, "network %s (no such network)\n", plan.NetworkId)
	}
	if plan.Ban != nil {
		fmt.Fprintf(b, "ban: reason %s, at %s\n", plan.Ban.Reason, formatTime(plan.Ban.BanTime))
	} else {
		fmt.Fprintf(b, "ban: none\n")
	}
	fmt.Fprintf(b, "active hosted proxies: %d (an unban restores none the ban removed)\n", plan.ActiveHostedProxyCount)
	fmt.Fprintf(b, "reason to lift: %s\n", plan.Reason)
	if plan.State == networkUnbanStateUnban {
		fmt.Fprintf(b, "remove the network_ban row (network %s, reason %s, at %s) and record audit_network_event %s\n", plan.NetworkId, plan.Ban.Reason, formatTime(plan.Ban.BanTime), model.AuditEventTypeNetworkUnbanned)
	}
	fmt.Fprintf(b, "state %s\n", plan.State)
	for _, refusal := range plan.Refusals {
		fmt.Fprintf(b, "  refused: %s\n", refusal)
	}
	if plan.Digest != "" {
		fmt.Fprintf(b, "digest %s\n", plan.Digest)
	}
	if plan.Unbanned != nil {
		fmt.Fprintf(
			b,
			"removed: network_ban network %s reason %s ban_time %s; audit event %s\n",
			plan.Unbanned.Ban.NetworkId,
			plan.Unbanned.Ban.Reason,
			formatTime(plan.Unbanned.Ban.BanTime),
			plan.Unbanned.AuditEventId,
		)
	} else if commit {
		fmt.Fprintf(b, "nothing was written\n")
	}
	return b.String()
}

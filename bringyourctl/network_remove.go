// bringyourctl network remove removes a network and its users for support,
// as the account deletion does but without its store steps: no store snapshot
// is passed, so any active Stripe, App Store or Google Play renewal refuses
// the removal (cancel it at the store, or let it end, first). A user that is
// the last Owner of a team is refused as the route refuses it (§7.5's last
// Owner), and the refusal names the team. The removal queues the Brevo
// contact removal of every sign-in address in its own transaction
// (controller.RemoveNetworkAndContacts); until the 2026-11-13 review this
// command dropped the addresses and queued nothing, so the contacts stayed in
// Brevo.
//
// --dry-run removes nothing: in a read-only process it prints the network,
// its admin and sign-ins, whether the removal would refuse (an active Stripe,
// App Store or Google Play renewal), the purchase records the account leaves
// behind (renewals, subscription and payout payments, crypto intents, paid
// balances, a Founder row) and its clients and devices, with the digest of all
// of it. --expect=<digest> removes the network only if, in the removal's own
// transaction (controller.RemoveNetworkAndContactsChecked), all of it is still
// what the dry run with that digest printed. Without either the command
// removes at once, as before.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func networkRemove(opts docopt.Opts) {
	networkIdStr, _ := opts.String("--network_id")
	userIdStr, _ := opts.String("--user_id")

	networkId, err := server.ParseId(networkIdStr)
	if err != nil {
		panic(err)
	}
	userId, err := server.ParseId(userIdStr)
	if err != nil {
		panic(err)
	}
	dryRun, _ := opts.Bool("--dry-run")
	expect, _ := opts.String("--expect")
	if dryRun {
		server.RequirePgReadOnly()
		os.Exit(runNetworkRemoveDryRun(context.Background(), os.Stdout, os.Stderr, networkId, userId))
	}
	if expect != "" {
		os.Exit(runNetworkRemoveExpect(context.Background(), os.Stdout, os.Stderr, networkId, userId, strings.TrimSpace(expect)))
	}
	if code := runNetworkRemove(context.Background(), os.Stdout, networkId, userId); code != 0 {
		os.Exit(code)
	}
}

// Removes the network and returns the exit code. Prints the outcome
// (networkRemoveText).
func runNetworkRemove(ctx context.Context, stdout io.Writer, networkId server.Id, userId server.Id) int {
	// an in-process owner of no user and no address, as the queued removal
	// tasks need one
	clientSession := session.NewLocalClientSession(ctx, "", nil)
	defer clientSession.Cancel()
	text, removed := networkRemoveText(networkId, controller.RemoveNetworkAndContacts(clientSession, networkId, &userId, nil))
	fmt.Fprint(stdout, text)
	if !removed {
		return 1
	}
	return 0
}

// What `network remove` prints for the removal, and whether it removed the
// network. A removal says how many sign-in addresses it queued for removal
// from Brevo, never the addresses; the last Owner's refusal names the team and
// what to do first.
func networkRemoveText(networkId server.Id, removal *model.RemoveNetworkResult) (string, bool) {
	switch removal.Outcome {
	case model.RemoveNetworkRemoved:
		return fmt.Sprintf("network %s removed; %d sign-in address(es) queued for removal from Brevo\n", networkId, len(removal.UserAuths)), true
	case model.RemoveNetworkLastTeamOwner:
		if team := removal.LastOwnerTeam; team != nil {
			format := "network %s was not removed: %s: the user is the last Owner of team %s (%s); make another member Owner, or delete the team, first\n"
			if team.ThroughIdp {
				format = "network %s was not removed: %s: the user is the only Owner of team %s (%s) who has signed in through the IdP it requires; have another Owner sign in through it, stop requiring it, or delete the team, first\n"
			}
			return fmt.Sprintf(
				format,
				networkId,
				removal.Outcome,
				team.NetworkId,
				team.NetworkName,
			), false
		}
	}
	return fmt.Sprintf("network %s was not removed: %s\n", networkId, removal.Outcome), false
}

const (
	// the removal would remove the network
	networkRemoveStateRemove = "remove"
	// the removal would refuse; nothing will be removed
	networkRemoveStateRefused = "refused"
)

var errNetworkRemoveRefused = errors.New("network remove: refused; nothing was removed")

var errNetworkRemoveDigestMismatch = errors.New("network remove: --expect is not the digest of the network now; nothing was removed; run the dry run again")

// What a removal of the network would remove and leave, read in one
// transaction.
type networkRemovePlan struct {
	Time      time.Time
	NetworkId server.Id
	UserId    server.Id
	State     string
	Refusals  []string

	NetworkName string
	AdminUserId server.Id
	AuthType    string
	// sign-ins of the admin
	PasswordSignIns   int
	SsoSignIns        int
	WalletSignIns     []string
	SeedphraseSignIns int

	// renewals active now, by market
	ActiveRenewalMarkets []string
	// purchase records, all time
	Renewals             int
	SubscriptionPayments int
	AccountPayments      int
	CryptoIntents        int
	PaidBalances         int
	FounderRows          int

	Clients       int
	ActiveClients int
	Devices       int

	Digest string
}

func (self *networkRemovePlan) refuse(format string, args ...any) {
	self.Refusals = append(self.Refusals, fmt.Sprintf(format, args...))
}

func readNetworkRemovePlanInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, now time.Time) *networkRemovePlan {
	plan := &networkRemovePlan{
		Time:                 now,
		NetworkId:            networkId,
		UserId:               userId,
		State:                networkRemoveStateRefused,
		WalletSignIns:        []string{},
		ActiveRenewalMarkets: []string{},
	}
	found := false
	result, err := tx.Query(
		ctx,
		`
			SELECT network.network_name, network.admin_user_id, COALESCE(network_user.auth_type::text, '')
			FROM network
			LEFT JOIN network_user ON network_user.user_id = network.admin_user_id
			WHERE network.network_id = $1
		`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&plan.NetworkName, &plan.AdminUserId, &plan.AuthType))
			found = true
		}
	})
	if !found {
		plan.refuse("not a network")
		return plan
	}
	if plan.AdminUserId != userId {
		plan.refuse("--user_id is not the network's admin")
		return plan
	}

	count := func(sql string, args ...any) (n int) {
		server.Raise(tx.QueryRow(ctx, sql, args...).Scan(&n))
		return
	}
	plan.PasswordSignIns = count(`SELECT COUNT(*) FROM network_user_auth_password WHERE user_id = $1`, userId)
	plan.SsoSignIns = count(`SELECT COUNT(*) FROM network_user_auth_sso WHERE user_id = $1`, userId)
	plan.SeedphraseSignIns = count(`SELECT COUNT(*) FROM network_user_auth_seedphrase WHERE user_id = $1`, userId)
	result, err = tx.Query(ctx, `SELECT blockchain FROM network_user_auth_wallet WHERE user_id = $1 ORDER BY blockchain`, userId)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var blockchain string
			server.Raise(result.Scan(&blockchain))
			plan.WalletSignIns = append(plan.WalletSignIns, blockchain)
		}
	})

	result, err = tx.Query(
		ctx,
		`
			SELECT DISTINCT market
			FROM subscription_renewal
			WHERE network_id = $1 AND now() < end_time
			ORDER BY market
		`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var market string
			server.Raise(result.Scan(&market))
			plan.ActiveRenewalMarkets = append(plan.ActiveRenewalMarkets, market)
		}
	})
	plan.Renewals = count(`SELECT COUNT(*) FROM subscription_renewal WHERE network_id = $1`, networkId)
	plan.SubscriptionPayments = count(`SELECT COUNT(*) FROM subscription_payment WHERE network_id = $1`, networkId)
	plan.AccountPayments = count(`SELECT COUNT(*) FROM account_payment WHERE network_id = $1`, networkId)
	plan.CryptoIntents = count(`SELECT COUNT(*) FROM crypto_payment_intent WHERE network_id = $1`, networkId)
	plan.PaidBalances = count(
		`
			SELECT COUNT(*) FROM transfer_balance
			WHERE
				network_id = $1 AND
				(0 < net_revenue_nano_cents OR 0 < subsidy_net_revenue_nano_cents OR pro OR purchase_token IS NOT NULL)
		`,
		networkId,
	)
	plan.FounderRows = count(`SELECT COUNT(*) FROM network_founder WHERE network_id = $1`, networkId)
	plan.Clients = count(`SELECT COUNT(*) FROM network_client WHERE network_id = $1`, networkId)
	plan.ActiveClients = count(`SELECT COUNT(*) FROM network_client WHERE network_id = $1 AND active`, networkId)
	plan.Devices = count(`SELECT COUNT(*) FROM device WHERE network_id = $1`, networkId)

	for _, market := range plan.ActiveRenewalMarkets {
		plan.refuse("an active %s renewal: cancel it at the store, or let it end, first", market)
	}
	if 0 < len(plan.Refusals) {
		return plan
	}
	plan.State = networkRemoveStateRemove
	plan.Digest = networkRemoveDigest(plan)
	return plan
}

// The sha256, in hex, of everything the dry run prints but its time.
func networkRemoveDigest(plan *networkRemovePlan) string {
	lines := []string{
		"urnetwork network remove v1",
		"network " + plan.NetworkId.String(),
		"admin " + plan.AdminUserId.String() + " " + plan.AuthType,
		fmt.Sprintf("sign-ins password %d sso %d wallet %s seedphrase %d", plan.PasswordSignIns, plan.SsoSignIns, strings.Join(plan.WalletSignIns, ","), plan.SeedphraseSignIns),
		"active renewals " + strings.Join(plan.ActiveRenewalMarkets, ","),
		fmt.Sprintf(
			"records renewals %d subscription payments %d payout payments %d crypto intents %d paid balances %d founder %d",
			plan.Renewals, plan.SubscriptionPayments, plan.AccountPayments, plan.CryptoIntents, plan.PaidBalances, plan.FounderRows,
		),
		fmt.Sprintf("clients %d active %d devices %d", plan.Clients, plan.ActiveClients, plan.Devices),
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

func networkRemovePlanText(plan *networkRemovePlan) string {
	b := &strings.Builder{}
	fmt.Fprintf(b, "network remove: dry run (read only) at %s\n", plan.Time.UTC().Format(time.RFC3339))
	fmt.Fprintf(b, "network %s (%s)\n", plan.NetworkId, plan.NetworkName)
	if plan.AdminUserId != (server.Id{}) {
		fmt.Fprintf(b, "admin %s (%s): sign-ins password %d, sso %d, wallet [%s], seedphrase %d\n", plan.AdminUserId, plan.AuthType, plan.PasswordSignIns, plan.SsoSignIns, strings.Join(plan.WalletSignIns, ","), plan.SeedphraseSignIns)
		fmt.Fprintf(b, "active renewals: [%s]\n", strings.Join(plan.ActiveRenewalMarkets, ","))
		fmt.Fprintf(
			b,
			"purchase records left behind: renewals %d, subscription payments %d, payout payments %d, crypto intents %d, paid balances %d, founder rows %d\n",
			plan.Renewals, plan.SubscriptionPayments, plan.AccountPayments, plan.CryptoIntents, plan.PaidBalances, plan.FounderRows,
		)
		fmt.Fprintf(b, "clients %d (active %d), devices %d: removed by the deleted network's cleanup\n", plan.Clients, plan.ActiveClients, plan.Devices)
	}
	fmt.Fprintf(b, "state %s\n", plan.State)
	for _, refusal := range plan.Refusals {
		fmt.Fprintf(b, "  refused: %s\n", refusal)
	}
	if plan.Digest != "" {
		fmt.Fprintf(b, "digest %s\n", plan.Digest)
	}
	return b.String()
}

// The dry run: 0 when the removal would remove the network, 1 when it would
// refuse or the read failed.
func runNetworkRemoveDryRun(ctx context.Context, stdout io.Writer, stderr io.Writer, networkId server.Id, userId server.Id) int {
	var plan *networkRemovePlan
	var returnErr error
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan = readNetworkRemovePlanInTx(ctx, tx, networkId, userId, server.NowUtc())
		}, pgx.ReadOnly)
	}, func(err error) {
		returnErr = err
	})
	if returnErr != nil {
		fmt.Fprintf(stderr, "%s\n", returnErr)
		return 1
	}
	fmt.Fprint(stdout, networkRemovePlanText(plan))
	if plan.State != networkRemoveStateRemove {
		fmt.Fprintf(stderr, "%s\n", errNetworkRemoveRefused)
		return 1
	}
	fmt.Fprintf(stdout, "to remove exactly this: bringyourctl network remove --network_id=%s --user_id=%s --expect=%s\n", networkId, userId, plan.Digest)
	return 0
}

// Removes the network when, in the removal's transaction, its plan's digest
// is expect, and prints the audit line, also in the process log.
func runNetworkRemoveExpect(ctx context.Context, stdout io.Writer, stderr io.Writer, networkId server.Id, userId server.Id, expect string) int {
	clientSession := session.NewLocalClientSession(ctx, "", nil)
	defer clientSession.Cancel()
	var plan *networkRemovePlan
	removal, checkErr := controller.RemoveNetworkAndContactsChecked(clientSession, networkId, &userId, nil, func(tx server.PgTx) error {
		plan = readNetworkRemovePlanInTx(ctx, tx, networkId, userId, server.NowUtc())
		if plan.State != networkRemoveStateRemove {
			return errNetworkRemoveRefused
		}
		if plan.Digest != expect {
			return errNetworkRemoveDigestMismatch
		}
		return nil
	})
	if checkErr != nil {
		if plan != nil {
			fmt.Fprint(stdout, networkRemovePlanText(plan))
		}
		fmt.Fprintf(stderr, "%s\n", checkErr)
		return 1
	}
	text, removed := networkRemoveText(networkId, removal)
	fmt.Fprint(stdout, text)
	if !removed {
		return 1
	}
	line := fmt.Sprintf(
		"audit network_remove network_id=%s user_id=%s brevo_addresses=%d digest=%s",
		networkId, userId, len(removal.UserAuths), expect,
	)
	fmt.Fprintf(stdout, "%s\n", line)
	glog.Infof("[network-remove]%s\n", line)
	return 0
}

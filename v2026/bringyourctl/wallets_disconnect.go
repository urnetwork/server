// `bringyourctl wallets disconnect --network_id=<network_id>` is the operator's
// disconnect of a network's payout wallet: the writes of the owner's
// disconnect (model.DisconnectStWallets, the app's "disconnect wallet" with an
// emailed code), with no code. It removes the network's subnet claim wallet
// (st_wallet, the side copy) and appends a disconnect row (an empty address
// and the zero key) to st_provider_wallet_history for each provider whose
// newest account-history wallet names the network and is not the projection
// of the provider's own signed consent, so the release settlement reads the
// provider as unmapped from then on; it owes the payout wallet notice, as the
// owner's does. It is for a wallet no one may use, such as a key the wallet
// checks refuse (wallets remove-refused-key keeps the append-only history).
//
// Refused, writing nothing: an id that is not a live network, and a network
// with nothing to disconnect.
//
// Without --commit the command is a dry run in a read-only process. It prints
// the side copy, each provider wallet the commit disconnects and the digest a
// commit must name, which binds the network, the side copy's key and each
// provider and key. A commit reads again in its transaction, refuses unless
// the digest is the expected one, writes through the owner's path and prints
// the audit line, also in the process log.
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

	"github.com/urfoundation/sn/v2026/ss58"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	walletsDisconnectStateDisconnect = "disconnect"
	walletsDisconnectStateRefused    = "refused"
)

var errWalletsDisconnectRefused = errors.New("wallets disconnect: refused; nothing was written")

var errWalletsDisconnectDigestMismatch = errors.New("wallets disconnect: --expect is not the digest of the network's wallets now; nothing was written; run the dry run again")

type walletsDisconnectPlan struct {
	Time      time.Time
	NetworkId server.Id
	State     string
	Refusals  []string
	Plan      *model.StWalletDisconnectPlan
	Digest    string
	// a commit: what it disconnected
	Disconnected *model.StWalletDisconnected
}

func (self *walletsDisconnectPlan) refuse(format string, args ...any) {
	self.Refusals = append(self.Refusals, fmt.Sprintf(format, args...))
}

func walletsDisconnectCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	networkIdValue, _ := opts.String("--network_id")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	if !commit {
		server.RequirePgReadOnly()
	}
	return runWalletsDisconnect(context.Background(), stdout, stderr, networkIdValue, commit, expect)
}

// 0 for a dry run that can disconnect and for a commit that disconnected; 1
// for a refusal or a failure, which write nothing; 2 for an id that does not
// parse.
func runWalletsDisconnect(ctx context.Context, stdout io.Writer, stderr io.Writer, networkIdValue string, commit bool, expect string) int {
	networkId, err := server.ParseId(strings.TrimSpace(networkIdValue))
	if err != nil {
		fmt.Fprintf(stderr, "wallets disconnect: --network_id %q: %s\n", networkIdValue, err)
		return 2
	}
	var plan *walletsDisconnectPlan
	if commit {
		plan, err = commitWalletsDisconnect(ctx, networkId, strings.TrimSpace(expect))
	} else {
		plan, err = planWalletsDisconnect(ctx, networkId)
	}
	if plan != nil {
		fmt.Fprint(stdout, walletsDisconnectText(plan, commit))
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	if plan == nil || plan.State != walletsDisconnectStateDisconnect {
		fmt.Fprintf(stderr, "%s\n", errWalletsDisconnectRefused)
		return 1
	}
	if commit {
		if plan.Disconnected == nil {
			fmt.Fprintf(stderr, "wallets disconnect: the commit reported nothing disconnected\n")
			return 1
		}
		line := fmt.Sprintf(
			"audit wallets_disconnect network_id=%s network_wallet=%t provider_wallets=%d digest=%s",
			plan.NetworkId,
			plan.Disconnected.NetworkWallet,
			plan.Disconnected.ProviderWalletCount,
			plan.Digest,
		)
		fmt.Fprintf(stdout, "%s\n", line)
		glog.Infof("[wallets-disconnect]%s\n", line)
		return 0
	}
	fmt.Fprintf(
		stdout,
		"to disconnect exactly this: bringyourctl wallets disconnect --network_id=%s --commit --expect=%s\n",
		plan.NetworkId,
		plan.Digest,
	)
	return 0
}

func planWalletsDisconnect(ctx context.Context, networkId server.Id) (plan *walletsDisconnectPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan = readWalletsDisconnect(ctx, tx, networkId, server.NowUtc())
		}, pgx.ReadOnly)
	}, func(err error) {
		returnErr = err
	})
	return
}

func commitWalletsDisconnect(ctx context.Context, networkId server.Id, expect string) (plan *walletsDisconnectPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan = readWalletsDisconnect(ctx, tx, networkId, server.NowUtc())
			if plan.State != walletsDisconnectStateDisconnect {
				returnErr = errWalletsDisconnectRefused
				return
			}
			if plan.Digest != expect {
				returnErr = errWalletsDisconnectDigestMismatch
				return
			}
			plan.Disconnected = model.DisconnectStWalletsByOperatorInTx(ctx, tx, networkId)
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		if plan != nil {
			plan.Disconnected = nil
		}
		returnErr = err
	})
	return
}

func readWalletsDisconnect(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) *walletsDisconnectPlan {
	plan := &walletsDisconnectPlan{
		Time:      now,
		NetworkId: networkId,
		State:     walletsDisconnectStateRefused,
	}
	if refusal := model.LiveNetworkRefusal(ctx, tx, networkId); refusal != "" {
		plan.refuse("%s", refusal)
		return plan
	}
	plan.Plan = model.ReadStWalletDisconnectInTx(ctx, tx, networkId)
	if plan.Plan.NetworkColdkey == nil && len(plan.Plan.Providers) == 0 {
		plan.refuse("the network has no wallet to disconnect")
		return plan
	}
	plan.State = walletsDisconnectStateDisconnect
	plan.Digest = walletsDisconnectDigest(plan)
	return plan
}

// The sha256, in hex, of the network, the side copy's key and each provider
// and key.
func walletsDisconnectDigest(plan *walletsDisconnectPlan) string {
	lines := []string{
		"urnetwork wallets disconnect v1",
		"network " + plan.NetworkId.String(),
	}
	if plan.Plan.NetworkColdkey != nil {
		lines = append(lines, fmt.Sprintf("side copy %x", plan.Plan.NetworkColdkey[:]))
	} else {
		lines = append(lines, "side copy none")
	}
	for _, provider := range plan.Plan.Providers {
		lines = append(lines, fmt.Sprintf("provider %s %x", provider.ClientId, provider.Coldkey[:]))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

func walletsDisconnectSs58(key [32]byte) string {
	address, err := ss58.Encode(key, ss58.BittensorPrefix)
	if err != nil {
		return "?"
	}
	return address
}

func walletsDisconnectText(plan *walletsDisconnectPlan, commit bool) string {
	b := &strings.Builder{}
	mode := "dry run (read only)"
	if commit {
		mode = "commit"
	}
	fmt.Fprintf(b, "wallets disconnect: %s at %s\n", mode, plan.Time.UTC().Format(time.RFC3339))
	fmt.Fprintf(b, "network %s\n", plan.NetworkId)
	if plan.Plan != nil {
		if plan.Plan.NetworkColdkey != nil {
			fmt.Fprintf(b, "remove the side copy (st_wallet) %s (%x)\n", walletsDisconnectSs58(*plan.Plan.NetworkColdkey), plan.Plan.NetworkColdkey[:])
		} else {
			fmt.Fprintf(b, "side copy (st_wallet): none\n")
		}
		for _, provider := range plan.Plan.Providers {
			fmt.Fprintf(b, "disconnect provider %s from %s (%x): a disconnect row in st_provider_wallet_history\n", provider.ClientId, walletsDisconnectSs58(provider.Coldkey), provider.Coldkey[:])
		}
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

// `bringyourctl pro cycle-grant` grants each listed network the Pro cycle that
// is due now, through the hourly sweep's own grant for one network
// (model.GrantProCycleForNetwork), without waiting for the sweep. Owner
// decision 2026-12-07: paid yearly App Store subscribers whose renewal rows the
// cycle rule read as billing grace holds got no cycle when their calendar grant
// ended; once the rule is fixed they are granted at once.
//
// Without --commit the command is a dry run in a read-only process, so
// PostgreSQL refuses any write on its path. For each network it prints the paid
// periods and chain head as the grant reads them, the cycle due, the grant a
// commit writes (its bytes and window), and whether the network is Pro now.
// It ends with the digest a commit must name. The digest binds each network
// with its head, due cycle and grant. A cycle granted in between (by the sweep
// or an earlier commit), a renewal that moves the chain, or a cycle boundary
// that passes changes it, so a stale dry run or a repeated commit writes
// nothing.
//
// A commit plans again and refuses unless every network would be granted and
// the digest is the expected one. It then grants each network as the sweep
// does: in a ReadCommitted transaction of its own under the network's
// lifecycle lock, then the Pro cache refresh. The cycle is keyed by its start
// (pro_grant_cycle), so the sweep never grants it again. After each grant it
// reads the cycle back and checks what the services see: the network is Pro,
// SOCKS and WireGuard are allowed, and its concurrent-client allowance is the
// Pro tier's.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

var errProCycleGrantRefused = errors.New("pro cycle-grant: refused; nothing was written")

var errProCycleGrantDigestMismatch = errors.New("pro cycle-grant: --expect is not the digest of these networks' due cycles now; nothing was written; run the dry run again")

var errProCycleGrantIncomplete = errors.New("pro cycle-grant: not every network was granted and verified; see each network above")

func proCycleGrantCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	networkIdValue, _ := opts.String("--network_id")
	networkIdsFile, _ := opts.String("--network_ids_file")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	// The dry run writes nothing: its process is read only, so PostgreSQL
	// refuses any write on its path.
	if !commit {
		server.RequirePgReadOnly()
	}
	return runProCycleGrant(context.Background(), stdout, stderr, networkIdValue, networkIdsFile, commit, expect)
}

// One network of a run: its plan, and for a commit what was written and what
// the services see afterwards.
type proCycleGrantNetwork struct {
	Plan *model.ProCycleGrantPlan
	// why this network can't be granted; empty when it can
	Refusal string

	// a commit
	Granted bool
	// the cycle read back after the grant: recorded at the planned start
	Recorded          bool
	Pro               bool
	Socks             bool
	Wireguard         bool
	ConcurrentClients int
	Verified          bool
}

// The digested identity of one network's plan: everything but the time and
// the Pro reading.
type proCycleGrantDigestEntry struct {
	NetworkId         server.Id       `json:"network_id"`
	Head              time.Time       `json:"head"`
	Due               bool            `json:"due"`
	CycleStartTime    time.Time       `json:"cycle_start_time"`
	CycleEndTime      time.Time       `json:"cycle_end_time"`
	CarriesGrant      bool            `json:"carries_grant"`
	Recorded          bool            `json:"recorded"`
	ByteCount         model.ByteCount `json:"byte_count"`
	GrantEndTime      time.Time       `json:"grant_end_time"`
	SubsidyNetRevenue model.NanoCents `json:"subsidy_net_revenue"`
}

func proCycleGrantDigest(networks []*proCycleGrantNetwork) string {
	entries := []proCycleGrantDigestEntry{}
	for _, network := range networks {
		plan := network.Plan
		entries = append(entries, proCycleGrantDigestEntry{
			NetworkId:         plan.NetworkId,
			Head:              plan.Head.UTC(),
			Due:               plan.Due,
			CycleStartTime:    plan.Cycle.StartTime.UTC(),
			CycleEndTime:      plan.Cycle.EndTime.UTC(),
			CarriesGrant:      plan.CarriesGrant,
			Recorded:          plan.Recorded,
			ByteCount:         plan.ByteCount,
			GrantEndTime:      plan.GrantEndTime.UTC(),
			SubsidyNetRevenue: plan.SubsidyNetRevenue,
		})
	}
	encoded, err := json.Marshal(entries)
	server.Raise(err)
	hash := sha256.Sum256(append([]byte("pro cycle-grant\n"), encoded...))
	return hex.EncodeToString(hash[:])[:16]
}

// Why the plan can't be granted, or "". The id must name a live network, and
// a refusal of a user's id names the network it administers
// (model.LiveNetworkRefusal).
func proCycleGrantRefusal(ctx context.Context, plan *model.ProCycleGrantPlan) string {
	if refusal := model.GetLiveNetworkRefusal(ctx, plan.NetworkId); refusal != "" {
		return refusal
	}
	switch {
	case plan.ByteCount <= 0:
		return "no Pro data amount is configured (pro.yml)"
	case !plan.Due:
		return "no cycle is due: no paid period covers now, or the running cycle has not ended"
	case plan.Recorded:
		return "the due cycle is already recorded"
	case !plan.CarriesGrant:
		return "the due cycle is covered by the grant before it"
	}
	return ""
}

func planProCycleGrants(ctx context.Context, networkIds []server.Id) []*proCycleGrantNetwork {
	now := server.NowUtc()
	networks := []*proCycleGrantNetwork{}
	for _, networkId := range networkIds {
		plan := model.PlanProCycleGrant(ctx, networkId, now)
		networks = append(networks, &proCycleGrantNetwork{
			Plan:    plan,
			Refusal: proCycleGrantRefusal(ctx, plan),
		})
	}
	return networks
}

// Grants one planned network as the sweep does, then reads back the cycle and
// what the services see.
func commitProCycleGrant(ctx context.Context, network *proCycleGrantNetwork) {
	plan := network.Plan
	networkId := plan.NetworkId
	network.Granted = model.GrantProCycleForNetwork(ctx, networkId)
	// the planned cycle as written: its window, and a Pro grant of the plan's
	// bytes and window
	record := model.GetProGrantCycle(ctx, networkId, plan.Cycle.StartTime)
	network.Recorded = record != nil &&
		record.BalanceId != nil &&
		record.EndedTime == nil &&
		record.CycleEndTime.Equal(plan.Cycle.EndTime) &&
		record.Pro &&
		record.ByteCount == plan.ByteCount &&
		record.GrantStartTime.Equal(plan.Cycle.StartTime) &&
		record.GrantEndTime.Equal(plan.GrantEndTime)
	after := model.PlanProCycleGrant(ctx, networkId, server.NowUtc())
	// the cached reads the services make
	network.Pro = model.IsProNetwork(ctx, networkId)
	network.Socks = model.NetworkFeatureAllowed(ctx, networkId, model.FeatureSocksProxy)
	network.Wireguard = model.NetworkFeatureAllowed(ctx, networkId, model.FeatureWireguardProxy)
	network.ConcurrentClients = model.Pro().MaxConcurrentClients(network.Pro)
	network.Verified = network.Granted &&
		network.Recorded &&
		after.Pro &&
		network.Pro &&
		network.Socks &&
		network.Wireguard &&
		network.ConcurrentClients == model.Pro().MaxConcurrentClients(true)
}

// Prints the run and returns the exit code: 0 for a dry run that can grant
// every network and for a commit that granted and verified every network; 1
// for a refusal, a digest mismatch or a network not granted and verified; 2
// for an argument that does not parse. A dry run that can grant ends with the
// command that grants exactly what it printed.
func runProCycleGrant(
	ctx context.Context,
	stdout io.Writer,
	stderr io.Writer,
	networkIdValue string,
	networkIdsFile string,
	commit bool,
	expect string,
) int {
	var networkIds []server.Id
	switch {
	case networkIdValue != "" && networkIdsFile == "":
		networkId, err := server.ParseId(strings.TrimSpace(networkIdValue))
		if err != nil {
			fmt.Fprintf(stderr, "pro cycle-grant: --network_id %q: %s\n", networkIdValue, err)
			return 2
		}
		networkIds = []server.Id{networkId}
	case networkIdsFile != "" && networkIdValue == "":
		var err error
		networkIds, err = readNetworkIdsFile(networkIdsFile)
		if err != nil {
			fmt.Fprintf(stderr, "pro cycle-grant: --network_ids_file: %s\n", err)
			return 2
		}
	default:
		fmt.Fprintf(stderr, "pro cycle-grant: name the networks with --network_id or --network_ids_file\n")
		return 2
	}
	networkIds = sortedUniqueNetworkIds(networkIds)
	if len(networkIds) == 0 {
		fmt.Fprintf(stderr, "pro cycle-grant: no networks\n")
		return 2
	}

	networks := planProCycleGrants(ctx, networkIds)
	digest := proCycleGrantDigest(networks)
	refused := 0
	for _, network := range networks {
		if network.Refusal != "" {
			refused += 1
		}
	}

	if commit && refused == 0 && digest == expect {
		for _, network := range networks {
			commitProCycleGrant(ctx, network)
		}
	}

	fmt.Fprint(stdout, proCycleGrantText(networks, commit, digest, refused, expect))

	switch {
	case 0 < refused:
		fmt.Fprintf(stderr, "%s\n", errProCycleGrantRefused)
		return 1
	case commit && digest != expect:
		fmt.Fprintf(stderr, "%s\n", errProCycleGrantDigestMismatch)
		return 1
	case commit:
		for _, network := range networks {
			if !network.Verified {
				fmt.Fprintf(stderr, "%s\n", errProCycleGrantIncomplete)
				return 1
			}
		}
	}
	return 0
}

func proCycleGrantTimeText(t time.Time) string {
	if t.IsZero() {
		return "none"
	}
	return t.UTC().Format(time.RFC3339)
}

func proCycleGrantText(networks []*proCycleGrantNetwork, commit bool, digest string, refused int, expect string) string {
	var text strings.Builder
	mode := "dry run (read only)"
	if commit {
		mode = "commit"
	}
	fmt.Fprintf(&text, "pro cycle-grant %s: %d networks, %d refused\n", mode, len(networks), refused)
	for _, network := range networks {
		plan := network.Plan
		fmt.Fprintf(&text, "network %s at %s: pro now %t; chain head %s\n", plan.NetworkId, proCycleGrantTimeText(plan.Time), plan.Pro, proCycleGrantTimeText(plan.Head))
		for _, period := range plan.Periods {
			fmt.Fprintf(&text, "  paid period %s to %s, revenue %d nano cents\n", proCycleGrantTimeText(period.StartTime), proCycleGrantTimeText(period.EndTime), period.NetRevenue)
		}
		if plan.Due {
			fmt.Fprintf(&text, "  due cycle %s to %s; grant %s (%d bytes) from %s to %s, subsidy revenue %d nano cents; carries a grant %t, already recorded %t\n",
				proCycleGrantTimeText(plan.Cycle.StartTime),
				proCycleGrantTimeText(plan.Cycle.EndTime),
				model.ByteCountHumanReadable(plan.ByteCount),
				plan.ByteCount,
				proCycleGrantTimeText(plan.Cycle.StartTime),
				proCycleGrantTimeText(plan.GrantEndTime),
				plan.SubsidyNetRevenue,
				plan.CarriesGrant,
				plan.Recorded,
			)
		}
		if network.Refusal != "" {
			fmt.Fprintf(&text, "  REFUSED: %s\n", network.Refusal)
		}
		if commit && refused == 0 && digest == expect {
			fmt.Fprintf(&text, "  granted %t, cycle recorded %t; services see pro %t, socks %t, wireguard %t, concurrent clients %d; verified %t\n",
				network.Granted,
				network.Recorded,
				network.Pro,
				network.Socks,
				network.Wireguard,
				network.ConcurrentClients,
				network.Verified,
			)
		}
	}
	fmt.Fprintf(&text, "digest %s\n", digest)
	if !commit && refused == 0 {
		fmt.Fprintf(&text, "commit with: --commit --expect=%s\n", digest)
	}
	return text.String()
}

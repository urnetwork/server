// epoch_earnings_email is the one earnings email per finalized epoch. It
// replaces the USDC "you got paid" payout mail: points first, the network's
// share of the operator pool, its leaderboard rank, its Top 200 standing, and
// — only once a Bittensor wallet is attached — the SN25α that is now
// claimable. The claim itself happens between the app and the vault.
//
// A personal network's email goes to its admin's sign-in. A Team's admin is
// an owner of record that never signs in (D-TEAM-2), so a Team's email goes to
// its billing recipients, its Owners and Billing admins, one email per address
// (QD-1222), as its failed-payment and missing-wallet mail do (QD-1219). Each
// of them has a network of its own, so a Team's email names the Team, read
// with its recipients, and says the Team where a personal network's says your
// network (QD-1223, team_billing_mail_copy.go).
package controller

import (
	"context"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// 1 SN25α is 1e9 rao
const snRaoPerAlpha = 1_000_000_000

// Tunables of the epoch earnings email (QD-702), from
// defaultStEpochEarningsSettings.
type stEpochEarningsSettings struct {
	// The wait after each email: 80 ms, so one finalized epoch does not burst
	// past the SES send rate. Each address is one email, so each of a Team's
	// billing recipients waits its own interval. Non-positive sends without
	// waiting.
	SendInterval time.Duration
	// How long one epoch's emails may take to send: 2 hours. The emails not
	// sent by then are not sent, since the epoch's notification is claimed
	// once. Non-positive sets no bound.
	SendTimeout time.Duration
	// The most networks whose recipients one read finds: 1,000, so each read's
	// arrays stay small however many networks earned in the epoch.
	// Non-positive reads every network's at once.
	RecipientReadNetworkCount int
}

func defaultStEpochEarningsSettings() *stEpochEarningsSettings {
	return &stEpochEarningsSettings{
		SendInterval:              80 * time.Millisecond,
		SendTimeout:               2 * time.Hour,
		RecipientReadNetworkCount: 1000,
	}
}

// EpochEarningsTemplate renders `subscription_epoch_earnings`.
type EpochEarningsTemplate struct {
	Epoch    uint64
	Points   float64
	ShareBps int
	Rank     int
	Total    int
	// Top200Eligible: the board's newest snapshot ranks the network inside
	// the cutoff and the validator can measure it, as GET /sn/head says;
	// Top200Rank is its position there while inside the cutoff, measurable
	// or not. Top200Bound/Top200Uid: an active head binding.
	Top200Eligible bool
	Top200Bound    bool
	Top200Uid      uint64
	Top200Rank     int
	HasWallet      bool
	// UnclaimedRao is this epoch's claimable alpha for the network's
	// coldkey(s): a v2 epoch's ledger amount, or a v1 epoch's pool total ×
	// share, nil when the pool total could not be read.
	UnclaimedRao *big.Int
	EpochEnd     time.Time
	BaseTemplate
	// a Team's email names the Team (QD-1223)
	billingMailNetwork
}

func (self *EpochEarningsTemplate) Name() string {
	return "subscription_epoch_earnings"
}

func (self *EpochEarningsTemplate) Funcs(funcs texttemplate.FuncMap) {
	self.BaseTemplate.Funcs(funcs)
	funcs["PointsText"] = self.PointsText
	funcs["SharePercent"] = self.SharePercent
	funcs["RankText"] = self.RankText
	funcs["Top200Text"] = self.Top200Text
	funcs["AlphaText"] = self.AlphaText
	funcs["EpochEndText"] = self.EpochEndText
}

// PointsText prints points with up to two decimals and no trailing zeros.
func (self *EpochEarningsTemplate) PointsText() string {
	text := strconv.FormatFloat(self.Points, 'f', 2, 64)
	if strings.Contains(text, ".") {
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
	}
	return text
}

// The network's share of the current block (snEpochShareText): "<0.01%"
// for a share under one basis point that paid an amount, never 0.
func (self *EpochEarningsTemplate) SharePercent() string {
	return snEpochShareText(self.ShareBps, self.UnclaimedRao)
}

// RankText is "#R of T", or "unranked" for a network without ranked payouts.
func (self *EpochEarningsTemplate) RankText() string {
	if self.Rank <= 0 || self.Total <= 0 {
		return "unranked"
	}
	return fmt.Sprintf("#%d of %d", self.Rank, self.Total)
}

// Top200Text is the badge line: the bound status when a head binding is
// active, "you qualify" when the network is eligible (Top200Eligible), "the
// Team qualifies" in a Team's email, whose reader is one of its billing
// members, else "" (the templates omit the section).
func (self *EpochEarningsTemplate) Top200Text() string {
	if self.Top200Bound {
		if 0 < self.Top200Rank {
			return fmt.Sprintf("Top 200 · UID %d · rank #%d", self.Top200Uid, self.Top200Rank)
		}
		return fmt.Sprintf("Top 200 · UID %d", self.Top200Uid)
	}
	if self.Top200Eligible {
		if self.Team() {
			return "Top 200 · the Team qualifies"
		}
		return "Top 200 · you qualify"
	}
	return ""
}

// HasUnclaimed: a wallet is attached and the network holds a leaf, or a v2
// amount, this epoch.
func (self *EpochEarningsTemplate) HasUnclaimed() bool {
	return self.HasWallet && (0 < self.ShareBps || (self.UnclaimedRao != nil && 0 < self.UnclaimedRao.Sign()))
}

// The claimable amount as "3.2410 SN25α" (snAlphaText), or "" when the pool
// total was not readable.
func (self *EpochEarningsTemplate) AlphaText() string {
	if self.UnclaimedRao == nil || self.UnclaimedRao.Sign() <= 0 {
		return ""
	}
	return snAlphaText(self.UnclaimedRao)
}

// A network's share of an epoch's pool, as the sdk's FormatEpochShare shows
// it in the apps:
//   - "0.71%" from its basis points;
//   - "<0.01%" for a share under one basis point that paid an amount. A
//     settlement v2 share is rounded down to whole basis points
//     (stLedgerV2ShareBps), so a network with under 0.01% of the epoch has
//     share 0 beside its amount, and it was paid;
//   - "0%" for no share, so a true zero reads apart from a tiny one.
func snEpochShareText(shareBps int, amountRao *big.Int) string {
	switch {
	case 0 < shareBps:
		return fmt.Sprintf("%.2f%%", float64(shareBps)/100)
	case amountRao != nil && 0 < amountRao.Sign():
		return "<0.01%"
	default:
		return "0%"
	}
}

// Rao as SN25α with four decimals, "3.2410 SN25α", as the sdk's FormatAlpha
// shows it in the apps. An amount under 0.0001 α that is not zero shows its
// exact digits instead, "0.00004 SN25α", so a nonzero amount never reads as
// zero.
func snAlphaText(rao *big.Int) string {
	alpha := new(big.Rat).SetFrac(rao, big.NewInt(snRaoPerAlpha))
	// 1e-4 alpha, the step of four decimals
	step := big.NewInt(snRaoPerAlpha / 10_000)
	if rao.Sign() != 0 && new(big.Int).Abs(rao).Cmp(step) < 0 {
		return strings.TrimRight(alpha.FloatString(9), "0") + " SN25α"
	}
	return alpha.FloatString(4) + " SN25α"
}

func (self *EpochEarningsTemplate) EpochEndText() string {
	return self.EpochEnd.UTC().Format("Jan 2, 2006")
}

// stMarkEpochFinalized advances the mirror row to finalized and, on the
// actual transition, queues the epoch earnings email once.
func stMarkEpochFinalized(ctx context.Context, deploymentKey model.StDeploymentKey, epoch uint64) {
	prior := model.GetStEpoch(ctx, deploymentKey, epoch)
	model.SetStEpochStatus(ctx, deploymentKey, epoch, model.StEpochStatusFinalized)
	if prior != nil && prior.Status == model.StEpochStatusFinalized {
		return
	}
	// a v2 epoch notifies when its finalized root's amounts are recorded
	if v1, err := StV1EpochAllowed(ctx, epoch); err == nil && !v1 {
		return
	}
	// a new finalized epoch changes blocks-with-points and streaks
	TriggerRebuildPointsLeaderboard(ctx)
	StNotifyEpochEarnings(ctx, deploymentKey, epoch)
}

// StNotifyEpochEarnings sends the epoch earnings email to every network that
// earned points inside the epoch window or holds a payout leaf in the epoch.
// It runs once per epoch (ClaimStEpochNotification) in the background.
func StNotifyEpochEarnings(ctx context.Context, deploymentKey model.StDeploymentKey, epoch uint64) {
	if !model.ClaimStEpochNotification(ctx, deploymentKey, epoch) {
		return
	}
	settings := defaultStEpochEarningsSettings()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				glog.Errorf("[st]epoch %d earnings email failed: %v\n", epoch, r)
			}
		}()
		var sendCtx context.Context
		var cancel context.CancelFunc
		if 0 < settings.SendTimeout {
			sendCtx, cancel = context.WithTimeout(context.Background(), settings.SendTimeout)
		} else {
			sendCtx, cancel = context.WithCancel(context.Background())
		}
		defer cancel()
		sent, skipped := stSendEpochEarnings(sendCtx, deploymentKey, epoch, GetAWSMessageSender(), settings)
		glog.Infof("[st]epoch %d earnings email: sent %d, skipped %d\n", epoch, sent, skipped)
	}()
}

// stSendEpochEarnings sends the epoch's earnings email to each recipient
// network, in network id order, at the addresses stEpochEarningsRecipients
// reads for it: one email per address, each followed by the settings'
// SendInterval. A Team's email names the Team as that read finds it
// (QD-1223). sent counts the emails sent; skipped counts each network with no
// address and each email whose send failed. A failed send's line names the
// network and the failure's kind alone: the send's error can carry the
// address, a Team's billing recipients' among them (I-13).
func stSendEpochEarnings(
	ctx context.Context,
	deploymentKey model.StDeploymentKey,
	epoch uint64,
	sender MessageSender,
	settings *stEpochEarningsSettings,
) (sent int, skipped int) {
	row := model.GetStEpoch(ctx, deploymentKey, epoch)
	if row == nil {
		return 0, 0
	}
	templates := stEpochEarningsTemplates(ctx, deploymentKey, epoch, row)
	networkIds := slices.SortedFunc(maps.Keys(templates), func(a server.Id, b server.Id) int {
		return a.Cmp(b)
	})
	readNetworkCount := settings.RecipientReadNetworkCount
	if readNetworkCount <= 0 {
		readNetworkCount = max(len(networkIds), 1)
	}
	for readNetworkIds := range slices.Chunk(networkIds, readNetworkCount) {
		networkIdUserAuths, teamNetworkIdNames := stEpochEarningsRecipients(ctx, readNetworkIds)
		for _, networkId := range readNetworkIds {
			userAuths := networkIdUserAuths[networkId]
			if len(userAuths) == 0 {
				skipped += 1
				continue
			}
			template := templates[networkId]
			if teamName, team := teamNetworkIdNames[networkId]; team {
				template.nameBillingMailNetwork(teamName, true)
			}
			for i, userAuth := range userAuths {
				// the network names the email's one-click unsubscribe link, and a
				// recipient who used it gets nothing (account_email_stream.go)
				if err := sender.SendAccountMessageTemplate(userAuth, template, AccountEmailNetwork(networkId)); err != nil {
					glog.Warningf(
						"[st]epoch %d earnings email %d of %d to network %s: send %s\n",
						epoch,
						i+1,
						len(userAuths),
						networkId,
						accountMessageSendFailureKind(err),
					)
					skipped += 1
				} else {
					sent += 1
				}
				if 0 < settings.SendInterval {
					select {
					case <-ctx.Done():
						return sent, skipped
					case <-time.After(settings.SendInterval):
					}
				} else if ctx.Err() != nil {
					return sent, skipped
				}
			}
		}
	}
	return sent, skipped
}

// The addresses the earnings email of each of the networks goes to, and the
// name of each Team among them, read in one transaction. A Team's addresses
// are its billing recipients (model.GetTeamBillingRecipientsInTx, QD-1222):
// its Owners and Billing admins at their sign-in email addresses, Owners first
// and within the bound on the people a Team's mail reaches (QD-1218), and none
// for a Team none of whose such members has one. An Admin holds no billing or
// payouts (§7.5) and is not told. A personal network's is its admin's sign-in,
// email or phone, as it always was (model.GetUserAuthsInTx). A network with
// none has no entry. A Team with addresses has its name, which its email shows
// (QD-1223); a personal network has none.
func stEpochEarningsRecipients(ctx context.Context, networkIds []server.Id) (
	networkIdUserAuths map[server.Id][]string,
	teamNetworkIdNames map[server.Id]string,
) {
	server.Tx(ctx, func(tx server.PgTx) {
		networkIdUserAuths = map[server.Id][]string{}
		teamNetworkIdNames = map[server.Id]string{}
		teamNetworkIdRecipients := model.GetTeamBillingRecipientsInTx(ctx, tx, networkIds)
		personalNetworkIds := []server.Id{}
		teamNetworkIds := []server.Id{}
		for _, networkId := range networkIds {
			if recipients, team := teamNetworkIdRecipients[networkId]; team {
				if 0 < len(recipients) {
					networkIdUserAuths[networkId] = recipients
					teamNetworkIds = append(teamNetworkIds, networkId)
				}
			} else {
				personalNetworkIds = append(personalNetworkIds, networkId)
			}
		}
		for networkId, userAuth := range model.GetUserAuthsInTx(ctx, tx, personalNetworkIds) {
			if userAuth != "" {
				networkIdUserAuths[networkId] = []string{userAuth}
			}
		}
		networkIdNames := billingMailNetworkNamesInTx(ctx, tx, teamNetworkIds)
		for _, networkId := range teamNetworkIds {
			// a Team gone since its recipients were read is still a Team's
			// email, with no name to show
			teamNetworkIdNames[networkId] = networkIdNames[networkId]
		}
	})
	return
}

// stEpochPoolTotal reads the finalized pool total for (epoch, noId), or nil
// when the chain is not reachable.
func stEpochPoolTotal(ctx context.Context, epoch uint64, noId uint64) *big.Int {
	_, client, err := stRequire()
	if err != nil {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, snChainCallTimeout)
	defer cancel()
	pool, err := client.PoolState(callCtx, epoch, noId)
	if err != nil || pool == nil || pool.PoolTotalRao == nil || pool.PoolTotalRao.Sign() <= 0 {
		return nil
	}
	return pool.PoolTotalRao
}

// snTopHeadNetworkRows are the rows the board's newest snapshot ranks inside
// the cutoff, by network, in one read; empty before the first snapshot.
func snTopHeadNetworkRows(ctx context.Context) map[server.Id]*model.SnTopNetworkRow {
	headNetworkRows := map[server.Id]*model.SnTopNetworkRow{}
	snapshot := snTopLatestSnapshot(ctx)
	if snapshot == nil {
		return headNetworkRows
	}
	for _, row := range model.GetSnTopPage(ctx, snapshot.SnapshotId, 0, SnHeadCutoff, model.SnTopFilterAll) {
		headNetworkRows[row.NetworkId] = row
	}
	return headNetworkRows
}

// stEpochEarningsTemplates assembles the per-network templates: points from
// the epoch window, share and alpha from stEpochNetworkEarnings, rank from the
// leaderboard ranking, Top 200 from the board's newest snapshot by the rule
// GET /sn/head uses (snHeadStandingFromSnTopRow: only a measurable network
// qualifies) and the fleet binding census. A failed board read leaves the Top
// 200 line out rather than the email.
func stEpochEarningsTemplates(ctx context.Context, deploymentKey model.StDeploymentKey, epoch uint64, row *model.StEpoch) map[server.Id]*EpochEarningsTemplate {
	start, end := snEpochWindow(ctx, row)
	points := model.GetNetworkNanoPointsInWindow(ctx, start, end)
	noId := uint64(0)
	if cfg := stConfig(); cfg != nil {
		noId = cfg.NoId
	}
	shares, unclaimed := stEpochNetworkEarnings(ctx, deploymentKey, epoch, noId)
	rankings, err := model.GetNetworkLeaderboardRankings(ctx)
	if err != nil {
		rankings = map[server.Id]model.NetworkRanking{}
	}
	headNetworkRows, _ := snTopSafe(func() (map[server.Id]*model.SnTopNetworkRow, bool) {
		return snTopHeadNetworkRows(ctx), true
	})

	recipients := map[server.Id]bool{}
	for networkId := range points {
		recipients[networkId] = true
	}
	for networkId, share := range shares {
		if 0 < share || unclaimed[networkId] != nil {
			recipients[networkId] = true
		}
	}
	currentEpoch := snCurrentEpoch(ctx)
	templates := map[server.Id]*EpochEarningsTemplate{}
	for networkId := range recipients {
		template := &EpochEarningsTemplate{
			Epoch:        epoch,
			Points:       float64(points[networkId]) / snNanoPointsPerPoint,
			ShareBps:     shares[networkId],
			Rank:         rankings[networkId].LeaderboardRank,
			Total:        len(rankings),
			HasWallet:    snNetworkHasWallet(ctx, networkId),
			UnclaimedRao: unclaimed[networkId],
			EpochEnd:     end,
		}
		if headNetworkRow := headNetworkRows[networkId]; headNetworkRow != nil {
			standing := &SnHeadResult{}
			snHeadStandingFromSnTopRow(headNetworkRow, standing)
			if standing.InHead {
				template.Top200Rank = standing.RankEstimate
			}
			template.Top200Eligible = standing.Eligible
		}
		if bound := snHeadBoundState(ctx, networkId, currentEpoch); bound.bound {
			template.Top200Bound = true
			template.Top200Uid = bound.uid
		} else if bound.claimed() {
			// claimed from a later epoch: nothing to claim, and none held yet
			template.Top200Eligible = false
		}
		templates[networkId] = template
	}
	return templates
}

package controller

import (
	"time"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// ----- Embed grant: each Embed allowance's month, swept hourly -----
//
// The sweep grants every Embed network with a monthly data allowance the
// month that is due (model/network_embed_grant_model.go, EMBED1.md §6). It
// runs hourly and at the start of each UTC month, so a month's grant starts
// with the month; the previous month's grant overlaps it by
// model.EmbedGrantGrace.

type RefreshEmbedTransferBalancesArgs struct {
}

type RefreshEmbedTransferBalancesResult struct {
	GrantedCount int `json:"granted_count"`
}

func ScheduleRefreshEmbedTransferBalances(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		RefreshEmbedTransferBalances,
		&RefreshEmbedTransferBalancesArgs{},
		clientSession,
		task.RunOnce("refresh_embed_transfer_balances"),
		task.RunAt(model.NextNetworkEmbedGrantSweepTime(server.NowUtc())),
		task.MaxTime(1*time.Hour),
	)
}

// RefreshEmbedTransferBalances grants each Embed allowance's due month
// (model.GrantDueNetworkEmbedMonths). A month is granted once, so a run
// replayed or run twice grants nothing more.
func RefreshEmbedTransferBalances(
	refreshEmbedTransferBalances *RefreshEmbedTransferBalancesArgs,
	clientSession *session.ClientSession,
) (*RefreshEmbedTransferBalancesResult, error) {
	monthGrants := model.GrantDueNetworkEmbedMonths(clientSession.Ctx)
	if 0 < len(monthGrants) {
		glog.Infof("[embed]monthly grants: %d granted\n", len(monthGrants))
	}
	return &RefreshEmbedTransferBalancesResult{
		GrantedCount: len(monthGrants),
	}, nil
}

func RefreshEmbedTransferBalancesPost(
	refreshEmbedTransferBalances *RefreshEmbedTransferBalancesArgs,
	refreshEmbedTransferBalancesResult *RefreshEmbedTransferBalancesResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleRefreshEmbedTransferBalances(clientSession, tx)
	return nil
}

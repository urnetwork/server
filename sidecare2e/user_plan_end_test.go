//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The time after a plan's end as the cases hold it (owner decision 1504): from when neither a plan nor credit pays, our
// copy of a network's files stays 90 days, or 30 where the person ended the plan, and takes nothing new. The owner is told
// the day at once and again 30, 14, 7 and 1 days before it. On the day the files go and nothing else does: the network's
// log, its settings and its devices stay.

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarrestore"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/server/taskworker/work"
)

// The time after the plan of a network that nothing pays for.
type userPlanEnd struct {
	// the owner ended the plan, which leaves 30 days in place of 90
	chosen bool
	// when the worker first found that nothing pays, and the midnight on which the files go
	unpaid time.Time
	day    time.Time
	// the files went
	deleted bool
}

// The time that began at unpaid.
func newUserPlanEnd(chosen bool, unpaid time.Time) *userPlanEnd {
	days := 90
	if chosen {
		days = 30
	}
	end := unpaid.UTC().AddDate(0, 0, days)
	day := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
	if day.Before(end) {
		day = day.AddDate(0, 0, 1)
	}
	return &userPlanEnd{chosen: chosen, unpaid: unpaid, day: day}
}

// The days before the day on which the owner is told it. The first mail goes out as soon as it is known why the plan ended.
func (self *userPlanEnd) leads() []int {
	if self.chosen {
		return []int{30, 14, 7, 1}
	}
	return []int{90, 30, 14, 7, 1}
}

// When the notice at index goes out: a day ahead of the days it gives, so that they are whole once it is read.
func (self *userPlanEnd) due(index int) time.Time {
	if index == 0 {
		return self.unpaid
	}
	return self.day.AddDate(0, 0, -self.leads()[index]-1)
}

// When the first notice after at goes out, zero for none.
func (self *userPlanEnd) nextNotice(at time.Time) time.Time {
	if self == nil || self.deleted {
		return time.Time{}
	}
	for index := range self.leads() {
		if due := self.due(index); at.Before(due) {
			return due
		}
	}
	return time.Time{}
}

// Whether both tell the same time.
func (self *userPlanEnd) same(other *userPlanEnd) bool {
	return self.chosen == other.chosen && self.unpaid.Equal(other.unpaid) && self.day.Equal(other.day)
}

// Whether standing, as the worker counts the days of a network whose plan ended at fell, is this time with its day to come
// and nothing that holds the deletion back.
func (self *userPlanEnd) stands(standing *model.NetworkPlanEndStanding, fell time.Time) bool {
	return standing != nil && standing.Standing == model.NetworkPlanEndStandingKept && standing.Chosen == self.chosen && standing.HeldReason == "" &&
		standing.EndTime.Sub(fell).Abs() <= time.Millisecond && standing.UnpaidTime.Equal(self.unpaid) && standing.DeleteTime.Equal(self.day)
}

// Whether shown, what a device has of the time after a plan that ended at fell, is this one. A network that is paid for
// shows none.
func (self *userPlanEnd) shows(shown *sidecar.QuotaPlanEnd, fell time.Time) bool {
	switch {
	case self == nil:
		return shown == nil
	case shown == nil || shown.Chosen != self.chosen || time.Millisecond < shown.EndTime.Sub(fell).Abs():
		return false
	case self.deleted:
		return shown.State == sidecar.QuotaPlanEndStateDeleted && shown.DeleteTime == nil && shown.ByteCount == 0
	}
	return shown.State == sidecar.QuotaPlanEndStateKept && shown.DeleteTime != nil && shown.DeleteTime.Equal(self.day) && 0 < shown.ByteCount
}

// The network as the worker counts its days at now, nil where no days count.
func userPlanEndStanding(ctx context.Context, t testing.TB, now time.Time, networkId server.Id) *model.NetworkPlanEndStanding {
	t.Helper()
	const most = 100
	standings, err := model.ListNetworkPlanEndStandings(ctx, now, nil, most, nil)
	if err != nil || most <= len(standings) {
		t.Fatalf("read where %d networks stand after their plans: %v", len(standings), err)
	}
	for _, standing := range standings {
		if standing.NetworkId == networkId {
			return standing
		}
	}
	return nil
}

// Has the worker's passes count what a network has with us beside its settings, and read whether its storage left us, over
// host's stores, as a taskworker's start does.
func serveUserStorageReads(t testing.TB, host *sidecar.ServiceHost, sequencer *model.ConfigLogSequencer) {
	content := &sidecarrestore.NetworkContentDeps{Host: host, Evs: evsservice.DefaultEvsSettings(), Sequencer: sequencer}
	model.SetNetworkPlanEndContent(func(ctx context.Context, networkId server.Id) (int64, error) {
		return sidecarrestore.NetworkContentBytes(ctx, content, networkId)
	})
	t.Cleanup(func() {
		model.SetNetworkPlanEndContent(func(context.Context, server.Id) (int64, error) { return 0, model.ErrNetworkPlanEndContentUnavailable })
	})
	t.Cleanup(model.Testing_SetNetworkStorageHome(func(ctx context.Context, networkId server.Id) (time.Time, bool, error) {
		return sidecarrestore.NetworkStorageHome(ctx, host.Blobs, sequencer, networkId)
	}))
}

// One notice of the day, as its mail states it.
type userPlanEndNotice struct {
	networkId server.Id
	// the Team's name, empty for a person's own network
	team     string
	fell     time.Time
	unpaid   time.Time
	day      time.Time
	leadDays int
	// it is the first, which says that the plan ended
	first bool
}

// The notice at index of the time, for a network whose plan ended at fell.
func (self *userPlanEnd) notice(networkId server.Id, team string, fell time.Time, index int) *userPlanEndNotice {
	return &userPlanEndNotice{networkId: networkId, team: team, fell: fell, unpaid: self.unpaid, day: self.day, leadDays: self.leads()[index], first: index == 0}
}

// A notice as it was sent.
type userPlanEndMail struct {
	recipient string
	sent      *controller.StoragePlanEndTemplate
	subject   string
	body      string
}

// The mail of a notice, nil for any other account mail.
func readUserPlanEndMail(recipient string, template controller.Template) (*userPlanEndMail, error) {
	notice, ok := template.(*controller.StoragePlanEndTemplate)
	if !ok {
		return nil, nil
	}
	subject, _, body, err := controller.RenderEmailTemplate(notice)
	if err != nil {
		return nil, err
	}
	return &userPlanEndMail{recipient: recipient, sent: notice, subject: strings.TrimSpace(subject), body: strings.Join(strings.Fields(body), " ")}, nil
}

// How a notice says byteCount, to the tenth and never as less than 1 MiB.
func userPlanEndSize(byteCount int64) string {
	count, unit := float64(byteCount)/(1024*1024), " MiB"
	if 1024 <= count {
		count, unit = count/1024, " GiB"
	}
	return strings.TrimSuffix(strconv.FormatFloat(max(count, 1), 'f', 1, 64), ".0") + unit
}

// Holds the mail to the notice: the round it is of, the days it gives, when the plan ended, that our servers have byteCount,
// the day it goes and the ways to keep it. It never says that a payment failed, whatever ended the plan.
func (self *userPlanEndNotice) check(t testing.TB, mail *userPlanEndMail, byteCount int64) {
	t.Helper()
	if mail == nil || mail.sent.NetworkId != self.networkId || !mail.sent.UnpaidTime.Equal(self.unpaid) || mail.sent.LeadDays != self.leadDays ||
		!strings.EqualFold(mail.sent.UserAuth, mail.recipient) {
		t.Fatalf("a mail about a plan's end is %+v, want the notice %+v", mail, self)
	}
	date := self.day.Format("Jan 2, 2006")
	subject := "Your files are deleted on " + date
	if self.first {
		subject = "Your plan ended. Your files stay until " + date
	}
	if mail.subject != subject {
		t.Fatalf("the notice %d days ahead is headed %q, want %q", self.leadDays, mail.subject, subject)
	}
	ended := "Your plan ended on " + self.fell.UTC().Format("Jan 2, 2006") + ", and no credit pays for what you store with us."
	if self.team != "" {
		ended = "The plan of your Team " + self.team + " ended on " + self.fell.UTC().Format("Jan 2, 2006") + ", and no credit pays for what it stores with us."
	}
	for _, part := range []string{
		ended,
		"Our servers still have " + userPlanEndSize(byteCount) + " of yours: your files and mail, your agents’ sessions and notes, and your saved passwords and keys. You can open all of it and take it out, " +
			"but nothing new is saved there. On " + date + " at 00:00 UTC we delete it. After that, nobody can bring it back.",
		"Pay again. With a plan or credit, everything stays as it is.",
		"Bring your storage home. In any URnetwork app, open Account, then Storage, and choose one of your own devices.",
		"Take everything out. In any URnetwork app, open Account, then Storage, and save a copy that ordinary programs open.",
		"Your account, your devices and your settings stay as they are, and so do the settings of your mail and your agents.",
	} {
		if !strings.Contains(mail.body, part) {
			t.Fatalf("the notice %d days ahead does not say %q:\n%s", self.leadDays, part, mail.body)
		}
	}
	if text := strings.ToLower(mail.body); strings.Contains(text, "card") || strings.Contains(text, "payment") {
		t.Fatalf("the notice %d days ahead says why the plan ended:\n%s", self.leadDays, mail.body)
	}
}

// Runs the worker's hourly look at every network's plan and storage as of now.
func passUserPlanEnds(ctx context.Context, t testing.TB, now time.Time) {
	t.Helper()
	for args := (&work.DowngradeGracePassArgs{}); ; {
		result, err := work.DowngradeGracePassAt(ctx, now, args)
		if err != nil {
			t.Fatalf("the worker's look at the plans: %v", err)
		}
		if result.LastNetworkId == nil {
			return
		}
		args = &work.DowngradeGracePassArgs{AfterNetworkId: result.LastNetworkId}
	}
}

// The device reads from api what stands after the plan that ended at fell, and that the storage can be brought home; no such
// time where a plan runs.
func (self *userPlanEnd) requireLimits(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device, fell time.Time) {
	t.Helper()
	status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/sidecar/limits", device.Bearer(), nil)
	limits := &sidecar.QuotaLimits{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, limits) != nil || !self.shows(limits.PlanEnd, fell) || self != nil && !limits.StorageHomeOpen {
		t.Fatalf("a device reads HTTP %d, %s, %v after the plan, want %+v since %s", status, body, err, self, fell)
	}
}

// When the last of the network's Pro ends.
func userProEnd(ctx context.Context, networkId server.Id) (end time.Time) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT max(end_time) FROM transfer_balance WHERE network_id = $1 AND pro`, networkId).Scan(&end))
	})
	return end.UTC()
}

// Has Stripe say, on a loopback of the case's own and with no key of anybody's, that a compute plan's payment failed.
func answerUserPlanEndStripe(t testing.TB) {
	t.Helper()
	t.Cleanup(controller.Testing_UseStripeDeletionFixture(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reference, ok := strings.CutPrefix(r.URL.Path, "/v1/subscriptions/")
		if !ok || r.Method != http.MethodGet || reference == "" {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"id": reference, "status": "canceled", "cancellation_details": map[string]string{"reason": "payment_failed"},
		})
	})))
}

// Sends the account mail that waits, all of it.
func deliverUserAccountMail(ctx context.Context, t testing.TB) {
	t.Helper()
	mailSession := session.Testing_CreateClientSession(ctx, nil)
	defer mailSession.Cancel()
	if delivered, err := controller.DeliverAccountMessages(&controller.DeliverAccountMessagesArgs{}, mailSession); err != nil || delivered.RetryCount+delivered.AbandonCount != 0 || delivered.More {
		t.Fatalf("deliver the account mail: %+v, %v", delivered, err)
	}
}

// HOME-8's shared clock: a network whose card failed keeps its files with our servers. A day after the plan's end no store
// has said why it ended, and the deployed hourly pass has its owner told the day the files go, and told again 30, 14, 7 and
// 1 days before, each on its day and once, over 90 days of the world's clock. A worker that only warns deletes nothing after
// that.
func TestE2eCaseClockTellsThePlansEndOnItsDays(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		graceSettings := model.DefaultNetworkDowngradeGraceSettings()
		graceSettings.SnapshotTtl = 0
		t.Cleanup(model.Testing_SetNetworkDowngradeGraceSettings(graceSettings))
		t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  downgrade_grace: {mode: warn}\n"))
		t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true}))
		const byteCount = 4096
		model.SetNetworkPlanEndContent(func(context.Context, server.Id) (int64, error) { return byteCount, nil })
		t.Cleanup(func() {
			model.SetNetworkPlanEndContent(func(context.Context, server.Id) (int64, error) { return 0, model.ErrNetworkPlanEndContentUnavailable })
		})
		mailbox, sender := &pay3BillingMailbox{}, controller.GetAWSMessageSender()
		controller.SetMessageSender(mailbox)
		t.Cleanup(func() { controller.SetMessageSender(sender) })

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("planend%s", networkId), server.NewId())
		fell := server.NowUtc().Add(-time.Hour)
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId: networkId, StartTime: fell.AddDate(0, -1, 0), EndTime: fell,
			StartBalanceByteCount: 1024 * 1024, BalanceByteCount: 1024 * 1024, NetRevenue: 100_000_000, Pro: true,
		})
		chain := sha256.Sum256(networkId.Bytes())
		advanced, err := model.AdvanceNetworkAclHead(ctx, networkId, 1, chain[:], false)
		if err = errors.Join(err, model.Testing_HoldNetworkLog(ctx, networkId), model.SetNetworkStoredByteCount(ctx, networkId, byteCount)); err != nil || !advanced {
			t.Fatalf("keep the network's log and files: %t, %v", advanced, err)
		}

		clock, sent := newCaseWorldClock(t, nil), []time.Time{}
		clock.runGraceWorker()
		interval := work.DefaultDowngradeGracePassWorkSettings().PassInterval
		if err := clock.Every("account mail", interval, func(ctx context.Context, now time.Time) error {
			deliverUserAccountMail(ctx, t)
			for range mailbox.messages[len(sent):] {
				sent = append(sent, now)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		began := clock.Now()
		clock.advanceTo(fell.Add(23 * time.Hour))
		if standing := userPlanEndStanding(ctx, t, clock.Now(), networkId); standing == nil || standing.Standing != model.NetworkPlanEndStandingNew || len(sent) != 0 {
			t.Fatalf("while a store may still say why the plan ended the network stands as %+v, told at %v", standing, sent)
		}
		clock.advanceTo(fell.Add(26 * time.Hour))
		standing := userPlanEndStanding(ctx, t, clock.Now(), networkId)
		if standing == nil || standing.UnpaidTime.Before(began.Truncate(time.Millisecond)) || interval+time.Second < standing.UnpaidTime.Sub(began) {
			t.Fatalf("a day after the plan's end the network stands as %+v, first looked at within an hour of %s", standing, began)
		}
		planEnd := newUserPlanEnd(false, standing.UnpaidTime)
		clock.advanceTo(planEnd.day.Add(-30 * time.Minute))
		if standing = userPlanEndStanding(ctx, t, clock.Now(), networkId); !planEnd.stands(standing, fell) || standing.ContentByteCount != byteCount {
			t.Fatalf("before its day the network stands as %+v, want %+v", standing, planEnd)
		}
		if len(sent) != len(planEnd.leads()) {
			t.Fatalf("the notices went out at %v, want %d", sent, len(planEnd.leads()))
		}
		for index, lead := range planEnd.leads() {
			due := planEnd.due(index)
			if explained := fell.Add(24 * time.Hour); index == 0 && due.Before(explained) {
				due = explained
			}
			if late := sent[index].Sub(due); late < 0 || interval+time.Second < late {
				t.Errorf("the notice %d days ahead went out %s after its time, want within the pass's hour", lead, late)
			}
			planEnd.notice(networkId, "", fell, index).check(t, mailbox.messages[index].planEnd, byteCount)
		}
		clock.advanceTo(planEnd.day.Add(26 * time.Hour))
		if standing = userPlanEndStanding(ctx, t, clock.Now(), networkId); standing == nil || standing.StartTime != nil || !standing.DeleteTime.Equal(planEnd.day) || len(sent) != len(planEnd.leads()) {
			t.Fatalf("a worker that only warns left the network as %+v a day after its day, told at %v", standing, sent)
		}
		if passes := clock.PassCount("downgrade grace pass"); passes < 90*24 || 93*24 < passes {
			t.Errorf("the hourly pass ran %d times over 91 days", passes)
		}
	})
}

//go:build sidecar_pending

package model

// The day a network's files go after its plan's end, and its mails (network_plan_end_notice.go; owner decision 1504),
// under -tags sidecar_pending through .stack/server-test.sh. The clock is the runs' own, so a mail that "was sent" is a
// row of the outbox marked so.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/onboarding"
)

// One network whose Pro ended an hour before start, and what the pass is told of it.
type testingPlanEndMails struct {
	t         testing.TB
	ctx       context.Context
	networkId server.Id
	start     time.Time
	now       time.Time
	// what the market answers, "" for nothing, and what the network has with us beside its settings
	reason     string
	content    int64
	contentErr error
	mode       server.SidecarDowngradeGraceMode
	// each mail as it was written
	notices []*NetworkPlanEndNotice
}

func newTestingPlanEndMails(t testing.TB, reason string) *testingPlanEndMails {
	t.Helper()
	ctx := t.Context()
	t.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{MoveHome: true}))
	// yesterday's midday, so the day is the midnight after
	start := server.NowUtc().Truncate(planEndDayLength).Add(-12 * time.Hour)
	self := &testingPlanEndMails{
		t: t, ctx: ctx, networkId: testingSidecarLimitNetwork(t, ctx), start: start, now: start,
		reason: reason, content: 4096, mode: server.SidecarDowngradeGraceOn,
	}
	testingAddProSubscriptionBalance(ctx, self.networkId, start.AddDate(0, -1, 0), start.Add(-time.Hour))
	testingStorageChargeStored(ctx, self.networkId, 8192)
	return self
}

func (self *testingPlanEndMails) exec(statement string, args ...any) {
	self.t.Helper()
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, statement, args...))
	})
}

func (self *testingPlanEndMails) deps() *NetworkPlanEndNoticeDeps {
	return &NetworkPlanEndNoticeDeps{
		ReadEndReason: func(ctx context.Context, networkId server.Id) (string, error) { return self.reason, nil },
		ContentBytes:  func(ctx context.Context, networkId server.Id) (int64, error) { return self.content, self.contentErr },
		Message: func(notice *NetworkPlanEndNotice, userAuth string) *AccountMessageArgs {
			self.notices = append(self.notices, notice)
			return &AccountMessageArgs{TemplateName: StoragePlanEndTemplateName, TemplateJson: `{}`}
		},
		Mode: func() server.SidecarDowngradeGraceMode { return self.mode },
	}
}

// The hourly run at now: the days, then the mails.
func (self *testingPlanEndMails) run(now time.Time) NetworkPlanEndNoticeResult {
	self.t.Helper()
	self.now = now
	deps := self.deps()
	_, err := RunNetworkPlanEndPass(self.ctx, now, nil, nil, deps.ReadEndReason)
	connect.AssertEqual(self.t, err, nil)
	result, err := RunNetworkPlanEndNotices(self.ctx, now, deps)
	connect.AssertEqual(self.t, err, nil)
	connect.AssertEqual(self.t, result.FailedCount, 0)
	return result
}

// The network as it stands, nil where no days count.
func (self *testingPlanEndMails) plan() (plan *networkPlanEnd) {
	server.Db(self.ctx, func(conn server.PgConn) {
		plan = loadNetworkPlanEndIn(self.ctx, conn, self.networkId, self.now, DefaultNetworkPlanEndNoticeSettings(), false)
	})
	return
}

// The outbox takes the mail of lead at now, which reads what it says first, and sends it.
func (self *testingPlanEndMails) send(lead int, now time.Time) *NetworkPlanEndNotice {
	self.t.Helper()
	self.now = now
	notice, err := LoadNetworkPlanEndNotice(self.ctx, self.networkId, self.plan().UnpaidTime, lead, now, self.mode, nil)
	if err != nil {
		self.t.Fatalf("the mail %d days before did not read: %v", lead, err)
	}
	self.exec(`
		UPDATE account_message_outbox SET sent_time = $2 WHERE network_id = $1 AND sent_time IS NULL AND abandon_time IS NULL
	`, self.networkId, now)
	return notice
}

func (self *testingPlanEndMails) requireTold(lead int) {
	self.t.Helper()
	plan := self.plan()
	if plan == nil || plan.ToldLeadDays == nil || *plan.ToldLeadDays != lead {
		self.t.Fatalf("the network = %+v, want it told %d days before", plan, lead)
	}
}

func (self *testingPlanEndMails) requireHeld(reason string) {
	self.t.Helper()
	if plan := self.plan(); plan == nil || plan.HeldReason != reason || (plan.HeldTime != nil) != (reason != "") {
		self.t.Fatalf("the network = %+v, want it held for %q", plan, reason)
	}
}

func testingPlanEndMailsRun(t *testing.T, test func(t testing.TB)) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, test)
}

// The day is 90 days after nothing paid, 30 where the person ended the plan, and it is told at once and at each lead, one
// mail each, the next only once the last was sent. The deletion may begin at the day itself and not a moment sooner.
func TestNetworkPlanEndNoticesTellEachLead(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		for _, test := range []struct {
			reason string
			days   int
			leads  []int
		}{
			{reason: "payment_failed", days: 90, leads: []int{90, 30, 14, 7, 1}},
			{reason: "customer_cancel", days: 30, leads: []int{30, 14, 7, 1}},
		} {
			mails := newTestingPlanEndMails(t, test.reason)
			day := mails.start.Add(planEndLead(test.days)).Add(12 * time.Hour)
			for index, lead := range test.leads {
				at := day.Add(-planEndLead(lead))
				if index == 0 {
					at = mails.start
				} else {
					// a day before the lead, so that it goes out in time
					connect.AssertEqual(t, mails.run(at.Add(-25*time.Hour)).WrittenCount, 0)
					at = at.Add(-24 * time.Hour)
				}
				connect.AssertEqual(t, mails.run(at).WrittenCount, 1)
				// on its way, neither written again nor told
				again := mails.run(at.Add(time.Hour))
				connect.AssertEqual(t, again.WrittenCount+again.ToldCount, 0)
				connect.AssertEqual(t, mails.plan().due(day.AddDate(1, 0, 0), DefaultNetworkPlanEndNoticeSettings()), false)

				connect.AssertEqual(t, len(mails.notices), index+1)
				notice := mails.send(lead, at.Add(2*time.Hour))
				connect.AssertEqual(t, notice.LeadDays, lead)
				connect.AssertEqual(t, notice.DeleteTime.Equal(day), true)
				connect.AssertEqual(t, notice.Chosen, test.days == 30)
				connect.AssertEqual(t, notice.ByteCount, int64(4096))
				connect.AssertEqual(t, notice.EndTime.Equal(mails.start.Add(-time.Hour)), true)
				connect.AssertEqual(t, mails.run(at.Add(3*time.Hour)).ToldCount, 1)
				mails.requireTold(lead)
				// a mail that comes to be sent again is not
				if _, err := LoadNetworkPlanEndNotice(mails.ctx, mails.networkId, mails.plan().UnpaidTime, lead, mails.now, mails.mode, nil); !errors.Is(err, ErrNetworkPlanEndNoticeNotOwed) {
					t.Fatalf("a lead that was told reads as owed: %v", err)
				}
			}
			plan, settings := mails.plan(), DefaultNetworkPlanEndNoticeSettings()
			connect.AssertEqual(t, plan.DeleteTime.Equal(day), true)
			connect.AssertEqual(t, plan.due(day.Add(-time.Second), settings), false)
			connect.AssertEqual(t, plan.due(day, settings), true)
			connect.AssertEqual(t, mails.run(day.Add(time.Hour)).WrittenCount, 0)
		}
	})
}

// A mail that goes out late moves the day out, so that every notice has its whole time, and one that is early never
// brings it nearer.
func TestNetworkPlanEndLateMailMovesTheDay(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		mails := newTestingPlanEndMails(t, "customer_cancel")
		mails.run(mails.start)
		// two days on its way
		lateTime := mails.start.Add(48 * time.Hour)
		day := mails.send(30, lateTime).DeleteTime
		connect.AssertEqual(t, day.Equal(networkPlanEndDay(lateTime.Add(planEndLead(30)))), true)
		mails.run(lateTime.Add(time.Hour))
		mails.requireTold(30)

		// the pass itself was down past the lead of 14 days
		lateTime = day.Add(-planEndLead(10))
		connect.AssertEqual(t, mails.run(lateTime).WrittenCount, 1)
		moved := mails.send(14, lateTime.Add(time.Hour)).DeleteTime
		connect.AssertEqual(t, moved.Equal(networkPlanEndDay(lateTime.Add(time.Hour).Add(planEndLead(14)))), true)
		connect.AssertEqual(t, day.Before(moved), true)
		mails.run(lateTime.Add(2 * time.Hour))

		// in time, so the day stays
		at := moved.Add(-planEndLead(7) - 12*time.Hour)
		mails.run(at)
		connect.AssertEqual(t, mails.send(7, at.Add(time.Hour)).DeleteTime.Equal(moved), true)
		mails.run(at.Add(2 * time.Hour))
		// the last mail an hour late: a whole day from it, so the next midnight but one
		at = moved.Add(-planEndLead(1))
		mails.run(at)
		last := mails.send(1, at.Add(time.Hour)).DeleteTime
		connect.AssertEqual(t, last.Equal(moved.Add(planEndDayLength)), true)
		mails.run(at.Add(2 * time.Hour))
		plan, settings := mails.plan(), DefaultNetworkPlanEndNoticeSettings()
		connect.AssertEqual(t, plan.due(moved.Add(time.Hour), settings), false)
		connect.AssertEqual(t, plan.due(last, settings), true)
	})
}

// Nobody to tell, an address that sent our mail back, a mail that was given up or lost, and a log that doesn't read each
// hold the deletion with their reason, however much time passes; once it is mended the mails go on.
func TestNetworkPlanEndHeldWhileNobodyIsTold(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		giveUp := func(mails *testingPlanEndMails) {
			mails.exec(`UPDATE account_message_outbox SET abandon_time = $2 WHERE network_id = $1 AND sent_time IS NULL`, mails.networkId, mails.now)
		}
		for _, test := range []struct {
			reason string
			hold   func(mails *testingPlanEndMails)
			mend   func(mails *testingPlanEndMails)
			// the mail was written before what holds it came
			after bool
		}{
			{reason: NetworkPlanEndHeldNoAddress, hold: func(mails *testingPlanEndMails) {
				mails.exec(`DELETE FROM network_user_auth_password WHERE user_id = (SELECT admin_user_id FROM network WHERE network_id = $1)`, mails.networkId)
				mails.exec(`UPDATE network_user SET user_auth = NULL WHERE user_id = (SELECT admin_user_id FROM network WHERE network_id = $1)`, mails.networkId)
			}, mend: func(mails *testingPlanEndMails) {
				mails.exec(`UPDATE network_user SET user_auth = $2 WHERE user_id = (SELECT admin_user_id FROM network WHERE network_id = $1)`, mails.networkId, mails.networkId.String()+"@example.com")
			}},
			{reason: NetworkPlanEndHeldBounced, hold: func(mails *testingPlanEndMails) {
				server.Tx(mails.ctx, func(tx server.PgTx) {
					SuppressNetworkMarketingInTx(tx, mails.ctx, mails.networkId, onboarding.ExitBounced, mails.now)
				})
			}, mend: func(mails *testingPlanEndMails) {
				mails.exec(`UPDATE account_preferences SET marketing_suppressed_at = NULL, marketing_suppressed_reason = '' WHERE network_id = $1`, mails.networkId)
			}},
			{reason: NetworkPlanEndHeldSendFailed, after: true, hold: giveUp, mend: func(mails *testingPlanEndMails) {}},
			// the outbox lost it, or forgot it before anyone looked
			{reason: NetworkPlanEndHeldSendFailed, after: true, hold: func(mails *testingPlanEndMails) {
				mails.exec(`DELETE FROM account_message_outbox WHERE network_id = $1`, mails.networkId)
			}, mend: func(mails *testingPlanEndMails) {}},
			{reason: NetworkPlanEndHeldUnread, hold: func(mails *testingPlanEndMails) {
				mails.contentErr = errors.New("the log is off its head")
			}, mend: func(mails *testingPlanEndMails) { mails.contentErr = nil }},
		} {
			mails := newTestingPlanEndMails(t, "payment_failed")
			if test.after {
				connect.AssertEqual(t, mails.run(mails.start).WrittenCount, 1)
			}
			test.hold(mails)
			mails.run(mails.start.Add(time.Hour))
			mails.requireHeld(test.reason)
			connect.AssertEqual(t, mails.plan().ToldLeadDays == nil, true)

			// years later nothing is due: held, or once more on its way
			lateTime := mails.start.AddDate(2, 0, 0)
			if !test.after {
				mails.run(lateTime)
				mails.requireHeld(test.reason)
				connect.AssertEqual(t, len(mails.notices), 0)
			}
			connect.AssertEqual(t, mails.plan().due(lateTime, DefaultNetworkPlanEndNoticeSettings()), false)

			test.mend(mails)
			connect.AssertEqual(t, mails.run(lateTime.Add(25*time.Hour)).WrittenCount, 1)
			notice := mails.send(90, lateTime.Add(26*time.Hour))
			connect.AssertEqual(t, notice.DeleteTime.Before(lateTime.Add(26*time.Hour).Add(planEndLead(90))), false)
			mails.run(lateTime.Add(27 * time.Hour))
			mails.requireHeld("")
			mails.requireTold(90)
		}
	})
}

// An address that sent our mail back while the network was the person's own is known as one once the network is a Team,
// which is told of its plan's end at that address: team-create keeps the network and what is known of it, and gives it an
// owner of record with no address.
func TestNetworkPlanEndKnowsABounceFromBeforeTheTeam(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "plan-end-bounce")
		returned := func() (addresses map[string]bool) {
			server.Tx(ctx, func(tx server.PgTx) {
				addresses = returnedMailAddressesInTx(ctx, tx, []string{network.userAuth, "somebody-else@example.com"})
			})
			return
		}
		connect.AssertEqual(t, len(returned()), 0)
		server.Tx(ctx, func(tx server.PgTx) {
			SuppressNetworkMarketingInTx(tx, ctx, network.networkId, onboarding.ExitBounced, server.NowUtc())
		})
		for _, team := range []bool{false, true} {
			if team {
				network.convert(t, ctx, testNetworkTeams(server.NowUtc))
			}
			if addresses := returned(); len(addresses) != 1 || !addresses[strings.ToLower(network.userAuth)] {
				t.Errorf("in a Team %t: the addresses that sent mail back = %v, want %s", team, addresses, network.userAuth)
			}
		}
	})
}

// A mail that was given up is written again a day later under a key of its own, and no sooner.
func TestNetworkPlanEndFailedMailIsWrittenAgain(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		mails := newTestingPlanEndMails(t, "payment_failed")
		mails.run(mails.start)
		mails.exec(`UPDATE account_message_outbox SET abandon_time = $2 WHERE network_id = $1`, mails.networkId, mails.start.Add(time.Hour))
		connect.AssertEqual(t, mails.run(mails.start.Add(2*time.Hour)).WrittenCount, 0)
		mails.requireHeld(NetworkPlanEndHeldSendFailed)
		connect.AssertEqual(t, mails.run(mails.start.Add(24*time.Hour)).WrittenCount, 0)
		connect.AssertEqual(t, mails.run(mails.start.Add(25*time.Hour)).WrittenCount, 1)
		// held until it is sent
		mails.requireHeld(NetworkPlanEndHeldSendFailed)
		count := 0
		server.Db(mails.ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(mails.ctx, `SELECT count(*) FROM account_message_outbox WHERE network_id = $1`, mails.networkId).Scan(&count))
		})
		connect.AssertEqual(t, count, 2)
		mails.send(90, mails.start.Add(26*time.Hour))
		mails.run(mails.start.Add(27 * time.Hour))
		mails.requireHeld("")
	})
}

// 30 days stand only while the market itself says that the person ended the plan: another answer, or none by the time a
// mail is due, makes them 90, and the day is told again.
func TestNetworkPlanEndChosenIsAskedAgain(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		for _, reason := range []string{"billing_retry_exhausted", ""} {
			mails := newTestingPlanEndMails(t, "customer_cancel")
			mails.run(mails.start)
			mails.send(30, mails.start.Add(time.Hour))
			mails.run(mails.start.Add(2 * time.Hour))
			day := mails.plan().DeleteTime
			connect.AssertEqual(t, mails.plan().Chosen, true)

			mails.reason = reason
			at := day.Add(-planEndLead(14) - 12*time.Hour)
			result := mails.run(at)
			if reason == "" {
				// the market has until the mail is due
				connect.AssertEqual(t, result.WaitingCount, 1)
				connect.AssertEqual(t, mails.plan().DeleteTime.Equal(day), true)
				mails.run(day.Add(-planEndLead(14)))
			}
			plan := mails.plan()
			connect.AssertEqual(t, plan.Chosen, false)
			connect.AssertEqual(t, *plan.reasonChosen, false)
			connect.AssertEqual(t, plan.DeleteTime.Equal(networkPlanEndDay(mails.start.Add(planEndLead(90)))), true)
			connect.AssertEqual(t, plan.due(day.Add(planEndLead(1)), DefaultNetworkPlanEndNoticeSettings()), false)

			// a later word of the market makes no day nearer
			mails.reason = "customer_cancel"
			mails.run(day)
			connect.AssertEqual(t, mails.plan().DeleteTime.Equal(plan.DeleteTime), true)
		}
	})
}

// A plan or credit that pays ends the days at once, whether or not the hourly run has seen it: a mail on its way isn't
// sent, and when nothing pays again the days and the mails start over.
func TestNetworkPlanEndPaymentStartsOver(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		for _, test := range []struct {
			name string
			pay  func(mails *testingPlanEndMails)
			stop func(mails *testingPlanEndMails)
		}{
			{name: "credit", pay: func(mails *testingPlanEndMails) {
				testingStorageChargeAccount(mails.ctx, mails.networkId, sidecarmodel.ComputeAccountStateActive)
				testingStorageChargeSettled(mails.ctx, mails.networkId, 1_000_000_000)
			}, stop: func(mails *testingPlanEndMails) {
				testingStorageChargeSettled(mails.ctx, mails.networkId, 0)
			}},
			{name: "Pro", pay: func(mails *testingPlanEndMails) {
				testingAddProSubscriptionBalance(mails.ctx, mails.networkId, mails.now, mails.now.Add(planEndLead(5)))
			}, stop: func(mails *testingPlanEndMails) {}},
		} {
			mails := newTestingPlanEndMails(t, "payment_failed")
			mails.run(mails.start)
			unpaidTime := mails.plan().UnpaidTime
			mails.now = mails.start.Add(time.Hour)
			test.pay(mails)
			if _, err := LoadNetworkPlanEndNotice(mails.ctx, mails.networkId, unpaidTime, 90, mails.now, mails.mode, nil); !errors.Is(err, ErrNetworkPlanEndNoticeNotOwed) {
				t.Fatalf("%s: a paid network's mail reads as owed: %v", test.name, err)
			}
			connect.AssertEqual(t, mails.plan() == nil, true)
			mails.run(mails.start.Add(2 * time.Hour))
			rows := 0
			server.Db(mails.ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(mails.ctx, `
					SELECT (SELECT count(*) FROM network_plan_end_deletion WHERE network_id = $1) + (SELECT count(*) FROM network_plan_end_notice WHERE network_id = $1)
				`, mails.networkId).Scan(&rows))
			})
			connect.AssertEqual(t, rows, 0)

			test.stop(mails)
			againTime := mails.start.Add(planEndLead(10))
			connect.AssertEqual(t, mails.run(againTime).WrittenCount, 1)
			plan := mails.plan()
			connect.AssertEqual(t, plan.UnpaidTime.Equal(againTime), true)
			connect.AssertEqual(t, plan.DeleteTime.Equal(networkPlanEndDay(againTime.Add(planEndLead(90)))), true)
			connect.AssertEqual(t, plan.ToldLeadDays == nil, true)
		}
	})
}

// While a move goes on in either direction the day stays 14 days away and nothing is told; a device that is silent for a
// day no longer keeps it.
func TestNetworkPlanEndMoveKeepsTheDayAway(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		mails := newTestingPlanEndMails(t, "customer_cancel")
		mails.run(mails.start)
		mails.send(30, mails.start.Add(time.Hour))
		mails.run(mails.start.Add(2 * time.Hour))
		day := mails.plan().DeleteTime
		at := day.Add(-planEndLead(14))
		mails.run(at)
		// in time to the minute: a later one would move the day out itself
		mails.send(14, at)
		mails.run(at.Add(time.Minute))
		mails.requireTold(14)
		at = day.Add(-planEndLead(7))
		mails.run(at)
		mails.send(7, at)
		mails.run(at.Add(time.Minute))
		mails.requireTold(7)

		at = day.Add(-planEndLead(2))
		mails.exec(`
			INSERT INTO network_storage_move (network_id, sidecar_id, client_id, move_id, state, waits_for, repo_count, moved_repo_count, byte_count, moved_byte_count, heard_time)
			VALUES ($1, $2, $3, $4, 'moving', '', 2, 0, 4096, 0, $5)
		`, mails.networkId, server.NewId(), server.NewId(), server.NewId(), at)
		connect.AssertEqual(t, mails.run(at).WrittenCount, 0)
		mails.requireHeld(NetworkPlanEndHeldMoving)
		moved := mails.plan().DeleteTime
		connect.AssertEqual(t, moved.Equal(networkPlanEndDay(at.Add(planEndLead(14)))), true)
		// 14 days are left again, so 14, 7 and 1 are told again
		mails.requireTold(30)

		// silent for more than a day
		connect.AssertEqual(t, mails.run(at.Add(25*time.Hour)).WrittenCount, 1)
		mails.requireHeld("")
		connect.AssertEqual(t, mails.plan().DeleteTime.Equal(moved), true)

		// the log came home: the days end, and the grace after a move counts what is left here
		server.Tx(mails.ctx, func(tx server.PgTx) {
			Testing_SetNetworkLogMovedInTx(mails.ctx, tx, mails.networkId, mails.now)
		})
		connect.AssertEqual(t, mails.plan() == nil, true)
	})
}

// observe fixes the day and mails nobody, a mail written before isn't sent under it, and warn mails and deletes nothing.
func TestNetworkPlanEndNoticesFollowTheMode(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		mails := newTestingPlanEndMails(t, "payment_failed")
		mails.mode = server.SidecarDowngradeGraceObserve
		connect.AssertEqual(t, mails.run(mails.start).WrittenCount, 0)
		connect.AssertEqual(t, mails.plan().DeleteTime.Equal(networkPlanEndDay(mails.start.Add(planEndLead(90)))), true)
		// no hourly run counts for a mail that can't go out
		mails.contentErr = errors.New("counted under observe")
		mails.run(mails.start.Add(48 * time.Hour))
		mails.requireHeld("")
		mails.contentErr = nil

		mails.mode = server.SidecarDowngradeGraceWarn
		lateTime := mails.start.Add(planEndLead(200))
		connect.AssertEqual(t, mails.run(lateTime).WrittenCount, 1)
		if _, err := LoadNetworkPlanEndNotice(mails.ctx, mails.networkId, mails.plan().UnpaidTime, 90, lateTime, server.SidecarDowngradeGraceObserve, nil); !errors.Is(err, ErrNetworkPlanEndNoticeNotOwed) {
			t.Fatalf("a mail goes out under observe: %v", err)
		}
		// however long the brake stood, the first mail gives its whole time
		connect.AssertEqual(t, mails.send(90, lateTime).DeleteTime.Equal(networkPlanEndDay(lateTime.Add(planEndLead(90)))), true)
	})
}

// A network that has only its settings with us gets no mail and shows no day, until something of it comes to be here.
func TestNetworkPlanEndTellsNothingOfSettingsAlone(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		mails := newTestingPlanEndMails(t, "payment_failed")
		mails.content = 0
		connect.AssertEqual(t, mails.run(mails.start).WrittenCount, 0)
		connect.AssertEqual(t, mails.plan().quotaPlanEnd(mails.now, mails.mode) == nil, true)
		connect.AssertEqual(t, mails.plan().standing(mails.now, DefaultNetworkPlanEndNoticeSettings()).Standing, NetworkPlanEndStandingEmpty)
		mails.content = 4096
		connect.AssertEqual(t, mails.run(mails.start.Add(time.Hour)).WrittenCount, 0)
		connect.AssertEqual(t, mails.run(mails.start.Add(24*time.Hour)).WrittenCount, 1)
	})
}

// Nothing is fixed or told while no person can bring storage home.
func TestNetworkPlanEndNoticesNeedTheWayHome(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		mails := newTestingPlanEndMails(t, "payment_failed")
		back := Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{})
		connect.AssertEqual(t, mails.run(mails.start).LookedCount, 0)
		limits := &sidecar.QuotaLimits{}
		connect.AssertEqual(t, NetworkPlanEndLimits(mails.ctx, mails.networkId, limits) == limits, true)
		back()
		connect.AssertEqual(t, mails.run(mails.start.Add(time.Hour)).WrittenCount, 1)
	})
}

// What a device is told in each state, and that a payment, a move and the deletion show at the next request.
func TestNetworkPlanEndLimitsSayWhatStands(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		mails := newTestingPlanEndMails(t, "payment_failed")
		mails.run(mails.start)
		on, warn, observe := server.SidecarDowngradeGraceOn, server.SidecarDowngradeGraceWarn, server.SidecarDowngradeGraceObserve
		say := func(now time.Time, mode server.SidecarDowngradeGraceMode) *sidecar.QuotaPlanEnd {
			t.Helper()
			said := mails.plan().quotaPlanEnd(now, mode)
			if said == nil {
				t.Fatal("nothing is said of the files")
			}
			connect.AssertEqual(t, (said.DeleteTime != nil) == (said.State == sidecar.QuotaPlanEndStateKept), true)
			return said
		}
		day := mails.plan().DeleteTime
		said := say(mails.now, on)
		connect.AssertEqual(t, said.State, sidecar.QuotaPlanEndStateKept)
		connect.AssertEqual(t, said.DeleteTime.Equal(day) && said.EndTime.Equal(mails.start.Add(-time.Hour)) && !said.Chosen && said.ByteCount == 4096, true)
		connect.AssertEqual(t, say(mails.now, warn).State, sidecar.QuotaPlanEndStateKept)
		connect.AssertEqual(t, say(mails.now, observe).State, sidecar.QuotaPlanEndStateHeld)
		connect.AssertEqual(t, say(day, warn).State, sidecar.QuotaPlanEndStateHeld)
		connect.AssertEqual(t, say(day.Add(25*time.Hour), on).State, sidecar.QuotaPlanEndStateHeld)
		// what the person deleted since isn't counted
		testingStorageChargeStored(mails.ctx, mails.networkId, 1000)
		connect.AssertEqual(t, say(mails.now, on).ByteCount, int64(1000))
		testingStorageChargeStored(mails.ctx, mails.networkId, 8192)

		mails.exec(`UPDATE network_plan_end_deletion SET held_reason = $2 WHERE network_id = $1`, mails.networkId, NetworkPlanEndHeldNoAddress)
		connect.AssertEqual(t, say(mails.now, on).State, sidecar.QuotaPlanEndStateHeld)
		mails.exec(`UPDATE network_plan_end_deletion SET held_reason = NULL WHERE network_id = $1`, mails.networkId)
		mails.exec(`INSERT INTO network_log_arrival (network_id, move_id, state, state_time) VALUES ($1, $2, $3, $4)`, mails.networkId, server.NewId(), int16(NetworkLogArrivalWriting), mails.now)
		connect.AssertEqual(t, say(mails.now, on).State, sidecar.QuotaPlanEndStateMoving)
		mails.exec(`DELETE FROM network_log_arrival WHERE network_id = $1`, mails.networkId)
		mails.exec(`UPDATE network_plan_end_deletion SET start_time = $2 WHERE network_id = $1`, mails.networkId, day)
		connect.AssertEqual(t, say(day, observe).State, sidecar.QuotaPlanEndStateDeleted)
		mails.exec(`UPDATE network_plan_end_deletion SET deleted_time = $2 WHERE network_id = $1`, mails.networkId, day)
		connect.AssertEqual(t, say(day, on).ByteCount, int64(0))

		// the route's own read, in real time
		limits := &sidecar.QuotaLimits{}
		connect.AssertEqual(t, NetworkPlanEndLimits(mails.ctx, mails.networkId, limits).PlanEnd != nil && limits.PlanEnd == nil, true)
		testingStorageChargeAccount(mails.ctx, mails.networkId, sidecarmodel.ComputeAccountStateActive)
		testingStorageChargeSettled(mails.ctx, mails.networkId, 1_000_000_000)
		connect.AssertEqual(t, NetworkPlanEndLimits(mails.ctx, mails.networkId, limits).PlanEnd == nil, true)
	})
}

// The operator's count names each network once with where it stands, a page at a time, and changes nothing.
func TestListNetworkPlanEndStandings(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		var mails *testingPlanEndMails
		want, sets := map[server.Id]string{}, map[server.Id]string{}
		for _, test := range []struct {
			standing string
			set      string
		}{
			{standing: NetworkPlanEndStandingKept, set: `held_reason = NULL`},
			{standing: NetworkPlanEndStandingHeld, set: `held_reason = 'no_address'`},
			{standing: NetworkPlanEndStandingEmpty, set: `byte_count = 0`},
			{standing: NetworkPlanEndStandingDue, set: `told_lead_days = 1, told_time = unpaid_time - interval '1 day', delete_time = unpaid_time`},
			{standing: NetworkPlanEndStandingDeleting, set: `start_time = unpaid_time`},
			{standing: NetworkPlanEndStandingDeleted, set: `start_time = unpaid_time, deleted_time = unpaid_time`},
		} {
			mails = newTestingPlanEndMails(t, "payment_failed")
			want[mails.networkId], sets[mails.networkId] = test.standing, test.set
		}
		mails.run(mails.start)
		for networkId, set := range sets {
			mails.exec(`UPDATE network_plan_end_deletion SET `+set+` WHERE network_id = $1`, networkId)
		}
		got := map[server.Id]string{}
		var after *server.Id
		for {
			standings, err := ListNetworkPlanEndStandings(mails.ctx, mails.now, after, 2, nil)
			connect.AssertEqual(t, err, nil)
			for _, standing := range standings {
				got[standing.NetworkId] = standing.Standing
				after = &standing.NetworkId
			}
			if len(standings) < 2 {
				break
			}
		}
		connect.AssertEqual(t, got, want)
	})
}

// A person whose network became a Team in place has that Team as their own: the day's mail is in its language, and an
// address that sent a campaign's mail back counts as returned there too.
func TestNetworkPlanEndMailOfAConvertedOwner(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		ctx := t.Context()
		network := newTestConvertNetwork(t, ctx, "planendowner")
		requireOwn := func() {
			t.Helper()
			if networkId := GetNetworkIdOfSignInAddress(ctx, network.userAuth); networkId == nil || *networkId != network.networkId {
				t.Fatalf("the address's own network is %v, want %s", networkId, network.networkId)
			}
		}
		requireOwn()
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		requireOwn()

		returned := func() (returned bool) {
			server.Tx(ctx, func(tx server.PgTx) {
				returned = returnedMailAddressesInTx(ctx, tx, []string{network.userAuth})[strings.ToLower(network.userAuth)]
			})
			return
		}
		connect.AssertEqual(t, returned(), false)
		server.Tx(ctx, func(tx server.PgTx) {
			SuppressNetworkMarketingInTx(tx, ctx, network.networkId, onboarding.ExitBounced, server.NowUtc())
		})
		connect.AssertEqual(t, returned(), true)
	})
}

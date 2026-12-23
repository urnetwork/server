package controller

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Moves the success row of the release's migration in migration_audit, as if
// it completed at `sql`.
func giftZoneTestMigratedAt(t testing.TB, ctx context.Context, sql string) {
	t.Helper()
	var updated int64
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(ctx, `UPDATE migration_audit SET migration_time = `+sql+` WHERE status = 'success' AND end_version_number = $1`, server.MailPolicyOutcomesSchemaVersion()))
		updated = tag.RowsAffected()
	})
	if updated == 0 {
		t.Fatal("the migration has no success row in migration_audit")
	}
}

// The order's zone as stored.
func giftZoneTestZone(t testing.TB, ctx context.Context, order *model.GiftOrder) string {
	t.Helper()
	return model.GetGiftOrder(ctx, order.GiftOrderId).SendTimezone
}

// A paid order keeps the buyer's zone until its emails went out, and loses it
// then, from the hook of the last of them to finish: delivery "me" with the
// buyer's email, delivery "them" with its friends' on their date, not with
// the buyer's before them. An order whose codes a dispute voided keeps it, as
// a restoration may owe a friend's email again by when it was due. Nothing is
// cleared while the release before may still run, and the retention clears
// what the hooks left then. Once cleared, the order's friends' time is the
// first 9:00 on its date anywhere, never after its friends' emails went out.
func TestGiftSendTimezoneClearedOnceSent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer model.Testing_SetGiftConfig(model.Testing_GiftConfig())()

		now := server.NowUtc()
		sendOn := giftDeliveryTestDate(40)
		friendDue := giftDeliveryTestChicagoMorning(t, sendOn)
		sender := newOutboxTestSender()

		// while the release before may still run: sent, its zone kept
		early, _ := giftDeliveryTestOrder(t, ctx, 1, model.GiftDeliveryMe, now, sendOn)
		giftDeliveryTestPost(t, ctx, early.GiftOrderId)
		deliverAccountMessagesAt(ctx, sender, server.NowUtc())
		if zone := giftZoneTestZone(t, ctx, early); zone != "America/Chicago" {
			t.Fatalf("an order sent while the release before may run has the zone %q", zone)
		}

		giftZoneTestMigratedAt(t, ctx, `LOCALTIMESTAMP - interval '49 hours'`)

		me, _ := giftDeliveryTestOrder(t, ctx, 1, model.GiftDeliveryMe, now, sendOn)
		them, _ := giftDeliveryTestOrder(t, ctx, 2, model.GiftDeliveryThem, now, sendOn)
		disputed, _ := giftDeliveryTestOrder(t, ctx, 2, model.GiftDeliveryThem, now, sendOn)
		for _, order := range []*model.GiftOrder{me, them, disputed} {
			giftDeliveryTestPost(t, ctx, order.GiftOrderId)
		}

		// the buyers' emails: "me" went out whole, "them" still owes its friends'
		deliverAccountMessagesAt(ctx, sender, server.NowUtc())
		if zone := giftZoneTestZone(t, ctx, me); zone != "" {
			t.Fatalf("an order whose only email went out has the zone %q", zone)
		}
		for _, order := range []*model.GiftOrder{them, disputed} {
			if zone := giftZoneTestZone(t, ctx, order); zone != "America/Chicago" {
				t.Fatalf("order %s lost its zone before its friends' emails: %q", order.GiftOrderId, zone)
			}
		}

		// a dispute voids every code of one order: its friends' emails are
		// withdrawn when they come due
		server.Tx(ctx, func(tx server.PgTx) {
			if voided := model.DisputeGiftOrderCodesInTx(tx, ctx, disputed.GiftOrderId, "dp_gift_zone_"+server.NewId().String(), server.NowUtc()); len(voided) != 2 {
				t.Fatalf("the dispute voided %d codes, want 2", len(voided))
			}
		}, server.TxReadCommitted)

		// just before 9:00 in Chicago the zone stays; after it, the friends'
		// emails went out and it is gone
		deliverAccountMessagesAt(ctx, sender, friendDue.Add(-time.Minute))
		if zone := giftZoneTestZone(t, ctx, them); zone != "America/Chicago" {
			t.Fatalf("the zone is %q before the friends' emails", zone)
		}
		deliverAccountMessagesAt(ctx, sender, friendDue.Add(time.Minute))
		if zone := giftZoneTestZone(t, ctx, them); zone != "" {
			t.Fatalf("an order whose friends' emails went out has the zone %q", zone)
		}
		for i := range 2 {
			friend := model.GetAccountMessageByKey(ctx, giftCardFriendTemplateName, giftFriendEmailKey(disputed.GiftOrderId, i))
			if friend == nil || friend.AbandonTime == nil {
				t.Fatalf("the disputed order's friend %d email %+v, want it withdrawn", i, friend)
			}
		}
		if zone := giftZoneTestZone(t, ctx, disputed); zone != "America/Chicago" {
			t.Fatalf("an order with voided codes has the zone %q", zone)
		}

		// the friends' time once the zone is gone: the date's first 9:00
		// (UTC+14), before the emails went
		sendAt := GiftFriendsSendAt(model.GetGiftOrder(ctx, them.GiftOrderId))
		if want := sendOn.Add(-5 * time.Hour); sendAt == nil || !sendAt.Equal(want) || friendDue.Before(*sendAt) {
			t.Fatalf("the friends' time is %v once the zone is gone, want %s", sendAt, want)
		}

		// the retention clears the zone the hook left while the release
		// before could run
		if _, err := runGiftRetention(ctx, server.NowUtc()); err != nil {
			t.Fatal(err)
		}
		if zone := giftZoneTestZone(t, ctx, early); zone != "" {
			t.Fatalf("the retention left the zone %q of an order sent before", zone)
		}
		if zone := giftZoneTestZone(t, ctx, disputed); zone != "America/Chicago" {
			t.Fatalf("the retention cleared the zone of an order with voided codes: %q", zone)
		}
	})
}

// The daily retention clears the zone of each paid order whose emails all
// went out by its run, here one sent on a date 20 days ago whose outbox rows
// were since removed, once the release before cannot run. It keeps the zone
// of an order whose friend's email is still owed, of one printed an instant
// ago whose emails are not owed yet, and of one whose friends' date has not
// come. Its removal of an order's personal data clears the zone too, a
// never-paid order's included, whenever it runs. With the zone gone, an
// email whose row is gone finished by the latest its friends' 9:00 could have
// been.
func TestGiftRetentionClearsSentGiftTimezones(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer model.Testing_SetGiftConfig(model.Testing_GiftConfig())()

		now := server.NowUtc()
		days := func(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }
		passed := giftDeliveryTestDate(-20)

		// sent: friends on their date, every row since removed by the outbox
		sent, _ := giftDeliveryTestOrder(t, ctx, 2, model.GiftDeliveryThem, now.Add(-days(60)), passed)
		giftDeliveryTestPost(t, ctx, sent.GiftOrderId)
		giftRetentionTestRemoveMessage(t, ctx, giftCardsBuyerTemplateName, giftBuyerEmailKey(sent.GiftOrderId))
		for i := range 2 {
			giftRetentionTestRemoveMessage(t, ctx, giftCardFriendTemplateName, giftFriendEmailKey(sent.GiftOrderId, i))
		}
		// owed: one friend's email still to go
		owed, _ := giftDeliveryTestOrder(t, ctx, 2, model.GiftDeliveryThem, now.Add(-days(60)), passed)
		giftDeliveryTestPost(t, ctx, owed.GiftOrderId)
		giftRetentionTestSent(t, ctx, giftCardsBuyerTemplateName, giftBuyerEmailKey(owed.GiftOrderId), now.Add(-days(60)))
		giftRetentionTestSent(t, ctx, giftCardFriendTemplateName, giftFriendEmailKey(owed.GiftOrderId, 0), now.Add(-days(20)))
		// printed a minute ago, its render's post not run yet
		printed, _ := giftDeliveryTestOrder(t, ctx, 1, model.GiftDeliveryMe, now.Add(-time.Minute), passed)
		// the buyer's email went, the friends' date is to come
		scheduled, _ := giftDeliveryTestOrder(t, ctx, 1, model.GiftDeliveryThem, now, giftDeliveryTestDate(40))
		giftDeliveryTestPost(t, ctx, scheduled.GiftOrderId)
		giftRetentionTestSent(t, ctx, giftCardsBuyerTemplateName, giftBuyerEmailKey(scheduled.GiftOrderId), now)
		// never paid, made 31 days ago
		unpaid, _ := giftDeliveryTestPendingOrder(t, ctx, 1, model.GiftDeliveryThem, passed)
		giftDeliveryTestMadeAt(t, ctx, unpaid.GiftOrderId, now.Add(-days(31)))

		// while the release before may still run, only the removal clears
		if _, err := runGiftRetention(ctx, now); err != nil {
			t.Fatal(err)
		}
		if zone := giftZoneTestZone(t, ctx, unpaid); zone != "" {
			t.Fatalf("the never-paid order's personal data was removed, its zone %q kept", zone)
		}
		if zone := giftZoneTestZone(t, ctx, sent); zone != "America/Chicago" {
			t.Fatalf("the zone is %q while the release before may run", zone)
		}

		giftZoneTestMigratedAt(t, ctx, `LOCALTIMESTAMP - interval '49 hours'`)
		if _, err := runGiftRetention(ctx, now); err != nil {
			t.Fatal(err)
		}
		if zone := giftZoneTestZone(t, ctx, sent); zone != "" {
			t.Fatalf("the retention left the zone %q of an order whose emails went out", zone)
		}
		for name, order := range map[string]*model.GiftOrder{"owed": owed, "printed": printed, "scheduled": scheduled} {
			if zone := giftZoneTestZone(t, ctx, order); zone != "America/Chicago" {
				t.Fatalf("the retention cleared the %s order's zone: %q", name, zone)
			}
		}

		// the friends' 9:00 at UTC-12, a day after its first (UTC+14), and
		// the bound of an email whose row is gone
		lastEmailTime, finished := giftOrderLastEmailTime(ctx, model.GetGiftOrder(ctx, sent.GiftOrderId))
		if want := passed.Add(21*time.Hour + giftRetentionEmailFinishBound); !finished || !lastEmailTime.Equal(want) {
			t.Fatalf("the cleared order's last email %s (finished %t), want %s", lastEmailTime, finished, want)
		}
	})
}

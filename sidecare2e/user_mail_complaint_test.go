//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"
)

// MAIL-4's complaint. Someone Dana wrote to marks her message as spam, and that provider's feedback loop reports it to
// the address her mail names. The report is about that message, opens for her network alone, and one report takes
// nothing from her: the phone keeps saying that the message arrived, it is not sent again, and her next one goes out.
// Her mail and the loop operator are LIFE-2's, which holds what many reports do.
func TestE2eUserMail4Complaint(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "MAIL-4", userVariantHosted)
	closing := newCaseClose(t, "MAIL-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		mail := newLife2ReportWorld(t, func(settings *WorldSettings) { joinUserMailWorld(closing, settings) })
		ctx, world, settings := mail.ctx, mail.world, mail.settings.Mail
		dana, neighbor, route := mail.networks[0], mail.networks[1], mail.routes[0]
		capture := world.T3().Net().Capture()

		phone := openUserSdkPhone(ctx, t, mail.space, dana.NetworkId, dana.OwnerUserId, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		userVariantCleanup(t, func() { phone.close(t) })
		userFindAdmitPhone(ctx, t, dana.Owner(), phone.app)
		awaitUserMailShopSdkMail(t, ctx, phone.app.Core())
		phoneMail := awaitUserMailApp(ctx, t, phone.app)
		isSent := func(domain *sdk.SidecarSendDomain) bool { return domain.Outcome == sdk.SidecarSendOutcomeSent }

		rehearsalText, neighborText, encoreText := capture.CanaryText("the rehearsal's time"), capture.CanaryText("the neighbor's mail"), capture.CanaryText("the encore")
		sent := life2Send(ctx, t, world, settings, dana, "rehearsal", rehearsalText)
		life2AwaitShown(ctx, t, phoneMail, settings.Mail, sent.sendId, isSent)
		// her neighbor writes from the same sending address, so the report is not hers by its address alone
		beside := life2Send(ctx, t, world, settings, neighbor, "neighbor", neighborText)
		if page := life2ReadReports(ctx, t, world, mail.settings, route, mail.since); len(page.Complaints) != 0 {
			t.Fatalf("Dana has %d complaints before anyone complained", len(page.Complaints))
		}

		report := life2Feedback(ctx, t, world, sent, smtpedgeservice.SmtpComplaintTypeAbuse, true)
		mail.deliver(t, route, report, smtpedgeservice.SmtpReportOutcomeComplaint)
		life1Cut(t, run, world, WorldBlockSmtpedge)
		if page := life2ReadReports(ctx, t, world, mail.settings, route, mail.since); len(page.Complaints) != 1 {
			t.Fatalf("Dana reads %d complaints of one", len(page.Complaints))
		}
		life2CheckSeals(ctx, t, world, mail.settings, route, mail.routes[1], mail.since, map[*life2SentMail][]byte{sent: report})
		mail.requireUntouched(t, 1, "the complaint about Dana's message")

		if status := life2Status(ctx, t, world, dana); len(status.Halts) != 0 {
			t.Errorf("one complaint halted Dana's mail: %+v", status.Halts[0])
		}
		still := life2AwaitShown(ctx, t, phoneMail, settings.Mail, sent.sendId, isSent)
		closing.Screens().Showed("Dana's phone", "the reported send", still.Outcome+" to "+still.Domain)
		closing.Screens().Says("Dana's phone", "the reported send", sdk.SidecarSendOutcomeSent)
		next := life2Send(ctx, t, world, settings, dana, "encore", encoreText)
		life2AwaitShown(ctx, t, phoneMail, settings.Mail, next.sendId, isSent)
		messages, err := mailMxMessages(world)
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) != 3 {
			t.Errorf("the recipients' server took %d messages of three", len(messages))
		}
		for _, each := range []struct {
			network *mailNetwork
			device  string
			sent    *life2SentMail
			body    string
		}{
			{dana, "Dana's laptop", sent, rehearsalText},
			{neighbor, "the neighbor's laptop", beside, neighborText},
			{dana, "Dana's laptop", next, encoreText},
		} {
			copied, err := world.AwaitMailMessage(ctx, each.network.Owner(), each.network.ReaderMail, each.sent.subject, nil, settings.Mail)
			if err != nil {
				t.Fatalf("%s's own copy of what it sent: %v", each.device, err)
			}
			closing.Screens().Showed(each.device, each.sent.subject, copied.Header("Subject")+"\n"+copied.Read.Text)
			closing.Screens().Says(each.device, each.sent.subject, each.sent.subject, each.body)
			closing.Effects().Did(userMail4TakenEffect, each.sent.subject)
		}
		closing.Effects().Read(userMail4TakenEffect, func(context.Context) ([]string, error) {
			messages, err := mailMxMessages(world)
			subjects := []string{}
			for _, message := range messages {
				subjects = append(subjects, message.Header.Get("Subject"))
			}
			return subjects, err
		})
		closing.leaveOut("the case reads the complaint from the page its network opens, and the log holds the set-up alone", sidecartest.CaseCheckRecord)
		closing.leaveOut("TestE2eUserMail4 holds the sends' draw to its ledger", sidecartest.CaseCheckMoney)
		closing.finish(ctx, t)
		run.Complete()
	})
}

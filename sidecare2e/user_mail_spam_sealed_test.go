//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// MAIL-6's model on a sealed machine: Sam picks one of the seller's, which reads his mail for spam on the compute
// balance, one message a call, each recorded with the machine that served it. Neither URnetwork nor the seller is given
// a word of it. The phone's own model is TestE2eUserMail6Model's.
func TestE2eUserMail6SealedModel(t *testing.T) {
	const before, code, offer, picnic = "Notes on the garden wall", "Your sign-in code", "A loan for your garden wall", "The picnic by the river"
	const loan, invitation = "Cobalt canary: money today, with no questions asked.", "Willow canary: bring a blanket and some bread."
	const name = userTeeSlug + "-" + userTeeModelPart
	runUserTeeCaseOf(t, "MAIL-6", &userTeeWorldArgs{Instances: userTeeMachines(2), FirstTokenP95: 2 * time.Second, Mail: true, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, userTeeRecorded)
		closing.Screens().Says(userTeeLaptop, "the inbox", offer, name)
		closing.Screens().Says(userTeeLaptop, "the opened offer", loan)
	}}, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		sam := world.addPerson(ctx, "user-mail-6-sam")
		plantUserTee("mail subject", offer)
		plantUserTee("mail text", loan)
		mailbox := sam.receiveMail(ctx, before, "The wall by the pears leans, and wants looking at.")
		model := userTeeModel
		chosen, err := mailbox.Mail.SpamRequest(ctx, &sidecar.MailSpamRequest{Action: "choose", Model: &model})
		// the choice is the model's, whatever effort it was named with, as the rows of the list are and as a verdict names it
		if err != nil || chosen.Model != name || chosen.Refused != "" || chosen.NotHere != "" {
			t.Fatalf("the choice of the sealed model stands as %+v: %v", chosen, err)
		}

		// A sign-in code is read by no model, and neither is what came before the choice.
		mailbox.receive(ctx, t, world.World, "desk@sender.example", code, "Your sign-in code is 583902. It ends in ten minutes.")
		calls := []*userTeeModelCall{}
		// waits for the next recorded call: either device may ask, and the other then leaves the mail to it
		awaitCalls := func(count int) {
			t.Helper()
			userRecoveryWait(ctx, t, "the record of the sealed model's calls", func() (bool, error) {
				for _, client := range sam.network.Clients {
					record, err := client.Sidecar().Record()
					if err == nil {
						err = flushCaseRecord(ctx, record)
					}
					if err != nil {
						return false, err
					}
				}
				calls = sam.modelCalls(ctx)
				return len(calls) == count, fmt.Errorf("it holds %d: %s", len(calls), sam.recordState())
			})
		}
		world.cutAt(ctx, 0, 2, sam)
		world.script("Yes.")
		mailbox.receive(ctx, t, world.World, "winner@sender.example", offer, loan)
		awaitCalls(1)
		world.cutAt(ctx, 1, 2, sam)
		world.script("No.")
		mailbox.receive(ctx, t, world.World, "ada@sender.example", picnic, invitation)
		awaitCalls(2)

		// Only its yes moves a message, under the model's name.
		messages := map[string]*sidecar.MailInboxMessage{}
		userRecoveryWait(ctx, t, "the verdict in Sam's inbox", func() (bool, error) {
			clear(messages)
			page, err := mailbox.Mail.ListSelected(ctx, nil, &sidecar.MailListArgs{Folder: sidecar.MailFolderAll, Limit: 20})
			if err != nil {
				return false, err
			}
			for _, message := range page.Messages {
				messages[message.Subject] = message
			}
			moved := messages[offer]
			return moved != nil && moved.Spam, fmt.Errorf("it holds %d messages", len(page.Messages))
		})
		if moved := messages[offer]; moved.SpamReason != sidecar.MailInboxSpamReasonModel || moved.SpamModel != name {
			t.Errorf("the offer is spam by %q of %q", moved.SpamReason, moved.SpamModel)
		}
		showUserTee(userTeeLaptop, "the inbox", offer+" "+messages[offer].SpamModel)
		// Sam opens the offer to see what the model moved: his app shows him the message's whole text.
		opened := &struct {
			Ok   bool                   `json:"ok"`
			Read *sidecar.MailInboxRead `json:"read"`
		}{}
		answer, err := sdk.NewSidecarMailForTest(t, mailbox.Mail).Inbox().Read(messages[offer].Id)
		if err != nil || json.Unmarshal([]byte(answer), opened) != nil || !opened.Ok || opened.Read == nil {
			t.Fatalf("Sam's laptop did not open the offer: %v %s", err, answer)
		}
		if read := opened.Read; strings.TrimSpace(read.Text) != loan || read.Subject != offer || !read.Spam || read.SpamModel != name {
			t.Errorf("the opened offer reads %q under %q, as spam %t of %q", read.Text, read.Subject, read.Spam, read.SpamModel)
		}
		showUserTee(userTeeLaptop, "the opened offer", opened.Read.Text)
		for _, subject := range []string{before, code, picnic} {
			if message := messages[subject]; message == nil || message.Spam || message.SpamModel != "" {
				t.Errorf("%q stands in the inbox as %+v", subject, message)
			}
		}

		// Each call held one question about one message, and said nothing of whose it is.
		served := world.seller.service.Calls()
		if len(served) != 2 {
			t.Fatalf("the seller's machines read %d requests, wanted one for each message", len(served))
		}
		for index, subject := range []string{offer, picnic} {
			request := &struct {
				Messages []*struct {
					Role    string `json:"role"`
					Content any    `json:"content"`
				} `json:"messages"`
				Tools []json.RawMessage `json:"tools"`
			}{}
			if err := json.Unmarshal(served[index].Body, request); err != nil {
				t.Fatal(err)
			}
			if len(request.Messages) != 2 || len(request.Tools) != 0 {
				t.Fatalf("the question about %q has %d messages and %d tools", subject, len(request.Messages), len(request.Tools))
			}
			question := userSpamQuestion.FindStringSubmatch(fmt.Sprint(request.Messages[1].Content))
			if question == nil || question[2] != subject {
				t.Errorf("the machine was not asked one whole question about %q", subject)
			}
		}
		for _, call := range calls {
			if call.body.GetRoute() != sidecar.RecordModelCallRouteTee || call.runId == (sidecar.Id{}) {
				t.Errorf("a question is recorded on route %q in run %s", call.body.GetRoute(), call.runId)
			}
			requireUserTeeAnonymousHolder(t, "the record of a question", call.body.GetAttestation(), userTeeRegion)
		}
		world.requireServedRecorded(ctx, sam)
		world.requireScriptSpent(0)
		world.requireAccountAlone("", sam)
		world.requireLedger(ctx, directFixtureFunding, sam)
		world.requirePrivate(map[string]string{"MAIL-6 offer": "Cobalt canary", "MAIL-6 invitation": "Willow canary", "MAIL-6 subject": offer})
		world.reached("the record, the ledger and the captures")
	})
}

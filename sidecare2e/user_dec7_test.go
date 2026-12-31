//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-7 (QD-1760, QD-1761, QD-1762): the support notice's second version stops every message until its whole text is
// shown and accepted, device logs go by the feedback form alone, and deleting the conversation leaves the member's own
// record until a second, separate erasure. The Team keeps its row, which its admins alone erase.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	dec7Company = "Synthetic Triage Company"
	// what QD-1760 has the second version say of who reads
	dec7DailyReview = "A person runs and reviews support every day and is copied on every message, with an AI agent helping sort and answer."
	dec7ModelReads  = "its model's provider"
	dec7First       = "My berth list is empty since the update."
	dec7Agent       = "The berth list came back empty twice."
	dec7Second      = "The berth list is back and one berth is missing."
	dec7Logs        = "The support log of the empty list is attached."
	dec7Archive     = "Here are my phone's logs."
	dec7Feedback    = "The berth list was empty. My logs come with this."
	// a line of the device's own log, with a name and an address as device logs may hold
	dec7DeviceLine = "[dec7]berth harbor-nine.example answered from 192.0.2.77"

	dec7MessageEffect = "a support message"
)

func userDec7Notices() (first *userFlSupportRoute, second *userFlSupportRoute) {
	first = &userFlSupportRoute{
		version: 1, company: dec7Company,
		// the sentence an agent's readers are approved with, which the laptop's recorded route takes alone
		summary: userFlTriageReads,
		exposed: []string{
			"Not end-to-end encrypted: URnetwork, and " + dec7Company + " for it, read everything you and your agents send to support, and nothing else of yours.",
			"Each message, each file and log sent with it, and each reply is kept readable on URnetwork's support service.",
		},
		private: []string{"Your repos, your mail and your other conversations stay sealed."},
	}
	second = &userFlSupportRoute{
		version: 2, company: dec7Company,
		summary: "Not end-to-end encrypted: a person at URnetwork, an AI agent and " + dec7ModelReads + " read everything you and your agents send to support, and nothing else of yours.",
		exposed: []string{
			dec7DailyReview,
			"Each message, each file and log sent with it, and each reply is kept readable on URnetwork's support service.",
			"The AI agent sends what it sorts to " + dec7ModelReads + ".",
		},
		private: []string{"Your repos, your mail and your other conversations stay sealed.", "Your device's logs, which support does not take."},
	}
	return first, second
}

// The app shows route's whole notice, as signed: nothing of it is shortened, and an earlier yes does not cover it.
func (self *userFlSupporter) requireUserDec7Notice(t testing.TB, route *userFlSupportRoute, acknowledged uint32, covered bool) string {
	t.Helper()
	view := safetySupportView(t, self.phone.app)
	if view.Version != route.version || view.Summary != route.summary || !slices.Equal(view.Exposed, route.signedExposed()) || !slices.Equal(view.Private, route.private) ||
		!view.Asks || view.GraceDays != 0 || view.Acknowledged != acknowledged || view.Covered != covered {
		t.Fatalf("the phone shows %+v for version %d, accepted %d, covered %t", view, route.version, acknowledged, covered)
	}
	return strings.Join(slices.Concat([]string{view.Summary}, view.Exposed, view.Private), "\n")
}

type userDec7Send struct {
	answer string
	err    error
}

type userDec7SendCallback chan userDec7Send

func (self userDec7SendCallback) Result(answer string, err error) { self <- userDec7Send{answer, err} }

// Sends one message built in the phone's composer, as a follow-up on the conversation where entry names one.
func (self *userFlSupporter) userDec7Compose(ctx context.Context, t testing.TB, entry, text string, change func(*sdk.SidecarSupportMessage)) *userHelpSendAnswer {
	t.Helper()
	message := self.phone.app.Support().NewMessage()
	message.SetText(text)
	message.SetEntry(entry)
	message.SetKind("bug")
	if change != nil {
		change(message)
	}
	result := make(userDec7SendCallback, 1)
	message.Send(result)
	select {
	case sent := <-result:
		answer := &userHelpSendAnswer{}
		if sent.err != nil {
			t.Fatalf("send %q from the composer: %v", text, sent.err)
		}
		if err := json.Unmarshal([]byte(sent.answer), answer); err != nil {
			t.Fatal(err)
		}
		return answer
	case <-ctx.Done():
		t.Fatalf("send %q from the composer: %v", text, ctx.Err())
	}
	return nil
}

// The message of answer once support holds it, under the notice's version.
func (self *userFlSupporter) awaitUserDec7(ctx context.Context, t testing.TB, answer *userHelpSendAnswer, text string, version uint32) *sidecartest.FakeSupportMessage {
	t.Helper()
	if answer.Result == nil || answer.Result.Outcome != sidecar.SupportOutcomeQueued || answer.Result.ApprovalId != nil {
		t.Fatalf("the person's own message %q did not go: %+v", text, answer)
	}
	ref := answer.Result.ClientRef
	awaitUserHelp(t, ctx, "the person's message at support", func() bool {
		_ = self.phone.client.Wake(ctx)
		return self.service.Message(ref) != nil
	})
	self.delivered++
	message := self.service.Message(ref)
	if message.Body.Text != text || !message.Body.Sender.Person || message.Body.Disclosure != version || message.Entry != userHelpEntry {
		t.Fatalf("support holds another message than %q under version %d: %+v", text, version, message.Body)
	}
	return message
}

// The conversation's entries in the member's own record, as record's device reads them now.
func userDec7Record(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, logId sidecar.Id) []*sidecar.RecordReadEntry {
	t.Helper()
	if err := record.Reader().Sync(ctx, logId); err != nil {
		t.Fatal(err)
	}
	entries, _ := record.Reader().EntriesOfKinds(logId, 0, sidecar.RecordKindSupportMessage)
	return entries
}

// How many of entries still open and say something of the conversation, by the texts they hold.
func userDec7Texts(t testing.TB, entries []*sidecar.RecordReadEntry) (openCount int, texts []string) {
	t.Helper()
	for _, entry := range entries {
		if entry.State != sidecar.RecordEntryLive || len(entry.Body) == 0 {
			continue
		}
		body := &protocol.SupportMessageBody{}
		if entry.BodyInvalid || proto.Unmarshal(entry.Body, body) != nil {
			t.Fatalf("a support entry of the record does not read: %+v", entry)
		}
		openCount++
		if body.Text != "" {
			texts = append(texts, body.Text)
		}
	}
	return openCount, texts
}

func userDec7Erasure(t testing.TB, call func() (string, error)) *sidecar.SupportRecordErasure {
	t.Helper()
	return userBot4Decode[sidecar.SupportRecordErasure](t, call)
}

// Tells the sdk where this process logs, as an app does at its start. The case's close has set the folder already and
// reads it at the end, so the log stays where it is: the sdk goes by the flag of an embedder that sets it.
func useUserDec7LogFolder(t testing.TB, folder string) {
	t.Helper()
	const name = "log_dir"
	previous := flag.Lookup(name)
	if previous == nil {
		t.Fatalf("the log has no %s flag", name)
	}
	value := previous.Value.String()
	if err := flag.Set(name, folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := flag.Set(name, value); err != nil {
			t.Errorf("put back the log's folder: %v", err)
		}
	})
	if used := sdk.GetLogDir(); used != folder {
		t.Fatalf("the sdk reads the logs in %q, not %q", used, folder)
	}
}

type userDec7Feedback struct {
	id   *sdk.Id
	done chan error
}

func (self *userDec7Feedback) Result(result *sdk.FeedbackSendResult, err error) {
	if err == nil && (result == nil || result.FeedbackId == nil) {
		err = errors.New("the feedback has no id")
	}
	if err == nil {
		self.id = result.FeedbackId
	}
	self.done <- err
}

type userDec7Upload chan error

func (self userDec7Upload) Result(result *sdk.UploadLogsResult, err error) {
	if err == nil && result != nil && result.Error != nil {
		err = errors.New(result.Error.Message)
	}
	self <- err
}

// Sends the feedback form with the device's logs, as the app does it: the feedback, and then the logs under its id.
func sendUserDec7Feedback(ctx context.Context, t testing.TB, device *sdk.DeviceLocal, networkId server.Id) {
	t.Helper()
	wait := func(what string, done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		case <-ctx.Done():
			t.Fatalf("%s: %v", what, ctx.Err())
		}
	}
	feedback := &userDec7Feedback{done: make(chan error, 1)}
	device.GetApi().SendFeedback(&sdk.FeedbackSendArgs{Needs: &sdk.FeedbackSendNeeds{Other: dec7Feedback}}, feedback)
	wait("send the feedback form", feedback.done)
	feedbackId, err := server.ParseId(feedback.id.String())
	if err != nil {
		t.Fatal(err)
	}
	if model.FeedbackLogUploaded(ctx, networkId, feedbackId) {
		t.Fatal("the feedback has logs before the person attached any")
	}
	upload := make(userDec7Upload, 1)
	if err := device.UploadLogs(feedback.id.String(), upload); err != nil {
		t.Fatalf("attach the device's logs to the feedback: %v", err)
	}
	wait("attach the device's logs to the feedback", upload)
	if !model.FeedbackLogUploaded(ctx, networkId, feedbackId) {
		t.Fatal("the feedback did not take the device's logs")
	}
}

// DEC-7.
func TestE2eUserDec7(t *testing.T) {
	qualification := qualifyUserReview(t, "DEC-7", 2)
	closing := newCaseClose(t, "DEC-7", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.Name = "dec-berths"
		settings.OwnerDeviceCount = 1
		settings.Tags = nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		ana := team.Owner.Devices()[0]
		teamRecord, err := team.RecordRepo(ana)
		if err != nil {
			t.Fatal(err)
		}
		teamRecordId := teamRecord.RepoId()
		if _, err := team.Grant(ctx, ana, teamRecordId, team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatalf("give Ana the Team record's ingester: %v", err)
		}
		person, err := world.NewPerson(ctx, "cleo-berths")
		if err != nil {
			t.Fatal(err)
		}
		invite, err := team.Invite(ctx, team.Owner, ana, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		member, err := team.Accept(ctx, person, invite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.AdmitMember(ctx, ana, member); err != nil {
			t.Fatal(err)
		}
		devices, err := team.AddMemberDevices(ctx, member, invite, 2)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.SaveAclPolicy(ctx, ana, `{"evidenceDefault":["device"],"compute":{"approvals":{"auto":true}}}`); err != nil {
			t.Fatal(err)
		}
		first, second := userDec7Notices()
		policy := newUserFlSupportPolicy(t, "user-dec-7", first)
		cleo := openUserFlSupporter(t, ctx, world, policy, devices[0], devices[1])
		anaRecord, _ := userDayTeamRecord(ctx, t, ana)
		if _, err := worldKeysAwaitGeneration(ctx, ana, teamRecordId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		screens := closing.Screens()

		// 1. Cleo reads and accepts the first version, and her message and her agent's go under it.
		if answer := cleo.userDec7Compose(ctx, t, "", dec7First, nil); answer.Refusal != sidecar.SupportRefusalDisclosureRequired {
			t.Fatalf("the phone sent before the notice was accepted: %+v", answer)
		}
		cleo.requireUserDec7Notice(t, first, 0, false)
		cleo.acknowledge(t, ctx, first.summary)
		messages := []*sidecartest.FakeSupportMessage{
			cleo.awaitUserDec7(ctx, t, cleo.userDec7Compose(ctx, t, "", dec7First, nil), dec7First, 1),
		}
		sent, err := cleo.send(t, ctx, cleo.laptop, dec7Agent)
		if err != nil || sent.ApprovalId != nil {
			t.Fatalf("her agent's message under the first version: %+v, %v", sent, err)
		}
		cleo.awaitDelivery(t, ctx, sent.ClientRef, dec7Agent, sidecar.SupportTierAgent, sidecar.SupportApprovedNone)
		messages = append(messages, cleo.service.Message(sent.ClientRef))

		// The signers publish the second version. The phone last showed the first, so a tap there accepts nothing new.
		policy.publish(t, second)
		refuse := func(when string) {
			t.Helper()
			if answer := cleo.userDec7Compose(ctx, t, userHelpEntry, dec7Second, nil); answer.Refusal != sidecar.SupportRefusalDisclosureRequired {
				t.Fatalf("%s the phone's next message answered %+v", when, answer)
			}
			cleo.requireRefused(t, ctx, cleo.laptop, when, sidecar.SupportRefusalDisclosureRequired)
		}
		refuse("before the second version was shown")
		if err := cleo.phone.app.AckDisclosure(sidecar.SupportDisclosureId); err == nil {
			t.Error("a tap on the first version's text was taken for the second")
		}
		refuse("after a tap on the first version's text")
		notice := cleo.requireUserDec7Notice(t, second, 1, false)
		// with a company on the signed list the notice names it once, with the days it keeps what it reads (owner decision
		// 1420), and its other words stay generic about the model's provider
		if !strings.Contains(notice, dec7DailyReview) || !strings.Contains(notice, dec7ModelReads) ||
			strings.Count(notice, dec7Company) != 1 || !strings.Contains(notice, second.companyLine()) {
			t.Errorf("the second version reads %q", notice)
		}
		screens.Showed("Cleo's phone", "the second notice", notice)
		screens.Says("Cleo's phone", "the second notice", dec7DailyReview, dec7ModelReads)
		if line, err := policy.store.SupportLine(); err != nil || len(line.Subprocessors) != 1 || line.Subprocessors[0].Name != dec7Company {
			t.Errorf("the signed list does not name %s, which the notice names: %+v, %v", dec7Company, line, err)
		}
		refuse("with the second version shown and not accepted")
		// evs takes her yes to the second version and the phone hears nothing of it: she is not asked again. The yes is her
		// phone's push to her vault; another device's push must not take the fault in its place.
		accepted := qualification.disturb(t, world, userLostPushBy(cleo.phone.device.Sidecar().Identity().ClientId, cleo.vault))
		cleo.acknowledge(t, ctx, second.summary)
		accepted()
		cleo.requireUserDec7Notice(t, second, 2, true)
		messages = append(messages, cleo.awaitUserDec7(ctx, t, cleo.userDec7Compose(ctx, t, userHelpEntry, dec7Second, nil), dec7Second, 2))

		// 2. Her phone's own logs, as the app zips them for the feedback form. No composer takes them, under any name.
		useUserDec7LogFolder(t, closing.logDir)
		glog.Info(dec7DeviceLine)
		logs := t.TempDir()
		archive := filepath.Join(logs, "logs.zip")
		exported, err := sdk.ExportUploadLogs(archive)
		if err != nil || exported == nil || exported.FileCount == 0 {
			t.Fatalf("zip the phone's logs: %+v, %v", exported, err)
		}
		data, err := os.ReadFile(archive)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"logs.zip", "logs.txt", "logs.png"} {
			answer := cleo.userDec7Compose(ctx, t, userHelpEntry, dec7Archive, func(message *sdk.SidecarSupportMessage) {
				if err := message.SetFileRoot(logs); err != nil {
					t.Fatal(err)
				}
				if err := message.AddFile(name, "logs.zip"); err != nil {
					t.Fatal(err)
				}
			})
			if answer.Result != nil || answer.Refusal != sidecar.SupportRefusalFileRefused {
				t.Errorf("the composer took the phone's logs as %s: %+v", name, answer)
			}
			request, err := json.Marshal(map[string]any{"text": dec7Archive, "entry": userHelpEntry, "files": []map[string]any{{"name": name, "data": data}}})
			if err != nil {
				t.Fatal(err)
			}
			whole := userBot4Decode[userHelpSendAnswer](t, func() (string, error) { return cleo.phone.app.Support().Send(string(request)) })
			if whole.Result != nil || whole.Refusal != sidecar.SupportRefusalFileRefused {
				t.Errorf("a whole request took the phone's logs as %s: %+v", name, whole)
			}
		}
		cleo.requireDelivered(t, "after her phone's logs were refused")
		// the log the composer does attach is sidecar's own, of codes alone
		attached := cleo.awaitUserDec7(ctx, t, cleo.userDec7Compose(ctx, t, userHelpEntry, dec7Logs, func(message *sdk.SidecarSupportMessage) { message.SetLogs(true) }), dec7Logs, 2)
		messages = append(messages, attached)
		awaitUserHelp(t, ctx, "the support log at support", func() bool {
			_ = cleo.phone.client.Wake(ctx)
			return len(cleo.service.Attachments()) != 0
		})
		attachments := cleo.service.Attachments()
		if len(attachments) != 1 || attachments[0].Key != attached.ClientRef+"-0" {
			t.Fatalf("support keeps %d attachments, not the support log alone", len(attachments))
		}
		bundle, err := sidecar.SupportLogBundleOpen(attachments[0].Data, cleo.phone.client.Settings().BundleMaxByteCount)
		if err != nil {
			t.Fatalf("the attached log is no support log: %v", err)
		}
		if raw, err := json.Marshal(bundle); err != nil || bytes.Contains(raw, []byte("192.0.2.77")) || bytes.Contains(raw, []byte("harbor-nine")) {
			t.Fatalf("the support log holds a line of the device's own: %v", err)
		}
		// the feedback form takes them
		phone := signInUserSdkDevice(ctx, t, space, strings.TrimPrefix(member.Root, "Bearer "))
		defer func() {
			closeCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
			defer stop()
			if err := phone.CloseAndWait(closeCtx); err != nil {
				t.Errorf("close Cleo's signed-in phone: %v", err)
			}
		}()
		sendUserDec7Feedback(ctx, t, phone, team.NetworkId)
		if len(cleo.service.Attachments()) != 1 {
			t.Error("the feedback form's logs reached support")
		}
		cleo.requireDelivered(t, "after the feedback form took the logs")

		// 3. She deletes the conversation. Support holds nothing of it, and her own record is as it was.
		support := cleo.phone.app.Support()
		shown, err := support.Conversation("")
		if err != nil {
			t.Fatal(err)
		}
		screens.Showed("Cleo's phone", "the conversation", shown)
		screens.Says("Cleo's phone", "the conversation", dec7First, dec7Agent, dec7Second, dec7Logs)
		if raw, err := support.EraseRecord(userHelpEntry); err == nil {
			t.Fatalf("the record was erased with the conversation still open: %s", raw)
		}
		for _, record := range []*sidecar.SidecarRecord{cleo.writer, cleo.phoneRecord} {
			if err := flushCaseRecord(ctx, record); err != nil {
				t.Fatal(err)
			}
		}
		if err := support.Delete(userHelpEntry); err != nil {
			t.Fatalf("delete the conversation: %v", err)
		}
		if left := cleo.service.Messages(); len(left) != 0 || len(cleo.service.Attachments()) != 0 {
			t.Fatalf("support still holds %d messages of a deleted conversation", len(left))
		}
		before := userDec7Record(ctx, t, cleo.phoneRecord, cleo.vault)
		liveCount, texts := userDec7Texts(t, before)
		for _, text := range []string{dec7First, dec7Agent, dec7Second, dec7Logs} {
			if !slices.Contains(texts, text) {
				t.Errorf("the deletion took %q from the member's record", text)
			}
		}
		ingest := func() []*sidecar.RecordReadEntry {
			t.Helper()
			if err := ana.Follower().Client().CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			if err := anaRecord.Ingester().Ingest(ctx, teamRecordId); err != nil {
				t.Fatalf("read the member's deposits: %v", err)
			}
			if err := flushCaseRecord(ctx, anaRecord); err != nil {
				t.Fatal(err)
			}
			return userDec7Record(ctx, t, anaRecord, teamRecordId)
		}
		rows := ingest()
		rowCount, rowTexts := userDec7Texts(t, rows)
		if rowCount == 0 || len(rowTexts) != 0 {
			t.Fatalf("the Team's record holds %d rows of the conversation, with the texts %q", rowCount, rowTexts)
		}

		// The erasure is a second act: not confirmed it does nothing, and confirmed it says how far it has gone.
		eraser, err := cleo.phone.client.RecordEraser(cleo.phone.device.Sidecar().Record)
		if err != nil {
			t.Fatal(err)
		}
		for _, args := range []*sidecar.SupportEraseRecordArgs{{Entry: userHelpEntry}, {Entry: userHelpEntry, Confirmed: true, HarnessAncestor: true}} {
			if _, err := eraser.Erase(ctx, args); !errors.Is(err, sidecar.ErrRecordEraseUnconfirmed) {
				t.Errorf("an erasure no person confirmed answered %v", err)
			}
		}
		if count, _ := userDec7Texts(t, userDec7Record(ctx, t, cleo.phoneRecord, cleo.vault)); count != liveCount {
			t.Fatalf("a refused erasure left %d of %d entries", count, liveCount)
		}
		// the first piece of the erasure is done and the phone hears nothing of it: the erasure goes on to its end
		erased := qualification.disturb(t, world, sidecart3.T3ApiFault{
			Service: WorldBlockEvs, Method: http.MethodPost, PathPrefix: "/evs/v1/repos/" + sidecar.EvsKeyId(cleo.vault) + "/slots/delete", Count: 1,
		})
		erasure := userDec7Erasure(t, func() (string, error) { return support.EraseRecord(userHelpEntry) })
		if erasure.EntryCount != liveCount || erasure.LogId != cleo.vault || !erasure.TeamKeepsRow || erasure.UnreadCount != 0 {
			t.Fatalf("the erasure of %d entries answered %+v", liveCount, erasure)
		}
		awaitUserHelp(t, ctx, "the erasure's end on the phone", func() bool {
			erasure = userDec7Erasure(t, func() (string, error) { return support.EraseRecordProgress(erasure.ErasureId.String()) })
			return erasure.State == sidecar.SupportEraseStateDone
		})
		erased()
		if erasure.ErasedCount != erasure.EntryCount || !erasure.TeamKeepsRow || erasure.Error != "" {
			t.Errorf("the finished erasure says %+v", erasure)
		}
		screens.Showed("Cleo's phone", "the erasure", userBot4Json(t, erasure))
		screens.Says("Cleo's phone", "the erasure", `"state":"done"`, `"team_keeps_row":true`)
		for name, record := range map[string]*sidecar.SidecarRecord{"phone": cleo.phoneRecord, "laptop": cleo.writer} {
			if count, texts := userDec7Texts(t, userDec7Record(ctx, t, record, cleo.vault)); count != 0 {
				t.Errorf("after the erasure her %s still reads %d entries, with %q", name, count, texts)
			}
		}

		// The Team's rows stand as they were. Cleo cannot erase one, and Ana, who administers the Team, can.
		kept := ingest()
		if count, _ := userDec7Texts(t, kept); count != rowCount {
			t.Errorf("the member's erasure left the Team %d of its %d rows", count, rowCount)
		}
		rowId := rows[0].EntryId
		if _, err := cleo.writer.Eraser().Erase(ctx, &sidecar.RecordEraseArgs{
			LogId: teamRecordId, EntryIds: []sidecar.Id{rowId}, Reason: sidecar.RecordErasureReasonPerson, Confirmed: true,
		}); err == nil {
			t.Error("a member erased the Team's row")
		}
		eraseUserVaultEntry(t, ctx, anaRecord, teamRecordId, rowId)
		if count, _ := userDec7Texts(t, userDec7Record(ctx, t, anaRecord, teamRecordId)); count != rowCount-1 {
			t.Errorf("after Ana erased one row the Team reads %d of %d", count, rowCount)
		}
		if err := cleo.service.Party().Check(); err != nil {
			t.Error(err)
		}

		capture := world.T3().Net().Capture()
		for kind, text := range map[string]string{"first message": dec7First, "agent's message": dec7Agent, "second message": dec7Second, "message with a log": dec7Logs} {
			closing.Plant(capture, kind, text)
		}
		effects := closing.Effects()
		for _, message := range messages {
			effects.Did(dec7MessageEffect, message.ClientRef)
			effects.Undid(dec7MessageEffect, message.ClientRef)
		}
		effects.Read(dec7MessageEffect, func(context.Context) ([]string, error) {
			refs := []string{}
			for _, message := range cleo.service.Messages() {
				refs = append(refs, message.ClientRef)
			}
			return refs, nil
		})
		deviceName := func(device *sidecart3.T3Device) sidecar.Id { return device.Sidecar().Identity().SidecarId }
		closing.expect(&caseNetwork{
			network: team.T3Network, client: ana.Follower().Client(),
			deviceNames: map[sidecar.Id]string{deviceName(ana): "Ana's laptop", deviceName(devices[0]): "Cleo's laptop", deviceName(devices[1]): "Cleo's phone"},
			draws:       map[string]int64{sidecar.QuotaMeterEvs: 1},
			// Cleo's first device admits her second. Her laptop made the vault, so her phone becomes an admin of it with the
			// first erasure she confirms there (RECORD.md section 8); Ana made the Team's record and is one already.
			statements: []string{
				"repo_create(directory) by Ana's laptop", "repo_grant by Ana's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop", "sidecar_admit by Cleo's laptop", "repo_create(vault) by Cleo's laptop",
				"repo_admin by Cleo's phone",
			},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

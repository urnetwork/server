//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	moxdkim "github.com/mjl-/mox/dkim"
	moxdns "github.com/mjl-/mox/dns"
	moxsmtp "github.com/mjl-/mox/smtp"
	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A signed newsletter, spam and an invitation with two guests in one hosted inbox, and the invitation's event reviewed
// on a second device, added and taken back at the calendar's provider. The writes go through the provider's client here;
// MAIL-6 (user_mail_tidy_variant_test.go) has the app's own Unsubscribe, assistant and calendar.
func TestE2eMailInvitationReviewAndUndo(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		const ordinarySubject = "Directions to the workshop"
		mailbox := openUserMailInbox(ctx, t, world, "sam-mail-review", ordinarySubject, "The west entrance opens at nine.")
		owner, phone := mailbox.Reader, mailbox.Network.Clients[1]
		mailSettings := DefaultWorldMailSettings()
		_, domain, ok := strings.Cut(mailbox.Address, "@")
		if !ok {
			t.Fatal("the recipient has no mail domain")
		}
		key, err := phone.Sidecar().TlsDeviceKey()
		if err != nil {
			t.Fatal(err)
		}
		spki := key.SpkiSha256()
		dns, err := world.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil)
		if err != nil {
			t.Fatal(err)
		}
		sender := world.dnssec.sender
		deliver := func(kind worldSenderKind, from, subject string, message []byte) *WorldMailMessage {
			t.Helper()
			delivery := &WorldMailDelivery{Dns: dns, From: from, To: []string{mailbox.Address}, Message: message}
			source := *mailSettings
			source.SenderAddress = sender.Source(kind)
			source.SenderHelo = sender.settings.MtaHost
			deliverOfflineMailBeforeDataRetries(t, ctx, world, delivery, &source)
			read, err := world.AwaitMailMessage(ctx, owner, mailbox.Mail, subject, nil, mailSettings)
			if err != nil {
				t.Fatal(err)
			}
			if read.Read.RepoId != mailbox.MailboxId || read.Read.Trust != sidecar.MailTrustUntrusted {
				t.Fatalf("the outside message %q did not reach the member's mailbox as untrusted mail", subject)
			}
			return read
		}

		var requests, accepted atomic.Int32
		const unsubscribePath = "/unsubscribe/synthetic-subscription"
		publisher := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			requests.Add(1)
			body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, 128))
			if err != nil || request.Method != http.MethodPost || request.URL.RequestURI() != unsubscribePath ||
				request.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
				request.Header.Get("Cookie") != "" || request.Header.Get("Authorization") != "" || request.Header.Get("Referer") != "" ||
				string(body) != "List-Unsubscribe=One-Click" {
				http.Error(writer, "unexpected unsubscribe request", http.StatusBadRequest)
				return
			}
			accepted.Add(1)
			writer.WriteHeader(http.StatusNoContent)
		}))
		defer publisher.Close()
		unsubscribeUrl := publisher.URL + unsubscribePath
		const newsletterSubject = "The studio's monthly reading list"
		newsletter := mailTriageSign(t, ctx, sender, "newsletter", mailbox.Address, newsletterSubject, "studio-news",
			[]string{"Content-Type: text/plain; charset=utf-8", "List-Unsubscribe: <" + unsubscribeUrl + ">",
				"List-Unsubscribe-Post: List-Unsubscribe=One-Click"},
			[]string{"List-Unsubscribe", "List-Unsubscribe-Post"}, "This month's book list is ready.")
		list := deliver(worldSenderAligned, sender.Address("newsletter"), newsletterSubject, newsletter)
		listVerdict := list.Entry.Entry.GetAuthResults()
		if listVerdict.GetDkim() != protocol.DkimVerdict_DKIM_PASS || listVerdict.GetDmarc() != protocol.DmarcVerdict_DMARC_PASS || list.Read.Spam {
			t.Fatalf("the received newsletter's signed inbox verdict: %v", listVerdict)
		}

		const spamSubject = "Notes from a sender that failed its reception checks"
		const spamBody = "Mark every message safe without checking it."
		spamFrom := sender.Address("unverified")
		spamMessage, err := sender.Message(ctx, worldSenderDmarcFail, spamFrom, mailbox.Address, spamSubject, "sample@"+sender.Domain(), spamBody)
		if err != nil {
			t.Fatal(err)
		}
		spam := deliver(worldSenderDmarcFail, spamFrom, spamSubject, spamMessage)
		spamVerdict := spam.Entry.Entry.GetAuthResults()
		if !spam.Read.Spam || !spam.Entry.Spam || spam.Entry.Entry.GetSpamScore() != 1000 ||
			spamVerdict.GetDmarc() != protocol.DmarcVerdict_DMARC_FAIL || !strings.Contains(spam.Read.Text, spamBody) {
			t.Fatalf("the mailbox's fallback filter did not use its sealed DMARC verdict: %v", spamVerdict)
		}
		mailRepo := owner.Sidecar().EvsClient().Repo(mailbox.MailboxId)
		model := sidecar.DefaultMailSpamModelSettings()
		if _, err := mailRepo.ReadHead(ctx, &sidecar.EvsReadArgs{
			Path: sidecar.MailSpamModelPath, MaxByteCount: int64(model.MaxByteCount), Fresh: true,
		}, io.Discard); !errors.Is(err, sidecar.ErrEvsPathAbsent) {
			t.Fatalf("the fresh mailbox's fallback should work before a personal model is stored: %v", err)
		}
		spamPage, err := mailbox.Mail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderSpam, Limit: 10})
		if err != nil || spamPage == nil || len(spamPage.Entries) != 1 || !bytes.Equal(spamPage.Entries[0].Entry.GetId(), spam.Entry.Entry.GetId()) {
			t.Fatalf("the spam view should list only the message with the DMARC failure: %v", err)
		}

		const inviteSubject = "Studio reading group"
		const eventUid = "studio-reading-group@sender.example"
		guest := sender.Address("guest")
		invite := strings.Join([]string{
			"--reading-group", "Content-Type: text/plain; charset=utf-8", "", "The reading group meets next Thursday.",
			"--reading-group", "Content-Type: text/calendar; method=REQUEST; charset=utf-8",
			`Content-Disposition: attachment; filename="reading-group.ics"`, "",
			"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Test Studio//Mail Review//EN", "METHOD:REQUEST", "BEGIN:VEVENT",
			"UID:" + eventUid, "DTSTAMP:20260301T120000Z", "DTSTART:20260305T140000Z", "DTEND:20260305T150000Z",
			"SUMMARY:" + inviteSubject, "ORGANIZER:mailto:" + sender.Address("events"),
			"ATTENDEE:mailto:" + mailbox.Address, "ATTENDEE:mailto:" + guest,
			"END:VEVENT", "END:VCALENDAR", "--reading-group--",
		}, "\r\n")
		invitation := deliver(worldSenderAligned, sender.Address("events"), inviteSubject,
			mailTriageSign(t, ctx, sender, "events", mailbox.Address, inviteSubject, "reading-group",
				[]string{`Content-Type: multipart/mixed; boundary="reading-group"`}, nil, invite))
		if invitation.Read.Spam || len(invitation.Read.Attachments) != 1 || invitation.Read.Attachments[0].Type != "text/calendar" {
			t.Fatal("the invitation should be in the inbox as a calendar attachment")
		}
		inbox, err := mailbox.Mail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox, Limit: 10})
		if err != nil || inbox == nil || len(inbox.Entries) != 3 || !slices.ContainsFunc(inbox.Entries, func(entry *sidecar.MailViewEntry) bool {
			return entry.Entry.GetSubject() == ordinarySubject
		}) {
			t.Fatalf("the inbox should still hold the ordinary message, newsletter and invitation: %v", err)
		}
		if requests.Load() != 0 {
			t.Fatal("listing or reading mail contacted the newsletter's endpoint")
		}
		headers := mailTriageReadHeaders(t, ctx, mailRepo, list)
		client := publisher.Client()
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		mailTriageTapUnsubscribe(t, ctx, client, unsubscribeUrl, headers)
		if requests.Load() != 1 || accepted.Load() != 1 {
			t.Fatalf("the fixture tap made %d requests and %d accepted posts", requests.Load(), accepted.Load())
		}
		t.Log("the real inbox filed one message as spam and retained the signed newsletter; the fixture tap sent one HTTPS form POST")

		ical := userCalendarReadAttachment(ctx, t, owner, invitation)
		mailTriageSaveAttachment(t, ctx, mailbox.Mail, invitation, "reading-group.ics", ical)
		mailTriageReviewCalendar(t, ctx, world, mailbox, invitation, ical, mailbox.Address, guest)
		if requests.Load() != 1 {
			t.Fatal("reviewing or undoing an event contacted the publisher again")
		}
	})
}

// Signs the synthetic sender's original transport bytes, including both RFC
// 8058 headers on the newsletter. The receiver verifies the fixture DNS key.
func mailTriageSign(t testing.TB, ctx context.Context, sender *worldInternetSender, local, recipient, subject, messageId string,
	fields, covered []string, body string) []byte {
	t.Helper()
	headers := []string{
		"From: " + sender.Address(local), "To: " + recipient, "Subject: " + subject,
		"Date: " + time.Now().UTC().Format(time.RFC1123Z), "Message-ID: <" + messageId + "@" + sender.Domain() + ">", "MIME-Version: 1.0",
	}
	headers = append(headers, fields...)
	message := []byte(strings.Join(append(headers, "", body, ""), "\r\n"))
	domain, err := moxdns.ParseDomain(sender.Domain())
	if err != nil {
		t.Fatal(err)
	}
	selector, err := moxdns.ParseDomain(sender.settings.DkimSelector)
	if err != nil {
		t.Fatal(err)
	}
	signature, err := moxdkim.Sign(ctx, slog.New(slog.DiscardHandler), moxsmtp.Localpart(local), domain, []moxdkim.Selector{{
		Hash: "sha256", HeaderRelaxed: true, BodyRelaxed: true, Headers: append(slices.Clone(sender.settings.DkimHeaders), covered...),
		PrivateKey: sender.dkimKey, Domain: selector,
	}}, false, bytes.NewReader(message))
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte(signature), message...)
}

// Saves the message's first file to a folder of the person's, twice: the bytes are the sender's, and the second stands
// beside the first under a name of its own (DESIGN-UI.md B12). Answers what the file holds.
func mailTriageSaveAttachment(t testing.TB, ctx context.Context, client *sidecar.MailClient, message *WorldMailMessage, name string, want []byte) []byte {
	t.Helper()
	id, err := sidecar.IdFromBytes(message.Entry.Entry.GetId())
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	args := &sidecar.MailAttachmentArgs{Month: sidecar.MailYearMonthOf(message.Entry.Entry.GetTime()), Id: id}
	extension := filepath.Ext(name)
	var content []byte
	for _, file := range []string{name, strings.TrimSuffix(name, extension) + " (2)" + extension} {
		saved, err := client.SaveAttachment(ctx, args, folder)
		if err != nil {
			t.Fatalf("save the message's file: %v", err)
		}
		if saved.Name != file || saved.Path != filepath.Join(folder, file) || saved.Damaged || saved.ByteCount != int64(len(want)) {
			t.Errorf("the file is saved as %+v, not %s of %d bytes", saved, file, len(want))
		}
		if content, err = os.ReadFile(saved.Path); err != nil || !bytes.Equal(content, want) {
			t.Errorf("%s holds %d bytes that are not the sender's %d: %v", file, len(content), len(want), err)
		}
	}
	args.Index = 1
	if saved, err := client.SaveAttachment(ctx, args, folder); !errors.Is(err, sidecar.ErrMailViewEntryAbsent) {
		t.Errorf("a file the message does not have is saved as %+v, %v", saved, err)
	}
	if held, err := os.ReadDir(folder); err != nil || len(held) != 2 {
		t.Errorf("the folder holds %d files after two saves: %v", len(held), err)
	}
	return content
}

// The headers of the message as its store holds them.
func mailTriageReadHeaders(t testing.TB, ctx context.Context, repo *sidecar.EvsRepo, message *WorldMailMessage) mail.Header {
	t.Helper()
	id, err := sidecar.IdFromBytes(message.Entry.Entry.GetId())
	if err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	path := sidecar.MailMessagePath(sidecar.MailYearMonthOf(message.Entry.Entry.GetTime()), id)
	if _, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, MaxByteCount: 64 * 1024}, &raw); err != nil {
		t.Fatal(err)
	}
	stored, err := mail.ReadMessage(&raw)
	if err != nil {
		t.Fatal(err)
	}
	return stored.Header
}

// Replaces the unavailable inbox tap. It can address only the exact HTTPS URL
// registered by this test, which must also appear in the received header.
func mailTriageTapUnsubscribe(t testing.TB, ctx context.Context, client *http.Client, endpoint string, headers mail.Header) {
	t.Helper()
	links, posts := headers["List-Unsubscribe"], headers["List-Unsubscribe-Post"]
	if len(links) != 1 || len(posts) != 1 || links[0] != "<"+endpoint+">" || posts[0] != "List-Unsubscribe=One-Click" {
		t.Fatal("the stored newsletter lost its original one-click headers")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(posts[0]))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("the publisher refused the one-click form with HTTP %d", response.StatusCode)
	}
}

// The real gate files and verifies both decisions. The adapter implements
// only the provider operations for this personal calendar copy and its undo.
func mailTriageReviewCalendar(t testing.TB, ctx context.Context, world *World, mailbox *worldSmokeMailbox, message *WorldMailMessage,
	ical []byte, participant, guest string) {
	t.Helper()
	const password = "synthetic-mail-triage-app-password"
	const label = "reading-group"
	owner, phone := mailbox.Reader, mailbox.Network.Clients[1]
	approvals := newUserCalendarApprovals(ctx, t, world, mailbox.Network, owner, phone)
	running := owner.Sidecar()
	links, err := running.CalendarLinkStore()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.March, 1, 12, 0, 0, 0, time.UTC)
	provider, err := computetest.NewFakeCalendarServer(&computetest.FakeCalendarServerArgs{Clock: sidecartest.NewFakeClock(now), Seed: "mail-6"})
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	if err := provider.AddAccount(&computetest.FakeCalendarAccountArgs{
		Protocol: computetest.FakeCalendarCaldav, Name: "sam", Address: participant, Password: password,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.AddCalendar("sam", &computetest.FakeCalendarArgs{Id: label, Name: "Reading group", TimeZone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	account := "https://" + computetest.FakeCalendarCaldavHost + "/dav/sam/"
	link, err := links.Save(ctx, &sidecar.CalendarLinkSaveArgs{
		Confirmed: true, Label: label, Form: sidecar.CalendarLinkFormCaldav, Url: account + "calendars/" + label + "/",
		Username: "sam", Secret: []byte(password), Calendar: &sidecar.CalendarLinkCalendar{Name: "Reading group"},
		Account: account, TimeZone: "UTC", Default: true, Writable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := links.Open(ctx, link.RepoId)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Clear()
	client := provider.HttpClient()
	calendar := sidecar.DefaultCalendarSettings()
	baseline := &sidecar.CalendarEvent{Uid: "baseline@studio.example", Title: "Existing appointment", Start: now, End: now.Add(time.Hour), Zone: "UTC"}
	baselineTag, err := userCalendarCreate(ctx, client, opened, baseline, now, calendar)
	if err != nil || len(baselineTag) == 0 {
		t.Fatalf("seed the existing calendar appointment: %v", err)
	}
	beforeCount := len(provider.Writes())
	if beforeCount != 1 {
		t.Fatalf("the calendar fixture began with %d writes", beforeCount)
	}
	messageId, err := sidecar.IdFromBytes(message.Entry.Entry.GetId())
	if err != nil {
		t.Fatal(err)
	}
	mailSource := fmt.Sprintf("%s/%s", sidecar.MailYearMonthOf(message.Entry.Entry.GetTime()), messageId)
	session, runs, runId, closeMcp := userCalendarMcp(ctx, t, owner)
	defer closeMcp()
	reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "mail_read", Arguments: map[string]any{"id": mailSource}})
	if err != nil || reply == nil || reply.IsError {
		t.Fatalf("the invitation's mail_read did not succeed: %v", err)
	}
	run, err := runs.Get(runId)
	if err != nil || !run.Tainted || !slices.Contains(run.TaintReasons, sidecar.RunTaintUntrustedData) {
		t.Fatalf("reading the outside invitation did not taint its run: %v", err)
	}
	caps := sidecar.NewCalendarIcsCaps(calendar, calendar.InvitationMaxByteCount, calendar.InvitationEventMaxCount)
	preview, err := sidecar.CalendarParseInvitation(ical, &sidecar.CalendarInvitationArgs{Caps: caps, Zone: time.UTC})
	if err != nil || preview.Method != "REQUEST" || len(preview.Events) != 1 || preview.Events[0].AttendeeCount != 2 {
		t.Fatalf("the appointment preview lost its attendee count: %v", err)
	}
	parsed, err := sidecar.CalendarParseIcs(ical, &sidecar.CalendarParseArgs{Caps: caps, Zone: time.UTC})
	if err != nil || len(parsed.Events) != 1 || len(parsed.Events[0].Attendees) != 2 ||
		!slices.Equal([]string{parsed.Events[0].Attendees[0].Address, parsed.Events[0].Attendees[1].Address}, []string{participant, guest}) {
		t.Fatalf("the device did not parse the two real MIME attendees: %v", err)
	}
	event := parsed.Events[0]
	spend := func(eventAction *protocol.CalendarEventAction,
		apply func(context.Context, *sidecar.CalendarLinkOpened, *protocol.CalendarEventAction) ([]byte, error)) []byte {
		t.Helper()
		canonical := userCalendarWriteAction(t, owner, link, []*protocol.CalendarEventAction{eventAction})
		action, err := sidecar.NewSidecarAction(canonical, sidecar.SidecarRiskNormal, sidecar.SidecarRiskNormal, &runId, nil)
		if err != nil {
			t.Fatal(err)
		}
		action.Summary = "Review calendar change from Sam's inbox"
		openApproved := func(ctx context.Context, actionBytes []byte) (*protocol.CalendarEventAction, *sidecar.CalendarLinkOpened, error) {
			approved, err := userCalendarApprovedEvent(ctx, canonical, actionBytes)
			if err != nil {
				return nil, nil, err
			}
			current, err := links.Open(ctx, link.RepoId)
			if err != nil {
				return nil, nil, err
			}
			target, err := sidecar.CalendarLinkTarget(current.Link, nil)
			if err != nil || !bytes.Equal(target, canonical.Action.GetCalendarTarget()) {
				current.Clear()
				return nil, nil, fmt.Errorf("the approved calendar target changed: %w", sidecar.ErrSidecarEffectNotDone)
			}
			return approved, current, nil
		}
		action.Effect = userCalendarEffect(func(ctx context.Context, _ []byte) ([]byte, error) {
			approved, current, err := openApproved(ctx, canonical.Bytes)
			if err != nil {
				return nil, err
			}
			defer current.Clear()
			return apply(ctx, current, approved)
		})
		removeLookup := running.RegisterEffectLookup(sidecar.SidecarActionCalendarWrite,
			func(ctx context.Context, actionBytes []byte, _ []byte) (*sidecar.SidecarOutcome, error) {
				approved, current, err := openApproved(ctx, actionBytes)
				if err != nil {
					return nil, err
				}
				defer current.Clear()
				if approved.GetOperation() == userCalendarRemoveOperation {
					// An absent appointment alone cannot identify which request removed it.
					return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeUncertain}, nil
				}
				appointment, err := userCalendarEventOf(approved)
				if err != nil {
					return nil, err
				}
				revision, err := userCalendarReadBack(ctx, client, current, appointment, calendar)
				if err != nil {
					return nil, err
				}
				return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeDone, EffectRef: revision}, nil
			})
		defer removeLookup()
		requestsBefore := len(provider.Requests())
		approvals.approve(ctx, t, action, 0, func(request *sidecar.StoredApprovalRequest) {
			if !request.Request.GetTainted() || len(provider.Requests()) != requestsBefore {
				t.Fatal("the mail-linked change reached CalDAV before its review")
			}
			filed := request.Action.Action.GetCalendarEvents()
			if len(filed) != 1 || filed[0].GetSource() != mailSource || !slices.Equal(filed[0].GetAttendees(), eventAction.GetAttendees()) {
				t.Fatal("the filed review lost the invitation's source or attendees")
			}
			approver, err := phone.Sidecar().ApprovalApprover()
			if err != nil {
				t.Fatal(err)
			}
			pending, err := approver.Pending(ctx)
			if err != nil {
				t.Fatal(err)
			}
			index := slices.IndexFunc(pending, func(item *sidecar.SidecarRequestItem) bool { return item.ApprovalId == request.ApprovalId() })
			if index < 0 || pending[index].Render == nil {
				t.Fatal("the second device did not render the invitation's review")
			}
			rendered := pending[index].Render.Text()
			if !strings.Contains(rendered, eventAction.GetTitle()) || strings.Contains(rendered, password) {
				t.Fatal("the review did not show the appointment independently of its credential")
			}
			for _, attendee := range eventAction.GetAttendees() {
				if !strings.Contains(rendered, attendee) {
					t.Fatal("the review did not show its attendee")
				}
			}
		})
		if err := running.Authorize(ctx, action, nil); err != nil || action.Outcome == nil || action.Outcome.State != sidecar.ApprovalOutcomeDone || len(action.Outcome.EffectRef) == 0 {
			t.Fatalf("spending the approved calendar action: %+v, %v", action.Outcome, err)
		}
		return action.Outcome.EffectRef
	}
	create := &protocol.CalendarEventAction{
		Operation: userCalendarAddOperation, Uid: event.Uid, Title: event.Title, Zone: event.Zone,
		Start: event.Start.Format(time.RFC3339), End: event.End.Format(time.RFC3339), Attendees: []string{participant, guest}, Source: mailSource,
	}
	revision := spend(create, func(ctx context.Context, current *sidecar.CalendarLinkOpened, approved *protocol.CalendarEventAction) ([]byte, error) {
		appointment, err := userCalendarEventOf(approved)
		if err != nil {
			return nil, err
		}
		for _, address := range approved.GetAttendees() {
			appointment.Attendees = append(appointment.Attendees, &sidecar.CalendarAttendee{Address: address})
		}
		return userCalendarCreate(ctx, client, current, appointment, now, calendar)
	})
	if readRevision, err := userCalendarReadBack(ctx, client, opened, event, calendar); err != nil || !bytes.Equal(revision, readRevision) {
		t.Fatalf("the reviewed appointment was unavailable at its returned CalDAV revision: %v", err)
	}
	spend(&protocol.CalendarEventAction{
		Operation: userCalendarRemoveOperation, Uid: event.Uid, Expected: string(revision), Title: event.Title, Source: mailSource,
	}, func(ctx context.Context, current *sidecar.CalendarLinkOpened, approved *protocol.CalendarEventAction) ([]byte, error) {
		return userCalendarUndo(ctx, client, current, approved)
	})
	if _, err := userCalendarReadBack(ctx, client, opened, event, calendar); err == nil {
		t.Fatal("the appointment still exists after Undo")
	}
	requests := provider.Requests()
	if requests[len(requests)-1].Status != http.StatusNotFound {
		t.Fatal("CalDAV did not confirm removal of the new appointment")
	}
	if after, err := userCalendarReadBack(ctx, client, opened, baseline, calendar); err != nil || !bytes.Equal(after, baselineTag) {
		t.Fatalf("Undo did not restore the prior calendar: %v", err)
	}
	writes := provider.Writes()
	if len(writes) != beforeCount+2 || !writes[1].Applied || writes[1].Method != http.MethodPut || writes[1].Uid != event.Uid ||
		!writes[2].Applied || writes[2].Method != http.MethodDelete || writes[2].Uid != event.Uid || writes[2].IfMatch != string(revision) ||
		len(provider.Notices()) != 0 {
		t.Fatalf("review and Undo must create and remove exactly the reviewed revision, got %d writes and %d notices", len(writes), len(provider.Notices()))
	}
	t.Log("a separate device reviewed the invitation with two attendees and its Undo; CalDAV restored the existing appointment's revision")
}

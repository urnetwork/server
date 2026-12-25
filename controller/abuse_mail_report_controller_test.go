package controller

// A person's mail report (DEC-4, MAIL-6; §21.8's Burner's reports): the join over sidecartest's send log and keys, the
// case, complaint and halt over model's own tables, in a build with sidecar_pending. Names are .example and addresses
// RFC 5737's.

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The complaints of model's store, failing the inserts a test asks to fail.
type testMailReportComplaints struct {
	*model.SmtpEdgeStore
	failCount int
}

// See model.SmtpEdgeStore.
func (self *testMailReportComplaints) InsertComplaint(ctx context.Context, complaint *smtpedgeservice.SmtpComplaint) error {
	if 0 < self.failCount {
		self.failCount -= 1
		return errors.New("the store is away")
	}
	return self.SmtpEdgeStore.InsertComplaint(ctx, complaint)
}

// A Community network's one send in the edge's log, and the intake's join, complaints and ladder over it.
type testMailReportWorld struct {
	networkId  server.Id
	zone       string
	sendTime   time.Time
	xUrRef     string
	key        *sidecartest.SmtpDkimFixtureKey
	store      *model.SmtpEdgeStore
	complaints *testMailReportComplaints
	deps       *AbuseMailReportDeps
}

const (
	testMailReportMessageId  = "<planted-message@spam.example>"
	testMailReportSubject    = "planted-subject-of-the-person"
	testMailReportFeedbackId = "n:p:aaaaaaaaaaaaaaaa:urnetwork"
)

var testMailReportSendingAddress = netip.MustParseAddr("192.0.2.10")

// A new Community network with one message sent an hour ago, signed with its zone's key.
func newTestMailReportWorld(t testing.TB, ctx context.Context) *testMailReportWorld {
	t.Helper()
	networkId, zone := newTestAbuseIntakeNetwork(t, ctx)
	self := &testMailReportWorld{
		networkId: networkId,
		zone:      zone,
		sendTime:  server.NowUtc().Add(-time.Hour).Truncate(time.Second),
		key:       sidecartest.NewSmtpDkimFixtureEd25519Key("mail-report", "aaaaaaaaaaaaaaaaaaaaaaaaaa", zone),
		store:     model.NewSmtpEdgeStore(nil),
	}
	self.complaints = &testMailReportComplaints{SmtpEdgeStore: self.store}
	settings := smtpedgeservice.DefaultSmtpEdgeSettings()
	settings.Root = testAbuseIntakeRoot
	settings.ReportHostName = "report.example"
	settings.SendingAddresses = []smtpedgeservice.SmtpSendingAddress{{Address: testMailReportSendingAddress, HeloName: "o1.out.report.example"}}

	log := sidecartest.NewFakeSmtpEdgeStore(sidecar.RealClock{}, nil)
	log.PutDkimKey(self.key.StoredKey(sidecar.Id(networkId)))
	xUrRefKey := &smtpedgeservice.SmtpXUrRefKey{KeyId: 1, Key: bytes.Repeat([]byte{0x5a}, 32)}
	send := &smtpedgeservice.SmtpSendRecord{
		SendId:          bytes.Repeat([]byte{0xa1}, smtpedgeservice.SmtpSendIdByteCount),
		NetworkId:       sidecar.Id(networkId),
		ClientId:        sidecar.NewId(),
		SendingAddress:  testMailReportSendingAddress,
		RecipientDomain: "reporter.root.example",
		StartTime:       self.sendTime,
		EndTime:         self.sendTime.Add(30 * time.Second),
		MessageIdHash:   smtpedgeservice.SmtpMessageIdHash(testMailReportMessageId),
		XUrRefKeyId:     xUrRefKey.KeyId,
		RecipientCount:  1,
		Result:          "sent",
	}
	if err := log.InsertSends(ctx, []*smtpedgeservice.SmtpSendRecord{send}); err != nil {
		t.Fatal(err)
	}
	xUrRef, err := smtpedgeservice.IssueSmtpXUrRef(xUrRefKey, send.SendId, send.NetworkId, smtpedgeservice.SmtpXUrRefDay(self.sendTime))
	if err != nil {
		t.Fatal(err)
	}
	self.xUrRef = xUrRef
	join, err := smtpedgeservice.NewSmtpAttribution(log, log, settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	quota := sidecartest.NewFakeQuota(sidecar.RealClock{}, nil, nil)
	quota.SetLimits(connect.Id(networkId), &sidecar.QuotaLimits{Tier: "free", Limits: map[string]int64{}})
	ladder, err := smtpedgeservice.NewSmtpHaltLadder(&sidecar.ServiceHost{
		Metrics: sidecartest.NewFakeMetrics(nil),
		Quota:   quota,
		Clock:   sidecar.RealClock{},
	}, &smtpedgeservice.SmtpHaltLadderDeps{
		Store:   self.store,
		Lookups: self.store,
		Halts:   self.store,
		Sink:    sidecartest.NewFakeSmtpAbuseSink(),
	}, settings)
	if err != nil {
		t.Fatal(err)
	}
	self.deps = &AbuseMailReportDeps{Join: join, Complaints: self.complaints, Ladder: ladder}
	return self
}

// The header block of the message as the person's device keeps it, signed by the sending network unless unsigned.
func (self *testMailReportWorld) headers(t testing.TB, signed bool) []byte {
	t.Helper()
	message := (&sidecartest.SmtpFixtureMessage{
		FromDomain: self.zone,
		MessageId:  testMailReportMessageId,
		XUrRef:     self.xUrRef,
		FeedbackId: testMailReportFeedbackId,
		Subject:    testMailReportSubject,
		Body:       "a body\n",
		Date:       self.sendTime,
		ExtraFields: []string{
			"Received: from o1.out.report.example ([" + testMailReportSendingAddress.String() + "]) by mx.reporter.root.example; " + self.sendTime.Add(time.Minute).Format(time.RFC1123Z),
		},
	}).Bytes()
	if signed {
		message = sidecartest.SignSmtpDkimFixture(message, self.key, &sidecartest.SmtpDkimFixtureOptions{
			HeaderRelaxed: true,
			BodyRelaxed:   true,
			Headers:       []string{"from", "to", "subject", "date", "message-id", "x-ur-ref", "feedback-id"},
		})
	}
	headerBlock, _, found := bytes.Cut(message, []byte("\r\n\r\n"))
	if !found {
		t.Fatal("the message has no header block")
	}
	return append(bytes.Clone(headerBlock), "\r\n\r\n"...)
}

// Every row the reported network has in table, as text.
func (self *testMailReportWorld) rows(t testing.TB, ctx context.Context, table string) []string {
	t.Helper()
	rows := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT row_to_json(stored)::text FROM `+table+` stored WHERE network_id = $1`, self.networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var row string
				server.Raise(result.Scan(&row))
				rows = append(rows, row)
			}
		})
	})
	return rows
}

// A signed report opens a case of class burner keyed by the Message-ID's hash, keeps one complaint with no reporter,
// and halts a Community network as a loop's would. Nothing kept names the person, their address, the subject, the
// route or the send, the reported network reads none of it, and the same message again changes nothing.
func TestAcceptAbuseMailReportOpensACaseThatNamesNoReporter(t *testing.T) {
	if !server.SidecarMg5Linked() || !server.SidecarMg9Linked() {
		t.Skip("MG5 and MG9 are not linked: this case runs with -tags sidecar_pending")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		newTestAbuseIntake(t)
		world := newTestMailReportWorld(t, ctx)

		result, err := AcceptAbuseMailReport(ctx, world.headers(t, true), world.deps)
		if err != nil {
			t.Fatal(err)
		}
		if !result.Joined || !result.Opened || result.Signal != model.AbuseSignalMailJoinHigh || len(result.Actions) != 0 {
			t.Fatalf("result %+v", result)
		}
		cases := world.rows(t, ctx, "abuse_case")
		if len(cases) != 1 {
			t.Fatalf("%d cases, want one", len(cases))
		}
		hash := hex.EncodeToString(smtpedgeservice.SmtpMessageIdHash(testMailReportMessageId))
		for _, want := range []string{`"reporter_class":"burner"`, `"category":"spam"`, `"join_kind":"headers"`, `"join_key":"` + hash + `"`, `"target":"` + world.zone + `"`, `"target_kind":"sending_domain"`} {
			if !strings.Contains(cases[0], want) {
				t.Errorf("the case has no %s: %s", want, cases[0])
			}
		}
		complaints := world.rows(t, ctx, "smtp_complaint")
		if len(complaints) != 1 {
			t.Fatalf("%d complaints, want one", len(complaints))
		}
		for _, want := range []string{`"reporter":null`, `"x_ur_ref":null`, `"feedback_id":null`, `"sealed_report":null`, `"complaint_type":"abuse"`, `"join_result":"high"`} {
			if !strings.Contains(complaints[0], want) {
				t.Errorf("the complaint has no %s: %s", want, complaints[0])
			}
		}
		halts := world.rows(t, ctx, "smtp_halt")
		if len(halts) != 1 || !strings.Contains(halts[0], smtpedgeservice.SmtpHaltTriggerCommunityComplaint) {
			t.Fatalf("halts %v, want the Community rung's one", halts)
		}

		kept := testAbuseIntakeRowsText(t, ctx) + strings.Join(complaints, "\n") + strings.Join(halts, "\n")
		for _, planted := range []string{"recipient@receiver.example", "receiver.example", "reporter.root.example", "sender@", testMailReportSubject, testMailReportMessageId, "planted-message", testMailReportSendingAddress.String(), world.xUrRef, testMailReportFeedbackId} {
			if strings.Contains(kept, planted) {
				t.Errorf("%q of the headers was kept", planted)
			}
		}
		page, err := model.GetSmtpReportsPage(ctx, world.networkId, world.sendTime, "", model.DefaultSmtpApiSettings())
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Complaints) != 0 || page.Cursor != "" {
			t.Fatalf("the reported network reads %d complaints a person made of it", len(page.Complaints))
		}

		again, err := AcceptAbuseMailReport(ctx, world.headers(t, true), world.deps)
		if err != nil || !again.Joined || again.Opened {
			t.Fatalf("the same message again: %+v, %v", again, err)
		}
		if cases, complaints, halts := len(world.rows(t, ctx, "abuse_case")), len(world.rows(t, ctx, "smtp_complaint")), len(world.rows(t, ctx, "smtp_halt")); cases != 1 || complaints != 1 || halts != 1 {
			t.Fatalf("the same message again left %d cases, %d complaints and %d halts", cases, complaints, halts)
		}
	})
}

// Headers with no signature of the sending network's leave no row, whatever else in them is true.
func TestAcceptAbuseMailReportUnsignedLeavesNoRow(t *testing.T) {
	if !server.SidecarMg5Linked() || !server.SidecarMg9Linked() {
		t.Skip("MG5 and MG9 are not linked: this case runs with -tags sidecar_pending")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		newTestAbuseIntake(t)
		world := newTestMailReportWorld(t, ctx)
		result, err := AcceptAbuseMailReport(ctx, world.headers(t, false), world.deps)
		if err != nil || result.Joined {
			t.Fatalf("%+v, %v", result, err)
		}
		for _, table := range []string{"abuse_case", "smtp_complaint", "smtp_halt"} {
			if rows := world.rows(t, ctx, table); len(rows) != 0 {
				t.Errorf("%s holds %v", table, rows)
			}
		}
	})
}

// A report whose complaint was not kept is an error its device sends again, and the second time it is taken whole:
// one case, one complaint and the halt.
func TestAcceptAbuseMailReportTakenWholeAfterAFailedStore(t *testing.T) {
	if !server.SidecarMg5Linked() || !server.SidecarMg9Linked() {
		t.Skip("MG5 and MG9 are not linked: this case runs with -tags sidecar_pending")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		newTestAbuseIntake(t)
		world := newTestMailReportWorld(t, ctx)
		world.complaints.failCount = 1
		if result, err := AcceptAbuseMailReport(ctx, world.headers(t, true), world.deps); err == nil {
			t.Fatalf("a complaint that was not kept answered %+v", result)
		}
		if halts := world.rows(t, ctx, "smtp_halt"); len(halts) != 0 {
			t.Fatalf("a complaint that was not kept halted: %v", halts)
		}
		if _, err := AcceptAbuseMailReport(ctx, world.headers(t, true), world.deps); err != nil {
			t.Fatal(err)
		}
		if cases, complaints, halts := len(world.rows(t, ctx, "abuse_case")), len(world.rows(t, ctx, "smtp_complaint")), len(world.rows(t, ctx, "smtp_halt")); cases != 1 || complaints != 1 || halts != 1 {
			t.Fatalf("%d cases, %d complaints and %d halts, want one of each", cases, complaints, halts)
		}
	})
}

// A binary that links no case or send log takes no report.
func TestAcceptAbuseMailReportUnlinked(t *testing.T) {
	if server.SidecarMg5Linked() && server.SidecarMg9Linked() {
		t.Skip("MG5 and MG9 are linked: this case runs without -tags sidecar_pending")
	}
	result, err := AcceptAbuseMailReport(context.Background(), []byte("From: a@b.example\r\n\r\n"), &AbuseMailReportDeps{})
	if !errors.Is(err, model.ErrAbuseUnlinked) || result != nil {
		t.Fatalf("%+v, %v", result, err)
	}
}

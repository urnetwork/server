package controller

// A person's mail report (DEC-4, MAIL-6; §21.8's Burner's reports): the join over sidecartest's send log and keys, the
// case, complaint and halt over model's own tables, in a build with sidecar_pending. Names are .example and addresses
// RFC 5737's.

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"maps"
	"net/netip"
	"slices"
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
	networkId server.Id
	zone      string
	// the burner label the message comes from, empty for the network's own name
	label      string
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
	fromDomain := self.zone
	if self.label != "" {
		fromDomain = self.label + "." + self.zone
	}
	message := (&sidecartest.SmtpFixtureMessage{
		FromDomain: fromDomain,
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

// The halt ladder of the intake, failing the events a test asks to fail, as api does when it ends between keeping a
// complaint and judging it.
type testMailReportLadder struct {
	ladder interface {
		Apply(ctx context.Context, event *smtpedgeservice.SmtpHaltEvent) ([]*smtpedgeservice.SmtpHalt, error)
	}
	failCount  int
	applyCount int
}

func (self *testMailReportLadder) Apply(ctx context.Context, event *smtpedgeservice.SmtpHaltEvent) ([]*smtpedgeservice.SmtpHalt, error) {
	self.applyCount += 1
	if 0 < self.failCount {
		self.failCount -= 1
		return nil, errors.New("the ladder is away")
	}
	return self.ladder.Apply(ctx, event)
}

// The reported network's complaints and halts, oldest first.
func (self *testMailReportWorld) kept(t testing.TB, ctx context.Context) (complaints []*smtpedgeservice.SmtpComplaint, halts []*smtpedgeservice.SmtpHalt) {
	t.Helper()
	complaints, err := self.store.FindComplaints(ctx, &smtpedgeservice.SmtpComplaintKey{NetworkId: sidecar.Id(self.networkId)})
	if err != nil {
		t.Fatal(err)
	}
	halts, err = model.FindSmtpHalts(ctx, self.networkId, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	return complaints, halts
}

// A report whose complaint was kept and never judged is an error its device sends again, and is judged then, as of its
// first arrival: one case, one complaint and the one halt, however often it is sent after.
func TestAcceptAbuseMailReportJudgesAKeptComplaintSentAgain(t *testing.T) {
	if !server.SidecarMg5Linked() || !server.SidecarMg9Linked() {
		t.Skip("MG5 and MG9 are not linked: this case runs with -tags sidecar_pending")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		newTestAbuseIntake(t)
		world := newTestMailReportWorld(t, ctx)
		ladder := &testMailReportLadder{ladder: world.deps.Ladder, failCount: 1}
		world.deps.Ladder = ladder

		if result, err := AcceptAbuseMailReport(ctx, world.headers(t, true), world.deps); err == nil {
			t.Fatalf("a complaint that was not judged answered %+v", result)
		}
		complaints, halts := world.kept(t, ctx)
		if len(complaints) != 1 || len(halts) != 0 {
			t.Fatalf("%d complaints and %d halts after a ladder that did not answer, want one and none", len(complaints), len(halts))
		}
		arrivalTime := complaints[0].ArrivalTime

		for range 2 {
			result, err := AcceptAbuseMailReport(ctx, world.headers(t, true), world.deps)
			if err != nil || !result.Joined || result.Opened {
				t.Fatalf("the report sent again: %+v, %v", result, err)
			}
			complaints, halts = world.kept(t, ctx)
			if len(complaints) != 1 || len(halts) != 1 {
				t.Fatalf("%d complaints and %d halts after the report was sent again, want one of each", len(complaints), len(halts))
			}
			if !halts[0].StartTime.Equal(arrivalTime) || halts[0].Trigger != smtpedgeservice.SmtpHaltTriggerCommunityComplaint {
				t.Fatalf("the halt %+v, want the Community rung's from the complaint's arrival at %s", halts[0], arrivalTime)
			}
		}
		if cases := world.rows(t, ctx, "abuse_case"); len(cases) != 1 {
			t.Fatalf("%d cases, want one", len(cases))
		}
		if ladder.applyCount != 2 {
			t.Fatalf("the ladder was asked %d times, want once for each time it was owed", ladder.applyCount)
		}
	})
}

// The same message reported once more begins no halt anew: not where the halt was lifted, whose row a lift takes and
// whose action §21 keeps, not where another halt held at the complaint's arrival and has ended since, and not once the
// complaint's own halt would have ended.
func TestAcceptAbuseMailReportSentAgainBeginsNoHaltAnew(t *testing.T) {
	requireAbuseMailTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		newTestAbuseIntake(t)
		settings := newTestAbuseMail(t)
		newTestAbuseDeps(t)
		world := newTestMailReportWorld(t, ctx)
		ladder := &testMailReportLadder{ladder: world.deps.Ladder}
		world.deps.Ladder = ladder
		again := func(where string) {
			t.Helper()
			ladder.applyCount = 0
			if result, err := AcceptAbuseMailReport(ctx, world.headers(t, true), world.deps); err != nil || !result.Joined {
				t.Fatalf("%s: %+v, %v", where, result, err)
			}
			if ladder.applyCount != 0 {
				t.Fatalf("%s: the complaint was judged again", where)
			}
		}
		arrive := func(at time.Time) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE smtp_complaint SET arrival_time = $2 WHERE network_id = $1`, world.networkId, at.UTC()))
			})
		}

		if _, err := AcceptAbuseMailReport(ctx, world.headers(t, true), world.deps); err != nil {
			t.Fatal(err)
		}
		_, halts := world.kept(t, ctx)
		if len(halts) != 1 {
			t.Fatalf("%d halts, want the report's one", len(halts))
		}
		if _, err := RecordAbuseSmtpHalt(ctx, halts[0], server.NowUtc(), settings, DefaultAbuseMailSettings()); err != nil {
			t.Fatal(err)
		}
		if err := model.DeleteSmtpHalt(ctx, server.Id(halts[0].HaltId)); err != nil {
			t.Fatal(err)
		}
		if lift, err := LiftAbuseSmtpHaltOnRecheck(ctx, world.networkId, server.Id(halts[0].HaltId)); err != nil || lift == nil {
			t.Fatalf("the lift %+v, %v", lift, err)
		}
		again("a lifted halt")

		// from here on nothing but the halts' rows and the complaint's age says that it was judged
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM abuse_action WHERE network_id = $1`, world.networkId))
		})
		now := server.NowUtc()
		arrive(now.Add(-20 * time.Hour))
		ended := testAbuseMailHalt(t, ctx, world.networkId, "", smtpedgeservice.SmtpHaltTriggerRecordCuts, now.Add(-30*time.Hour))
		again("a halt that held at the arrival and ended")
		if err := model.DeleteSmtpHalt(ctx, server.Id(ended.HaltId)); err != nil {
			t.Fatal(err)
		}
		arrive(now.Add(-smtpedgeservice.SmtpHaltDuration - time.Minute))
		again("a complaint of a day ago")
		if _, halts := world.kept(t, ctx); len(halts) != 0 {
			t.Fatalf("%d halts began anew", len(halts))
		}

		// the same complaint with none of the three is owed its judgment
		arrive(now.Add(-time.Hour))
		if _, err := AcceptAbuseMailReport(ctx, world.headers(t, true), world.deps); err != nil {
			t.Fatal(err)
		}
		if _, halts := world.kept(t, ctx); len(halts) != 1 {
			t.Fatalf("%d halts for a complaint that was never judged, want one", len(halts))
		}
	})
}

// A halt holds one burner label or the whole network, and a complaint sets what no halt holds yet. So one that was never
// judged is judged when it is sent again though another label was halted meanwhile, one whose ladder ended between its
// label's halt and the network's is finished, and a halt that had ended before it counts for nothing, however late it was
// recorded. What a review lifted then does not begin again.
func TestAcceptAbuseMailReportSentAgainSetsWhatNoHaltHolds(t *testing.T) {
	requireAbuseMailTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		newTestAbuseIntake(t)
		settings := newTestAbuseMail(t)
		newTestAbuseDeps(t)
		const own, other = "amber-1234", "birch-5678"
		for _, test := range []struct {
			name string
			// the label the message came from, empty for the network's own name
			label string
			// the labels halted since it was reported first, whether a review lifted its own label's again, and whether a halt
			// of the network that ended before is recorded
			halted []string
			lifted bool
			ended  bool
			// the scopes halted once it is sent again, the network's empty
			want []string
		}{
			{"another label halted since", own, []string{other}, false, false, []string{"", own, other}},
			{"its label halted, the network not yet", own, []string{own, other}, false, false, []string{"", own, other}},
			{"its label halted, and no other", own, []string{own}, false, false, []string{own}},
			{"its label's halt lifted, another label's holds", own, []string{own, other}, true, false, []string{other}},
			{"the network's own name, a label halted since", "", []string{other}, false, false, []string{"", other}},
			{"a halt that ended before, recorded since", "", nil, false, true, []string{""}},
		} {
			world := newTestMailReportWorld(t, ctx)
			world.label = test.label
			world.deps.Ladder = &testMailReportLadder{ladder: world.deps.Ladder, failCount: 1}
			if result, err := AcceptAbuseMailReport(ctx, world.headers(t, true), world.deps); err == nil {
				t.Fatalf("%s: a complaint that was not judged answered %+v", test.name, result)
			}
			complaints, _ := world.kept(t, ctx)
			if len(complaints) != 1 {
				t.Fatalf("%s: %d complaints, want one", test.name, len(complaints))
			}
			// a review lifts halt, whose action stays on record
			lift := func(halt *smtpedgeservice.SmtpHalt) {
				t.Helper()
				if err := model.DeleteSmtpHalt(ctx, server.Id(halt.HaltId)); err != nil {
					t.Fatal(err)
				}
				if lift, err := LiftAbuseSmtpHaltOnRecheck(ctx, world.networkId, server.Id(halt.HaltId)); err != nil || lift == nil {
					t.Fatalf("%s: the lift %+v, %v", test.name, lift, err)
				}
			}
			for _, label := range test.halted {
				// with its action, as the pass records each halt soon after it began
				halt := testAbuseMailHalt(t, ctx, world.networkId, label, smtpedgeservice.SmtpHaltTriggerLabelComplaint, complaints[0].ArrivalTime)
				if _, err := RecordAbuseSmtpHalt(ctx, halt, server.NowUtc(), settings, DefaultAbuseMailSettings()); err != nil {
					t.Fatal(err)
				}
				if test.lifted && label == test.label {
					lift(halt)
				}
			}
			if test.ended {
				halt := testAbuseMailHalt(t, ctx, world.networkId, "", smtpedgeservice.SmtpHaltTriggerRecordCuts, complaints[0].ArrivalTime.Add(-smtpedgeservice.SmtpHaltDuration-time.Minute))
				if _, err := RecordAbuseSmtpHalt(ctx, halt, server.NowUtc(), settings, DefaultAbuseMailSettings()); err != nil {
					t.Fatal(err)
				}
			}
			// sends the message again, twice: the halts that hold after, by scope
			again := func() map[string]*smtpedgeservice.SmtpHalt {
				t.Helper()
				for range 2 {
					if result, err := AcceptAbuseMailReport(ctx, world.headers(t, true), world.deps); err != nil || !result.Joined {
						t.Fatalf("%s: sent again: %+v, %v", test.name, result, err)
					}
				}
				holding, now := map[string]*smtpedgeservice.SmtpHalt{}, server.NowUtc()
				_, halts := world.kept(t, ctx)
				for _, halt := range halts {
					if !halt.ActiveAt(now) {
						continue
					}
					if holding[halt.Label] != nil {
						t.Fatalf("%s: two halts hold %q", test.name, halt.Label)
					}
					holding[halt.Label] = halt
				}
				return holding
			}
			holding := again()
			if scopes := slices.Sorted(maps.Keys(holding)); !slices.Equal(scopes, test.want) {
				t.Fatalf("%s: sent again, the halts hold %q, want %q", test.name, scopes, test.want)
			}
			halt := holding[""]
			if halt == nil {
				continue
			}
			if _, err := RecordAbuseSmtpHalt(ctx, halt, server.NowUtc(), settings, DefaultAbuseMailSettings()); err != nil {
				t.Fatal(err)
			}
			lift(halt)
			if halt := again()[""]; halt != nil {
				t.Fatalf("%s: the network's lifted halt began anew: %+v", test.name, halt)
			}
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

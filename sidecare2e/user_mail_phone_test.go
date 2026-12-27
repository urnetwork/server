//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAIL-1 with every device asleep: the MX holds the sender while the phone is woken.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mxedgeservice"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

// MAIL-1's second and third steps. Every device of Sam's sleeps, and the MX holds the sender while the phone is woken.
// Sam opens the app, the message lands on it, and what Sam does with it there shows on the laptop: in its own inbox
// and to the agent that reads mail for him.
func TestE2eUserMail1Phone(t *testing.T) {
	requireUserSdkFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	qualification := newUserVariantRun(t, "MAIL-1", string(userVariantHosted))
	closing := newCaseClose(t, "MAIL-1", nil)
	executable := buildUserGatewayUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserMailSdkWorld(t, closing, func(settings *WorldSettings) {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
			settings.MailWakeHold = 25 * time.Second
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		cut := &userMailCut{run: qualification, world: world, points: 3, blocks: []string{WorldBlockMxedge, WorldBlockEvs, WorldBlockSockets}}

		home := openUserMailHome(ctx, t, world, space, "sam-phone-mail", &userMailHomeSettings{})
		network, laptop, laptopMail, mailSettings := home.network, home.laptop, home.mail, home.settings

		openPhone := userMailPhoneOpener(world, "Sam's phone", mailSettings)
		phone := openUserSdkPhoneWithApp(ctx, t, space, userMailRoot(network), openPhone,
			sdk.SidecarComponentEvs, sdk.SidecarComponentSockets, sdk.SidecarComponentMail)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		// a receiver opens only behind an approval gate, which no app installs yet
		_, ungate := gateUserDecPhone(ctx, t, phone.app.Core())
		defer func() { ungate() }()
		awaitUserMailReceiver(ctx, t, phone.app)
		coverage := awaitUserMailApp(ctx, t, phone.app).GetReceiverCoverage()
		if coverage != sdk.SidecarReceiverCoverageForegroundOnly {
			t.Errorf("with only an app to receive, the phone calls its coverage %q", coverage)
		}
		closing.Screens().Showed("Sam's phone", "coverage", coverage)
		// An app is never the network's receiver of record (owner decision 197).
		refused := sidecarMailResult(ctx, t, func(callback sdk.SidecarResultCallback) {
			awaitUserMailApp(ctx, t, phone.app).SetReceiverEnabled(true, callback)
		})
		if refused.Ok || refused.Code != "MAIL_REFUSED" {
			t.Errorf("the phone's own designation answered %+v", refused)
		}

		route := home.route(ctx, t, phone.app.Core(), home.domain)
		identity := phone.app.Core().Identity()
		vendor := newCaseWakeVendor(world, sdk.SidecarPushPlatformApns)
		token := "fixture-mail1-apns-" + sidecar.NewId().String()
		s12SdkResult(ctx, t, "register the phone for wakes", func(callback sdk.SidecarResultCallback) {
			phone.app.SetPushToken(sdk.SidecarPushPlatformApns, token, callback)
		})
		awaitPassiveVaultT3(t, ctx, "the phone's wake token", func(ctx context.Context) (bool, error) {
			cached, found, err := world.T3().Host().Redis.Get(ctx, pushservice.HintTokenKey(connect.Id(identity.ClientId)))
			return found && bytes.Equal(cached, pushservice.WakeTokenValue(sdk.SidecarPushPlatformApns, token)), err
		})

		cut.point(t)

		// Every device sleeps: the app is away, and the laptop's mail only ever read.
		ungate()
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
		awaitUserMailListenerLapsed(ctx, t, world, home, route)
		wakes := startUserMailWakeSender(ctx, t, world, vendor)
		defer wakes.Close()

		sender := world.dnssec.sender
		capture := world.T3().Net().Capture()
		const subject = "Your table is ready"
		body := "Table nine is ready now. " + capture.CanaryText("a message to a sleeping phone")
		from := sender.Address("host-" + capture.CanaryText("a sender's address"))
		closing.Plant(capture, "the sender's address", from)
		message, err := sender.Message(ctx, worldSenderAligned, from, home.address, subject, "table@"+sender.Domain(), body)
		if err != nil {
			t.Fatal(err)
		}
		sending := *mailSettings
		sending.SenderAddress, sending.SenderHelo = sender.Source(worldSenderAligned), sender.settings.MtaHost
		sending.DeliveryTimeout = time.Minute
		delivery := &WorldMailDelivery{Dns: route, From: from, To: []string{home.address}, Message: message}
		before := offlineMailWakeCounters()
		attempt := make(chan error, 1)
		go func() { attempt <- world.DeliverMail(ctx, delivery, &sending) }()

		var wake *sidecartest.FakeWakeSubmission
		for wake == nil {
			select {
			case submission := <-vendor.Submitted():
				if submission.Payload.TopicClass == sidecar.PushTopicMail {
					wake = submission
				}
			case err := <-attempt:
				t.Fatalf("the sender's session ended before the phone was woken: %v\n%s", err, userMailWakeState(ctx, world, identity, before, wakes))
			case <-ctx.Done():
				t.Fatalf("the sleeping phone was not woken: %v\n%s", ctx.Err(), userMailWakeState(context.WithoutCancel(ctx), world, identity, before, wakes))
			}
		}
		if want := fmt.Sprintf(`{"aps":{"content-available":1},"t":"mail","v":%d}`, wake.Payload.Version); wake.Token != token || string(wake.Body) != want {
			t.Errorf("the wake said %s to %q, want %s", wake.Body, wake.Token, want)
		}

		// The person opens the app. The held session goes on to it, or the sender's own next try finds it.
		phone.app = openPhone(t, phone)
		s12SdkResult(ctx, t, "open Sam's app after the wake", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		// online comes before the app has read its configuration again, which the gate stands on
		userRecoveryWait(ctx, t, "the reopened app to follow Sam's configuration", func() (bool, error) {
			follower := phone.app.Core().ConfigFollower()
			return follower != nil && follower.Client() != nil && follower.AclEngine() != nil, nil
		})
		_, ungate = gateUserDecPhone(ctx, t, phone.app.Core())
		if err := <-attempt; err != nil {
			if !offlineMailStartTlsRefused(err) {
				t.Fatalf("the held session failed past STARTTLS: %v", err)
			}
			t.Logf("the hold ran out before the app was up, and the sender tried again: %v", err)
			deliverOfflineMailBeforeDataRetries(t, ctx, world, delivery, &sending)
		}
		effects := closing.Effects()
		effects.Did(userMail1ListEffect, "table@"+sender.Domain())

		inbox := awaitUserMailApp(ctx, t, phone.app).Inbox()
		row := awaitUserMailRow(ctx, t, inbox, `{"folder":"inbox"}`, subject)
		read := userMailInbox(t, func() (string, error) { return inbox.Read(row.Id) })
		if row.Seen || row.Address != home.address || read.Read == nil || strings.TrimSpace(read.Read.Text) != body ||
			read.Read.TlsLabel != "opportunistic" || read.Read.TlsStatement == "" {
			t.Fatalf("the phone's own message reads %+v", read)
		}
		closing.Screens().Showed("Sam's phone", "the message", userMailJson(t, read.Read))
		closing.Screens().Says("Sam's phone", "the message", "Table nine is ready now", `"tls_label":"opportunistic"`)

		// Sam marks it on the phone. The laptop and the agent on it agree.
		harness := newUserRecordHarness(ctx, t, executable, t.TempDir(), git, laptop)
		// ur holds each hook to its own bound and says when the daemon missed it, which fails the hook here; how fast this
		// host starts ur is REC-1's to time
		harness.startAllowance = userRecordHarnessStart
		harness.install(ctx, t)
		const sessionId = "sam-mail"
		harness.writeTranscript(t, sessionId, "I will read your mail.")
		harness.hook(ctx, t, sessionId, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
		harness.hook(ctx, t, sessionId, "UserPromptSubmit", map[string]any{"prompt": "Is my table ready?"})
		session, _ := openUserRecordApprovalRelay(ctx, t, harness)
		defer session.Close()
		cut.point(t)
		type agentRow struct {
			Id, Subject   string
			Seen, Flagged bool
			TlsLabel      string `json:"tls_label"`
		}
		for _, move := range userMailMoves() {
			moveUserMailRow(ctx, t, inbox, laptopMail, row, move, mailSettings)
			// the agent's list reads every folder but the trash
			var listed struct{ Messages []agentRow }
			readUserRecordMcp(ctx, t, session, "mail_list", map[string]any{}, &listed)
			switch {
			case move.trashed && len(listed.Messages) != 0:
				t.Errorf("the agent still lists what Sam threw away: %+v", listed.Messages)
			case !move.trashed && (len(listed.Messages) != 1 || !listed.Messages[0].Seen || !listed.Messages[0].Flagged ||
				!strings.Contains(listed.Messages[0].Subject, subject) || listed.Messages[0].TlsLabel != "opportunistic"):
				t.Errorf("after %s the agent lists %+v", move.act, listed.Messages)
			case !move.trashed && !move.archived:
				userRecordApprovalReadMail(ctx, t, session, subject, body)
			}
			if move.archived {
				cut.point(t)
			}
		}
		runId := harness.run(ctx, t, sessionId).RunId
		if !slices.Contains(harness.runs.TaintReasons(runId), sidecar.RunTaintUntrustedData) {
			t.Error("reading outside mail did not taint the agent's run")
		}
		harness.hook(ctx, t, sessionId, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
		if err := session.Close(); err != nil {
			t.Error(err)
		}

		// the last move put the message in the trash, where it still lies once
		effects.Read(userMail1ListEffect, userMailHeld(laptopMail))
		closing.leaveOut("the case reads the message, its marks and the agent's run on each device in the step that made them", sidecartest.CaseCheckRecord)
		closing.leaveOut("the message is a few hundred bytes; TIER-3 and MAIL-4 hold mail's draw to its ledger", sidecartest.CaseCheckMoney)
		closing.finish(ctx, t)
		qualification.Complete()
	})
}

// Waits until sockets lists no receiver at the route: a closed app's lease outlives it (§9.5), and until that ends the MX
// offers the sender's session to an app that is gone rather than holding it for the one it wakes.
func awaitUserMailListenerLapsed(ctx context.Context, t testing.TB, world *World, home *userMailHome, dns *WorldMailDns) {
	t.Helper()
	route, err := model.GetMailRoute(ctx, model.MailRouteName(world.HostsSettings().DnsRoot, dns.MxHost))
	if err != nil || route == nil || route.NetworkId != home.network.NetworkId {
		t.Fatalf("Sam's projected mail route: %+v, %v", route, err)
	}
	name := (&mxedgeservice.MailRoute{Host: route.Host}).SocketName()
	store := model.NewSocketStore(nil, nil)
	awaitPassiveVaultWithinT3(t, ctx, time.Minute, "the closed app's receiver to leave the listeners", func(ctx context.Context) (bool, error) {
		listeners, err := store.ListListeners(ctx, connect.Id(route.NetworkId), []byte(name))
		return err == nil && len(listeners) == 0, err
	})
}

// One thing Sam does with a message on his phone, and the folders it leaves and lands in.
type userMailMove struct {
	act               string
	from, to          sidecar.MailFolder
	fromName, toName  string
	archived, trashed bool
}

// What a person does to a message on the phone, and the folders it goes between.
func userMailMoves() []*userMailMove {
	return []*userMailMove{
		{act: `"seen":true,"flagged":true`, to: sidecar.MailFolderInbox, toName: "inbox"},
		{act: `"archive":true`, from: sidecar.MailFolderInbox, fromName: "inbox", to: sidecar.MailFolderArchive, toName: "archive", archived: true},
		{act: `"trash":true`, from: sidecar.MailFolderArchive, fromName: "archive", to: sidecar.MailFolderTrash, toName: "trash", trashed: true},
	}
}

// Sam makes move of row's message on the phone, whose inbox shows it, and the laptop's own inbox agrees.
func moveUserMailRow(ctx context.Context, t testing.TB, inbox *sdk.SidecarMailInbox, laptop *sidecar.MailClient, row *sidecar.MailInboxMessage, move *userMailMove, settings *WorldMailSettings) {
	t.Helper()
	moved := move.archived || move.trashed
	act := `{"ids":["` + row.Id + `"],` + move.act + `}`
	if answer := userMailInbox(t, func() (string, error) { return inbox.Flag(act) }); !answer.Ok {
		t.Fatalf("the phone's %s answered %+v", act, answer)
	}
	shown := awaitUserMailRow(ctx, t, inbox, `{"folder":"`+move.toName+`"}`, row.Subject)
	if !shown.Seen || !shown.Flagged || move.archived && !shown.Archived || shown.Trash != move.trashed {
		t.Errorf("after %s the phone shows %+v", act, shown)
	}
	if moved {
		if left := userMailSubjects(t, inbox, `{"folder":"`+move.fromName+`"}`); slices.Contains(left, row.Subject) {
			t.Errorf("after %s the phone still shows %q in %s", act, left, move.fromName)
		}
	}
	onLaptop := func(ctx context.Context, folder sidecar.MailFolder) (*sidecar.MailInboxMessage, error) {
		page, err := laptop.ListSelected(ctx, nil, &sidecar.MailListArgs{Folder: folder, Limit: settings.ListEntryCount})
		if err != nil {
			return nil, err
		}
		for _, message := range page.Messages {
			if message.Id == row.Id {
				return message, nil
			}
		}
		return nil, nil
	}
	awaitPassiveVaultT3(t, ctx, "the laptop to agree with "+act, func(ctx context.Context) (bool, error) {
		there, err := onLaptop(ctx, move.to)
		if err != nil || there == nil || !there.Seen || !there.Flagged {
			return false, nil
		}
		if !moved {
			return true, nil
		}
		left, err := onLaptop(ctx, move.from)
		return err == nil && left == nil, nil
	})
}

// Where a wake that never came stopped: what mxedge held and hinted since before, whether the phone still has its token
// and hints, and what the push sender did.
func userMailWakeState(ctx context.Context, world *World, identity *sidecar.SidecarIdentity, before map[string]float64, wakes *pushservice.WakeSender) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	counts := offlineMailWakeCounters()
	for key, count := range counts {
		if counts[key] = count - before[key]; counts[key] == 0 {
			delete(counts, key)
		}
	}
	redis, clientId := world.T3().Host().Redis, connect.Id(identity.ClientId)
	_, hasToken, tokenErr := redis.Get(ctx, pushservice.HintTokenKey(clientId))
	topics := []string{}
	hints, hintErr := redis.StreamRange(ctx, pushservice.HintStreamKey(clientId), "", 100)
	for _, raw := range hints {
		if hint, err := pushservice.ParseHintEntry(raw); err == nil {
			topics = append(topics, hint.Topic)
		}
	}
	return fmt.Sprintf("mxedge and push %v; the phone's token stands: %t (%v), its hints: %q (%v); the push sender: %+v", counts, hasToken, tokenErr, topics, hintErr, wakes.Stats())
}

// The push sender, which reaches a stand-in for the phone maker's push service alone.
func startUserMailWakeSender(ctx context.Context, t testing.TB, world *World, vendor *sidecartest.FakeWakeVendor) *pushservice.WakeSender {
	t.Helper()
	host := world.T3().Host()
	settings := pushservice.DefaultWakeSenderSettings()
	settings.ReadBlock = 250 * time.Millisecond
	settings.ClientWindow = 100 * time.Millisecond
	sender, err := pushservice.NewWakeSender(ctx, &pushservice.WakeSenderArgs{
		Redis: host.Redis, Vendors: []pushservice.WakeVendor{vendor}, Consumer: "mail-phones", Settings: settings, Clock: host.ClockOrReal(),
		Enabled: func() bool { return server.CurrentSidecarConfig().Wake() },
	})
	if err != nil {
		t.Fatal(err)
	}
	return sender
}

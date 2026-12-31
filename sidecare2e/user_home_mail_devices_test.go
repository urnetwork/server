//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-9's other holds, each on Sam's own devices (user_home_mail_variant_test.go): two devices that listen for mail at
// once, the wake of a paired phone whose app is closed, a phone that receives while a computer proves, and a store that
// is away from the computer Sam writes on.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The address every mail receiver of a network listens on.
const userHome9Listen = "smtp/25/mx"

// What the stock ur prints on a computer whose daemon runs the device's core.
func (self *userHome9) ur(t testing.TB, device *bwApp, args ...string) string {
	t.Helper()
	const instance = "home9"
	if self.binary == "" {
		t.Skip("requires the stock ur binary via " + nativePublicTlsBinaryEnv)
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("ur on the %s: %v", device.Name, err)
		}
	}
	directory, err := os.MkdirTemp("", "home9-")
	check(err)
	defer os.RemoveAll(directory)
	state := filepath.Join(directory, "state", "ur", instance)
	for _, path := range []string{state, filepath.Join(directory, "ur")} {
		check(os.MkdirAll(path, 0o700))
	}
	local := sidecar.DefaultSidecarSettings().LocalSettings
	local.FirstPort = 0
	daemon, err := sidecar.NewDaemon(self.ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: directory, StateDirectory: state, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, "ur", instance+".sock"), Local: local,
	})
	check(err)
	core := device.app.Core()
	check(daemon.AddSidecar(core.Identity().NetworkId, core))
	for _, method := range daemon.Sockets().Methods() {
		check(daemon.RegisterMethod(method))
	}
	ended := make(chan error, 1)
	go func() { ended <- daemon.Run() }()
	defer func() {
		daemon.Close()
		if err := <-ended; err != nil {
			t.Errorf("close the %s's daemon: %v", device.Name, err)
		}
	}()
	command := exec.CommandContext(self.ctx, self.binary, args...)
	command.Dir, command.Env = directory, []string{
		"HOME=" + directory, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + filepath.Join(directory, "state"),
		"XDG_CONFIG_HOME=" + directory, "UR_INSTANCE=" + instance, "TERM=dumb",
	}
	output, err := caseTyped(command).CombinedOutput()
	casePrinted(command, string(output))
	if err != nil {
		t.Fatalf("ur %v on the %s: %v\n%s", args, device.Name, err, output)
	}
	return string(output)
}

// Why the app says its device does not receive, "" while it does.
func (self *userHome9) receiverProblem(t testing.TB, device *bwApp) string {
	t.Helper()
	answer := struct {
		Ok     bool
		Status *struct {
			Listening, Serving bool
			ReceiverProblem    string `json:"receiver_problem"`
		}
	}{}
	text := userMailAnswer(t, &answer, device.app.GetMail().Inbox().Status)
	if !answer.Ok || answer.Status == nil {
		t.Fatalf("the %s's mail says no status: %s", device.Name, text)
	}
	if answer.Status.Serving {
		return ""
	}
	return answer.Status.ReceiverProblem
}

// Waits until `ur socket listeners` on each device names receiver, and it alone, as listening for Sam's mail.
func (self *userHome9) awaitListener(t testing.TB, receiver *bwApp, devices ...*bwApp) {
	t.Helper()
	for _, device := range devices {
		self.await(self.ctx, t, "the listeners on the "+device.Name, func() error {
			listed := self.ur(t, device, "socket", "listeners", userHome9Listen)
			if strings.Count(listed, "sidecar ") != 1 || !strings.Contains(listed, "sidecar "+receiver.sidecarId.String()) {
				return fmt.Errorf("ur names others than the %s:\n%s", receiver.Name, listed)
			}
			return nil
		})
	}
}

// Two of Sam's computers listen for his mail at once. One takes it, the other says why it does not, and
// `ur socket listeners` names the first alone on both.
func TestE2eUserHome9TwoReceivers(t *testing.T) {
	run := newUserVariantRun(t, "HOME-9", userVariantIsland)
	closing := newCaseClose(t, "HOME-9", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserHome9Settings(userVariantIsland)
		settings.Senders = true
		settings.AdjustMail = func(_ string, mail *sidecar.MailSettings) {
			mail.Community = sidecar.DefaultMailCommunitySettings()
			mail.Community.SettleInterval, mail.Community.RelistInterval = time.Second, 5*time.Second
		}
		home := newUserHome9(t, run, closing, settings)
		ctx := home.ctx
		laptop, desktop := home.open(t, userHome9Laptop, sdk.SidecarHostClassDesktop, true), home.open(t, userHome9Desktop, sdk.SidecarHostClassDesktop, true)
		devices := []*bwApp{laptop, desktop}
		for _, device := range devices {
			home.standIsland(t, device)
		}

		// he turns mail on at both while api cannot answer, so each has made a mailbox of its own by the time it can
		out := home.Ingress.AddFault(userVariantFault{Service: "api", Method: http.MethodPost, PathPrefix: "/mail/enable", Status: http.StatusServiceUnavailable})
		for _, device := range devices {
			if result := sidecarMailResult(ctx, t, device.app.GetMail().EnableNetworkMail); result.Ok {
				t.Errorf("the %s says mail is on while nobody could be told: %+v", device.Name, result)
			}
		}
		if acted := out.Stop(); acted < len(devices) {
			t.Fatalf("api refused %d of the two", acted)
		}
		enabled := []<-chan connect.ApiCallbackResult[*sdk.SidecarResult]{}
		for _, device := range devices {
			callback, answers := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
			device.app.GetMail().EnableNetworkMail(callback)
			enabled = append(enabled, answers)
		}
		for index, answers := range enabled {
			select {
			case answer := <-answers:
				if answer.Error != nil || !answer.Result.Ok {
					t.Fatalf("mail on the %s: %+v, %v", devices[index].Name, answer.Result, answer.Error)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}

		var winner, loser *bwApp
		home.await(ctx, t, "one of the two to receive", func() error {
			problems := []string{home.receiverProblem(t, laptop), home.receiverProblem(t, desktop)}
			for index, device := range devices {
				status, err := device.Mail(ctx, t).Status(ctx)
				if err != nil {
					return err
				}
				if status.Receiver.Serving && strings.HasPrefix(problems[1-index], "community: ") {
					winner, loser = device, devices[1-index]
					return nil
				}
			}
			return fmt.Errorf("the laptop says %q and the desktop %q", problems[0], problems[1])
		})
		why := home.receiverProblem(t, loser)
		if !strings.Contains(why, "another device of the network") {
			t.Errorf("the %s does not say who receives in its place: %q", loser.Name, why)
		}
		closing.Screens().Showed(loser.Name, "its receiver", why)
		closing.Screens().Says(loser.Name, "its receiver", "another device of the network")
		home.awaitListener(t, winner, devices...)
		restartBwEdge(t, run, home.World)

		// a letter arrives once, where the network receives, and never where it does not
		home.Receiver = winner
		home.Address = winner.MakeAddress(ctx, t, home.settings.LocalPart)
		home.route(t, home.Address)
		letter := home.shopWrites(t, "the shop's offer", home.Address)
		home.shopDelivers(t, letter)
		home.reads(t, winner, letter)
		home.requireInbox(t, winner)
		if others := loser.Messages(ctx, t, "inbox"); len(others) != 0 {
			t.Errorf("the %s, which lost, holds %d messages", loser.Name, len(others))
		}
		if status, err := loser.Mail(ctx, t).Status(ctx); err != nil || status.Receiver.Listening || status.Receiver.Serving {
			t.Errorf("the %s, which lost, listens after all: %+v, %v", loser.Name, status, err)
		}
		home.closes(t, winner)
		home.finish(t, []*bwApp{winner}, home.mailOn(winner))
	})
}

// A device's registration for pushes, and what its vendor was asked to deliver there.
func newUserHome9Push(ctx context.Context, t testing.TB, home *userHome9, device *bwApp) *userLifeWakePhone {
	t.Helper()
	host := home.World.T3().Host()
	identity := device.app.Core().Identity()
	push := &userLifeWakePhone{
		userRecordApprovalWake: &userRecordApprovalWake{
			redis: host.Redis, clientId: connect.Id(identity.ClientId), settled: make(chan *pushservice.WakeSettled, 64),
			vendor: newCaseWakeVendor(home.World, sdk.SidecarPushPlatformApns),
		},
		phone: device.userSdkPhone, platform: sdk.SidecarPushPlatformApns, sidecarId: identity.SidecarId,
	}
	push.setToken(ctx, t, "fixture-home9-"+device.Name+"-"+sidecar.NewId().String())
	return push
}

// The pushes the vendor was asked to deliver to the device.
func userHome9Pushes(push *userLifeWakePhone, vendor *sidecartest.FakeWakeVendor) []*sidecartest.FakeWakeSubmission {
	return slices.DeleteFunc(vendor.Submissions(), func(submission *sidecartest.FakeWakeSubmission) bool { return submission.Token != push.token })
}

// What the app's push handler answers: the state it composes its notice from, or why it composes none.
type userHome9Woken struct {
	Inboxes int
	Newest  string `json:"newest_id"`
}

// Hands the device's app a push, as its handler does, and answers the state it read, nil with a refusal.
func (self *userHome9) woken(t testing.TB, device *bwApp) (*userHome9Woken, *sdk.SidecarResult) {
	t.Helper()
	result := sidecarMailResult(self.ctx, t, device.app.GetMail().Inbox().Wake)
	if !result.Ok {
		return nil, result
	}
	state := &userHome9Woken{}
	userMailAnswer(t, state, func() (string, error) { return result.Value, nil })
	return state, result
}

// Sam's phone and tablet are paired with his laptop and their apps are closed. New mail wakes each once however much
// of it comes, the push says nothing of it, and the app says how much is new only where the laptop told it just now.
// An app that is open, and a device he has unpaired, are woken by nothing.
func TestE2eUserHome9Wake(t *testing.T) {
	run := newUserVariantRun(t, "HOME-9", userVariantIsland)
	closing := newCaseClose(t, "HOME-9", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		const interval = 45 * time.Second
		settings := defaultUserHome9Settings(userVariantIsland)
		settings.Senders = true
		settings.YamlLines = []string{"  wake: {enabled: true}"}
		settings.AdjustMail = func(_ string, mail *sidecar.MailSettings) {
			mail.RemoteWake = sidecar.DefaultMailRemoteWakeSettings()
			mail.RemoteWake.Interval, mail.RemoteWake.PollQuietInterval = interval, 5*time.Second
		}
		home := newUserHome9(t, run, closing, settings)
		ctx := home.ctx
		laptop := home.open(t, userHome9Laptop, sdk.SidecarHostClassDesktop, true)
		home.receiveOn(t, laptop)
		phone, tablet := home.open(t, userHome9Phone, sdk.SidecarHostClassIos, false), home.open(t, userHome9Tablet, sdk.SidecarHostClassIos, false)
		for _, device := range []*bwApp{phone, tablet} {
			home.standIsland(t, device)
			home.pair(t, device, laptop)
			home.awaitPlace(t, device, sdk.SidecarMailPlacePaired, true, "Live from "+userHome9Laptop)
		}
		phonePush, tabletPush := newUserHome9Push(ctx, t, home, phone), newUserHome9Push(ctx, t, home, tablet)
		tabletPush.vendor = phonePush.vendor
		vendor := phonePush.vendor
		sender := startUserLifeWakeSender(ctx, t, home.World, phonePush)
		userVariantCleanup(t, sender.Close)
		pushes := func(push *userLifeWakePhone, count int) {
			t.Helper()
			home.await(ctx, t, fmt.Sprintf("push %d", count), func() error {
				if made := len(userHome9Pushes(push, vendor)); made != count {
					return fmt.Errorf("%d were made", made)
				}
				return nil
			})
		}

		// both apps are open and read it live
		live := home.shopWrites(t, "the live letter", home.Address)
		home.shopDelivers(t, live)
		home.reads(t, phone, live)
		home.reads(t, tablet, live)

		// both are closed, and the next letter wakes each. Nothing had woken them before. What the laptop was still sending
		// a closed app ends within a minute, and so does what an app opened again finds the laptop in the middle of
		clientId := func(device *bwApp) string {
			return regexp.QuoteMeta(device.app.Core().Identity().ClientId.String())
		}
		apps := "(" + clientId(phone) + "|" + clientId(tablet) + ")"
		for _, end := range [][2]string{
			{"the laptop had something to send an app Sam had closed",
				`\] \[s\]` + clientId(laptop) + `->\[\]\.\.\.` + apps + ` s\([0-9a-f-]+\) exit could not create contract\.$`},
			{"the laptop began a session with an app as Sam closed it",
				`\] \[tls\]` + clientId(laptop) + ` client c=false ` + apps + caseHandshakeUnanswered},
			{"an app Sam opened again came into the middle of what the laptop was sending",
				`\] \[r\]` + apps + `<-` + clientId(laptop) + ` s\([0-9a-f-]+\) exit gap timeout expected=0 `},
			{"an app Sam opened again refuses the end of a handshake its last run began",
				`\] \[tls\]` + apps + ` (server|client) c=(true|false) ` + clientId(laptop) + ` completeHandshake failed: local error: tls: bad record MAC$`},
		} {
			if err := closing.Surprises().Expect(end[0], sidecartest.CaseSurpriseError, end[1], 0, 4); err != nil {
				t.Fatal(err)
			}
		}
		phone.Stop(ctx, t)
		tablet.Stop(ctx, t)
		first := home.shopWrites(t, "the first letter", home.Address)
		home.shopDelivers(t, first)
		pushes(phonePush, 1)
		pushes(tabletPush, 1)
		// three more come at once, which make one push together
		more := []*userHome9Letter{}
		for index := range 3 {
			more = append(more, home.shopWrites(t, fmt.Sprintf("letter %d of three", index+1), home.Address))
		}
		home.shopDelivers(t, more...)
		restartBwEdge(t, run, home.World)
		pushes(phonePush, 2)
		pushes(tabletPush, 2)
		for _, push := range vendor.Submissions() {
			if push.Payload.TopicClass != sdk.SidecarWakeClassEvs || string(push.Body) != fmt.Sprintf(`{"aps":{"content-available":1},"t":"evs","v":%d}`, push.Payload.Version) {
				t.Errorf("a push says more than that something came: %s", push.Body)
			}
		}

		// the push opens the phone's app, which asks the laptop once and says what is new
		phone.Start(ctx, t)
		state, result := home.woken(t, phone)
		if state == nil || state.Inboxes < 1+len(more) || state.Newest == "" {
			t.Fatalf("the woken phone says %+v, %+v", state, result)
		}
		before := state.Inboxes
		home.requireInbox(t, phone)

		// with the laptop asleep the count it kept still shows, and a wake makes no notice of it
		home.settles(t, phone)
		home.sleep(t, laptop)
		home.awaitPlace(t, phone, sdk.SidecarMailPlacePaired, false, userHome9Laptop+" is offline")
		if state, result := home.woken(t, phone); state != nil || result.Code != "EVS_HOLDER_OFFLINE" {
			t.Errorf("a wake with the laptop asleep says %+v, %+v", state, result)
		}
		home.row(t, phone, userHome9Inbox, first.Subject)
		home.wake(t, laptop)
		home.awaitPlace(t, phone, sdk.SidecarMailPlacePaired, true, "Live from "+userHome9Laptop)
		after := home.shopWrites(t, "the letter after", home.Address)
		home.shopDelivers(t, after)
		home.await(ctx, t, "the next wake's notice", func() error {
			state, result := home.woken(t, phone)
			if state == nil || state.Inboxes != before+1 {
				return fmt.Errorf("the phone says %+v, %+v", state, result)
			}
			return nil
		})

		// he unpairs the closed tablet while mail waits to wake it. The phone's push shows that wait is over. The wait may
		// end while he unpairs: a push's version is the laptop's clock as it asked for the push
		phone.Stop(ctx, t)
		phonesBefore := len(userHome9Pushes(phonePush, vendor))
		if phonesBefore != 2 {
			t.Errorf("the phone was pushed %d times, want twice: its app read the other letters live", phonesBefore)
		}
		peerId, err := sdk.ParseId(tablet.sidecarId.String())
		if err != nil {
			t.Fatal(err)
		}
		userVariantResult(ctx, t, "unpair the tablet", func(callback sdk.SidecarResultCallback) {
			laptop.app.Storage().Pairings().Unpair(peerId, callback)
		})
		unpaired := time.Now()
		last := home.shopWrites(t, "the last letter", home.Address)
		home.shopDelivers(t, last)
		pushes(phonePush, phonesBefore+1)
		for _, push := range userHome9Pushes(tabletPush, vendor) {
			if asked := time.UnixMicro(int64(push.Payload.Version / 1000)); asked.After(unpaired) {
				t.Errorf("the unpaired tablet was pushed after: the laptop asked for it %s after he unpaired it", asked.Sub(unpaired))
			}
		}
		phone.Start(ctx, t)
		home.awaitPlace(t, phone, sdk.SidecarMailPlacePaired, true, "Live from "+userHome9Laptop)
		home.requireInbox(t, phone)
		for _, letter := range append(append([]*userHome9Letter{first}, more...), after, last) {
			home.reads(t, phone, letter)
		}
		tablet.Start(ctx, t)
		home.awaitPlace(t, tablet, sdk.SidecarMailPlaceElsewhere, true, "Mail is on "+userHome9Laptop)
		if state, result := home.woken(t, tablet); state != nil || result.Code != "MAIL_ON_RECEIVER" {
			t.Errorf("a wake of the unpaired tablet says %+v, %+v", state, result)
		}
		home.closes(t, laptop, phone)
		home.finish(t, []*bwApp{laptop, phone, tablet}, append(home.mailOn(laptop), "sidecar_admit by "+laptop.Name, "sidecar_admit by "+laptop.Name, "sidecar_revoke by "+laptop.Name))
	})
}

// A group as the app's address book shows it.
type userHome9Group struct {
	Address   string
	LocalPart string `json:"local_part"`
	RepoId    string `json:"repo_id"`
	Known     bool
	Members   []struct {
		MemberId string `json:"member_id"`
		Me       bool
	}
}

// The device's group of a local part, nil for none.
func (self *userHome9) group(t testing.TB, device *bwApp, localPart string) *userHome9Group {
	t.Helper()
	state := struct{ Groups []*userHome9Group }{}
	userMailAnswer(t, &state, device.app.GetMail().Book().State)
	at := slices.IndexFunc(state.Groups, func(group *userHome9Group) bool { return group.LocalPart == localPart })
	if at < 0 {
		return nil
	}
	return state.Groups[at]
}

// Sam's phone receives his mail, and his computer is paired with it. The computer proves what he writes there and the
// phone files the copy, so nothing waits for a phone that cannot prove. The computer joins him to a group the phone
// made, and makes none itself.
func TestE2eUserHome9PhoneReceives(t *testing.T) {
	run := newUserVariantRun(t, "HOME-9", userVariantIsland)
	closing := newCaseClose(t, "HOME-9", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserHome9Settings(userVariantIsland)
		settings.Senders, settings.Proves = true, []string{userHome9Desktop}
		home := newUserHome9(t, run, closing, settings)
		ctx := home.ctx
		phone := home.open(t, userHome9Phone, sdk.SidecarHostClassIos, true)
		home.receiveOn(t, phone)
		home.ageMail(t)
		desktop := home.open(t, userHome9Desktop, sdk.SidecarHostClassDesktop, false)
		home.standIsland(t, desktop)
		home.pair(t, desktop, phone)
		home.awaitPlace(t, desktop, sdk.SidecarMailPlacePaired, true, "Live from "+userHome9Phone)
		// with chaos the edge the phone listens on starts again before the letter comes
		restartBwEdge(t, run, home.World)
		letter := home.shopWrites(t, "the shop's offer", home.Address)
		home.shopDelivers(t, letter)
		home.reads(t, desktop, letter)

		answer := home.draft("Sam's answer", home.World.dnssec.sender.Address("orders"))
		sendId := home.sends(t, desktop, answer)
		home.sent(t, desktop, sendId, sdk.SidecarSendOutcomeSent)
		home.requireTaken(t, answer)
		home.answered = append(home.answered, answer.Subject)
		home.sent(t, phone, sendId, sdk.SidecarSendOutcomeSent)
		for _, device := range []*bwApp{phone, desktop} {
			home.requireCopies(t, device, answer, 1)
		}
		if waiting := phone.bw9Outbox(ctx, t); len(waiting) != 0 {
			t.Errorf("%d messages wait for the phone to prove them", len(waiting))
		}

		// the computer makes no group, and the phone does
		const family = "family"
		refused := userMailBook(t, func() (string, error) {
			return desktop.app.GetMail().Book().CreateGroup(userMailJson(t, map[string]any{"local_part": family}))
		})
		if refused.Ok || refused.Code != "MAIL_REFUSED" || !strings.Contains(refused.Message, "does not create a group") {
			t.Errorf("a group made on the paired computer: %+v", refused)
		}
		if group := home.group(t, phone, family); group != nil {
			t.Errorf("the computer's refused group stands on the phone: %+v", group)
		}
		made := userMailBook(t, func() (string, error) {
			return phone.app.GetMail().Book().CreateGroup(userMailJson(t, map[string]any{"local_part": family}))
		})
		if !made.Ok {
			t.Fatalf("a group made on the phone: %+v", made)
		}
		me := home.Network.MemberId()
		var group *userHome9Group
		home.await(ctx, t, "the group on the computer", func() error {
			if group = home.group(t, desktop, family); group == nil || !group.Known || group.RepoId == "" {
				return fmt.Errorf("it shows %+v", group)
			}
			return nil
		})
		named := map[string]any{"group": family, "expected_repo_id": group.RepoId}
		if 0 < len(group.Members) {
			named["member_id"] = group.Members[0].MemberId
			if left := userMailBook(t, func() (string, error) { return phone.app.GetMail().Book().RemoveGroupMember(userMailJson(t, named)) }); !left.Ok {
				t.Fatalf("Sam leaves the group on the phone: %+v", left)
			}
			delete(named, "member_id")
		}
		named["member_ids"] = []string{me.String()}
		if joined := userMailBook(t, func() (string, error) { return desktop.app.GetMail().Book().AddGroupMembers(userMailJson(t, named)) }); !joined.Ok {
			t.Fatalf("Sam joins the group on the computer: %+v", joined)
		}
		home.await(ctx, t, "Sam in the group on the phone", func() error {
			group := home.group(t, phone, family)
			if group == nil || len(group.Members) != 1 || !group.Members[0].Me {
				return fmt.Errorf("it shows %+v", group)
			}
			return nil
		})
		toFamily := home.shopWrites(t, "the family's invitation", group.Address)
		home.shopDelivers(t, toFamily)
		home.reads(t, desktop, toFamily)
		for _, device := range []*bwApp{phone, desktop} {
			home.requireInbox(t, device)
		}
		home.closes(t, phone, desktop)
		// the phone made the group's repo, whose readers are who is in the group
		home.finish(t, []*bwApp{phone, desktop}, append(home.mailOn(phone), "sidecar_admit by "+phone.Name,
			"repo_create by "+phone.Name, "repo_grant by "+phone.Name, "repo_grant by "+phone.Name))
	})
}

// Every copy of a message Sam sent, in the device's Sent.
func (self *userHome9) requireCopies(t testing.TB, device *bwApp, draft *sdk.SidecarDraft, count int) {
	t.Helper()
	self.await(self.ctx, t, "a message in the "+device.Name+"'s Sent", func() error {
		copies := 0
		for _, message := range device.Messages(self.ctx, t, "sent") {
			if message.Subject == draft.Subject {
				copies += 1
			}
		}
		if copies != count {
			return fmt.Errorf("it holds %d copies, not %d", copies, count)
		}
		return nil
	})
}

// Sam writes on his desktop while the laptop that holds the store is away. The desktop shows what it had verified and
// what waits, a change made on the laptop meanwhile sends the waiting message back to be filed again, and in the end
// there is one copy, one envelope and one outcome of it, also after the desktop starts again. A message that is for
// somebody inside too goes to nobody until the store has its copy.
func TestE2eUserHome9IndexerAway(t *testing.T) {
	run := newUserVariantRun(t, "HOME-9", userVariantStore)
	closing := newCaseClose(t, "HOME-9", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserHome9Settings(userVariantStore)
		settings.Senders = true
		home := newUserHome9(t, run, closing, settings)
		ctx := home.ctx
		laptop := home.open(t, userHome9Laptop, sdk.SidecarHostClassDesktop, true)
		home.receiveOn(t, laptop)
		home.ageMail(t)
		desktop := home.open(t, userHome9Desktop, sdk.SidecarHostClassDesktop, false)
		home.join(t, desktop)
		letter := home.shopWrites(t, "the shop's offer", home.Address)
		home.shopDelivers(t, letter)
		home.reads(t, desktop, letter)
		shop := home.World.dnssec.sender.Address("orders")
		first := home.draft("Sam's first answer", shop)
		home.answers(t, desktop, first)
		home.requireCopies(t, desktop, first, 1)
		// he approved the shop with that one, so the next goes at the press (owner decision 280)
		second := home.draft("Sam's second answer", shop)
		again := home.press(t, desktop, second)
		if !again.Ok {
			t.Fatalf("a second message to the shop asks again: %+v", again)
		}
		home.sent(t, desktop, again.Value, sdk.SidecarSendOutcomeSent)
		home.requireTaken(t, second)
		home.answered = append(home.answered, second.Subject)
		// he looks at what he sent, so the desktop has the mailbox as the laptop leaves it, and the next message waits in
		// the segment the laptop is about to change
		home.requireCopies(t, desktop, second, 1)
		home.readsSent(t, desktop, second)

		home.expectSleep(t, laptop, desktop)
		home.sleep(t, laptop)
		evs := func() *sidecar.EvsClient { return desktop.app.Core().EvsClient() }
		waiting := func() []*sidecar.EvsQueueEntry {
			t.Helper()
			entries, err := evs().QueueWaiting(true)
			if err != nil {
				t.Fatalf("what waits on the desktop: %v", err)
			}
			return entries
		}
		// one message to the shop and to Sam himself: it cannot be split, so it does not go
		both := home.draft("Sam's note to both", shop, home.Address)
		if result := home.press(t, desktop, both); result.Ok || result.Code == "" {
			t.Errorf("a message for somebody inside too, with the store away: %+v", result)
		}
		if entries := waiting(); len(entries) != 0 {
			t.Errorf("a refused message left %d changes waiting", len(entries))
		}

		// one to the shop alone waits, its copy, its envelope and its outcome in one change
		late := home.draft("Sam's late answer", shop)
		pressed := home.press(t, desktop, late)
		if !pressed.Ok {
			t.Fatalf("a message to the shop with the store away: %+v", pressed)
		}
		sendId, err := sidecar.ParseId(pressed.Value)
		if err != nil {
			t.Fatalf("the send has no id: %v", err)
		}
		entries := waiting()
		if len(entries) != 1 {
			t.Fatalf("the message waits as %d changes", len(entries))
		}
		queued, err := desktop.Mail(ctx, t).SendResult(ctx, sendId)
		if err != nil || len(queued.Domains) != 1 || queued.Domains[0].Outcome != sidecar.SmtpOutcomeQueued || !queued.Domains[0].UpdateTime.IsZero() {
			t.Fatalf("a message no prover has taken: %+v, %v", queued, err)
		}
		home.requireCopies(t, desktop, late, 1)
		home.readsSent(t, desktop, late)
		home.requireCopies(t, desktop, first, 1)
		home.row(t, desktop, userHome9Inbox, letter.Subject)

		// on the laptop, which has no network and has the store, he flags a message, and so changes a segment under it
		laptop.Mark(ctx, t, map[string]any{"flagged": true}, home.row(t, laptop, userHome9Inbox, letter.Subject))
		envelopes := func() int {
			t.Helper()
			count := 0
			for _, key := range laptop.bw9Outbox(ctx, t) {
				if bytes.Equal(key, queued.EffectKey) {
					count += 1
				}
			}
			return count
		}
		if count := envelopes(); count != 0 {
			t.Errorf("the store has %d envelopes of a message that waits on the desktop", count)
		}
		home.requireCopies(t, laptop, late, 0)

		// the desktop is closed as the laptop comes back, and finds the segment changed when it opens
		desktop.Stop(ctx, t)
		if run.Chaos {
			// the desktop is opened and closed once more while its store is away, and what waits on it waits on
			desktop.Start(ctx, t)
			// its mail opens moments after the app does, and the message has reached no prover
			home.await(ctx, t, "the waiting message on the desktop that started again", func() error {
				result, err := desktop.Mail(ctx, t).SendResult(ctx, sendId)
				if err != nil {
					return err
				}
				if len(result.Domains) != 1 || result.Domains[0].Outcome != sidecar.SmtpOutcomeQueued {
					return fmt.Errorf("its outcome is %+v", result)
				}
				return nil
			})
			if still := waiting(); len(still) != 1 || still[0].QueueId != entries[0].QueueId {
				t.Errorf("on the desktop that started again with the store away %d changes wait, not the one message", len(still))
			}
			home.requireCopies(t, desktop, late, 1)
			if count := envelopes(); count != 0 {
				t.Errorf("the store that is away has %d envelopes of the message", count)
			}
			desktop.Stop(ctx, t)
			run.AddFaults(1)
		}
		// a computer looks for messages to send each second, and one it has sent waits no more, so the first to claim this
		// message is held there, before it connects to anybody: the store is seen with the envelope still in it
		const claiming = "mail.outbox.claim.before"
		barriers := home.World.T3().Net().Barriers()
		if err := barriers.Arm(claiming, "", 0); err != nil {
			t.Fatal(err)
		}
		send := sync.OnceValue(func() error { return barriers.Release(claiming) })
		defer send()
		home.wake(t, laptop)
		desktop.Start(ctx, t)
		home.await(ctx, t, "the waiting message in the store", func() error {
			envelope, copies := envelopes(), 0
			for _, message := range laptop.Messages(ctx, t, "sent") {
				if message.Subject == late.Subject {
					copies += 1
				}
			}
			if copies < envelope {
				t.Fatal("the store has the message's envelope and no copy of it")
			}
			if copies != 1 || envelope != 1 {
				return fmt.Errorf("it has %d copies and %d envelopes", copies, envelope)
			}
			return nil
		})
		if err := barriers.AwaitHeld(ctx, claiming, ""); err != nil {
			t.Fatalf("no computer takes the message that waits in the store: %v", err)
		}
		if err := send(); err != nil {
			t.Fatal(err)
		}
		entry, found, err := evs().QueueEntry(entries[0].QueueId)
		if err != nil || !found || entry.State != sidecar.EvsQueueConflict || entry.Code != "PATH_CONFLICT" {
			t.Errorf("the change first queued ended as %+v, %t, %v", entry, found, err)
		}
		home.sent(t, desktop, pressed.Value, sdk.SidecarSendOutcomeSent)
		desktop.Stop(ctx, t)
		desktop.Start(ctx, t)
		home.requireTaken(t, late)
		home.answered = append(home.answered, late.Subject)
		for _, device := range []*bwApp{laptop, desktop} {
			// his inbox first, which an app that has just started shows once its mail is there
			if row := home.row(t, device, userHome9Inbox, letter.Subject); !row.Flagged {
				t.Errorf("the flag Sam set on the laptop is gone on the %s", device.Name)
			}
			home.requireCopies(t, device, late, 1)
			home.requireCopies(t, device, first, 1)
		}
		home.readsSent(t, laptop, late)
		if count := envelopes(); count > 1 {
			t.Errorf("the store has %d envelopes of one message", count)
		}
		done, err := desktop.Mail(ctx, t).SendResult(ctx, sendId)
		if err != nil || !bytes.Equal(done.EffectKey, queued.EffectKey) || len(done.Domains) != 1 || done.Domains[0].Outcome != sidecar.SmtpOutcomeSent ||
			done.Domains[0].UpdateTime.IsZero() {
			t.Errorf("the message the desktop proved: %+v, %v", done, err)
		}
		if entries := waiting(); len(entries) != 0 {
			t.Errorf("%d changes still wait on the desktop", len(entries))
		}

		// he sends the message for both again, unchanged, and each has it once
		home.sent(t, desktop, home.sends(t, desktop, both), sdk.SidecarSendOutcomeSent)
		home.requireTaken(t, both)
		home.answered, home.subjects = append(home.answered, both.Subject), append(home.subjects, both.Subject)
		for _, device := range []*bwApp{laptop, desktop} {
			home.requireInbox(t, device)
			home.requireCopies(t, device, both, 1)
			home.readsSent(t, device, both)
		}
		home.closes(t, laptop, desktop)
		home.finish(t, []*bwApp{laptop, desktop}, home.storeLog(laptop, desktop))
	})
}

// Sam makes his desktop the network's store. His laptop, which holds the mail, goes on receiving until he moves its
// island there, and then the desktop receives in its place, at the same address, with every message as it was. What the
// shop sends meanwhile waits with the shop or comes along, and is there once.
func TestE2eUserHome9ReceiverMoves(t *testing.T) {
	run := newUserVariantRun(t, "HOME-9", userVariantIsland)
	closing := newCaseClose(t, "HOME-9", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserHome9Settings(userVariantIsland)
		settings.Senders = true
		home := newUserHome9(t, run, closing, settings)
		ctx := home.ctx
		laptop := home.open(t, userHome9Laptop, sdk.SidecarHostClassDesktop, true)
		home.receiveOn(t, laptop)
		before := home.shopWrites(t, "the letter before", home.Address)
		home.shopDelivers(t, before)
		home.reads(t, laptop, before)

		// the desktop is the store, and the mail is still on the laptop, which receives
		desktop := home.open(t, userHome9Desktop, sdk.SidecarHostClassDesktop, true)
		home.standIsland(t, desktop)
		desktop.becomeStore(ctx, t)
		home.awaitListener(t, laptop, laptop, desktop)
		still := home.shopWrites(t, "the letter to the laptop", home.Address)
		home.shopDelivers(t, still)
		home.reads(t, laptop, still)

		// he joins the laptop to the store and moves its island there
		desktop.admit(ctx, t, laptop)
		home.await(ctx, t, "the laptop's word that its storage waits to move", func() error {
			if bar := home3Bar(ctx, t, laptop.app); bar.Kind != "waiting" {
				return fmt.Errorf("its bar reads %+v", bar)
			}
			return nil
		})
		between := home.shopWrites(t, "the letter between", home.Address)
		home.shopTries()
		migration := moveFeatAppNamed(ctx, t, laptop.app, laptop.Name, sidecar.SidecarMigrationMerge)
		closing.Screens().Showed(laptop.Name, "its move", migration.State)
		closing.Screens().Says(laptop.Name, "its move", "done")

		// the desktop receives in the laptop's place
		home.Receiver = desktop
		desktop.awaitServing(ctx, t)
		home.awaitListener(t, desktop, laptop, desktop)
		if status, err := laptop.Mail(ctx, t).Status(ctx); err != nil || status.Receiver.Listening || status.Receiver.Serving {
			t.Errorf("the laptop listens after its mail moved: %+v, %v", status, err)
		}
		home.awaitPlace(t, laptop, sdk.SidecarMailPlaceStore, false, "")
		home.route(t, home.Address)
		restartBwEdge(t, run, home.World)
		after := home.shopWrites(t, "the letter after", home.Address)
		home.shopDelivers(t, between, after)
		for _, device := range []*bwApp{desktop, laptop} {
			for _, letter := range []*userHome9Letter{before, still, between, after} {
				home.reads(t, device, letter)
			}
			home.requireInbox(t, device)
		}
		home.closes(t, desktop, laptop)
		// the desktop's own log, which the laptop's repos came into in the move's order: the mail's two, made there by the
		// laptop, and Sam's vault, merged into the desktop's own. The laptop makes itself an admin of that one, once: by itself
		// as soon as it holds the vault's key, or as the move comes to it, so the close takes that statement at any place
		state := desktop.app.Core().ConfigFollower().Client().State()
		statements, moved := []string{"key_register by " + desktop.Name, "indexer_set by " + desktop.Name, "sidecar_admit by " + desktop.Name}, 0
		vaults, administered := 0, 0
		for index := range migration.Repos.Len() {
			repo := migration.Repos.Get(index)
			kind := strings.ToLower(strings.TrimPrefix(repo.Kind, "REPO_KIND_"))
			switch {
			case kind == "mailcfg" || kind == "mailbox":
				statements, moved = append(statements, "repo_create("+kind+") by "+laptop.Name), moved+1
			case repo.Vault && repo.ClashId != nil:
				vaults += 1
				for clashIndex := range migration.Clashes.Len() {
					clash := migration.Clashes.Get(clashIndex)
					if clash.ClashId == nil || clash.ClashId.String() != repo.ClashId.String() {
						continue
					}
					vaultId, err := sidecar.ParseId(clash.WithRepoId.String())
					if err != nil {
						t.Fatal(err)
					}
					if slices.ContainsFunc(state.Repo(vaultId).GetAdmins(), func(admin *protocol.AclRepoAdminRow) bool {
						return bytes.Equal(admin.GetSidecarId(), laptop.sidecarId.Bytes()) && admin.GetRemovedAt() == 0
					}) {
						administered += 1
					}
				}
			}
			t.Logf("the move's repo %d is a %s, a vault %t, clashing %t", index, kind, repo.Vault, repo.ClashId != nil)
		}
		if moved != 2 || vaults != 1 {
			t.Errorf("the move lists %d of the mail's two repos and %d vaults that both had", moved, vaults)
		}
		if administered != vaults {
			t.Errorf("the laptop merged Sam's vault into the desktop's and is no admin of it")
		}
		home.finish(t, []*bwApp{desktop, laptop}, statements)
	})
}

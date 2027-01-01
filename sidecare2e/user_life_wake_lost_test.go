//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-7's wakes that go wrong: two networks' wakes reach one phone at once, a vendor fails one and loses one, the
// hour's limit is reached, and a phone's clock is hours off. Each time the phone's next open has everything, once.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

const life7ReportPath = "reports/tomorrow.txt"

// One of Sam's networks: its laptop, the repo its reports go to, and Sam's phone in it.
type life7Network struct {
	name    string
	network *WorldNetwork
	repoId  sidecar.Id
	phone   *life7Phone
}

// A verified network on Pro with one shared repo and one phone of platform.
func openLife7Network(ctx context.Context, t testing.TB, world *World, name string, phoneName string, platform string) *life7Network {
	t.Helper()
	network, err := world.AddNetwork(ctx, name, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
		t.Fatal(err)
	}
	self := &life7Network{name: name, network: network}
	if self.repoId, err = network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatal(err)
	}
	self.phone = self.addPhone(ctx, t, world, phoneName, platform)
	return self
}

// Enrolls a phone of Sam's in the network, which follows its reports.
func (self *life7Network) addPhone(ctx context.Context, t testing.TB, world *World, name string, platform string) *life7Phone {
	t.Helper()
	device := openCasePhone(ctx, t, world, nil, self.network.T3Network, name, nil, sdk.SidecarComponentEvs)
	userVariantCleanup(t, func() { device.close(t) })
	userFindAdmitPhone(ctx, t, self.network.Owner(), device.app)
	if _, err := device.app.Core().ConfigFollower().Client().WaitFor(ctx, self.network.Owner().Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	// a repo older than the phone: the laptop hands the phone its key once it is let in
	awaitPassiveVaultT3(t, ctx, name+"'s key for the reports", func(context.Context) (bool, error) {
		return device.app.Core().GkmRepoKeyHeld(self.repoId), nil
	})
	phone := openLife7Phone(ctx, t, world, device, name, platform)
	phone.lease(ctx, t, self.repoId, "reports")
	return phone
}

// What the case did in the network, for its close: its laptop let the phones in, and these are the report's versions.
func (self *life7Network) forClose(t testing.TB, phones []*life7Phone, versions ...*caseFileWrite) *caseNetwork {
	t.Helper()
	evs, err := self.network.Owner().EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	record := &caseNetwork{
		network: self.network.T3Network, client: self.network.Owner().Follower().Client(),
		deviceNames: map[sidecar.Id]string{self.network.Owner().Sidecar().Identity().SidecarId: "laptop"},
		files:       []*caseRepoFile{{repo: evs.Repo(self.repoId), path: life7ReportPath, versions: versions}},
		statements:  []string{"repo_create by laptop", "repo_grant by laptop"},
		// the phones may ask the laptop for a session
		reached: true,
	}
	for _, phone := range phones {
		record.deviceNames[phone.sidecarId] = phone.name
		record.statements = append(record.statements, "sidecar_admit by laptop")
	}
	return record
}

// The laptop writes the report, which wakes the network's phones.
func (self *life7Network) report(ctx context.Context, t testing.TB, body string) *sidecar.EvsFileInfo {
	t.Helper()
	evs, err := self.network.Owner().EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	return userLifeWakeWrite(ctx, t, evs.Repo(self.repoId), self.network.Owner().Sidecar().Identity().SidecarId, life7ReportPath, body)
}

// The network's phone shows the report as the laptop signed it.
func (self *life7Network) shows(ctx context.Context, t testing.TB, phone *life7Phone, body string, file *sidecar.EvsFileInfo) {
	t.Helper()
	phone.read(ctx, t, userTeam6SdkId(t, self.repoId), self.network.Owner().Sidecar().Identity().SidecarId, life7ReportPath, body, file)
}

// Writes the report and reads it back as it was signed.
func life7Write(ctx context.Context, repo *sidecar.EvsRepo, body string) (*sidecar.EvsFileInfo, error) {
	ack, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: life7ReportPath, Content: strings.NewReader(body), Size: int64(len(body))})
	if err != nil {
		return nil, err
	}
	var read bytes.Buffer
	file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: life7ReportPath, Fresh: true, Version: ack.PathVersion}, &read)
	if err != nil {
		return nil, err
	}
	if file.PushId != ack.PushId || read.String() != body {
		return nil, fmt.Errorf("version %d reads back as %q", ack.PathVersion, read.String())
	}
	return file, nil
}

// Whether the phone gets anything of the reports in repoId.
func (self *life7Phone) canRead(ctx context.Context, repoId sidecar.Id) bool {
	var read bytes.Buffer
	_, err := self.phone.app.Core().EvsClient().Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: life7ReportPath, Fresh: true}, &read)
	return err == nil || 0 < read.Len()
}

// Requires the wake for file to have settled as result, with that many messages put to the vendor for it.
func (self *life7Phone) wantReport(ctx context.Context, t testing.TB, repoId sidecar.Id, file *sidecar.EvsFileInfo, result pushservice.WakeSettledResult, submissions int) {
	t.Helper()
	queued := userLifeRetirementQueued(ctx, t, self.userLifeWakePhone, repoId, file)
	settled := queued.awaitSettlement(ctx, t, self.userLifeWakePhone, self.name)
	if !settled.Acked || settled.Result != result {
		t.Fatalf("%s's wake for the report settled as %+v, want %s", self.name, settled, result)
	}
	if count := userLifeRetirementVendorCount(self.userLifeWakePhone, queued.version, self.before); count != submissions {
		t.Fatalf("the vendor was sent %d messages for the report, want %d", count, submissions)
	}
	self.cursor = queued.hintId
}

// Sam's one phone is in a network at home and in one at work, with one registration at its maker's push service. With chaos
// evs fails the first request of the app in one of them when it opens on both networks' news.
func TestE2eUserLife7TwoNetworks(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-7", "default")
	closing := newCaseClose(t, "LIFE-7", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
			closing.join(settings)
		})
		// after the phones, which close first
		userVariantCleanup(t, world.Close)
		userVariantCleanup(t, space.Close)
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		home := openLife7Network(ctx, t, world, "sam-home", "sam's phone at home", sdk.SidecarPushPlatformApns)
		work := openLife7Network(ctx, t, world, "sam-work", "sam's phone at work", sdk.SidecarPushPlatformApns)
		if home.phone.clientId == work.phone.clientId {
			t.Fatal("the phone's two networks know it by one client")
		}
		// one phone: one app, one token, one vendor
		work.phone.vendor = home.phone.vendor
		work.phone.setToken(ctx, t, home.phone.token)
		networks := []*life7Network{home, work}
		for _, network := range networks {
			expectLife7Unanswered(t, closing, network.network.Owner(), network.phone.userLifeWakePhone)
		}
		sender := startLife7Sender(ctx, t, world, func(settings *pushservice.WakeSenderSettings) {
			// production's three an hour, which the fourth report meets
			settings.ApnsWindowMaxCount = pushservice.DefaultWakeSenderSettings().ApnsWindowMaxCount
			settings.RetryBackoff = 50 * time.Millisecond
		}, home.phone, work.phone)
		defer sender.Close()

		// 1. Both networks have news at once. A message says neither which network nor what, so the phone looks in both.
		for _, network := range networks {
			network.phone.rest(ctx, t)
		}
		bodies := map[*life7Network]string{home: "The stove is mended.", work: "The workshop starts at nine."}
		type written struct {
			network *life7Network
			file    *sidecar.EvsFileInfo
			err     error
		}
		files, done := map[*life7Network]*sidecar.EvsFileInfo{}, make(chan written, len(networks))
		for _, network := range networks {
			evs, err := network.network.Owner().EvsClient()
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				file, err := life7Write(ctx, evs.Repo(network.repoId), bodies[network])
				done <- written{network: network, file: file, err: err}
			}()
		}
		for range networks {
			report := <-done
			if report.err != nil {
				t.Fatalf("write %s's report: %v", report.network.name, report.err)
			}
			files[report.network] = report.file
		}
		for _, network := range networks {
			network.phone.wantReport(ctx, t, network.repoId, files[network], pushservice.WakeSettledSent, 1)
		}
		for index, network := range networks {
			over := run.Disturb(t, world, uint64(index), uint64(len(networks)), sidecart3.T3ApiFault{Service: WorldBlockEvs, Status: run.faultStatus(uint64(len(networks))), Count: 1,
				Match: userAskedBy(sidecar.Id(network.phone.clientId))})
			network.phone.reopen(ctx, t)
			network.shows(ctx, t, network.phone, bodies[network], files[network])
			over()
			other := networks[0]
			if network == other {
				other = networks[1]
			}
			if network.phone.canRead(ctx, other.repoId) {
				t.Errorf("the phone in %s reads the reports of %s", network.name, other.name)
			}
		}

		// 2. The vendor fails home's message once, then takes it. It takes work's too, and loses it.
		for _, network := range networks {
			network.phone.rest(ctx, t)
		}
		home.phone.vendor.Answer(&pushservice.WakeVendorResult{Outcome: pushservice.WakeVendorRetry, Status: http.StatusServiceUnavailable, Reason: "ServiceUnavailable"})
		const mended, lost = "The stove is mended and paid for.", "The workshop starts at ten."
		file := home.report(ctx, t, mended)
		home.phone.wantReport(ctx, t, home.repoId, file, pushservice.WakeSettledSent, 2)
		lostFile := work.report(ctx, t, lost)
		work.phone.wantReport(ctx, t, work.repoId, lostFile, pushservice.WakeSettledSent, 1)
		home.phone.reopen(ctx, t)
		home.shows(ctx, t, home.phone, mended, file)
		// nobody told the app of work's report: Sam opens it an hour later, for something else
		work.phone.reopen(ctx, t)
		work.shows(ctx, t, work.phone, lost, lostFile)

		// 3. The hour's messages are used up. The report is there at the next open all the same.
		for index, body := range []string{"The stove is lit.", "The stove is out."} {
			home.phone.rest(ctx, t)
			file := home.report(ctx, t, body)
			result, submissions := pushservice.WakeSettledSent, 1
			if index == 1 {
				result, submissions = pushservice.WakeSettledCapped, 0
			}
			home.phone.wantReport(ctx, t, home.repoId, file, result, submissions)
			home.phone.reopen(ctx, t)
			home.shows(ctx, t, home.phone, body, file)
		}
		for _, wake := range home.phone.vendor.Submissions() {
			if string(wake.Body) != life7WakeBody(sdk.SidecarPushPlatformApns, wake.Token, sdk.SidecarWakeClassEvs, wake.Payload.Version) || wake.Token != home.phone.token {
				t.Errorf("the phone's vendor was sent %q", wake.Body)
			}
		}

		reports := func(bodies ...string) (versions []*caseFileWrite) {
			for _, body := range bodies {
				versions = append(versions, &caseFileWrite{deviceName: "laptop", byteCount: len(body)})
			}
			return
		}
		closing.expect(home.forClose(t, []*life7Phone{home.phone}, reports(bodies[home], mended, "The stove is lit.", "The stove is out.")...),
			work.forClose(t, []*life7Phone{work.phone}, reports(bodies[work], lost)...))
		lifePlant(world, home.phone.name, "home's report", mended)
		lifePlant(world, work.phone.name, "work's report", lost)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// How long a phone's resident may outlive its connection. Each device compares its log's head with the others' as it
// opens (DESIGN 6.4), so one may be at a phone that falls asleep: connect sends that on until its acknowledgement or its
// handshake is a minute late, and what is sent to a client holds its resident.
const life7ResidentLimit = 2 * time.Minute

// Accounts for the comparisons that laptop, or another of the phones, had begun with one of the network's phones as it
// fell asleep, or that a phone had begun as it fell asleep itself, whose handshake nobody answers any more. The network
// has no other device to ask one. A phone opened again may also come into the middle of what its last run was sent: it
// refuses that end, and the two agree anew at once. What it is handed of a comparison is the opening, 0, then the
// question, sealed for its last run, and then the first word of a new handshake. It waits for the opening if its last
// run took that, and otherwise for the question, which it cannot open and which a sender asleep by now does not seal
// anew.
func expectLife7Unanswered(t testing.TB, closing *caseClose, laptop *sidecart3.T3Device, phones ...*userLifeWakePhone) {
	t.Helper()
	clients := []string{}
	for _, phone := range phones {
		clients = append(clients, regexp.QuoteMeta(phone.clientId.String()))
	}
	askers := append(slices.Clone(clients), regexp.QuoteMeta(laptop.Sidecar().Identity().ClientId.String()))
	asleep, asking := "("+strings.Join(clients, "|")+")", "("+strings.Join(askers, "|")+")"
	for _, end := range [][2]string{
		{"another device began a session with a phone as it fell asleep", `\[tls\]` + asking + ` client c=false ` + asleep + caseHandshakeUnanswered},
		{"a phone fell asleep in the middle of a session it had begun", `\[tls\]` + asking + ` server c=false ` + asleep + caseHandshakeUnanswered},
		{"a phone opened again came into the middle of what it was being sent",
			`\] \[r\]` + asleep + `<-` + asking + ` s\([0-9a-f-]+\) exit gap timeout expected=[01] `},
		{"a phone opened again refuses the end of a handshake its last run began",
			`\[tls\]` + asleep + ` (server|client) c=(true|false) ` + asking + ` completeHandshake failed: local error: tls: bad record MAC$`},
	} {
		if err := closing.Surprises().Expect(end[0], sidecartest.CaseSurpriseError, end[1], 0, 2*len(phones)); err != nil {
			t.Fatal(err)
		}
	}
}

// Sam's iPhone runs three hours fast and the Android phone three hours slow, as after a flight with the time set by
// hand. Each still learns of a report and shows it. What it signs meanwhile evs refuses (§11.8: a statement's time is
// within ten minutes of evs's), and takes once Sam has set the clock right. With chaos the word that evs took it is lost for
// one of the two.
func TestE2eUserLife7WrongClock(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-7", "default")
	closing := newCaseClose(t, "LIFE-7", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
			closing.join(settings)
		})
		// after the phones, which close first
		userVariantCleanup(t, world.Close)
		userVariantCleanup(t, space.Close)
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		network := openLife7Network(ctx, t, world, "sam-clocks", "the iphone", sdk.SidecarPushPlatformApns)
		iphone, android := network.phone, network.addPhone(ctx, t, world, "the android phone", sdk.SidecarPushPlatformFcm)
		phones := []*life7Phone{iphone, android}
		expectLife7Unanswered(t, closing, network.network.Owner(), iphone.userLifeWakePhone, android.userLifeWakePhone)
		sender := startLife7Sender(ctx, t, world, nil, phones...)
		defer sender.Close()
		clock := sidecartest.NewCaseClock(nil, nil)
		wrong := []*sidecartest.CaseClock{clock.Skewed(iphone.name, 3*time.Hour), clock.Skewed(android.name, -3*time.Hour)}
		for index, phone := range phones {
			phone.rest(ctx, t)
			phone.device.setClock(wrong[index])
		}

		const body = "The workshop starts at nine."
		evs, err := network.network.Owner().EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		for index, phone := range phones {
			phone.countFromHere(ctx, t)
			file := network.report(ctx, t, body)
			phone.wantReport(ctx, t, network.repoId, file, pushservice.WakeSettledSent, 1)
			phone.reopen(ctx, t)
			network.shows(ctx, t, phone, body, file)

			// Sam writes back. A write from a fast clock is sent again until evs's clock is there. One from a slow clock
			// is refused, once the phone has signed it anew PushRebuildCount times, a second apart.
			answer, reports := "Read on "+phone.name+".", phone.phone.app.Core().EvsClient().Repo(network.repoId)
			attempt, stop := context.WithTimeout(ctx, 30*time.Second)
			_, err := life7Write(attempt, reports, answer)
			stop()
			if stale := sidecar.IsEvsRefusal(err, protocol.EvsRefusalCode_EVS_REFUSAL_TIME_STALE); err == nil || stale != (phone == android) {
				t.Errorf("evs answered %s, whose clock is wrong, with %v", phone.name, err)
			}
			var kept bytes.Buffer
			if head, err := evs.Repo(network.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: life7ReportPath, Fresh: true}, &kept); err != nil || head.PushId != file.PushId || kept.String() != body {
				t.Fatalf("the laptop reads %q after %s's refused answer: %v", kept.String(), phone.name, err)
			}

			// Sam sets the clock right and writes it again, and the laptop reads it as the phone's
			wrong[index].SetSkew(0)
			over := run.Disturb(t, world, uint64(index), uint64(len(phones)), userLostPush(1, network.repoId))
			written, err := life7Write(ctx, reports, answer)
			if err != nil {
				t.Fatalf("answer from %s, whose clock is right again: %v", phone.name, err)
			}
			over()
			userTeam1AwaitReadable(ctx, t, evs.Repo(network.repoId), life7ReportPath, written.Version)
			var read bytes.Buffer
			onLaptop, err := evs.Repo(network.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: life7ReportPath, Fresh: true, Version: written.Version}, &read)
			if err != nil || read.String() != answer || onLaptop.SignerSidecarId != phone.sidecarId {
				t.Fatalf("the laptop reads %q of %s's answer: %v", read.String(), phone.name, err)
			}
			// the answer wakes the phones still asleep as well. Their word of it settles first, or it and the next report
			// come in one wake
			for _, asleep := range phones[index+1:] {
				settled := userLifeRetirementQueued(ctx, t, asleep.userLifeWakePhone, network.repoId, onLaptop).awaitSettlement(ctx, t, asleep.userLifeWakePhone, asleep.name)
				if !settled.Acked {
					t.Fatalf("%s's wake for the answer settled as %+v", asleep.name, settled)
				}
			}
		}
		for _, phone := range phones {
			phone.checkMessages(t, sdk.SidecarWakeClassEvs)
		}
		versions := []*caseFileWrite{}
		for _, phone := range phones {
			versions = append(versions, &caseFileWrite{deviceName: "laptop", byteCount: len(body)},
				&caseFileWrite{deviceName: phone.name, byteCount: len("Read on " + phone.name + ".")})
		}
		closing.expect(network.forClose(t, phones, versions...))
		lifePlant(world, phones[0].name, "the report", body)
		closing.finish(ctx, t)
		run.Complete()
	})
}

//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-6's servers: each block is taken down and started again on the new release while people push, take mail, open a
// published page, call a tool and look up a name. EVS goes from an older stock executable to this build; the other
// blocks have no older executable the world can run, so they come back on this build's.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/evshost"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// An answer the client was given and could not act on: a wrong one, or a refusal that isn't one of the service's own.
var errLife6Unreadable = errors.New("an answer no client can act on")

// One person's work, which goes on for as long as the blocks are updated: piece after piece, each tried until its
// service takes it.
type life6Work struct {
	name string
	// does piece index once
	step func(ctx context.Context, index int) error

	stateLock sync.Mutex
	// when the newest try began, and whether it still runs
	begunAt time.Time
	trying  bool
	// how many pieces were taken, and when the newest one that was had started
	taken   int
	takenAt time.Time
	// how many tries failed, and how many of them in a way no client can act on
	failed     int
	unreadable []error
	reasons    map[string]int
}

// Repeats the step until ctx ends, and keeps when one last succeeded and why the others failed.
func (self *life6Work) run(ctx context.Context) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for index := 0; ctx.Err() == nil; {
		startedAt := time.Now()
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.begunAt, self.trying = startedAt, true
		}()
		err := self.step(ctx, index)
		if ctx.Err() != nil {
			return
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.trying = false
			if err == nil {
				index += 1
				self.taken, self.takenAt = self.taken+1, startedAt
				return
			}
			self.failed += 1
			if errors.Is(err, errLife6Unreadable) {
				self.unreadable = append(self.unreadable, err)
			}
			if text := err.Error(); len(self.reasons) < 32 || self.reasons[text] != 0 {
				self.reasons[text] += 1
			}
		}()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// When the newest piece that was taken had begun.
func (self *life6Work) newestTaken() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.takenAt
}

// Whether a try runs now or began after at.
func (self *life6Work) triedSince(at time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.trying || self.begunAt.After(at)
}

// The published page: its name, the key its visitor pins and what it answers.
type life6Page struct {
	serverName string
	spkiSha256 []byte
	answer     func(line []byte) []byte
}

// Publishes a raw tls/ page of network's last device, as TestE2eWorldSmoke does, until the test ends.
func publishLife6Page(ctx context.Context, t testing.TB, world *World, settings *worldSmokeSettings, network *WorldNetwork) *life6Page {
	t.Helper()
	device := network.Clients[len(network.Clients)-1]
	if err := world.VerifyNetwork(ctx, network, true, settings.Tls); err != nil {
		t.Fatalf("%s's Pro balance: %v", network.Name, err)
	}
	if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), settings.TlsAclPolicy(time.Now().Add(settings.TlsGrantLife))); err != nil {
		world.FailProgress(t, "the page's grant", err, nil)
	}
	zone, err := worldDeviceZone(ctx, network.Owner())
	if err != nil {
		t.Fatal(err)
	}
	if err := world.IssueTlsCertificateRow(ctx, device, zone, settings.Tls); err != nil {
		t.Fatalf("%s's certificate row: %v", device.Name, err)
	}
	if err := world.StartSockets(ctx, device); err != nil {
		t.Fatal(err)
	}
	if _, err := world.InstallApprovalGate(ctx, device); err != nil {
		t.Fatal(err)
	}
	listener, err := world.Listen(ctx, device, "tls/443/"+settings.TlsHost, &sidecar.SocketListenSettings{AppMode: "raw"}, settings.Tls)
	if err != nil {
		world.FailProgress(t, "the page's listener", err, nil)
	}
	page := &life6Page{serverName: worldTlsServerName(settings.TlsHost, zone.Apex()), answer: func(line []byte) []byte {
		return fmt.Appendf(nil, "%s: %s\n", device.Name, line)
	}}
	echo, err := worldServeTlsEcho(device, listener, page.serverName, page.answer, settings.Tls)
	if err != nil {
		listener.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		listener.Close()
		echo.Wait()
	})
	if page.spkiSha256, err = worldTlsKeySpkiSha256(device); err != nil {
		t.Fatal(err)
	}
	return page
}

// Every block is down for a moment and comes back on the new release while five people's work goes on. What a service
// took is there afterwards, once, for another device; what it did not take was refused in words a client acts on; and
// each network was charged for what it used. With chaos one block's new release ends once more under everybody's work.
func TestE2eUserLife6EveryBlock(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-6", "two-versions")
	closing := newCaseClose(t, "LIFE-6", nil)
	closing.leaveOut("the case reads each push and each message back once, by its version and its subject", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case holds each network's debits to its meters itself, to the byte", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case files no approval and no erasure, and reads its writes back from a second device", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case has no app: a push, a sender, a visitor, a program and a resolver each read their own answers", sidecartest.CaseCheckScreen)
	closing.leaveOut("the case stops each service under its callers, and both sides say so in their logs", sidecartest.CaseCheckSurprises)
	olderPath, olderDigest := os.Getenv("UR_LIFE6_EVS_OLDER_BINARY"), os.Getenv("UR_LIFE6_EVS_OLDER_SHA256")
	if olderPath == "" || olderDigest == "" {
		t.Skip("requires the older pinned stock EVS binary and its SHA-256 digest")
	}
	requireLoopbackOnly(t, "the EVS process fixture")
	older := copyLife6EvsArtifact(t, olderPath, olderDigest, life6EvsOlderServer)
	smoke := defaultWorldSmokeSettings()
	e2eTestEnv().Run(t, func(t testing.TB) {
		var clusters []*server.FileClusterConfig
		settings := DefaultWorldSettings()
		settings.Blocks = slices.DeleteFunc(slices.Clone(settings.Blocks), func(name string) bool { return name == WorldBlockEvs })
		settings.NetworkCount, settings.ClientsPerNetwork = 2, 3
		settings.EvsInstanceFormat = sidecar.EvsRepoFormat1
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.Net = sidecart3.DefaultSettings()
		settings.T3.Net.ObserveFileClusters = func(configs []*server.FileClusterConfig) { clusters = configs }
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 9*time.Minute)
		defer cancel()

		// yesterday's EVS, as its own process on the world's stores
		process := newLife6EvsProcessFixture(ctx, t, world, clusters)
		configHome := filepath.Join(process.home, "config")
		for name, text := range map[string]string{
			evshost.BlockConfigFileName: fmt.Sprintf("instance_format: %d\n", sidecar.EvsRepoFormat1),
			"sidecar.yml": worldSidecarYaml(world.urnetworkEdge, settings.Push, settings.AclContractGate,
				append(slices.Clone(settings.SidecarYamlLines), "  format2: {enabled: false, purge: observe, drop: observe}"))(nil),
		} {
			if err := os.WriteFile(filepath.Join(configHome, name), []byte(text), 0o600); err != nil {
				t.Fatalf("write the older EVS's %s: %v", name, err)
			}
		}
		evs, err := world.newBlock(WorldBlockEvs)
		if err != nil {
			t.Fatal(err)
		}
		newRelease, startup := evs.run, &life6EvsStartupLog{}
		evs.run = func(ctx context.Context, listeners *worldBlockListeners) error {
			return process.run(ctx, older, listeners, startup)
		}
		world.blocks = append([]*worldBlock{evs}, world.blocks...)
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("start the older EVS: %v (its startup reached %v)", err, startup.stages())
		}

		networks, err := world.AddNetworks(ctx, nil)
		if err != nil {
			world.FailProgress(t, "the enrollment", err, nil)
		}
		office, shop := networks[0], networks[1]
		if _, err := world.SaveAclPolicy(ctx, office, office.Owner(), worldAclPolicy(append([]string{smoke.DnsAclGrant}, smoke.Mail.AclGrants...)...)); err != nil {
			world.FailProgress(t, "the office's grants", err, nil)
		}
		repoId, err := office.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			world.FailProgress(t, "the office's repo", err, nil)
		}
		for _, device := range office.Clients {
			if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, smoke.Keys); err != nil {
				t.Fatalf("%s cannot open the office's repo: %v", device.Name, err)
			}
		}
		mailbox := worldSmokeMailInbound(t, world, smoke, office)
		page := publishLife6Page(ctx, t, world, smoke, shop)
		zone, err := worldDeviceZone(ctx, office.Owner())
		if err != nil {
			t.Fatal(err)
		}
		recordName := smoke.DnsRecordHost + "." + zone.Apex()
		if _, err := world.SetDnsRecord(ctx, office.Owner(), &sidecar.DnsRecordUpsert{Name: recordName, Type: "TXT", Values: []string{smoke.DnsRecordText}}, nil); err != nil {
			world.FailProgress(t, "the office's name", err, nil)
		}
		if _, err := world.AwaitDnsAnswer(ctx, recordName, dns.TypeTXT, func(answer *dns.Msg) bool {
			return dnsAnswerHoldsSignedTxt(answer, recordName, smoke.DnsRecordText)
		}, nil); err != nil {
			t.Fatal(err)
		}

		// the pushes
		writer, reader := office.Clients[0], office.Clients[1]
		writerEvs, err := writer.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		readerEvs, err := reader.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		pushed := map[int]*sidecar.EvsWriteResult{}
		pushPath := func(index int) string { return fmt.Sprintf("rollout/%03d.txt", index) }
		pushText := func(index int) string { return fmt.Sprintf("the office's note %d\n", index) }
		push := func(ctx context.Context, index int) error {
			text := pushText(index)
			result, err := writerEvs.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: pushPath(index), Content: strings.NewReader(text), Size: int64(len(text))})
			if err == nil {
				pushed[index] = result
				return nil
			}
			if refusal, ok := sidecar.EvsErrorOf(err); ok && refusal.Status < http.StatusInternalServerError {
				return fmt.Errorf("%w: the push of %s: %w", errLife6Unreadable, pushPath(index), err)
			}
			return err
		}

		// the mail, from an internet sender that tries a message again until it is taken
		receiverKey, err := office.Clients[len(office.Clients)-1].Sidecar().TlsDeviceKey()
		if err != nil {
			t.Fatal(err)
		}
		receiverSpki := receiverKey.SpkiSha256()
		mailDns, err := world.AwaitMailDns(ctx, strings.TrimSuffix(zone.Apex(), "."), [][]byte{receiverSpki[:]}, nil)
		if err != nil {
			t.Fatal(err)
		}
		mailSettings := *smoke.Mail.Mail
		// a sender waits minutes for the word on its message, which stands only once evs has it (RFC 5321 4.5.3.2.6)
		mailSettings.DeliveryTimeout = time.Minute
		mailSubject := func(index int) string { return fmt.Sprintf("Order %03d", index) }
		mailed := 0
		// how often a session ended between a message's last byte and the word on it, so that its sender sent it again
		// and the mailbox may rightly hold both (§15.5)
		cuts := map[int]int{}
		deliver := func(ctx context.Context, index int) error {
			message := worldMailMessageBytes(smoke.Mail.Sender, mailbox.Address, mailSubject(index), fmt.Sprintf("order-%03d@sender.example", index), smoke.Mail.Body)
			err := world.DeliverMail(ctx, &WorldMailDelivery{Dns: mailDns, From: smoke.Mail.Sender, To: []string{mailbox.Address}, Message: message}, &mailSettings)
			if err == nil {
				mailed = index + 1
				return nil
			}
			if mailCutAfterData(err) {
				cuts[index] += 1
			}
			// a sender gives a message back to its writer on a permanent refusal
			if reply := (&textproto.Error{}); errors.As(err, &reply) && 500 <= reply.Code {
				return fmt.Errorf("%w: the message %q: %w", errLife6Unreadable, mailSubject(index), err)
			}
			return err
		}

		// the page's visitor
		request := []byte(smoke.TlsRequest)
		visitSettings := *smoke.Tls
		visitSettings.VisitTimeout = 10 * time.Second
		visit := func(ctx context.Context, index int) error {
			answer, err := world.VisitTls(ctx, page.serverName, page.spkiSha256, request, &visitSettings)
			if err == nil && !bytes.Equal(answer, bytes.TrimSuffix(page.answer(request), []byte("\n"))) {
				return fmt.Errorf("%w: the page answered %q", errLife6Unreadable, answer)
			}
			return err
		}

		// a program's call of a tool
		mcpOrigin := world.T3().Api().ServiceOrigin(WorldBlockMcp)
		accessToken, _, err := oauth.MintAccessToken(&oauth.MintAccessTokenArgs{
			UserId: office.OwnerUserId, NetworkId: office.NetworkId, ClientId: "e2e-world", Audience: mcpOrigin, Scopes: []string{oauth.ScopeMcpRead},
		})
		if err != nil {
			t.Fatal(err)
		}
		call := func(ctx context.Context, index int) error {
			status, answer := worldCall(ctx, world, http.MethodPost, mcpOrigin+"/", accessToken, smoke.McpToolsListBody)
			listed := &struct {
				Result struct {
					Tools []struct {
						Name string `json:"name"`
					} `json:"tools"`
				} `json:"result"`
			}{}
			switch {
			case status == http.StatusOK && json.Unmarshal(answer, listed) == nil && 0 < len(listed.Result.Tools):
				return nil
			case status == http.StatusServiceUnavailable || status == 0:
				return fmt.Errorf("the tool's service answered %d: %.200s", status, answer)
			}
			return fmt.Errorf("%w: the tool's service answered %d: %.200s", errLife6Unreadable, status, answer)
		}

		// a resolver's question
		resolve := func(ctx context.Context, index int) error {
			answer, err := world.DnsQuery(ctx, recordName, dns.TypeTXT, nil)
			switch {
			case err != nil:
				return err
			case dnsAnswerHoldsSignedTxt(answer, recordName, smoke.DnsRecordText):
				return nil
			case answer.Rcode == dns.RcodeServerFailure:
				return errors.New("the name's server failed the question")
			}
			return fmt.Errorf("%w: the name reads %v", errLife6Unreadable, answer)
		}

		works := []*life6Work{
			{name: "the pushes", step: push}, {name: "the mail", step: deliver}, {name: "the page's visits", step: visit},
			{name: "the tool's calls", step: call}, {name: "the name's lookups", step: resolve},
		}
		workCtx, stopWork := context.WithCancel(ctx)
		defer stopWork()
		var running sync.WaitGroup
		defer running.Wait()
		defer stopWork()
		for _, work := range works {
			work.reasons = map[string]int{}
			running.Go(func() { work.run(workCtx) })
		}
		describe := func() string {
			lines := []string{}
			for _, work := range works {
				func() {
					work.stateLock.Lock()
					defer work.stateLock.Unlock()
					lines = append(lines, fmt.Sprintf("%s: %d taken, the newest begun at %s, %d refused", work.name, work.taken, work.takenAt.Format("15:04:05.000"), work.failed))
					for reason, count := range work.reasons {
						lines = append(lines, fmt.Sprintf("  %d times: %s", count, reason))
					}
				}()
			}
			return strings.Join(lines, "\n")
		}
		// every work goes on: each had a piece taken that it began after from
		goesOn := func(phase string, from time.Time) {
			t.Helper()
			phaseCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			if err := s5Wait(phaseCtx, func() error {
				for _, work := range works {
					if !work.newestTaken().After(from) {
						return fmt.Errorf("%s did not go on", work.name)
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("%s: %v\n%s", phase, err, describe())
			}
		}
		goesOn("before the update", time.Now())
		interrupt := func(block *worldBlock) {
			t.Helper()
			name, runs := block.Name(), block.RunCount()
			if err := world.Stop(name); err != nil {
				t.Fatalf("stop %s for its update: %v", name, err)
			}
			if name == WorldBlockEvs {
				evs.run = newRelease
			}
			// Everybody meets the network without it. A device's push waits for its service by itself, one begun as it
			// stopped too, so what counts is a try that is still open or began since, not one that ended.
			down := time.Now()
			awaitPassiveVaultT3(t, ctx, "each person's work to be tried while "+name+" is updated", func(context.Context) (bool, error) {
				for _, work := range works {
					if !work.triedSince(down) {
						return false, nil
					}
				}
				return true, nil
			})
			if err := world.Start(name); err != nil {
				world.FailProgress(t, name+"'s start on the new release", err, nil)
			}
			if block.RunCount() != runs+1 {
				t.Fatalf("%s ran %d times after its update", name, block.RunCount())
			}
			goesOn("after "+name+"'s update", time.Now())
			t.Logf("%s was updated and all five went on", name)
		}
		for index, block := range world.blocks {
			interrupt(block)
			if run.Picks(uint64(index), uint64(len(world.blocks))) {
				interrupt(block)
				run.AddFaults(1)
			}
		}
		stopWork()
		running.Wait()
		t.Logf("the work across the update:\n%s", describe())
		for _, work := range works {
			for _, err := range work.unreadable {
				t.Errorf("%s: %v", work.name, err)
			}
		}

		// nothing a service took is lost, and another device has it once
		for index, result := range pushed {
			var content bytes.Buffer
			info, err := readerEvs.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: pushPath(index), Fresh: true, Version: result.PathVersion}, &content)
			if err != nil || content.String() != pushText(index) || info.PushId != result.PushId || info.Version != result.PathVersion {
				t.Errorf("%s reads %s as %q at %+v after the update, not as push %s: %v", reader.Name, pushPath(index), content.String(), info, result.PushId, err)
			}
			closing.Screens().Showed(reader.Name, pushPath(index), content.String())
		}
		if len(pushed) == 0 || mailed == 0 {
			t.Fatalf("%d pushes and %d messages were taken", len(pushed), mailed)
		}
		newest, err := world.AwaitMailMessage(ctx, mailbox.Reader, mailbox.Mail, mailSubject(mailed-1), nil, smoke.Mail.Mail)
		if err != nil {
			t.Fatal(err)
		}
		if text := strings.TrimSpace(newest.Read.Text); text != strings.TrimSpace(smoke.Mail.Body) {
			t.Errorf("the office reads its newest message as %q", text)
		}
		closing.Screens().Showed(mailbox.Reader.Name, "mail", newest.Read.Text)
		listed := map[string]int{}
		var after *sidecar.MailListCursor
		for {
			page, err := mailbox.Mail.List(ctx, &sidecar.MailListArgs{Limit: 100, After: after})
			if err != nil {
				t.Fatalf("list the office's mail: %v", err)
			}
			for _, entry := range page.Entries {
				listed[entry.Entry.GetSubject()] += 1
			}
			if after = page.Next; after == nil {
				break
			}
		}
		for index := range mailed {
			if count := listed[mailSubject(index)]; count < 1 || 1+cuts[index] < count {
				t.Errorf("%q was taken once, after %d sessions cut before their answer, and the mailbox holds it %d times", mailSubject(index), cuts[index], count)
			}
		}

		// each network paid for what it used, to the byte
		for _, name := range smoke.FinalDrainBlocks {
			if err := world.Restart(name); err != nil {
				world.FailProgress(t, name+"'s restart for its drain", err, nil)
			}
		}
		ledgers, err := world.ReadLedgers(ctx, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		for _, network := range networks {
			ledger := ledgers.Networks[network.NetworkId]
			if ledger == nil || ledger.DebitedByteCount() <= 0 || ledger.BalanceByteCount < 0 || ledgers.Meters.TotalByteCount(network.NetworkId) != ledger.DebitedByteCount() {
				t.Errorf("%s's balances after the update: %+v, its meters: %s", network.Name, ledger, ledgers.Meters.Describe(network.NetworkId))
			}
		}

		capture := closing.currentCapture()
		for index := range pushed {
			closing.Plant(capture, "a note", strings.TrimSpace(pushText(index)))
		}
		closing.Plant(capture, "a message", strings.TrimSpace(smoke.Mail.Body))
		closing.finish(ctx, t)
		run.Complete()
	})
}

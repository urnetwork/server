//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DAY-4 on every capability: the churn load's networks store files, mail, publish, name hosts, order certificates and
// bridge subnets, and every hosted block goes away at once. TestE2eUserDay4 holds the twenty people's hour, with its
// revocations, quota, balance and provider; its world runs evs and gkm alone.
package sidecare2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The hosted blocks a capability of the day goes through.
func userDay4EveryBlock() []string {
	return []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge, WorldBlockSmtpedge, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
}

// Work that a person or a sender outside began while the blocks were away.
type userDay4Waiting struct {
	what string
	// nothing can do it before the blocks are back
	held bool
	done chan error
}

// Every hosted block stops at once between two rounds of mixed load. Each capability is refused, what was begun
// meanwhile is done once each when the blocks return, and the round after it, with restarts of its own underneath,
// uses each capability again. The churn load then reconciles every mailbox, zone, certificate row and ledger.
func TestE2eUserDay4EveryBlock(t *testing.T) {
	settings := defaultChurnLoadSettings()
	if _, replay := os.LookupEnv(worldBurstSeedEnv); !replay {
		settings.Bursts.Seed = day4DefaultSeed
	}
	if settings.Bursts.seedError != nil {
		t.Fatal(settings.Bursts.seedError)
	}
	settings.Seed, settings.Bridge.Seed = settings.Bursts.Seed, settings.Bursts.Seed
	settings.RoundCount = 2
	qualification := userDay4QualificationFor(t, settings.Seed)
	closing := newCaseClose(t, "DAY-4", defaultPebbleCaseCloseSettings("DAY-4"))
	settings.World = closing.join
	settings.AtEnd = func(churn *churnLoadCase) { closeUserDay4EveryBlock(churn, closing) }
	extraFaults := 0
	settings.BetweenRounds = func(churn *churnLoadCase, round int) {
		loseUserDay4EveryBlock(churn, round)
		openUserDay4TeamFile(churn, closing)
		if qualification != nil && qualification.Chaos {
			failUserDay4BlockAgain(churn, round)
			extraFaults++
		}
	}
	t.Logf("DAY-4's blocks go away under replay seed %d via %s", settings.Seed, worldBurstSeedEnv)
	e2eTestEnv().Run(t, func(t testing.TB) {
		extraFaults = 0
		runChurnLoad(t, settings)
	})
	if qualification == nil || t.Failed() || t.Skipped() {
		return
	}
	qualification.Faults = extraFaults
	payload, err := json.Marshal(qualification)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("SIDECAR_E2E_QUALIFICATION %s", payload)
}

// A person's file as the owner's device opens it once the blocks are back.
func openUserDay4TeamFile(churn *churnLoadCase, closing *caseClose) {
	t := churn.t
	t.Helper()
	ctx, cancel := churn.world.StepContext(t.Context(), churn.settings.CheckTimeout)
	defer cancel()
	reader := churn.team.owner()
	commits := churn.team.evs.pathCommits()[churn.evsPath(reader)]
	last := commits[len(commits)-1]
	client, err := reader.device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	var opened bytes.Buffer
	if _, err := client.Repo(churn.team.evs.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: last.path, Fresh: true}, &opened); err != nil {
		t.Fatalf("open the team's file on %s: %v", reader.device.Name, err)
	}
	text := strings.TrimSpace(string(last.content))
	closing.Plant(closing.currentCapture(), "a team's file", text)
	showUserNet(closing, reader.device.Name, "the team's file", opened.String(), text)
}

// Ends the case. What the rounds' checks counted already is left to them.
func closeUserDay4EveryBlock(churn *churnLoadCase, closing *caseClose) {
	t := churn.t
	t.Helper()
	ctx, cancel := churn.world.StepContext(t.Context(), churn.settings.CheckTimeout)
	defer cancel()
	for _, kind := range []string{bloggerCanaryArticleId, bloggerCanaryArticleText} {
		closing.settings.Privacy.UnshownKindReasons[kind] = "a visitor of the blog reads it in a page, and each visit's checks hold the page to its article"
	}
	closing.leaveOut("each round's checks count every acknowledged file, message, name and page once, and after the last every network's charges are held to what its devices drew",
		sidecartest.CaseCheckOnce, sidecartest.CaseCheckMoney)
	closing.leaveOut("each round's checks hold every live device's verified log to the joins, removals and rights the round made",
		sidecartest.CaseCheckRecord)
	closing.finish(ctx, t)
}

// A chaos run's one fault more: evs or gkm, as the seed says, goes away alone once every block is back.
func failUserDay4BlockAgain(churn *churnLoadCase, round int) {
	t := churn.t
	t.Helper()
	ctx, cancel := churn.world.StepContext(t.Context(), churn.settings.CheckTimeout)
	defer cancel()
	person := churn.team.owner()
	commits := churn.team.evs.pathCommits()[churn.evsPath(person)]
	blocks := []string{WorldBlockEvs, WorldBlockGkm}
	chaos := &churnLoadChaos{round: round, target: blocks[churn.settings.Seed%uint64(len(blocks))], startedAt: time.Now()}
	defer churn.bridge.beginChaos(nil, chaos.target+"'s second stop")()
	checkUserDay4ExtraFault(ctx, t, churn.world, chaos.target, openUserDay4EvsProbe(t, churn, person, commits[len(commits)-1:]),
		openUserDay4GkmProbe(t, person.device, churn.team.configRepoId))
	churn.endChaos(chaos, nil)
}

// Stops every block, tries each capability, begins work, and starts the blocks again, in orders the seed gives.
func loseUserDay4EveryBlock(churn *churnLoadCase, round int) {
	const phase = "the bad moment"
	t, world, settings := churn.t, churn.world, churn.settings
	t.Helper()
	ctx, cancel := world.StepContext(t.Context(), settings.CheckTimeout)
	defer cancel()
	// the run's seed, so that a failed run can be made again as it was
	random := rand.New(rand.NewPCG(settings.Seed, uint64(2000+round)))

	// what each capability holds before
	person, blog, mail := churn.team.owner(), churn.blog, churn.mailNetworks[0]
	reader, article := blog.readers[0], blog.articles[0]
	host := churn.dnsNetworks[0].Writers[0]
	hostSet := churn.dnsSet(host)
	const hostBefore, hostAfter = "before-the-bad-moment", "during-the-bad-moment"
	fileCommits := func() []*evsConcurrencyCommit { return churn.team.evs.pathCommits()[churn.evsPath(person)] }
	if err := churn.evsWrite(ctx, churn.team, person); err != nil {
		t.Fatalf("write the team's file before the blocks go away: %v", err)
	}
	if _, err := host.Write(ctx, hostSet, hostBefore, false, settings.Dns.CasTryCount, settings.Dns.Dns); err != nil {
		t.Fatalf("name the host before the blocks go away: %v", err)
	}
	answers := func(value string) func(*dns.Msg) bool {
		return func(answer *dns.Msg) bool {
			return slices.ContainsFunc(answer.Answer, func(record dns.RR) bool {
				text, ok := record.(*dns.TXT)
				return ok && slices.Equal(text.Txt, []string{value})
			})
		}
	}
	if _, err := world.AwaitDnsAnswer(ctx, hostSet.Owner, hostSet.Type, answers(hostBefore), settings.Dns.Dns); err != nil {
		t.Fatal(err)
	}
	before := fileCommits()
	readFile := openUserDay4EvsProbe(t, churn, person, before[len(before)-1:])
	readKey := openUserDay4GkmProbe(t, person.device, churn.team.configRepoId)
	if err := errors.Join(readFile(ctx, true), readKey(ctx, true), reader.read(ctx, phase, article)); err != nil {
		t.Fatalf("read a file, a key and a published page before the blocks go away: %v", err)
	}

	blocks := userDay4EveryBlock()
	random.Shuffle(len(blocks), func(i, j int) { blocks[i], blocks[j] = blocks[j], blocks[i] })
	runCounts := map[string]int{}
	for _, name := range blocks {
		runCounts[name] = world.Block(name).RunCount()
	}
	chaos := &churnLoadChaos{round: round, target: "every block", startedAt: time.Now()}
	endBridge := churn.bridge.beginChaos(nil, "every block's stop")
	stopped := make([]error, len(blocks))
	var stops sync.WaitGroup
	for index, name := range blocks {
		stops.Go(func() { stopped[index] = world.Stop(name) })
	}
	stops.Wait()
	if err := errors.Join(stopped...); err != nil {
		t.Fatalf("stop every block at once: %v", err)
	}
	t.Logf("DAY-4 stopped %v at once", blocks)

	// each capability is refused, a file and a key with the words that say nothing was refused for good
	if err := errors.Join(readFile(ctx, false), readKey(ctx, false)); err != nil {
		t.Errorf("a file and a key while every block is away: %v", err)
	}
	if visit := reader.visit(ctx, phase, article.id); visit.err == nil {
		t.Errorf("a published page opens while every block is away: %s", visit.describe())
	} else {
		t.Logf("the published page while every block is away: %v", visit.err)
	}
	if answer, err := world.DnsQuery(ctx, hostSet.Owner, hostSet.Type, settings.Dns.Dns); err == nil {
		t.Errorf("the name edge answers while every block is away: %v", answer)
	}

	// what is begun now waits
	waiting := []*userDay4Waiting{}
	begin := func(what string, held bool, work func() error) {
		each := &userDay4Waiting{what: what, held: held, done: make(chan error, 1)}
		waiting = append(waiting, each)
		go func() { each.done <- work() }()
	}
	begin("the team's next version of the file", true, func() error { return churn.evsWrite(ctx, churn.team, person) })
	begin("a message from outside", true, func() error {
		return mailInternetDeliver(ctx, world, settings.Mail, churn.mailLedger, worldSenderAligned, mail, "bad-moment-in", mail.AllAddresses())
	})
	begin("the host's next value", false, func() error {
		_, err := host.Write(ctx, hostSet, hostAfter, false, settings.Dns.CasTryCount, settings.Dns.Dns)
		return err
	})
	// long enough that each has been refused and tried again
	if err := evsConcurrencyPause(ctx, 3*settings.RetryInterval); err != nil {
		t.Fatal(err)
	}
	for _, each := range waiting {
		if !each.held {
			continue
		}
		select {
		case err := <-each.done:
			t.Fatalf("%s ended while every block is away: %v", each.what, err)
		default:
		}
	}
	for _, name := range blocks {
		if status, available := world.Block(name).Status(); available {
			t.Errorf("%s answers %q while every block is away", name, status)
		}
	}

	started := make([]error, len(blocks))
	var starts sync.WaitGroup
	for index, name := range blocks {
		starts.Go(func() { started[index] = world.Start(name) })
	}
	starts.Wait()
	err := errors.Join(started...)
	churn.endChaos(chaos, err)
	endBridge()
	if err != nil {
		t.Fatalf("start every block again: %v", err)
	}
	for _, name := range blocks {
		if count := world.Block(name).RunCount(); count != runCounts[name]+1 {
			t.Errorf("%s ran %d times before the bad moment and %d after", name, runCounts[name], count)
		}
	}

	for _, each := range waiting {
		select {
		case err := <-each.done:
			if err != nil {
				t.Errorf("%s once the blocks are back: %v", each.what, err)
			}
		case <-ctx.Done():
			t.Fatalf("%s is not done once the blocks are back: %v", each.what, ctx.Err())
		}
	}
	after := fileCommits()
	if len(after) != len(before)+1 {
		t.Fatalf("the file has %d versions after the bad moment, and had %d", len(after), len(before))
	}
	if err := errors.Join(openUserDay4EvsProbe(t, churn, person, after[len(after)-1:])(ctx, true), readKey(ctx, true), reader.read(ctx, phase, article)); err != nil {
		t.Errorf("read the file's next version, the key and the page once the blocks are back: %v", err)
	}
	if _, err := world.AwaitDnsAnswer(ctx, hostSet.Owner, hostSet.Type, answers(hostAfter), settings.Dns.Dns); err != nil {
		t.Error(err)
	}
	// the message from outside is counted once in each mailbox by the round's checks, and this one at its internet MX too
	recipients := append(mail.AllAddresses()[:1:1], world.dnssec.sender.Address(settings.Mail.InternetTo))
	if err := mailNetworkSend(ctx, world, settings.Mail, churn.mailLedger, churn.mailNetworks, mail, 0, fmt.Sprintf("bad-moment-out-%d", round), recipients); err != nil {
		t.Errorf("send mail once the blocks are back: %v", err)
	}
	if t.Failed() {
		t.FailNow()
	}
}

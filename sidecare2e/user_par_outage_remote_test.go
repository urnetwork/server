//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-15's remote Harness that goes away: the link is dialed again until it answers and its events go on where they
// stopped, and the prompt's thread carries the answer meanwhile (DESIGN-COMPUTE §7.10, §34.13).
package sidecare2e

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The desktop, and what Dana and its agent say to each other.
const (
	par15Desktop       = "dana-desktop"
	par15RemotePrompt  = "Check the crate count and answer in the thread."
	par15RemoteReport  = "There are 12 crates left."
	par15RemoteAnswer  = "The crate count is in the thread."
	par15RemoteDropped = "Count the pallets too."
	par15RemoteFollow  = "Is the count final?"
	par15RemoteFinal   = "Yes, the count is final."
)

// What a dial answers while the desktop is away.
var errPar15LinkAway = errors.New("the desktop does not answer")

// The overlay's way from Dana's laptop to the desktop's SSH endpoint, which the test takes away and brings back.
type par15Way struct {
	endpoint *sidecar.SshDeviceEndpoint
	desktop  sidecar.Id
	listener net.Listener
	// One value for each dial that found the desktop away.
	missed chan struct{}

	stateLock sync.Mutex
	away      bool
	conns     []net.Conn
}

// Keeps a connection's two ends for as long as the desktop is there. False when it is away, which the test is told.
func (self *par15Way) keep(conns ...net.Conn) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.away {
		self.conns = append(self.conns, conns...)
		return true
	}
	select {
	case self.missed <- struct{}{}:
	default:
	}
	return false
}

// One connection, as the bridge hands it over: the desktop's end served by its own endpoint. The way may be taken away
// while it is made, and then it goes with the others.
func (self *par15Way) dial(ctx context.Context, _, device sidecar.Id) (net.Conn, error) {
	if device != self.desktop || !self.keep() {
		return nil, errPar15LinkAway
	}
	near, err := (&net.Dialer{}).DialContext(ctx, "tcp", self.listener.Addr().String())
	if err != nil {
		return nil, err
	}
	far, err := self.listener.Accept()
	if err != nil {
		near.Close()
		return nil, err
	}
	if !self.keep(near, far) {
		return nil, errors.Join(errPar15LinkAway, near.Close(), far.Close())
	}
	// the endpoint closes its end when the session is over
	go self.endpoint.Serve(context.WithoutCancel(ctx), far)
	return near, nil
}

// Ends every connection, and answers no dial until the way is back.
func (self *par15Way) setAway(away bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.away = away
	if away {
		for _, conn := range self.conns {
			conn.Close()
		}
		self.conns = nil
	}
}

// Registers each device's SSH key as its person does and has every device follow the config that holds them all.
func par15RegisterSsh(t testing.TB, ctx context.Context, cores ...*sidecar.Sidecar) {
	t.Helper()
	// a key isn't registered under a configuration that moves meanwhile, so each device first follows what the others changed
	version := uint64(0)
	for _, core := range cores {
		version = max(version, core.ConfigFollower().Client().Pin().GetVersion())
	}
	for _, core := range cores {
		if _, err := core.ConfigFollower().Client().WaitFor(ctx, version); err != nil {
			t.Fatal(err)
		}
		keys, err := core.SshDeviceKeys()
		if err != nil {
			t.Fatal(err)
		}
		if err := keys.Register(ctx, sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatalf("register a device's SSH key: %v", err)
		}
		version = max(version, core.ConfigFollower().Client().Pin().GetVersion())
	}
	for _, core := range cores {
		if _, err := core.ConfigFollower().Client().WaitFor(ctx, version); err != nil {
			t.Fatal(err)
		}
	}
}

// Dana writes to her desktop's agent from her laptop and follows its run there, and the desktop drops off the overlay
// mid-run.
func runPar15Remote(t *testing.T, stock *parDeskStock) {
	t.Helper()
	closing := openParClose(t, "PAR-15", "the desktop's model is its own, which nothing charges for",
		"the case reads the agent's one signed answer in Dana's thread, and TestE2eUserPar15 a run's signed record")
	requireUserSdkFixture(t)
	executable := parDeskExecutable(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		writer := computetest.ScriptedManifestModel("writer")
		writer.HarnessStrength, writer.Measured, writer.MeasuredOn = sidecar.HarnessStrengthWeak, true, "2026-11-20"
		writer.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: "2026-11-20", TypedTools: sidecar.HarnessSwitchOn}
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{writer}})
		if err != nil {
			t.Fatal(err)
		}
		parDeskExplain(t, model)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-remote", 2, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Attest.FetchBaseUrls = nil
			settings.Ssh.RemoteHarnessProbeInterval = 100 * time.Millisecond
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable hosted storage: %v", err)
		}
		desktop, laptop := network.Owner(), network.Clients[1]
		person, agents := userBotAgentsClient(t, laptop), userBotAgentsClient(t, desktop)
		me, err := person.RegisterMe(ctx, nil)
		if err != nil {
			t.Fatalf("register Dana's directory and inbox: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, me.AgentsRepoId, me.InboxRepoId)
		card, err := agents.Register(ctx, &sidecar.AgentRegisterArgs{Name: par15Desktop, Harness: "ur-harness test", Model: par17Worker})
		if err != nil || card == nil || card.Name != par15Desktop {
			t.Fatalf("register the desktop's agent: %v", err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, card.InboxRepoId, vaultId)
		// Another computer's Harness is shown by the app on the laptop: only an app holds its member's replica, and a
		// computer that runs ur alone opens such a view through its person's own session with ur (§7.10).
		laptopApp := openUserBot5Phone(ctx, t, space, session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign())
		defer laptopApp.close(t)
		userFindAdmitPhone(ctx, t, desktop, laptopApp.app)
		viewer := laptopApp.app.Core()
		par15RegisterSsh(t, ctx, desktop.Sidecar(), viewer)
		if err := desktop.Sidecar().SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		desk := newParDesk(t, ctx, executable, desktop.Sidecar())
		prepareUserBotFileRecord(ctx, t, desk.core)

		networkId, laptopId, desktopId := sidecar.Id(network.NetworkId), viewer.Identity().SidecarId, desk.core.Identity().SidecarId
		endpoint, err := desk.core.NewSshDeviceEndpoint(func(context.Context, net.Conn) (sidecar.Id, sidecar.AclSubject, error) {
			return networkId, sidecar.AclSidecarSubject(laptopId), nil
		})
		if err != nil {
			t.Fatalf("open the desktop's SSH endpoint: %v", err)
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		way := &par15Way{endpoint: endpoint, desktop: desktopId, listener: listener, missed: make(chan struct{}, 1)}
		defer way.setAway(true)
		viewer.UseDeviceSshDialForTest(t, way.dial)

		closing.Plant(closing.currentCapture(), "a message to the agent", par15RemotePrompt)
		closing.Plant(closing.currentCapture(), "the agent's report", par15RemoteReport)
		opened, err := person.SendAsPerson(ctx, &sidecar.AgentPersonSendArgs{To: par15Desktop, Subject: "Crate count", Body: par15RemotePrompt})
		if err != nil {
			t.Fatalf("open the thread to the desktop's agent: %v", err)
		}
		gate := computetest.NewScriptedStall(0)
		report := parDeskCalls(&computetest.ScriptedMatch{Model: par17Worker, UserText: par15RemotePrompt},
			parDeskCall(t, "report", sidecar.AgentToolSend, map[string]string{"thread": opened.Thread, "to": "me", "body": par15RemoteReport}))
		report.Stall = gate
		if err := model.Script(report,
			parDeskText(&computetest.ScriptedMatch{Model: par17Worker, ToolCallId: "report"}, par15RemoteAnswer),
			parDeskText(&computetest.ScriptedMatch{Model: par17Worker, UserText: par15RemoteFollow}, par15RemoteFinal),
		); err != nil {
			t.Fatal(err)
		}
		agent, workspace := desk.agent(t, map[string]any{"name": par15Desktop, "model": par17Worker, "tools": []string{sidecar.AgentToolSend}})
		shown, closeShown := desk.watch(t, ctx, agent)
		defer closeShown()

		view, err := viewer.OpenHarnessManagement(ctx, "device:"+desktopId.String())
		if err != nil {
			t.Fatalf("open the desktop's Harness from the laptop: %v", err)
		}
		defer view.Close()
		if listed, err := view.Agents(ctx); err != nil || len(listed) != 1 || listed[0].Id != agent.Id() || listed[0].Name != par15Desktop {
			t.Fatalf("the laptop lists the desktop's agents as %+v: %v", listed, err)
		}
		events := make(chan *sidecar.HarnessEvent, 256)
		if err := view.Watch(ctx, &sidecar.HarnessWatchOptions{Agents: []string{agent.Id().String()}, Level: "all"}, func(event *sidecar.HarnessEvent) {
			select {
			case events <- event:
			case <-ctx.Done():
			}
		}); err != nil {
			t.Fatalf("watch the desktop's agent: %v", err)
		}
		// Dana's message waited for the agent, which takes it as it opens
		parDeskAwait(t, ctx, "the desktop's first turn", gate.Reached())

		way.setAway(true)
		parDeskAwait(t, ctx, "a dial while the desktop is away", way.missed)
		if err := view.Command(ctx, agent.Id(), sidecar.HarnessRpcPrompt, par15RemoteDropped); err == nil {
			t.Fatal("a prompt to a desktop that is away was taken")
		}
		if stock.cutsAt(0, 1) {
			// the store restarts while the desktop works on alone
			if err := world.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			stock.faults++
		}
		gate.Release()
		if reason, message := shown.settled(t); reason != sidecar.HarnessStopEnded {
			t.Fatalf("the desktop's run ended as %q: %s", reason, message)
		}
		awaitPassiveVaultT3(t, ctx, "the answer in Dana's thread", func(ctx context.Context) (bool, error) {
			inbox, err := person.PersonInbox(ctx, &sidecar.AgentPersonInboxArgs{Thread: opened.Thread})
			if err != nil || len(inbox.Threads) != 1 || len(inbox.Threads[0].Messages) < 2 {
				return false, err
			}
			messages := inbox.Threads[0].Messages
			if len(messages) != 2 || messages[1].Body != par15RemoteReport || messages[1].From != par15Desktop || !messages[1].FromVerified ||
				messages[1].Trust != string(sidecar.AgentMessageTrustMemberRun) {
				return false, errors.New("the thread does not hold the desktop's one signed answer")
			}
			closing.Screens().Showed("laptop", "the thread", messages[0].Body+"\n"+messages[1].Body)
			return true, nil
		})

		way.setAway(false)
		seen := par15RemoteSettled(t, ctx, events, agent.Id())
		if !slices.Contains(seen, par15RemoteAnswer) {
			t.Fatalf("the reconnected link showed %q without the answer given while it was away", seen)
		}
		if err := view.Command(ctx, agent.Id(), sidecar.HarnessRpcPrompt, par15RemoteFollow); err != nil {
			t.Fatalf("prompt over the reconnected link: %v", err)
		}
		if seen = par15RemoteSettled(t, ctx, events, agent.Id()); !slices.Equal(seen, []string{par15RemoteFinal}) {
			t.Fatalf("the reconnected link showed the answers %q", seen)
		}
		if calls := model.Calls(); len(calls) != 3 || model.Remaining() != 0 || strings.Contains(par17Text(calls[2]), par15RemoteDropped) {
			t.Fatalf("the desktop's model was called %d times with %d turns left", len(calls), model.Remaining())
		}
		closing.Screens().Says("laptop", "the thread", par15RemotePrompt, par15RemoteReport)
		closing.parRunShown(t, "desktop", "the agent's run", shown.seen, par15RemoteAnswer)
		closing.Screens().Showed("laptop", "the desktop's run", strings.Join(seen, "\n"))
		closing.Screens().Says("laptop", "the desktop's run", par15RemoteFinal)
		desk.close(t, agent, workspace)
		closing.finish(ctx, t)
	})
}

// Reads the link's events up to the agent's settling, each new and in order, and returns the answers they showed.
func par15RemoteSettled(t testing.TB, ctx context.Context, events <-chan *sidecar.HarnessEvent, agentId sidecar.Id) []string {
	t.Helper()
	answers, last := []string{}, uint64(0)
	for {
		event := parDeskAwait(t, ctx, "the run's events over the link", events)
		if event.Agent != agentId.String() {
			continue
		}
		if event.Seq <= last {
			t.Fatalf("the link showed event %d of %s after %d", event.Seq, event.Type, last)
		}
		last = event.Seq
		switch event.Type {
		case sidecar.HarnessEventMessageEnd:
			if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && message.Text() != "" {
				answers = append(answers, message.Text())
			}
		case sidecar.HarnessEventAgentSettled:
			return answers
		}
	}
}

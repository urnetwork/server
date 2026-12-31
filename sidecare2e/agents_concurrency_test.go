//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"

	"github.com/urnetwork/server/sidecart3"
)

func TestE2eAgentsConcurrentThread(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()

		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "agents", 3, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Skill.ThreadMessageMax = 3
		})
		if err != nil {
			world.FailProgress(t, "the agents' enrolled devices", err, nil)
		}
		clients := make([]*sidecar.AgentsClient, 0, len(network.Clients))
		for _, device := range network.Clients {
			running := device.Sidecar()
			if err := running.CheckAuthFeature(sidecar.AuthFeatureAgentRepos); err != nil {
				world.FailProgress(t, "the agents authorization feature on "+device.Name, err, nil)
			}
			evs, err := device.EvsClient()
			if err != nil {
				world.FailProgress(t, "the EVS client on "+device.Name, err, nil)
			}
			if running.EvsClient() != evs {
				t.Fatalf("%s is missing its real EVS component", device.Name)
			}
			client, err := running.AgentsClient()
			if err != nil {
				world.FailProgress(t, "the Agents client on "+device.Name, err, nil)
			}
			clients = append(clients, client)
		}

		person, err := clients[0].RegisterMe(ctx, nil)
		if err != nil {
			world.FailProgress(t, "register the person's agent", err, nil)
		}
		awaitWorldRepoKeys(t, ctx, world, network, person.AgentsRepoId, person.InboxRepoId)
		var builderRepoId sidecar.Id
		for i, name := range []string{"builder", "reviewer"} {
			agent, err := clients[i+1].Register(ctx, &sidecar.AgentRegisterArgs{Name: name})
			if err != nil {
				world.FailProgress(t, "register the "+name+" agent", err, nil)
			}
			awaitWorldRepoKeys(t, ctx, world, network, agent.InboxRepoId)
			if name == "builder" {
				builderRepoId = agent.InboxRepoId
			}
		}
		const openingBody = "Record the integration result."
		opened, err := clients[0].SendAsPerson(ctx, &sidecar.AgentPersonSendArgs{To: "builder", Subject: "Fixtures", Body: openingBody})
		if err != nil {
			world.FailProgress(t, "the person's opening message", err, nil)
		}
		if opened.Seq != 1 || opened.To != "builder" || opened.Id == "" {
			t.Fatalf("opening message = %+v", opened)
		}

		const builderBody = "The fixture completed."
		const reviewerBody = "A separate review is available."
		vault, err := createWorldMemberVault(ctx, network)
		if err != nil {
			world.FailProgress(t, "the Harness vault", err, nil)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vault)
		builder, err := newAgentsHarness(ctx, network.Clients[1], t.TempDir(), opened.Thread, builderBody)
		if err != nil {
			world.FailProgress(t, "the builder Harness run", err, nil)
		}
		defer builder.harness.Close()
		reviewer, closeReviewer, err := openAgentsMcp(ctx, network.Clients[2], "reviewer")
		if err != nil {
			world.FailProgress(t, "the reviewer MCP session", err, nil)
		}
		defer closeReviewer()
		if err := overlapAgentsPushes(ctx, world, builderRepoId); err != nil {
			world.FailProgress(t, "the agents' EVS arrival barrier", err, nil)
		}
		var builderReply, reviewerReply *sidecar.AgentSendToolResult
		var builderErr, reviewerErr error
		start := make(chan struct{})
		var ready sync.WaitGroup
		ready.Add(2)
		var writers sync.WaitGroup
		writers.Go(func() {
			ready.Done()
			<-start
			builderReply, builderErr = builder.send(ctx)
		})
		writers.Go(func() {
			ready.Done()
			<-start
			reviewerReply, reviewerErr = sendAgentsMcp(ctx, reviewer, opened.Thread, reviewerBody)
		})
		ready.Wait()
		close(start)
		writers.Wait()
		if builderErr != nil || reviewerErr != nil {
			world.FailProgress(t, "concurrent Harness and MCP replies", errors.Join(builderErr, reviewerErr), nil)
		}
		for _, reply := range []*sidecar.AgentSendToolResult{builderReply, reviewerReply} {
			// a tool writes ids with dashes, and names a repo that has no name by its id
			if reply == nil || reply.Thread != sidecar.ToolIdTextOf(opened.Thread) || reply.Repo != "id:"+sidecar.ToolIdTextOf(opened.Repo) ||
				reply.Seq != 2 || reply.Kind != string(sidecar.AgentMessageKindReply) {
				t.Fatalf("concurrent reply = %+v, opening message = %+v", reply, opened)
			}
			if id, err := sidecar.ParseId(reply.Id); err != nil || id.String() != reply.Id {
				t.Fatalf("a concurrent reply is named %q: %v", reply.Id, err)
			}
		}
		// the inboxes name the replies by their 32 digits
		builderId, reviewerId := sidecar.ToolIdDigits(builderReply.Id), sidecar.ToolIdDigits(reviewerReply.Id)
		if builderReply.Id == reviewerReply.Id || reviewerReply.To != "builder" || builderReply.To != "me" {
			t.Fatalf("concurrent replies = %+v and %+v", builderReply, reviewerReply)
		}

		want := map[string]struct {
			from, body string
			trust      sidecar.AgentMessageTrustClass
		}{
			opened.Id:  {"person", openingBody, sidecar.AgentMessageTrustPerson},
			builderId:  {"builder", builderBody, sidecar.AgentMessageTrustMemberRun},
			reviewerId: {"reviewer", reviewerBody, sidecar.AgentMessageTrustUntrusted},
		}
		replyIds := []string{builderId, reviewerId}
		slices.Sort(replyIds)
		order := []string{opened.Id, replyIds[0], replyIds[1]}
		for i, client := range clients {
			inbox, err := client.PersonInbox(ctx, &sidecar.AgentPersonInboxArgs{Thread: opened.Thread})
			if err != nil {
				world.FailProgress(t, "read the thread on "+network.Clients[i].Name, err, nil)
			}
			messages := agentsInboxMessages(t, inbox)
			for j, message := range messages {
				expected := want[message.Id]
				if message.Id != order[j] || message.From != expected.from || message.Body != expected.body ||
					message.Trust != string(expected.trust) || !message.FromVerified {
					t.Fatalf("device %d read message %+v", i, message)
				}
			}
		}
		if answer, err := clients[0].SendAsPerson(ctx, &sidecar.AgentPersonSendArgs{Thread: opened.Thread, To: "builder", Body: "An extra reply."}); answer != nil || !errors.Is(err, sidecar.ErrAgentThreadFull) {
			t.Fatalf("the full thread accepted another message: %+v, %v", answer, err)
		}
		checkAgentsInboxTaint(t, ctx, clients[0], opened.Thread, reviewerId, reviewerBody)
		checkAgentsIdleWatch(t, ctx, world, network, clients[0], clients[2], person.InboxRepoId)
	})
}

// Both replies compose their sequence from the opening message. Hold the first two pushes before either reaches EVS,
// so the duplicate sequence and merge of distinct message files are exercised regardless of scheduling.
func overlapAgentsPushes(ctx context.Context, world *World, repoId sidecar.Id) error {
	block := world.Block(WorldBlockEvs)
	if block == nil || block.service == "" || repoId == (sidecar.Id{}) {
		return errors.New("no EVS origin or agent inbox to observe")
	}
	lb := &worldLb{block: block}
	api := world.T3().Api()
	if err := api.ServeService(block.service, nil); err != nil {
		return err
	}
	path := "/evs/v1/repos/" + hex.EncodeToString(repoId[:]) + "/push"
	var arrivals atomic.Int32
	ready := make(chan struct{})
	return api.ServeService(block.service, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == path {
			if arrivals.Add(1) == 2 {
				close(ready)
			}
			select {
			case <-ready:
			case <-r.Context().Done():
				return
			case <-ctx.Done():
				return
			}
		}
		lb.ServeHTTP(w, r)
	}))
}

// One local MCP session routes to the enrolled device and its verified policy.
type agentsMcpDaemon struct {
	networkId sidecar.Id
	network   mcp.McpNetwork
}

func (self *agentsMcpDaemon) ResolveNetwork(_ *sidecar.DaemonHello, network string) (sidecar.Id, error) {
	if network != "" && network != self.networkId.String() {
		return sidecar.Id{}, fmt.Errorf("unexpected MCP network %q", network)
	}
	return self.networkId, nil
}

func (self *agentsMcpDaemon) Network(networkId sidecar.Id) (mcp.McpNetwork, bool) {
	return self.network, networkId == self.networkId
}

func (self *agentsMcpDaemon) Agent(hello *sidecar.DaemonHello) (*sidecar.SidecarAgent, error) {
	return &sidecar.SidecarAgent{Label: hello.Agent}, nil
}

func openAgentsMcp(ctx context.Context, device *sidecart3.T3Device, agent string) (*mcpclient.ClientSession, func(), error) {
	return openAgentsMcpOver(ctx, device, agent, mcp.McpNetworkOf(device.Sidecar(), device.Follower().AclEngine()))
}

// openAgentsMcp over the network the daemon hosts for the device, as its tools read it.
func openAgentsMcpOver(ctx context.Context, device *sidecart3.T3Device, agent string, network mcp.McpNetwork) (*mcpclient.ClientSession, func(), error) {
	daemon := &agentsMcpDaemon{networkId: device.Sidecar().Identity().NetworkId, network: network}
	server := mcp.NewMcpServer(daemon, mcp.NewMcpServerSettings(device.Settings, sidecar.Version))
	mcp.NewDaemonMcpCatalog(server, nil).Install(server)
	serverConn, clientConn := net.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		defer serverConn.Close()
		_ = server.Serve(ctx, &sidecar.DaemonHello{Mode: sidecar.DaemonModeMcp, Version: sidecar.Version, Harness: "test-harness", Agent: agent}, serverConn)
	}()
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "agents-e2e", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpclient.IOTransport{Reader: clientConn, Writer: clientConn}, nil)
	closeSession := func() {
		clientConn.Close()
		if session != nil {
			session.Close()
		}
		<-served
	}
	if err != nil {
		closeSession()
		return nil, nil, err
	}
	return session, closeSession, nil
}

func sendAgentsMcp(ctx context.Context, session *mcpclient.ClientSession, thread, body string) (*sidecar.AgentSendToolResult, error) {
	result, err := session.CallTool(ctx, &mcpclient.CallToolParams{
		Name: sidecar.AgentToolSend, Arguments: &sidecar.AgentSendToolArgs{Thread: thread, To: "builder", Body: body},
	})
	if err != nil {
		return nil, err
	}
	if result.IsError {
		return nil, errors.New("the MCP agent_send returned an error result")
	}
	encoded, err := json.Marshal(result.StructuredContent)
	if err != nil {
		return nil, err
	}
	var reply struct {
		Source string                      `json:"source"`
		Data   sidecar.AgentSendToolResult `json:"data"`
	}
	if err := json.Unmarshal(encoded, &reply); err != nil {
		return nil, err
	}
	if reply.Source != "agents" || reply.Data.Id == "" {
		return nil, fmt.Errorf("MCP agent_send reply has source %q and id %q", reply.Source, reply.Data.Id)
	}
	return &reply.Data, nil
}

func agentsInboxMessages(t testing.TB, inbox *sidecar.AgentPersonInbox) []*sidecar.AgentInboxMessage {
	t.Helper()
	if inbox == nil || len(inbox.Threads) != 1 || len(inbox.Threads[0].Messages) != 3 || inbox.More != 0 {
		t.Fatalf("the inbox did not return exactly one thread of three messages: %+v", inbox)
	}
	return inbox.Threads[0].Messages
}

func checkAgentsInboxTaint(t testing.TB, ctx context.Context, client *sidecar.AgentsClient, thread, untrustedId, untrustedBody string) {
	t.Helper()
	inbox, err := client.PersonInbox(ctx, &sidecar.AgentPersonInboxArgs{Thread: thread, ForModel: true})
	if err != nil {
		t.Fatal(err)
	}
	withheld := false
	for _, message := range agentsInboxMessages(t, inbox) {
		if message.Id == untrustedId {
			withheld = true
			if !message.Withheld || message.Subject != "" || message.Body != "" || !message.Taints {
				t.Fatalf("untrusted message was not withheld: %+v", message)
			}
		} else if message.Withheld || message.Body == "" {
			t.Fatalf("a trusted message was withheld: %+v", message)
		}
	}
	if !withheld || inbox.Untrusted || inbox.Withheld != 1 {
		t.Fatalf("the protected inbox had untrusted=%v, withheld=%d", inbox.Untrusted, inbox.Withheld)
	}

	taintFailed := errors.New("test recorder refused taint")
	args := &sidecar.AgentPersonInboxArgs{Thread: thread, ForModel: true, Include: true, TaintFirst: func(context.Context) error { return taintFailed }}
	if answer, err := client.PersonInbox(ctx, args); answer != nil || !errors.Is(err, sidecar.ErrAgentsTaintFirst) || !errors.Is(err, taintFailed) {
		t.Fatalf("the inbox answered despite failed taint: %+v, %v", answer, err)
	}
	taints := 0
	args.TaintFirst = func(context.Context) error {
		taints++
		return nil
	}
	inbox, err = client.PersonInbox(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	messages := agentsInboxMessages(t, inbox)
	index := slices.IndexFunc(messages, func(message *sidecar.AgentInboxMessage) bool { return message.Id == untrustedId })
	if index < 0 {
		t.Fatal("the tainted reader did not receive the expected message")
	}
	if message := messages[index]; message.Withheld || message.Body != untrustedBody {
		t.Fatalf("the tainted reader's message = %+v", message)
	}
	if taints != 1 || !inbox.Untrusted || inbox.Withheld != 0 {
		t.Fatalf("the tainted inbox had %d taints, untrusted=%v, withheld=%d", taints, inbox.Untrusted, inbox.Withheld)
	}
}

func awaitWorldRepoKeys(t testing.TB, ctx context.Context, world *World, network *WorldNetwork, repoIds ...sidecar.Id) {
	t.Helper()
	for _, repoId := range repoIds {
		for _, device := range network.Clients {
			if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
				world.FailProgress(t, "the agents repo key on "+device.Name, err, nil)
			}
		}
	}
}

//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The hosted WEB-4 worker and approval paths exercise the real socket registrar, its Redis leases, and Connect
// streams. The application name is blinded. A separate TLS name uses the product's time-limited listen approval.
// The exact case also uses the daemon's MCP tools to request and serve an approved application name.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/socketsservice"
)

const (
	web4JobSocket = "jobs"
	web4JobCount  = 100
	web4HeldJob   = 79
)

// The orchestrator discovers the worker queue and serves a second name under a separate signed listen approval.
func TestE2eUserWeb4(t *testing.T) {
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatal("the hosted worker fixture requires a network namespace with only loopback up")
	}
	stock := readUserWeb4StockRun(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	runUserWeb4HostedWorkers(t, true, stock)
}

// Every authorized job reaches exactly one serving worker. An existing stream completes on its
// draining worker while the remaining jobs reach other workers.
func TestE2eUserWeb4HostedWorkers(t *testing.T) {
	runUserWeb4HostedWorkers(t, false, nil)
}

// Runs the weighted workers and adds the approved MCP application listener in the exact scenario.
func runUserWeb4HostedWorkers(t *testing.T, verifyMcp bool, stock *web4StockRun) {
	t.Helper()
	const approvedName = "handoff/reports"
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		weights := []int{100, 150, 200, 250}
		network, err := world.AddNetwork(ctx, "workshop", len(weights)+1, nil)
		if err != nil {
			t.Fatal(err)
		}
		nameKey := web4JobKey(ctx, t, world, network)
		const jobsGrant = `{"src":["autogroup:member"],"dst":["sock:jobs"],"allow":["listen","dial"]}`
		policy := `{"grants":[` + jobsGrant + `]}`
		if verifyMcp {
			policy = fmt.Sprintf(`{
				"grants":[%s,{"src":["autogroup:member"],"dst":["sock:%s"],"allow":["dial"]}],
				"requests":[{"src":["autogroup:member"],"dst":["sock:%s"],"allow":["listen"],
					"maxExpiry":"1h","approver":["autogroup:self"],"evidence":["device"]}]
			}`, jobsGrant, approvedName, approvedName)
		}
		if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), policy); err != nil {
			t.Fatal(err)
		}
		for _, device := range network.Clients {
			if err := world.StartSockets(ctx, device); err != nil {
				t.Fatal(err)
			}
		}
		orchestrator := network.Owner()
		if err := world.AwaitSockets(ctx, orchestrator, nil); err != nil {
			t.Fatal(err)
		}
		workers := network.Clients[1:]
		standby := len(workers) - 1
		listeners := make([]*sidecar.SocketListener, len(workers))
		received := &web4JobReceipts{}
		var serving sync.WaitGroup
		defer func() {
			for _, listener := range listeners {
				if listener != nil {
					listener.Close()
				}
			}
			cancel()
			serving.Wait()
		}()
		for index, worker := range workers {
			listener, err := world.Listen(ctx, worker, web4JobSocket, &sidecar.SocketListenSettings{Weight: weights[index]}, nil)
			if err != nil {
				t.Fatalf("register worker %d: %v", index+1, err)
			}
			listeners[index] = listener
			if index == standby {
				listener.SetServing(false)
			}
			serving.Go(func() {
				for {
					connection, err := listener.AcceptSocket(ctx)
					if err != nil {
						if ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
							received.recordError(err)
						}
						return
					}
					serving.Go(func() {
						if err := received.serve(connection, index); err != nil {
							received.recordError(err)
						}
					})
				}
			})
		}
		networkId := connect.Id(network.NetworkId)
		web4AwaitLeases(ctx, t, networkId, nameKey, func(leases []*socketsservice.SocketStoreListener) bool {
			if len(leases) != len(workers) {
				return false
			}
			for index, worker := range workers {
				row := web4WorkerLease(leases, worker)
				if row == nil || row.Candidate.Draining || row.Candidate.Serving != (index != standby) {
					return false
				}
				if row.Candidate.Weight != weights[index] || row.Registration.Name != "" ||
					!bytes.Equal(row.Registration.NameToken, nameKey) || len(row.Registration.SealedName) == 0 {
					t.Fatalf("worker %d did not register its exact weight and blinded socket name", index+1)
				}
			}
			return true
		})
		// An owner lookup by plaintext has no registration for the application name.
		clearLeases, err := model.NewSocketStore(nil, nil).ListListeners(ctx, networkId, []byte(web4JobSocket))
		if err != nil || len(clearLeases) != 0 {
			t.Fatalf("read the worker registration by clear name: %d leases (%v)", len(clearLeases), err)
		}

		var acknowledgments [web4JobCount]int
		checkWorker := func(job int, worker int) {
			t.Helper()
			if worker < 0 || len(workers) <= worker || worker == standby {
				t.Fatalf("job %d reached a worker outside the serving set", job)
			}
			acknowledgments[job] = worker
		}
		for id := range web4HeldJob {
			stream, worker := dialWeb4Job(ctx, t, orchestrator.Sidecar(), id)
			stream.Close()
			checkWorker(id, worker)
		}
		held, draining := dialWeb4Job(ctx, t, orchestrator.Sidecar(), web4HeldJob)
		defer held.Close()
		checkWorker(web4HeldJob, draining)
		drainCtx, cancelDrain := context.WithTimeout(ctx, 20*time.Second)
		drained := make(chan struct{})
		var drainErr error
		go func() {
			defer close(drained)
			drainErr = listeners[draining].Drain(drainCtx)
		}()
		defer func() {
			cancelDrain()
			<-drained
		}()
		web4AwaitLeases(drainCtx, t, networkId, nameKey, func(leases []*socketsservice.SocketStoreListener) bool {
			row := web4WorkerLease(leases, workers[draining])
			return row != nil && row.Candidate.Draining
		})
		for id := web4HeldJob + 1; id < web4JobCount; id += 1 {
			stream, worker := dialWeb4Job(drainCtx, t, orchestrator.Sidecar(), id)
			stream.Close()
			checkWorker(id, worker)
			if worker == draining {
				t.Fatalf("job %d opened a new stream on the draining worker", id)
			}
		}
		select {
		case <-drained:
			t.Fatalf("drain ended with the existing job still open: %v", drainErr)
		default:
		}
		if _, err := held.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
		var finished [1]byte
		if _, err := io.ReadFull(held, finished[:]); err != nil || finished[0] != 2 {
			t.Fatalf("finish the job on its existing stream: %v", err)
		}
		held.Close()
		select {
		case <-drained:
			if drainErr != nil {
				t.Fatal(drainErr)
			}
		case <-drainCtx.Done():
			t.Fatalf("drain outlasted the last stream: %v", drainCtx.Err())
		}
		web4AwaitLeases(drainCtx, t, networkId, nameKey, func(leases []*socketsservice.SocketStoreListener) bool {
			return web4WorkerLease(leases, workers[draining]) == nil
		})
		received.requireOneEach(t, acknowledgments, len(workers))
		t.Logf("Worker %d finished the held job while %d new dials reached other ready workers", draining+1, web4JobCount-web4HeldJob-1)
		if !verifyMcp {
			return
		}

		// The requesting daemon and separate approval device use the same signed member vault.
		requester := orchestrator.Sidecar()
		requesterIdentity := requester.Identity()
		approvingWorker := workers[standby]
		approvingDevice := approvingWorker.Sidecar()
		approverIdentity := approvingDevice.Identity()
		if approverIdentity.SidecarId == requesterIdentity.SidecarId || approverIdentity.ClientId == requesterIdentity.ClientId {
			t.Fatal("the job listener requires a separate enrolled approver")
		}
		evs, err := orchestrator.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		member := network.MemberId()
		vault, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &member, Confirmed: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, device := range []*sidecart3.T3Device{orchestrator, approvingWorker} {
			if _, err := worldKeysAwaitGeneration(ctx, device, vault.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("prepare %s's approval vault key: %v", device.Name, err)
			}
		}
		requestRecord := web4ApprovalRecord(ctx, t, orchestrator)
		decisionRecord := web4ApprovalRecord(ctx, t, approvingWorker)
		canApprove, err := approvingDevice.ApprovalApprover()
		if err != nil {
			t.Fatal(err)
		}
		gate, err := world.InstallApprovalGate(ctx, orchestrator)
		if err != nil {
			t.Fatal(err)
		}

		// Use the daemon's actual UNIX socket, catalog and sockets backend.
		directory, err := os.MkdirTemp("", "ur-web4-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(directory)
		socketPath := filepath.Join(directory, "workshop.sock")
		daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
			Instance: "workshop", Home: directory, StateDirectory: directory, SocketPath: socketPath, Version: sidecar.Version,
			Local: orchestrator.Settings.LocalSettings,
		})
		if err != nil {
			t.Fatal(err)
		}
		daemonDone := make(chan error, 1)
		go func() { daemonDone <- daemon.Run() }()
		defer func() {
			daemon.Close()
			if err := <-daemonDone; err != nil {
				t.Errorf("close the workshop daemon: %v", err)
			}
		}()
		if err := daemon.AddSidecar(requesterIdentity.NetworkId, requester); err != nil {
			t.Fatal(err)
		}
		server := mcp.NewMcpServer(mcp.DaemonOf(daemon), mcp.NewMcpServerSettings(orchestrator.Settings, sidecar.Version))
		mcp.NewDaemonMcpCatalog(server, nil).Install(server)
		if err := daemon.RegisterMode(sidecar.DaemonModeMcp, server.Serve); err != nil {
			t.Fatal(err)
		}
		mcpConn, err := sidecar.DialDaemon(ctx, socketPath, &sidecar.DaemonHello{
			Mode: sidecar.DaemonModeMcp, Version: sidecar.Version, Cwd: directory, Agent: "workshop-orchestrator",
		})
		if err != nil {
			t.Fatal(err)
		}
		mcpClient := mcpclient.NewClient(&mcpclient.Implementation{Name: "workshop-orchestrator", Version: "1"}, nil)
		mcpStream := mcpConn.Stream()
		// Reads preserve bytes buffered after the hello. Closing the writer closes the owning daemon client.
		transport := &mcpclient.IOTransport{
			Reader: io.NopCloser(mcpStream),
			Writer: struct {
				io.Writer
				io.Closer
			}{Writer: mcpStream, Closer: mcpConn},
		}
		session, err := mcpClient.Connect(ctx, transport, &mcpclient.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
		if err != nil {
			mcpConn.Close()
			t.Fatal(err)
		}
		defer session.Close()
		call := func(name, source string, args any, out any) {
			t.Helper()
			reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: name, Arguments: args})
			if err != nil || reply == nil || reply.IsError {
				t.Fatalf("call %s through the workshop daemon: %v", name, err)
			}
			encoded, err := json.Marshal(reply.StructuredContent)
			if err != nil {
				t.Fatal(err)
			}
			var envelope struct {
				Source string          `json:"source"`
				Data   json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal(encoded, &envelope); err != nil || envelope.Source != source {
				t.Fatalf("read %s's result from source %q: %v", name, envelope.Source, err)
			}
			if err := json.Unmarshal(envelope.Data, out); err != nil {
				t.Fatalf("read %s's structured data: %v", name, err)
			}
		}
		var listed struct {
			Names []struct {
				Name      string `json:"name"`
				Listening bool   `json:"listening"`
			} `json:"names"`
			Complete     bool `json:"complete"`
			DroppedCount int  `json:"dropped_count"`
		}
		call("socket_list", "sockets:list", map[string]any{}, &listed)
		if !listed.Complete || listed.DroppedCount != 0 || len(listed.Names) != 1 ||
			listed.Names[0].Name != web4JobSocket || listed.Names[0].Listening {
			t.Fatal("the orchestrator did not discover the other workers' unsealed jobs name")
		}

		// An HTTP sender and source app exchange ordinary request bytes over the approved private socket.
		const body = "report ready for pickup"
		const jobPath = "/next-report"
		var requests atomic.Int64
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != jobPath {
				http.NotFound(w, r)
				return
			}
			requests.Add(1)
			io.WriteString(w, body)
		}))
		defer origin.Close()
		localPort := origin.Listener.Addr().(*net.TCPAddr).Port
		expires := time.Now().Add(2 * time.Minute).Truncate(time.Second).UTC()
		listenArgs := map[string]any{"name": approvedName, "local_port": localPort, "expires": expires.Format(time.RFC3339)}
		type listenReply struct {
			Status     string `json:"status"`
			ApprovalId string `json:"approval_id"`
			GrantId    string `json:"grant_id"`
			Expires    string `json:"expires"`
			Serving    bool   `json:"serving"`
		}
		var pending, repeated listenReply
		call("socket_listen", "sockets:listen", listenArgs, &pending)
		approvalId, err := sidecar.ParseId(pending.ApprovalId)
		if err != nil || approvalId == (sidecar.Id{}) || pending.Status != "approval_pending" || pending.GrantId != "" || pending.Serving {
			t.Fatal("the agent did not receive a pending listen decision with no service grant")
		}
		call("socket_listen", "sockets:listen", listenArgs, &repeated)
		if repeated != pending {
			t.Fatal("repeating the same listen did not retain its pending decision")
		}
		ring := requester.SocketKeyRing()
		if ring == nil || ring.Current() == nil {
			t.Fatal("the requesting device has no verified socket key")
		}
		approvedKey, err := ring.Current().TokenPath(approvedName)
		if err != nil {
			t.Fatal(err)
		}
		grantDst, err := sidecar.SocketListenGrantDst(approvedName, ring.Current())
		if err != nil {
			t.Fatal(err)
		}
		store := model.NewSocketStore(nil, nil)
		leases, err := store.ListListeners(ctx, networkId, approvedKey)
		if err != nil || len(leases) != 0 || requests.Load() != 0 {
			t.Fatalf("the pending approval already reached the origin or held a service lease: %v", err)
		}
		if err := requestRecord.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		items, err := canApprove.Pending(ctx)
		if err != nil || !slices.ContainsFunc(items, func(item *sidecar.SidecarRequestItem) bool {
			return item.ApprovalId == approvalId && item.LogId == vault.RepoId() && item.Render != nil &&
				item.Render.Kind == sidecar.SidecarActionListen && !item.Render.NameUnread &&
				item.Channel == protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE &&
				slices.Contains(item.Decisions, sidecar.SidecarDecisionApprove)
		}) {
			t.Fatalf("the separate device did not render the exact listen approval: %v", err)
		}
		rows, err := decisionRecord.Approvals().Pending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var stored *sidecar.StoredApprovalRequest
		var requestEntryId sidecar.Id
		for _, row := range rows {
			if row.Request != nil && row.Request.ApprovalId() == approvalId && row.LogId == vault.RepoId() && row.Refused == nil &&
				row.WriterSidecarId == requesterIdentity.SidecarId {
				stored = row.Request
				requestEntryId = row.EntryId
				break
			}
		}
		if stored == nil || !bytes.Equal(stored.Request.GetRequesterSidecarId(), requesterIdentity.SidecarId.Bytes()) ||
			stored.Request.GetSocketName() != approvedName || stored.Request.GetLocalPort() != uint32(localPort) ||
			stored.Request.GetUses() != 1 || stored.Action.Action.GetKind() != uint32(sidecar.SidecarActionListen) ||
			stored.Action.Action.GetExpiresMillis() != expires.UnixMilli() ||
			!slices.Equal(stored.Action.Action.GetGrantDst(), []string{grantDst}) ||
			!slices.Equal(stored.Action.Action.GetGrantAllow(), []string{"listen"}) {
			t.Fatal("the approval vault did not bind the synthetic name, origin port, signed expiry and blinded listen grant")
		}
		if stock != nil {
			t.Log("WEB-4 approving device verified the bound pending listen request")
			if stock.at(web4StockPending) {
				entry, ok := decisionRecord.Reader().Entry(vault.RepoId(), requestEntryId)
				if !ok || entry == nil || entry.Header == nil || entry.Kind() != sidecar.RecordKindApproval || !bytes.Equal(entry.Body, stored.Bytes) {
					t.Fatal("the approving device did not open the original signed pending request")
				}
				stock.checkRead(ctx, t, world, approvingWorker, vault.RepoId(), requesterIdentity.SidecarId, entry)
			}
		}
		if err := canApprove.Decide(ctx, approvalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove}, sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatal(err)
		}
		if err := decisionRecord.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		decision, err := requestRecord.Approvals().Decision(ctx, approvalId)
		if err != nil || decision == nil || !decision.Binds(stored) || !bytes.Equal(decision.Signed.GetSignerId(), approverIdentity.SidecarId.Bytes()) ||
			decision.Verify(bridge.SignedKeyAlgEd25519, approverIdentity.IdentityPublicKey) != nil ||
			decision.Decision.GetChannel() != uint32(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE) ||
			decision.Decision.GetDecision() != uint32(protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE) || decision.Decision.GetUses() != 1 {
			t.Fatalf("the requester did not receive the separate device's signed decision: %v", err)
		}
		if stock != nil {
			t.Log("WEB-4 requester verified the separate device's signed listen decision")
			if stock.at(web4StockDecision) {
				stock.checkDecision(ctx, t, world, orchestrator, requestRecord, vault.RepoId(), approverIdentity.SidecarId, decision)
			}
		}
		if err := gate.Inbox().Poll(ctx); err != nil {
			t.Fatal(err)
		}
		var approved listenReply
		call("socket_listen", "sockets:listen", listenArgs, &approved)
		grantId := sidecar.AclGrantId(approvalId, stored.Action.PayloadSha256())
		if approved.GrantId != hex.EncodeToString(grantId[:]) || approved.Status != "listening" ||
			approved.ApprovalId != "" || approved.Expires != expires.Format(time.RFC3339) || !approved.Serving {
			t.Fatal("the agent did not serve the exact approved application grant")
		}
		state := orchestrator.Follower().AclEngine().State()
		if state == nil {
			t.Fatal("the approved device lost its verified socket policy")
		}
		grant := state.MayListen(sidecar.AclSidecarSubject(requesterIdentity.SidecarId), sidecar.AclSocketName{NameToken: approvedKey}, time.Now())
		if !grant.Allowed || !bytes.Equal(grant.Rule.GetRuleId(), grantId[:]) ||
			!bytes.Equal(grant.Rule.GetSourceRuleId(), stored.Action.Action.GetRuleId()) || grant.Rule.GetExpires() != expires.UnixMilli() {
			t.Fatal("the device's verified policy does not hold the approved listen grant")
		}

		var lease *socketsservice.SocketStoreListener
		leaseCtx, cancelLease := context.WithTimeout(ctx, 15*time.Second)
		defer cancelLease()
		web4AwaitLeases(leaseCtx, t, networkId, approvedKey, func(leases []*socketsservice.SocketStoreListener) bool {
			lease = web4WorkerLease(leases, orchestrator)
			return len(leases) == 1 && lease != nil && lease.Candidate.Serving && !lease.Candidate.Draining
		})
		if lease.SidecarId == nil || *lease.SidecarId != connect.Id(requesterIdentity.SidecarId) ||
			lease.Candidate.ListenId == (connect.Id{}) || lease.Registration.Name != "" ||
			!bytes.Equal(lease.Registration.NameToken, approvedKey) || len(lease.Registration.SealedName) == 0 {
			t.Fatal("the approved registrar lease did not bind the enrolled device and the blinded application name")
		}
		type socketStatus struct {
			Name      string `json:"name"`
			Listening bool   `json:"listening"`
			Serving   bool   `json:"serving"`
			Draining  bool   `json:"draining"`
			LocalPort int    `json:"local_port"`
		}
		statusArgs := map[string]any{"name": approvedName}
		var ready socketStatus
		call("socket_status", "sockets:status", statusArgs, &ready)
		if ready.Name != approvedName || !ready.Listening || !ready.Serving || ready.Draining || ready.LocalPort != localPort {
			t.Fatal("the agent's live socket status did not show the approved service")
		}
		peerDevice := workers[0]
		peer := peerDevice.Sidecar()
		// An application dial also checks the publisher's listen grant in the worker's own verified policy.
		// Wait for the signed log and its installed ACL before asking the worker to use the new registration.
		func() {
			policyCtx, cancelPolicy := context.WithTimeout(ctx, 15*time.Second)
			defer cancelPolicy()
			grantPin := state.Pin()
			position := max(grantPin.GetVersion(), lease.PolicyVersion)
			follower := peerDevice.Follower()
			engine, config := follower.StandingPolicy()
			acl := follower.AclFollower()
			if engine == nil || config == nil || acl == nil || position == 0 {
				t.Fatal("the worker or the approved lease has no verified socket policy")
			}
			initialPosition := engine.Pin().GetVersion()
			verified, err := config.WaitFor(policyCtx, position)
			if err != nil || verified == nil || !verified.OnChain(grantPin) {
				t.Fatalf("the worker did not verify the publisher's grant at config position %d: %v", position, err)
			}
			for {
				installed, changed := acl.GrantsChanged()
				if installed >= position {
					break
				}
				select {
				case <-policyCtx.Done():
					t.Fatalf("the worker's socket ACL stayed at %d while waiting for position %d: %v", installed, position, policyCtx.Err())
				case <-changed:
				}
			}
			workerRing := peer.SocketKeyRing()
			if workerRing == nil || workerRing.Current() == nil {
				t.Fatal("the worker has no verified socket key")
			}
			workerKey, err := workerRing.Current().TokenPath(approvedName)
			if err != nil || !bytes.Equal(workerKey, approvedKey) {
				t.Fatalf("the worker's key does not resolve the same approved socket name: %v", err)
			}
			workerPolicy := engine.State()
			verified = config.State()
			if workerPolicy == nil || verified == nil || !verified.OnChain(workerPolicy.Pin()) ||
				workerPolicy.Pin().GetVersion() < position {
				t.Fatal("the worker's installed ACL is outside its verified config chain")
			}
			workerDial := workerPolicy.MayDialSocket(sidecar.AclSidecarSubject(peer.Identity().SidecarId), workerKey, time.Now())
			publisherListen := workerPolicy.MayListen(sidecar.AclSidecarSubject(requesterIdentity.SidecarId), sidecar.AclSocketName{NameToken: workerKey}, time.Now())
			if !workerDial.Allowed || !publisherListen.Allowed || !bytes.Equal(publisherListen.Rule.GetRuleId(), grantId[:]) {
				t.Fatal("the worker's verified policy does not admit its dial and the publisher's exact approved listener")
			}
			t.Logf("The worker's installed ACL held position %d before readiness and now verifies the approved listener at %d through position %d.",
				initialPosition, grantPin.GetVersion(), workerPolicy.Pin().GetVersion())
		}()
		func() {
			dialCtx, cancelDial := context.WithTimeout(ctx, 10*time.Second)
			defer cancelDial()
			ticker := time.NewTicker(DefaultWorldTlsSettings().RetryInterval)
			defer ticker.Stop()
			var stream *sidecar.SocketConn
			attempts := 0
			for {
				attempts++
				var err error
				stream, err = peer.Dial(dialCtx, approvedName, nil)
				if err == nil {
					break
				}
				if !errors.Is(err, sidecar.ErrSocketNoListener) {
					t.Fatalf("dial the approved application name from a worker: %v", err)
				}
				select {
				case <-dialCtx.Done():
					t.Fatalf("the worker still found no listener for the verified name after %d dials: %v", attempts, dialCtx.Err())
				case <-ticker.C:
				}
				rows, err := store.ListListeners(dialCtx, networkId, approvedKey)
				if err != nil || len(rows) != 1 || rows[0].Candidate.ListenId != lease.Candidate.ListenId ||
					!rows[0].Candidate.Serving || rows[0].Candidate.Draining || rows[0].Candidate.LeaseExpireMillis <= time.Now().UnixMilli() {
					t.Fatalf("the approved registration changed while the worker's first dial was pending: %v", err)
				}
			}
			defer stream.Close()
			t.Logf("The worker reached the same approved listener after %d dial attempts.", attempts)
			ticket := stream.Ticket()
			if ticket == nil || !bytes.Equal(ticket.GetListenId(), lease.Candidate.ListenId.Bytes()) ||
				!bytes.Equal(ticket.GetListenerClientId(), requesterIdentity.ClientId.Bytes()) ||
				!bytes.Equal(ticket.GetDialerClientId(), peer.Identity().ClientId.Bytes()) || !bytes.Equal(ticket.GetNameToken(), approvedKey) {
				t.Fatal("the worker's stream did not use the approved listener's exact blinded ticket")
			}
			deadline, _ := dialCtx.Deadline()
			if err := stream.SetDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			request, err := http.NewRequestWithContext(dialCtx, http.MethodGet, "http://workshop.example"+jobPath, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Close = true
			if err := request.Write(stream); err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(bufio.NewReader(stream), request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			content, err := io.ReadAll(io.LimitReader(response.Body, int64(len(body)+1)))
			if err != nil || response.StatusCode != http.StatusOK || string(content) != body || requests.Load() != 1 {
				t.Fatalf("the approved name did not deliver exactly one request to the local app: %v", err)
			}
		}()
		var removed struct {
			Status string `json:"status"`
		}
		call("socket_unlisten", "sockets:unlisten", statusArgs, &removed)
		if removed.Status != "unlistened" {
			t.Fatal("the agent did not remove its approved application listener")
		}
		var ended socketStatus
		call("socket_status", "sockets:status", statusArgs, &ended)
		if ended.Name != approvedName || ended.Listening || ended.Serving || ended.LocalPort != 0 {
			t.Fatal("the agent still showed the stopped listener")
		}
		removeCtx, cancelRemove := context.WithTimeout(ctx, 15*time.Second)
		defer cancelRemove()
		web4AwaitLeases(removeCtx, t, networkId, approvedKey, func(leases []*socketsservice.SocketStoreListener) bool {
			return len(leases) == 0
		})
		stream, err := peer.Dial(removeCtx, approvedName, nil)
		if stream != nil {
			stream.Close()
		}
		if !errors.Is(err, sidecar.ErrSocketNoListener) || requests.Load() != 1 {
			t.Fatalf("a fresh worker dial did not observe the closed listener: %v", err)
		}
		t.Log("The agent discovered the worker queue, obtained a separate device's signed listen approval, served one real app request and removed its listener.")
		if stock.at(web4StockRemoved) {
			stock.checkDecision(ctx, t, world, orchestrator, requestRecord, vault.RepoId(), approverIdentity.SidecarId, decision)
		}
		if stock != nil {
			stock.finish(t, world)
		}
	})
}

// The receiver-side ledger counts accepted jobs independently of what the dialer is told.
type web4JobReceipts struct {
	stateLock sync.Mutex
	receivers [web4JobCount][]int
	errors    []error
}

// Each stream receives one job number and answers with the worker that really accepted that job.
func (self *web4JobReceipts) serve(connection *sidecar.SocketConn, worker int) error {
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(25 * time.Second)); err != nil {
		return err
	}
	var encoded [2]byte
	if _, err := io.ReadFull(connection, encoded[:]); err != nil {
		return err
	}
	id := int(binary.BigEndian.Uint16(encoded[:]))
	if web4JobCount <= id {
		return fmt.Errorf("the worker received an unknown job %d", id)
	}
	self.stateLock.Lock()
	self.receivers[id] = append(self.receivers[id], worker)
	self.stateLock.Unlock()
	if _, err := connection.Write([]byte{byte(worker + 1)}); err != nil {
		return err
	}
	if id == web4HeldJob {
		var finish [1]byte
		if _, err := io.ReadFull(connection, finish[:]); err != nil || finish[0] != 1 {
			return fmt.Errorf("the held job did not finish: %v", err)
		}
		if _, err := connection.Write([]byte{2}); err != nil {
			return err
		}
	}
	return nil
}

// Carries receiver protocol failures back to the test goroutine.
func (self *web4JobReceipts) recordError(err error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.errors = append(self.errors, err)
}

// A complete receipt set contains exactly one matching worker for each job.
func (self *web4JobReceipts) requireOneEach(t testing.TB, acknowledgments [web4JobCount]int, workerCount int) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.errors) != 0 {
		t.Fatalf("worker stream failed: %v", self.errors[0])
	}
	counts := make([]int, workerCount)
	for id, receivers := range self.receivers {
		if len(receivers) != 1 || receivers[0] != acknowledgments[id] {
			t.Fatalf("job %d recorded %v against worker %d's acknowledgment", id, receivers, acknowledgments[id])
		}
		counts[receivers[0]] += 1
	}
	t.Logf("Each of %d jobs reached one worker. Deliveries by worker %v", web4JobCount, counts)
}

// Opens one ordinary application socket and exchanges its bounded job request and acknowledgment.
func dialWeb4Job(ctx context.Context, t testing.TB, orchestrator *sidecar.Sidecar, job int) (*sidecar.SocketConn, int) {
	t.Helper()
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	connection, err := orchestrator.Dial(dialCtx, web4JobSocket, nil)
	if err != nil {
		t.Fatalf("dial job %d: %v", job, err)
	}
	ok := false
	defer func() {
		if !ok {
			connection.Close()
		}
	}()
	deadline, _ := dialCtx.Deadline()
	if err := connection.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	encoded := binary.BigEndian.AppendUint16(nil, uint16(job))
	if _, err := connection.Write(encoded); err != nil {
		t.Fatalf("send job %d: %v", job, err)
	}
	var acknowledgment [1]byte
	if _, err := io.ReadFull(connection, acknowledgment[:]); err != nil {
		t.Fatalf("read job %d's worker acknowledgment: %v", job, err)
	}
	if job == web4HeldJob {
		if err := connection.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	ok = true
	return connection, int(acknowledgment[0]) - 1
}

// Publishes the private socket key through the authorized config writer, honoring the real base limit.
func web4JobKey(ctx context.Context, t testing.TB, world *World, network *WorldNetwork) []byte {
	t.Helper()
	writer := network.Owner().Follower().Client().ConfirmedWriter()
	if writer == nil {
		t.Fatal("the network's owner has no verified config writer")
	}
	key := sidecar.NewSocketKeyFile()
	defer clear(key.GetCurrentKey())
	wire, err := sidecar.MarshalSocketKeyFile(key)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wire)
	saveCtx, cancel := context.WithTimeout(ctx, world.Settings().RateLimitWaitTimeout)
	defer cancel()
	for {
		pin, err := writer.SaveHead(saveCtx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadSocketKeyPath, wire)
		})
		if err == nil {
			if err := network.Sync(ctx, pin.GetVersion()); err != nil {
				t.Fatal(err)
			}
			break
		}
		var refusal *sidecar.SidecarApiError
		if !errors.As(err, &refusal) || refusal.Status != http.StatusTooManyRequests || refusal.RetryAfterMs == 0 {
			t.Fatalf("save the jobs socket key: %v", err)
		}
		select {
		case <-saveCtx.Done():
			t.Fatalf("wait to save the jobs socket key: %v", saveCtx.Err())
		case <-time.After(time.Duration(refusal.RetryAfterMs) * time.Millisecond):
		}
	}
	keys, err := sidecar.NewSocketKeys(sidecar.Id(network.NetworkId), key.GetCurrentKey())
	if err != nil {
		t.Fatal(err)
	}
	token, err := keys.TokenPath(web4JobSocket)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// Finds a particular worker in the registrar's actual lease view.
func web4WorkerLease(leases []*socketsservice.SocketStoreListener, worker *sidecart3.T3Device) *socketsservice.SocketStoreListener {
	id := connect.Id(worker.Sidecar().Identity().ClientId)
	for _, lease := range leases {
		if lease.Candidate.ListenerClientId == id {
			return lease
		}
	}
	return nil
}

// Waits for a lease transition without substituting the fixture's expected state for the service's.
func web4AwaitLeases(ctx context.Context, t testing.TB, networkId connect.Id, nameKey []byte, ready func([]*socketsservice.SocketStoreListener) bool) {
	t.Helper()
	store := model.NewSocketStore(nil, nil)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		leases, err := store.ListListeners(ctx, networkId, nameKey)
		if err != nil {
			t.Fatalf("read the named socket's leases: %v", err)
		}
		if ready(leases) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the named socket's lease state did not change in time: %v", ctx.Err())
		case <-ticker.C:
		}
	}
}

// The TLS listen uses an ordinary signed device approval and is closed when the grant ends.
func TestE2eUserWeb4HostedApprovedListenExpires(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockDns, WorldBlockDnsedge, WorldBlockTlsedge}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "leased-workshop", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		requester, approver := network.Owner(), network.Clients[1]
		tlsSettings := DefaultWorldTlsSettings()
		if err := world.VerifyNetwork(ctx, network, true, tlsSettings); err != nil {
			t.Fatal(err)
		}
		dns, err := requester.Sidecar().Dns()
		if err != nil {
			t.Fatal(err)
		}
		zone, err := dns.Zone(ctx)
		if err != nil || zone == nil || zone.Apex() == "" {
			t.Fatalf("load the workshop zone: %v", err)
		}
		if err := world.IssueTlsCertificateRow(ctx, requester, zone, tlsSettings); err != nil {
			t.Fatal(err)
		}
		const host = "leased"
		const name = "tls/443/" + host
		policy := fmt.Sprintf(`{
			"grants":[{"src":["autogroup:member"],"dst":["dns:%s"],"allow":["publish"],"audience":"public","app_mode":"raw","expires":%q}],
			"requests":[{"src":["autogroup:member"],"dst":["sock:%s"],"allow":["listen"],"maxExpiry":"1h","approver":["autogroup:self"],"evidence":["device"]}]
		}`, host, time.Now().UTC().Add(time.Hour).Format(time.RFC3339), name)
		if _, err := world.SaveAclPolicy(ctx, network, requester, policy); err != nil {
			t.Fatal(err)
		}

		evs, err := requester.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		member := network.MemberId()
		vault, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &member, Confirmed: true})
		if err != nil {
			t.Fatal(err)
		}
		requestRecord := web4ApprovalRecord(ctx, t, requester)
		decisionRecord := web4ApprovalRecord(ctx, t, approver)
		gate, err := world.InstallApprovalGate(ctx, requester)
		if err != nil {
			t.Fatal(err)
		}
		canApprove, err := approver.Sidecar().ApprovalApprover()
		if err != nil {
			t.Fatal(err)
		}
		if err := world.StartSockets(ctx, requester); err != nil {
			t.Fatal(err)
		}
		const grantLife = 25 * time.Second
		listen := &sidecar.SocketListenSettings{AppMode: "raw", Expires: grantLife}
		requested := time.Now()
		listener, err := world.Listen(ctx, requester, name, listen, tlsSettings)
		if listener != nil {
			listener.Close()
			t.Fatal("the listener opened while still waiting for device approval")
		}
		var pending *sidecar.ApprovalPendingError
		if !errors.As(err, &pending) {
			t.Fatalf("ask for the time-limited listen: %v", err)
		}
		networkId := connect.Id(network.NetworkId)
		leases, err := model.NewSocketStore(nil, nil).ListListeners(ctx, networkId, []byte(name))
		if err != nil || len(leases) != 0 {
			t.Fatalf("the pending listen held %d service leases: %v", len(leases), err)
		}
		if err := requestRecord.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		items, err := canApprove.Pending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range items {
			if item.ApprovalId == pending.ApprovalId && item.LogId == vault.RepoId() && item.Render != nil &&
				item.Render.Kind == sidecar.SidecarActionListen && item.Channel == protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE {
				found = true
				break
			}
		}
		if !found {
			t.Fatal("the separate device did not receive the bound listen request")
		}
		if err := canApprove.Decide(ctx, pending.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove}, sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatal(err)
		}
		if err := decisionRecord.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if err := gate.Inbox().Poll(ctx); err != nil {
			t.Fatal(err)
		}
		listener, err = world.Listen(ctx, requester, name, listen, tlsSettings)
		if err != nil {
			t.Fatalf("register the approved listener: %v", err)
		}
		defer listener.Close()
		expires := listener.GrantExpires()
		if expires.Before(requested.Add(grantLife-time.Second)) || expires.After(requested.Add(grantLife+time.Second)) {
			t.Fatalf("the listen grant ended at %s, want near %s", expires, requested.Add(grantLife))
		}
		serverName := worldTlsServerName(host, zone.Apex())
		spki, err := worldTlsKeySpkiSha256(requester)
		if err != nil {
			t.Fatal(err)
		}
		echo, err := worldServeTlsEcho(requester, listener, serverName, func(line []byte) []byte {
			return append([]byte("workshop: "), append(bytes.Clone(line), '\n')...)
		}, tlsSettings)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			listener.Close()
			echo.Wait()
		}()
		visitCtx, stopVisit := context.WithDeadline(ctx, expires)
		defer stopVisit()
		if err := world.AwaitTlsVisit(visitCtx, serverName, spki, []byte("ready"), []byte("workshop: ready"), tlsSettings); err != nil {
			t.Fatalf("visit the approved TLS listener: %v", err)
		}
		expireCtx, stop := context.WithDeadline(ctx, expires.Add(45*time.Second))
		defer stop()
		web4AwaitLeases(expireCtx, t, networkId, []byte(name), func(leases []*socketsservice.SocketStoreListener) bool {
			if time.Now().Before(expires) && len(leases) != 1 {
				t.Fatal("the approved socket lost its lease before the grant ended")
			}
			return len(leases) == 0
		})
		closed, err := listener.AcceptSocket(expireCtx)
		if closed != nil {
			closed.Close()
		}
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("the expired listener did not close locally: %v", err)
		}
		t.Log("A device approved the short TLS listen, which served its authorized request and closed at expiry.")
	})
}

// Gives each device a real member-vault record for its own approval rows.
func web4ApprovalRecord(ctx context.Context, t testing.TB, device *sidecart3.T3Device) *sidecar.SidecarRecord {
	t.Helper()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	record, err := device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(device.Follower().Client(), evs); err != nil {
		t.Fatal(err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	return record
}

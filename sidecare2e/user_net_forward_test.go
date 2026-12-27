//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// NET-3 composes the daemon's local forward, grant filer and private packet
// tunnel with two loopback echo services, a signer and a movable device clock.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/device"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A port forward needs Ben's signature, carries only the approved port, and
// retires the listener and connection at the end of Dana's grant.
func TestE2eUserNet3Database(t *testing.T) {
	stock := readUserNet3Qualification(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	requireLoopbackOnly(t, "the hosted forward fixture")
	closing := newCaseClose(t, "NET-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		const databasePort = 5432
		const mapsPort = 8080
		clock := sidecartest.NewFakeClock(time.Now())
		settings := DefaultItBridgeSettings()
		settings.Seed = 3
		settings.NetworkName = "private-port-forward"
		settings.SubnetCount = 0
		settings.CampusPrefix = netip.Prefix{}
		settings.ForwardCount = 1
		settings.ForwardHostCount = 1
		settings.ClientCount = 1
		settings.ForwardPortBase = mapsPort
		settings.Wire.Bridge = func(settings *device.BridgeSettings) {
			settings.Clock = clock
			settings.LinkIdleTimeout = 2 * time.Hour
			settings.ClockCheckInterval = 0
		}
		settings.World = DefaultWorldSettings()
		settings.World.NetworkCount = 0
		settings.World.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.World.T3 = sidecart3.DefaultT3WorldSettings()
		settings.World.T3.FollowerBridgeBodyJudge = true
		settings.World.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		closing.join(settings.World)
		world := NewItBridgeWorld(t, settings)
		// Join the hosted world and its workers before TestEnv drops their stores.
		defer world.world.Close()
		defer world.Close()
		if stock != nil {
			world.world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				stock.storeFaults.Add(1)
			})
		}
		ctx, cancel := world.world.StepContext(t.Context(), world.world.HostsSettings().CaseTimeout)
		defer cancel()
		ben, dana := world.hosts[0], world.clients[0]
		hearUserNetLog(ctx, t, closing, world.owner.t3.Follower().Client())
		mapped := world.forwards[0].service
		database, err := newItBridgeService("ben-database", settings.ReadByteCount)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(database.close)
		loopback := netip.MustParseAddr("127.0.0.1")
		for _, port := range []uint16{databasePort, databasePort + 1} {
			ben.dialer.AddSubnet(netip.PrefixFrom(loopback, 32), port, database)
		}
		benAddress := world.hostAddresses[0]
		databaseAddress := netip.AddrPortFrom(benAddress, databasePort)
		mappedAddress := netip.AddrPortFrom(benAddress, mapsPort)
		from, to := []string{"sidecar:" + dana.SidecarId().String()}, []string{"sidecar:" + ben.SidecarId().String()}
		document, err := json.Marshal(map[string]any{
			"grants":   []map[string]any{{"src": from, "dst": to, "allow": []string{"dial"}, "ip": []string{"tcp:8080"}}},
			"requests": []map[string]any{{"src": from, "dst": to, "allow": []string{"dial"}, "approver": []string{"autogroup:self"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := world.saveDocument(ctx, string(document), nil); err != nil {
			world.FailProgress(t, "save the forward request and port map policy", err, nil)
		}
		nameBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ConfigNameTable{Names: []*protocol.ConfigName{{
			SidecarId: ben.SidecarId().Bytes(), Name: "ben-laptop",
		}}})
		if err != nil {
			t.Fatal(err)
		}
		writer := &itBridgeHeadWriter{world: world, device: world.owner}
		hearUserNetLog(ctx, t, closing, world.owner.t3.Follower().Client())
		if _, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadNamesPath, nameBytes)
		}); err != nil {
			world.FailProgress(t, "name Ben's laptop", err, nil)
		}
		if err := world.AwaitAdopted(ctx, world.tip()); err != nil {
			world.FailProgress(t, "adopt Ben's private reach policy", err, nil)
		}

		danaCore, benCore := dana.t3.Sidecar(), ben.t3.Sidecar()
		if _, err := world.world.InstallApprovalGate(ctx, dana.t3); err != nil {
			t.Fatal(err)
		}
		follower := dana.t3.Follower()
		grants := sidecar.NewAclGrantFiler(danaCore, follower.AclEngine())
		t.Cleanup(danaCore.RegisterEffectLookup(sidecar.SidecarActionForward, grants.Lookup))
		danaRecord, err := danaCore.Record()
		if err != nil {
			t.Fatal(err)
		}
		routes := &net3RouteWitness{RecordWriter: danaRecord.Writer(), accepted: make(chan *sidecar.RecordDraft, 4)}
		danaFiler, err := sidecar.NewBridgeFiler(&sidecar.BridgeFilerArgs{
			Sidecar: danaCore, Config: follower.Client(), Heads: follower.Heads(), AclLocal: follower.AclLocal,
			Grants: grants, Records: func() (sidecar.RecordWriter, error) { return routes, nil }, Clock: clock,
		})
		if err != nil {
			t.Fatal(err)
		}
		danaBackend := &net3BridgeBackend{BridgeFiler: danaFiler, endpoint: dana}
		benBackend := &net3BridgeBackend{BridgeFiler: ben.filer, endpoint: ben}
		stateDirectory := filepath.Join(t.TempDir(), "daemon")
		if err := os.Mkdir(stateDirectory, 0o700); err != nil {
			t.Fatal(err)
		}
		daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
			Instance: "net3", StateDirectory: stateDirectory, SocketPath: filepath.Join(stateDirectory, "ur.sock"),
			Local: sidecar.DefaultSidecarSettings().LocalSettings,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(daemon.Close)
		networkId := world.network.NetworkId
		bridges, err := sidecar.NewDaemonBridges(ctx, &sidecar.DaemonBridgesArgs{
			Backend: func(_ context.Context, id sidecar.Id, running *sidecar.Sidecar) (sidecar.DaemonBridgeBackend, error) {
				if id == networkId {
					switch running {
					case danaCore:
						return danaBackend, nil
					case benCore:
						return benBackend, nil
					}
				}
				return nil, sidecar.ErrDaemonBridgeUnwired
			},
			Listen: daemon.LocalListen, Clock: clock,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(bridges.Close)
		origin := &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}
		mapReply, err := bridges.Expose(ctx, networkId, benCore, origin, &sidecar.DaemonBridgeExposeParams{
			Port: mapsPort, Target: loopback.String(), TargetPort: uint32(mapped.TcpAddress().Port()),
		})
		if err != nil || mapReply == nil || mapReply.RuleId == "" || mapReply.ApprovalPendingId != nil {
			t.Fatalf("Ben maps the separate fixture port: %v, %v", mapReply, err)
		}
		mapId, err := hex.DecodeString(mapReply.RuleId)
		if err != nil {
			t.Fatal(err)
		}
		mapRule, err := world.awaitRule(ctx, ben, mapId, false)
		if err != nil || mapRule == nil || mapRule.Owner != ben.SidecarId() || !mapRule.Standing {
			t.Fatalf("Ben's standing map did not land: %v, %v", mapRule, err)
		}
		if err := world.AwaitAdopted(ctx, mapRule.FirstAt); err != nil {
			world.FailProgress(t, "adopt Ben's port map", err, nil)
		}
		net3CheckMap(t, ctx, world, dana, mapped, mappedAddress)

		clock.AdvanceTo(time.Now())
		expiresAt := clock.Now().Add(time.Hour).Truncate(time.Millisecond)
		params := &sidecar.DaemonBridgeForwardParams{Target: "ben-laptop", Port: databasePort, LocalPort: 15432,
			Listen: []string{loopback.String()}, ExpiresMs: expiresAt.UnixMilli()}
		pending, err := bridges.Forward(ctx, networkId, danaCore, origin, params)
		if err != nil || pending == nil || pending.ApprovalPendingId == nil || pending.Forward != nil || len(daemon.LocalListeners()) != 0 {
			t.Fatalf("Dana's unapproved forward: %v, %v", pending, err)
		}
		net3Denied(t, ctx, world, dana, database, databaseAddress)
		runId, agentId := sidecar.NewId(), sidecar.NewId()
		agent := &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActMcp, RunId: &runId, AgentId: &agentId}
		agentParams := *params
		agentParams.Port, agentParams.LocalPort = databasePort+1, 15433
		agentPending, err := bridges.Forward(ctx, networkId, danaCore, agent, &agentParams)
		if err != nil || agentPending == nil || agentPending.ApprovalPendingId == nil || agentPending.Forward != nil ||
			*agentPending.ApprovalPendingId == *pending.ApprovalPendingId || len(daemon.LocalListeners()) != 0 {
			t.Fatalf("the agent's unapproved forward: %v, %v", agentPending, err)
		}
		agentRequest, err := world.storedRequest(dana, *agentPending.ApprovalPendingId)
		if err != nil || !bytes.Equal(agentRequest.Request.GetRunId(), runId.Bytes()) || !bytes.Equal(agentRequest.Request.GetAgentId(), agentId.Bytes()) {
			t.Fatalf("the pending agent request lost its run binding: %v", err)
		}
		request, err := world.storedRequest(dana, *pending.ApprovalPendingId)
		if err != nil {
			t.Fatal(err)
		}
		detail, err := benCore.OpenActionDetail(request.Action)
		if err != nil || detail.GetTargetPort() != params.Port || request.Request.GetLocalPort() != params.LocalPort ||
			request.Action.Action.GetExpiresMillis() != params.ExpiresMs ||
			!bytes.Equal(request.Request.GetRequesterSidecarId(), dana.SidecarId().Bytes()) {
			t.Fatalf("Ben's approval preview did not identify Dana, the ports and the expiry: %v", err)
		}
		decision, err := world.approve(ben, request)
		if err != nil {
			t.Fatal(err)
		}
		if err := bridge.VerifySigned(decision, sidecar.ApprovalPurpose, bridge.SignedType_SIGNED_APPROVAL_DECISION,
			bridge.SignedKeyAlgDouble, benCore.Identity().IdentityPublicKey); err != nil {
			t.Fatalf("verify Ben's approval signature: %v", err)
		}
		origin.Decision = decision
		events := make(chan device.BridgeReachEvent, 8)
		remove := ben.currentWire().bridge.AddReachCallback(func(event device.BridgeReachEvent) {
			select {
			case events <- event:
			default:
			}
		})
		defer remove()
		answer, err := bridges.Forward(ctx, networkId, danaCore, origin, params)
		if err != nil || answer == nil || answer.Forward == nil || answer.ApprovalId == nil || *answer.ApprovalId != *pending.ApprovalPendingId ||
			answer.Forward.Target != ben.SidecarId() || answer.Forward.Port != params.Port || answer.Forward.LocalPort != int(params.LocalPort) ||
			answer.Forward.ExpiresMs != params.ExpiresMs || answer.Forward.LanExposed || len(answer.Forward.LocalAddresses) != 1 {
			t.Fatalf("the approved forward's listener: %v, %v", answer, err)
		}
		grantId, err := hex.DecodeString(answer.Forward.GrantId)
		approvedGrantId := sidecar.AclGrantId(*pending.ApprovalPendingId, request.Action.PayloadSha256())
		if err != nil || !bytes.Equal(grantId, approvedGrantId[:]) {
			t.Fatalf("the daemon did not return the signed grant's id: %v", err)
		}
		if err := world.AwaitAdopted(ctx, follower.Client().Pin().GetVersion()); err != nil {
			world.FailProgress(t, "adopt Dana's signed forward", err, nil)
		}
		select {
		case draft := <-routes.accepted:
			body, ok := draft.Body.(*protocol.RouteBody)
			if !ok || !bytes.Equal(draft.GrantId, grantId) || !bytes.Equal(draft.ActionId, request.Request.GetActionId()) ||
				!bytes.Equal(body.GetApprovalId(), pending.ApprovalPendingId.Bytes()) || !bytes.Equal(body.GetTargetSidecarId(), ben.SidecarId().Bytes()) ||
				body.GetTargetPort() != params.Port || body.GetExpiresMillis() != params.ExpiresMs {
				t.Fatal("Dana's accepted route record lost the approval, target or expiry")
			}
		default:
			t.Fatal("Dana's record writer did not accept the forward's route entry")
		}
		net3Denied(t, ctx, world, dana, database, netip.AddrPortFrom(benAddress, databasePort+1))
		localAddress, err := netip.ParseAddrPort(answer.Forward.LocalAddresses[0])
		if err != nil || !localAddress.Addr().IsLoopback() {
			t.Fatalf("the forward did not bind loopback: %v", err)
		}
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", localAddress.String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		if err := net3RoundTrip(conn, reader, world, "dana-local", database.owner, databaseAddress); err != nil {
			t.Fatal(err)
		}
		benRecord, err := benCore.Record()
		if err != nil {
			t.Fatal(err)
		}
		select {
		case event := <-events:
			if !bytes.Equal(event.GrantId[:], grantId) || sidecar.Id(event.Peer) != dana.SidecarId() ||
				event.TargetPort != databasePort || event.GrantExpiresMillis != params.ExpiresMs {
				t.Fatal("the provider's reach event did not identify the approved connection")
			}
			note, err := sidecar.BridgeReachNote(&sidecar.BridgeReachEvent{
				Kind: sidecar.RecordReachKind(event.Kind), GrantId: event.GrantId[:], Peer: sidecar.Id(event.Peer),
				PolicyVersion: event.PolicyVersion, GrantEndMillis: event.GrantExpiresMillis, StreamCount: event.StreamCount,
			})
			if err != nil {
				t.Fatal(err)
			}
			note.Owner, note.Approver, note.ActionId = dana.SidecarId().Bytes(), ben.SidecarId().Bytes(), request.Request.GetActionId()
			if err := benRecord.Reach().Note(note); err != nil {
				t.Fatal(err)
			}
			benRecord.Reach().Flush()
			if stats := benRecord.Reach().Stats(); stats.WrittenCount != 1 || stats.FailedCount != 0 {
				t.Fatalf("Ben's reach receipt did not reach the record writer: %+v", stats)
			}
		case <-time.After(world.settings.AttemptTimeout):
			t.Fatal("the database connection produced no reach record")
		}
		t.Log("Ben approved Dana's exact database port and the local record accepted the observed reach receipt")
		recoverAt := func(checkpoint uint64, label string) {
			if stock.selects(checkpoint) {
				stock.recoverDatabase(ctx, t, world, ben.dialer, database, localAddress, databaseAddress, label)
				forwards := bridges.Forwards(networkId)
				if len(forwards) != 1 || forwards[0].ForwardId != answer.Forward.ForwardId ||
					forwards[0].GrantId != answer.Forward.GrantId || forwards[0].Target != answer.Forward.Target ||
					forwards[0].Port != answer.Forward.Port || forwards[0].ExpiresMs != answer.Forward.ExpiresMs ||
					!slices.Equal(forwards[0].LocalAddresses, answer.Forward.LocalAddresses) || forwards[0].LanExposed {
					t.Fatal("the synthetic database restart changed the approved forward")
				}
			}
		}
		recoverAt(userNet3AfterReach, "after Ben's reach receipt")

		clock.AdvanceTo(expiresAt.Add(-time.Millisecond))
		t.Log("the fixture clock reached one millisecond before the signed expiry")
		recoverAt(userNet3BeforeDeadlineRead, "before the last pre-expiry read")
		if err := net3RoundTrip(conn, reader, world, "dana-local", database.owner, databaseAddress); err != nil {
			t.Fatalf("Dana's forward ended before its published deadline: %v", err)
		}
		t.Log("Dana's original TCP flow answered at the last millisecond of its grant")
		recoverAt(userNet3AfterDeadlineRead, "after the last pre-expiry read")
		clock.AdvanceTo(expiresAt)
		bridges.CheckClock()
		ben.currentWire().bridge.CheckClock()
		if err := conn.SetReadDeadline(time.Now().Add(world.settings.AttemptTimeout)); err != nil {
			t.Fatal(err)
		}
		var netErr net.Error
		if _, err := reader.ReadByte(); err == nil || errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatalf("Dana's existing forward did not end at expiry: %v", err)
		}
		if status, err := bridges.Status(ctx, networkId, danaCore); err != nil || len(status.Forwards) != 0 || len(daemon.LocalListeners()) != 0 {
			t.Fatalf("the daemon still holds a listener after expiry: %v, %v", status, err)
		}
		probe, stop := context.WithTimeout(ctx, world.settings.AttemptTimeout)
		defer stop()
		if fresh, err := (&net.Dialer{}).DialContext(probe, "tcp4", localAddress.String()); err == nil {
			fresh.Close()
			t.Fatal("the expired forward accepted a new local connection")
		}
		net3WaitDatabaseClosed(t, ctx, world, database)
		net3Denied(t, ctx, world, dana, database, databaseAddress)
		net3CheckMap(t, ctx, world, dana, mapped, mappedAddress)
		t.Log("the forward's grant expired, both socket endpoints closed, and the unrelated port map kept serving")
		if stock != nil {
			stock.finish(t, world.world, database)
		}
		closing.expect(&caseNetwork{
			network: world.network.T3Network, client: world.owner.t3.Follower().Client(), reached: true,
			deviceNames: map[sidecar.Id]string{
				world.owner.SidecarId(): "the admin's device", ben.SidecarId(): "Ben's laptop", dana.SidecarId(): "Dana's laptop",
			},
			statements: []string{
				"sidecar_admit by the admin's device", "sidecar_admit by the admin's device",
				// Ben's laptop names itself and the port it serves, and Dana's opens the reach he approved
				"bridge_address by Ben's laptop", "bridge_map by Ben's laptop", "grant_activate by Dana's laptop",
			},
		})
		closing.finish(ctx, t)
	})
}

const (
	userNet3BeforeDeadlineRead = iota
	userNet3AfterDeadlineRead
	userNet3AfterReach
	userNet3CheckpointCount
)

type userNet3Qualification struct {
	seed        uint64
	chaos       bool
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

func readUserNet3Qualification(t testing.TB) *userNet3Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("the NET-3 schedule requires the hosted stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	return &userNet3Qualification{seed: seed, chaos: chaos == "1"}
}

func (run *userNet3Qualification) selects(checkpoint uint64) bool {
	return run != nil && run.chaos && run.seed%userNet3CheckpointCount == checkpoint
}

// Stop only the synthetic database's accept socket. Dana's original stream
// remains in place for the independent grant-expiry assertion.
func (run *userNet3Qualification) recoverDatabase(ctx context.Context, t testing.TB, world *ItBridgeWorld,
	dialer *itBridgeDialer, database *itBridgeService, local, target netip.AddrPort, checkpoint string,
) {
	t.Helper()
	backend := database.TcpAddress()
	if !backend.Addr().IsLoopback() || !local.Addr().IsLoopback() {
		t.Fatal("NET-3 recovery requires the owned loopback listener and Dana's local forward")
	}
	before := len(database.Arrivals())
	dialsBefore := len(dialer.Dials())
	database.stateLock.Lock()
	listener := database.tcp
	database.stateLock.Unlock()
	if err := listener.Close(); err != nil {
		t.Fatalf("stop Ben's synthetic database TCP listener: %v", err)
	}
	probe, cancel := context.WithTimeout(ctx, world.settings.AttemptTimeout)
	defer cancel()
	direct, err := (&net.Dialer{}).DialContext(probe, "tcp4", backend.String())
	if direct != nil {
		direct.Close()
	}
	if direct != nil || !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("the owned backend did not refuse a direct loopback connection while stopped: %v", err)
	}
	func() {
		conn, err := (&net.Dialer{}).DialContext(probe, "tcp4", local.String())
		if err != nil {
			t.Fatalf("Dana's already-approved local forward was unavailable during the backend outage: %v", err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(world.settings.AttemptTimeout)); err != nil {
			t.Fatal(err)
		}
		nonce := world.nonce()
		_, writeErr := conn.Write(itBridgeRequest("dana-local", nonce, target.String()))
		line, readErr := bufio.NewReader(conn).ReadString('\n')
		if line != "" || readErr == nil || len(database.Arrivals()) != before {
			t.Fatalf("a fresh authorized transaction reached the stopped backend or got bytes: write %v, read %v", writeErr, readErr)
		}
	}()
	if !slices.ContainsFunc(dialer.Dials()[dialsBefore:], func(dial *ItBridgeDial) bool {
		address, err := netip.ParseAddrPort(dial.Address)
		return err == nil && address.Addr().Unmap() == backend.Addr() && address.Port() == target.Port() &&
			dial.Network == "tcp" && dial.Owner == database.owner
	}) {
		t.Fatal("Dana's authorized transaction did not reach the actual dial to the stopped synthetic listener")
	}
	t.Logf("NET-3 Dana's approved forward got zero reply bytes while the owned backend refused connections %s", checkpoint)

	restarted, err := net.Listen("tcp4", backend.String())
	if err != nil {
		t.Fatalf("restart Ben's synthetic database at the same loopback endpoint: %v", err)
	}
	database.stateLock.Lock()
	database.tcp = restarted
	generation := database.incarnation.Add(1)
	database.workers.Go(func() { database.acceptTcp(restarted) })
	database.stateLock.Unlock()

	readbackCtx, stop := context.WithTimeout(ctx, world.settings.AttemptTimeout)
	defer stop()
	conn, err := (&net.Dialer{}).DialContext(readbackCtx, "tcp4", local.String())
	if err != nil {
		t.Fatalf("reopen Dana's already-approved local forward: %v", err)
	}
	defer conn.Close()
	if err := net3RoundTrip(conn, bufio.NewReader(conn), world, "dana-local", database.owner, target); err != nil {
		t.Fatalf("Dana could not repeat the authorized transaction after the backend restart: %v", err)
	}
	arrivals := database.Arrivals()
	if database.TcpAddress() != backend || len(arrivals) != before+1 {
		t.Fatal("the same synthetic endpoint did not receive exactly one successful transaction after restart")
	}
	arrival := arrivals[before]
	if arrival.Incarnation != generation || arrival.Network != "tcp" || arrival.Client != "dana-local" ||
		arrival.Destination != target.String() {
		t.Fatal("Dana's readback came from a different backend generation or destination")
	}
	run.cuts++
	t.Logf("NET-3 Dana repeated the nonce-checked transaction on the same approved forward after one backend restart %s", checkpoint)
}

func (run *userNet3Qualification) finish(t testing.TB, world *World, database *itBridgeService) {
	t.Helper()
	want := 0
	if run.chaos {
		want = 1
	}
	if run.cuts != want || database.incarnation.Load() != int64(want) || run.storeFaults.Load() != 0 ||
		world.Block(WorldBlockEvs).RunCount() != 1 || world.Block(WorldBlockGkm).RunCount() != 1 {
		t.Fatalf("NET-3 verified %d synthetic TCP restarts (want %d) and observed %d store fault plans", run.cuts, want, run.storeFaults.Load())
	}
	run.completed = true
}

func (run *userNet3Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !run.completed {
		t.Fatal("NET-3 did not complete the hosted journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"NET-3","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(run.seed, 10), run.chaos, run.cuts)
}

// Adapts a T3 tunnel and production filer to the daemon bridge facade.
type net3BridgeBackend struct {
	*sidecar.BridgeFiler
	endpoint *itBridgeDevice
}

// Identifies the signed-in device that files bridge actions.
func (self *net3BridgeBackend) SidecarId() sidecar.Id {
	return self.endpoint.SidecarId()
}

// Reads the current hosted device bridge status.
func (self *net3BridgeBackend) List(context.Context) (*sidecar.DaemonBridgeList, error) {
	status := self.endpoint.currentWire().bridge.Status()
	return &sidecar.DaemonBridgeList{State: status.State.String(), Block: status.Block.String()}, nil
}

// Resolves a private label from the verified config head.
func (self *net3BridgeBackend) ResolveSidecar(ctx context.Context, name string) (sidecar.Id, error) {
	return self.ResolvePeer(ctx, name)
}

// The normal TCP dial through this device's private TUN stack.
func (self *net3BridgeBackend) DialForward(ctx context.Context, network string, address netip.AddrPort) (net.Conn, error) {
	if network != "tcp" {
		return nil, fmt.Errorf("unexpected forward protocol %q", network)
	}
	return self.endpoint.currentWire().DialTcp(ctx, address)
}

// Observes route drafts after the native record writer accepts them.
type net3RouteWitness struct {
	sidecar.RecordWriter
	accepted chan *sidecar.RecordDraft
}

// Writes to the real device record before reporting a route to the fixture.
func (self *net3RouteWitness) Append(draft *sidecar.RecordDraft) ([]*sidecar.RecordEntryRef, error) {
	refs, err := self.RecordWriter.Append(draft)
	if err == nil && draft.Kind == sidecar.RecordKindRoute {
		self.accepted <- draft
	}
	return refs, err
}

// Takes one nonce-checked application reply on the provided private TCP flow.
func net3RoundTrip(conn net.Conn, reader *bufio.Reader, world *ItBridgeWorld, client, server string, address netip.AddrPort) error {
	nonce := world.nonce()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	if _, err := conn.Write(itBridgeRequest(client, nonce, address.String())); err != nil {
		return err
	}
	line, err := reader.ReadString('\n')
	if err != nil {
		return err
	}
	owner, _, err := itBridgeParseAnswer(line, nonce)
	if err != nil || owner != server {
		return fmt.Errorf("expected %s's private service reply, got %q: %v", server, owner, err)
	}
	showUserNetWords(client, server+"'s answer", line, nonce)
	return nil
}

// Exercises a fresh TCP stream over Ben's separately mapped port.
func net3CheckMap(t testing.TB, ctx context.Context, world *ItBridgeWorld, dana *itBridgeDevice, mapped *itBridgeService, address netip.AddrPort) {
	t.Helper()
	conn := openNet2Lan(t, ctx, world, dana, address)
	defer conn.conn.Close()
	if err := net3RoundTrip(conn.conn, conn.reader, world, "dana-map", mapped.owner, address); err != nil {
		t.Fatalf("Ben's unrelated port map: %v", err)
	}
}

// A port outside Dana's live grant must neither connect nor reach the real service.
func net3Denied(t testing.TB, ctx context.Context, world *ItBridgeWorld, dana *itBridgeDevice, database *itBridgeService, address netip.AddrPort) {
	t.Helper()
	before := len(database.Arrivals())
	probe, cancel := context.WithTimeout(ctx, world.settings.AttemptTimeout)
	defer cancel()
	conn, err := dana.currentWire().DialTcp(probe, address)
	if err == nil {
		conn.Close()
		t.Fatalf("the unapproved address %s accepted a TCP connection", address)
	}
	if len(database.Arrivals()) != before {
		t.Fatalf("the unapproved address %s reached Ben's database", address)
	}
}

// Waits for the real destination socket to be released after the forward expires.
func net3WaitDatabaseClosed(t testing.TB, ctx context.Context, world *ItBridgeWorld, database *itBridgeService) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, world.settings.AttemptTimeout)
	defer cancel()
	for {
		database.stateLock.Lock()
		open := len(database.conns)
		database.stateLock.Unlock()
		if open == 0 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("Ben's database still has %d open sockets after expiry", open)
		case <-time.After(world.settings.AdoptPollInterval):
		}
	}
}

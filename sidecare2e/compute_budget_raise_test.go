//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
)

const (
	computeBudgetChildEnv = "SIDECAR_E2E_BUDGET_TLS_CHILD"
	computeBudgetDomain   = "budget.sidecar.example"
	computeBudgetHost     = worldBlockComputeLedger + "." + computeBudgetDomain
	computeBudgetPath     = "/v1/budget/raise"
)

// A session of its own for a test's child that has a daemon in it, as ur starts its daemon. The daemon judges a caller by
// who leads the caller's group too, and in the test's group that is whatever started the test.
func daemonSession() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}

// Files kind 21, has another enrolled device approve it, and retries the
// same effect after the broker commits but its reply cannot reach the device.
// The compute-6 scan checks private approval details against the broker's
// request bodies, Postgres, Redis and the process logs.
func TestComputeBudgetRaiseStoredOnce(t *testing.T) {
	if os.Getenv(computeBudgetChildEnv) != strconv.Itoa(os.Getppid()) {
		timeout := defaultE2eHostsSettings().CaseTimeout
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		command := exec.CommandContext(ctx, executable, "-test.run=^"+t.Name()+"$", "-test.timeout="+timeout.String())
		command.SysProcAttr = daemonSession()
		command.Env = append(os.Environ(), computeBudgetChildEnv+"="+strconv.Itoa(os.Getpid()),
			"BY_LOG_LOGTOSTDERR=false", "BY_LOG_STDERRTHRESHOLD=FATAL")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("isolated budget test: %v\n%s", err, output)
		}
		return
	}
	logDir := prepareComputePrivacyLogs(t)

	tlsConfig := computeBudgetTLS(t)

	e2eTestEnv().Run(t, func(t testing.TB) {
		listener, port := listenForComputeBudget(t)
		defer listener.Close()
		world := newComputeLedgerWorldOnDomain(t, net.JoinHostPort(computeBudgetDomain, port))
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		capture, report := captureComputePrivacyStores(ctx, t, logDir)
		route := &computeBudgetRoute{
			authority: net.JoinHostPort(computeBudgetHost, port),
			upstream:  &worldLb{block: world.Block(worldBlockComputeLedger)},
		}
		https := startComputeBudgetTLS(listener, tlsConfig, route)
		defer https.Close()

		network := world.addNetwork(ctx, "budget-raise", 2, world.configureDevice)
		networkId := sidecar.Id(network.NetworkId)
		if rebuilt, err := computeledger.ComputeRebuild(world.env, ctx, world.settings, networkId, world.inferenceBudgets); err != nil || !rebuilt {
			t.Fatalf("create the network's budget projection: rebuilt=%t, %v", rebuilt, err)
		}
		approval := newComputeBudgetApproval(ctx, world, network)
		run := func(stored *sidecar.StoredCanonicalAction) *sidecar.SidecarOutcome {
			t.Helper()
			outcome, err := approval.run(ctx, stored)
			if err != nil {
				t.Fatal(err)
			}
			return outcome
		}

		// The broker can keep the agent's opaque ID and cap. The approval's summary and the gateway
		// grant ID are private device fields, even though both approvals traverse the same broker route.
		agentId, grantAgentId := sidecar.NewId(), sidecar.NewId()
		grants, err := network.Owner().Sidecar().GatewayGrants()
		if err != nil {
			t.Fatal(err)
		}
		gatewayGrant, _, err := grants.Make(ctx, &sidecar.GatewayGrantArgs{Harness: "codex", AgentLabel: "codex", AgentId: grantAgentId})
		if err != nil {
			t.Fatal(err)
		}
		grantId := gatewayGrant.GrantId
		capture.Forbid("private gateway grant ID bytes", grantId.Bytes())
		capture.Forbid("private gateway grant ID text", []byte(grantId.String()))
		agentAmount := 8 * computeLedgerCredit
		agentAction, agentApproval := approval.approve(ctx, &sidecar.ComputeBudgetRaiseArgs{
			AgentId: &agentId, Period: "day", CurrentNanoUsd: 5 * computeLedgerCredit, AmountNanoUsd: agentAmount,
			Summary: capture.CanaryText("private agent budget summary"),
		}, 0)

		first := run(agentAction)
		var refusal *sidecar.ComputeServiceError
		if first.State != sidecar.ApprovalOutcomeUncertain ||
			!errors.As(first.Err, &refusal) || refusal.Status != http.StatusBadGateway {
			t.Fatalf("outcome after the lost broker reply: %+v", first)
		}
		requireComputeBudgetRaiseCount(ctx, t, world.env, networkId, 1)
		retry := run(agentAction)
		if retry.State != sidecar.ApprovalOutcomeDone || retry.Err != nil {
			t.Fatalf("outcome after the retry: %+v", retry)
		}
		requireComputeBudgetRaiseCount(ctx, t, world.env, networkId, 1)

		agentKey := sidecar.ApprovalEffectKey(agentApproval, agentAction.ActionId(agentApproval))
		agentKeyHash := sha256.Sum256([]byte(base64.RawURLEncoding.EncodeToString(agentKey[:])))
		presentations := route.presentations()
		if len(presentations) != 2 || presentations[0].keyHash != agentKeyHash || presentations[1].keyHash != agentKeyHash ||
			!bytes.Equal(presentations[0].answer, presentations[1].answer) ||
			!bytes.Equal(presentations[1].answer, retry.EffectRef) {
			t.Fatalf("the broker recorded %d successes, want two under the same effect key and with the same answer", len(presentations))
		}
		day := computemodel.ComputeBudgetPeriodDay
		agentRow := requireComputeBudgetRaiseResult(ctx, t, world.env, retry.EffectRef, computemodel.ComputeBudgetRaise{
			ApprovalId: agentApproval, EffectKey: computemodel.ComputeBudgetRaiseEffectKeyId(agentKey),
			NetworkId: networkId, SubjectId: agentId, Period: day, AmountNanoUsd: agentAmount, CreateTime: world.clock.Now(),
		})

		grantAmount := 9 * computeLedgerCredit
		grantAction, grantApproval := approval.approve(ctx, &sidecar.ComputeBudgetRaiseArgs{
			GrantId: &grantId, Period: "day", CurrentNanoUsd: 5 * computeLedgerCredit, AmountNanoUsd: grantAmount,
			Summary: capture.CanaryText("private grant budget summary"),
		}, 1)
		grant := run(grantAction)
		if grant.State != sidecar.ApprovalOutcomeDone || grant.Err != nil {
			t.Fatal("the approved raise of the gateway grant did not finish")
		}
		requireComputeBudgetRaiseCount(ctx, t, world.env, networkId, 2)
		grantKey := sidecar.ApprovalEffectKey(grantApproval, grantAction.ActionId(grantApproval))
		requireComputeBudgetRaiseResult(ctx, t, world.env, grant.EffectRef, computemodel.ComputeBudgetRaise{
			ApprovalId: grantApproval, EffectKey: computemodel.ComputeBudgetRaiseEffectKeyId(grantKey),
			// the broker lifts the budget of the grant's agent and hears of no grant (QD-1436)
			NetworkId: networkId, SubjectId: grantAgentId, Period: day, AmountNanoUsd: grantAmount, CreateTime: world.clock.Now(),
		})

		presentations = route.presentations()
		if len(presentations) != 3 || !bytes.Equal(presentations[2].answer, grant.EffectRef) || len(grantAction.Action.GetSealedDetail()) == 0 {
			t.Fatal("the broker did not accept the grant raise with sealed detail")
		}
		const brokerBodySource = "native budget request body"
		for index, action := range []*sidecar.StoredCanonicalAction{agentAction, agentAction, grantAction} {
			body := presentations[index].request
			request := &protocol.ComputeBudgetRaiseRequest{}
			if err := proto.Unmarshal(body, request); err != nil || len(request.GetDecisions()) != 1 || !bytes.Equal(request.GetAction(), action.Bytes) {
				t.Fatal("the broker did not receive the native action and its one decision")
			}
			capture.Add(sidecartest.PrivacyClassHandler, brokerBodySource, body)
		}

		budgetKey := computemodel.ComputeBudgetKey(networkId, agentId)
		requireComputePrivacyBudgetCap(ctx, t, world.env, budgetKey, agentRow)
		capture.Forbid("agent subject in the broker request", agentId.Bytes())
		capture.Forbid("stored agent approval ID", []byte(agentApproval.String()))
		capture.Forbid("stored grant approval ID", []byte(grantApproval.String()))
		capture.Forbid("projected agent budget key", []byte(budgetKey))
		capture.Forbid("logged agent approval ID", []byte("rows="+sidecar.EvsKeyId(agentApproval)))
		capture.Forbid("logged grant approval ID", []byte("rows="+sidecar.EvsKeyId(grantApproval)))
		witnesses := map[string]computePrivacyWitness{
			"agent subject in the broker request": {class: sidecartest.PrivacyClassHandler, source: brokerBodySource},
			"stored agent approval ID":            {class: sidecartest.PrivacyClassPostgres, source: "postgres compute_budget_raise"},
			"stored grant approval ID":            {class: sidecartest.PrivacyClassPostgres, source: "postgres compute_budget_raise"},
			"projected agent budget key":          {class: sidecartest.PrivacyClassRedis, source: "redis " + budgetKey},
			"logged agent approval ID":            {class: sidecartest.PrivacyClassLog, source: "compute process log"},
			"logged grant approval ID":            {class: sidecartest.PrivacyClassLog, source: "compute process log"},
		}
		checkComputePrivacyStores(t, capture, report, "approved and replayed budget raises", witnesses, "compute_budget_raise")
	})
}

type computeBudgetApproval struct {
	world               *computeLedgerWorld
	networkId           sidecar.Id
	requester, approver *sidecart3.T3Device
	records             []*sidecar.SidecarRecord
	gate                *sidecar.ApprovalGate
	ledger              *sidecar.ApprovalLedger
	approvals           *sidecar.ApprovalApprover
}

func newComputeBudgetApproval(ctx context.Context, world *computeLedgerWorld, network *WorldNetwork) *computeBudgetApproval {
	t := world.t
	t.Helper()
	requester, approver := network.Owner(), network.Clients[1]
	records := make([]*sidecar.SidecarRecord, len(network.Clients))
	for index, device := range network.Clients {
		evs, err := device.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if device == requester {
			if _, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
				Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &device.MemberId, Confirmed: true,
			}); err != nil {
				t.Fatalf("create the member's approval vault: %v", err)
			}
		}
		record, err := device.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := record.BindMemberReplica(device.Follower().Client(), evs); err != nil {
			t.Fatalf("bind the device's approval record: %v", err)
		}
		records[index] = record
	}
	gate, err := world.InstallApprovalGate(ctx, requester)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := requester.Sidecar().ApprovalLedger()
	if err != nil {
		t.Fatal(err)
	}
	approvals, err := approver.Sidecar().ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	return &computeBudgetApproval{
		world: world, networkId: sidecar.Id(network.NetworkId), requester: requester, approver: approver,
		records: records, gate: gate, ledger: ledger, approvals: approvals,
	}
}

func (self *computeBudgetApproval) approve(ctx context.Context, args *sidecar.ComputeBudgetRaiseArgs, rowsBefore int) (*sidecar.StoredCanonicalAction, sidecar.Id) {
	self.world.t.Helper()
	approvalId := self.file(ctx, args, rowsBefore)
	if args.GrantId != nil {
		self.requireGrant(ctx, approvalId, *args.GrantId)
	}
	return self.decide(ctx, approvalId, args.Summary), approvalId
}

// Files the raise, which reaches no broker before a person's yes.
func (self *computeBudgetApproval) file(ctx context.Context, args *sidecar.ComputeBudgetRaiseArgs, rowsBefore int) sidecar.Id {
	t := self.world.t
	t.Helper()
	pending, err := self.world.client(self.requester).RaiseBudget(ctx, args)
	if err != nil || pending == nil || pending.Outcome != sidecar.ComputeBudgetRaisePending || pending.ApprovalId == nil {
		t.Fatalf("file a kind-21 budget raise: %v", err)
	}
	approvalId := *pending.ApprovalId
	requireComputeBudgetRaiseCount(ctx, t, self.world.env, self.networkId, rowsBefore)
	return approvalId
}

// The second device's own view of the request, its action and its card.
func (self *computeBudgetApproval) review(ctx context.Context, approvalId sidecar.Id) (*sidecar.StoredApprovalRequest, *sidecar.SidecarRequestItem) {
	t := self.world.t
	t.Helper()
	if err := self.records[0].Flush(ctx); err != nil {
		t.Fatalf("publish the approval request: %v", err)
	}
	state, err := self.ledger.State(approvalId)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := sidecar.ParseStoredApprovalRequest(state.Request)
	if err != nil {
		t.Fatal(err)
	}
	if kind := sidecar.SidecarActionKind(stored.Action.Action.GetKind()); kind != sidecar.SidecarActionComputeBudgetRaise {
		t.Fatalf("the filed approval has kind %d", kind)
	}
	items, err := self.approvals.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool { return item.ApprovalId == approvalId })
	if index < 0 || items[index].Render == nil {
		t.Fatal("the second device did not render the budget raise")
	}
	return stored, items[index]
}

// The second device opens the approval's private detail and shows the grant it is for.
func (self *computeBudgetApproval) requireGrant(ctx context.Context, approvalId, grantId sidecar.Id) {
	t := self.world.t
	t.Helper()
	stored, item := self.review(ctx, approvalId)
	detail, err := self.approver.Sidecar().OpenActionDetail5(stored.Action)
	if err != nil || !bytes.Equal(detail.GetGrantId(), grantId.Bytes()) || !strings.Contains(item.Render.Text(), sidecar.EvsKeyId(grantId)) {
		t.Fatal("the second device did not open and show the private grant ID")
	}
}

// The person's yes on the second device to the raise it shows with summary.
func (self *computeBudgetApproval) decide(ctx context.Context, approvalId sidecar.Id, summary string) *sidecar.StoredCanonicalAction {
	self.world.t.Helper()
	return self.answer(ctx, approvalId, summary, sidecar.SidecarDecisionApprove)
}

// The second device reads the private summary and answers it, and the answer reaches the asker.
func (self *computeBudgetApproval) answer(ctx context.Context, approvalId sidecar.Id, summary, decision string) *sidecar.StoredCanonicalAction {
	t := self.world.t
	t.Helper()
	stored, item := self.review(ctx, approvalId)
	if item.Render.Summary != summary || !slices.Contains(item.Decisions, decision) {
		t.Fatal("the second device did not render the private summary for approval")
	}
	if err := self.approvals.Decide(ctx, approvalId, &sidecar.SidecarRequestDecision{Decision: decision, RequestSha256: item.RequestSha256}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("second device %s budget raise: %v", decision, err)
	}
	self.deliver(ctx)
	return stored.Action
}

// Carries what the person signed on the second device to the requester's gate.
func (self *computeBudgetApproval) deliver(ctx context.Context) {
	t := self.world.t
	t.Helper()
	if err := self.records[1].Flush(ctx); err != nil {
		t.Fatalf("publish the second device's decision: %v", err)
	}
	if err := self.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	self.world.clock.AdvanceTo(time.Now().UTC().Truncate(time.Millisecond))
}

func (self *computeBudgetApproval) run(ctx context.Context, stored *sidecar.StoredCanonicalAction) (*sidecar.SidecarOutcome, error) {
	action, err := sidecar.NewSidecarAction(stored, sidecar.SidecarRiskNormal, sidecar.SidecarRiskNormal, nil, nil)
	if err != nil {
		return nil, err
	}
	action.Effect = sidecar.NewComputeBudgetRaiseEffect(self.requester.Sidecar(), stored.Bytes)
	if err := self.requester.Sidecar().Authorize(ctx, action, nil); err != nil {
		return nil, fmt.Errorf("spend the approved budget raise: %w", err)
	}
	if action.Outcome == nil {
		return nil, errors.New("the approval gate reported no outcome")
	}
	return action.Outcome, nil
}

func computeBudgetTLS(t testing.TB) *tls.Config {
	t.Helper()
	// The native client owns its TLS transport. This child trusts only the
	// synthetic broker certificate and resolves the fixture through loopback.
	// URnetwork's own hosts serve RSA or P-384 chains, never P-256.
	certificate, err := sidecartest.NewMxCertificate(computeBudgetHost, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GODEBUG", strings.TrimPrefix(os.Getenv("GODEBUG")+",x509usefallbackroots=1", ","))
	roots := x509.NewCertPool()
	roots.AddCert(certificate.Leaf)
	x509.SetFallbackRoots(roots)
	serveComputeBudgetDns(t)

	return &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
}

func listenForComputeBudget(t testing.TB) (net.Listener, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		listener.Close()
		t.Fatal(err)
	}
	return listener, port
}

func startComputeBudgetTLS(listener net.Listener, tlsConfig *tls.Config, route http.Handler) *httptest.Server {
	server := httptest.NewUnstartedServer(route)
	server.Listener.Close()
	server.Listener = listener
	server.TLS = tlsConfig
	server.StartTLS()
	return server
}

// Answer only the synthetic broker name. All resolver traffic in the child
// reaches this loopback socket, including lookups for unknown names.
func serveComputeBudgetDns(t testing.TB) {
	t.Helper()
	packet, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	fqdn := dns.Fqdn(computeBudgetHost)
	server := &dns.Server{
		PacketConn:        packet,
		NotifyStartedFunc: func() { close(ready) },
		Handler: dns.HandlerFunc(func(writer dns.ResponseWriter, query *dns.Msg) {
			reply := new(dns.Msg).SetReply(query)
			if len(query.Question) != 1 || !strings.EqualFold(query.Question[0].Name, fqdn) {
				reply.Rcode = dns.RcodeNameError
			} else if query.Question[0].Qtype == dns.TypeA {
				reply.Answer = []dns.RR{&dns.A{
					Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET},
					A:   net.IPv4(127, 0, 0, 1),
				}}
			}
			writer.WriteMsg(reply)
		}),
	}
	done := make(chan error, 1)
	go func() { done <- server.ActivateAndServe() }()
	select {
	case <-ready:
	case err := <-done:
		packet.Close()
		t.Fatalf("start the broker's loopback DNS: %v", err)
	}
	t.Cleanup(func() {
		if err := server.Shutdown(); err != nil {
			t.Error(err)
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network string, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, packet.LocalAddr().String())
		},
	}
	net.DefaultResolver = resolver
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resolved, err := resolver.LookupNetIP(ctx, "ip", computeBudgetHost)
	if err != nil || !slices.Equal(resolved, []netip.Addr{netip.MustParseAddr("127.0.0.1")}) {
		t.Fatalf("resolve the test broker: %v, %v", resolved, err)
	}
	var refused *net.DNSError
	if _, err := resolver.LookupNetIP(ctx, "ip", "unconfigured-budget.example"); !errors.As(err, &refused) || !refused.IsNotFound {
		t.Fatalf("the budget fixture's resolver accepted an unconfigured name: %v", err)
	}
}

type computeBudgetPresentation struct {
	keyHash [32]byte
	request []byte
	answer  []byte
}

type computeBudgetRoute struct {
	authority       string
	upstream        http.Handler
	beforeLostReply func(context.Context)
	stateLock       sync.Mutex
	successes       []computeBudgetPresentation
}

// Retains both real broker successes and drops the first success at the TLS
// edge, so the retry must traverse the native client's idempotency path.
func (self *computeBudgetRoute) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.Host != self.authority || request.Method != http.MethodPost || request.URL.Path != computeBudgetPath {
		http.NotFound(writer, request)
		return
	}
	// Observe the exact body the mounted broker receives. Forward the same
	// bytes, and keep only successful presentations in test memory.
	limit := computeservice.DefaultComputeEngineSettings().RequestBodyMaxByteCount
	input := request.Body
	defer input.Close()
	body, err := io.ReadAll(io.LimitReader(input, limit+1))
	if err != nil || int64(len(body)) > limit {
		http.Error(writer, "the fixture could not read the budget request", http.StatusBadRequest)
		return
	}
	request.Body = io.NopCloser(bytes.NewReader(body))
	recorded := httptest.NewRecorder()
	self.upstream.ServeHTTP(recorded, request)
	if recorded.Code == http.StatusOK {
		first := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.successes = append(self.successes, computeBudgetPresentation{
				keyHash: sha256.Sum256([]byte(request.Header.Get("Idempotency-Key"))),
				request: body,
				answer:  bytes.Clone(recorded.Body.Bytes()),
			})
			return len(self.successes) == 1
		}()
		if first {
			if self.beforeLostReply != nil {
				self.beforeLostReply(request.Context())
			}
			// A lost upstream reply is a 502. The device leaves that retry to
			// its approval gate, while a 503 is retried within the transport.
			http.Error(writer, "fixture lost the broker's reply", http.StatusBadGateway)
			return
		}
	}
	for name, values := range recorded.Header() {
		writer.Header()[name] = values
	}
	writer.WriteHeader(recorded.Code)
	writer.Write(recorded.Body.Bytes())
}

func (self *computeBudgetRoute) presentations() []computeBudgetPresentation {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.successes)
}

func requireComputeBudgetRaiseResult(ctx context.Context, t testing.TB, env operator.Env, reference []byte,
	want computemodel.ComputeBudgetRaise) *computemodel.ComputeBudgetRaise {
	t.Helper()
	var subject []byte
	deviceOnly := !want.AtBroker()
	if !deviceOnly {
		subject = want.SubjectId.Bytes()
	}
	answer, err := sidecar.ParseComputeBudgetRaiseReference(reference)
	if err != nil || !bytes.Equal(answer.GetApprovalId(), want.ApprovalId.Bytes()) || !bytes.Equal(answer.GetSubjectId(), subject) ||
		answer.GetUseIndex() != uint32(want.ApprovalUse) || answer.GetPeriod() != uint32(want.Period) ||
		answer.GetAmount() != uint64(want.AmountNanoUsd) || answer.GetDeviceOnly() != deviceOnly ||
		answer.GetExpireMs() <= want.CreateTime.UnixMilli() {
		t.Fatal("the broker returned an unexpected budget raise receipt")
	}
	db, err := env.Db()
	if err != nil {
		t.Fatal(err)
	}
	var row *computemodel.ComputeBudgetRaise
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		var err error
		row, err = computemodel.ComputeBudgetRaiseByEffectKeyInTx(env, ctx, tx, want.NetworkId, want.EffectKey)
		return err
	}, operator.DbReadOnly)
	if err != nil || row == nil || row.ApprovalId != want.ApprovalId || row.ApprovalUse != want.ApprovalUse ||
		row.EffectKey != want.EffectKey || row.NetworkId != want.NetworkId || row.SubjectId != want.SubjectId ||
		row.Period != want.Period || row.AmountNanoUsd != want.AmountNanoUsd || !row.CreateTime.Equal(want.CreateTime) ||
		row.ExpireTime.UnixMilli() != answer.GetExpireMs() {
		t.Fatal("the stored approval use and budget fields did not match the receipt")
	}
	return row
}

func requireComputePrivacyBudgetCap(ctx context.Context, t testing.TB, env operator.Env, budgetKey string, row *computemodel.ComputeBudgetRaise) {
	t.Helper()
	redis, err := env.Redis()
	if err != nil {
		t.Fatal(err)
	}
	field, err := computemodel.ComputeBudgetRaiseField(row.Period, row.CreateTime)
	if err != nil {
		t.Fatal(err)
	}
	amount, found, err := redis.HashGet(ctx, budgetKey, field)
	if err != nil || !found || string(amount) != strconv.FormatInt(row.AmountNanoUsd, 10) {
		t.Fatal("the agent's budget key did not have its approved cap")
	}
	fields, err := redis.HashGetAll(ctx, computemodel.ComputeBudgetKey(row.NetworkId, sidecar.Id{}))
	if err != nil || len(fields) != 0 {
		t.Fatal("the device-only raise left broker budget fields")
	}
}

func requireComputeBudgetRaiseCount(ctx context.Context, t testing.TB, env operator.Env, networkId sidecar.Id, want int) {
	t.Helper()
	db, err := env.Db()
	if err != nil {
		t.Fatal(err)
	}
	var count int
	err = db.Db(ctx, func(conn operator.DbConn) error {
		rows, err := conn.Query(ctx, `SELECT count(*) FROM compute_budget_raise WHERE network_id = $1`, networkId)
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return rows.Err()
		}
		return rows.Scan(&count)
	}, operator.DbReadOnly)
	if err != nil || count != want {
		t.Fatalf("the broker stored %d budget raises, want %d: %v", count, want, err)
	}
}

package computehost

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/mcp"
)

// The orchestrator's records in memory: a create is creating, a stop stopped.
type testMcpLauncher struct {
	stateLock sync.Mutex
	records   map[computeservice.EnclaveIncarnation]*computeservice.EnclaveRecord
	creates   int
}

func (self *testMcpLauncher) Create(ctx context.Context, request *computeservice.EnclaveLaunchRequest) (*computeservice.EnclaveRecord, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	ref := computeservice.EnclaveIncarnation{NetworkId: request.NetworkId, EnclaveId: request.Spec.EnclaveId, Incarnation: request.Spec.Incarnation}
	if record := self.records[ref]; record != nil {
		copy := *record
		return &copy, nil
	}
	self.creates++
	record := &computeservice.EnclaveRecord{Ref: ref, SponsorSidecarId: request.SidecarId, Provider: computeservice.ComputeProviderIdCathedral,
		Role: request.Role, State: protocol.EnclaveState_ENCLAVE_STATE_CREATING}
	self.records[ref] = record
	copy := *record
	return &copy, nil
}

func (self *testMcpLauncher) Start(ctx context.Context, request *computeservice.EnclaveLaunchRequest) (*computeservice.EnclaveRecord, error) {
	return self.Create(ctx, request)
}

func (self *testMcpLauncher) set(ref computeservice.EnclaveIncarnation, state protocol.EnclaveState) (*computeservice.EnclaveRecord, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	record := self.records[ref]
	if record == nil {
		return nil, computeservice.ErrEnclaveNotFound
	}
	record.State = state
	copy := *record
	return &copy, nil
}

func (self *testMcpLauncher) Stop(ctx context.Context, ref computeservice.EnclaveIncarnation) (*computeservice.EnclaveRecord, error) {
	return self.set(ref, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
}

func (self *testMcpLauncher) Delete(ctx context.Context, ref computeservice.EnclaveIncarnation) (*computeservice.EnclaveRecord, error) {
	return self.set(ref, protocol.EnclaveState_ENCLAVE_STATE_DELETED)
}

func (self *testMcpLauncher) Read(ctx context.Context, ref computeservice.EnclaveIncarnation) (*computeservice.EnclaveRecord, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	record := self.records[ref]
	if record == nil {
		return nil, computeservice.ErrEnclaveNotFound
	}
	copy := *record
	return &copy, nil
}

// compute_mcp_enclave in memory.
type testMcpStore struct {
	stateLock sync.Mutex
	rows      map[sidecar.Id]*computeservice.McpEnclaveRow
	count     int64
}

func (self *testMcpStore) Claim(ctx context.Context, row *computeservice.McpEnclaveRow) (*computeservice.McpEnclaveRow, bool, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if existing := self.rows[row.NetworkId]; existing != nil {
		copy := *existing
		return &copy, false, nil
	}
	copy := *row
	self.rows[row.NetworkId] = &copy
	self.count++
	answer := copy
	return &answer, true, nil
}

func (self *testMcpStore) Read(ctx context.Context, networkId sidecar.Id) (*computeservice.McpEnclaveRow, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if row := self.rows[networkId]; row != nil {
		copy := *row
		return &copy, nil
	}
	return nil, computeservice.ErrMcpEnclaveNotFound
}

func (self *testMcpStore) Update(ctx context.Context, networkId sidecar.Id, change func(row *computeservice.McpEnclaveRow) error) (*computeservice.McpEnclaveRow, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	row := self.rows[networkId]
	if row == nil {
		return nil, computeservice.ErrMcpEnclaveNotFound
	}
	next := *row
	if err := change(&next); err != nil {
		return nil, err
	}
	self.rows[networkId] = &next
	copy := next
	return &copy, nil
}

func (self *testMcpStore) Remove(ctx context.Context, networkId sidecar.Id, enclaveId sidecar.Id) error {
	return nil
}

func (self *testMcpStore) Idle(ctx context.Context, before time.Time, limit int) ([]*computeservice.McpEnclaveRow, error) {
	return nil, nil
}

func (self *testMcpStore) CreatedCount(ctx context.Context) (int64, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.count, nil
}

// Every network a Team with enclave:cathedral acknowledged; agentOnly names the agent-only ones.
type testMcpAccounts struct {
	agentOnly map[sidecar.Id]bool
}

func (self *testMcpAccounts) TeamLive(ctx context.Context, networkId sidecar.Id) (bool, error) {
	return true, nil
}

func (self *testMcpAccounts) AgentOnly(ctx context.Context, networkId sidecar.Id) (bool, error) {
	return self.agentOnly[networkId], nil
}

func (self *testMcpAccounts) Acknowledged(ctx context.Context, networkId sidecar.Id, disclosureId string) (bool, error) {
	return disclosureId == computeservice.McpEnclaveCathedralDisclosureId, nil
}

// The adapter over a broker on fakes, with one agent-only network.
func newTestMcpOrchestrator(t *testing.T, agentOnly server.Id) (*McpEnclaveOrchestrator, *testMcpLauncher, *testMcpStore) {
	t.Helper()
	launcher := &testMcpLauncher{records: map[computeservice.EnclaveIncarnation]*computeservice.EnclaveRecord{}}
	store := &testMcpStore{rows: map[sidecar.Id]*computeservice.McpEnclaveRow{}}
	accounts := &testMcpAccounts{agentOnly: map[sidecar.Id]bool{agentOnly: true}}
	broker, err := computeservice.NewMcpEnclaveBroker(&computeservice.McpEnclaveBrokerArgs{
		Launcher: launcher, Store: store, Plans: accounts, Networks: accounts, Disclosures: accounts,
	})
	if err != nil {
		t.Fatal(err)
	}
	orchestrator, err := NewMcpEnclaveOrchestrator(&McpEnclaveOrchestratorArgs{
		Broker: broker, Root: "ur.example",
		Labels: func(ctx context.Context, networkId server.Id) (string, error) { return "otter", nil },
		Births: func(ctx context.Context, networkId server.Id) (*computeservice.McpEnclaveBirth, error) {
			return &computeservice.McpEnclaveBirth{
				ImageVersion: "synthetic", PayloadRootSha256: make([]byte, sha256.Size), BrokerUrl: "https://compute.example",
				Shape:               &computeservice.ComputeProviderShape{ShapeId: "cpu-2", Label: sidecar.ComputeLabelNone},
				PricePerHourNanoUsd: 24_000_000,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return orchestrator, launcher, store
}

// AGENTS-HANDOFF.md item 11's meeting point: server/mcp's enclave tools on the broker. An agent-only network's
// enclave_create is its birth, starting at its own address, the same birth when retried; a network with a person
// waits for its device; the reference provider is refused; enclave_status and enclave_stop read and stop the
// broker's incarnation.
func TestMcpEnclaveToolsMeetTheBroker(t *testing.T) {
	agentNetworkId := server.NewId()
	orchestrator, launcher, store := newTestMcpOrchestrator(t, agentNetworkId)
	ctx := context.Background()

	if status, err := orchestrator.Status(ctx, agentNetworkId); err != nil || status.State != mcp.McpEnclaveStateNone {
		t.Fatalf("before a create: %+v, %v", status, err)
	}
	create := &mcp.McpEnclaveCreateArgs{NetworkId: agentNetworkId, ClientId: "agent-client-synthetic", AgentOnly: true,
		Provider: mcp.McpEnclaveProviderCathedral}
	status, err := orchestrator.Create(ctx, create)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != mcp.McpEnclaveStateStarting || status.Address != "https://mcp.otter.ur.example/mcp" ||
		status.Resource != "https://mcp.otter.ur.example/mcp" || status.Provider != mcp.McpEnclaveProviderCathedral {
		t.Fatalf("the birth answered %+v", status)
	}
	if again, err := orchestrator.Create(ctx, create); err != nil || again.State != mcp.McpEnclaveStateStarting || launcher.creates != 1 {
		t.Fatalf("a retried create: %+v, %v, %d creates", again, err, launcher.creates)
	}
	if store.count != 1 {
		t.Fatalf("counted %d", store.count)
	}

	personNetworkId := server.NewId()
	person, err := orchestrator.Create(ctx, &mcp.McpEnclaveCreateArgs{NetworkId: personNetworkId, ClientId: "agent-client-synthetic",
		Provider: mcp.McpEnclaveProviderCathedral})
	if err != nil || person.State != mcp.McpEnclaveStateAwaitingApproval || launcher.creates != 1 {
		t.Fatalf("a network with a person: %+v, %v", person, err)
	}
	if _, err := orchestrator.Create(ctx, &mcp.McpEnclaveCreateArgs{NetworkId: agentNetworkId, ClientId: "agent-client-synthetic",
		AgentOnly: true, Provider: mcp.McpEnclaveProviderReference}); !errors.Is(err, computeservice.ErrMcpEnclaveProvider) {
		t.Fatalf("the reference provider: %v", err)
	}
	if providers := orchestrator.Providers(ctx); len(providers) != 1 || providers[0] != mcp.McpEnclaveProviderCathedral {
		t.Fatalf("providers %v", providers)
	}

	stopped, err := orchestrator.Stop(ctx, agentNetworkId)
	if err != nil || stopped.State != mcp.McpEnclaveStateStopped {
		t.Fatalf("stop: %+v, %v", stopped, err)
	}
}

// The unpaid first hold keeps its claim. A retry can dispatch that
// incarnation once, only for its initiating client and agent key.
func TestMcpEnclaveAwaitingCredit(t *testing.T) {
	ctx := t.Context()
	networkId, key, other := server.NewId(), server.NewId(), server.NewId()
	orchestrator, launcher, _ := newTestMcpOrchestrator(t, networkId)
	create := &mcp.McpEnclaveCreateArgs{
		NetworkId: networkId, ClientId: "agent-client-synthetic", AgentOnly: true,
		Provider: mcp.McpEnclaveProviderCathedral, ApiKeyId: &key,
	}
	status, err := orchestrator.Create(ctx, create)
	if err != nil || status.PendingBirth == nil || status.PendingBirth(create.ClientId, &key) {
		t.Fatalf("a dispatched launch was resumable: %v", err)
	}
	for ref := range launcher.records {
		if _, err := launcher.set(ref, protocol.EnclaveState_ENCLAVE_STATE_REQUESTED); err != nil {
			t.Fatal(err)
		}
	}
	status, err = orchestrator.Status(ctx, networkId)
	if err != nil || status.PendingBirth == nil || !status.PendingBirth(create.ClientId, &key) ||
		status.PendingBirth("another-client", &key) || status.PendingBirth(create.ClientId, &other) ||
		status.PendingBirth(create.ClientId, nil) {
		t.Fatalf("wrong caller for the reserved birth: %v", err)
	}
	if _, err := orchestrator.Create(ctx, create); err != nil || launcher.creates != 1 {
		t.Fatalf("did not resume the existing birth: %v", err)
	}
}

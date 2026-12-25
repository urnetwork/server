package model

// api's log sequencer (TEAM-M2-13): sidecartest's shared store suite, which T2's fake api passes too
// (TEAM-M2-12), on T2's fake Blobs here and on the local stack's MinIO in
// config_log_model_localstack_test.go; network_acl_head following each append; a refusal's body; the
// writes spending the write budget as P0; the gate path, a rows-only verifier reading the log from
// the store, under the Postgres tripwire (I-12); an ApprovalDelivery and a RepoPrefixRules judged as every reader judges it
// (ACL-M2-18): refused at launch, where the client-checked prefix rules are dark (QD-1032), and with the
// rules on the id-level table they keep for Later.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// The suite's view of a sequencer: its ids are sidecar's, and a ConfigLogError is the suite's refusal.
type testConfigLogSuiteSequencer struct {
	sequencer *ConfigLogSequencer
}

func testConfigLogSuiteError(err error) error {
	configLogError := &ConfigLogError{}
	if errors.As(err, &configLogError) {
		return &sidecartest.ConfigLogRefusal{Status: configLogError.Status, Tip: configLogError.Tip, Err: configLogError.Err}
	}
	return err
}

func (self testConfigLogSuiteSequencer) AppendStatement(ctx context.Context, networkId sidecar.Id, signed []byte) (*bridge.AuthPin, error) {
	pin, err := self.sequencer.AppendStatement(ctx, server.Id(networkId), signed)
	return pin, testConfigLogSuiteError(err)
}

func (self testConfigLogSuiteSequencer) AppendBase(ctx context.Context, networkId sidecar.Id, signedHeader []byte, rows []byte, genesis []byte, configPushes [][]byte) (*bridge.AuthPin, error) {
	pin, err := self.sequencer.AppendBase(ctx, server.Id(networkId), &ConfigLogBase{SignedHeader: signedHeader, Rows: rows, Genesis: genesis, ConfigPushes: configPushes})
	return pin, testConfigLogSuiteError(err)
}

func (self testConfigLogSuiteSequencer) AppendTick(ctx context.Context, networkId sidecar.Id, tick *bridge.ApiTick) (*bridge.AuthPin, error) {
	pin, err := self.sequencer.AppendTick(ctx, server.Id(networkId), tick)
	return pin, testConfigLogSuiteError(err)
}

// A sequencer of the suite's: on its cluster and clock, its heads advanced by advanceHead.
func testConfigLogSuiteFactory(advanceHead func(ctx context.Context, networkId server.Id, version uint64, chain []byte, hasDocument bool) (bool, error)) sidecartest.ConfigLogSequencerFactory {
	return func(clock sidecar.Clock, cluster sidecar.BlobCluster) sidecartest.ConfigLogSequencer {
		settings := DefaultConfigLogSettings()
		settings.Clock = clock
		return testConfigLogSuiteSequencer{sequencer: NewConfigLogSequencer(cluster, settings, advanceHead)}
	}
}

// T2's fake first cluster.
func testConfigLogFakeCluster(t *testing.T) sidecar.BlobCluster {
	blobs := sidecartest.NewFakeBlobs(sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), sidecartest.NewFaultQueue(), nil, sidecartest.DefaultFakeBlobsSettings())
	cluster, err := blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	return cluster
}

// The shared suite on server's sequencer over T2's fake Blobs: every behavior a schedule relies on, as
// the fake api has it.
func TestConfigLogSequencerPassesTheStoreSuite(t *testing.T) {
	sidecartest.RunConfigLogStoreSuite(t, testConfigLogFakeCluster(t), testConfigLogSuiteFactory(nil))
}

// An owner can sign at one instance's committed pin and submit to an instance that last saw the bootstrap.
func TestConfigLogAppendsAtAnotherSequencersCommittedPin(t *testing.T) {
	cluster := testConfigLogFakeCluster(t)
	world := sidecartest.NewConfigLogSuiteWorld(t.Context(), cluster)
	newSequencer := testConfigLogSuiteFactory(nil)
	first := newSequencer(world.Clock(), cluster)
	second := newSequencer(world.Clock(), cluster)
	if err := world.Start(first); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := world.PostMemberAdmit(second); err != nil {
			t.Fatal(err)
		}
	}
	signed := world.MemberAdmit()
	pin, err := first.AppendStatement(t.Context(), world.NetworkId(), signed)
	if err != nil || pin.GetVersion() != 4 {
		t.Fatalf("append after both entries committed by the other sequencer: %v, %v", pin, err)
	}
	world.SetTip(pin)
	delayed := world.MemberAdmit()
	world.Clock().Advance(2 * time.Hour)
	_, err = second.AppendStatement(t.Context(), world.NetworkId(), delayed)
	refusal := &sidecartest.ConfigLogRefusal{}
	if !errors.As(err, &refusal) || refusal.Status != http.StatusForbidden || !errors.Is(err, sidecar.ErrConfigReplay) || !proto.Equal(refusal.Tip, pin) {
		t.Fatalf("an admission delivered after expiry should be refused at the committed pin: %v", err)
	}
	again, err := second.AppendStatement(t.Context(), world.NetworkId(), signed)
	if err != nil || !proto.Equal(again, pin) {
		t.Fatalf("repeating the signed statement returned %v, %v, want %v", again, err, pin)
	}
}

// Each append advances network_acl_head to its pin, and a head that cannot advance leaves the append
// answered: the entry is committed in the store, which readers and the restore step read.
func TestConfigLogAppendsAdvanceTheAclHead(t *testing.T) {
	cluster := testConfigLogFakeCluster(t)
	world := sidecartest.NewConfigLogSuiteWorld(t.Context(), cluster)
	settings := DefaultConfigLogSettings()
	settings.Clock = world.Clock()
	advanced := []uint64{}
	failing := false
	sequencer := NewConfigLogSequencer(cluster, settings, func(ctx context.Context, networkId server.Id, version uint64, chain []byte, hasDocument bool) (bool, error) {
		if failing {
			return false, errors.New("the database is away")
		}
		advanced = append(advanced, version)
		return true, nil
	})
	suite := testConfigLogSuiteSequencer{sequencer: sequencer}
	if err := world.Start(suite); err != nil {
		t.Fatal(err)
	}
	if _, err := world.PostMemberAdmit(suite); err != nil {
		t.Fatal(err)
	}
	failing = true
	if _, err := world.PostMemberAdmit(suite); err != nil {
		t.Fatalf("an append whose head did not advance: %v", err)
	}
	if len(advanced) != 2 || advanced[0] != 1 || advanced[1] != 2 {
		t.Errorf("the head advanced to %v", advanced)
	}
}

// With the process's write budget installed, every proj/ and projrows/ PUT carries P0, so a first cluster
// that refuses unbudgeted writes takes the appends, and each object they create is spent once as P0 of kind
// log, priced (config_log_budget_test.go holds the spend to the objects); without it, that cluster refuses
// them before anything is sent.
func TestConfigLogWritesSpendTheBudgetAsP0(t *testing.T) {
	blobs := sidecartest.NewFakeBlobs(sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), sidecartest.NewFaultQueue(), nil, sidecartest.DefaultFakeBlobsSettings())
	cluster, err := evsservice.NewBudgetedBlobs(blobs).FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	world := sidecartest.NewConfigLogSuiteWorld(t.Context(), cluster)
	settings := DefaultConfigLogSettings()
	settings.Clock = world.Clock()

	unbudgeted := testConfigLogSuiteSequencer{sequencer: NewConfigLogSequencer(cluster, settings, nil)}
	refusal := &sidecartest.ConfigLogRefusal{}
	if err := world.Start(unbudgeted); !errors.As(err, &refusal) || refusal.Status != http.StatusServiceUnavailable || !errors.Is(err, evsservice.ErrWriteUnbudgeted) {
		t.Fatalf("an unbudgeted base 1: %v", err)
	}

	budget := sidecartest.NewFakeWriteBudget(nil)
	sequencer := NewConfigLogSequencer(cluster, settings, nil)
	sequencer.SetWriteBudget(budget, testApiBudgetPrices())
	suite := testConfigLogSuiteSequencer{sequencer: sequencer}
	if err := world.Start(suite); err != nil {
		t.Fatal(err)
	}
	if _, err := world.PostMemberAdmit(suite); err != nil {
		t.Fatal(err)
	}
	read, err := sequencer.Read(t.Context(), server.Id(world.NetworkId()), 0)
	if err != nil {
		t.Fatal(err)
	}
	// each object at the create row
	priced := testApiBudgetPrice(evsservice.WriteOperationCreate, int64(len(read.SignedGenesis)))
	for _, object := range append(read.Entries, read.Rows...) {
		priced += testApiBudgetPrice(evsservice.WriteOperationCreate, int64(len(object)))
	}
	if got := budget.P0ByteCount(cluster.ClusterId(), sidecar.WriteP0KindLog); got != priced {
		t.Errorf("issued %d priced bytes for objects whose creates price at %d", got, priced)
	}
	if violations := budget.Violations(); len(violations) != 0 {
		t.Errorf("the budget's violations: %v", violations)
	}
}

// A refusal answers the router's 4xx body with its code and the tip, and a 503 none.
func TestConfigLogErrorsAnswerTheirStatusAndTip(t *testing.T) {
	tip := &bridge.AuthPin{Version: 7, Chain: make([]byte, 32)}
	refused := &ConfigLogError{Status: http.StatusForbidden, Code: "config_refused", Tip: tip, Err: errors.New("a cause the client never sees")}
	if refused.Error() != "403 The statement fails at the tip." {
		t.Errorf("the message %q", refused.Error())
	}
	body, err := json.Marshal(refused.HttpErrorResultBody())
	if err != nil {
		t.Fatal(err)
	}
	decoded := &ConfigLogRefusal{}
	if err := json.Unmarshal(body, decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Code != "config_refused" || decoded.Tip == nil || decoded.Tip.N != 7 {
		t.Errorf("the body %s", body)
	}
	moved := &ConfigLogError{Status: http.StatusConflict, Code: "config_tip_moved", Tip: tip}
	if moved.Error() != "409 The tip moved." {
		t.Errorf("the 409's message %q", moved.Error())
	}
	unavailable := &ConfigLogError{Status: http.StatusServiceUnavailable, Err: errors.New("store")}
	if unavailable.Error() != "503 The log is unavailable." {
		t.Errorf("the 503's message %q", unavailable.Error())
	}
	if _, err := CurrentConfigLogSequencer(); err == nil {
		t.Error("a process with no first cluster has a sequencer")
	}
}

// I-12: a gate's path, a rows-only verifier applying the log as the store holds it, takes no Postgres
// connection: the tripwire counts none across reads and applies.
func TestTheGatePathTakesNoPostgres(t *testing.T) {
	cluster := testConfigLogFakeCluster(t)
	world := sidecartest.NewConfigLogSuiteWorld(t.Context(), cluster)
	settings := DefaultConfigLogSettings()
	settings.Clock = world.Clock()
	sequencer := NewConfigLogSequencer(cluster, settings, nil)
	suite := testConfigLogSuiteSequencer{sequencer: sequencer}
	if err := world.Start(suite); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := world.PostMemberAdmit(suite); err != nil {
			t.Fatal(err)
		}
	}
	networkId := server.Id(world.NetworkId())

	attempts, stop := server.DenyPostgresForTest(t)
	read, err := sequencer.Read(t.Context(), networkId, 0)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := sidecar.NewConfigLogRowsOnly(nil, read.SignedGenesis)
	if err != nil {
		t.Fatal(err)
	}
	rows := sidecar.ConfigRowsOnlySource(func(networkId sidecar.Id, rowsSha256 []byte) ([]byte, error) {
		return configLogGetRows(t.Context(), cluster, networkId, rowsSha256)
	})
	verdicts, err := gate.ApplyRun(read.Entries, rows)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if attempts() != 0 {
		t.Errorf("the gate path took %d Postgres connections", attempts())
	}
	if len(verdicts) != 4 || gate.Pin().GetVersion() != 4 {
		t.Errorf("the gate applied %d entries to %d", len(verdicts), gate.Pin().GetVersion())
	}
}

// A base's rows from projrows/.
func configLogGetRows(ctx context.Context, cluster sidecar.BlobCluster, networkId sidecar.Id, rowsSha256 []byte) ([]byte, error) {
	rows, found, err := configLogGet(ctx, cluster, sidecar.ConfigRowsKey(networkId, rowsSha256))
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("no such rows")
	}
	return rows, nil
}

// §8.8: api alone refuses a directory RepoCreate outside the team tier, 403 with the tip, since readers know no tier;
// on the team tier it lands, and a general repo's lands whatever the tier.
func TestConfigLogRefusesTheDirectoryOutsideTheTeamTier(t *testing.T) {
	ctx := context.Background()
	cluster := testConfigLogFakeCluster(t)
	team := false
	world := sidecartest.NewConfigLogSuiteWorld(ctx, cluster)
	settings := DefaultConfigLogSettings()
	settings.Clock = world.Clock()
	settings.TeamTier = func(ctx context.Context, networkId server.Id) bool {
		return team
	}
	sequencer := NewConfigLogSequencer(cluster, settings, nil)
	networkId := server.Id(world.NetworkId())
	signedHeader, rows, genesis, configPushes := world.BaseOne()
	pin, err := sequencer.AppendBase(ctx, networkId, &ConfigLogBase{SignedHeader: signedHeader, Rows: rows, Genesis: genesis, ConfigPushes: configPushes})
	if err != nil {
		t.Fatal(err)
	}
	world.SetTip(pin)

	general, err := sequencer.AppendStatement(ctx, networkId, world.RepoCreate(protocol.RepoKind_REPO_KIND_GENERAL))
	if err != nil {
		t.Fatalf("a general repo outside the team tier: %v", err)
	}
	world.SetTip(general)
	_, err = sequencer.AppendStatement(ctx, networkId, world.RepoCreate(protocol.RepoKind_REPO_KIND_DIRECTORY))
	configLogError := &ConfigLogError{}
	if !errors.As(err, &configLogError) || configLogError.Status != http.StatusForbidden || configLogError.Tip.GetVersion() != general.GetVersion() ||
		!errors.Is(err, sidecar.ErrConfigRule) {
		t.Fatalf("the directory outside the team tier: %v", err)
	}
	team = true
	if directory, err := sequencer.AppendStatement(ctx, networkId, world.RepoCreate(protocol.RepoKind_REPO_KIND_DIRECTORY)); err != nil || directory.GetVersion() != general.GetVersion()+1 {
		t.Fatalf("the directory on the team tier: %v", err)
	}
}

// QD-1032 at api: api's process settings name no prefix settings, so its verifiers run sidecar's defaults, the
// client-checked prefix rules dark at launch; with them api's verifier refuses every RepoPrefixRules as every reader
// does, 403 with the tip and ErrConfigRuleMissing naming the deferral, whatever its body, and nothing is sequenced; the
// next statement lands at the tip's next position, and a gate reading the log as the store holds it holds no set.
func TestConfigLogRefusesRepoPrefixRulesAtLaunch(t *testing.T) {
	ctx := context.Background()
	cluster := testConfigLogFakeCluster(t)
	api := NewApiConfigLogSettings()
	if api.AclPrefix != nil {
		t.Fatalf("api's settings name prefix settings %+v", api.AclPrefix)
	}
	if verifier := NewConfigLogSequencer(cluster, api, nil).verifierSettings(); verifier.AclPrefix == nil || verifier.AclPrefix.Enabled {
		t.Fatalf("api's verifier runs the prefix rules: %+v", verifier.AclPrefix)
	}
	world := sidecartest.NewConfigLogSuiteWorld(ctx, cluster)
	settings := DefaultConfigLogSettings()
	settings.Clock = world.Clock()
	sequencer := NewConfigLogSequencer(cluster, settings, nil)
	networkId := server.Id(world.NetworkId())
	signedHeader, rows, genesis, configPushes := world.BaseOne()
	tip, err := sequencer.AppendBase(ctx, networkId, &ConfigLogBase{SignedHeader: signedHeader, Rows: rows, Genesis: genesis, ConfigPushes: configPushes})
	if err != nil {
		t.Fatal(err)
	}
	world.SetTip(tip)
	general := sidecar.Id(server.NewId())
	tip, err = sequencer.AppendStatement(ctx, networkId, world.SignAsOwner(bridge.SignedType_SIGNED_REPO_CREATE, &protocol.RepoCreate{
		Header: world.Header(), RepoId: general.Bytes(), Kind: protocol.RepoKind_REPO_KIND_GENERAL,
	}))
	if err != nil {
		t.Fatal(err)
	}
	world.SetTip(tip)
	for _, byteCount := range []int{48 + 256, 47} {
		signed := world.SignAsOwner(bridge.SignedType_SIGNED_REPO_PREFIX_RULES, &protocol.RepoPrefixRules{
			Header: world.Header(), RepoId: general.Bytes(), SealedRules: make([]byte, byteCount),
		})
		_, err := sequencer.AppendStatement(ctx, networkId, signed)
		configLogError := &ConfigLogError{}
		if !errors.As(err, &configLogError) || configLogError.Status != http.StatusForbidden || configLogError.Tip.GetVersion() != tip.GetVersion() ||
			!errors.Is(err, sidecar.ErrConfigRuleMissing) || configLogError.Err == nil || !strings.Contains(configLogError.Err.Error(), "QD-1032") {
			t.Fatalf("a set of %d B at launch: %v", byteCount, err)
		}
	}
	next, err := sequencer.AppendStatement(ctx, networkId, world.SignAsOwner(bridge.SignedType_SIGNED_REPO_CREATE, &protocol.RepoCreate{
		Header: world.Header(), RepoId: sidecar.Id(server.NewId()).Bytes(), Kind: protocol.RepoKind_REPO_KIND_GENERAL,
	}))
	if err != nil || next.GetVersion() != tip.GetVersion()+1 {
		t.Fatalf("the next statement at %v, the tip %d: %v", next, tip.GetVersion(), err)
	}

	read, err := sequencer.Read(ctx, networkId, 0)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := sidecar.NewConfigLogRowsOnly(nil, read.SignedGenesis)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gate.ApplyRun(read.Entries, sidecar.ConfigRowsOnlySource(func(networkId sidecar.Id, rowsSha256 []byte) ([]byte, error) {
		return configLogGetRows(ctx, cluster, networkId, rowsSha256)
	})); err != nil {
		t.Fatal(err)
	}
	acl, err := gate.State().Acl()
	if err != nil {
		t.Fatal(err)
	}
	if sets := acl.Repo(general).GetPrefixRules(); len(sets) != 0 {
		t.Errorf("the gate holds %d sets", len(sets))
	}
}

// api sequences an ApprovalDelivery it cannot open (owner decision 447): the owner's device to a member's device, and it
// moves no row. It refuses the member's own device, which nobody consented to and so answers no request, a requester the
// network does not admit, and a sealed answer that is no whole number of blocks.
func TestConfigLogSequencesApprovalDeliveryAsReadersJudgeIt(t *testing.T) {
	ctx := context.Background()
	cluster := testConfigLogFakeCluster(t)
	world := sidecartest.NewConfigLogSuiteWorld(ctx, cluster)
	settings := DefaultConfigLogSettings()
	settings.Clock = world.Clock()
	sequencer := NewConfigLogSequencer(cluster, settings, nil)
	networkId := server.Id(world.NetworkId())
	signedHeader, rows, genesis, configPushes := world.BaseOne()
	tip, err := sequencer.AppendBase(ctx, networkId, &ConfigLogBase{SignedHeader: signedHeader, Rows: rows, Genesis: genesis, ConfigPushes: configPushes})
	if err != nil {
		t.Fatal(err)
	}
	world.SetTip(tip)
	post := func(name string, signed []byte) {
		t.Helper()
		pin, err := sequencer.AppendStatement(ctx, networkId, signed)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		world.SetTip(pin)
	}
	memberId, deviceId := sidecar.Id(server.NewId()), sidecar.Id(server.NewId())
	privateKey := bridge.TestSigningKey(deviceId.String())
	post("a MemberAdmit", world.SignAsOwner(bridge.SignedType_SIGNED_MEMBER_ADMIT, &protocol.MemberAdmit{
		Header: world.Header(), MemberId: memberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER,
	}))
	post("the device's SidecarAdmit", world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		Header: world.Header(), NetworkId: world.NetworkId().Bytes(), SidecarId: deviceId.Bytes(), IdentityPublicKey: privateKey.PublicKey(),
		IdentityAlg: "mldsa65-ed25519", MemberId: memberId.Bytes(),
	}))
	signedType := bridge.SignedType_SIGNED_APPROVAL_DELIVERY
	sealedByteCount := sidecar.DefaultAclApprovalDeliverySettings().SealedByteCount(4)
	delivery := func(requesterId sidecar.Id, byteCount int) *protocol.ApprovalDelivery {
		return &protocol.ApprovalDelivery{Header: world.Header(), RequesterSidecarId: requesterId.Bytes(), Sealed: make([]byte, byteCount)}
	}
	before, err := sequencer.CaughtUpState(ctx, networkId)
	if err != nil {
		t.Fatal(err)
	}
	post("the owner's answer to the device", world.SignAsOwner(signedType, delivery(deviceId, sealedByteCount)))
	after, err := sequencer.CaughtUpState(ctx, networkId)
	if err != nil || after.Pin().GetVersion() != before.Pin().GetVersion()+1 {
		t.Fatalf("the state after it: %v", err)
	}
	aclBefore, err := before.Acl()
	if err != nil {
		t.Fatal(err)
	}
	if aclAfter, err := after.Acl(); err != nil || !proto.Equal(aclAfter.Rows(), aclBefore.Rows()) {
		t.Errorf("the answer moved a row: %v", err)
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(delivery(sidecar.Id(server.NewId()), sealedByteCount))
	if err != nil {
		t.Fatal(err)
	}
	asDevice, err := proto.MarshalOptions{Deterministic: true}.Marshal(&bridge.Signed{
		Body: body, SignerId: deviceId.Bytes(), Type: uint32(signedType), Signature: privateKey.Sign(bridge.SignedPurposeAcl, signedType, body),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		signed []byte
		class  error
	}{
		{name: "a device that answers no request", signed: asDevice, class: sidecar.ErrConfigAuthority},
		{name: "a requester the network does not admit", signed: world.SignAsOwner(signedType, delivery(sidecar.Id(server.NewId()), sealedByteCount)), class: sidecar.ErrConfigRule},
		{name: "part of a block", signed: world.SignAsOwner(signedType, delivery(deviceId, sealedByteCount-1)), class: sidecar.ErrConfigRule},
	} {
		_, err := sequencer.AppendStatement(ctx, networkId, c.signed)
		configLogError := &ConfigLogError{}
		if !errors.As(err, &configLogError) || configLogError.Status != http.StatusForbidden || !errors.Is(err, c.class) {
			t.Errorf("%s: %v, want a 403 of %v", c.name, err, c.class)
		}
	}
}

// ACL-M2-18 (DESIGN-DETAILS 16.2.2, QD-212), with the prefix rules on, as Later brings them back (QD-1032): api
// sequences a RepoPrefixRules through the shared rule table as every reader takes it, and refuses each row of the
// id-level table as the readers do, 403 with the tip and the readers' refusal class: a signer that is neither a repo
// admin nor a config writer, a record repo, a deleted repo, a body of 47, 48 and 303 B and one past the cap, and the
// 257th set in a repo, naming the limit. Each refused row's positive twin lands: the same device once the repo names it
// admin, a general repo, 304 B, the 256th set. A gate reading the log as the store holds it, the rules on as api's,
// folds the 256 rows.
func TestConfigLogSequencesRepoPrefixRulesAsReadersJudgeThem(t *testing.T) {
	ctx := context.Background()
	cluster := testConfigLogFakeCluster(t)
	world := sidecartest.NewConfigLogSuiteWorld(ctx, cluster)
	settings := DefaultConfigLogSettings()
	settings.Clock = world.Clock()
	settings.AclPrefix = sidecar.DefaultAclPrefixSettings()
	settings.AclPrefix.Enabled = true
	sequencer := NewConfigLogSequencer(cluster, settings, nil)
	networkId := server.Id(world.NetworkId())
	signedHeader, rows, genesis, configPushes := world.BaseOne()
	tip, err := sequencer.AppendBase(ctx, networkId, &ConfigLogBase{SignedHeader: signedHeader, Rows: rows, Genesis: genesis, ConfigPushes: configPushes})
	if err != nil {
		t.Fatal(err)
	}
	world.SetTip(tip)
	post := func(name string, signed []byte) {
		t.Helper()
		pin, err := sequencer.AppendStatement(ctx, networkId, signed)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		tip = pin
		world.SetTip(pin)
	}
	refuse := func(name string, signed []byte, class error) *ConfigLogError {
		t.Helper()
		_, err := sequencer.AppendStatement(ctx, networkId, signed)
		configLogError := &ConfigLogError{}
		if !errors.As(err, &configLogError) || configLogError.Status != http.StatusForbidden || configLogError.Tip.GetVersion() != tip.GetVersion() ||
			!errors.Is(err, class) {
			t.Errorf("%s: %v, want a 403 of %v at %d", name, err, class, tip.GetVersion())
		}
		return configLogError
	}
	repo := func(kind protocol.RepoKind) sidecar.Id {
		t.Helper()
		repoId := sidecar.Id(server.NewId())
		post("a RepoCreate", world.SignAsOwner(bridge.SignedType_SIGNED_REPO_CREATE, &protocol.RepoCreate{Header: world.Header(), RepoId: repoId.Bytes(), Kind: kind}))
		return repoId
	}
	general, record, deleted := repo(protocol.RepoKind_REPO_KIND_GENERAL), repo(protocol.RepoKind_REPO_KIND_RECORD), repo(protocol.RepoKind_REPO_KIND_GENERAL)
	post("a RepoDelete", world.SignAsOwner(bridge.SignedType_SIGNED_REPO_DELETE, &protocol.RepoDelete{
		Header: world.Header(), RepoId: deleted.Bytes(), DeletionId: sidecar.Id(server.NewId()).Bytes(),
	}))
	prefixRules := func(repoId sidecar.Id, byteCount int) *protocol.RepoPrefixRules {
		return &protocol.RepoPrefixRules{Header: world.Header(), RepoId: repoId.Bytes(), SealedRules: make([]byte, byteCount)}
	}
	asOwner := func(repoId sidecar.Id, byteCount int) []byte {
		return world.SignAsOwner(bridge.SignedType_SIGNED_REPO_PREFIX_RULES, prefixRules(repoId, byteCount))
	}

	// a member's device the owner admits, whose key the test holds: neither a repo admin nor a config writer
	memberId, deviceId := sidecar.Id(server.NewId()), sidecar.Id(server.NewId())
	privateKey := bridge.TestSigningKey(deviceId.String())
	publicKey := privateKey.PublicKey()
	post("a MemberAdmit", world.SignAsOwner(bridge.SignedType_SIGNED_MEMBER_ADMIT, &protocol.MemberAdmit{
		Header: world.Header(), MemberId: memberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER,
	}))
	post("the device's SidecarAdmit", world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		Header: world.Header(), NetworkId: world.NetworkId().Bytes(), SidecarId: deviceId.Bytes(), IdentityPublicKey: publicKey,
		IdentityAlg: "mldsa65-ed25519", MemberId: memberId.Bytes(),
	}))
	// the admission's row holds the key's hash, which the device's key matches and another key does not (D-TEAM-44)
	if admits, err := sequencer.AdmitsIdentityKey(ctx, networkId, deviceId, publicKey); err != nil || !admits {
		t.Errorf("the admitted identity key: %t %v", admits, err)
	}
	if admits, err := sequencer.AdmitsIdentityKey(ctx, networkId, deviceId, bridge.TestSigningKey("another device").PublicKey()); err != nil || admits {
		t.Errorf("another identity key: %t %v", admits, err)
	}
	if state, err := sequencer.CaughtUpState(ctx, networkId); err != nil || state == nil {
		t.Errorf("the tip state: %v", err)
	} else {
		publicKeyHash := bridge.SigningKeyHash(publicKey)
		if row := state.SidecarRow(deviceId); row == nil || !bytes.Equal(row.GetIdentityKeySha256(), publicKeyHash[:]) {
			t.Errorf("the device's row: %v", row)
		}
		if found := sidecarSigningKeyMatch(publicKeyHash, sidecarSigningKeyStateKeys(state)); !bytes.Equal(found, publicKey) {
			t.Errorf("the state's keys hold no key of the row's hash")
		}
	}
	asDevice := func(repoId sidecar.Id, byteCount int) []byte {
		t.Helper()
		body, err := proto.MarshalOptions{Deterministic: true}.Marshal(prefixRules(repoId, byteCount))
		if err != nil {
			t.Fatal(err)
		}
		signedType := bridge.SignedType_SIGNED_REPO_PREFIX_RULES
		signed, err := proto.MarshalOptions{Deterministic: true}.Marshal(&bridge.Signed{
			Body: body, SignerId: deviceId.Bytes(), Type: uint32(signedType),
			Signature: privateKey.Sign(bridge.SignedPurposeAcl, signedType, body),
		})
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}

	refuse("a signer that is neither", asDevice(general, 304), sidecar.ErrConfigAuthority)
	refuse("a record repo", asOwner(record, 304), sidecar.ErrConfigRule)
	refuse("a deleted repo", asOwner(deleted, 304), sidecar.ErrConfigRule)
	refuse("a repo the log does not hold", asOwner(sidecar.Id(server.NewId()), 304), sidecar.ErrConfigRule)
	for _, byteCount := range []int{47, 48, 303, 48 + 256*256} {
		refuse("a body past the form or the cap", asOwner(general, byteCount), sidecar.ErrConfigRule)
	}
	post("a config writer's set of 304 B", asOwner(general, 304))
	post("the device made the repo's admin", world.SignAsOwner(bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
		Header: world.Header(), RepoId: general.Bytes(), SidecarId: deviceId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
	}))
	post("the repo admin's set", asDevice(general, 48+2*256))
	setMaxCount := sidecar.DefaultAclPrefixSettings().SetMaxCount
	for range setMaxCount - 2 {
		post("a set up to the cap", asOwner(general, 304))
	}
	if refused := refuse("the 257th set", asOwner(general, 304), sidecar.ErrConfigRule); refused.Err == nil || !strings.Contains(refused.Err.Error(), "SetMaxCount") {
		t.Errorf("the 257th set's refusal names no limit: %v", refused.Err)
	}

	// a gate reading the log as the store holds it, the rules on as api's, holds the rows api's verifier folded
	read, err := sequencer.Read(ctx, networkId, 0)
	if err != nil {
		t.Fatal(err)
	}
	gateSettings := sidecar.DefaultConfigLogSettings()
	gateSettings.AclPrefix = settings.AclPrefix
	gate, err := sidecar.NewConfigLogRowsOnly(gateSettings, read.SignedGenesis)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gate.ApplyRun(read.Entries, sidecar.ConfigRowsOnlySource(func(networkId sidecar.Id, rowsSha256 []byte) ([]byte, error) {
		return configLogGetRows(ctx, cluster, networkId, rowsSha256)
	})); err != nil {
		t.Fatal(err)
	}
	acl, err := gate.State().Acl()
	if err != nil {
		t.Fatal(err)
	}
	sets := acl.Repo(general).GetPrefixRules()
	if len(sets) != setMaxCount || sets[1].GetAt() <= sets[0].GetAt() || string(sets[1].GetSigner()) != string(deviceId.Bytes()) {
		t.Errorf("the gate holds %d sets", len(sets))
	}
}

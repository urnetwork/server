//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-6 uses the hosted START-3 runner and the ordinary gateway. The
// provider, policy publication and direct settlement use private fixtures.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A tagged ephemeral runner spends only after the enrolled Admin has read
// and acknowledged the verified network disclosure. It follows the grace
// boundary and a later role change from its own verified config state.
func TestE2eUserModel6(t *testing.T) {
	stock := readUserModel6Stock(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	closing := newUserModelClose(t, "MODEL-6", userModelReconcile, "the case reads each acknowledgment in the network's signed config, by its member and device, on the runner (assertUserModelRunnerCard)")
	requireUserSdkFixture(t)
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		t.Skip("requires the hosted runner's ur binary in UR_START3_CLI")
	}
	if !filepath.IsAbs(executable) {
		t.Fatal("UR_START3_CLI must be an absolute path")
	}
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		team, ana, admin := newUserModelRunnerTeam(t, ctx, world)
		owner := team.Owner.Devices()[0]
		world.ledger.allowNetwork(sidecar.Id(team.NetworkId))
		world.paidLot(ctx, sidecar.Id(team.NetworkId), directFixtureFunding)
		policyClock := &directFixtureClock{}
		adminPolicy, adminDevice := installUserModelRunnerPolicy(t, ctx, world, admin.Sidecar(), world.apiClient(), nil, policyClock)
		runner, link, config, runnerSettings, stopRunner := enrollUserModelRunner(t, ctx, world, team, executable)
		defer stopRunner()
		identity := runner.core.Identity()
		keeps := &directFixtureEvents{}
		runnerPolicy, device := installUserModelRunnerPolicy(t, ctx, world, runner.core, &http.Client{Transport: link}, keeps, policyClock)
		publishUserModelRunnerDisclosure(t, ctx, world, 2, 0, time.Now(), adminPolicy, runnerPolicy)
		catalog := &protocol.InferCatalogAnswer{}
		if err := device.Broker.Get(ctx, "/v1/catalog", catalog, 0); err != nil || len(catalog.Models) == 0 {
			t.Fatalf("the tagged runner's enrolled broker catalog: version %d, %v", catalog.Version, err)
		}
		adminCli := newUserGatewayCli(t, ctx, executable, admin.Sidecar(), adminDevice.Router)
		adminApp := net6SdkApp(t, ctx, admin.Sidecar(), sidecar.DaemonComputeDisclosureMethods(nil))
		adminApp.SetDisclosureLocale("en")
		hearCaseApp(t, adminApp)
		gateway, client, request := newUserModelRunnerGateway(t, ctx, world, runner, runnerSettings, device.Router)
		defer gateway.Close()
		defer client.CloseIdleConnections()

		const runnerDevice, runnerView = "the runner", "what its harness is answered"
		refuse := func(key string, version uint32, sent int) {
			t.Helper()
			request.key = key
			reply := request.send(ctx, client, nil)
			if reply.err != nil || reply.status != http.StatusForbidden || !bytes.Contains(reply.body, []byte("disclosure_required")) ||
				!bytes.Contains(reply.body, []byte(fmt.Sprintf("version %d", version))) ||
				!bytes.Contains(reply.body, []byte("ur disclosures ack "+directFixtureDisclosure+" --network")) {
				t.Fatalf("the runner's missing network acknowledgment: HTTP %d %s, %v", reply.status, reply.body, reply.err)
			}
			closing.Screens().Showed(runnerDevice, runnerView, string(reply.body))
			requireUserDirectCalls(t, world, sent)
		}
		refuse("before-network-ack", 2, 0)
		requireUserModelRunnerCannotAck(t, ctx, runner)
		if _, err := runner.core.AckNetworkDisclosure(ctx, &sidecar.ComputeNetworkDisclosureAckArgs{
			Id: directFixtureDisclosure, Version: 2, Locale: "en", Origin: sidecar.SidecarActConfirmed,
		}); !errors.Is(err, sidecar.ErrNetworkDisclosureRefused) {
			t.Fatalf("the tagged runner's own network acknowledgment: %v", err)
		}
		if _, err := admin.Sidecar().AckNetworkDisclosure(ctx, &sidecar.ComputeNetworkDisclosureAckArgs{
			Id: directFixtureDisclosure, Version: 2, Locale: "en", Origin: sidecar.SidecarActMcp,
		}); !errors.Is(err, sidecar.ErrNetworkDisclosureRefused) {
			t.Fatalf("the Admin's unconfirmed MCP-origin acknowledgment: %v", err)
		}
		if _, err := admin.Sidecar().AckNetworkDisclosure(ctx, &sidecar.ComputeNetworkDisclosureAckArgs{
			Id: directFixtureDisclosure, Version: 2, Locale: "en", Origin: sidecar.SidecarActConfirmed, HarnessAncestor: true,
		}); !errors.Is(err, sidecar.ErrNetworkDisclosureRefused) {
			t.Fatalf("the acknowledgment from the Admin's harness: %v", err)
		}

		before := config.Pin().GetVersion()
		link.offline.Store(true)
		defer link.offline.Store(false)
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		if err := config.CatchUp(probe); err == nil || link.refused.Load() == 0 {
			cancel()
			t.Fatal("the runner's config link did not go offline")
		}
		cancel()
		pin := acceptUserModelRunnerDisclosure(t, ctx, adminApp, admin, 2)
		requireUserDirectCalls(t, world, 0)
		if pin.GetVersion() <= before || config.Pin().GetVersion() >= pin.GetVersion() {
			t.Fatal("the offline runner applied the network acknowledgment before reconnecting")
		}
		initial := stock.begin(t, ctx, world, owner, link, config, userModel6InitialConsent, 0)
		defer initial.restore()
		link.offline.Store(false)
		initial.drain(t, ctx)
		initial.observe(t, ctx, pin)
		if initial != nil {
			refuse("seeded-cut-before-initial-consent", 2, 0)
		}
		initial.restore()
		awaitUserModelRunnerPolicy(t, ctx, runner.core, pin.GetVersion())
		assertUserModelRunnerCard(t, ctx, runner.core, ana.MemberId, admin.Sidecar().Identity().SidecarId, 2, 2, true, false)
		initial.recovered(t, ctx, runner.core, admin.Sidecar(), pin, ana.MemberId, bridge.MemberRole_MEMBER_ROLE_ADMIN)

		account := world.client(owner)
		exercise := func(key string, count int) {
			t.Helper()
			world.provider.Script(directFixtureTurn())
			request.key = key
			reply := request.send(ctx, client, nil)
			if reply.err != nil || reply.status != http.StatusOK || !bytes.Contains(reply.body, []byte("response.completed")) ||
				!bytes.Contains(reply.body, []byte(directFixtureAnswer)) {
				t.Fatalf("the authorized tagged runner's gateway answer: HTTP %d %s, %v", reply.status, reply.body, reply.err)
			}
			closing.Screens().Showed(runnerDevice, runnerView, string(reply.body))
			calls, _ := keeps.snapshot()
			if len(calls) != count {
				t.Fatalf("the runner retained %d calls, want %d", len(calls), count)
			}
			call := calls[count-1]
			held, err := account.Balance(ctx)
			if err != nil || held.HeldNanoUsd != directFixtureHold {
				t.Fatalf("the team's actual hold: %+v, %v", held, err)
			}
			if settled := world.settleReceipt(ctx, call); settled.State != computeledger.ComputeSettleSettled {
				t.Fatalf("the signed runner receipt did not settle: %+v", settled)
			}
			if repeat := world.settleReceipt(ctx, call); repeat.State != computeledger.ComputeSettleRepeat {
				t.Fatalf("the same receipt did not replay its previous settlement: %+v", repeat)
			}
			world.book(ctx, identity.NetworkId, 1)
			charges, err := account.Charges(ctx, "")
			if err != nil || len(charges.Charges) != count {
				t.Fatalf("the team's runner charges: %+v, %v", charges, err)
			}
			matches := 0
			for _, row := range charges.Charges {
				if charge := row.Charge; charge.ChargeId == call.OpKey && charge.SubjectRef == call.RequestId &&
					charge.SidecarId == identity.SidecarId && charge.MemberId == nil && charge.AmountNanoUsd == directFixtureCharge {
					matches++
				}
			}
			if matches != 1 {
				t.Fatal("the team's spend did not attribute exactly one charge to the tagged runner")
			}
			requireUserDirectCalls(t, world, count)
		}
		exercise("after-admin-ack", 1)

		publishUserModelRunnerDisclosure(t, ctx, world, 3, 1, policyClock.Now(), adminPolicy, runnerPolicy)
		assertUserModelRunnerCard(t, ctx, runner.core, ana.MemberId, admin.Sidecar().Identity().SidecarId, 3, 2, true, true)
		exercise("during-signed-grace", 2)
		// The devices' policy readers advance while enrollment, service tokens,
		// the provider and the broker keep their ordinary clocks.
		policyClock.Advance(24 * time.Hour)
		assertUserModelRunnerCard(t, ctx, runner.core, ana.MemberId, admin.Sidecar().Identity().SidecarId, 3, 2, false, false)
		refuse("after-signed-grace", 3, 2)
		renewal := stock.begin(t, ctx, world, owner, link, config, userModel6RenewedConsent, 2)
		defer renewal.restore()
		renewal.drain(t, ctx)
		pin = confirmUserModelRunnerDisclosure(t, ctx, adminCli, admin, 3, func() {
			requireUserDirectCalls(t, world, 2)
		})
		renewal.observe(t, ctx, pin)
		if renewal != nil {
			refuse("seeded-cut-after-grace-expiry", 3, 2)
		}
		renewal.restore()
		awaitUserModelRunnerPolicy(t, ctx, runner.core, pin.GetVersion())
		assertUserModelRunnerCard(t, ctx, runner.core, ana.MemberId, admin.Sidecar().Identity().SidecarId, 3, 3, true, false)
		renewal.recovered(t, ctx, runner.core, admin.Sidecar(), pin, ana.MemberId, bridge.MemberRole_MEMBER_ROLE_ADMIN)
		exercise("after-renewed-ack", 3)

		roleLoss := stock.begin(t, ctx, world, owner, link, config, userModel6Demotion, 3)
		defer roleLoss.restore()
		roleLoss.drain(t, ctx)
		demoted, err := team.SetAdmins(ctx, owner, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := team.AwaitServerRole(ctx, ana, model.NetworkMemberRoleMember); err != nil {
			t.Fatal(err)
		}
		awaitUserModelRunnerPolicy(t, ctx, admin.Sidecar(), demoted.GetVersion())
		roleLoss.observe(t, ctx, demoted)
		roleLoss.restore()
		awaitUserModelRunnerPolicy(t, ctx, runner.core, demoted.GetVersion())
		assertUserModelRunnerCard(t, ctx, runner.core, ana.MemberId, admin.Sidecar().Identity().SidecarId, 3, 3, true, false)
		roleLoss.recovered(t, ctx, runner.core, admin.Sidecar(), demoted, ana.MemberId, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		publishUserModelRunnerDisclosure(t, ctx, world, 4, 0, time.Now(), adminPolicy, runnerPolicy)
		view := userModelRunnerDisclosureView(t, ctx, admin.Sidecar(), 4)
		if _, err := admin.Sidecar().AckNetworkDisclosure(ctx, &sidecar.ComputeNetworkDisclosureAckArgs{
			Id: view.Id, Version: view.Version, Locale: view.Locale, Revision: view.Revision, Origin: sidecar.SidecarActConfirmed,
		}); !errors.Is(err, sidecar.ErrNetworkDisclosureRefused) {
			t.Fatalf("the former Admin's new acknowledgment: %v", err)
		}
		refuse("after-admin-role-loss-and-new-text", 4, 3)
		balance, err := account.Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != directFixtureFunding-3*directFixtureCharge || balance.HeldNanoUsd != 0 {
			t.Fatalf("the team's balance after exactly three admitted calls: %+v, %v", balance, err)
		}
		closing.plant(userModelTold, directFixtureAnswer)
		closing.Screens().Says(runnerDevice, runnerView, "ur disclosures ack "+directFixtureDisclosure+" --network", directFixtureAnswer)
		closing.finish(ctx, t)
		if stock != nil {
			stock.completed = true
		}
	})
}

func newUserModelRunnerTeam(t testing.TB, ctx context.Context, world *directComputeWorld) (*WorldTeam, *WorldTeamMember, *sidecart3.T3Device) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = "model-ci-team"
	settings.OwnerDeviceCount = 1
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	owner := team.Owner.Devices()[0]
	person, err := world.NewPerson(ctx, "ana-ci-admin")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, owner, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	defer invite.invite.Erase()
	ana, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, owner, ana); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
		Name: "ana-ci-admin", Count: 1, Root: ana.Root, MemberId: ana.MemberId,
		Settings: func(name string, settings *sidecar.SidecarSettings) {
			world.configureDevice(name, settings)
			settings.Attest.FetchBaseUrls = nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := team.AdmitMemberDevices(ctx, ana, invite, devices); err != nil {
		t.Fatal(err)
	}
	if _, err := team.SetAdmins(ctx, owner, []*WorldTeamMember{ana}); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, ana, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.EvsClient(); err != nil {
		t.Fatal(err)
	}
	vault, err := createWorldMemberVault(ctx, team.WorldNetwork)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world.World, team.WorldNetwork, vault)
	world.awaitApiProjection(ctx, owner)
	return team, ana, devices[0]
}

// The hosted runner's own API link can be interrupted before its config
// follower sees a new base. The other devices keep their ordinary transport.
type userModelRunnerLink struct {
	transport       http.RoundTripper
	offline         atomic.Bool
	refused         atomic.Uint64
	projectionURL   string
	projectionDown  atomic.Bool
	projectionReads atomic.Uint64
}

func (self *userModelRunnerLink) RoundTrip(request *http.Request) (*http.Response, error) {
	if self.offline.Load() {
		self.refused.Add(1)
		return nil, errors.New("the fixture runner's API link is offline")
	}
	if self.projectionDown.Load() && request.Method == http.MethodGet &&
		request.URL.Scheme+"://"+request.URL.Host+request.URL.Path == self.projectionURL {
		self.projectionReads.Add(1)
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable",
			Header: http.Header{}, Body: http.NoBody, Request: request}, nil
	}
	return self.transport.RoundTrip(request)
}

func enrollUserModelRunner(t testing.TB, ctx context.Context, world *directComputeWorld, team *WorldTeam, binary string) (*userCiRunner, *userModelRunnerLink, *sidecar.ConfigClient, *sidecar.SidecarSettings, func()) {
	t.Helper()
	owner := team.Owner.Devices()[0]
	tagId, found := team.TagId("ci")
	if !found {
		t.Fatal("the signed team policy does not hold tag:ci")
	}
	api := world.T3().Api()
	status, body, err := api.Call(ctx, http.MethodPost, "/network/auth-keys", team.Owner.Root, &model.CreateAuthKeyArgs{
		Tags: []string{hex.EncodeToString(tagId.Bytes())}, DurationSeconds: 3600, MaxUses: 1, Ephemeral: true,
	})
	var key model.CreateAuthKeyResult
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &key) != nil || key.AuthKey == "" || key.Error != nil {
		t.Fatalf("create the private runner's ephemeral enrollment key: HTTP %d, %v", status, err)
	}
	settings := *owner.Settings
	infer, attest := *settings.Infer, *settings.Attest
	settings.Infer, settings.Attest = &infer, &attest
	settings.Attest.FetchBaseUrls = nil
	world.configureDevice("model-ci-runner", &settings)
	transport, _ := startUserCiProxy(t, &settings, api.Transport(), settings.Infer.ComputeServiceUrl)
	link := &userModelRunnerLink{transport: transport, projectionURL: settings.ApiUrl + userModel6ProjectionPath}
	anchor, err := owner.Sidecar().Anchor()
	if err != nil {
		t.Fatal(err)
	}
	leaseReplies := make(chan userCiLeaseReply, 1)
	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		reply, err := serve()
		if err != nil || request.Method != http.MethodPost || request.URL.Path != "/network/enroll" {
			return reply, err
		}
		defer reply.Body.Close()
		body, err := io.ReadAll(reply.Body)
		if err != nil {
			return nil, err
		}
		lease := userCiLeaseReply{status: reply.StatusCode}
		if reply.StatusCode == http.StatusOK {
			if err := json.Unmarshal(body, &lease.enrolled); err != nil {
				return nil, err
			}
		}
		select {
		case leaseReplies <- lease:
		default:
			return nil, errors.New("extra fixture runner enrollment")
		}
		reply.Body = io.NopCloser(bytes.NewReader(body))
		return reply, nil
	})
	defer api.SetApiHook(nil)
	runner := startUserCiRunner(ctx, t, binary, &settings, link, &sidecar.SidecarEnrollAnchor{GenesisSha256: anchor.GenesisSha256})
	ready := false
	var closeLease func()
	stop := func() {
		if closeLease != nil {
			closeLease()
		}
		runner.close(t)
	}
	defer func() {
		if !ready {
			stop()
		}
	}()
	keyPath := runner.writeKey(t, key.AuthKey)
	if output, err := runner.connect(ctx, keyPath); err != nil || !strings.Contains(output, "enrolled: generation 1") {
		t.Fatalf("enroll the hosted runner from its token file: %v, %s", err, sidecar.RedactAuthKey(output))
	}
	if _, err := os.Stat(keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the runner retained its one-use key file: %v", err)
	}
	lease := nextUserCiLease(ctx, t, leaseReplies)
	identity := awaitUserCiIdentity(ctx, t, runner.core)
	if lease.status != http.StatusOK || lease.enrolled.Close == "" || identity.ClientId != sidecar.Id(lease.enrolled.ClientId) ||
		identity.NetworkId != sidecar.Id(team.NetworkId) || lease.enrolled.ApprovalState != model.NetworkEnrollApprovalStatePending {
		t.Fatal("the runner's hosted enrollment did not create the pending ephemeral lease")
	}
	closeLease = func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(cleanupCtx, http.MethodPost, settings.ApiUrl+"/sidecar/close", strings.NewReader(lease.enrolled.Close))
		if err != nil {
			t.Errorf("form the fixture lease close: %v", err)
			return
		}
		request.Header.Set("Content-Type", "text/plain")
		reply, err := transport.RoundTrip(request)
		if err != nil {
			t.Errorf("close the fixture runner's lease: %v", err)
			return
		}
		reply.Body.Close()
		if reply.StatusCode != http.StatusNoContent {
			t.Errorf("close the fixture runner's lease: HTTP %d", reply.StatusCode)
		}
	}
	pin, err := team.FileStatement(ctx, owner, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(),
		IdentityPublicKey: identity.IdentityPublicKey, IdentityAlg: model.SidecarIdentityAlgDouble, TagIds: [][]byte{tagId.Bytes()},
		Ephemeral: true, NotAfter: time.Now().Add(time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.core.OpenMemberReplica(ctx); err != nil {
		t.Fatal(err)
	}
	config, err := runner.core.ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state, err := config.WaitFor(ctx, pin.GetVersion())
	if err != nil {
		t.Fatal(err)
	}
	row := state.SidecarRow(identity.SidecarId)
	if row == nil || !row.GetEphemeral() || len(row.GetMemberId()) != 0 || len(row.GetTagIds()) != 1 ||
		!bytes.Equal(row.GetTagIds()[0], tagId.Bytes()) || !bytes.Equal(row.GetSponsor(), team.Owner.MemberId.Bytes()) {
		t.Fatal("the runner did not verify its own tagged non-member row")
	}
	awaitUserModelRunnerPolicy(t, ctx, runner.core, pin.GetVersion())
	ready = true
	return runner, link, config, &settings, stop
}

func installUserModelRunnerPolicy(t testing.TB, ctx context.Context, world *directComputeWorld, running *sidecar.Sidecar, broker *http.Client, keeps *directFixtureEvents, clock sidecar.Clock) (*computetest.FakePolicyDevice, *sidecar.EnrolledDirectInferTest) {
	t.Helper()
	policy, err := world.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
		Release: world.policy, Sources: []sidecar.ComputePolicySource{world.tickets}, Clock: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	return policy, attachUserModelRunnerPolicy(t, world, running, broker, keeps, policy)
}

func attachUserModelRunnerPolicy(t testing.TB, world *directComputeWorld, running *sidecar.Sidecar, broker *http.Client, keeps *directFixtureEvents, policy *computetest.FakePolicyDevice) *sidecar.EnrolledDirectInferTest {
	t.Helper()
	args := &sidecar.EnrolledDirectInferTestArgs{
		Device: running, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: broker,
		Egress: &directFixtureEgress{provider: world.provider, exitId: sidecar.NewId()}, ProviderRoots: world.provider.RootCAs(),
		Marks: directFixtureMarks{device: running},
	}
	if keeps != nil {
		args.Settlement, args.Reporter = keeps, keeps
	}
	device, err := sidecar.NewEnrolledDirectInferForTest(args)
	if err != nil {
		t.Fatal(err)
	}
	if err := device.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	return device
}

func publishUserModelRunnerDisclosure(t testing.TB, ctx context.Context, world *directComputeWorld, version uint32, graceDays uint32, since time.Time, devices ...*computetest.FakePolicyDevice) {
	t.Helper()
	policy := world.fakePolicy.NewPolicy(uint64(version))
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
	warning := policy.Disclosure(directFixtureDisclosure)
	warning.Version, warning.GraceDays, warning.SinceMs = version, graceDays, since.UnixMilli()
	text := warning.Locales[0]
	text.Summary = "Engy runs this model outside a TEE."
	text.Exposed, text.Private = []string{userDirectExposure}, []string{userDirectPrivacy}
	if version >= 3 {
		text.Exposed = append(text.Exposed, "Any file text included in a build instruction also reaches the provider.")
	}
	if version >= 4 {
		text.Exposed = append(text.Exposed, "Retrying a build instruction sends its text to the provider again.")
	}
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := world.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	world.tickets.Publish(signed)
	world.tickets.Sit(batch)
	for _, device := range devices {
		if err := device.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func userModelRunnerDisclosureView(t testing.TB, ctx context.Context, running *sidecar.Sidecar, version uint32) *sidecar.ComputeDisclosureView {
	t.Helper()
	list, err := running.ComputeDisclosures(ctx, "en")
	if err != nil {
		t.Fatal(err)
	}
	for _, view := range list.Disclosures {
		if view.Id == directFixtureDisclosure {
			if view.Version != version || !view.Asks {
				t.Fatalf("the tagged model's current disclosure: %+v", view)
			}
			return view
		}
	}
	t.Fatal("the model's warning was missing from the device's disclosure list")
	return nil
}

// Ana opens the network settings of her app, which shows the whole text, and accepts what it showed for the network.
// An app that has yet to show a text has nothing to accept.
func acceptUserModelRunnerDisclosure(t testing.TB, ctx context.Context, app *sdk.Sidecar, admin *sidecart3.T3Device, version uint32) *bridge.AuthPin {
	t.Helper()
	if err := app.AckNetworkDisclosure(directFixtureDisclosure); err == nil {
		t.Fatal("the app accepted a disclosure it had not shown")
	}
	core := userModelRunnerDisclosureView(t, ctx, admin.Sidecar(), version)
	shown := safetyRouteView(t, app, directFixtureDisclosure)
	if shown.Version != version || shown.Locale != "en" || shown.Revision != core.Revision || shown.Summary == "" || shown.Summary != core.Summary ||
		len(shown.Exposed) == 0 || !slices.Equal(shown.Exposed, core.Exposed) || !slices.Equal(shown.Private, core.Private) || shown.Network != nil {
		t.Fatalf("the app did not show Ana the whole text she accepts: %+v, want %+v", shown, core)
	}
	if err := app.AckNetworkDisclosure(directFixtureDisclosure); err != nil {
		t.Fatalf("Ana's acceptance in the app for the network: %v", err)
	}
	config := admin.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	return config.Pin()
}

func confirmUserModelRunnerDisclosure(t testing.TB, ctx context.Context, cli *userGatewayCli, admin *sidecart3.T3Device, version uint32, beforeAnswer func()) *bridge.AuthPin {
	t.Helper()
	view := userModelRunnerDisclosureView(t, ctx, admin.Sidecar(), version)
	command := cli.command(ctx, cli.executable, "disclosures", "ack", directFixtureDisclosure, "--network")
	output, err := answerUserCliPrompt(t, command, strings.TrimSpace(view.TerminalText()), `type "I understand"`,
		sidecar.HarnessDisclosureAcknowledgment, beforeAnswer)
	if err != nil || !bytes.Contains(output, []byte(fmt.Sprintf("acknowledged %s version %d for the network", view.Id, version))) {
		t.Fatalf("Ana's confirmed network acknowledgment: %q, %v", output, err)
	}
	config := admin.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	return config.Pin()
}

func awaitUserModelRunnerPolicy(t testing.TB, ctx context.Context, running *sidecar.Sidecar, version uint64) {
	t.Helper()
	follower := running.ConfigFollower()
	config := follower.Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := config.WaitFor(ctx, version); err != nil {
		t.Fatalf("the device did not verify its new config base: %v", err)
	}
	// The signed base and the ACL compiled from its protected head arrive in
	// separate steps. Both must be present before the disclosure can be read.
	acl, engine := follower.AclFollower(), follower.AclEngine()
	for {
		local, changed := acl.Local()
		if local != nil && engine.Pin().GetVersion() >= version {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the device did not compile the ACL for config %d: %v", version, ctx.Err())
			return
		}
	}
}

func assertUserModelRunnerCard(t testing.TB, ctx context.Context, running *sidecar.Sidecar, adminId sidecar.Id, signerId sidecar.Id, version uint32, acknowledged uint32, covered bool, grace bool) {
	t.Helper()
	view := userModelRunnerDisclosureView(t, ctx, running, version)
	if card := view.Network; view.Scope != sidecar.ComputeDisclosureScopeNetwork || view.Acknowledged != acknowledged || view.Covered != covered ||
		card == nil || !card.Taken || card.Stands != covered || card.InGrace != grace || card.Version != acknowledged ||
		card.PinVersion == 0 || card.MemberId != adminId || card.SidecarId != signerId {
		t.Fatalf("the hosted runner did not show the verified Admin's coverage: %+v, signer %+v", view, view.Network)
	}
}

func newUserModelRunnerGateway(t testing.TB, ctx context.Context, world *directComputeWorld, runner *userCiRunner, settings *sidecar.SidecarSettings, router sidecar.InferRouter) (*sidecar.GatewayServer, *http.Client, *gatewaySessionRequest) {
	t.Helper()
	if err := runner.daemon.AddSidecar(runner.core.Identity().NetworkId, runner.core); err != nil {
		t.Fatal(err)
	}
	// the runner's daemon reads its callers from the system, so the real `ur` below keeps its own start here
	processes, err := sidecartest.NewFakeProcessTableOfThisProcess()
	if err != nil {
		t.Fatal(err)
	}
	mcpSettings := mcp.NewMcpServerSettings(settings, sidecar.Version)
	mcpSettings.Processes = processes
	binder := mcp.NewMcpServer(mcp.DaemonOf(runner.daemon), mcpSettings).Binder().GatewayRunBinder()
	ports := sidecar.DefaultGatewaySettings()
	ports.PortFirst, ports.PortLast = 51000, 59000
	gateway := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{
		StateDirectory: t.TempDir(), Settings: ports, Clock: world.clock, Processes: processes,
	})
	t.Cleanup(gateway.Close)
	hosts := &gatewaySessionNetwork{Sidecar: runner.core, router: router}
	gateway.SetHosts(hosts)
	gateway.SetRunBinder(binder)
	fronts := gateway.MountFronts(&sidecar.GatewayFrontsArgs{Recorder: sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts})})
	t.Cleanup(fronts.Close)
	for _, method := range gateway.DaemonMethods() {
		if err := runner.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	const agent = "tagged-ci-harness"
	control := &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl}
	grant, err := gateway.MakeGrant(ctx, control, &sidecar.GatewayGrantsParams{Harness: "codex", Agent: agent})
	if err != nil || len(grant.Grants) != 1 || !gateway.Status().Serving {
		t.Fatalf("set up the tagged harness's gateway grant: %v", err)
	}
	token := userModelRunnerGatewayToken(t, ctx, runner, processes, agent)
	grants, err := gateway.ListGrants("", control)
	if err != nil || len(grants.Grants) != 1 || grants.Grants[0].Grant.GrantId != grant.Grants[0].Grant.GrantId || grants.Grants[0].BoundTokenCount != 1 {
		t.Fatalf("the CLI token did not bind to the hosted harness's grant: %v", err)
	}
	return gateway, &http.Client{Transport: &http.Transport{}}, &gatewaySessionRequest{
		url:   "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(gateway.Status().Port)) + "/v1/responses",
		token: token, session: "tagged-model-fixture",
		body: fmt.Sprintf(`{"model":%q,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}],"store":false,"stream":true}`, directFixtureModel, directFixturePrompt),
	}
}

// What a job on the runner can type: the network's acknowledgment and its removal both want a person at a terminal, which
// a job has not.
func requireUserModelRunnerCannotAck(t testing.TB, ctx context.Context, runner *userCiRunner) {
	t.Helper()
	for _, method := range sidecar.DaemonComputeDisclosureMethods(nil) {
		if err := runner.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	for _, act := range []string{"ack", "remove"} {
		command := exec.CommandContext(ctx, runner.binary, "disclosures", act, directFixtureDisclosure, "--network")
		command.Dir, command.Env = runner.dir, userModelRunnerEnv(runner)
		if output, err := runUserCliWithoutTty(command); err == nil || !bytes.Contains(output, []byte("needs a terminal")) {
			t.Fatalf("the runner's own ur disclosures %s --network: %v\n%s", act, err, output)
		}
	}
}

// The environment of a command that a job runs beside the runner's daemon.
func userModelRunnerEnv(runner *userCiRunner) []string {
	return []string{"HOME=" + runner.dir, "XDG_RUNTIME_DIR=" + runner.dir, "XDG_CONFIG_HOME=" + runner.dir,
		"XDG_STATE_HOME=" + runner.dir, "UR_INSTANCE=ci", "TERM=dumb"}
}

// Proves the listener and requests a token through the actual CLI. The shell
// parks the child until its real peer PID can be attached to the fixture harness.
func userModelRunnerGatewayToken(t testing.TB, ctx context.Context, runner *userCiRunner, processes *sidecartest.FakeProcessTable, agent string) string {
	t.Helper()
	command := exec.CommandContext(ctx, "/bin/sh", "-c", `IFS= read -r ready || exit 1; exec "$@"`, "fixture-gateway-token",
		runner.binary, "gateway", "token", "--harness=codex", "--agent="+agent)
	command.Dir = runner.dir
	command.Env = userModelRunnerEnv(runner)
	var output bytes.Buffer
	command.Stdout = &output
	ready, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		ready.Close()
		t.Fatal(err)
	}
	harness := processes.Spawn(1, "codex")
	if _, err := processes.AdoptPid(command.Process.Pid, harness.Identity.Pid, "ur"); err != nil {
		ready.Close()
		t.Fatal(errors.Join(err, command.Wait()))
	}
	defer processes.Exit(command.Process.Pid)
	_, writeErr := io.WriteString(ready, "go\n")
	if err := errors.Join(writeErr, ready.Close(), command.Wait()); err != nil {
		t.Fatalf("the tagged runner's gateway token command: %v", err)
	}
	token := strings.TrimSpace(output.String())
	output.Reset()
	if !strings.HasPrefix(token, sidecar.GatewayTokenPrefix) || strings.ContainsAny(token, " \t\r\n") {
		t.Fatal("the tagged runner's gateway token command did not return one token")
	}
	return token
}

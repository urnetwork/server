//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a case adds to the delivery-review mailbox world, and the checks
// every one of its cases ends with.
package sidecare2e

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A nil setup adds nothing.
type userReviewSetup struct {
	// The computers' own settings.
	device func(*sidecar.SidecarSettings)
	// The sites the devices reach through a volunteer's exit.
	sites func(*userPublicNet)
	// More models that write, each by its own name, for runs whose turns must not mix.
	writers []string
	// Another member's name, where the case has one. The network is then Dana's Team, and the member has one computer.
	member string

	public *userPublicNet
	// The Team and the member's computer, once the world stands.
	team         *WorldTeam
	memberDevice *sidecart3.T3Device
}

// Applies the case's settings to one computer's.
func (self *userReviewSetup) configure(settings *sidecar.SidecarSettings) {
	if self != nil && self.device != nil {
		self.device(settings)
	}
}

// What the world must know before it stands.
func (self *userReviewSetup) world(t testing.TB) []func(*WorldSettings) {
	t.Helper()
	if self == nil || self.sites == nil {
		return nil
	}
	self.public = newUserPublicNet(t, nil)
	self.sites(self.public)
	return []func(*WorldSettings){self.public.configureWorld, func(settings *WorldSettings) {
		// a device asks the compute service for its network's policy before it fetches, and the world runs no block of it
		settings.T3.Sidecar.ServiceNames = append(settings.T3.Sidecar.ServiceNames, worldBlockComputeLedger)
	}}
}

// The scripted models of the case, the writer and the grader every case has among them.
func (self *userReviewSetup) models() []*sidecar.InferManifestModel {
	writers := []string{"writer"}
	if self != nil {
		writers = append(writers, self.writers...)
	}
	models := []*sidecar.InferManifestModel{}
	for _, name := range writers {
		model := computetest.ScriptedManifestModel(name)
		model.Family = "synthetic-writer"
		models = append(models, model)
	}
	judge := computetest.ScriptedManifestModel("grader")
	judge.Family = "synthetic-grader"
	return append(models, judge)
}

// Dana's network with her computers: her own or the Team she owns, verified before anything reads its standing, since only
// a verified network mails anyone outside it.
func (self *userReviewSetup) network(ctx context.Context, t testing.TB, world *World, computerCount int, device func(string, *sidecar.SidecarSettings)) *WorldNetwork {
	t.Helper()
	const name = "dana-release"
	if self == nil || self.member == "" {
		network, err := world.AddNetwork(ctx, name, computerCount, device)
		if err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, false, nil); err != nil {
			t.Fatal(err)
		}
		return network
	}
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.OwnerDeviceSettings, settings.Tags = name, computerCount, device, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatalf("make Dana's Team: %v", err)
	}
	if err := world.VerifyNetwork(ctx, team.WorldNetwork, false, nil); err != nil {
		t.Fatal(err)
	}
	self.team = team
	return team.WorldNetwork
}

// Has the case's other member join the Team with a computer, by Dana's invite.
func (self *userReviewSetup) join(ctx context.Context, t testing.TB, world *World) {
	t.Helper()
	if self == nil || self.member == "" {
		return
	}
	owner := self.team.WorldNetwork.Owner()
	person, err := world.NewPerson(ctx, self.member)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := self.team.Invite(ctx, self.team.Owner, owner, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatalf("invite %s: %v", self.member, err)
	}
	member, err := self.team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatalf("%s accepts: %v", self.member, err)
	}
	if _, err := self.team.AdmitMember(ctx, owner, member); err != nil {
		t.Fatal(err)
	}
	devices, err := self.team.AddMemberDevices(ctx, member, invite, 1)
	if err != nil {
		t.Fatalf("enroll %s's computer: %v", self.member, err)
	}
	self.memberDevice = devices[0]
}

// Dana's phone, signed in as its network's owner.
func (self *userReviewSetup) phone(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, network *WorldNetwork, components ...string) *userSdkPhone {
	t.Helper()
	if self == nil || self.team == nil {
		return openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, components...)
	}
	return openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(self.team.Owner.Root, "Bearer "), components...)
}

// Opens the exits once the world stands, and answers what closes them.
func (self *userReviewSetup) start(ctx context.Context, world *World) func() {
	if self == nil || self.public == nil {
		return func() {}
	}
	self.public.start(ctx, world)
	if closing := caseCloseRunning.Load(); closing != nil {
		// the one page a run opens takes a window or two
		self.public.expectWindowEnds(closing, 2)
	}
	return self.public.close
}

// Chooses an agent's reviewer in the app: what the sheet shows, then the
// person's yes to it.
func chooseUserReviewer(t testing.TB, view *sdk.SidecarHarness, agent, model string) {
	t.Helper()
	raw, err := view.ReviewerPreview(agent, "", model)
	preview := userReviewJson[sidecar.HarnessReviewerPreview](t, raw, err)
	if !preview.Choice.On || preview.Choice.Model != model || preview.Quote == "" {
		t.Fatalf("the reviewer sheet for %s shows another choice: %+v", agent, preview.Choice)
	}
	if err := view.SetReviewer(agent, "", model, preview.Quote, true); err != nil {
		t.Fatal(err)
	}
}

// The shared close (README.md) of a case that runs in one world: made after
// the case's qualification and before its world and its folders. money says
// where the case itself reads what was charged.
func closeUserReview(t *testing.T, name, money string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, name, nil)
	closing.leaveOut("the case holds each call the models took to its script, one for one", sidecartest.CaseCheckOnce)
	closing.leaveOut(money, sidecartest.CaseCheckMoney)
	closing.leaveOut("a review stands in its run's sealed session and signs nothing in the network's log", sidecartest.CaseCheckRecord)
	return closing
}

// The case's last step: words, each by its kind, stood in what the person's
// device showed, and nowhere the hosted services keep or pass them.
func finishUserReview(ctx context.Context, t testing.TB, closing *caseClose, device, shown string, words map[string]string) {
	t.Helper()
	const view = "the app's view of the runs"
	for kind, word := range words {
		closing.Plant(closing.currentCapture(), kind, word)
	}
	closing.Screens().Showed(device, view, shown)
	closing.Screens().Says(device, view, slices.Sorted(maps.Values(words))...)
	closing.finish(ctx, t)
}

// The privacy check alone, for a case of more than one world. Fails where a
// private value stands anywhere the hosted services keep or pass it.
func checkUserReviewPrivate(t testing.TB, world *World, values map[string]string) {
	t.Helper()
	capture := world.T3().Net().Capture()
	for name, value := range values {
		capture.Forbid(name, []byte(value))
	}
	// the keys a service keeps for itself, each in the one Redis key its design gives it, as in the shared close
	for kind, row := range map[string]string{"socket_ticket_lease_key": "redis {sg_", "K_mxc_day": "redis {vhk}mx:", "tls_visitor_fleet_daily": "redis {vhk}tls:"} {
		if err := capture.ExpectCredential(kind, sidecartest.PrivacyClassRedis, row); err != nil {
			t.Fatal(err)
		}
	}
	stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range capture.Scan() {
		t.Errorf("the hosted side held %s in %s as %s: %s", finding.Needle, finding.Class, finding.Form, finding.Source)
	}
	if objects, redisKeys, rows := stores.Counts(); objects == 0 || redisKeys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Fatalf("the privacy scan read %d objects, %d Redis keys and %d rows: %v", objects, redisKeys, rows, stores.Errors())
	}
}

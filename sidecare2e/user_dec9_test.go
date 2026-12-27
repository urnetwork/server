//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-9: a Cathedral room says that URnetwork and Cathedral can run commands inside it wherever a person chooses or sees
// it, and holds no plan's login until the person turned that one room on. The rooms, the indexer and the catalog are the
// fixture's; the words, the consent and the sealed copies are the product's.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userDec9Cellar  = "cellar-room"
	userDec9Attic   = "attic-room"
	userDec9Indexer = "post-room"
	userDec9Answer  = "Forty-two."

	// What Ana and her rooms ask: with a login a room has no copy of, in the cellar once it has one, and by the attic.
	userDec9Refused  = "How many boxes?"
	userDec9Cellared = "How many boxes are in the cellar?"
	userDec9ByAttic  = "Which way did this go?"

	// What the owner has a Cathedral room say (CO-143, QD-1769), word for word.
	userDec9Badge   = "Cathedral: URnetwork and Cathedral can run commands inside"
	userDec9Warning = "So on Cathedral, URnetwork's account key and Cathedral's staff could read the login."
	userDec9Mail    = "URnetwork and Cathedral can read incoming mail, including password reset messages."
)

// Cathedral's catalog as Ana's laptop reads it. No case here gets as far as a launch.
type userDec9Catalog struct {
	t testing.TB
}

var errUserDec9Launch = errors.New("this case launches no enclave")

// See sidecar.EnclaveShapeSource.
func (self *userDec9Catalog) EnclaveShapes(ctx context.Context) ([]*sidecar.EnclaveShape, error) {
	return []*sidecar.EnclaveShape{{Provider: sidecar.EnclaveProviderCathedral, ShapeId: userPlanEnclaveShape, HourNanoUsd: userTeeOfferHourNanoUsd}}, ctx.Err()
}

// See sidecar.EnclaveLaunchHost.
func (self *userDec9Catalog) Quote(ctx context.Context, review sidecar.EnclaveLaunchReview) (sidecar.EnclaveLaunchQuote, error) {
	if review.Provider != sidecar.EnclaveProviderCathedral || review.Shape != userPlanEnclaveShape {
		return sidecar.EnclaveLaunchQuote{}, sidecar.ErrEnclaveShapeUnoffered
	}
	return sidecar.EnclaveLaunchQuote{Provider: review.Provider, HourNanoUsd: userTeeOfferHourNanoUsd,
		StoppedIncarnation: review.Incarnation - 1, Store: review.Store}, ctx.Err()
}

// See sidecar.EnclaveIndexerQuoteHost.
func (self *userDec9Catalog) QuoteIndexer(ctx context.Context, _ sidecar.Id, reserveMonth bool) (sidecar.EnclaveIndexerQuote, error) {
	quote := sidecar.EnclaveIndexerQuote{
		Tier: "team", Provider: sidecar.EnclaveProviderCathedral, Shape: userPlanEnclaveShape, MailboxCount: 1,
		MonthlyNanoUsd: uint64(730 * userTeeOfferHourNanoUsd), HourNanoUsd: userTeeOfferHourNanoUsd,
		ReserveOptOut: !reserveMonth, PinnedHost: true, Disclosure: sidecar.EnclaveCathedralDisclosureId,
	}
	if reserveMonth {
		quote.ReserveNanoUsd, quote.ReserveFunded = uint64(720*userTeeOfferHourNanoUsd), true
	}
	return quote, ctx.Err()
}

// See sidecar.EnclaveLaunchHost.
func (self *userDec9Catalog) Decide(context.Context, []byte) (*bridge.Signed, error) {
	self.t.Error("a launch Ana declined asked for an approval")
	return nil, errUserDec9Launch
}

// See sidecar.EnclaveLaunchHost.
func (self *userDec9Catalog) Run(context.Context, sidecar.EnclaveLaunchReview, []byte, []byte) ([]byte, error) {
	self.t.Error("a launch Ana declined ran")
	return nil, errors.Join(sidecar.ErrSidecarEffectNotDone, errUserDec9Launch)
}

// See sidecar.EnclaveLaunchHost.
func (self *userDec9Catalog) Lookup(context.Context, []byte, []byte) (*sidecar.SidecarOutcome, error) {
	return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeUncertain}, nil
}

// The text of enclave:cathedral as offered, the draft its policy's authors sign.
func userDec9Text(t testing.TB) *sidecar.ComputePolicyDisclosure {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "sidecar", "testdata", "enclave", "cathedral", "disclosure.json"))
	if err != nil {
		t.Fatal(err)
	}
	disclosure := &sidecar.ComputePolicyDisclosure{}
	if err := json.Unmarshal(data, disclosure); err != nil || disclosure.Id != sidecar.EnclaveCathedralDisclosureId || disclosure.Version < 2 {
		t.Fatalf("Cathedral's as-offered text: version %d of %q, %v", disclosure.Version, disclosure.Id, err)
	}
	return disclosure
}

// Signs a policy whose text for one disclosure is disclosure, which every device then verifies.
func (self *userPlanWorld) publishDisclosure(t testing.TB, ctx context.Context, disclosure sidecar.ComputePolicyDisclosure) {
	t.Helper()
	policy := *self.policy.Policy
	index := slices.IndexFunc(policy.Disclosures, func(line *sidecar.ComputePolicyDisclosure) bool { return line.Id == disclosure.Id })
	if index < 0 {
		t.Fatalf("the policy holds no %s to replace", disclosure.Id)
	}
	policy.Disclosures = slices.Clone(policy.Disclosures)
	disclosure.SinceMs = policy.Disclosures[index].SinceMs
	policy.Disclosures[index] = &disclosure
	policy.Version++
	signed, err := self.fakePolicy.Sign(&policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	self.policy = signed
	self.tickets.Publish(signed)
	for _, device := range self.devices {
		if err := device.policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// The document a Team in state starts with, which lets nobody create an enclave (DESIGN-COMPUTE §16.5), and one rule
// more that lets its members.
func teamEnclavesPolicy(t testing.TB, state *sidecar.ConfigState) string {
	t.Helper()
	features := sidecar.AuthFeature(0)
	for _, feature := range []sidecar.AuthFeature{sidecar.AuthFeatureAgentRepos, sidecar.AuthFeatureComputePolicy, sidecar.AuthFeatureListeners,
		sidecar.AuthFeatureEnclaves} {
		if state.AuthFeatureOn(feature) {
			features |= feature
		}
	}
	const opening = `"grants": [`
	start := string(sidecar.AclTeamStartDocumentFor(features))
	if strings.Count(start, opening) != 1 {
		t.Fatalf("a Team's starting document has no one place for its rules:\n%s", start)
	}
	return strings.Replace(start, opening, opening+`{"src": ["autogroup:member"], "dst": ["compute:enclave"], "allow": ["create"]},`, 1)
}

// Ana, the Owner, saves the rule her terminal said the Team lacks.
func allowUserDec9Enclaves(t testing.TB, ctx context.Context, plans *userPlanWorld, team *WorldTeam, laptop *userPlanDevice) {
	t.Helper()
	pin, err := team.SaveAclPolicy(ctx, laptop.T3Device, teamEnclavesPolicy(t, laptop.T3Device.Follower().Client().State()))
	if err != nil {
		t.Fatalf("let the Team create enclaves: %v", err)
	}
	if _, err := laptop.T3Device.Follower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
	plans.awaitApiProjection(ctx, laptop.T3Device)
}

// Admits the network's mail indexer in a Cathedral room, which is no device of a member's, and designates it.
func addUserDec9Indexer(t testing.TB, ctx context.Context, plans *userPlanWorld, team *WorldTeam, owner *userPlanDevice) (*userPlanDevice, sidecar.Id) {
	t.Helper()
	enclaveId := sidecar.NewEnclaveId()
	tags := [][]byte{sidecar.EnclaveTagAtom().Bytes(), sidecar.EnclaveIdTagAtom(enclaveId).Bytes()}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
		Name: userDec9Indexer, Count: 1, Root: team.Owner.Root, Settings: plans.configure,
		Tags: []string{hex.EncodeToString(tags[0]), hex.EncodeToString(tags[1])},
	})
	if err != nil {
		t.Fatalf("enroll the indexer: %v", err)
	}
	identity := devices[0].Sidecar().Identity()
	if _, err := team.FileStatement(ctx, owner.T3Device, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(),
		IdentityPublicKey: identity.IdentityPublicKey, IdentityAlg: userPlanIdentityAlg, TagIds: tags,
		NotAfter: plans.T3().Host().ClockOrReal().Now().Add(userPlanEnclaveLife).UnixMilli(),
	}); err != nil {
		t.Fatalf("the Owner's admission of the indexer: %v", err)
	}
	if err := team.Follow(ctx, devices); err != nil {
		t.Fatal(err)
	}
	designateUserEnc4Indexer(ctx, t, plans.World, team, owner.T3Device, identity.SidecarId)
	saveUserPlanEnclave(t, ctx, owner, identity.SidecarId, &sidecar.EnclaveSettingsFile{
		EnclaveId: enclaveId, Name: userDec9Indexer, Role: "indexer", Provider: sidecar.EnclaveProviderCathedral, Egress: "auto",
	})
	if _, err := devices[0].EvsClient(); err != nil {
		t.Fatal(err)
	}
	return &userPlanDevice{T3Device: devices[0], Name: userDec9Indexer, core: devices[0].Sidecar(), world: plans}, enclaveId
}

// The devices the login holds a sealed copy for, once every room asked for one if it may and the laptop answered.
func userDec9Copies(t testing.TB, ctx context.Context, login sidecar.Id, laptop *userPlanDevice, rooms ...*userPlanDevice) []sidecar.Id {
	t.Helper()
	for _, device := range append(slices.Clone(rooms), laptop) {
		keeper, err := device.Sidecar().DeviceSealKeeper()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := keeper.SyncRepo(ctx, login); err != nil && !errors.Is(err, sidecar.ErrDeviceSealRefused) {
			t.Fatalf("%s's sync of the login: %v", device.Name, err)
		}
	}
	var body bytes.Buffer
	if _, err := laptop.Sidecar().EvsClient().Repo(login).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "connection.json", Fresh: true, MaxByteCount: 1024 * 1024}, &body); err != nil {
		t.Fatal(err)
	}
	connection := &sidecar.Connection{}
	if err := json.Unmarshal(body.Bytes(), connection); err != nil || connection.Kind != sidecar.ConnectionKindPlan {
		t.Fatalf("the login's record of kind %q: %v", connection.Kind, err)
	}
	secrets := connection.SealedSecrets()
	if len(secrets) < 2 {
		t.Fatalf("the login seals %d values, want its access and its renewal", len(secrets))
	}
	holders := map[sidecar.Id]int{}
	for _, secret := range secrets {
		for _, holder := range secret.Holders() {
			holders[holder]++
		}
	}
	ids := []sidecar.Id{}
	for id, count := range holders {
		if count != len(secrets) {
			t.Errorf("a device holds %d of the login's %d values", count, len(secrets))
		}
		ids = append(ids, id)
	}
	slices.SortFunc(ids, sidecar.Id.Cmp)
	return ids
}

// Exactly these devices hold a sealed copy of the login.
func requireUserDec9Copies(t testing.TB, when string, held []sidecar.Id, devices ...*userPlanDevice) {
	t.Helper()
	want := []sidecar.Id{}
	for _, device := range devices {
		want = append(want, device.Sidecar().Identity().SidecarId)
	}
	slices.SortFunc(want, sidecar.Id.Cmp)
	if !slices.Equal(held, want) {
		t.Errorf("%s the login is sealed to %v, want %v", when, held, want)
	}
}

// Nothing shown for a Cathedral room calls it attested, or checked by the device.
func requireUserDec9NoClaim(t testing.TB, surface, shown string) {
	t.Helper()
	text := strings.ToLower(strings.Join(strings.Fields(shown), " "))
	text = strings.ReplaceAll(text, "unattested", "")
	text = strings.ReplaceAll(text, "it has no attestation of its own, so it carries no tee label", "")
	for _, claim := range []string{"attest", "tee label", "trust label", "checked its evidence", "verified by your device"} {
		if strings.Contains(text, claim) {
			t.Errorf("%s claims %q of a Cathedral room:\n%s", surface, claim, shown)
		}
	}
}

// See INTEGRATION.md, DEC-9.
func TestE2eUserDec9(t *testing.T) {
	closing := newCaseClose(t, "DEC-9", nil)
	closing.leaveOutPlanMoney()
	closing.leaveOut("the case reads the login's record after each choice, with the devices its values are sealed to (userDec9Copies)", sidecartest.CaseCheckRecord)
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "DEC-9", 3, "default")
	executable := buildUserGatewayUr(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		team := plans.newTeam(t, ctx, "cathedral-team")
		ana := plans.settle(t, ctx, &userPlanPerson{member: team.Owner}, team.Owner.Devices(), nil)
		laptop := ana.devices[0]
		remove, err := laptop.Sidecar().InstallEnclaveLaunchHost(&userDec9Catalog{t: t})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(remove)
		methods := func() []*sidecar.DaemonMethod {
			return append(userPlanMethods(ctx), userTeeOfferMethods(laptop.Sidecar())...)
		}
		terminal := newUserModelPolicyCli(t, ctx, executable, laptop.Sidecar(), methods()...)
		app := net6SdkApp(t, ctx, laptop.Sidecar(), methods())
		create := []string{"enclave", "create", userDec9Cellar, "--shape=" + userPlanEnclaveShape, "--provider=" + sidecar.EnclaveProviderCathedral, "--no-reserve-month"}

		// The Team starts with no rule for enclaves. Her terminal says which it lacks, and she saves it.
		if shown, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, create...)); err == nil ||
			!strings.Contains(string(shown), "no rule of it lets this device create an enclave (compute:enclave)") {
			t.Errorf("a Team with no rule for enclaves is told %v:\n%s", err, shown)
		}
		allowUserDec9Enclaves(t, ctx, plans, team, laptop)

		// The older text promised a checked TEE. No room is offered under it, on either of Ana's screens.
		spec, err := json.Marshal(&sidecar.EnclaveLaunchSpec{Name: userDec9Cellar, Shape: userPlanEnclaveShape, Provider: sidecar.EnclaveProviderCathedral})
		if err != nil {
			t.Fatal(err)
		}
		older := sidecar.ComputePolicyDisclosure{Id: sidecar.EnclaveCathedralDisclosureId, Version: 1, GraceDays: 14,
			Locales: []*sidecar.ComputePolicyDisclosureText{userTeePublishedText(t, sidecar.EnclaveCathedralDisclosureId)}}
		plans.publishDisclosure(t, ctx, older)
		if plan, err := app.Enclaves().LaunchPlan(string(spec)); err == nil || !strings.Contains(err.Error(), string(sidecar.ComputeDisclosureCodeRequired)) {
			t.Errorf("the app offers a Cathedral room under the text of a checked TEE: %s, %v", plan, err)
		}
		if shown, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, create...)); err == nil || !strings.Contains(string(shown), string(sidecar.ComputeDisclosureCodeRequired)) {
			t.Errorf("the terminal offers a Cathedral room under the text of a checked TEE: %v\n%s", err, shown)
		}
		offered := userDec9Text(t)
		plans.publishDisclosure(t, ctx, *offered)
		text := offered.English()

		// Step 1: the choice, the text she acknowledges, the question and the app's machines and review.
		listed, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "enclave", "create", userDec9Cellar, "--shape="+userPlanEnclaveShape))
		row := "cathedral  " + userPlanEnclaveShape + "  CPU unspecified  unattested  " + sidecar.EnclavePriceText(uint64(userTeeOfferHourNanoUsd)) + " an hour  " + userDec9Badge
		if err == nil || !strings.Contains(string(listed), row) || !strings.Contains(string(listed), "choose a provider with --provider") {
			t.Errorf("ur enclave create lists the providers as\n%s, %v", listed, err)
		}
		requireUserDec9NoClaim(t, "the provider choice", string(listed))
		machines, err := app.Enclaves().Machines()
		shapes := []*sidecar.EnclaveShape{}
		if err != nil || json.Unmarshal([]byte(machines), &shapes) != nil || len(shapes) != 1 || shapes[0].Provider != sidecar.EnclaveProviderCathedral || shapes[0].Label != "" {
			t.Errorf("the app lists the machines %s, %v", machines, err)
		}
		transcript, err := terminal.planConverse(t, ctx, []userPlanStep{
			{prompt: "to acknowledge it, or anything else for Not now: ", answer: sidecar.HarnessDisclosureAcknowledgment, act: func(shown string) {
				read := strings.Join(strings.Fields(shown), " ")
				for _, line := range slices.Concat([]string{text.Summary}, text.Exposed, text.Private) {
					if !strings.Contains(read, strings.Join(strings.Fields(line), " ")) {
						t.Errorf("the terminal asks Ana to acknowledge a text without %q", line)
					}
				}
				requireUserDec9NoClaim(t, "the disclosure", shown)
			}},
			{prompt: "Request approval for this launch?", answer: "n", act: func(shown string) {
				if !strings.Contains(shown, userDec9Badge) {
					t.Errorf("the launch asks without the badge:\n%s", shown)
				}
				requireUserDec9NoClaim(t, "the launch's question", shown)
			}},
		}, create...)
		if err != nil || !strings.Contains(transcript, "nothing was started") {
			t.Fatalf("a launch Ana declined: %v\n%s", err, transcript)
		}
		reviewed := struct {
			Review *sidecar.EnclaveLaunchReview `json:"review"`
		}{}
		if plan, err := app.Enclaves().LaunchPlan(string(spec)); err != nil || json.Unmarshal([]byte(plan), &reviewed) != nil || reviewed.Review == nil ||
			reviewed.Review.Provider != sidecar.EnclaveProviderCathedral || reviewed.Review.Label != "" || reviewed.Review.DisclosureVersion != offered.Version {
			t.Errorf("the app's review of a Cathedral room: %s, %v", plan, err)
		}
		// The indexer's launch names the mail it opens to them.
		transcript, err = terminal.planConverse(t, ctx, []userPlanStep{{prompt: "Request approval for this launch?", answer: "n", act: func(shown string) {
			for _, line := range []string{userDec9Badge, userDec9Mail} {
				if !strings.Contains(shown, line) {
					t.Errorf("the indexer's launch asks without %q:\n%s", line, shown)
				}
			}
			requireUserDec9NoClaim(t, "the indexer's question", shown)
		}}}, "enclave", "create", userDec9Indexer, "--shape="+userPlanEnclaveShape, "--provider="+sidecar.EnclaveProviderCathedral, "--role=indexer", "--no-reserve-month")
		if err != nil || !strings.Contains(transcript, "nothing was started") {
			t.Fatalf("an indexer Ana declined: %v\n%s", err, transcript)
		}

		// Step 2: she has two rooms and the indexer, whose cards say the same, and signs in to her plan.
		cellar := plans.addEnclaveAt(t, ctx, team, ana, userDec9Cellar, sidecar.EnclaveProviderCathedral)
		attic := plans.addEnclaveAt(t, ctx, team, ana, userDec9Attic, sidecar.EnclaveProviderCathedral)
		indexer, indexerId := addUserDec9Indexer(t, ctx, plans, team, laptop)
		rooms := []*userPlanDevice{cellar, attic}
		ids := map[string]string{}
		for _, screen := range []struct {
			name string
			read func() (string, error)
		}{
			{name: "the app's list", read: app.Enclaves().List},
			{name: "ur enclave ls", read: func() (string, error) {
				output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "enclave", "ls"))
				return string(output), err
			}},
		} {
			shown, err := screen.read()
			if err != nil || strings.Count(shown, userDec9Badge) != 3 || !strings.Contains(shown, text.Summary) {
				t.Errorf("%s: %v\n%s", screen.name, err, shown)
			}
			requireUserDec9NoClaim(t, screen.name, shown)
			closing.Screens().Showed(laptop.Name, screen.name, shown)
			closing.Screens().Says(laptop.Name, screen.name, userDec9Badge, text.Summary)
			cards := []*sidecar.EnclaveSummary{}
			if json.Unmarshal([]byte(shown), &cards) == nil {
				for _, card := range cards {
					ids[card.Name] = card.EnclaveId.String()
					if card.Label != "" {
						t.Errorf("%s's card carries the label %q", card.Name, card.Label)
					}
				}
			}
		}
		if len(ids) != 3 || ids[userDec9Indexer] != indexerId.String() {
			t.Fatalf("the app names the enclaves %v", ids)
		}
		chat := plans.companies.chat
		answer := func() {
			t.Helper()
			if err := chat.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{"Forty", "-two."},
				Usage: computetest.FakeInferenceUsage{InputTokens: 100, OutputTokens: 10}}); err != nil {
				t.Fatal(err)
			}
		}
		refused := func(when string, devices ...*userPlanDevice) {
			t.Helper()
			called := len(userPlanCalls(t, chat))
			for _, device := range devices {
				if said, err := device.ask(ctx, userPlanChatGptModel, userDec9Refused); err == nil {
					t.Errorf("%s used the plan %s: %q", device.Name, when, said)
				}
			}
			if now := len(userPlanCalls(t, chat)); now != called {
				t.Errorf("%d calls reached the company %s", now-called, when)
			}
		}
		connectUserPlanChatGpt(t, ctx, plans, terminal, plans.companies.name, "connect")
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, laptop)
		login := userPlanLogin(t, ctx, laptop, sidecar.PlanIdChatGpt)
		requireUserDec9Copies(t, "right after the sign-in", userDec9Copies(t, ctx, login, laptop, rooms...), laptop)
		refused("before Ana was asked", rooms...)
		qualification.at(t, ctx, plans, 0, laptop)

		// She reads the warning for each room and says no, then a script says yes with nobody at a terminal.
		copying := func(name, said string) (string, error) {
			t.Helper()
			return terminal.planConverse(t, ctx, []userPlanStep{{
				prompt: userDec9Warning + " Copy your personal plan logins to enclave " + ids[name] + "?", answer: said,
			}}, "plan", "enclave", ids[name], "on")
		}
		for _, name := range []string{userDec9Cellar, userDec9Attic} {
			if shown, err := copying(name, "n"); err == nil || !strings.Contains(shown, "plan access is unchanged") {
				t.Errorf("Ana said no for %s: %v\n%s", name, err, shown)
			}
		}
		if shown, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "plan", "enclave", ids[userDec9Cellar], "on")); err == nil {
			t.Errorf("a script turned a room on: %s", shown)
		}
		requireUserDec9Copies(t, "after she said no", userDec9Copies(t, ctx, login, laptop, rooms...), laptop)
		refused("after she said no", rooms...)

		// She turns the cellar on, and no answer turns the indexer on.
		if shown, err := copying(userDec9Cellar, "y"); err != nil {
			t.Fatalf("turn the cellar on: %v\n%s", err, shown)
		}
		if shown, err := copying(userDec9Indexer, "y"); err == nil {
			t.Errorf("Ana's logins were turned on for the indexer: %s", shown)
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, cellar)

		// Step 3: the cellar alone holds a copy beside her laptop, and calls with it from its own address.
		held := userDec9Copies(t, ctx, login, laptop, rooms...)
		requireUserDec9Copies(t, "once the cellar was on", held, laptop, cellar)
		skip := len(userPlanCalls(t, chat))
		answer()
		if said, err := cellar.ask(ctx, userPlanChatGptModel, userDec9Cellared); err != nil || said != userDec9Answer {
			t.Fatalf("the cellar's call: %q, %v", said, err)
		} else {
			showedPlanAnswer(cellar.Name, said, userDec9Answer)
		}
		requireUserPlanSources(t, chat, skip, cellar.leaf.device)
		if grants := plans.companies.browser.Oauth().Grants(); len(grants) != 1 {
			t.Errorf("the rooms made %d logins of their own", len(grants)-1)
		}
		refused("with the cellar on", attic)
		requireUserPlanUnread(t, ctx, indexer, login)
		qualification.at(t, ctx, plans, 1, laptop)

		// The attic carries her laptop's calls and still holds nothing.
		exit := sidecar.ModelEgress("enclave:" + userDec9Attic)
		setUserModel9AtTerminal(t, ctx, terminal, sidecar.PlanIdChatGpt, "unset", exit)
		awaitUserModel9(t, ctx, map[string]sidecar.ModelEgress{sidecar.PlanIdChatGpt: exit}, laptop)
		skip = len(userPlanCalls(t, chat))
		answer()
		if said := terminal.planRun(t, ctx, "infer", "--model="+userPlanChatGptModel, userDec9ByAttic); strings.TrimSpace(said) != userDec9Answer {
			t.Fatalf("her laptop's call by the attic: %s", said)
		}
		requireUserPlanSources(t, chat, skip, attic.leaf.device)
		requireUserDec9Copies(t, "with the attic as her exit", userDec9Copies(t, ctx, login, laptop, rooms...), laptop, cellar)
		requireUserPlanUnread(t, ctx, indexer, login)
		if summaries, err := laptop.Sidecar().PlanViews(ctx); err != nil || len(summaries) != 1 || summaries[0].Exit != exit {
			t.Errorf("her plans with the attic as her exit: %s, %v", userPlanText(summaries), err)
		}
		qualification.at(t, ctx, plans, 2, laptop)

		if world.authorizeCount.Load() != 0 || len(world.provider.Calls()) != 0 {
			t.Error("a plan's call reached the broker")
		}
		plans.checkUnnamed(t)
		plans.checkTokens(t, userPlanRecord(t, ctx, laptop, ana.vault))
		closing.plantSaid([]string{userDec9Answer}, userDec9Refused, userDec9Cellared, userDec9ByAttic)
		// the cellar's one call and the laptop's by the attic
		closing.expectPlans(t, plans, map[string]int{sidecar.PlanIdChatGpt: 2}, sidecar.PlanIdChatGpt)
		closing.finish(ctx, t)
		qualification.complete()
	}, closing.join)
}

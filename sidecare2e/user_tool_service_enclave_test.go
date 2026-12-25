//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TOOL-4 in an agents' enclave: who may hold a connected account there, and what ends when the enclave does.

package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How long the admission of an agents' enclave stands, past any case.
const userTool4EnclaveLife = 24 * time.Hour

// Enrolls an agents' enclave of Dana's and opens a desk over it. Her computer
// signs its admission, as a launch does once the enclave's evidence passed; no
// VM is booted and no evidence read here, which CTEST-M14-03 covers. Its
// Harness is the enclave's, and its commands run in a folder of this test's in
// place of the agents' container.
func openUserTool4Enclave(ctx context.Context, t testing.TB, world *userToolWorld, services *userToolServices) *userToolDesk {
	t.Helper()
	folder, sponsor := t.TempDir(), world.desk.device
	// the first of Dana's devices to run a Harness made the repo her agents share, which no enclave makes
	// (DESIGN-COMPUTE §20.4)
	me, err := userBotAgentsClient(t, sponsor).RegisterMe(ctx, nil)
	if err != nil {
		t.Fatalf("open Dana's agents repo: %v", err)
	}
	devices, err := world.network.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
		Name: "dana-room", Count: 1, Settings: func(name string, settings *sidecar.SidecarSettings) {
			world.configureDevice(name, settings)
			settings.Attest.FetchBaseUrls = nil
			if err := settings.Harness.SetContainerForTest(&userReviewContainer{directory: folder}); err != nil {
				t.Errorf("give %s its container: %v", name, err)
			}
		},
	})
	if err != nil {
		t.Fatalf("enroll the enclave: %v", err)
	}
	device, enclaveId := devices[0], sidecar.NewEnclaveId()
	identity := device.Sidecar().Identity()
	pin, err := world.network.FileStatement(ctx, sponsor, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(), MemberId: world.network.MemberId().Bytes(),
		IdentityPublicKey: identity.IdentityPublicKey, IdentityAlg: model.SidecarIdentityAlgDouble,
		TagIds:       [][]byte{sidecar.EnclaveTagAtom().Bytes(), sidecar.EnclaveIdTagAtom(enclaveId).Bytes()},
		Capabilities: uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_ENCLAVE),
		NotAfter:     time.Now().Add(userTool4EnclaveLife).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("admit the enclave: %v", err)
	}
	if err := world.network.Follow(ctx, devices); err != nil {
		t.Fatalf("follow the network in the enclave: %v", err)
	}
	for _, core := range []*sidecar.Sidecar{device.Sidecar(), world.phone.app.Core()} {
		state, err := core.ConfigFollower().Client().WaitFor(ctx, pin.GetVersion())
		if err != nil {
			t.Fatal(err)
		}
		if admission, ok := sidecar.ConfigRowEnclaveAdmission(state.SidecarRow(identity.SidecarId)); !ok || !admission.Agents || admission.MemberId != world.network.MemberId() {
			t.Fatalf("Dana's device reads the enclave's admission as %+v", admission)
		}
	}
	awaitWorldRepoKeys(t, ctx, world.World, &WorldNetwork{T3Network: world.network.T3Network, Clients: devices}, me.AgentsRepoId)
	world.public.awaitPolicy(ctx, device.Sidecar())
	services.install(ctx, device.Sidecar())
	return openUserToolDesk(ctx, t, world.World, device, world.desk.cli.executable, sidecar.DaemonConnectionMethods()...)
}

// Dana's new device and her desk sync what she keeps sealed, as each does by
// itself every few minutes: the new one asks for the connection's token, and
// the desk seals it a copy. Returns once the new device holds it.
func (self *userToolServices) shareSealed(ctx context.Context, desk *userToolDesk, core *sidecar.Sidecar, repoId sidecar.Id) {
	self.t.Helper()
	keepers := []*sidecar.DeviceSealKeeper{}
	for _, device := range []*sidecar.Sidecar{core, desk.core} {
		keeper, err := device.DeviceSealKeeper()
		if err != nil {
			self.t.Fatal(err)
		}
		keepers = append(keepers, keeper)
	}
	asker := core.Identity().SidecarId
	awaitPassiveVaultT3(self.t, ctx, "a connection's token to be sealed to another device", func(step context.Context) (bool, error) {
		for _, keeper := range keepers {
			if _, err := keeper.SyncRepo(step, repoId); err != nil {
				if churnLoadTransient(err) != "" {
					return false, nil
				}
				return false, err
			}
		}
		store, err := core.ConnectionStore()
		if err != nil {
			return false, err
		}
		entries, err := store.List(step)
		if err != nil {
			if churnLoadTransient(err) != "" {
				return false, nil
			}
			return false, err
		}
		index := slices.IndexFunc(entries, func(entry *sidecar.ConnectionEntry) bool { return entry.RepoId == repoId })
		return 0 <= index && slices.ContainsFunc(entries[index].Connection.Tokens, func(token *sidecar.ConnectionTokenEntry) bool {
			return slices.Contains(token.RefreshToken.Holders(), asker)
		}), nil
	})
}

// Dana's agents' enclave uses the account she connected on her phone. A run
// there holds her accounts or the agents' container, never both, and the
// container is handed no token. Stopping the enclave ends what it could open
// and asks her to replace nothing, where losing a tablet does, and so does
// learning later that the enclave was broken into.
func TestE2eUserTool4Enclave(t *testing.T) {
	settings := userTool4Settings("dana-enclave")
	settings.Case, settings.Close = "TOOL-4", "TOOL-4"
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		services := openUserTool4(ctx, t, world)
		notes, desk, app := services.googleNotes, world.desk, world.phone.app
		notes.keep("Paint", "Green for the shutters.")
		signedIn := services.connectInApp(ctx, app, services.browser(&computetest.FakeOauthConsent{User: "dana"}), `{"service":"google","features":["notes"]}`, "connect:google")
		if signedIn.Refusal != nil || signedIn.Connection == nil || len(signedIn.FeaturesOff) != 0 {
			t.Fatalf("Google ended as %+v in the app", signedIn)
		}
		repoId := signedIn.Connection.RepoId

		// Admitted after the sign-in, the enclave lists the connection and asks
		// for its token, which Dana's own devices seal to it.
		room := openUserTool4Enclave(ctx, t, world, services)
		roomId := room.core.Identity().SidecarId
		world.closing.sealed(userToolPhone)
		world.closing.registered(userToolLaptop)
		world.closing.admitted(room.core, "enclave")
		checkUserTool4View(t, services.awaitConnection(ctx, room.core, "google", nil), "google", map[string]bool{"notes": true})
		services.shareSealed(ctx, desk, room.core, repoId)

		start := func(name string, tools ...string) sidecar.HarnessAgent {
			t.Helper()
			return room.startAgent(ctx, &sidecar.HarnessAgentSpec{
				Name: name, Model: computetest.ScriptedModelDefaultName, Profile: sidecar.HarnessProfileEnclave, Tools: tools,
			})
		}
		private := func(agent sidecar.HarnessAgent) bool {
			t.Helper()
			marks, err := agent.Run().Marks()
			if err != nil {
				t.Fatal(err)
			}
			return marks&sidecar.HarnessMarkPrivate != 0
		}
		bash := func(id string, match *computetest.ScriptedMatch) *computetest.ScriptedTurn {
			return &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{
				userToolScriptedCall(t, id, "bash", map[string]any{"command": "env; ls -A"}),
			}}
		}
		const note = userTool4GoogleOrigin + "/v1/notes/note-1"

		// A run with no command to run in the container reads the account, and is
		// Dana's from then on.
		const colour = "Which colour are the shutters?"
		reader := start("reader", userTool4Tools...)
		room.script(userToolPlanned(t,
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: colour}, ToolCalls: []*computetest.ScriptedToolCall{
				userToolScriptedCall(t, "list", sidecar.ServiceToolConnectionsList, map[string]any{}),
			}},
			userTool4Call(t, &computetest.ScriptedMatch{ToolCallId: "list", ToolResultText: "google"}, "colour", "google", http.MethodGet, note, nil),
			userTool4Answered("colour", "Green for the shutters.", "Green."),
		)...)
		turn := room.prompt(ctx, reader, colour)
		userTool4Details(t, turn, "colour", http.StatusOK)
		if turn.answer != "Green." || !private(reader) {
			t.Fatalf("a run that read Dana's account answered %q and is private: %v", turn.answer, private(reader))
		}
		// Neither the phone nor the desk had called Google, so the enclave
		// refreshed for itself, with the token her devices sealed to it.
		if refreshes := userTool4Refreshes(services.google); len(refreshes) != 1 || !refreshes[0].Accepted {
			t.Fatalf("the enclave's first use presented %+v", refreshes)
		}

		// A clean run's write goes, and it too is Dana's.
		const add = "Note that the shutters are done."
		writer := start("writer", userTool4Tools...)
		room.script(userToolPlanned(t,
			userTool4Call(t, &computetest.ScriptedMatch{UserText: add}, "done", "google", http.MethodPost, userTool4GoogleOrigin+"/v1/notes",
				map[string]any{"title": userTool4NoteTitle, "text": userTool4NoteText}),
			userTool4Answered("done", "note-2", "Noted."),
		)...)
		turn = room.prompt(ctx, writer, add)
		userTool4Details(t, turn, "done", http.StatusCreated)
		if posted := notes.takenBy(http.MethodPost); len(turn.parked) != 0 || len(posted) != 1 || posted[0].Account != "dana" || !private(writer) {
			t.Fatalf("the enclave's clean write reached Google %d times, with %d calls parked", len(posted), len(turn.parked))
		}

		// A run given commands works in the container from its first turn, which
		// looks the repository there over (DESIGN-COMPUTE §31.9). It reads no
		// account of hers, by either tool.
		const build = "Look around, then read the shutter note."
		taken := len(notes.taken())
		builder := start("builder", append(slices.Clone(userTool4Tools), "bash")...)
		room.script(userToolPlanned(t,
			bash("look", &computetest.ScriptedMatch{UserText: build}),
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "look", ToolResultText: "exit_code"}, ToolCalls: []*computetest.ScriptedToolCall{
				userToolScriptedCall(t, "names", sidecar.ServiceToolConnectionsList, map[string]any{}),
			}},
			userTool4Call(t, &computetest.ScriptedMatch{ToolCallId: "names", ToolResultText: "private_container"}, "peek", "google", http.MethodGet, note, nil),
			userTool4Answered("peek", "private_container", "I may not read it here."),
		)...)
		turn = room.prompt(ctx, builder, build)
		result := &struct {
			ExitCode *int `json:"exit_code"`
		}{}
		if look := turn.call(t, "look"); look.failed || json.Unmarshal(look.details, result) != nil || result.ExitCode == nil || *result.ExitCode != 0 {
			t.Fatalf("the container's command showed %s", look.text)
		}
		for _, id := range []string{"names", "peek"} {
			if call := turn.call(t, id); !call.failed || strings.Contains(call.text, "dana@") {
				t.Fatalf("a run that used the container was answered %s", call.text)
			}
		}
		if len(notes.taken()) != taken || private(builder) {
			t.Fatalf("a run that used the container sent Google %d calls", len(notes.taken())-taken)
		}
		// Only Dana connects accounts, on a device of her own.
		if _, _, offered := room.harness.Tools().Tool(sidecar.ServiceToolConnectionRequest, sidecar.HarnessProfileEnclave); offered {
			t.Fatal("an enclave's agent may ask for a connection")
		}

		// Dana stops the enclave, which signs itself out as its daemon does at a
		// stop (DESIGN-COMPUTE §11.4), and then loses a tablet. Her devices take the
		// two in that order, so once the tablet's offer stands the stop made none.
		tablet := openUserToolTablet(ctx, t, world)
		defer tablet.close(t)
		userFindAdmitPhone(ctx, t, desk.device, tablet.app)
		services.install(ctx, tablet.app.Core())
		tabletId := tablet.app.Core().Identity().SidecarId
		// the enclave made the repos of its three agents, as a device of Dana's does (DESIGN-COMPUTE 16.6)
		world.closing.registered("enclave", "enclave", "enclave")
		world.closing.admitted(tablet.app.Core(), "tablet")
		services.awaitConnection(ctx, tablet.app.Core(), "google", nil)
		services.shareSealed(ctx, desk, tablet.app.Core(), repoId)
		world.network.Retire(room.device)
		if err := room.core.Logout(ctx); err != nil {
			t.Fatalf("stop the enclave: %v", err)
		}
		userLifeRevokePhone(ctx, t, app, tabletId)
		for name, core := range map[string]*sidecar.Sidecar{"phone": app.Core(), "desk": desk.core} {
			awaitPassiveVaultT3(t, ctx, "the "+name+" to list what the tablet held", func(step context.Context) (bool, error) {
				replace, err := core.ConnectionReplace()
				if err != nil {
					return false, err
				}
				offers, err := replace.Offers(step)
				if err != nil {
					return false, err
				}
				for _, offer := range offers {
					if offer.SidecarId != tabletId || offer.RepoId != repoId {
						t.Fatalf("the %s offers to replace %s for %s", name, offer.Label, offer.SidecarId)
					}
				}
				return len(offers) == 1, nil
			})
			state := core.ConfigFollower().Client().State()
			if state.SidecarRow(roomId).GetRevokedAt() == 0 || slices.Contains(state.RepoReaders(repoId), roomId) {
				t.Errorf("the %s still lets the stopped enclave read the connection", name)
			}
		}
		for _, grant := range services.google.Grants() {
			if grant.Ended {
				t.Fatalf("stopping the enclave ended Dana's grant: %s", grant.EndReason)
			}
		}

		// Then she learns that the enclave was broken into while it ran, and says so at her computer. What it could open
		// is hers to replace now too (ENC-3).
		openUserEncCommands(t, desk)
		userEncRevokeCompromised(ctx, t, desk, roomId)
		for name, core := range map[string]*sidecar.Sidecar{"phone": app.Core(), "desk": desk.core} {
			awaitPassiveVaultT3(t, ctx, "the "+name+" to list what the broken-into enclave held", func(step context.Context) (bool, error) {
				replace, err := core.ConnectionReplace()
				if err != nil {
					return false, err
				}
				offers, err := replace.Offers(step)
				return slices.ContainsFunc(offers, func(offer *sidecar.ConnectionReplaceOffer) bool {
					return offer.SidecarId == roomId && offer.RepoId == repoId
				}), err
			})
		}

		// Her computer still uses the connection.
		const still = "Read the shutter note at the desk."
		clerk := desk.newAgent(ctx, "clerk", userTool4Tools...)
		desk.script(
			userTool4Call(t, &computetest.ScriptedMatch{UserText: still}, "still", "google", http.MethodGet, note, nil),
			userTool4Answered("still", "Green for the shutters.", "Green."),
		)
		userTool4Details(t, desk.prompt(ctx, clerk, still), "still", http.StatusOK)
		services.requireNoSecret(desk.events.shown(), room.events.shown())
		world.requirePrivate(t, services.secrets())
		room.model.check(t)

		closing := world.closing
		closing.plant(map[string]string{
			"a service's note": "Green for the shutters.", "a note's title": userTool4NoteTitle, "a note's text": userTool4NoteText,
		})
		closing.signed("sidecar_revoke by enclave", "sidecar_revoke by "+userToolPhone, "sidecar_revoke by "+userToolLaptop)
		closing.registered(userToolLaptop)
		closing.connections(app, "google")
		closing.once("note written", func() []string { return userTool4Written(notes) }, "/v1/notes 1")
		closing.shows("enclave", userToolAppShown, room.events.shown(), "Noted.", "private_container")
		closing.costsNothing(0, sidecar.ServiceToolCall)
		closing.asksThePerson(t)
	})
}

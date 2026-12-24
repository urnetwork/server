//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-4 on Dana's agents' enclave (DESIGN-COMPUTE §37.5's tagged row, §37.6 and §37.9): the one device of hers that is
// tagged, follows her list and decides nothing. The desk of user_scrub_share_test.go has a build computer in its place,
// which holds a list as a laptop does.
package sidecare2e

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// How long the enclave's admission stands, past any case.
const userRedactEnclaveLife = 24 * time.Hour

// Enrolls an agents' enclave of Dana's, which her laptop admits as a launch does once the enclave's evidence passed: no VM
// is booted and no evidence read here. Its agents work in container.
func openUserRedactEnclave(ctx context.Context, t testing.TB, desk *userParDesk, args *userParDeskArgs, container *userParContainer) *userParMachine {
	t.Helper()
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// the first of Dana's devices to run a Harness made the repo her agents share, which no enclave makes (§20.4)
	me, err := userBotAgentsClient(t, desk.laptop.device).RegisterMe(ctx, nil)
	if err != nil {
		t.Fatalf("open Dana's agents repo: %v", err)
	}
	devices, err := desk.network.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: "dana-room", Count: 1, Settings: func(name string, settings *sidecar.SidecarSettings) {
		desk.policy(args, settings, name)
		settings.Attest.FetchBaseUrls = nil
		container.serve(t, settings)
	}})
	if err != nil {
		t.Fatalf("enroll the enclave: %v", err)
	}
	device, enclaveId := devices[0], sidecar.NewEnclaveId()
	identity := device.Sidecar().Identity()
	pin, err := desk.network.FileStatement(ctx, desk.laptop.device, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(), MemberId: desk.network.MemberId().Bytes(),
		IdentityPublicKey: identity.IdentityPublicKey, IdentityAlg: model.SidecarIdentityAlgDouble,
		TagIds:       [][]byte{sidecar.EnclaveTagAtom().Bytes(), sidecar.EnclaveIdTagAtom(enclaveId).Bytes()},
		Capabilities: uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_ENCLAVE),
		NotAfter:     time.Now().Add(userRedactEnclaveLife).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("admit the enclave: %v", err)
	}
	if err := desk.network.Follow(ctx, devices); err != nil {
		t.Fatalf("follow the network in the enclave: %v", err)
	}
	for _, core := range []*sidecar.Sidecar{device.Sidecar(), desk.laptop.core, desk.witness.Sidecar()} {
		state, err := core.ConfigFollower().Client().WaitFor(ctx, pin.GetVersion())
		if err != nil {
			t.Fatal(err)
		}
		if admission, ok := sidecar.ConfigRowEnclaveAdmission(state.SidecarRow(identity.SidecarId)); !ok || !admission.Agents || admission.MemberId != desk.network.MemberId() {
			t.Fatalf("a device of Dana's reads the enclave's admission as %+v", admission)
		}
	}
	awaitWorldRepoKeys(t, ctx, desk.world, &WorldNetwork{T3Network: desk.network.T3Network, Clients: devices}, me.AgentsRepoId, desk.vaultId)
	enclave := newUserParMachine(ctx, t, desk, device, container)
	enclave.serve(ctx, t, gitBinary, desk.laptop.cli.executable)
	t.Cleanup(enclave.app.Close)
	return enclave
}

// SCRUB-4's enclave. Its agent read what opens Dana's side door, which no rule finds, and sealed it as written, beside a
// token, which it sealed as a marker and asked nobody about. She redacts the phrase on her laptop: the enclave takes it
// out of its own history and confirms, and from then on neither its model nor its record gets the phrase. In the enclave
// itself nobody decides, by its app or its terminal.
func TestE2eUserScrub4Enclave(t *testing.T) {
	closing := newUserScrubDeskClose(t, "SCRUB-4")
	const name, path, notes = "doors", "door.md", "round.md"
	container := newUserParContainer(t)
	args := &userParDeskArgs{Who: "dana", Close: closing, Models: []*sidecar.InferManifestModel{userParDeskModel(name, sidecar.HarnessStrengthStrong)}, Device: userRedactSharing}
	withUserParDesk(t, "SCRUB-4", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		laptop, room, modelName := desk.laptop, openUserRedactEnclave(ctx, t, desk, args, container), userParDeskModelName(name)
		if laptop.core.RedactionsPersonal() == room.core.RedactionsPersonal() {
			t.Fatal("the laptop and the enclave are the same to Dana's list")
		}
		app := shareUserRedact(t, laptop)
		roomApp := shareUserRedact(t, room)
		if _, err := desk.witness.Sidecar().AddComponent(sidecar.NewRecordComponent(desk.reader)); err != nil {
			t.Fatalf("run the record's component on the second device: %v", err)
		}
		phrase, token := "cobalt lantern seventeen", userScrubListToken("read in the enclave")
		desk.private(phrase, token)
		forms, tokenForms := newUserRedactForms(t, phrase), newUserRedactForms(t, token)
		if err := os.WriteFile(filepath.Join(container.root, path), []byte("The side door opens to "+phrase+", and staging pushes with "+token+".\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		reads := func(id, agentName, prompt string) (sidecar.Id, string) {
			t.Helper()
			agent := room.open(ctx, t, agentName, modelName)
			script := desk.script(t, agent.told(prompt, userBot12Does(userParRead(id, path))), agent.then(id, userBot12Said("I read it.")))
			agent.settled(t, agent.prompt(t, prompt))
			read := userParResults(t, script.request(t, 1), id)[0].Text()
			runId := agent.redactRunId()
			agent.finish(t)
			userBot4Flush(ctx, t, room.writer)
			return runId, read
		}

		// before any answer: the phrase is sealed as written, and the token as a marker, with no question about it
		first, _ := reads("read-first", "porter", "Read how the side door opens.")
		if recorded := forms.recorded(ctx, t, laptop.writer, desk.vaultId); recorded[first.String()] == 0 {
			t.Fatalf("the enclave's run is not sealed as written, so there is nothing to rewrite: %v", recorded)
		}
		if recorded := tokenForms.recorded(ctx, t, laptop.writer, desk.vaultId); len(recorded) != 0 {
			t.Errorf("the enclave sealed a token nobody answered for as written: %v", recorded)
		}
		if listed, encoded := userRedactList(t, app); len(listed.Entries) != 0 || len(listed.Asks) != 0 {
			t.Errorf("the enclave asked Dana about what it read: %s", encoded)
		}

		// nobody decides in the enclave
		for what, err := range map[string]error{
			"its app": func() error { _, err := roomApp.Redactions().Redact([]byte(phrase)); return err }(),
			"its own": func() error { _, err := room.core.RedactValue(ctx, []byte(phrase)); return err }(),
		} {
			if err == nil || !errors.Is(err, sidecar.ErrRedactionsTagged) && !strings.Contains(err.Error(), sidecar.ErrRedactionsTagged.Error()) {
				t.Errorf("a redaction in the enclave, by %s: %v", what, err)
			}
		}

		// Redact, on the laptop
		signed := forms.held(ctx, t, laptop.writer, desk.vaultId)
		repoId := desk.repo(ctx, t, map[string]string{notes: desk.canary("the doors' round") + "\n"})
		desk.outage(ctx, t, repoId, notes)
		raw, err := app.Redactions().Redact([]byte(phrase))
		decided := userReviewJson[sidecar.RedactionDecided](t, raw, err)
		if len(decided.EntryIds) != 1 {
			t.Fatalf("Dana redacts the phrase as %s", raw)
		}
		progress := awaitUserRedactProgress(ctx, t, app, "the laptop", decided.EntryIds[0], func(progress *sidecar.RedactionProgress) bool { return progress.Done })
		if !strings.HasSuffix(progress.Text(), " on 3 devices") {
			t.Errorf("the laptop says %q, want the laptop, the second device and the enclave", progress.Text())
		}
		listed, _ := userRedactList(t, app)
		marker := userScrubListMarker(userRedactEntry(listed, decided.EntryIds[0]))
		for where, record := range map[string]*sidecar.SidecarRecord{"the laptop": laptop.writer, "the enclave": room.writer} {
			forms.checkReplaced(ctx, t, where, record, desk.vaultId, signed, marker)
		}

		// and what the enclave reads next
		second, read := reads("read-again", "night-porter", "Read how the side door opens tonight.")
		if !strings.Contains(read, marker) || len(forms.in(read)) != 0 {
			t.Errorf("the enclave's model read %q after the redaction, want %s", read, marker)
		}
		if recorded := forms.recorded(ctx, t, laptop.writer, desk.vaultId); len(recorded) != 0 {
			t.Errorf("the enclave's later run %s holds the phrase: %v", second, recorded)
		}
		if listed, encoded := userRedactList(t, app); len(listed.Entries) != 1 || len(listed.Asks) != 0 {
			t.Errorf("Dana's list after the enclave's second run: %s", encoded)
		}
		forbidUserScrub18Keys(t, desk, 1)
	})
}

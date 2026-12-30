//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-4 where Dana no longer has the phone: she answers `ur devices revoke` with no and says when she last had it. What
// an ordinary removal does, she still having the device, is TestE2eUserStart4's.

package sidecare2e

import (
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// What `ur devices revoke` asks of a device that is lost or stolen, up to where the person answers.
const userStart4AsksSince = "What it did after that no longer counts: "

// The thief knows the phone's passcode and lets a machine of theirs into Dana's network, which then reads her notes.
// Dana answers that she no longer has the phone and gives the time she last had it. The phone is removed and that machine
// is parked with it: neither gets anything she writes from then on, and each says why to whoever holds it. Her server,
// which she let in on the same phone before that time, stands and reads on. With chaos her store restarts as soon as it
// holds the removal.
func TestE2eUserStart4LostOrStolen(t *testing.T) {
	run := newUserVariantRun(t, "START-4", userVariantHosted)
	closing := newCaseClose(t, "START-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserStart4World(t, closing, run.Variant)
		ctx, cancel := world.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		defer worldRunConfigLogEffects(world.World.T3().Context())()
		world.openStolen(ctx, t)
		tablet, stolen, laptop := world.Phone.app, world.stolen.app, world.Laptop
		phoneId, config := world.identity.SidecarId, tablet.Core().ConfigFollower().Client()
		allowUserSdkPresence(ctx, t, world.stolen, world.Network.MemberId())
		capture, tools := world.World.T3().Net().Capture(), sidecartest.NewPrivacyCapture()
		before, after := capture.CanaryText("Dana's note"), capture.CanaryText("Dana's note after the theft")
		noteRepo := world.shareNote(ctx, t, before)
		noteRepoId := sidecar.Id(noteRepo.Bytes())
		reads := func(native *userVariantNative) (string, error) {
			var read struct {
				Content string `json:"content"`
			}
			refusal, err := callUserStart2Mcp(ctx, tools, native, "evs_read", map[string]any{"repo": noteRepo.String(), "path": userStart4NotePath}, &read)
			if err != nil || refusal != nil {
				return "", fmt.Errorf("%+v: %w", refusal, err)
			}
			return read.Content, nil
		}
		// a machine that the phone lets in, by the entry that admits it, once it reads Dana's note
		letIn := func(person string, name string) (*userVariantNative, uint64) {
			native := world.openNative(ctx, t, name)
			newCasePerson(closing, person, nil).approve(ctx, t, "phone", stolen, &casePersonCard{
				Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{native.Binding.SidecarId.String()},
			})
			native.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
			userRecoveryWait(ctx, t, "Dana's note on "+name, func() (bool, error) {
				content, err := reads(native)
				if content == before {
					closing.Screens().Showed(name, "note", content)
				}
				return content == before, err
			})
			if err := config.CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			row := config.State().SidecarRow(native.Binding.SidecarId)
			if row == nil || len(row.GetAdmissionSigners()) != 1 || !slices.Equal(row.GetAdmissionSigners()[0], phoneId.Bytes()) {
				t.Fatalf("the phone alone did not let %s in: %+v", name, row)
			}
			return native, row.GetAdmittedAt()
		}

		// Dana lets her server in on the phone, and loses the phone. She remembers the time by the second
		server, serverAt := letIn("dana", "Dana's server")
		lastHad := time.Now().Truncate(time.Second).Add(time.Second)
		select {
		case <-time.After(time.Until(lastHad)):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		thief, thiefAt := letIn("thief", "the thief's machine")
		held := userEncGeneration(stolen.Core(), noteRepoId)
		if held == 0 {
			t.Fatal("the phone holds no key of Dana's notes")
		}

		// on her laptop she says that it's gone and since when, and sees which device goes with it
		removing := laptop.Terminal(ctx, t, "devices", "revoke", phoneId.String())
		removing.Await(userRevokeAsks)
		removing.Await(userRevokeAnswers)
		removing.Answer("no")
		removing.Await(userStart4AsksSince)
		removing.Answer(lastHad.UTC().Format(time.RFC3339))
		shown := removing.Await("Revoke it? [y/N] ")
		closing.Screens().Showed("laptop", "removal", shown)
		parks := func(native *userVariantNative) string {
			return "parks   device " + hex.EncodeToString(native.Binding.SidecarId.Bytes())
		}
		if !strings.Contains(shown, phoneId.String()+" as compromise, from entry ") || !strings.Contains(shown, parks(thief)) {
			t.Fatalf("the laptop does not show the phone and the machine that go: %q", shown)
		}
		if strings.Contains(shown, parks(server)) {
			t.Fatalf("the server that Dana let in before the loss goes too: %q", shown)
		}
		removing.Answer("yes")
		words := removing.Finish()
		closing.Screens().Showed("laptop", "removal answered yes", words)
		closing.Screens().Says("laptop", "removal", phoneId.String(), parks(thief))
		if run.Chaos {
			run.AddFaults(world.loseStore(ctx, t))
		}

		// the phone is out, and her tablet shows what became of each device
		world.awaitRefused(ctx, t, time.Now().Add(userStart4CloseTimeout))
		world.awaitOut(ctx, t)
		userRevokeWait(ctx, t, "the tablet to list the phone as removed", func() (bool, error) {
			err := config.CatchUp(ctx)
			return err == nil && userRevokeListed(tablet, phoneId), err
		})
		requireUserStart4Entry(t, config, phoneId, words)
		newCasePerson(closing, "dana", nil).sees(ctx, t, "tablet", "devices", casePersonDevices(tablet),
			casePersonDeviceLine(phoneId.String(), sdk.SidecarDeviceRevoked, false),
			casePersonDeviceLine(thief.Binding.SidecarId.String(), sdk.SidecarDeviceParked, false),
			casePersonDeviceLine(server.Binding.SidecarId.String(), sdk.SidecarDeviceLive, false),
			casePersonDeviceLine(laptop.Binding.SidecarId.String(), sdk.SidecarDeviceLive, false))
		state := config.State()
		spans := state.SidecarRow(phoneId).GetCascades()
		if len(spans) != 1 || spans[0].GetFrom() <= serverAt || thiefAt < spans[0].GetFrom() {
			t.Fatalf("the phone stops counting from %+v, with the server let in at entry %d and the thief's machine at %d", spans, serverAt, thiefAt)
		}
		if said := fmt.Sprintf(" as compromise, from entry %d (", spans[0].GetFrom()); !strings.Contains(shown, said) {
			t.Errorf("the laptop showed %q, want %q", shown, said)
		}
		readers := state.RepoReaders(noteRepoId)
		if !slices.Contains(readers, server.Binding.SidecarId) || slices.Contains(readers, phoneId) || slices.Contains(readers, thief.Binding.SidecarId) {
			t.Errorf("Dana's notes are read by %v", readers)
		}

		// whoever has the two devices learns why nothing comes any more. The phone read the signed entry that removed it, so
		// it says that it was removed and not only that it was refused (DESIGN 5.6, D-CORE-29). The machine still follows the
		// log, whose removal of the phone parks it (7.9's cascade)
		holder := newCasePerson(closing, "thief", nil)
		holder.sees(ctx, t, "phone", "state", func() (string, error) {
			return fmt.Sprintf("%s (%s)", stolen.GetState(), stolen.GetStateReason()), nil
		}, fmt.Sprintf("%s (%s)", sidecar.SidecarStateRevoked, sidecar.SidecarReasonSigned))
		holder.sees(ctx, t, thief.Name, "devices", func() (string, error) { return thief.run(ctx, "devices") },
			thief.Binding.SidecarId.String(), sdk.SidecarDeviceParked+", this device")

		// she writes on: her laptop and her server read it, the phone and the thief's machine don't
		userVariantResult(ctx, t, "write a new note", func(callback sdk.SidecarResultCallback) {
			tablet.GetEvs().Write(noteRepo, userStart4NotePath, []byte(after), "", callback)
		})
		for _, native := range []*userVariantNative{laptop, server} {
			userRecoveryWait(ctx, t, "the new note on "+native.Name, func() (bool, error) {
				content, err := reads(native)
				if content == after {
					closing.Screens().Showed(native.Name, "note", content)
				}
				return content == after, err
			})
			closing.Screens().Says(native.Name, "note", after)
		}
		if content, err := reads(thief); err == nil && content != before {
			t.Errorf("the thief's machine reads %q after the removal", content)
		} else {
			t.Logf("the thief's machine is answered %d bytes of Dana's notes after the removal: %v", len(content), err)
		}
		generation := userEncGeneration(tablet.Core(), noteRepoId)
		if generation <= held || stolen.Core().GkmHeldKey(noteRepoId, generation) != nil {
			t.Errorf("Dana writes under key %d of her notes, and the phone held %d", generation, held)
		}
		assertUserRevokeFilesHeld(ctx, t, stolen.GetEvs(), noteRepo, userStart4NotePath)

		closing.Plant(capture, "note", before)
		closing.Plant(capture, "new note", after)
		file := userFindRead(ctx, t, tablet.GetEvs(), noteRepo, userStart4NotePath, 0)
		closing.Screens().Showed("tablet", "note", string(file.Data))
		closing.Screens().Says("tablet", "note", after)
		expected := world.expected(noteRepo, []int{len(before), len(after)}, nil, "key_register by phone")
		expected.deviceNames[server.Binding.SidecarId], expected.deviceNames[thief.Binding.SidecarId] = server.Name, thief.Name
		// the phone let both in before the laptop removed it, which is the log's last statement
		expected.statements = slices.Insert(expected.statements, len(expected.statements)-1, "sidecar_admit by phone", "sidecar_admit by phone")
		closing.expect(expected)
		closing.finish(ctx, t)
		run.Complete()
	})
}

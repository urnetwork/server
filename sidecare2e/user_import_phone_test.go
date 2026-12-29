//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IMP-1 from Dana's phone: the sdk's app with the launch source its release ships (sidecar.EnclaveBrokerProvision), which
// offers imports because the signed policy says what a room's image holds for them (userImportRoomWorldSettings.Shipped).
// The room is the product's own (user_import_product_world_test.go).
package sidecare2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Says in the policy what the pinned room image boots by, its payload root and its end, without which the policy's builder
// signs none, as no enclave could start (attest_policy_build_values.go); and in a world that starts them as shipped its
// skills, as the policy's authors do for an image that hosts imports.
func (self *userImportRoomWorld) pinImports(policy *sidecar.ComputePolicy) {
	line, err := sidecar.ParseEnclavePolicyLine(policy.Enclaves, nil)
	if err != nil {
		self.enclaves.t.Fatal(err)
	}
	made := self.enclaves.image
	for _, image := range line.Cathedral.RoomImages {
		if image.Version == made.Version {
			image.PayloadRootSha256, image.ExpiresMs = hex.EncodeToString(made.PayloadRootSha256[:]), made.ProfileExpiresMs
			if self.settings.Shipped {
				image.Imports = &sidecar.EnclaveRoomImportsPin{Skills: append([]string{}, self.ImportImage().Skills...)}
			}
		}
	}
	if policy.Enclaves, err = json.Marshal(line); err != nil {
		self.enclaves.t.Fatal(err)
	}
}

// Puts this world's machines on api's price list, as the hourly job reads Cathedral's prices.
func (self *userImportRoomWorld) sellComputers(ctx context.Context) {
	t := self.enclaves.t
	t.Helper()
	db, err := self.enclaves.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(controller.Testing_EnableComputeTierPriceProvider(computeservice.ComputeProviderIdCathedral, "local"))
	reads := []*computeservice.ComputeProviderPriceRead{}
	for _, template := range self.enclaves.cathedral.Templates {
		reads = append(reads, &computeservice.ComputeProviderPriceRead{Provider: computeservice.ComputeProviderIdCathedral, Item: computeservice.ComputeProviderPriceItemShape,
			ItemId: template.ShapeId, ReadTime: time.Now(), GammaNanoUsd: 1_000_000_000, HourNanoGamma: template.HourNanoUsd})
	}
	if err := computeservice.NewComputeProviderStore(db, nil).WritePriceReads(ctx, reads); err != nil {
		t.Fatal(err)
	}
}

// Gives Dana's phone what its own host gives it before it launches a room: its registered SSH key, and its overlay's dial
// to a room's SSH server, whose host key it checks.
func (self *userImportRoomWorld) openPhoneRooms(ctx context.Context, t testing.TB) {
	t.Helper()
	core := self.phone.app.Core()
	par15RegisterSsh(t, ctx, core)
	// whom the broker charges for a room the phone launches: the member it is signed in as, whose laptop the desk is
	func() {
		self.enclaves.authority.stateLock.Lock()
		defer self.enclaves.authority.stateLock.Unlock()
		self.enclaves.authority.members[core.Identity().SidecarId] = self.desk.device.MemberId
	}()
	// the app binds its own roster, whose window to a room is the platform's VPN component: only that dial is the case's
	core.UseEnclaveSshDialForTest(t, self.roomDial(core))
}

// What app shows of the notice id.
func userImportNotice(t testing.TB, app *sdk.Sidecar, id string) *sidecar.ComputeDisclosureView {
	t.Helper()
	answer, err := app.Disclosures()
	list := decodeUserImport[sidecar.ComputeDisclosureList](t, "the app's notices", answer, err)
	for _, view := range list.Disclosures {
		if view.Id == id {
			return view
		}
	}
	t.Fatalf("the app lists no %s", id)
	return nil
}

// A featured skill's page on the phone, and what its Get sends.
func (self *userImportRoomWorld) openOnPhone(t testing.TB, name string) (*sidecar.ProgramPackReview, string) {
	t.Helper()
	answer, err := self.phone.app.Programs().Detect(fmt.Sprintf(`{"input":%q}`, name))
	review := decodeUserImport[sidecar.ProgramPackReview](t, name+"'s page on the phone", answer, err)
	if review.Reference == nil || review.Offer == nil {
		t.Fatalf("%s's page has no Get: %s", name, answer)
	}
	request, err := json.Marshal(map[string]any{"reference": review.Reference, "offer": review.Offer})
	if err != nil {
		t.Fatal(err)
	}
	return review, string(request)
}

// The one import of that name as the phone's page reads it, nil before it has one.
func (self *userImportRoomWorld) onPhone(t testing.TB, name string) *sidecar.ProgramImportProgress {
	t.Helper()
	answer, err := self.phone.app.Programs().InstalledPacks(name)
	if errors.Is(err, sidecar.ErrProgramNotFound) {
		return nil
	}
	rows := *decodeUserImport[[]*sidecar.ProgramImportProgress](t, name+"'s page on the phone", answer, err)
	if len(rows) == 0 {
		return nil
	}
	if len(rows) != 1 || rows[0].Reference == nil {
		t.Fatalf("the phone's page of %s: %s", name, answer)
	}
	return rows[0]
}

// Taps Get on the phone and approves its one card there. Answers the card, each step the page showed while it was set up,
// in order, and the import's room.
func (self *userImportRoomWorld) getOnPhone(ctx context.Context, t testing.TB, name string, request string) (*sdk.SidecarApprovalItem, []string, *userImportRoom) {
	t.Helper()
	ended := make(chan error, 1)
	go func() {
		_, err := self.phone.app.Programs().Get(request)
		ended <- err
	}()
	waiting, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := make(chan struct{})
	early := make(chan error, 1)
	go func() {
		select {
		case err := <-ended:
			early <- err
			cancel(fmt.Errorf("the phone's Get ended before anyone was asked: %w", err))
		case <-stop:
		}
	}()
	card, err := self.awaitCard(waiting, func(item *sdk.SidecarApprovalItem) bool { return item.Action == userImportAction })
	if err != nil {
		t.Fatalf("Get %s on the phone: %v: %v", name, err, context.Cause(waiting))
	}
	close(stop)
	id, err := sidecar.ParseId(card.ApprovalId.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := self.decideOnPhone(ctx, id, sdk.SidecarDecisionApprove, self.keepCard); err != nil {
		t.Fatalf("approve %s on the phone: %v", name, err)
	}
	steps := []string{}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if page := self.onPhone(t, name); page != nil && page.Live != nil && page.Live.SetupStep != "" && !slices.Contains(steps, page.Live.SetupStep) {
			steps = append(steps, page.Live.SetupStep)
		}
		select {
		case err := <-ended:
			if err != nil {
				t.Fatalf("Get %s on the phone: %v\n%s", name, err, self.enclaves.rooms.describe())
			}
			return card, steps, self.roomNamed(t, self.onPhone(t, name).Reference.Enclave)
		case err := <-early:
			t.Fatalf("Get %s on the phone ended as its card came: %v", name, err)
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("Get %s on the phone: %v, at %q\n%s", name, ctx.Err(), steps, self.enclaves.rooms.describe())
		}
	}
}

// IMP-1: featured skills on Dana's phone, the first import's notice once, then Get in one tap.
func TestE2eUserImp1(t *testing.T) {
	run := newUserVariantRun(t, "IMP-1", "default")
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Product, settings.Shipped, settings.Timeout = "dana-imp1", true, true, 14*time.Minute
	face := newUserHumanAuthenticator(t)
	settings.Presence = face
	settings.Packs = []string{computetest.FakePackStack, computetest.FakePackDocs, computetest.FakePackInfra}
	closing := newCaseClose(t, "IMP-1", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		world.public.expectImportWindows(closing)
		stack, docs, infra := world.pack(t, computetest.FakePackStack), world.pack(t, computetest.FakePackDocs), world.pack(t, computetest.FakePackInfra)
		steps, commit := world.publishSteps(t, world.openRegistry(t)), world.head(ctx, t, stack.Repo)
		world.release(t, "0.4.2-1", &computetest.FakeFeaturedSkill{Pack: stack, Commit: commit, Setup: steps},
			&computetest.FakeFeaturedSkill{Pack: docs, Commit: world.head(ctx, t, docs.Repo)}, &computetest.FakeFeaturedSkill{Pack: infra, Commit: world.head(ctx, t, infra.Repo)})
		world.openPhoneRooms(ctx, t)
		phone := world.phone.app

		// 1 and 2: the featured skills with the price this phone would pay, and stackpack's page. What else a page says is
		// TestE2eImp1Featured's
		answer, err := phone.Programs().Featured("")
		listed := []string{}
		for _, card := range *decodeUserImport[[]sidecar.ProgramImportCard](t, "the phone's featured skills", answer, err) {
			listed = append(listed, card.Skill.Category+" "+card.Skill.Name)
			if card.PricePerHour != uint64(world.enclaves.hourNanoUsd()) {
				t.Errorf("%s costs %d an hour on the phone", card.Skill.Name, card.PricePerHour)
			}
		}
		// in the release's own order, which is by name here
		if !slices.Equal(listed, []string{"Documents and data " + docs.Name, "Infrastructure and security " + infra.Name, "Engineering " + stack.Name}) {
			t.Fatalf("the phone lists %q", listed)
		}
		review, get := world.openOnPhone(t, stack.Name)
		if review.Reference.Fields.Commit != commit || review.Offer.Provider != sidecar.EnclaveProviderCathedral || review.Offer.PricePerHour != uint64(world.enclaves.hourNanoUsd()) {
			t.Fatalf("stackpack's page on the phone: %+v at %+v", review.Reference.Fields, review.Offer)
		}

		closing.Plant(closing.currentCapture(), "import's source", strings.TrimPrefix(review.Reference.Fields.Source, userImportForge))
		closing.Plant(closing.currentCapture(), "import's commit", commit)

		// 3: nothing is asked for or made before she read what an import can reach
		if _, err := phone.Programs().Get(get); err == nil {
			t.Fatal("Get went on before Dana read what an import can reach")
		}
		world.takeCards(t)
		for _, id := range []string{userImportRoomDisclosure, userImportRoomProviderText} {
			if view := userImportNotice(t, phone, id); !view.Asks || view.Covered || view.Summary == "" || len(view.Exposed) == 0 || len(view.Private) == 0 {
				t.Fatalf("the phone shows %s as %+v", id, view)
			}
			if err := phone.AckDisclosure(id); err != nil {
				t.Fatalf("Continue on %s: %v", id, err)
			}
		}
		// the app as it ships files no approval of its own: Get asks nobody, makes nothing and says where to do it
		if _, err := phone.Programs().Get(get); !errors.Is(err, sidecar.ErrApprovalNoState) || !strings.Contains(err.Error(), "on your computer") {
			t.Fatalf("Get on a phone with no approval gate: %v", err)
		}
		world.takeCards(t)
		if page, rooms := world.onPhone(t, stack.Name), len(world.enclaves.rooms.all()); page != nil || rooms != 0 {
			t.Fatalf("a Get nobody could be asked about left %d rooms and the page %+v", rooms, page)
		}
		// the rest is with a gate the fixture puts on the phone, as ur daemon does on a computer
		_, ungate := gateUserDecPhone(ctx, t, phone.Core())
		defer ungate()
		// the phone approves its own request, so it asks for her face or fingerprint (DESIGN 16.6)
		(&userHumanWorld{phone: world.phone, owner: world.network.Owner(), person: face}).registerPresence(ctx, t)

		world.whileCardWaits(func() error {
			if rooms := len(world.enclaves.rooms.all()); rooms != 0 {
				return fmt.Errorf("%d rooms were made before the approval", rooms)
			}
			return nil
		})
		card, shown, room := world.getOnPhone(ctx, t, stack.Name, get)
		world.whileCardWaits(nil)
		world.takeCards(t, userImportAction)
		fields := review.Reference.Fields
		for _, value := range []string{fields.Source, commit, fields.Harness, userPolicyTee, enclaveWorldShape, "The import has a monthly budget of $20.00. Nothing while stopped.", "Synthetic text of " + userImportRoomDisclosure + "."} {
			if !strings.Contains(card.Text, value) {
				t.Errorf("Get's card doesn't say %q", value)
			}
		}
		if card.Refused != "" || t.Failed() {
			t.Fatalf("Get's card (%s) reads\n%s", card.Refused, card.Text)
		}
		// the page showed the setup as it went, a step at a time and never back; a short one may pass between two looks
		order, last := []string{"start", "fetch", "setup", "install", "snapshot"}, -1
		for _, step := range shown {
			at := slices.Index(order, step)
			if at <= last {
				t.Fatalf("the page showed the setup's steps %q", shown)
			}
			last = at
		}
		if !slices.Contains(shown, "start") || !slices.Contains(shown, "setup") {
			t.Errorf("while it was set up the page showed only %q", shown)
		}
		page := world.onPhone(t, stack.Name)
		if phases, log := userImportSetupLog(page); page.Phase != "ready" || page.Live == nil || !page.Live.Talk || !slices.Equal(phases, order[1:]) {
			t.Fatalf("stackpack's page reads %s, %+v:\n%s", page.Phase, page.Live, log)
		}
		if ran := world.ran(t, stack.Name, "setup"); ran != 0 {
			t.Errorf("a featured Get ran its repository's own setup %d times", ran)
		}
		closing.Screens().Showed("phone", "Get's card", card.Text)
		closing.Screens().Says("phone", "Get's card", fields.Source, commit, "$20.00")
		world.expectRoomEnds(closing, room)
		room.requireAnswers(ctx, t)

		// 4: the next one shows no notice and takes one tap
		_, getDocs := world.openOnPhone(t, docs.Name)
		// the broker makes the room and its answer is lost, so the phone asks again for the same one
		disturbed := run.Disturb(t, world.compute.World, 0, 1, userLostBrokerAnswer(1, "/v1/enclaves"))
		_, _, docsRoom := world.getOnPhone(ctx, t, docs.Name, getDocs)
		disturbed()
		world.takeCards(t, userImportAction)
		world.expectRoomEnds(closing, docsRoom)

		// Also: from her laptop, which knows what she read on the phone and has the phone approve
		for _, id := range []string{userImportRoomDisclosure, userImportRoomProviderText} {
			awaitPassiveVaultT3(t, ctx, "the desk to know what Dana read", func(context.Context) (bool, error) { return userImportNotice(t, world.desk.app, id).Covered, nil })
		}
		infraRoom := world.getMore(ctx, t, infra.Name, infra.Name)
		world.takeCards(t, userImportAction)
		world.expectRoomEnds(closing, infraRoom)
		infraRoom.requireAnswers(ctx, t)

		// the hosted side: a room's shape, provider and price, and of the import nothing
		record := world.enclaves.record(ctx, phone.Core().Identity().NetworkId, room.at())
		if record == nil || record.ShapeId != enclaveWorldShape || string(record.Provider) != sidecar.EnclaveProviderCathedral || record.PricePerHourNanoUsd <= 0 {
			t.Fatalf("the broker's row of the import: %+v", record)
		}
		for _, value := range []string{stack.Name, stack.Repo, commit} {
			if strings.Contains(string(room.room.body), value) {
				t.Errorf("the provider was told %q", value)
			}
		}
		world.finishClose(ctx, t, closing, room, docsRoom, infraRoom)
		run.Complete()
	})
}

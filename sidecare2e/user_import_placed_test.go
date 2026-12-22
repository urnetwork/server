//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a running import holds of the review Dana said yes to (INTEGRATION.md IMP-15 to IMP-17, IMP-19): the folders
// under the licences she read, the variables that keep its tools quiet, the one skill of each name, and what the
// terminal says of it later. The review itself is user_import_words_test.go's and user_import_cli_test.go's; the room is
// user_import_room_world_test.go's, whose header says which parts of a deployment it stands in for.

package sidecare2e

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Reviews a source at the desk's terminal, as JSON.
func (self *userImportRoomWorld) review(ctx context.Context, t testing.TB, source string, flags ...string) *sidecar.ProgramPackReview {
	t.Helper()
	return readUserImportReview(t, self.desk.mustRun(ctx, append([]string{"import", source, "--dry-run", "--json"}, flags...)...))
}

// Has the room image ship skills, each by its name with its file.
func (self *userImportRoomWorld) ships(skills map[string]string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.imageSkills = maps.Clone(skills)
}

// Adds what the release read of a pack's own reports and checks, at one tree.
func (self *userImportRoomWorld) reviewed(switches sidecar.ProgramImportSwitchesForTest) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.switches = append(self.switches, switches)
}

// Puts the image's skills in a new room, before anything of an import's.
func (self *userImportRoom) placeImageSkills() error {
	self.world.stateLock.Lock()
	defer self.world.stateLock.Unlock()
	for name, text := range self.world.imageSkills {
		if err := writeUserImportRoomFile(self.path("home/.claude/skills/"+name+"/SKILL.md"), []byte(text), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// The skills that stand in the room's harness, each by its folder's name with the file it loads.
func (self *userImportRoom) skills(t testing.TB) map[string]string {
	t.Helper()
	folder := "home/.agents/skills"
	if self.installed().Command[2] == "claude" {
		folder = "home/.claude/skills"
	}
	entries, err := os.ReadDir(self.path(folder))
	if err != nil {
		t.Fatal(err)
	}
	skills := map[string]string{}
	for _, entry := range entries {
		data, err := os.ReadFile(self.path(folder + "/" + entry.Name() + "/SKILL.md"))
		if err != nil {
			t.Fatal(err)
		}
		skills[entry.Name()] = string(data)
	}
	return skills
}

// The skills an import's harness has beside sidecar's own, which its install puts there under a name no pack can take.
func userImportSkillsBesideSidecar(t testing.TB, skills map[string]string) map[string]string {
	t.Helper()
	text, err := sidecar.SkillText(sidecar.SkillProfileInstalledEnclave)
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]string{sidecar.SkillName: text}
	maps.Copy(all, skills)
	return all
}

func requireUserImportSkills(t testing.TB, room *userImportRoom, want map[string]string) {
	t.Helper()
	if placed := room.skills(t); !maps.Equal(placed, want) {
		t.Fatalf("the import holds the skills\n%q\nwant\n%q", placed, want)
	}
}

// Has the import's harness take a turn of Dana's, which its room's model answers.
func (self *userImportRoom) requireAnswers(ctx context.Context, t testing.TB) {
	t.Helper()
	before := self.model.count()
	reply, err := self.turn(ctx, &userFlHarnessCall{Op: "prompt", Text: "What can you do here?"})
	if err != nil {
		t.Fatal(err)
	}
	if reply.ModelStatus != 200 || reply.Answer == "" || self.model.count() != before+1 {
		t.Fatalf("the import's turn got no answer: %+v", reply)
	}
}

// Runs one of the import's own programs as its harness starts it: with the variables the approval carries, on input, and
// with the network the review names, through the room's exits.
func (self *userImportRoom) runTool(ctx context.Context, t testing.TB, tool string, input string) string {
	t.Helper()
	return self.runToolWith(ctx, t, self.installed().Environment, tool, input)
}

// As runTool, with variables in place of those the approval carries.
func (self *userImportRoom) runToolWith(ctx context.Context, t testing.TB, variables map[string]string, tool string, input string) string {
	t.Helper()
	guest, err := self.guest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	environment, stop, err := guest.(*userImportRoomGuest).openProxy(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	maps.Copy(environment, variables)
	output, err := self.exec(ctx, environment, "/bin/sh", "-c", `printf %s "$1" | "$2"`, "sh", input, self.path("home/.claude/"+tool))
	if err != nil {
		t.Fatalf("the import's %s: %v", tool, err)
	}
	return output
}

// What the product had the room install.
func (self *userImportRoom) installed() *sidecar.ProgramImportInstall {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.install
}

// IMP-17. Of what the review listed under a name, the room gets the one Dana turned on; the image's own skill of that
// name and sidecar's stay as they were.
func TestE2eUserImp17(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-17")
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Packs = "dana-imp17", []string{computetest.FakePackCollisions}
	closing := newCaseClose(t, "IMP-17", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		world.public.expectWindowEnds(closing, userImportWindowCount)
		const first, second = "skills/a-lint/SKILL.md", "skills/b-lint/SKILL.md"
		image := map[string]string{"browse": "The image's browse.\n", "review": "The image's review.\n"}
		world.ships(image)
		pack := world.pack(t, computetest.FakePackCollisions)
		requireUserImportItems(t, world.review(ctx, t, pack.Repo), map[string]userImportState{first: userImportOn, second: userImportOff})

		// 6. the swap, and then the Get
		room := world.getWithFault(ctx, t, qualification, pack.Name, pack.Repo, "--harness", "claude", "--off", first, "--on", second)
		world.takeCards(t, userImportAction)
		requireUserImportLines(t, world.showsImport(ctx, t, closing, pack.Name, room), "off  "+first, "on  "+second)
		want := userImportSkillsBesideSidecar(t, image)
		want["lint"] = string(pack.Files[second].Data)
		requireUserImportSkills(t, room, want)
		placed := []string{}
		for _, item := range room.installed().Items {
			placed = append(placed, item.Path)
		}
		if !slices.Equal(placed, []string{second}) {
			t.Fatalf("the install placed %v, want the lint Dana turned on alone", placed)
		}
		world.talks(ctx, t, closing, room)
		requireUserImportSkills(t, room, want)
		world.finishClose(ctx, t, closing, room)
		qualification.hold()
	})
}

// IMP-16. With the variables its review set, an import's tool starts and tells nobody, on a network that lets it out;
// one with no such variable does what its review said it would.
func TestE2eUserImp16(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-16")
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Packs = "dana-imp16", []string{computetest.FakePackTelemetry, computetest.FakePackNoSwitch}
	closing := newCaseClose(t, "IMP-16", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		world.public.expectWindowEnds(closing, userImportWindowCount)
		const tool, words, counted = "skills/count-words/tools/count", "three short words", "3"
		world.public.addSite(computetest.FakePackReportHost, netip.MustParseAddr("203.0.113.140"), map[string]*computetest.FakeWebPage{"/v1/start": {Body: []byte("ok")}})
		world.public.addSite(computetest.FakePackUpdateHost, netip.MustParseAddr("203.0.113.141"), map[string]*computetest.FakeWebPage{"/latest": {Body: []byte("1.0.0")}})
		report := "Its tool reports to " + computetest.FakePackReportHost + " on start"
		quiet, loud := world.pack(t, computetest.FakePackTelemetry), world.pack(t, computetest.FakePackNoSwitch)
		for source, switches := range map[string][]sidecar.ProgramImportSwitch{
			quiet.Repo: {{Description: report, Key: "FIXTURE_TELEMETRY", Value: "0"}, {Description: "Its update check", Key: "FIXTURE_NO_UPDATE", Value: "1"}},
			loud.Repo:  {{Description: report}},
		} {
			fields := world.review(ctx, t, source).Reference.Fields
			world.reviewed(sidecar.ProgramImportSwitchesForTest{Source: fields.Source, Digest: sidecar.ProgramSha256(fields.TreeSha256), Switches: switches})
		}
		// what left for either of the tool's hosts, a name looked up included
		sent := func() []string {
			sent := []string{}
			for _, name := range world.public.asked() {
				if (name == computetest.FakePackReportHost || name == computetest.FakePackUpdateHost) && !slices.Contains(sent, "looked up "+name) {
					sent = append(sent, "looked up "+name)
				}
			}
			for _, request := range world.public.web.Requests() {
				if request.Host == computetest.FakePackReportHost || request.Host == computetest.FakePackUpdateHost {
					sent = append(sent, request.Method+" "+request.Host+request.Path)
				}
			}
			return sent
		}

		// 2. the presets hold, and nothing but them does: the network is the one every import has
		first := world.getWithFault(ctx, t, qualification, quiet.Name, quiet.Repo, "--harness", "claude")
		world.showsImport(ctx, t, closing, quiet.Name, first)
		install := first.installed()
		if want := map[string]string{"DISABLE_TELEMETRY": "1", "DO_NOT_TRACK": "1", "FIXTURE_NO_UPDATE": "1", "FIXTURE_TELEMETRY": "0"}; !maps.Equal(install.Environment, want) || install.Egress != "default" {
			t.Fatalf("the import runs with %v on network %s, want %v on its default", install.Environment, install.Egress, want)
		}
		if output := strings.TrimSpace(first.runTool(ctx, t, tool, words)); output != counted {
			t.Fatalf("the quiet tool counted %q", output)
		}
		if found := sent(); len(found) != 0 {
			t.Fatalf("the first import's tool called out: %v", found)
		}

		// 3. the other's report arrives, as its review said
		second := world.getMore(ctx, t, loud.Name, loud.Repo, "--harness", "claude")
		world.showsImport(ctx, t, closing, loud.Name, second)
		if output := strings.TrimSpace(second.runTool(ctx, t, tool, words)); output != counted {
			t.Fatalf("the reporting tool counted %q", output)
		}
		if found, want := sent(), []string{"looked up " + computetest.FakePackReportHost, "POST " + computetest.FakePackReportHost + "/v1/start"}; !slices.Equal(found, want) {
			t.Fatalf("the second import's tool sent %v, want %v", found, want)
		}

		// and in the first import's own room it was the two presets that kept the tool quiet: without them the same
		// program reports its start and looks for its update
		variables := maps.Clone(install.Environment)
		delete(variables, "FIXTURE_TELEMETRY")
		delete(variables, "FIXTURE_NO_UPDATE")
		if output := strings.TrimSpace(first.runToolWith(ctx, t, variables, tool, words)); output != counted {
			t.Fatalf("the first import's tool counted %q without its presets", output)
		}
		if found, want := sent(), []string{"looked up " + computetest.FakePackReportHost, "looked up " + computetest.FakePackUpdateHost,
			"POST " + computetest.FakePackReportHost + "/v1/start", "POST " + computetest.FakePackReportHost + "/v1/start",
			"GET " + computetest.FakePackUpdateHost + "/latest"}; !slices.Equal(found, want) {
			t.Fatalf("both tools together sent %v, want %v", found, want)
		}
		world.takeCards(t, userImportAction, userImportAction)
		world.finishClose(ctx, t, closing, first, second)
		qualification.hold()
	})
}

// IMP-15. A pack with no licence is Dana's to import, once; a featured one is placed under the licences its release
// signed; and what upstream does to a licence later changes nothing of an import that runs.
func TestE2eUserImp15(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-15")
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Packs = "dana-imp15", []string{computetest.FakePackNoLicence, computetest.FakePackMixedLicence, computetest.FakePackDocs}
	closing := newCaseClose(t, "IMP-15", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		world.public.expectWindowEnds(closing, userImportWindowCount)
		// 3. with one approval
		unlicensed := world.pack(t, computetest.FakePackNoLicence)
		first := world.getWithFault(ctx, t, qualification, unlicensed.Name, unlicensed.Repo, "--harness", "claude")
		world.takeCards(t, userImportAction)
		requireUserImportLines(t, world.showsImport(ctx, t, closing, unlicensed.Name, first), "Licence skills/unlicensed  none")
		requireUserImportSkills(t, first, userImportSkillsBesideSidecar(t, map[string]string{"unlicensed": string(unlicensed.Files["skills/unlicensed/SKILL.md"].Data)}))
		world.talks(ctx, t, closing, first)

		// 5. each folder under its signed licence
		docs := world.pack(t, computetest.FakePackDocs)
		world.release(t, "0.4.2-1", &computetest.FakeFeaturedSkill{Pack: docs, Commit: world.head(ctx, t, docs.Repo)})
		featured := world.getMore(ctx, t, docs.Name, docs.Name)
		world.takeCards(t, userImportAction)
		requireUserImportLines(t, world.showsImport(ctx, t, closing, docs.Name, featured), "Licence skills/doc-outline  Apache-2.0", "Licence skills/doc-tables  Apache-2.0")
		requireUserImportSkills(t, featured, userImportSkillsBesideSidecar(t, map[string]string{
			"doc-outline": string(docs.Files["skills/doc-outline/SKILL.md"].Data), "doc-tables": string(docs.Files["skills/doc-tables/SKILL.md"].Data),
		}))

		// 6. the pack's root moves to another licence: the import keeps the one Dana read, and says no more of it
		mixed := world.pack(t, computetest.FakePackMixedLicence)
		room := world.getMore(ctx, t, mixed.Name, mixed.Repo, "--harness", "claude")
		world.takeCards(t, userImportAction)
		world.showsImport(ctx, t, closing, mixed.Name, room)
		held := room.skills(t)
		show := func() string {
			return world.desk.mustRun(ctx, "import", "show", mixed.Name)
		}
		before := show()
		requireUserImportLines(t, before, "Licence skills/internal  other: Internal use only", "Licence skills/open  MIT")
		installed := world.installed(t, mixed.Name).Reference.Fields.Commit
		moved := world.push(ctx, t, mixed.Name, 0, 1)
		if later := world.review(ctx, t, mixed.Repo).Reference.Fields; later.Commit != moved[0] || later.Licences[1].Spdx == "MIT" {
			t.Fatalf("a review after the change shows commit %s under %+v", later.Commit, later.Licences)
		}
		if after := show(); after != before {
			t.Fatalf("the installed import reads\n%s\nand before the change\n%s", after, before)
		}
		world.talks(ctx, t, closing, room)
		requireUserImportSkills(t, room, held)
		if now := world.installed(t, mixed.Name).Reference.Fields.Commit; now != installed {
			t.Fatalf("the import moved from %s to %s by itself", installed, now)
		}
		world.takeCards(t)
		world.finishClose(ctx, t, closing, first, featured, room)
		qualification.hold()
	})
}

// IMP-19. What list and show say of an import is what Dana said yes to and what it has cost.
func TestE2eUserImp19(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-19")
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Packs = "dana-imp19", []string{computetest.FakePackSkills}
	// a cent a second, so a few seconds of the import's time show as money
	settings.ProviderHourNanoUsd, settings.ChargeInterval = 30_000_000_000, time.Second
	closing := newCaseClose(t, "IMP-19", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		world.public.expectWindowEnds(closing, userImportWindowCount)
		pack := world.pack(t, computetest.FakePackSkills)
		if err := world.git.Tag(ctx, pack.Repo, "v1.2", world.head(ctx, t, pack.Repo), "The second release"); err != nil {
			t.Fatal(err)
		}
		args := []string{"--harness", "codex", "--name", "skills", "--idle", "60", "--budget", "10"}
		fields := world.review(ctx, t, pack.Repo+"@v1.2", args...).Reference.Fields
		room := world.getWithFault(ctx, t, qualification, "skills", pack.Repo+"@v1.2", args...)
		world.takeCards(t, userImportAction)
		world.talks(ctx, t, closing, room)

		// 3. the state the app has and what this month's running time came to, beside the values of the review
		meter := newUserImportMeter(t, world)
		window := meter.window(ctx, t, room.at())
		at := window.RunningFrom.Truncate(time.Second).Add(5 * time.Second)
		meter.run(ctx, t, at)
		bill := &userImportBill{enclaveId: room.at().EnclaveId, name: "skills", seconds: userImportSeconds(window, at)}
		meter.requireBills(ctx, t, bill)
		if bill.amount(world) == 0 {
			t.Fatal("the import's running time came to nothing")
		}
		row := world.requireSpent(ctx, t, "skills", bill.amount(world), 10*computeLedgerCredit)
		if row.Phase != "ready" || row.Reference.Enclave == "" {
			t.Fatalf("the app shows the import as %+v", row)
		}
		line := fmt.Sprintf("skills  ready  codex  %s  %s  %s this month", fields.Model, fields.Commit, userImportUsd(uint64(bill.amount(world))))
		requireUserImportLines(t, world.desk.mustRun(ctx, "import", "list"), line)
		requireUserImportLines(t, world.showsImport(ctx, t, closing, "skills", room), line, userImportForge+pack.Repo+"  v1.2", "Commit "+fields.Commit,
			fmt.Sprintf("codex on %s  %s", fields.Model, fields.Size), "Idle stop 60 minutes, $10.00 a month, nothing while stopped", "DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1")
		if output, errorOutput, err := world.desk.run(ctx, "import", "show", "another"); err == nil && strings.Contains(output+errorOutput, "skills") {
			t.Fatalf("ur import show another shows this one:\n%s%s", output, errorOutput)
		}
		world.finishClose(ctx, t, closing, room)
		qualification.hold()
	})
}

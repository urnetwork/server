//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a review says before anything is imported (INTEGRATION.md IMP-15 to IMP-17): each folder's licence, what a pack
// reports and what turns it off, whose name a skill has, and what an import can't set. Dana reads each at her terminal
// and in the desktop app, from the real git host's answers, through the daemon and the exits.

package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const userImportNoLicence = "No licence: the author hasn't given others the right to use or copy this code. Import only if you have their permission."

// Dana reads a source's review at her terminal, and each of lines stands on it whole.
func (self *userImportDesk) reads(ctx context.Context, t testing.TB, source string, flags []string, lines ...string) string {
	t.Helper()
	text := self.desk.mustRun(ctx, append([]string{"import", source, "--dry-run"}, flags...)...)
	self.shows("the review of "+source, text, lines...)
	requireUserImportLines(t, text, lines...)
	return text
}

// Requires each of lines to stand whole in text.
func requireUserImportLines(t testing.TB, text string, lines ...string) {
	t.Helper()
	shown := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for _, line := range lines {
		if !slices.Contains(shown, line) {
			t.Fatalf("no line reads %q:\n%s", line, text)
		}
	}
}

// Fails unless `ur import` is refused with want and names nothing else the caller gave it.
func (self *userImportDesk) refuses(ctx context.Context, t testing.TB, want string, secret string, args ...string) {
	t.Helper()
	output, errorOutput, err := self.desk.run(ctx, append([]string{"import"}, args...)...)
	if err == nil || output != "" || !strings.Contains(errorOutput, want) || secret != "" && strings.Contains(errorOutput, secret) {
		t.Fatalf("ur import %q answered %v, want a refusal saying %q\n%s%s", args, err, want, output, errorOutput)
	}
	if want != "" {
		self.shows("a refused import", errorOutput, want)
	}
}

// Import from a link in the desktop app shows the review the terminal shows.
func (self *userImportDesk) requireAppShowsTheSame(ctx context.Context, t testing.TB, source string) {
	t.Helper()
	request, err := json.Marshal(&sidecar.ProgramPackRequest{Input: source})
	if err != nil {
		t.Fatal(err)
	}
	shown, err := self.desk.app.Programs().Detect(string(request))
	if err != nil {
		t.Fatalf("detect %s in the app: %v", source, err)
	}
	app, terminal := readUserImportReview(t, shown), self.review(ctx, t, source)
	if len(app.Items) == 0 || !slices.Equal(app.Items, terminal.Items) || !slices.Equal(app.Notices, terminal.Notices) ||
		app.Reference.Name != terminal.Reference.Name || app.Reference.Fields.Source != terminal.Reference.Fields.Source {
		t.Fatalf("the app reviews %s as\n%s\nand the terminal as %+v", source, shown, terminal)
	}
}

// IMP-17. No import takes a featured name, a near one says what it isn't, and of two skills with one name the review
// says which is on and why; the source stands whole on each.
func TestE2eUserImp17Review(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-17")
	settings := &userImportWorldSettings{Name: "dana-imp17", Featured: []string{computetest.FakePackStack},
		Packs: []string{computetest.FakePackStack, computetest.FakePackLookAlike, computetest.FakePackCollisions, computetest.FakePackHomoglyph}}
	runUserImportDesk(t, "IMP-17", settings, func(ctx context.Context, t testing.TB, desk *userImportDesk) {
		// 1. the look-alike
		const lookAlike = "stackpak-improved/stackpack"
		text := desk.reads(ctx, t, lookAlike, nil, "This isn't the featured stackpack: it comes from "+lookAlike+".")
		if !strings.Contains(text, userImportForge+lookAlike+"  ") || strings.HasPrefix(text, "stackpack  ") {
			t.Fatalf("the look-alike's review shortens its source or takes the name:\n%s", text)
		}
		desk.requireAppShowsTheSame(ctx, t, lookAlike)

		// 2. its name is the featured one's
		desk.refuses(ctx, t, "This name is reserved for the featured skill: stackpack", "", lookAlike, "--name", "stackpack")

		// and a name within two edits of it is warned of, whatever the pack is, as one further off is not
		const collisions, first, second = "fixtures/collisions", "skills/a-lint/SKILL.md", "skills/b-lint/SKILL.md"
		const near = "This isn't the featured stackpack: it comes from " + collisions + "."
		for _, name := range []string{"stackpak", "stackpa"} {
			desk.reads(ctx, t, collisions, []string{"--name", name}, near)
		}
		if text := desk.reads(ctx, t, collisions, []string{"--name", "stackp"}); strings.Contains(text, "This isn't the featured") {
			t.Fatalf("a name three edits from stackpack is taken for it:\n%s", text)
		}

		// 3. which the bare name gets, at its pin
		text = desk.reads(ctx, t, "stackpack", nil, "Commit "+desk.commits[computetest.FakePackStack])
		if !strings.HasPrefix(text, "stackpack  ") || !strings.Contains(text, userImportForge+"stackpack/stackpack  ") || strings.Contains(text, "This isn't the featured") {
			t.Fatalf("the featured skill's review:\n%s", text)
		}

		// 4. each collision with why
		desk.reads(ctx, t, collisions, nil,
			"on  skill  lint  "+first,
			"off  skill  lint  "+second+"  2 skills are named lint: the one in skills/a-lint is on.",
			"off  skill  sidecar-deploy  skills/sidecar-deploy/SKILL.md  Never placed: it would shadow sidecar's own skills.",
			"off  skill  review  skills/review/SKILL.md  The image's own review skill keeps this name.")
		review := desk.review(ctx, t, collisions)
		requireUserImportItems(t, review, map[string]userImportState{
			first: userImportOn, second: userImportOff, "skills/sidecar-deploy/SKILL.md": userImportDropped, "skills/review/SKILL.md": userImportDropped,
		})
		desk.requireAppShowsTheSame(ctx, t, collisions)

		// 5. a letter that only looks like review's, and a site's skill that names itself otherwise
		desk.reads(ctx, t, "fixtures/homoglyph", nil,
			`off  skill  r\u0435view  skills/look-alike/SKILL.md  Refused: a skill's name holds only a to z, 0 to 9 and hyphens.`)
		const site = "https://skills.example"
		desk.serveFiles("skills.example", "203.0.113.131")
		if _, err := desk.files.PutSkills(site, &computetest.FakeSiteSkill{Name: "folding", Files: userImportSkillFiles("folding")},
			&computetest.FakeSiteSkill{Name: "paper", Files: userImportSkillFiles("pocket")}); err != nil {
			t.Fatal(err)
		}
		text = desk.reads(ctx, t, site, nil)
		if !strings.Contains(text, "Refused: the site lists this skill as paper, and its own file names it pocket.") {
			t.Fatalf("the site's mismatched skill is not refused by name:\n%s", text)
		}

		// 6. the swap turns the name's folder over, and nothing turns a dropped one on
		swapped := desk.review(ctx, t, collisions, "--off", first, "--on", second)
		requireUserImportItems(t, swapped, map[string]userImportState{first: userImportOff, second: userImportOn})
		for _, dropped := range []string{"skills/sidecar-deploy/SKILL.md", "skills/review/SKILL.md"} {
			desk.refuses(ctx, t, "", "", collisions, "--on", dropped, "--dry-run")
		}
		desk.requireNothingFiled(ctx, t)
		desk.requireRequests(t, 0)
		qualification.interrupt(func() { desk.cutsOff(ctx, t, collisions) })
		desk.requireStaysHome(computetest.FakePackLookAlike, computetest.FakePackCollisions, computetest.FakePackHomoglyph)
		qualification.hold()
	})
}

// One skill's folder, for a site's index.
func userImportSkillFiles(name string) computetest.FakePackFiles {
	return computetest.FakePackFiles{"SKILL.md": {Data: []byte("---\nname: " + name + "\ndescription: Folds a page.\n---\n\n" + userImportSkillText + "\n")}}
}

// IMP-16. The review names what a tool reports and the variables that stop it, says where none is known, and takes no
// variable that could change where the harness goes or what it loads. The card Dana answers has each name with its value.
func TestE2eUserImp16Review(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-16")
	settings := &userImportWorldSettings{Name: "dana-imp16", Packs: []string{computetest.FakePackTelemetry, computetest.FakePackNoSwitch}}
	runUserImportDesk(t, "IMP-16", settings, func(ctx context.Context, t testing.TB, desk *userImportDesk) {
		// what the test release read of each tool, at the tree Dana is offered
		const known, unknown = "fixtures/telemetry", "fixtures/telemetry-no-switch"
		report := "Its tool reports to " + computetest.FakePackReportHost + " on start"
		desk.readBefore(ctx, t, known, sidecar.ProgramImportSwitch{Description: report, Key: "FIXTURE_TELEMETRY", Value: "0"},
			sidecar.ProgramImportSwitch{Description: "Its update check", Key: "FIXTURE_NO_UPDATE", Value: "1"})
		desk.readBefore(ctx, t, unknown, sidecar.ProgramImportSwitch{Description: report})

		// 1, 3. the known switches are set beside the two every import has, and the other pack says it has none
		presets := []string{"DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1"}
		desk.reads(ctx, t, known, nil, append(slices.Clone(presets), "FIXTURE_NO_UPDATE=1", "FIXTURE_TELEMETRY=0",
			report+" disabled by FIXTURE_TELEMETRY=0.", "Its update check disabled by FIXTURE_NO_UPDATE=1.")...)
		text := desk.reads(ctx, t, unknown, nil, append(slices.Clone(presets), report+". No known way to turn this off.")...)
		if strings.Contains(text, "FIXTURE_") {
			t.Fatalf("the second pack's review names a switch nobody read:\n%s", text)
		}

		// 4. each refused variable by its name, its value never repeated
		const hidden = "https://x.test"
		for _, name := range []string{"ANTHROPIC_BASE_URL", "NODE_OPTIONS", "LD_PRELOAD", "GITHUB_TOKEN", "HTTPS_PROXY", "PATH", "DISABLE_AUTOUPDATER", "fixture_color"} {
			desk.refuses(ctx, t, ": "+name, hidden, known, "--env", name+"="+hidden)
		}
		long := strings.Repeat("w", 257)
		desk.refuses(ctx, t, ": FIXTURE_COLOR", long, known, "--env", "FIXTURE_COLOR="+long)
		desk.refuses(ctx, t, ": FIXTURE_TELEMETRY", "", known, "--env", "FIXTURE_TELEMETRY=1")
		desk.reads(ctx, t, known, []string{"--env", "FIXTURE_COLOR=" + long[1:]}, "FIXTURE_COLOR="+long[1:])
		desk.requireRequests(t, 0)

		// 5. the card, which Dana declines here
		values := []string{}
		for index, pair := range []string{"DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1", "FIXTURE_COLOR=blue", "FIXTURE_NO_UPDATE=1", "FIXTURE_TELEMETRY=0"} {
			values = append(values, userImportEnvFields(index, pair)...)
		}
		desk.declinesImport(ctx, t, []string{known, "--env", "FIXTURE_COLOR=blue"}, values...)
		qualification.interrupt(func() { desk.cutsOff(ctx, t, unknown) })
		desk.requireStaysHome(computetest.FakePackTelemetry, computetest.FakePackNoSwitch)
		qualification.hold()
	})
}

// IMP-15. The review lists each folder that is on under its own licence, with the credit one asks for and what none at
// all means; the card Dana answers carries them, and a featured skill whose folder isn't under its reviewed licence is
// refused before anything of it is placed.
func TestE2eUserImp15Review(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-15")
	settings := &userImportWorldSettings{Name: "dana-imp15", Featured: []string{computetest.FakePackDocs},
		Packs: []string{computetest.FakePackMixedLicence, computetest.FakePackShareAlike, computetest.FakePackNoLicence, computetest.FakePackDocs}}
	runUserImportDesk(t, "IMP-15", settings, func(ctx context.Context, t testing.TB, desk *userImportDesk) {
		// 1. each folder's own, the internal one by its first line
		const mixed, internal = "fixtures/mixed-licence", "Licence skills/internal  other: Internal use only"
		desk.reads(ctx, t, mixed, nil, "Licence skills/open  MIT", internal)
		if text := desk.reads(ctx, t, mixed, []string{"--off", "skills/internal/SKILL.md"}, "Licence skills/open  MIT"); strings.Contains(text, internal) {
			t.Fatalf("the review lists the licence of a folder that is off:\n%s", text)
		}

		// 2. the credit
		desk.reads(ctx, t, "fixtures/share-alike", nil, "Licence skills/share  CC-BY-SA-4.0",
			"skills/share: CC-BY-SA-4.0 asks for credit, and that changes stay under the same licence. Credit: By the fixture's authors.")

		// 5. docskills under the licences the release signed, then from a release that signed another
		desk.reads(ctx, t, "docskills", nil, "Licence skills/doc-outline  Apache-2.0", "Licence skills/doc-tables  Apache-2.0")
		mismatched := desk.pinned(computetest.FakePackDocs)
		mismatched.Licences = map[string]string{"skills/doc-tables": "MIT"}
		desk.feature(t, mismatched)
		desk.refuses(ctx, t, "skills/doc-tables: This folder's licence isn't the one this skill was reviewed with.", "", "docskills")
		desk.requireRequests(t, 0)

		// 3. no licence at all, on the review and with the licences the approval seals
		desk.reads(ctx, t, "fixtures/no-licence", nil, "Licence skills/unlicensed  none", "skills/unlicensed: "+userImportNoLicence)
		desk.declinesImport(ctx, t, []string{"fixtures/no-licence"},
			"sealed_detail.import.licences[0].path: skills/unlicensed", "sealed_detail.import.licences[0].spdx: none")
		qualification.interrupt(func() { desk.cutsOff(ctx, t, mixed) })
		desk.requireStaysHome(computetest.FakePackMixedLicence, computetest.FakePackShareAlike, computetest.FakePackNoLicence)
		qualification.hold()
	})
}

// The two fields the phone shows of one variable.
func userImportEnvFields(index int, pair string) []string {
	name, value, _ := strings.Cut(pair, "=")
	field := "sealed_detail.import.env[" + string(rune('0'+index)) + "]"
	return []string{field + ".name: " + name, field + ".value: " + value}
}

// Gives the provider what the release read of a source's telemetry, at the tree its review has.
func (self *userImportDesk) readBefore(ctx context.Context, t testing.TB, source string, switches ...sidecar.ProgramImportSwitch) {
	t.Helper()
	fields := self.review(ctx, t, source).Reference.Fields
	self.provider.reviewed(sidecar.ProgramImportSwitchesForTest{Source: fields.Source, Digest: sidecar.ProgramSha256(fields.TreeSha256), Switches: switches})
}

// Dana's terminal goes away at the first question of a source's import: nothing is filed, and nothing asks her later.
func (self *userImportDesk) cutsOff(ctx context.Context, t testing.TB, source string) {
	t.Helper()
	before := len(self.provider.requests())
	terminal := openUserImportTerminal(ctx, t, self.desk.cli, "import", source)
	terminal.expectAny("or anything else for Not now: ", " into its own enclave? [y/N] ")
	terminal.kill()
	self.requireRequests(t, before)
	self.requireNothingFiled(ctx, t)
}

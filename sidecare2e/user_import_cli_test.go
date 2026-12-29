//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The import at Dana's terminal (INTEGRATION.md IMP-18 and IMP-19): what ur install and ur setup offer beside her
// harnesses, and ur import, whose every act is a person's. The commands are the stock ur on terminals of their own.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/creack/pty"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userImportKeyUp    = "\x1b[A"
	userImportKeyDown  = "\x1b[B"
	userImportKeySpace = " "
	userImportKeyEnter = "\r"
	userImportKeyEsc   = "\x1b"
	userImportKeyLeave = "\x04"

	userImportChecklistHint = "↑↓ move · Space check · Enter go on · Esc cancel"
	userImportChecklistPart = "Featured skills, each in its own enclave"
	userImportNothing       = "Nothing set up; nothing written."
)

// One row of ur install's checklist as it is drawn.
type userImportRow struct {
	label   string
	focused bool
	checked bool
}

// Reads the checklist's next drawing: the harnesses, then the featured skills under their heading.
func readUserImportChecklist(terminal *userToolTerminal) (harnesses, featured []userImportRow) {
	terminal.t.Helper()
	drawn := terminal.expect(userImportChecklistHint)
	drawn = drawn[strings.LastIndex(drawn, "\x1b[2J")+len("\x1b[2J"):]
	rows := &harnesses
	for line := range strings.Lines(drawn) {
		line = strings.TrimRight(line, "\r\n")
		if line == userImportChecklistPart {
			rows = &featured
			continue
		}
		if lead, label, found := strings.Cut(line, "] "); found && len(lead) == len("> [x") {
			*rows = append(*rows, userImportRow{label: label, focused: lead[0] == '>', checked: lead[3] == 'x'})
		}
	}
	return harnesses, featured
}

// What the checklist says of each featured skill: its category, name, price and one line.
func userImportLabels(cards []sidecar.ProgramImportCard) []string {
	labels := []string{}
	for _, card := range cards {
		labels = append(labels, fmt.Sprintf("%s · %s · %s/hour · %s", card.Skill.Category, card.Skill.Name, userImportPrice(card.PricePerHour), card.Skill.Summary))
	}
	return labels
}

// IMP-18. Under the harnesses, the release's featured skills, none checked. What Dana picks joins the one preview, and
// her one yes writes the files and files one kind 19 for each import, all waiting on her phone together.
func TestE2eUserImp18(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-18")
	kit := requireUserImportReleaseUr(t)
	runUserImportDesk(t, "IMP-18", &userImportWorldSettings{Name: "dana-imp18", Packs: userImportFeatured}, func(ctx context.Context, t testing.TB, desk *userImportDesk) {
		skills := []*computetest.FakeFeaturedSkill{}
		for _, name := range userImportFeatured {
			skills = append(skills, desk.pinned(name))
		}
		desk.takeReleaseUr(t, kit, desk.feature(t, skills...))
		if err := desk.desk.daemon.RegisterMethod(userFlSettings(desk.desk.core)); err != nil {
			t.Fatal(err)
		}
		cards := desk.featuredCards(ctx, t)
		// by category, in the order of every panel (DESIGN-COMPUTE §43.14), which the fixtures are named in
		slices.SortFunc(cards, func(a, b sidecar.ProgramImportCard) int {
			return slices.Index(userImportFeatured, a.Skill.Name) - slices.Index(userImportFeatured, b.Skill.Name)
		})
		labels := userImportLabels(cards)
		const question = "Write these changes to 2 harnesses' files and import 2 featured skills? [y/N] "
		// the picks: the two harnesses she runs, and the first two of the featured three
		const picks = 2
		picked := []*sidecar.ProgramPackReview{}
		for _, card := range cards[:picks] {
			picked = append(picked, desk.review(ctx, t, card.Skill.Name))
		}

		dana := newUserFlHarnessHome(t, desk.desk.cli.withKeys().freshHome(t), "claude", "codex")
		before := dana.files(t)
		untouched := func(when string) {
			t.Helper()
			dana.requireUnchanged(t, before, when)
			desk.requireRequests(t, 0)
			desk.requireNothingFiled(ctx, t)
		}
		// 1. the section under the harnesses, by category, every row unchecked
		open := func(command string) (*userToolTerminal, []userImportRow, int) {
			t.Helper()
			terminal := openUserImportTerminal(ctx, t, dana.userGatewayCli, command)
			if command == "setup" {
				terminal.expect("Step 2 of 2: ur install\n")
			}
			harnesses, featured := readUserImportChecklist(terminal)
			shown := []string{}
			for _, row := range featured {
				shown = append(shown, row.label)
				if row.checked || row.focused {
					t.Fatalf("ur %s opens with %+v", command, featured)
				}
			}
			// her home also keeps the settings of a harness that is gone, which only she can pick
			if len(harnesses) != 3 || !harnesses[0].focused || !harnesses[0].checked || !strings.HasPrefix(harnesses[0].label, "claude ") ||
				!harnesses[1].checked || !strings.HasPrefix(harnesses[1].label, "codex ") ||
				harnesses[2].checked || !strings.Contains(harnesses[2].label, " · config only: ") {
				t.Fatalf("ur %s finds the harnesses %+v", command, harnesses)
			}
			if !slices.Equal(shown, labels) {
				t.Fatalf("ur %s lists\n%s\nwant\n%s", command, strings.Join(shown, "\n"), strings.Join(labels, "\n"))
			}
			return terminal, append(harnesses, featured...), len(harnesses)
		}
		leave := func(terminal *userToolTerminal, when string) {
			t.Helper()
			terminal.press(userImportKeyEsc)
			if text, err := terminal.wait(); err != nil || !strings.Contains(text, userImportNothing) {
				t.Fatalf("%s: %v\n%s", when, err, text)
			}
			untouched(when)
		}
		// 2. each key does its one thing to the row it is on, and any other key nothing
		pick := func(terminal *userToolTerminal, rows []userImportRow, first int) {
			t.Helper()
			at := 0
			press := func(key string, change func(rows []userImportRow)) {
				t.Helper()
				want := slices.Clone(rows)
				change(want)
				terminal.press(key)
				harnesses, featured := readUserImportChecklist(terminal)
				if rows = append(harnesses, featured...); !slices.Equal(rows, want) {
					t.Fatalf("the key %q leaves %+v, want %+v", key, rows, want)
				}
			}
			move := func(key string, to int) {
				t.Helper()
				press(key, func(rows []userImportRow) { rows[at].focused, rows[to].focused = false, true })
				at = to
			}
			space := func() {
				t.Helper()
				press(userImportKeySpace, func(rows []userImportRow) { rows[at].checked = !rows[at].checked })
			}
			for {
				if first <= at && at < first+picks {
					space()
				}
				if at == len(rows)-1 {
					break
				}
				move(userImportKeyDown, at+1)
			}
			space()
			space()
			press("x", func([]userImportRow) {})
			move(userImportKeyUp, at-1)
			terminal.press(userImportKeyEnter)
		}
		// the one preview: the files each harness gets, then each import with its values and its price
		previews := func(text string) {
			t.Helper()
			at := 0
			for _, part := range []string{" (claude) · ", " (codex) · ", "\n" + picked[0].Reference.Name + " · ", "\n" + picked[1].Reference.Name + " · "} {
				next := strings.Index(text[at:], part)
				if next < 0 {
					t.Fatalf("the preview has no %q in its place:\n%s", part, text)
				}
				at += next + len(part)
			}
			for index, review := range picked {
				fields := review.Reference.Fields
				_, rest, _ := strings.Cut(text, "\n"+review.Reference.Name+" · ")
				if index+1 < len(picked) {
					rest, _, _ = strings.Cut(rest, "\n"+picked[index+1].Reference.Name+" · ")
				}
				requireUserImportLines(t, rest, fields.Source+"  "+fields.Ref, "Commit "+fields.Commit,
					fmt.Sprintf("%s  %s  %s per running hour", review.Offer.Provider, review.Offer.Label, userImportPrice(cards[index].PricePerHour)),
					fmt.Sprintf("%s on %s  %s", fields.Harness, fields.Model, fields.Size),
					fmt.Sprintf("Idle stop %d minutes, %s a month, nothing while stopped", fields.IdleStop, userImportUsd(fields.BudgetMonth)),
					"DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1", "Licence "+fields.Licences[0].Path+"  "+fields.Licences[0].Spdx)
			}
			if strings.Contains(text, "\n"+cards[picks].Skill.Name+" · ") || strings.Contains(text, `type "`+sidecar.HarnessDisclosureAcknowledgment) {
				t.Fatalf("the preview has a skill left unchecked, or a disclosure again:\n%s", text)
			}
		}

		terminal, rows, first := open("install")
		leave(terminal, "Esc in ur install")
		terminal, rows, first = open("install")
		pick(terminal, rows, first)
		desk.acknowledges(terminal)
		previews(terminal.expect(question))
		untouched("ur install at its question")
		terminal.answer("n")
		if text, err := terminal.wait(); err != nil || !strings.Contains(text, userImportNothing) {
			t.Fatalf("a declined ur install: %v\n%s", err, text)
		}
		untouched("a declined ur install")
		// 4. ur setup's second step
		terminal, _, _ = open("setup")
		leave(terminal, "Esc in ur setup")
		qualification.interrupt(func() {
			terminal, rows, first := open("install")
			pick(terminal, rows, first)
			terminal.expect(question)
			terminal.kill()
			untouched("ur install cut off at its question")
		})

		// 3. yes: the files at once, both imports on the phone together, and no disclosure asked again
		terminal, rows, first = open("install")
		pick(terminal, rows, first)
		previews(terminal.expect(question))
		tree := userFlTree(t, dana.home)
		terminal.answer("y")
		terminal.expect(picked[0].Reference.Name + ", " + picked[1].Reference.Name + ": waiting for your approval")
		desk.awaitImportCards(ctx, t, len(picked))
		dana.requireInstalled(t, tree, "claude", "codex")
		desk.requireRequests(t, len(picked))
		for index, review := range picked {
			desk.declines(ctx, t, review.Reference, "enclave.price_per_hour: ", "sealed_detail.import.model: "+review.Reference.Fields.Model)
			desk.awaitImportCards(ctx, t, len(picked)-1-index)
		}
		text, err := terminal.wait()
		if err == nil {
			t.Fatalf("two declined imports ended well:\n%s", text)
		}
		for _, review := range picked {
			ended := review.Reference.Name + ": " + sidecar.ErrProgramImportDeclined.Error()
			desk.shows("a declined ur install", text, ended)
			if !strings.Contains(text, ended) {
				t.Fatalf("the terminal does not say how %s ended:\n%s", review.Reference.Name, text)
			}
		}
		desk.requireRequests(t, len(picked))
		desk.requireNothingFiled(ctx, t)
		dana.requireInstalled(t, tree, "claude", "codex")

		// a terminal that can't take keys one at a time numbers the featured rows after the harnesses
		dana = newUserFlHarnessHome(t, desk.desk.cli.freshHome(t), "claude", "codex")
		before = dana.files(t)
		terminal = openUserImportTerminal(ctx, t, dana.userGatewayCli, "install")
		list := terminal.expect("Enter for checked rows, row numbers to select, or 0 for none: ")
		numbered := []string{userImportChecklistPart}
		for index, label := range labels {
			numbered = append(numbered, fmt.Sprintf("%d [ ] %s", first+index+1, label))
		}
		if !strings.Contains(list, strings.Join(numbered, "\n")+"\n") {
			t.Fatalf("the plain checklist reads\n%s\nwant in it\n%s", list, strings.Join(numbered, "\n"))
		}
		terminal.answer(fmt.Sprintf("%d %d", userFlChecklistRows(t, list)["codex"], first+len(labels)))
		if text := terminal.expect("Write these changes to 1 harness's files and import 1 featured skill? [y/N] "); !strings.Contains(text, "\n"+cards[len(cards)-1].Skill.Name+" · ") ||
			strings.Contains(text, " (claude) · ") {
			t.Fatalf("the plain checklist's preview:\n%s", text)
		}
		terminal.answer("n")
		if text, err := terminal.wait(); err != nil || !strings.Contains(text, userImportNothing) {
			t.Fatalf("a declined plain checklist: %v\n%s", err, text)
		}
		dana.requireUnchanged(t, before, "a declined plain checklist")
		desk.requireRequests(t, len(picked))
		desk.requireNothingFiled(ctx, t)
		desk.requireStaysHome(userImportFeatured...)
		qualification.hold()
	})
}

// IMP-19 as far as the question and the phone: what ur import lists, reviews and asks, what it never does for a
// harness, and the console's own list.
func TestE2eUserImp19Terminal(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-19")
	settings := &userImportWorldSettings{Name: "dana-imp19", Packs: append(slices.Clone(userImportFeatured), computetest.FakePackSkills), Featured: userImportFeatured}
	runUserImportDesk(t, "IMP-19", settings, func(ctx context.Context, t testing.TB, desk *userImportDesk) {
		// 1. the featured skills with their categories, one lines and prices, as the phone has them
		cards := desk.featuredCards(ctx, t)
		listed := map[string]string{}
		for _, card := range cards {
			listed[card.Skill.Name] = card.Skill.Category
			if card.Skill.Summary == "" || card.PricePerHour == 0 {
				t.Fatalf("a featured skill has no line or no price: %+v", card)
			}
		}
		if want := map[string]string{computetest.FakePackStack: "Engineering", computetest.FakePackDocs: "Documents and data",
			computetest.FakePackInfra: "Infrastructure and security"}; !maps.Equal(listed, want) {
			t.Fatalf("ur import featured lists %v, want %v", listed, want)
		}
		shown, err := desk.phone.app.Programs().Featured("")
		if err != nil {
			t.Fatal(err)
		}
		onPhone := []sidecar.ProgramImportCard{}
		if err := json.Unmarshal([]byte(shown), &onPhone); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(userImportLabels(onPhone), userImportLabels(cards)) {
			t.Fatalf("the phone lists\n%q\nand the terminal\n%q", userImportLabels(onPhone), userImportLabels(cards))
		}
		if one := desk.featuredCards(ctx, t, "--category=Documents and data"); len(one) != 1 || one[0].Skill.Name != computetest.FakePackDocs {
			t.Fatalf("one category lists %+v", one)
		}

		// a pack whose default branch has moved on from its tag
		const repository = "fixtures/skills"
		files, modes := desk.packs[computetest.FakePackSkills].Files.GitFiles()
		tagged := desk.addRepository(ctx, t, repository, false, files, modes)
		if err := desk.git.Tag(ctx, repository, "v1.2", tagged, "The second release"); err != nil {
			t.Fatal(err)
		}
		if _, err := desk.git.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: repository, Message: "Greet warmly",
			Files: map[string]string{"skills/greet/SKILL.md": "---\nname: greet\ndescription: Greets.\n---\n\nGreet warmly.\n"}}); err != nil {
			t.Fatal(err)
		}
		args := []string{repository + "@v1.2", "--harness", "codex", "--name", "skills", "--idle", "60", "--budget", "10"}
		reference := desk.review(ctx, t, args[0], args[1:]...).Reference
		fields := reference.Fields
		lines := []string{"skills  Agent Skills", userImportForge + repository + "  v1.2", "Commit " + tagged,
			fmt.Sprintf("codex on %s  %s", userPolicyTee, fields.Size), "Idle stop 60 minutes, $10.00 a month, nothing while stopped"}

		// 5. --dry-run prints it and files nothing
		desk.reads(ctx, t, args[0], args[1:], lines...)
		// a featured skill takes the flags its signed review leaves to her, and says what it keeps
		desk.reads(ctx, t, computetest.FakePackDocs, []string{"--idle", "60", "--budget", "10"}, "Commit "+desk.commits[computetest.FakePackDocs],
			"Idle stop 60 minutes, $10.00 a month, nothing while stopped")
		desk.refuses(ctx, t, sidecar.ErrProgramFeaturedChoice.Error(), "", computetest.FakePackDocs, "--harness", "codex")
		desk.requireRequests(t, 0)
		desk.requireNothingFiled(ctx, t)

		// 2. the question is the terminal's: without one nothing is asked, and what standard input says answers nothing
		if output, errorOutput, err := runUserFlScript(ctx, desk.desk.cli, append([]string{"import"}, args...)...); err == nil || strings.Contains(output+errorOutput, "[y/N]") {
			t.Fatalf("ur import with no terminal: %v\n%s%s", err, output, errorOutput)
		}
		desk.requireRequests(t, 0)
		const question = "Import skills into its own enclave? [y/N] "
		piped := desk.desk.cli.command(ctx, desk.desk.cli.executable, append([]string{"import"}, args...)...)
		piped.Stdin = strings.NewReader(strings.Repeat(sidecar.HarnessDisclosureAcknowledgment+"\n", 2) + "y\n")
		piped.SysProcAttr = &syscall.SysProcAttr{Ctty: 1}
		terminal := startUserToolTerminalSized(t, piped, &pty.Winsize{Rows: 160, Cols: 240})
		desk.acknowledges(terminal)
		requireUserImportLines(t, terminal.expect(question), lines...)
		terminal.answer("n")
		if text, err := terminal.wait(); err != nil {
			t.Fatalf("a no to ur import: %v\n%s", err, text)
		}
		desk.requireRequests(t, 0)
		desk.requireNothingFiled(ctx, t)
		qualification.interrupt(func() { desk.cutsOff(ctx, t, args[0]) })

		// yes files one kind 19 with those values, which waits for the phone
		terminal = openUserImportTerminal(ctx, t, desk.desk.cli, append([]string{"import"}, args...)...)
		requireUserImportLines(t, terminal.expect(question), lines...)
		terminal.answer("y")
		terminal.expect("skills: waiting for your approval")
		desk.awaitImportCards(ctx, t, 1)
		desk.declines(ctx, t, reference, "sealed_detail.import.ref: v1.2", "sealed_detail.import.harness: codex", "sealed_detail.import.idle_stop: 60")
		desk.requireDeclined(t, terminal)
		desk.requireRequests(t, 1)
		desk.requireNothingFiled(ctx, t)

		// 4. a harness's shell gets nothing of it, not even the question
		desk.requireHarnessRefused(ctx, t, []string{"import " + repository, "import " + repository + " --dry-run", "import stackpack",
			"import update skills", "import remove skills", "import keep skills", "import list", "import show skills"})
		desk.requireRequests(t, 1)
		desk.requireNoImportTool(ctx, t)

		// the console's own list: move, read one card as text, and back to the prompt
		agent := desk.desk.newAgent(ctx, "build-helper", "read")
		desk.statements = append(desk.statements, "repo_create(agents) by "+userToolLaptop, "repo_create(agent) by "+userToolLaptop)
		console := openUserImportTerminal(ctx, t, desk.desk.cli.withKeys(), "harness", "--agent="+agent.Name())
		console.expect(agent.Name())
		console.expect("> ")
		for _, key := range "/skills" {
			console.press(string(key))
		}
		console.press(userImportKeyEnter)
		console.expect("Featured skills · Esc back")
		row := func(card sidecar.ProgramImportCard) string {
			return fmt.Sprintf("› %s · %s · %s/hour · %s", card.Skill.Name, card.Skill.Category, userImportPrice(card.PricePerHour), card.Skill.Summary)
		}
		console.expect(row(cards[0]))
		for _, step := range []struct {
			key string
			at  int
		}{{userImportKeyDown, 1}, {userImportKeyDown, 2}, {userImportKeyDown, 2}, {userImportKeyUp, 1}} {
			console.press(step.key)
			console.expect(row(cards[step.at]))
		}
		console.press(userImportKeyEnter)
		card := cards[1].Skill
		console.expect(card.Name + " · " + card.Summary)
		console.expect("Commit " + card.Commit)
		console.expect("Import " + card.Name + " into its own enclave? [y/N]")
		console.press(userImportKeyEsc)
		console.expect("> ")
		console.press(userImportKeyLeave)
		if text, err := console.wait(); err != nil {
			t.Fatalf("the console ended with %v\n%s", err, text)
		}
		desk.requireRequests(t, 1)
		desk.requireNothingFiled(ctx, t)
		desk.closing.Plant(desk.closing.currentCapture(), "import's source", repository)
		desk.requireStaysHome()
		qualification.hold()
	})
}

// Runs each command in a shell that is a run's harness, on a terminal somebody would answer at. Each is refused as a
// person's act, whatever anyone confirms there (DESIGN 16.6), and none asks anything.
func (self *userImportDesk) requireHarnessRefused(ctx context.Context, t testing.TB, commands []string) {
	t.Helper()
	runs, err := self.desk.core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	script := "echo ready; read go"
	for _, command := range commands {
		script += "; ur " + command + "; echo \"ur ended $?\""
	}
	shell := self.desk.cli.command(ctx, "/bin/sh", "-c", script)
	runId := newUserSafeRun(ctx, t, runs)
	shown, err := userHumanTerminalWith(t, shell, func() {
		process, err := sidecar.SystemProcessTable().Process(shell.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if err := runs.SetProcess(ctx, runId, process.Identity); err != nil {
			t.Fatal(err)
		}
	}, userHumanPrompt{prompt: "ready", answer: "go"})
	if err != nil {
		t.Fatalf("the harness's shell: %v\n%s", err, shown)
	}
	if ended, refused := strings.Count(shown, "ur ended "), strings.Count(shown, sidecar.ErrProgramPersonAct.Error()); ended != len(commands) ||
		refused != ended || strings.Contains(shown, "ur ended 0") || strings.Contains(shown, "[y/N]") || strings.Contains(shown, "Not now") {
		t.Fatalf("under a harness %d of %d commands were refused:\n%s", refused, len(commands), shown)
	}
}

// No tool that ur's MCP server offers a harness imports, updates or removes a pack.
func (self *userImportDesk) requireNoImportTool(ctx context.Context, t testing.TB) {
	t.Helper()
	session, _, _, closeMcp := userCalendarMcp(ctx, t, self.desk.device)
	defer closeMcp()
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) == 0 {
		t.Fatal("the server offers no tool at all")
	}
	for _, tool := range tools.Tools {
		if about := strings.ToLower(tool.Name + " " + tool.Description); strings.Contains(about, "skill pack") || strings.Contains(tool.Name, "import") || strings.Contains(about, "ur import") {
			t.Errorf("a harness is offered %s: %s", tool.Name, tool.Description)
		}
	}
}

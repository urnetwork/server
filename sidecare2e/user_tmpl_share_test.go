//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-18: a template's program shared, imported, edited and trusted as any program, the console's gallery, and the
// agents that can't install one.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	tmpl18Unchanged = "Guardrails " + tmplVersion + ", unchanged"
	tmpl18Changed   = "changed from Guardrails " + tmplVersion
	tmpl18Sams      = "Ask me before any change to the storefront.\n"
	tmpl18Question  = "Install guardrails in acme/web? [y/N]"
)

// The page of a preview, and the number of its pages, as the console's last row says them.
var tmpl18Page = regexp.MustCompile(`Page ([0-9]+)/([0-9]+) `)

// The one approval the console filed.
var tmpl18Filed = regexp.MustCompile(`Waiting for approval ([0-9a-f-]{36})`)

// TMPL-18 on the test's own repository host. Dana shares the Guardrails program she runs on acme/api. Sam reads its page,
// imports the file and sees whose it is, unchanged and untrusted; his edit makes it his. The console's gallery installs
// with one question from the terminal, and neither an agent's command nor any tool can.
func TestE2eUserTmpl18Program(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-18 program", 3)
	requireUserSdkFixture(t)
	if !inComputeTlsChild(t) {
		if !t.Failed() {
			qualification.ranInChild()
		}
		return
	}
	closing := closeTmpl(t, "TMPL-18", defaultPebbleCaseCloseSettings("TMPL-18"))
	var engine *computetest.ScriptedModel
	// the console's gallery reads a preview only on a computer that names a source of enclaves
	withProgramShareDesktops(t, func(t testing.TB) { engine = tmplModels(t, "") }, nameUserEnclaveSource, func(t testing.TB, ctx context.Context, world *World, shares *programShareWorld) {
		// a device's order at api's certs routes carries its service token, and the edge and the certs worker each their own
		// key at the dns API
		for kind, source := range map[string]string{"service_token": "api request head", "dns_internal_credential": WorldBlockDns + " request head"} {
			if err := closing.currentCapture().ExpectCredential(kind, sidecartest.PrivacyClassHandler, source); err != nil {
				t.Fatal(err)
			}
		}
		repository := func() *templateRepository {
			return &templateRepository{base: "1f0c", hosted: true, actions: true, files: map[string]string{"go.mod": "module api.example\n\ngo 1.27\n", "main.go": ""}}
		}
		first := shares.desktops[0].device
		dana := &tmplWorld{World: world, person: "Dana", closing: closing, phoneId: shares.desk.app.Core().Identity().SidecarId, network: &WorldNetwork{T3Network: first.Network}, directory: userReviewRuntimeDirectory(t), vault: shares.desk.vault,
			model: engine, writer: shares.desk.writer, answers: shares.desk.answers, gate: shares.desk.gate,
			host: newTemplateHost(t, tmplModel, map[string]*templateRepository{"acme/api": repository(), "acme/web": repository()})}
		for _, desktop := range shares.desktops {
			dana.network.Clients = append(dana.network.Clients, desktop.device)
		}
		dana.approve = func(ctx context.Context, t testing.TB, approvalId sidecar.Id, words ...string) {
			t.Helper()
			shown := shares.desk.decide(ctx, t, approvalId, sidecar.SidecarActionProgramSchedule, sidecar.Id{}, sdk.SidecarDecisionApprove)
			for _, word := range words {
				if !strings.Contains(shown.Text, word) {
					t.Fatalf("the phone's card does not name %q:\n%s", word, shown.Text)
				}
			}
			dana.shows(tmplPhone, "the card of "+approvalId.String(), shown.Text, words...)
		}
		userProgramHarness(t, first.Sidecar(), engine)
		installTemplateHost(t, ctx, first.Sidecar(), dana.host)
		dana.laptop = newUserReviewTerminal(t, ctx, dana.directory, "laptop", first.Sidecar())
		dana.laptop.serve(t, sidecar.ProgramShareDaemonMethods(dana.laptop.daemon), sidecar.ProgramExportDaemonMethods(dana.laptop.daemon))
		dana.addRoom(ctx, t)
		installed := dana.install(ctx, t, "guardrails", "acme/api")
		program := dana.version(ctx, t, installed.Program).Program
		instructions := program.Agents[0].Spec.Instructions
		tmpl18Export(t, dana, program, sidecar.ProgramTemplateReleaseForTest())

		// Dana's link: its page says what the program is, to anyone, and its file is Sam's once he signed in
		// evs has her yes to the share, and her phone never heard so: it is one link
		shared := qualification.disturb(t, world, tmplLostPush(shares.desk.app.Core(), 1))
		review := tmpl18Share(ctx, t, dana, shares, program)
		shared()
		shares.serve(ctx, t, world, shares.desktops[0])
		response, page := shares.browser(t, world, "").get(ctx, t, shares.page)
		if response.StatusCode != http.StatusOK || !strings.Contains(string(page), program.Name) || !strings.Contains(string(page), program.Description) ||
			!strings.Contains(string(page), "Sign in with URnetwork") || strings.Contains(string(page), "acme/api") || strings.Contains(string(page), instructions) {
			t.Fatalf("the link's page, status %d:\n%s", response.StatusCode, page)
		}
		dana.shows("link", "the page anyone opens", string(page), program.Name, program.Description)
		sam := tmpl18Sam(ctx, t, world, engine, dana.directory)
		sam.closing = closing
		credential, signIn, err := model.MintNetworkSignIn(ctx, sam.network.OwnerUserId, sam.network.NetworkId, "password", false)
		if err != nil || signIn == nil || credential == "" {
			t.Fatalf("sign Sam in: %v", err)
		}
		visitor := shares.browser(t, world, credential)
		if response, page = visitor.open(ctx, t, shares.page+"/graph"); response.StatusCode != http.StatusOK || !strings.Contains(string(page), "Import") || strings.Contains(string(page), instructions) {
			t.Fatalf("Sam's page of the program: status %d", response.StatusCode)
		}
		response, file := visitor.open(ctx, t, shares.page+"/program.agentx")
		if digest := sha256.Sum256(file); response.StatusCode != http.StatusOK || hex.EncodeToString(digest[:]) != review.AgentxSha256 {
			t.Fatalf("the file Sam took: status %d, %d bytes of SHA-256 %x", response.StatusCode, len(file), digest)
		}
		path := filepath.Join(t.TempDir(), "guardrails.agentx")
		if err := os.WriteFile(path, file, 0o600); err != nil {
			t.Fatal(err)
		}

		tmpl18Copy(ctx, t, sam, path, review.AgentxSha256, program)
		if row := dana.page(t, program.Id).Program; row.TemplateOrigin != tmpl18Unchanged {
			t.Fatalf("Sam's edit changed Dana's program to %q", row.TemplateOrigin)
		}

		// evs refuses what the console filed at first
		filed := tmpl18Console(ctx, t, dana, "1f0c", func() func() {
			return qualification.disturb(t, world, tmplRefusedPush(dana.laptop.core, 1))
		})
		// evs has her no, and her phone never heard so
		denied := qualification.disturb(t, world, tmplLostPush(shares.desk.app.Core(), 1))
		shown := shares.desk.decide(ctx, t, filed, sidecar.SidecarActionProgramSchedule, sidecar.Id{}, sdk.SidecarDecisionDeny)
		if !strings.Contains(shown.Text, "acme/web") {
			t.Fatalf("the phone's card of the console's request:\n%s", shown.Text)
		}
		denied()
		dana.shows(tmplPhone, "the card of the console's request", shown.Text, "acme/web")
		dana.deliversNever("acme/web", "Install Guardrails "+tmplVersion)
		tmpl18Agent(ctx, t, dana)

		const words = "Sam's words"
		closing.settings.Privacy.UnshownKindReasons[words] = "a program's page shows whose it is, and the words stand in its signed definition"
		tmplRecord(closing, "Sam's vault", sam.vault, nil, nil, sam.writer)
		// the install and the share were each used once, and the console's request was turned down on the phone
		dana.closes(ctx, t, 1, slices.Concat(tmplApproved, tmplApproved, []tmplEntry{tmplAsked, tmplAnswered}), map[string]string{"the share id": review.ShareId,
			"a line of the program's instructions": strings.Split(instructions, "\n")[1], words: strings.TrimSpace(tmpl18Sams), "the repository": "acme/web"})
		qualification.finish(t)
	}, closing.join)
}

// Sam imports the file at path, whose SHA-256 is source, trusts it and then writes words of his own into it. It says
// whose it is at each step, and does nothing before he trusts it.
func tmpl18Copy(ctx context.Context, t testing.TB, sam *tmplWorld, path, source string, program *sidecar.Program) {
	t.Helper()
	instructions := program.Agents[0].Spec.Instructions
	// whose it is on his sheet, and nothing it may do before he trusts it
	programs := sam.laptop.app.Programs()
	raw, err := programs.ReviewImport(path)
	sheet := userReviewJson[sidecar.ProgramImportReview](t, raw, err)
	if sheet.TemplateOrigin != tmpl18Unchanged || sheet.Trusted || sheet.FileKind != sidecar.ProgramKindTemplate || sheet.Name != program.Name || len(sheet.Agents) != len(program.Agents) {
		t.Fatalf("Sam's import sheet: %+v", sheet)
	}
	sam.shows(tmplLaptop, "the app's import sheet", raw, tmpl18Unchanged)
	// the question names the template, and the answer after it says the copy is untrusted
	output := sam.laptop.confirm(t, ctx, tmpl18Unchanged, "y", "program", "import", path)
	sam.shows(tmplLaptop, "ur program import", output, "Imported program ", "untrusted")
	imported := tmpl18Imported(t, output)
	sam.pushed(ctx, t)
	row := sam.page(t, imported).Program
	if row.TemplateOrigin != tmpl18Unchanged || row.Trusted || row.Source != source || imported == program.Id {
		t.Fatalf("Sam's copy: %+v", row)
	}
	if actions := sam.page(t, imported).Actions; slices.Contains(actions, "schedule") || !slices.Contains(actions, "trust") {
		t.Fatalf("the untrusted copy offers %v", actions)
	}
	draft, err := json.Marshal(&sidecar.ProgramPageScheduleRequest{Trigger: program.Template.Trigger, Zone: "UTC", Runner: sam.laptop.core.Identity().SidecarId.String()})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := programs.ReviewSchedule(imported.String(), string(draft))
	if err == nil || !strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("the untrusted copy took a schedule: %s, %v", answer, err)
	}
	if rows := tmplSchedules(ctx, t, sam.laptop.core); len(rows) != 0 {
		t.Fatalf("Sam has %d schedules", len(rows))
	}
	raw, err = programs.ReviewTrust(imported.String())
	trust := userReviewJson[sidecar.ProgramTrustReview](t, raw, err)
	if trust.Trusted || len(trust.Agents) != len(program.Agents) || trust.Agents[0].Instructions != instructions {
		t.Fatalf("Sam's Trust shows other instructions: %+v", trust)
	}
	sam.shows(tmplLaptop, "the app's Trust", raw)
	if err := programs.TrustVersion(imported.String(), trust.Version.String()); err != nil {
		t.Fatal(err)
	}
	sam.pushed(ctx, t)
	if row := sam.page(t, imported).Program; !row.Trusted || row.TemplateOrigin != tmpl18Unchanged {
		t.Fatalf("the copy Sam trusts: %+v", row)
	}

	// his words make it his own, on the page and in every file of it
	if edit := tmplEdits(t, sam.laptop, imported, tmpl18Sams); edit.Reapprove {
		t.Fatalf("Sam's copy has no schedule to approve again: %+v", edit)
	}
	sam.pushed(ctx, t)
	if row := sam.page(t, imported, tmpl18Changed).Program; row.TemplateOrigin != tmpl18Changed {
		t.Fatalf("Sam's edited copy reads %q", row.TemplateOrigin)
	}
	again := filepath.Join(t.TempDir(), "edited.agentx")
	tmpl18ExportFile(t, sam.laptop, imported, again)
	raw, err = programs.ReviewImport(again)
	if sheet := userReviewJson[sidecar.ProgramImportReview](t, raw, err); sheet.TemplateOrigin != tmpl18Changed || sheet.Trusted {
		t.Fatalf("the edited copy's file reads %q", sheet.TemplateOrigin)
	}
}

// The case ran in a process of its own, whose own report fails unless it reached every checkpoint.
func (self *userReviewQualification) ranInChild() {
	self.completed = true
	if self.chaos {
		self.faults = 1
	}
}

// Serves more of the daemon's methods to the app and the terminal.
func (self *userReviewTerminal) serve(t testing.TB, groups ...[]*sidecar.DaemonMethod) {
	t.Helper()
	for _, methods := range groups {
		for _, method := range methods {
			if err := self.daemon.RegisterMethod(method); err != nil {
				t.Fatalf("serve %s: %v", method.Name, err)
			}
		}
	}
}

// Sam's laptop, on a network of his own.
func tmpl18Sam(ctx context.Context, t testing.TB, world *World, engine *computetest.ScriptedModel, directory string) *tmplWorld {
	t.Helper()
	sam := &tmplWorld{World: world, person: "Sam", directory: directory, model: engine}
	network, err := world.AddNetwork(ctx, "sam-import", 1, sam.configure)
	if err != nil {
		t.Fatal(err)
	}
	sam.network = network
	if sam.vault, err = createWorldMemberVault(ctx, network); err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world, network, sam.vault)
	sam.writer = userProgramWriter(ctx, t, network.Owner())
	userProgramHarness(t, network.Owner().Sidecar(), engine)
	sam.laptop = newUserReviewTerminal(t, ctx, directory, "sam", network.Owner().Sidecar())
	sam.laptop.serve(t, sidecar.ProgramImportDaemonMethods(sam.laptop.daemon), sidecar.ProgramExportDaemonMethods(sam.laptop.daemon))
	return sam
}

// Writes program's file through the app's export.
func tmpl18ExportFile(t testing.TB, terminal *userReviewTerminal, program sidecar.Id, path string) {
	t.Helper()
	raw, err := terminal.app.Programs().ReviewExport(program.String(), "{}")
	review := userReviewJson[sidecar.ProgramExportReview](t, raw, err)
	if _, err := terminal.app.Programs().Export(review.ReviewId, path); err != nil {
		t.Fatalf("export the program: %v", err)
	}
}

// The file Dana exports names its template, the version and that version's hash as release ships it.
func tmpl18Export(t testing.TB, dana *tmplWorld, program *sidecar.Program, release fs.FS) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "guardrails.agentx")
	tmpl18ExportFile(t, dana.laptop, program.Id, path)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	members, err := computetest.ReadProgramArchive(data)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(members, func(member *computetest.ProgramArchiveMember) bool { return member.Header.Name == "agentx.json" })
	if index < 0 {
		t.Fatal("the export has no manifest")
	}
	var manifest struct {
		Kind     sidecar.ProgramKind  `json:"kind"`
		Template templateReleaseEntry `json:"template"`
	}
	if err := json.Unmarshal(members[index].Data, &manifest); err != nil {
		t.Fatal(err)
	}
	_, archives := openTemplateRelease(t, release)
	shipped := templateReleaseEntry{Id: "guardrails", Version: tmplVersion, Sha256: archives["guardrails"].digest}
	if manifest.Kind != sidecar.ProgramKindTemplate || manifest.Template != shipped {
		t.Fatalf("the export names %s %+v, the release ships %+v", manifest.Kind, manifest.Template, shipped)
	}
}

// Shares program from Dana's app, with the approval of kind 28 on her phone, for any URnetwork account, which she picks on
// the sheet: Sam is in a network of his own.
func tmpl18Share(ctx context.Context, t testing.TB, dana *tmplWorld, shares *programShareWorld, program *sidecar.Program) *sidecar.ProgramShareReview {
	t.Helper()
	return tmpl18ShareWith(ctx, t, dana, shares, program, `{"audience":"anyone"}`, program.Description)
}

// tmpl18Share with the Share page's options, which pick any URnetwork account, and whose sheet says description.
func tmpl18ShareWith(ctx context.Context, t testing.TB, dana *tmplWorld, shares *programShareWorld, program *sidecar.Program, options string, description string) *sidecar.ProgramShareReview {
	t.Helper()
	programs := dana.laptop.app.Programs()
	raw, err := programs.ReviewShare(program.Id.String(), options)
	review := userReviewJson[sidecar.ProgramShareReview](t, raw, err)
	dana.shows(tmplLaptop, "the share sheet", raw, review.ShareId)
	host, path, ok := strings.Cut(strings.TrimPrefix(review.Link, "https://"), "/")
	if !ok || !strings.HasPrefix(review.Link, "https://programs-") || path != review.ShareId || review.Description != description ||
		review.Audience != sidecar.ProgramShareAudienceNameAnyone || review.History {
		t.Fatalf("the share sheet: %+v", review)
	}
	raw, err = programs.Share(review.ReviewId)
	pending := userReviewJson[sidecar.ProgramShareResult](t, raw, err)
	if pending.State != sidecar.ProgramShareStatePending || pending.ApprovalId == nil {
		t.Fatalf("the share did not wait for Dana: %+v", pending)
	}
	shown := shares.desk.decide(ctx, t, *pending.ApprovalId, sidecar.SidecarActionProgramShare, sidecar.Id{}, sdk.SidecarDecisionApprove)
	if !strings.Contains(shown.Text, review.Link) {
		t.Fatalf("the phone's card does not name the link: %s", shown.Text)
	}
	raw, err = programs.Share(review.ReviewId)
	if shared := userReviewJson[sidecar.ProgramShareResult](t, raw, err); shared.State != sidecar.ProgramShareStateShared || shared.Link != review.Link {
		t.Fatalf("the approved share: %+v", shared)
	}
	if err := flushCaseRecord(ctx, dana.writer); err != nil {
		t.Fatal(err)
	}
	shares.origin, shares.page = "https://"+host, "/"+path
	return review
}

// The program `ur program import` wrote.
func tmpl18Imported(t testing.TB, output string) sidecar.Id {
	t.Helper()
	_, rest, _ := strings.Cut(output, "Imported program ")
	id, _, found := strings.Cut(rest, ",")
	program, err := sidecar.ParseId(id)
	if !found || err != nil {
		t.Fatalf("the terminal's import answered: %s", output)
	}
	return program
}

// The schedules core reads.
func tmplSchedules(ctx context.Context, t testing.TB, core *sidecar.Sidecar) []*sidecar.ProgramListSchedule {
	t.Helper()
	schedules, err := core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := schedules.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// The marked row of the console's gallery.
func tmpl18Marked(name string) string { return "› " + name + " " + tmplVersion }

// Dana's console: the gallery over her prompt, where each key does one thing. Esc leaves with nothing filed, and y at
// the one question files the approval it answers.
func tmpl18Console(ctx context.Context, t testing.TB, dana *tmplWorld, base string, yes func() (over func())) sidecar.Id {
	t.Helper()
	agent := dana.laptop.open(t, "floor", tmplModel)
	terminal := openTmplTerminal(ctx, t, dana.laptop.terminal.command(ctx, dana.laptop.terminal.executable, "harness", "--agent="+agent.Name()))
	terminal.awaits(t, "the console to open", agent.Name())
	rows := sidecar.ProgramTemplates()
	at := slices.IndexFunc(rows, func(row sidecar.ProgramTemplateRow) bool { return row.Id == "guardrails" })
	gallery := func() {
		t.Helper()
		terminal.keys(t, "/templates acme/web"+userParKeyEnter)
		terminal.awaits(t, "the gallery", "Templates", tmpl18Marked(rows[0].Name), rows[len(rows)-1].Name)
		terminal.keys(t, userParKeyDown)
		terminal.awaits(t, "Down to move", tmpl18Marked(rows[1].Name))
		terminal.keys(t, tmplKeyUp)
		terminal.awaits(t, "Up to move back", tmpl18Marked(rows[0].Name))
		for index := range at {
			terminal.keys(t, userParKeyDown)
			terminal.awaits(t, "Guardrails", tmpl18Marked(rows[index+1].Name))
		}
		terminal.keys(t, userParKeyEnter)
		shown := terminal.awaits(t, "Guardrails' preview", "Guardrails "+tmplVersion, "acme/web at "+base, "Page 1/")
		page := tmpl18Page.FindStringSubmatch(shown)
		if page == nil {
			t.Fatalf("the preview has no pages:\n%s", shown)
		}
		for number := 2; page[2] != "1" && fmt.Sprint(number-1) != page[2]; number++ {
			if strings.Contains(shown, tmpl18Question) {
				t.Fatalf("the question came before the preview's end:\n%s", shown)
			}
			terminal.keys(t, userParKeyDown)
			want := fmt.Sprintf("Page %d/%s", number, page[2])
			shown = terminal.awaitShown(t, want, func(shown string) bool {
				return strings.Contains(shown, want) || strings.Contains(shown, tmpl18Question)
			})
		}
		dana.shows("console", "the gallery's question", terminal.awaits(t, "the one question", tmpl18Question), tmpl18Question)
	}
	before := len(dana.pending(ctx, t))
	gallery()
	terminal.keys(t, userParKeyEscape)
	terminal.awaitShown(t, "the prompt again", func(shown string) bool {
		return !strings.Contains(shown, "Templates · Esc back") && strings.Contains(shown, agent.Name())
	})
	if pending := dana.pending(ctx, t); len(pending) != before {
		t.Fatalf("Esc left %d approvals", len(pending))
	}
	gallery()
	asked := yes()
	terminal.keys(t, "y")
	filed := tmpl18Filed.FindStringSubmatch(terminal.awaits(t, "the approval", "Waiting for approval "))
	if filed == nil {
		t.Fatal("the console filed no approval")
	}
	approvalId, err := sidecar.ParseId(filed[1])
	if err != nil {
		t.Fatal(err)
	}
	terminal.keys(t, userParKeyEnter)
	terminal.awaitShown(t, "the prompt after the install", func(shown string) bool {
		return !strings.Contains(shown, "Templates · Esc back") && strings.Contains(shown, agent.Name())
	})
	terminal.keys(t, userParKeyDetach)
	if code, shown := terminal.end(t); code != 0 {
		t.Fatalf("the console left with %d:\n%s", code, shown)
	}
	if pending := dana.pending(ctx, t); len(pending) != before+1 || !slices.Contains(pending, approvalId) || len(dana.host.delivered("acme/web")) != 0 {
		t.Fatalf("the console's y left the approvals %v", pending)
	}
	asked()
	return approvalId
}

// The console of an ur whose own release is not the one behind its daemon: the gallery opens, and Enter on Guardrails
// shows no preview, asks nothing and files nothing.
func tmpl18OtherConsole(ctx context.Context, t testing.TB, dana *tmplWorld) {
	t.Helper()
	agent := dana.laptop.open(t, "floor", tmplModel)
	terminal := openTmplTerminal(ctx, t, dana.laptop.terminal.command(ctx, dana.laptop.terminal.executable, "harness", "--agent="+agent.Name()))
	terminal.awaits(t, "the console to open", agent.Name())
	rows := sidecar.ProgramTemplates()
	at := slices.IndexFunc(rows, func(row sidecar.ProgramTemplateRow) bool { return row.Id == "guardrails" })
	before := len(dana.pending(ctx, t))
	terminal.keys(t, "/templates acme/web"+userParKeyEnter)
	terminal.awaits(t, "the gallery", "Templates", tmpl18Marked(rows[0].Name), rows[len(rows)-1].Name)
	for index := range at {
		terminal.keys(t, userParKeyDown)
		terminal.awaits(t, "Guardrails", tmpl18Marked(rows[index+1].Name))
	}
	terminal.keys(t, userParKeyEnter)
	const refusal = "The selection changed. No approval filed."
	shown := terminal.awaits(t, "the refusal", refusal)
	if strings.Contains(shown, tmpl18Question) {
		t.Fatalf("the console asked about another release's template:\n%s", shown)
	}
	dana.shows("console", "the gallery's refusal", shown, refusal)
	terminal.keys(t, userParKeyEscape)
	terminal.awaitShown(t, "the prompt again", func(shown string) bool {
		return !strings.Contains(shown, "Templates · Esc back") && strings.Contains(shown, agent.Name())
	})
	terminal.keys(t, userParKeyDetach)
	if code, shown := terminal.end(t); code != 0 {
		t.Fatalf("the console left with %d:\n%s", code, shown)
	}
	if pending := dana.pending(ctx, t); len(pending) != before {
		t.Fatalf("the console filed an approval of another release's template: %v", pending)
	}
}

// The approvals that wait for the person, once whatever the laptop filed is pushed: before that no reader sees one, and
// an empty list would prove nothing.
func (self *tmplWorld) pending(ctx context.Context, t testing.TB) []sidecar.Id {
	t.Helper()
	self.pushed(ctx, t)
	approver, err := self.laptop.core.ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	items, err := approver.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := []sidecar.Id{}
	for _, item := range items {
		ids = append(ids, item.ApprovalId)
	}
	return ids
}

// An agent's own shell gets no template, by the terminal's command or by any tool the daemon serves it.
func tmpl18Agent(ctx context.Context, t testing.TB, dana *tmplWorld) {
	t.Helper()
	core := dana.laptop.core
	agent := dana.laptop.open(t, "floor", tmplModel)
	if err := dana.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: tmplModel}, Text: []string{"I will install it."}, Usage: &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}}); err != nil {
		t.Fatal(err)
	}
	dana.laptop.prompt(t, ctx, agent.Name(), "Put Guardrails on acme/web.")
	dana.laptop.turn(t, ctx, agent)
	run := agent.Run().Id()
	runs, err := core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	executable := dana.laptop.terminal.executable
	command := dana.laptop.terminal.command(ctx, "/bin/sh", "-c", `read start && "$1" program new --template=guardrails --repo=acme/web; echo "ended $?"`, "sh", executable)
	terminal := openTmplTerminal(ctx, t, command)
	process, err := sidecar.SystemProcessTable().Process(command.Process.Pid)
	if err != nil || process == nil {
		t.Fatalf("find the agent's shell: %v", err)
	}
	if err := runs.SetProcess(ctx, run, process.Identity); err != nil {
		t.Fatalf("run the agent in its shell: %v", err)
	}
	pending, versions := dana.pending(ctx, t), len(tmplPrograms(ctx, t, core))
	terminal.keys(t, "start\n")
	_, shown := terminal.end(t)
	if !strings.Contains(shown, sidecar.ErrProgramPersonAct.Error()) || strings.Contains(shown, "ended 0") || strings.Contains(shown, "[y/N]") {
		t.Fatalf("the agent's ur program new was not refused:\n%s", shown)
	}
	dana.shows("agent's shell", "ur program new", shown, sidecar.ErrProgramPersonAct.Error())
	if after := dana.pending(ctx, t); !slices.Equal(after, pending) || len(tmplPrograms(ctx, t, core)) != versions {
		t.Fatalf("the agent's command left the approvals %v", after)
	}

	session, closeSession, err := openAgentsMcp(ctx, dana.network.Owner(), agent.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer closeSession()
	count := 0
	for tool, err := range session.Tools(ctx, &mcpclient.ListToolsParams{}) {
		if err != nil {
			t.Fatalf("list the agent's MCP tools: %v", err)
		}
		count++
		schema, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		if tmpl18Installs(t, tool.Name, tool.Description, schema) {
			t.Fatalf("the MCP tool %s offers a program template: %s\n%s", tool.Name, tool.Description, schema)
		}
	}
	if count == 0 {
		t.Fatal("the daemon serves the agent no MCP tool")
	}
	calls := dana.model.Calls()
	for _, tool := range calls[len(calls)-1].Request.Tools {
		if tmpl18Installs(t, tool.Name, tool.Description, tool.Schema) {
			t.Fatalf("the agent's tool %s offers a program template: %s\n%s", tool.Name, tool.Description, tool.Schema)
		}
	}
}

// Whether a tool offers a program template: by its name, by an argument, or by naming one that ships. The template of a
// call, which mail_send asks an approval for, is another thing.
func tmpl18Installs(t testing.TB, name, description string, schema []byte) bool {
	t.Helper()
	var arguments struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if len(schema) != 0 {
		if err := json.Unmarshal(schema, &arguments); err != nil {
			t.Fatalf("read the arguments of %s: %v", name, err)
		}
	}
	names := []string{name}
	for argument := range arguments.Properties {
		names = append(names, argument)
	}
	if slices.ContainsFunc(names, func(name string) bool { return strings.Contains(strings.ToLower(name), "template") }) {
		return true
	}
	words := strings.ToLower(description + "\n" + string(schema))
	return strings.Contains(words, "program template") || strings.Contains(words, "guardrails")
}

// The newest version of every program core reads.
func tmplPrograms(ctx context.Context, t testing.TB, core *sidecar.Sidecar) []*sidecar.ProgramVersion {
	t.Helper()
	store, err := core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	versions, err := store.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return versions
}

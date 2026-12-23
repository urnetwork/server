//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server/sidecart3"
)

const (
	userAttach5Selected = "after Bob selected a network for his project"
	userAttach5Guard    = "only the device daemon writes session offers"
	userAttach5Model    = "harness/claude/claude-opus-5-5"
)

// Uploads record whole. The store answers a push past its write budget 429 with nothing refused, and the device sends
// it again; any other refusal is the upload's.
func flushAttachRecord(ctx context.Context, record *sidecar.SidecarRecord) error {
	var refused error
	if err := s5Wait(ctx, func() error {
		refused = record.Flush(ctx)
		if code, ok := sidecar.RecordStreamRefusalCode(refused); ok && code == protocol.EvsRefusalCode_EVS_REFUSAL_RESOURCE_EXHAUSTED {
			return refused
		}
		return nil
	}); err != nil {
		return err
	}
	return refused
}

// Has the close count the runs of every member here in each one's own sealed record, its phone's first.
func closeAttachRuns(closing *caseClose, members ...*userFlMember) {
	closing.Effects().Read(userFlRunEffect, func(ctx context.Context) ([]string, error) {
		runs := []string{}
		for _, member := range members {
			for _, record := range member.records[1:] {
				if err := flushAttachRecord(ctx, record); err != nil {
					return nil, fmt.Errorf("upload a laptop's record: %w", err)
				}
			}
			origins, err := member.attachedOrigins(ctx, member.records[0])
			if err != nil {
				return nil, err
			}
			for _, origin := range origins {
				runs = append(runs, sidecar.AgentThreadId(origin.GetThreadId()).String())
			}
		}
		return runs, nil
	})
}

// Selects a network for the project by its label, as a person writes it into `.ur`.
func selectAttachNetwork(t testing.TB, project, label string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(project, ".ur"), fmt.Appendf(nil, "network = %q\n", label), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Bob keeps two Claude Code sessions of one project open on his laptop and one at his desk, all under Claude Code's
// default label. Each device has its own card, each session its own offer, and a task goes to the session he chose. A
// session whose client gives another harness's name offers nothing. Then his laptop hosts his home's network too: a
// project that names neither offers nothing and `ur status` says why, and one that names a network stays on it. No tool
// writes the file the offers are in.
func TestE2eUserAttach5(t *testing.T) {
	qualification := readUserFlQualification(t, "ATTACH-5", []string{"default"}, userAttach5Selected)
	closing := newUserFlRunClose(t, "ATTACH-5")
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	openUserFlHarnessPaths(t)
	texts := userFlHarnessDisclosures(t)
	model := openAttachModel(t)
	runUserFlWorld(t, closing, texts, nil, func(ctx context.Context, t testing.TB, world *teeComputeWorld) {
		// the label of a network is the one the API gave it under this root, as a person's `.ur` names it
		labelled := func(_ string, settings *sidecar.SidecarSettings) { settings.UserRoot = userStoreLabelRoot }
		team := newUserFlTeam(t, ctx, world, executable)
		team.configure = labelled
		devices := team.join(t, ctx, world, "bob", "bob-phone", "bob-laptop", "bob-desk")
		bob := setUpUserFlMember(t, ctx, world, nil, devices...)
		ana := setUpUserFlMember(t, ctx, world, nil, team.ana)
		phone := newUserFlPhone(t, ctx, executable, devices[0])
		laptop, desk := newUserFlLaptop(t, ctx, executable, devices[1], nil), newUserFlLaptop(t, ctx, executable, devices[2], nil)
		laptop.install(t, ctx, userFlClaude)
		desk.install(t, ctx, userFlClaude)
		send := func(from *userFlPhone, session *userFlSession, task string) userFlCard {
			t.Helper()
			session.prompt(t, "Look at the build output.")
			run := from.start(t, from.awaitBusy(t, ctx, session.sessionId), task)
			closing.Effects().Did(userFlRunEffect, run)
			return from.followInSession(t, ctx, session, run, task)
		}

		// 1. Two sessions of one label on the laptop, and one of the same label at the desk.
		const first, second, atDesk = "bob-notes-first", "bob-notes-second", "bob-notes-desk"
		beds := laptop.open(t, ctx, userFlClaude, first, userFlClaude)
		phone.awaitOffers(t, ctx, first)
		plan, other := laptop.open(t, ctx, userFlClaude, second, userFlClaude), desk.open(t, ctx, userFlClaude, atDesk, userFlClaude)
		offers := phone.awaitOffers(t, ctx, first, second, atDesk)
		hosts, ids := map[string]*userFlDevice{first: laptop.device, second: laptop.device, atDesk: desk.device}, map[string]bool{}
		for session, device := range hosts {
			offer := userFlOfferOf(t, offers, session)
			if offer.Id == "" || ids[offer.Id] || offer.Device != device.Name || offer.Name != userAttach5Model {
				t.Fatalf("%s is offered as %+v", session, offer)
			}
			ids[offer.Id] = true
		}
		cards := attachClaudeCards(t, ctx, phone.device)
		suffixed := string(sidecar.AgentNameWithSuffix(userFlClaude, 2, laptop.device.settings.Skill))
		if len(cards) != 2 || cards[laptop.device.Name] != userFlClaude || cards[desk.device.Name] != suffixed {
			t.Fatalf("Claude Code's cards by device are %v, want %s on the laptop and %s at the desk", cards, userFlClaude, suffixed)
		}
		capture := world.T3().Net().Capture()
		planTask, deskTask := "Plan the beds "+capture.CanaryText("a task for one of two sessions"), "Order the seeds "+capture.CanaryText("a task for the desk")
		beds.prompt(t, "Count the beds.")
		chosen := send(phone, plan, planTask)
		if handed := beds.finish(t); handed != "" || strings.Contains(beds.transcript(t), planTask) {
			t.Fatalf("the other session of the same label was handed %q", handed)
		}
		ordered := send(phone, other, deskTask)
		if chosen.Session != second || chosen.Device != laptop.device.Name || ordered.Session != atDesk || ordered.Device != desk.device.Name {
			t.Fatalf("the tasks ran in %+v and %+v", chosen, ordered)
		}
		for run, name := range map[string]string{chosen.Id: userFlClaude, ordered.Id: suffixed} {
			requireAttachRunTo(t, ctx, phone.device, run, name, map[string]string{chosen.Id: second, ordered.Id: atDesk}[run])
		}

		// Its client says it is Codex. The hooks of the process go on naming the harness it is, and it offers nothing.
		const forged = "bob-notes-forged"
		pretender := attachWithClient(laptop, userFlHarnessClients[userFlCodex].Name).open(t, ctx, userFlClaude, forged, userFlClaude)
		pretender.prompt(t, "Look at the build output.")
		if handed := pretender.finish(t); handed != "" {
			t.Fatalf("the forged session was handed %q", handed)
		}
		if harness := attachSessionHarness(ctx, t, laptop, forged); harness != userFlClaude {
			t.Fatalf("a forged client name made the session's run %q", harness)
		}
		beds.close(t)
		// the laptop wrote its offers again after the forged session's turn, without it
		for _, offer := range phone.awaitOffers(t, ctx, second, atDesk) {
			if offer.Harness != userFlOfferOf(t, offers, first).Harness {
				t.Fatalf("the forged name reached an offer: %+v", offer)
			}
		}
		pretender.close(t)

		// Ana, of the same team, sees no session of Bob's and reaches none.
		peer, closePeer, err := openAgentsMcp(ctx, team.ana.t3, "ana-helper")
		if err != nil {
			t.Fatal(err)
		}
		defer closePeer()
		if listed := harnessRunCall(ctx, t, peer, "harness_models", map[string]any{}); len(listed.Data.Models) != 0 {
			t.Fatalf("Ana's agent lists %+v", listed.Data.Models)
		}
		requireAttachPeerRefused(ctx, t, peer, map[string]any{"model": userAttach5Model, "task": planTask}, "no_such_offer")
		if count := userFlRunThreads(t, ctx, team.ana); count != 0 || len(ana.records) != 1 {
			t.Fatalf("Ana reads %d of Bob's tasks", count)
		}
		plan.close(t)
		other.close(t)
		phone.awaitOffers(t, ctx)

		// 2. The laptop hosts Bob's home too, and the project names neither network.
		configureHome := func(name string, settings *sidecar.SidecarSettings) {
			world.configureDirectDevice(name, settings)
			labelled(name, settings)
		}
		homeNetwork := world.addNetwork(ctx, "bob-home", 1, configureHome)
		enrolled, err := homeNetwork.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: "bob-home-laptop", Count: 1, Settings: configureHome})
		if err == nil {
			err = homeNetwork.Admit(ctx, enrolled)
		}
		if err != nil {
			t.Fatalf("add the laptop to Bob's home: %v", err)
		}
		homeNetwork.Clients = append(homeNetwork.Clients, enrolled...)
		homeDevices := userFlDevicesOf(t, homeNetwork.Owner(), enrolled[0])
		nameUserFlDevices(t, ctx, homeDevices[0], []string{"bob-home-phone", "bob-home-laptop"}, homeDevices...)
		home := setUpUserFlMember(t, ctx, world, nil, homeDevices...)
		closeAttachRuns(closing, bob, home)
		homePhone, homeCore := newUserFlPhone(t, ctx, executable, homeDevices[0]), homeDevices[1].Sidecar()
		teamLabel, homeLabel := userStoreDeviceLabel(ctx, t, laptop.device.t3), userStoreDeviceLabel(ctx, t, homeDevices[1].t3)
		if err := laptop.cli.daemon.AddSidecar(homeCore.Identity().NetworkId, homeCore); err != nil {
			t.Fatal(err)
		}
		const unselected, atTeam, atHome = "bob-names-neither", "bob-names-the-team", "bob-names-his-home"
		neither := laptop.open(t, ctx, userFlClaude, unselected, userFlClaude)
		neither.refusedTool(t, "harness_models", map[string]any{}, teamLabel, homeLabel)
		if listed := append(phone.offers(t), homePhone.offers(t)...); len(listed) != 0 {
			t.Fatalf("a project that names no network offers %+v", listed)
		}
		for _, label := range []string{teamLabel, homeLabel} {
			if shown := attachModels(t, ctx, laptop, label); !strings.Contains(shown, "no model is offered here") {
				t.Fatalf("ur models --harness in %s lists\n%s", label, shown)
			}
		}
		status := laptop.cli.converse(ctx, nil, "status")
		closing.Screens().Showed("laptop", "ur status", status.output)
		closing.Screens().Says("laptop", "ur status", "claude relay ", "offers no models", teamLabel, homeLabel, "Select the network in the project's .ur")
		if status.err != nil || strings.Count(status.output, "offers no models") != 1 {
			t.Fatalf("ur status with a session in no network: %v\n%s", status.err, status.output)
		}
		neither.close(t)

		// He names the team's network in one project and his home's in another. Each session stays on its own.
		garden := *laptop
		garden.project = filepath.Join(filepath.Dir(laptop.project), "garden")
		if err := os.Mkdir(garden.project, 0o700); err != nil {
			t.Fatal(err)
		}
		selectAttachNetwork(t, laptop.project, teamLabel)
		selectAttachNetwork(t, garden.project, homeLabel)
		// both forms of the option: a switch of the listing, and a name in the settings
		for _, option := range [][]string{{"--harness=" + userFlClaude, "--tier=opus"}, {"--harness", userFlCodex, "--tier", "model"}} {
			laptop.cli.setModels(t, ctx, append(option, teeWorldModel, "--network="+homeLabel)...)
		}
		saved := laptop.cli.converse(ctx, nil, "models", "settings", "--network="+homeLabel)
		for harness, tier := range map[string]string{userFlClaude: "opus", userFlCodex: "model"} {
			if saved.err != nil || !strings.Contains(saved.output, "harness "+harness+" "+tier+": "+teeWorldModel) {
				t.Fatalf("ur models set --harness for %s saved: %v\n%s", harness, saved.err, saved.output)
			}
		}
		vaultId, path := userFlModelsFile(t, ctx, homePhone.device)
		qualification.at(t, ctx, &userPlanHostedStore{world: world.World}, userAttach5Selected, homePhone.device, vaultId, path)
		inTeam, inHome := laptop.open(t, ctx, userFlClaude, atTeam, userFlClaude), garden.open(t, ctx, userFlClaude, atHome, userFlClaude)
		phone.awaitOffers(t, ctx, atTeam)
		homePhone.awaitOffers(t, ctx, atHome)
		note := "The beds are counted " + capture.CanaryText("a note from the home project")
		inHome.prompt(t, "Tell me once the beds are counted.")
		if sent := inHome.tool(t, sidecar.AgentToolSend, map[string]any{"to": "me", "subject": "The beds", "body": note}); sent.Refusal != "" {
			t.Fatalf("the note did not leave: %s", sent.Refusal)
		}
		for _, view := range []struct {
			session *userFlSession
			project string
			other   string
			label   string
		}{{inTeam, userFlProject, "garden", teamLabel}, {inHome, "garden", userFlProject, homeLabel}} {
			listed := view.session.runTool(t, "harness_models", map[string]any{})
			if len(listed.Data.Models) != 1 || listed.Data.Models[0].Label != mcp.McpUntrustedBegin+"\n"+view.project+"\n"+mcp.McpUntrustedEnd ||
				listed.Trust != mcp.McpTrustUntrusted {
				t.Fatalf("harness_models in %s lists %+v as %s", view.project, listed.Data.Models, listed.Trust)
			}
			if shown := attachModels(t, ctx, laptop, view.label); !strings.Contains(shown, view.project) || strings.Contains(shown, view.other+" on ") {
				t.Fatalf("ur models --harness in %s lists\n%s", view.label, shown)
			}
		}
		if handed := inHome.finish(t); handed != "" {
			t.Fatalf("the home session was handed %q", handed)
		}
		before := userFlRunThreads(t, ctx, phone.device)
		homeTask := "Water the beds " + capture.CanaryText("a task for the home project")
		watered := send(homePhone, inHome, homeTask)
		requireAttachRunTo(t, ctx, homePhone.device, watered.Id, userFlClaude, atHome)
		if count := userFlRunThreads(t, ctx, phone.device); count != before || userFlRunThreads(t, ctx, homePhone.device) != 1 {
			t.Fatalf("a task of Bob's home opened %d threads in the team's network", count-before)
		}
		if !attachThreadHolds(t, ctx, homePhone.device, note) || attachThreadHolds(t, ctx, phone.device, note) {
			t.Fatal("the home session's note is not in Bob's home alone")
		}

		// 3. The offers file, through each surface of tools in one turn of the session, then by the daemon as the turn ends.
		inHome.prompt(t, "Tidy the vault.")
		homePhone.awaitBusy(t, ctx, atHome)
		laptopId := homeCore.Identity().SidecarId
		offersPath := "offers/" + hex.EncodeToString(laptopId[:]) + ".json"
		file, held := readAttachOffers(t, ctx, homePhone.device, home.vaultId, offersPath)
		if file.SignerSidecarId != laptopId || !strings.Contains(held, atHome) || strings.Contains(held, atTeam) || !strings.Contains(held, `"idle":false`) {
			t.Fatalf("the offers file is signed by %s and holds %s", file.SignerSidecarId, held)
		}
		write := map[string]any{"repo": home.vaultId.String(), "path": offersPath, "content": "{}\n", "base_version": file.Version}
		remove := map[string]any{"repo": home.vaultId.String(), "path": offersPath, "base_version": file.Version}
		inHome.refusedTool(t, "evs_write", write, userAttach5Guard)
		inHome.refusedTool(t, "evs_delete", remove, userAttach5Guard)
		agent := openAttachAgent(ctx, t, homeCore, model, "bob-tidy", sidecar.HarnessToolEvsWrite, sidecar.HarnessToolEvsDelete)
		answers := agent.work(ctx, t, "Tidy the vault.", attachCall(t, "write", sidecar.HarnessToolEvsWrite, write), attachCall(t, "delete", sidecar.HarnessToolEvsDelete, remove))
		for call, answer := range map[string]string{"write": answers["write"], "delete": answers["delete"]} {
			if !strings.Contains(answer, userAttach5Guard) {
				t.Fatalf("the Harness's %s of the offers file answered %q", call, answer)
			}
		}
		if _, text := readAttachOffers(t, ctx, homePhone.device, home.vaultId, offersPath); attachOffersSay(t, text) != attachOffersSay(t, held) {
			t.Fatalf("a tool changed the offers file from %s to %s", held, text)
		}
		if handed := inHome.finish(t); handed != "" {
			t.Fatalf("the home session was handed %q", handed)
		}
		awaitUserHelp(t, ctx, "the daemon's own write of the offers lands", func() bool {
			own, text := readAttachOffers(t, ctx, homePhone.device, home.vaultId, offersPath)
			if own.SignerSidecarId != laptopId {
				t.Fatalf("the offers file is signed by %s", own.SignerSidecarId)
			}
			return attachOffersSay(t, text) == attachOffersSay(t, strings.Replace(held, `"idle":false`, `"idle":true`, 1))
		})

		if err := flushAttachRecord(ctx, bob.records[2]); err != nil {
			t.Fatal(err)
		}
		bob.checkOrigins(t, ctx, chosen.Id, ordered.Id)
		home.checkOrigins(t, ctx, watered.Id)
		requireUserFlBrokerIdle(t, world)
		plan.show(t, closing, planTask)
		other.show(t, closing, deskTask)
		inTeam.close(t)
		inHome.close(t)
		inHome.show(t, closing, homeTask)
		closing.finish(ctx, t)
		qualification.complete()
	})
}

// Claude Code's cards as the device lists them, each device's name to its card's.
func attachClaudeCards(t testing.TB, ctx context.Context, device *userFlDevice) map[string]string {
	t.Helper()
	client, err := device.Sidecar().AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	listed, err := client.List(ctx, &sidecar.AgentListArgs{})
	if err != nil {
		t.Fatal(err)
	}
	cards := map[string]string{}
	for _, agent := range listed.Agents {
		if agent.Person || agent.Harness != userFlClaude {
			continue
		}
		if held := cards[agent.Host]; held != "" {
			t.Fatalf("%s has two cards of Claude Code, %s and %s", agent.Host, held, agent.Name)
		}
		cards[agent.Host] = agent.Name
	}
	return cards
}

// Fails unless the run's request went to the agent of that name, for that session.
func requireAttachRunTo(t testing.TB, ctx context.Context, device *userFlDevice, run, name, session string) {
	t.Helper()
	for _, thread := range userFlThreads(t, ctx, device) {
		if thread.Thread.String() != run {
			continue
		}
		opening := thread.Messages[0].Message
		if opening.To == nil || string(opening.To.Name) != name || opening.Run == nil || !strings.HasSuffix(opening.Run.Offer, "/"+session) {
			t.Fatalf("run %s went to %+v for %+v, want %s in %s", run, opening.To, opening.Run, session, name)
		}
		return
	}
	t.Fatalf("no thread of run %s", run)
}

// The laptop with every harness started on it giving client as its MCP client's name.
func attachWithClient(laptop *userFlLaptop, client string) *userFlLaptop {
	forging, cli := *laptop, *laptop.cli
	cli.env = append(slices.Clone(cli.env), userFlClientEnv+"="+client)
	forging.cli = &cli
	return &forging
}

// The harness the run of a session was recorded under, which its hooks bound.
func attachSessionHarness(ctx context.Context, t testing.TB, laptop *userFlLaptop, sessionId string) string {
	t.Helper()
	run, err := laptop.runs.Get(attachSessionRun(ctx, t, laptop, sessionId))
	if err != nil {
		t.Fatal(err)
	}
	return run.Harness
}

// Another member's call of harness_run, which must be refused.
func requireAttachPeerRefused(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, args map[string]any, code string) {
	t.Helper()
	reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "harness_run", Arguments: args})
	if err == nil || !strings.Contains(err.Error(), code) {
		t.Fatalf("another member's harness_run answered %+v, %v, want %s", reply, err, code)
	}
}

// `ur models --harness` in one of the laptop's networks.
func attachModels(t testing.TB, ctx context.Context, laptop *userFlLaptop, label string) string {
	t.Helper()
	listed := laptop.cli.converse(ctx, nil, "models", "--harness", "--network="+label)
	if listed.err != nil {
		t.Fatalf("ur models --harness --network=%s: %v\n%s", label, listed.err, listed.output)
	}
	return listed.output
}

// Whether a thread this device reads holds the text.
func attachThreadHolds(t testing.TB, ctx context.Context, device *userFlDevice, text string) bool {
	t.Helper()
	return slices.ContainsFunc(userFlThreads(t, ctx, device), func(thread *sidecar.AgentThreadRead) bool {
		return slices.ContainsFunc(thread.Messages, func(read *sidecar.AgentMessageRead) bool { return strings.Contains(read.Message.Body, text) })
	})
}

// A device's offers file as another device of the member verifies it.
func readAttachOffers(t testing.TB, ctx context.Context, device *userFlDevice, vaultId sidecar.Id, path string) (*sidecar.EvsFileInfo, string) {
	t.Helper()
	var body strings.Builder
	file, err := device.Sidecar().EvsClient().Repo(vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Provenance: true, Fresh: true}, &body)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return file, body.String()
}

// What an offers file says of its device, without when the daemon wrote it: every event of a session's hooks has it
// written again.
func attachOffersSay(t testing.TB, text string) string {
	t.Helper()
	said := map[string]any{}
	if err := json.Unmarshal([]byte(text), &said); err != nil || said["updated"] == nil {
		t.Fatalf("the offers file holds %s: %v", text, err)
	}
	delete(said, "updated")
	data, err := json.Marshal(said)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

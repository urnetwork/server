//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-2 (INTEGRATION.md): a release skill costs an agent's first prompt its name and one short description, and its
// text comes only when the agent reads it.

package sidecare2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The most characters a skill's description may hold: it stands in every agent's prompt.
	attach2DescriptionMax = 300

	attach2Steps   = "1. Rinse. 2. Simmer. 3. Salt."
	attach2Support = "I would describe what failed, and you would see each message."
	attach2Message = "message to support"
)

// Every whole message of the run, as the app shows them.
func attach2Shown(events []*sidecar.HarnessEvent) string {
	said := []string{}
	for _, event := range events {
		if event.Type == sidecar.HarnessEventMessageEnd {
			if message := event.Message(); message != nil {
				said = append(said, message.Text())
			}
		}
	}
	return strings.Join(said, "\n")
}

// A release skill's file as the module holds it: its description on one line, and its body.
func readAttach2Skill(t testing.TB, path string) (string, string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.SplitN(string(content), "---\n", 3)
	if len(parts) != 3 || parts[0] != "" {
		t.Fatalf("%s has no front matter", path)
	}
	_, described, found := strings.Cut(parts[1], "description: >-\n")
	if !found {
		t.Fatalf("%s has no folded description", path)
	}
	return strings.Join(strings.Fields(described), " "), parts[2]
}

// Dana's agent works on her recipes with the support skill on. Its first prompt holds the core, then support's name and
// one short description among the areas', and none of support's text. When she asks how writing to support works, the
// agent reads the skill by name, a session of another harness on her laptop reads the same one, and nothing goes to
// support.
func TestE2eUserAttach2(t *testing.T) {
	const model = "recipes"
	module := safetyDisclosureModule(t)
	installed, err := os.ReadFile(filepath.Join(module, "testdata", "skill", "sidecar.local.md"))
	if err != nil {
		t.Fatal(err)
	}
	// an install's file ends with a line for each area skill; the Harness lists the areas in a section of their own
	core, _, listed := strings.Cut(string(installed), "\n- Read `"+sidecar.SkillName+"-")
	if !listed {
		t.Fatal("the installed core skill lists no area skill")
	}
	description, body := readAttach2Skill(t, filepath.Join(module, "skill", sidecar.SupportSkillName, "SKILL.md"))
	closing := newCaseClose(t, "ATTACH-2", nil)
	closing.leaveOut("the agent's model is the laptop's own and no step of the case spends", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads what each prompt and each tool's answer held at the model itself", sidecartest.CaseCheckRecord)
	args := &userParDeskArgs{Who: "dana", Models: []*sidecar.InferManifestModel{userParDeskModel(model, sidecar.HarnessStrengthStrong)}, World: closing.join,
		Device: func(settings *sidecar.SidecarSettings) { settings.Support.ServiceEnabled = true }}
	withUserParDesk(t, "ATTACH-2", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		recipes := desk.repo(ctx, t, map[string]string{"soup.md": desk.canary("Lentil soup: rinse, simmer, salt") + "\n"})
		agent := desk.laptop.open(ctx, t, "dana-recipes", userParDeskModelName(model))

		// 1. An unrelated task.
		task := desk.canary("Number the steps of the lentil soup")
		numbered := desk.script(t, userBot11Said(agent.prompted(task), attach2Steps))
		agent.settled(t, agent.prompt(t, task))
		messages := numbered.request(t, 0).Request.Messages
		if len(messages) == 0 || messages[0].Role != sidecar.InferRoleSystem {
			t.Fatal("the first request opens with no system message")
		}
		salt, system := sidecar.InferCacheSaltCut(messages[0].Text())
		// the Harness's own working rules come before the skills (DESIGN-COMPUTE §7.4's prompt row), and of the skills the core is first
		rules, skills, found := strings.Cut(system, core)
		if !found || strings.Contains(rules, sidecar.SkillName+"-") {
			t.Fatalf("the core skill is not the first in the prompt: %.200q", system)
		}
		line := "\n- " + sidecar.SupportSkillName + ": " + description
		if strings.Count(system, line+"\n") != 1 || !strings.Contains(skills, line+"\n") {
			t.Errorf("the prompt does not list support once, after the core, as %q", line)
		}
		if count := utf8.RuneCountInString(description); count == 0 || attach2DescriptionMax < count ||
			!strings.HasSuffix(description, "in the person's own project, or for helping their customers.") {
			t.Errorf("support's description has %d characters and ends %q", count, description[max(0, len(description)-60):])
		}
		for _, area := range sidecar.SkillSet(&sidecar.SidecarSettings{Skill: desk.laptop.device.Settings.Skill, Support: desk.laptop.device.Settings.Support}) {
			if area.Name != sidecar.SkillName && strings.Count(system, "\n- "+area.Name+": ") != 1 {
				t.Errorf("the prompt lists %s %d times", area.Name, strings.Count(system, "\n- "+area.Name+": "))
			}
		}
		requireAttach2NoBody(t, "the first prompt", messages, body)

		// 2. The body, for the task that needs it, through the Harness's own read tool.
		ask := desk.canary("How would you write to support for me? Tell me, and send nothing")
		const read = "attach2-read"
		told := desk.script(t,
			agent.prompted(ask, &computetest.ScriptedToolCall{Id: read, Name: sidecar.HarnessToolSkillRead, Arguments: `{"name":"` + sidecar.SupportSkillName + `"}`}),
			agent.after(read, &computetest.ScriptedTurn{Text: []string{attach2Support}}))
		shown := attach2Shown(agent.settled(t, agent.prompt(t, ask)))
		requireAttach2NoBody(t, "the prompt that asks about support", told.request(t, 0).Request.Messages, body)
		after := told.request(t, 1).Request.Messages
		index := slices.IndexFunc(after, func(message *sidecar.InferMessage) bool { return message.ToolCallId == read })
		if index < 0 || len(after[index].Parts) == 0 {
			t.Fatalf("the Harness's skill_read answered nothing: %+v", after[len(after)-1])
		}
		// the Harness's meter follows the turn's last answer as a part of its own (Q-HSTR-17)
		answered := after[index].Parts[0].Text
		if answered != body {
			t.Fatalf("the Harness's skill_read did not answer the release's body of %d bytes: %q", len(body), answered)
		}
		// the prompt itself stays as it was: the skill came with the task, not into the prefix
		if laterSalt, later := sidecar.InferCacheSaltCut(after[0].Text()); later != system || laterSalt != salt {
			t.Error("reading a skill changed the system message")
		}

		// The same name through MCP, from another harness's session on the laptop.
		outside, closeOutside, err := openAgentsMcp(ctx, desk.laptop.device, "outside")
		if err != nil {
			t.Fatal(err)
		}
		defer closeOutside()
		reply, err := outside.CallTool(ctx, &mcpclient.CallToolParams{Name: sidecar.HarnessToolSkillRead, Arguments: map[string]any{"name": sidecar.SupportSkillName}})
		if err != nil || reply.IsError {
			t.Fatalf("MCP's skill_read: %v, %+v", err, reply)
		}
		encoded, err := json.Marshal(reply.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var envelope struct {
			Trust mcp.McpTrust `json:"trust"`
			Data  struct {
				Name string `json:"name"`
				Text string `json:"text"`
			} `json:"data"`
		}
		if err := json.Unmarshal(encoded, &envelope); err != nil || envelope.Trust != mcp.McpTrustOwn ||
			envelope.Data.Name != sidecar.SupportSkillName || envelope.Data.Text != answered {
			t.Fatalf("MCP's skill_read gave %s as %s, which is not the Harness's skill: %v", envelope.Data.Name, envelope.Trust, err)
		}

		// Nothing went to support, or waits to.
		support, err := desk.laptop.core.Support()
		if err != nil {
			t.Fatal(err)
		}
		sent := func(ctx context.Context) ([]string, error) {
			waiting, err := support.Outbox(ctx)
			if err != nil {
				return nil, err
			}
			items, err := support.List(&sidecar.SupportListArgs{Scope: "member"})
			return slices.Concat(slices.Repeat([]string{"in the outbox"}, len(waiting)), slices.Repeat([]string{"in the conversation"}, len(items))), err
		}
		if messages, err := sent(ctx); err != nil || len(messages) != 0 {
			t.Fatalf("Dana's support holds %q: %v", messages, err)
		}
		closing.Effects().Refused(attach2Message, "what Dana asked not to send")
		closing.Effects().Read(attach2Message, sent)
		for _, capture := range [][]string{desk.stores.RequestLog(""), desk.unreadable.RequestLog("")} {
			if sent := slices.DeleteFunc(slices.Clone(capture), func(request string) bool {
				return !strings.Contains(request, "/support") && !strings.Contains(request, "/feedback")
			}); len(sent) != 0 {
				t.Errorf("a request went to support: %q", sent)
			}
		}
		closing.Screens().Showed("phone", "the soup's file", desk.read(ctx, t, recipes, "soup.md").body)
		closing.Screens().Says("phone", "the soup's file", "Lentil soup: rinse, simmer, salt")
		closing.Screens().Showed("laptop", "the agent's run", shown)
		closing.Screens().Says("laptop", "the agent's run", task, attach2Steps, ask, attach2Support)
		agent.finish(t)
		desk.outage(ctx, t, recipes, "soup.md")
		closing.finish(ctx, t)
	})
}

// None of a skill's body is in the messages: neither whole nor any line of it that says something.
func requireAttach2NoBody(t testing.TB, where string, messages []*sidecar.InferMessage, body string) {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if line = strings.TrimSpace(line); utf8.RuneCountInString(line) < 24 {
			continue
		}
		for _, message := range messages {
			if strings.Contains(message.Text(), line) {
				t.Errorf("%s holds the skill's line %q", where, line)
			}
		}
	}
}

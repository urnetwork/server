//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BOT-4 from the command line: the desk holds a conversation, and Dana lists, reads, exports and erases it with stock ur
// on her enrolled laptop.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

const (
	bot4CliAddress = "lighting@rehearsal.example"
	bot4CliPrompt  = "Ask " + bot4CliAddress + " about " + bot4Phrase + "."
	bot4CliAnswer  = "The lighting desk confirms the small room."
	bot4CliPass    = "Dana's fixture laptop pass"
)

// The world stock ur reaches: the binary's own synthetic hosts, behind the fixture's private TLS ingress.
func newUserBot4CliWorld(t testing.TB) (*World, *sidecar.SidecarSettings) {
	t.Helper()
	hosts, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	client := sidecar.DefaultSidecarSettings()
	if err := hosts.ApplyServiceUrls(client); err != nil {
		t.Fatal(err)
	}
	origin, err := url.Parse(client.ApiUrl)
	if err != nil || !strings.HasPrefix(origin.Host, "api.") || !strings.HasSuffix(origin.Hostname(), ".example") {
		t.Fatalf("the test and ur need one synthetic .example host table: %v", err)
	}
	settings := DefaultWorldSettings()
	settings.CaseClose = caseCloseRunning.Load()
	settings.Hosts.DnsRoot = client.UserRoot + "."
	settings.T3 = sidecart3.DefaultT3WorldSettings()
	settings.T3.Domain = strings.TrimPrefix(origin.Host, "api.")
	settings.T3.Sidecar.ApiOrigin = client.ApiUrl
	settings.T3.Sidecar.AuthOrigin = client.AuthUrl
	settings.T3.Sidecar.ServiceOriginFormat = "https://%s." + settings.T3.Domain
	settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	settings.ProSidecarLimits["config_bases_per_min"] = 6000
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
	return NewWorld(t, settings), client
}

// Dana's laptop: stock ur's own daemon, unlocked at its terminal, enrolled with a one-use key and approved from her desk.
// Answers the identity it enrolled as too.
func bindUserBot4Laptop(ctx context.Context, t testing.TB, world *World, client *sidecar.SidecarSettings, network *WorldNetwork,
	binary string) (*s5NativeUr, *sidecar.SidecarIdentityBinding) {
	t.Helper()
	laptop := startUserStartSelectionDaemon(ctx, t, newUserStartSelectionProfile(t, binary, world, client, t.TempDir()))
	t.Cleanup(laptop.close)
	if err := laptop.waitReady(ctx); err != nil {
		t.Fatalf("Dana's laptop did not start: %v", err)
	}
	runUserStartSelectionTerminal(ctx, t, laptop, laptop.dir, "unlock", "pass: ", bot4CliPass)
	name, _, ok := model.GetNetworkAdminUserAuth(ctx, network.NetworkId)
	if !ok {
		t.Fatal("Dana's network has no owner")
	}
	bearer := "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, name, false, false).Testing_Sign()
	binding := enrollUserStartSelectionNetwork(ctx, t, laptop, world, network, bearer)
	approveUserStartSelectionDevice(ctx, t, network.Owner(), binding, network.MemberId())
	awaitUserStartSelectionNetworks(ctx, t, laptop, binding)
	return laptop, binding
}

// Runs ur on the laptop's terminal and answers its one question. shown is what the command must print before it asks;
// what it printed to stdout comes back.
func answerUserBot4Cli(ctx context.Context, t testing.TB, laptop *s5NativeUr, shown, answer string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	output, err := answerUserCliPrompt(t, laptop.command(ctx, args...), shown, "[y/N] ", answer, nil)
	return string(output), err
}

// The run's id opens each line of the laptop's list.
func userBot4CliRunLine(t testing.TB, output string, runId sidecar.Id) string {
	t.Helper()
	lines := strings.Split(output, "\n")
	at := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, runId.String()+"  ") })
	if at < 0 {
		return ""
	}
	return lines[at]
}

// The desk's conversation reaches the laptop whole: its list, each call rebuilt to its recorded hash, and its export.
// While the desk has it open the laptop may not continue it, nor afterwards on a model the laptop does not have. What
// Dana erases there is gone from the desk too.
func TestE2eUserBot4Terminal(t *testing.T) {
	run := newUserVariantRun(t, "BOT-4", "hosted")
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	requireLoopbackOnly(t, "BOT-4's terminal")
	closing := newCaseClose(t, "BOT-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		scripted := newUserBot4Model(t, false,
			userBot4Turn(bot4DeskModel, bot4CliPrompt, bot4CliAnswer), userBot4Turn(bot4DeskModel, bot4SecondPrompt, bot4SecondAnswer))
		sidecar.UseInferReleaseManifestForTest(t, scripted.Manifest())
		world, client := newUserBot4CliWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-terminal", 1, nil)
		if err != nil {
			world.FailProgress(t, "enroll Dana's desk", err, nil)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable hosted vault storage: %v", err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		desk := network.Owner().Sidecar()
		record := userBot4Record(t, desk)
		if err := record.BindMemberReplica(network.Owner().Follower().Client(), desk.EvsClient()); err != nil {
			t.Fatal(err)
		}
		if err := record.PrepareDirectWrites(ctx); err != nil {
			t.Fatal(err)
		}
		agent, err := userBot4Harness(t, desk, scripted).NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-at-desk", Model: bot4DeskModel})
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		userBot4Prompt(ctx, t, agent, bot4CliPrompt)
		userBot4Prompt(ctx, t, agent, bot4SecondPrompt)
		userBot4ModelCalls(t, "the desk's conversation", scripted, 2)
		userBot4Flush(ctx, t, record)
		runId := agent.Run().Id()

		laptop, binding := bindUserBot4Laptop(ctx, t, world, client, network, binary)
		// before the world, whose api its daemon would go on asking
		defer laptop.close()
		// ur prints the refusal and fails: the desk has the conversation open, and the refusal names it
		awaitUserBot4CliRefusal(ctx, t, laptop, "run "+runId.String()+" is live: device:"+desk.Identity().SidecarId.String()+" holds it",
			"harness", "continue", runId.String())
		agent.Close()
		// a chaos run loses evs's answer to what the laptop's erasure writes to the vault
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1, vaultId))
		userBot4CliActs(ctx, t, laptop, record, vaultId, runId, &userBot4CliRun{model: bot4DeskModel,
			prompts: []string{bot4CliPrompt, bot4SecondPrompt}, kept: []string{bot4Phrase, bot4CliAnswer, bot4SecondAnswer}, hidden: []string{bot4CliAddress}})
		disturbed()
		const listed = "conversation in the laptop's list"
		closing.Effects().Did(listed, runId.String())
		closing.Effects().Read(listed, func(ctx context.Context) ([]string, error) {
			output, err := laptop.run(ctx, "harness", "runs")
			if err != nil {
				return nil, err
			}
			runs := []string{}
			for _, line := range strings.Split(output, "\n") {
				if id, _, found := strings.Cut(line, "  "); found {
					if _, err := sidecar.ParseId(id); err == nil {
						runs = append(runs, id)
					}
				}
			}
			return runs, nil
		})
		closing.Screens().Reads("laptop", "ur harness runs", func(ctx context.Context) (string, error) { return laptop.run(ctx, "harness", "runs") })
		closing.Screens().Says("laptop", "ur harness runs", runId.String())
		showUserBotAgents(closing, "desk", "the conversation", []string{bot4CliAnswer, bot4SecondAnswer}, bot4CliAnswer)
		plantUserBotWords(closing, map[string][]string{"an answer": {bot4CliAnswer, bot4SecondAnswer}})
		expectUserBotNetwork(closing, network, []string{bot4CliAnswer, bot4SecondAnswer},
			map[sidecar.Id]string{desk.Identity().SidecarId: "desk", binding.SidecarId: "laptop"},
			"repo_create(vault) by desk", "repo_create(agents) by desk", "repo_create(agent) by desk", "sidecar_admit by desk",
			// the laptop's own admin row of the vault, for its erasure (RECORD.md 8)
			"repo_admin by laptop")
		closing.finish(ctx, t)
		run.Complete()
	})
}

// What a conversation on another device of Dana's holds, for the laptop's commands to be checked against.
type userBot4CliRun struct {
	model   string
	prompts []string
	// what its export keeps, and what the export may not carry
	kept   []string
	hidden []string
}

// Runs a command that must fail until it fails with want: the laptop reads the vault in its own time.
func awaitUserBot4CliRefusal(ctx context.Context, t testing.TB, laptop *s5NativeUr, want string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	answered := ""
	if err := s5Wait(ctx, func() error {
		output, err := laptop.run(ctx, args...)
		if err == nil {
			return errors.New("the command did what it must refuse")
		}
		if !strings.Contains(output, want) {
			// a command the deadline cut short says nothing of what the others answered
			if ctx.Err() == nil {
				answered = strings.TrimSpace(output)
			}
			return fmt.Errorf("the command answered %q", answered)
		}
		return nil
	}); err != nil {
		t.Fatalf("ur %v, wanted %q: %v", args, want, err)
	}
}

// The laptop lists the closed run, checks its calls, asks before it continues or exports it, and erases it, all with
// stock ur. record is another device's, which reads what is left.
func userBot4CliActs(ctx context.Context, t testing.TB, laptop *s5NativeUr, record *sidecar.SidecarRecord, vaultId, runId sidecar.Id, run *userBot4CliRun) {
	t.Helper()
	list, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	if err := s5Wait(list, func() error {
		output, err := laptop.run(list, "harness", "runs")
		if err != nil {
			return err
		}
		if userBot4CliRunLine(t, output, runId) == "" {
			return errors.New("the laptop's list does not hold the run")
		}
		return nil
	}); err != nil {
		t.Fatalf("ur harness runs: %v", err)
	}

	// off a terminal the command shows the run's shape and checks its calls, and prints none of its text
	for call := range run.prompts {
		output, err := laptop.run(ctx, "harness", "show", runId.String(), fmt.Sprintf("--call=%d", call+1))
		if err != nil {
			t.Fatalf("ur harness show, call %d: %v", call+1, err)
		}
		if !strings.Contains(output, fmt.Sprintf("run %s, call %d of %d: %s, renderer ", runId, call+1, len(run.prompts), sidecar.SessionCheckVerified)) ||
			strings.Contains(output, "fault") {
			t.Fatalf("call %d did not rebuild to its recorded hash:\n%s", call+1, output)
		}
		for _, text := range append(slices.Clone(run.prompts), run.kept...) {
			if strings.Contains(output, text) {
				t.Fatalf("ur harness show printed the run's text off a terminal:\n%s", output)
			}
		}
	}

	awaitUserBot4CliRefusal(ctx, t, laptop, "this needs a terminal", "harness", "continue", runId.String())
	plan := "  model: " + run.model + "\n"
	if output, err := answerUserBot4Cli(ctx, t, laptop, plan, "n", "harness", "continue", runId.String()); err != nil || !strings.Contains(output, "nothing was started") {
		t.Fatalf("Dana's no to the continuation: %v\n%s", err, output)
	}
	if output, err := answerUserBot4Cli(ctx, t, laptop, plan, "y", "harness", "continue", runId.String()); err == nil || strings.Contains(output, "continuing run") {
		t.Fatalf("the laptop continued on a model it does not have: %v\n%s", err, output)
	}

	path := filepath.Join(t.TempDir(), "session.jsonl")
	if _, err := answerUserBot4Cli(ctx, t, laptop, "Export run "+runId.String()+" as a Pi session", "y",
		"harness", "export", runId.String(), "--out="+path); err != nil {
		t.Fatalf("ur harness export: %v", err)
	}
	exported, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range run.kept {
		if !strings.Contains(string(exported), text) {
			t.Fatal("the export lost a part of the conversation")
		}
	}
	for _, text := range run.hidden {
		if strings.Contains(string(exported), text) {
			t.Fatal("the export carries an address from the conversation")
		}
	}

	erase := []string{"record", "erase", "--run=" + runId.String(), "--context"}
	listed, err := laptop.run(ctx, append(slices.Clone(erase), "--dry-run")...)
	if err != nil || !strings.Contains(listed, " entries to erase\n") {
		t.Fatalf("list what the erasure takes: %v\n%s", err, listed)
	}
	checkUserBot4CliRun(ctx, t, record, vaultId, runId, sidecar.RecordEntryLive)
	if output, err := answerUserBot4Cli(ctx, t, laptop, "Each body's key goes for good", "y", erase...); err != nil || !strings.Contains(output, "erased ") {
		t.Fatalf("ur record erase: %v\n%s", err, output)
	}
	checkUserBot4CliRun(ctx, t, record, vaultId, runId, sidecar.RecordEntryErased)
	if output, err := laptop.run(ctx, "harness", "show", runId.String(), "--call=1"); err == nil && strings.Contains(output, ": "+string(sidecar.SessionCheckVerified)) {
		t.Fatalf("the laptop still rebuilds the erased context:\n%s", output)
	}
	t.Log("stock ur listed, checked, exported and erased the run")
}

// Waits until every node of the run reads in the wanted state on another device, from its own copy of the vault.
func checkUserBot4CliRun(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId, runId sidecar.Id, want sidecar.RecordEntryState) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the run's nodes to read "+string(want), func(ctx context.Context) (bool, error) {
		view, err := record.SessionReader().Open(ctx, vaultId, runId)
		if err != nil {
			return false, err
		}
		if len(view.Nodes) == 0 {
			return false, errors.New("the run has no nodes")
		}
		return !slices.ContainsFunc(view.Nodes, func(node *sidecar.SessionReadNode) bool { return node.State != want }), nil
	})
}

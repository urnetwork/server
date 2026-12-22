//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SCRUB-15 with stock ur on Dana's enrolled laptop: what she exported and disclosed before she redacts a token is named
// from her record, and what she exports after it holds markers. QD-2021 and QD-2050 set the rule the case holds: the
// record keeps an export's time and disclosure and no file's name, the list is this device's own, the sealed history
// stays, and an original that holds a redacted value is refused rather than changed.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userScrub15Recipient = "Ben at the staging desk"
	userScrub15Purpose   = "He checks the staging run."
	userScrub15Answer    = "The staging desk answered."
	userScrub15Second    = "The second box answered too."
	// what a marker starts with on the laptop, which never asked about the token: Dana gave it the string herself
	userScrub15Marker = "[REDACTED:redact:"
)

// The names a provider's private reasoning has in a run or a transcript.
var userScrub15Private = []string{"encrypted_reasoning", "encrypted_content", "sidecarPlanReasoning", "sidecar_plan_carry"}

// How ur names an earlier copy: what it was, when, and its disclosure entry.
var userScrub15Named = regexp.MustCompile(`The (export|disclosure packet for [^(]*?) recorded on (\S+) \(([0-9a-f-]+)\) may still contain this text\.`)

// SCRUB-15's laptop and the desk that reads the same vault.
type userScrub15World struct {
	laptop *userVariantNative
	record *sidecar.SidecarRecord
	vault  sidecar.Id
	token  string
	// where ur wrote the copies that left before the redaction
	directory string
}

// A synthetic token in a vendor's own form, which a run asks about.
func userScrub15Token() string {
	return "ghp_" + strings.Join([]string{"Rk3Vn8Tq5Zd1", "Mb6Yw2Hs9Lc4", "Xp7Gf0Ja5Ue3"}, "")
}

// Fails for each form of the token that the export holds, as written and with its encoded values opened.
func (self *userScrub15World) checkClean(t testing.TB, what string, written []byte) {
	t.Helper()
	text := append(slices.Clone(written), openedUserScrub15Lines(t, written)...)
	capture := sidecartest.NewPrivacyCapture()
	capture.Forbid("the redacted token", []byte(self.token))
	capture.Add(sidecartest.PrivacyClassExport, what, text)
	for _, finding := range capture.Scan() {
		t.Errorf("%s holds the redacted token: %s", what, finding)
	}
	for _, name := range userScrub15Private {
		if strings.Contains(string(text), name) {
			t.Errorf("%s holds the private reasoning field %s", what, name)
		}
	}
	if !strings.Contains(string(text), userScrub15Marker) {
		t.Errorf("%s holds no marker where the token was", what)
	}
}

// Runs ur with an answer to its one question, and reads the file it wrote.
func (self *userScrub15World) export(ctx context.Context, t testing.TB, question, name string, args ...string) []byte {
	t.Helper()
	path := filepath.Join(self.directory, name)
	terminal := self.laptop.Terminal(ctx, t, append(args, "--out="+path)...)
	if shown := terminal.Await("[y/N] "); !strings.Contains(shown, question) {
		t.Fatalf("ur %v asked %q", args[:2], shown)
	}
	terminal.Answer("y")
	terminal.Finish()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read what ur %v wrote: %v", args[:2], err)
	}
	return data
}

// The disclosures Dana's vault holds, oldest first, as her desk reads them.
func (self *userScrub15World) disclosures(ctx context.Context, t testing.TB) map[sidecar.Id]*protocol.DisclosureBody {
	t.Helper()
	bodies := map[sidecar.Id]*protocol.DisclosureBody{}
	for _, entry := range userScrubEntries(ctx, t, self.record.Reader(), self.vault, sidecar.RecordKindDisclosure) {
		body := &protocol.DisclosureBody{}
		if err := proto.Unmarshal(entry.Opened, body); err != nil {
			t.Fatalf("the disclosure %s does not open: %v", entry.EntryId, err)
		}
		bodies[entry.EntryId] = body
	}
	return bodies
}

// Dana types the token at ur redact, which shows none of it, and answers yes. What ur showed comes back.
func (self *userScrub15World) redact(ctx context.Context, t testing.TB) string {
	t.Helper()
	terminal := self.laptop.Terminal(ctx, t, "redact")
	terminal.Await("String to redact (not shown): ")
	terminal.Answer(self.token)
	shown := terminal.Await("[y/N] ")
	terminal.Answer("y")
	shown += terminal.Finish()
	if strings.Contains(terminal.screen(), self.token) {
		t.Error("ur redact showed the token")
	}
	return shown
}

// The entry of Dana's desk run that holds the token as she wrote it.
func (self *userScrub15World) holding(ctx context.Context, t testing.TB, runId sidecar.Id) sidecar.Id {
	t.Helper()
	view, err := self.record.SessionReader().Open(ctx, self.vault, runId)
	if err != nil {
		t.Fatalf("open the desk's run: %v", err)
	}
	at := slices.IndexFunc(view.Nodes, func(node *sidecar.SessionReadNode) bool {
		return node.Body != nil && strings.Contains(string(node.Body.GetItem()), self.token)
	})
	if at < 0 {
		t.Fatal("no entry of the desk's run holds the token Dana kept")
	}
	return view.Nodes[at].EntryId
}

// Dana answers Keep on her desk for the token her run asked about, so the run's next words are sealed as she wrote them.
func keepUserScrub15(t testing.TB, desk *sidecar.Sidecar) {
	t.Helper()
	list, err := desk.Redactions()
	if err != nil {
		t.Fatal(err)
	}
	view, err := list.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Entries) != 1 || view.Entries[0].State != sidecar.RedactionStateAsked || view.Entries[0].Rule != "github-pat" {
		t.Fatalf("the desk's list after the first words is %+v", view.Entries)
	}
	if _, err := list.Decide([]*sidecar.RedactionDecision{{EntryId: view.Entries[0].Id, Answer: sidecar.RedactionAnswerKeep}}); err != nil {
		t.Fatalf("keep the token on the desk: %v", err)
	}
}

// Dana exports a run that holds a token and opens it for Ben, then redacts the token on the same laptop. ur names both
// copies from the record, with the files moved where no search of the disk would tell, and every later export masks it.
func TestE2eUserScrub15(t *testing.T) {
	run := newUserVariantRun(t, "SCRUB-15", "default")
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	requireLoopbackOnly(t, "SCRUB-15")
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		token := userScrub15Token()
		privacy.Capture.AddSecret("Dana's token", []byte(token))
		first, second := "Try "+token+" on the staging desk.", "Now try "+token+" on the second box."
		scripted := newUserBot4Model(t, false, userBot4Turn(bot4DeskModel, first, userScrub15Answer), userBot4Turn(bot4DeskModel, second, userScrub15Second))
		sidecar.UseInferReleaseManifestForTest(t, scripted.Manifest())
		world, client := newUserBot4CliWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-redacts", 1, nil)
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
		agent, err := userBot4Harness(t, desk, scripted).NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-staging", Model: bot4DeskModel})
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		userBot4Prompt(ctx, t, agent, first)
		keepUserScrub15(t, desk)
		userBot4Prompt(ctx, t, agent, second)
		userBot4ModelCalls(t, "the desk's run", scripted, 2)
		userBot4Flush(ctx, t, record)
		runId := agent.Run().Id()
		agent.Close()

		native := enrollUserBot4Laptop(ctx, t, world, client, network, binary)
		scrub := &userScrub15World{record: record, vault: vaultId, token: token, directory: t.TempDir(),
			laptop: &userVariantNative{s5NativeUr: native, Name: "laptop", world: &userVariantWorld{Settings: DefaultUserVariantSettings(userVariantHosted)}}}
		if err := s5Wait(ctx, func() error {
			output, err := native.run(ctx, "harness", "runs")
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

		// the two copies that leave with the token in them
		exportArgs := []string{"harness", "export", runId.String()}
		openArgs := []string{"record", "open", "--entry=" + scrub.holding(ctx, t, runId).String(), "--recipient=" + userScrub15Recipient, "--purpose=" + userScrub15Purpose}
		if before := scrub.export(ctx, t, "Export run "+runId.String()+" as a Pi session", "run-12.jsonl", exportArgs...); !strings.Contains(string(before), token) {
			t.Fatal("the first export holds no token, so there is nothing to name")
		}
		if packet := scrub.export(ctx, t, "Open the bodies of 1 entries of your vault for ", "staging.packet", openArgs...); !strings.Contains(string(packet), token) {
			t.Fatal("the disclosure packet holds no token")
		}
		left := scrub.disclosures(ctx, t)
		if len(left) != 2 {
			t.Fatalf("the vault holds %d disclosures, want the export's and the packet's", len(left))
		}
		// moved away and renamed, so that only the record can tell of them
		moved := t.TempDir()
		for name, other := range map[string]string{"run-12.jsonl": "notes-one", "staging.packet": "notes-two"} {
			if err := os.Rename(filepath.Join(scrub.directory, name), filepath.Join(moved, other)); err != nil {
				t.Fatal(err)
			}
		}

		// 1. the redaction names both
		shown := scrub.redact(ctx, t)
		named := map[string]int{}
		for _, row := range userScrub15Named.FindAllStringSubmatch(shown, -1) {
			named[row[3]]++
			id, err := sidecar.ParseId(row[3])
			if err != nil {
				t.Fatalf("ur named no entry in %q: %v", row[0], err)
			}
			body := left[id]
			if at, err := time.Parse(time.RFC3339, row[2]); err != nil || time.Since(at) < 0 || 10*time.Minute < time.Since(at) {
				t.Errorf("ur dates a copy %s: %v", row[2], err)
			}
			switch {
			case body == nil:
				t.Errorf("ur named %s, no disclosure of the vault", id)
			case body.GetAct() == sidecar.RecordDisclosureActExport && row[1] == "export":
			case body.GetAct() == sidecar.RecordDisclosureActOpening && row[1] == "disclosure packet for "+userScrub15Recipient:
			default:
				t.Errorf("ur named the disclosure of act %d as %q", body.GetAct(), row[1])
			}
		}
		if len(named) != 2 {
			t.Errorf("ur named %d earlier copies, want both:\n%s", len(named), shown)
		}
		for id, count := range named {
			if count != 1 {
				t.Errorf("ur named %s %d times", id, count)
			}
		}
		for _, text := range []string{"Added to the redaction list on this device.", "Earlier history has not been rewritten.", "Original copies may still contain this text."} {
			if !strings.Contains(shown, text) {
				t.Errorf("ur redact did not say %q:\n%s", text, shown)
			}
		}
		for _, text := range []string{"run-12", "staging.packet", scrub.directory, moved, "notes-one", "notes-two"} {
			if strings.Contains(shown, text) {
				t.Errorf("ur redact named the file or folder %s", text)
			}
		}
		output, err := native.run(ctx, "redactions")
		if err != nil || !strings.Contains(output, "kept on this device alone") || !strings.Contains(output, "  redact (redact)  redact") || strings.Contains(output, token) {
			t.Errorf("ur redactions: %v\n%s", err, output)
		}
		outageUserScrub15(ctx, t, world, record, vaultId, run)

		// 2. the same export again
		after := scrub.export(ctx, t, "Export run "+runId.String()+" as a Pi session", "run-12-again.jsonl", exportArgs...)
		scrub.checkClean(t, "the second export", after)
		if !strings.Contains(string(after), "Now try "+userScrub15Marker) {
			t.Error("the second export has no marker where Dana's second words named the token")
		}
		if !strings.Contains(string(after), userScrub15Answer) || !strings.Contains(string(after), userScrub15Second) {
			t.Error("the second export lost the run's answers")
		}
		// 3. and the whole vault, bodies and all
		vault := scrub.export(ctx, t, "Export "+sidecar.RecordLogNameVault+": ", "vault.jsonl", "record", "export", "--log="+sidecar.RecordLogNameVault, "--bodies")
		scrub.checkClean(t, "the vault's export", vault)
		checkUserScrub15Lines(t, vault, runId, token)

		// an original cannot be masked, so ur refuses it and leaves no file
		refused := filepath.Join(scrub.directory, "refused.packet")
		terminal := scrub.laptop.Terminal(ctx, t, append(slices.Clone(openArgs), "--out="+refused)...)
		terminal.Await("[y/N] ")
		terminal.Answer("y")
		if words, err := terminal.End(); err == nil || !strings.Contains(words, "private or unreadable record body") || strings.Contains(words, token) {
			t.Errorf("ur record open of the redacted original: %v\n%s", err, words)
		}
		if _, err := os.Stat(refused); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the refused opening left a file: %v", err)
		}
		if count := len(scrub.disclosures(ctx, t)); count != 4 {
			t.Errorf("the vault holds %d disclosures after two more exports and a refused opening, want 4", count)
		}
		// the sealed history is as it was: nothing pretends that it was rewritten
		scrub.holding(ctx, t, runId)
		privacy.Check(ctx, t)
		run.Complete()
	})
}

// Each line of the vault's export that belongs to the run and was masked says so and carries no opening, whose salt and
// signed body would still prove the original.
func checkUserScrub15Lines(t testing.TB, data []byte, runId sidecar.Id, token string) {
	t.Helper()
	masked := 0
	for index, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := map[string]any{}
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatalf("line %d of the vault's export: %v", index+1, err)
		}
		if _, found := fields["redacted"]; !found {
			continue
		}
		masked++
		for _, name := range []string{"body", "salt", "entry_version"} {
			if _, found := fields[name]; found {
				t.Errorf("line %d is masked and still carries %s", index+1, name)
			}
		}
		if text := openedUserScrub15Lines(t, []byte(line)); !strings.Contains(text, "[REDACTED:") || strings.Contains(text, token) {
			t.Errorf("line %d says it is masked and is not", index+1)
		}
	}
	if masked == 0 {
		t.Errorf("no line of the vault's export for run %s says it was masked", runId)
	}
}

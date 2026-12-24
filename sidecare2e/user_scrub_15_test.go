//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SCRUB-15 with stock ur on Dana's enrolled laptop: what she exported and disclosed before she redacts a token is named
// from her record, and what she exports after it holds markers. The record keeps an export's time and disclosure and no
// file's name (QD-2050). Her laptop shares the redaction with her desk and rewrites her history behind it, so what it
// opens afterwards is the marker, with nothing that would prove the original (DESIGN-COMPUTE 37.9).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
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
	// what a marker starts with: the laptop has the token from the desk's list, by the rule that found it there
	userScrub15Marker = "[REDACTED:github-pat:"
)

// The names a provider's private reasoning has in a run or a transcript.
var userScrub15Private = []string{"encrypted_reasoning", "encrypted_content", "sidecarPlanReasoning", "sidecar_plan_carry"}

// How ur names an earlier copy: what it was, when, and its disclosure entry.
var userScrub15Named = regexp.MustCompile(`The (export|disclosure packet for [^(]*?) recorded on (\S+) \(([0-9a-f-]+)\) may still contain this text\.`)

// One entry's row of ur redactions, by the start of its id.
var userScrub15Row = regexp.MustCompile(`(?m)^  ([0-9a-f]{12})  `)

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

// Runs ur redactions on the laptop until it shows each of parts of the entry entryId, and answers all it showed.
func (self *userScrub15World) awaitListed(ctx context.Context, t testing.TB, entryId string, parts ...string) string {
	t.Helper()
	shown := ""
	defer func() {
		if t.Failed() {
			t.Logf("ur redactions last showed\n%s", strings.ReplaceAll(shown, self.token, "[the token]"))
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, 2*userRedactShareWait, "ur redactions to show "+strings.Join(parts, " and "), func(ctx context.Context) (bool, error) {
		output, err := self.laptop.run(ctx, "redactions")
		if err != nil {
			return false, err
		}
		shown = output
		for _, line := range strings.Split(output, "\n") {
			if strings.HasPrefix(line, "  "+entryId[:12]+"  ") && !slices.ContainsFunc(parts, func(part string) bool { return !strings.Contains(line, part) }) {
				return true, nil
			}
		}
		return false, nil
	})
	if strings.Contains(shown, self.token) || strings.Contains(shown, "kept on this device alone") {
		t.Errorf("ur redactions shows the token, or a list of the laptop's own:\n%s", shown)
	}
	return shown
}

// Has the desk seal the redaction key to the laptop, which was enrolled after the key was made and asks for it once its
// daemon read the key's record: the desk's keeper looks for what her other devices ask by itself every few minutes, and
// here every second until the laptop holds it.
func sealUserScrub15Key(ctx context.Context, t testing.TB, desk *sidecar.Sidecar, laptop sidecar.Id) {
	t.Helper()
	keeper, err := desk.DeviceSealKeeper()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultWithinT3(t, ctx, 2*userRedactShareWait, "the redaction key to be sealed to the laptop", func(ctx context.Context) (bool, error) {
		engine, _ := desk.ConfigFollower().StandingPolicy()
		repoIds := slices.DeleteFunc(engine.State().RepoIds(), func(repoId sidecar.Id) bool {
			return engine.State().Repo(repoId).GetKind() != protocol.RepoKind_REPO_KIND_SECRET
		})
		if len(repoIds) == 0 {
			return false, nil
		}
		if 1 < len(repoIds) {
			return false, fmt.Errorf("Dana's network has %d secret repos, want the one of her redaction key", len(repoIds))
		}
		select {
		case <-ctx.Done():
			return false, nil
		case <-time.After(time.Second):
		}
		if _, err := keeper.SyncRepo(ctx, repoIds[0]); err != nil {
			if churnLoadTransient(err) != "" {
				return false, nil
			}
			return false, err
		}
		var content bytes.Buffer
		if _, err := desk.EvsClient().Repo(repoIds[0]).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userScrub18KeyFile, Fresh: true}, &content); err != nil {
			return false, err
		}
		record := struct {
			Epochs []struct{ Value sidecar.DeviceSealedSecret }
		}{}
		if err := json.Unmarshal(content.Bytes(), &record); err != nil {
			return false, err
		}
		for _, epoch := range record.Epochs {
			if !slices.Contains(epoch.Value.Holders(), laptop) {
				return false, nil
			}
		}
		return len(record.Epochs) != 0, nil
	})
}

// Dana answers Keep on her desk for the token her run asked about, so the run's next words are sealed as she wrote them.
// Answers the entry's id, which is the same on each of her devices.
func keepUserScrub15(t testing.TB, desk *sidecar.Sidecar) string {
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
	return view.Entries[0].Id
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
	closing := newCaseClose(t, "SCRUB-15", nil)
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
		network, err := world.AddNetwork(ctx, "dana-redacts", 1, func(_ string, settings *sidecar.SidecarSettings) { userRedactSharing(settings) })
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
		// as ur's daemon does, the desk shares her list and rewrites what the laptop redacts
		if _, err := desk.AddComponent(sidecar.NewRecordComponent(record)); err != nil {
			t.Fatalf("run the record's component on the desk: %v", err)
		}
		agent, err := userBot4Harness(t, desk, scripted).NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-staging", Model: bot4DeskModel})
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		userBot4Prompt(ctx, t, agent, first)
		entryId := keepUserScrub15(t, desk)
		userBot4Prompt(ctx, t, agent, second)
		userBot4ModelCalls(t, "the desk's run", scripted, 2)
		userBot4Flush(ctx, t, record)
		runId := agent.Run().Id()
		agent.Close()

		native, binding := bindUserBot4Laptop(ctx, t, world, client, network, binary)
		// before the world, whose api its daemon would go on asking
		defer native.close()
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
		sealUserScrub15Key(ctx, t, desk, binding.SidecarId)
		scrub.awaitListed(ctx, t, entryId, "github-pat", "kept by you")

		// the two copies that leave with the token in them
		exportArgs := []string{"harness", "export", runId.String()}
		holding, forms := scrub.holding(ctx, t, runId), newUserRedactForms(t, token)
		signed := forms.held(ctx, t, record, vaultId)
		openArgs := []string{"record", "open", "--entry=" + holding.String(), "--recipient=" + userScrub15Recipient, "--purpose=" + userScrub15Purpose}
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
		for _, text := range []string{"Added to the redaction list on this device.", "Original copies may still contain this text.",
			"You kept this " + strconv.Itoa(len(token)) + "-character string. Redact it from now on instead?", "says how far they came."} {
			if !strings.Contains(shown, text) {
				t.Errorf("ur redact did not say %q:\n%s", text, shown)
			}
		}
		for _, text := range []string{"run-12", "staging.packet", scrub.directory, moved, "notes-one", "notes-two"} {
			if strings.Contains(shown, text) {
				t.Errorf("ur redact named the file or folder %s", text)
			}
		}
		outageUserScrub15(ctx, t, world, record, vaultId, run)
		// the desk, the one admin of the vault, rewrites each place, and the laptop, which files no grant for itself, confirms it
		places := fmt.Sprintf("%d places", len(signed))
		if len(signed) == 1 {
			places = "1 place"
		}
		done := "Redacted from " + places + " on 2 devices."
		scrub.awaitListed(ctx, t, entryId, "github-pat", "  redact by ", done)
		marker := userScrub15Marker + entryId[:8] + "]"
		forms.checkReplaced(ctx, t, "the desk", record, vaultId, signed, marker)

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
		checkUserScrub15Lines(t, vault, signed, marker)

		// a packet of the rewritten entry carries the header its writer signed, and nothing that opens it
		packet := scrub.export(ctx, t, "Open the bodies of 1 entries of your vault for ", "again.packet", openArgs...)
		opened, err := sidecar.ParseRecordDisclosurePacket(packet)
		if err != nil || len(opened.GetEntries()) != 1 || strings.Contains(string(packet), token) {
			t.Fatalf("the packet of the rewritten entry holds %d entries: %v", len(opened.GetEntries()), err)
		}
		if opening := opened.GetEntries()[0].GetOpening(); len(opening.GetBody()) != 0 || len(opening.GetSalt()) != 0 || !bytes.Equal(opening.GetHeader(), signed[holding]) {
			t.Errorf("the packet opens the rewritten entry to %d bytes with a salt of %d", len(opening.GetBody()), len(opening.GetSalt()))
		}
		if count := len(scrub.disclosures(ctx, t)); count != 5 {
			t.Errorf("the vault holds %d disclosures after three more copies left, want 5", count)
		}
		privacy.Check(ctx, t)

		const listed = "value on Dana's list"
		closing.Effects().Did(listed, entryId[:12])
		closing.Effects().Read(listed, func(ctx context.Context) ([]string, error) {
			output, err := native.run(ctx, "redactions")
			ids := []string{}
			for _, row := range userScrub15Row.FindAllStringSubmatch(output, -1) {
				ids = append(ids, row[1])
			}
			return ids, err
		})
		closing.Screens().Reads("laptop", "ur redactions", func(ctx context.Context) (string, error) { return native.run(ctx, "redactions") })
		closing.Screens().Says("laptop", "ur redactions", done)
		answers := []string{userScrub15Answer, userScrub15Second}
		showUserBotAgents(closing, "desk", "the run", answers, userScrub15Answer)
		plantUserBotWords(closing, map[string][]string{"an answer": answers})
		expectUserBotNetwork(closing, network, answers, map[sidecar.Id]string{desk.Identity().SidecarId: "desk", binding.SidecarId: "laptop"},
			"repo_create(vault) by desk", "repo_create(agents) by desk", "repo_create(agent) by desk", "repo_create(secret) by desk", "sidecar_admit by desk")
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The vault's export holds a line for each entry the redaction replaced, by the header its writer signed, which signed has.
// The line says it was redacted, shows marker in the token's place, and carries no opening, whose salt and signed body
// would still prove the original.
func checkUserScrub15Lines(t testing.TB, data []byte, signed map[sidecar.Id][]byte, marker string) {
	t.Helper()
	left := map[string][]byte{}
	for entryId, header := range signed {
		left[hex.EncodeToString(entryId[:])] = header
	}
	for index, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := map[string]any{}
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatalf("line %d of the vault's export: %v", index+1, err)
		}
		entryId, _ := fields["entry"].(string)
		header, replaced := left[entryId]
		if !replaced {
			if fields["state"] == string(sidecar.RecordEntryRedacted) {
				t.Errorf("line %d of the vault's export says that entry %s was redacted, which never held the token", index+1, entryId)
			}
			continue
		}
		delete(left, entryId)
		if fields["state"] != string(sidecar.RecordEntryRedacted) || fields["header"] != base64.StdEncoding.EncodeToString(header) {
			t.Errorf("the rewritten entry %s is exported as %v under the header %v", entryId, fields["state"], fields["header"])
		}
		for _, name := range []string{"body", "salt", "entry_version"} {
			if _, found := fields[name]; found {
				t.Errorf("the rewritten entry %s still carries %s", entryId, name)
			}
		}
		if !strings.Contains(openedUserScrub15Lines(t, []byte(line)), marker) {
			t.Errorf("the rewritten entry %s does not show %s", entryId, marker)
		}
	}
	for entryId := range left {
		t.Errorf("the vault's export has no line of the rewritten entry %s", entryId)
	}
}

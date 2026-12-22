//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-18: nothing a person redacts, and nothing that says what it was, leaves her devices in the clear. The case holds
// the rule QD-1937 and QD-2021 set over the specification's: each device keeps its list and its key sealed for itself, the
// kinds of a list entry and a replacement body have numbers and no writer, and no server is told of a redaction at all.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	userScrub18Model = "clerk"
	userScrub18Task  = "Note what the staging desk takes."
	userScrub18Said  = "I noted it."
	userScrub18Rule  = "github-pat"
)

// The synthetic token of a run on Dana's laptop, and of one in her enclave.
func userScrub18Token(first string) string {
	return "ghp_" + strings.Join([]string{first, "Uw7Fk3Xa9Dz2", "Gn6Vb1Ce8Ty4"}, "")
}

// Has every capture of what a server saw look for value, by name, from now on and in what it holds already.
func forbidUserScrub18(desk *userParDesk, label string, value []byte) {
	desk.stores.Forbid(label, value)
	desk.unreadable.Forbid(label, value)
}

// The token, its plain hash, its keyed one, its kind and its marker: what no server may hold in any form.
func forbidUserScrub18Entry(desk *userParDesk, t testing.TB, token string, entry *sidecar.RedactionEntry) map[string][]byte {
	t.Helper()
	keyed, err := hex.DecodeString(entry.Id)
	if err != nil || len(keyed) != sha256.Size {
		t.Fatalf("the list names its entry %q: %v", entry.Id, err)
	}
	hash := sha256.Sum256([]byte(token))
	secrets := map[string][]byte{"the token": []byte(token), "the token's hash": hash[:], "the token's keyed hash": keyed,
		"the token's marker": []byte(userScrubMarkerOf(entry))}
	// a value she redacts herself has no kind, and its rule says only that she did
	if entry.Rule != string(sidecar.ScrubClassRedact) {
		secrets["the token's kind"] = []byte(entry.Rule)
	}
	for label, value := range secrets {
		forbidUserScrub18(desk, label, value)
	}
	return secrets
}

// Every redaction key a device drew, which the hooks handed the stores' capture as it was drawn. The authorization's
// capture looks for each as well.
func forbidUserScrub18Keys(t testing.TB, desk *userParDesk, deviceCount int) {
	t.Helper()
	held := desk.world.T3().Net().HeldSecrets()
	keys := map[string]bool{}
	for _, actor := range held.Actors() {
		for _, key := range held.Secrets(actor, "K_r") {
			keys[string(key)] = true
			desk.unreadable.AddSecret("K_r", key)
		}
	}
	if len(keys) < deviceCount {
		t.Errorf("the devices drew %d redaction keys, want one for each of %d", len(keys), deviceCount)
	}
}

// The one value a run asked about, in the app of the machine whose list holds it.
func userScrub18Asked(t testing.TB, app *sdk.Sidecar, token string) *sidecar.RedactionEntry {
	t.Helper()
	view, raw := userScrubList(t, app)
	if len(view.Entries) != 1 || view.Entries[0].State != sidecar.RedactionStateAsked || view.Entries[0].Rule != userScrub18Rule ||
		len(view.Asks) != 1 || !view.Asks[0].Open() || !view.DeviceOnly || strings.Contains(raw, token) {
		t.Fatalf("the list after the run reads %s", raw)
	}
	return view.Entries[0]
}

// Dana answers Redact for entry in the app of the machine whose list asks, and its list then holds it as redacted.
func redactUserScrub18(t testing.TB, app *sdk.Sidecar, entry *sidecar.RedactionEntry, token string) {
	t.Helper()
	raw, err := app.Redactions().Decide(string(userProgramJson(t, []*sidecar.RedactionDecision{{EntryId: entry.Id, Answer: sidecar.RedactionAnswerRedact}})))
	if decided := userReviewJson[sidecar.RedactionDecided](t, raw, err); !slices.Equal(decided.EntryIds, []string{entry.Id}) || len(decided.ClosedAskIds) != 1 || !decided.HistoryRewritePending {
		t.Errorf("the answer Redact gives %s", raw)
	}
	view, list := userScrubList(t, app)
	if len(view.Entries) != 1 || view.Entries[0].Id != entry.Id || view.Entries[0].State != sidecar.RedactionStateRedact || view.Entries[0].DecidedMs == 0 ||
		!view.DeviceOnly || strings.Contains(list, token) {
		t.Errorf("the list after the answer reads %s", list)
	}
}

// Ben's copy of the Team's record, which he made and reads as an Admin.
type userScrub18Audit struct {
	logId  sidecar.Id
	record *sidecar.SidecarRecord
}

// Ben makes the Team's record before Dana's run, and her laptop learns of it.
func newUserScrub18Audit(ctx context.Context, t testing.TB, desk *userParDesk) *userScrub18Audit {
	t.Helper()
	ben, team := desk.team.admin, desk.team.team
	log, err := team.CreateRepo(ctx, ben, protocol.RepoKind_REPO_KIND_TEAM_RECORD)
	if err != nil {
		t.Fatalf("Ben makes the Team's record: %v", err)
	}
	audit := &userScrub18Audit{logId: log.RepoId()}
	if _, err := team.Grant(ctx, ben, audit.logId, desk.team.ben.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatalf("Ben takes the Team's record in: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, ben, audit.logId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("give Ben the Team's record's key: %v", err)
	}
	audit.record, _ = userDayTeamRecord(ctx, t, ben)
	if err := audit.record.Log().On(ctx, &sidecar.RecordLogOnArgs{LogId: audit.logId, Confirmed: true}); err != nil {
		t.Fatalf("Ben turns the Team's record on: %v", err)
	}
	for _, device := range []*sidecart3.T3Device{desk.laptop.device, desk.witness} {
		if _, err := device.Follower().Client().WaitFor(ctx, ben.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("%s does not learn of the Team's record: %v", device.Name, err)
		}
	}
	return audit
}

// Everything the Team's record holds, opened on Ben's device: it has the start and the coverage of Dana's run, which are
// what it takes of one, no entry of what she said, and nothing of what she redacted or that she did.
func (self *userScrub18Audit) check(ctx context.Context, t testing.TB, desk *userParDesk, secrets map[string][]byte) {
	t.Helper()
	if _, err := desk.team.admin.Follower().Client().WaitFor(ctx, desk.laptop.device.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("Ben's device does not follow what Dana's laptop signed under: %v", err)
	}
	if err := self.record.Ingester().Ingest(ctx, self.logId); err != nil {
		t.Fatalf("Ben takes Dana's entries in: %v", err)
	}
	userBot4Flush(ctx, t, self.record)
	laptopId, kinds := desk.laptop.core.Identity().SidecarId, map[sidecar.RecordKind]int{}
	for _, entry := range userScrubEntries(ctx, t, self.record.Reader(), self.logId) {
		kind := entry.Kind()
		if bytes.Equal(entry.Header.Header.GetWriterSidecarId(), laptopId[:]) {
			kinds[kind]++
			if kind.Class() == sidecar.RecordClassCapture {
				t.Errorf("the Team's record took a %s entry of Dana's, which her vault alone keeps", kind)
			}
		}
		if kind == userScrubListKind || kind == userScrubBodyKind {
			t.Errorf("Ben's audit lists an entry of the reserved kind %d", kind)
		}
		for label, value := range secrets {
			if bytes.Contains(entry.Opened, value) || bytes.Contains(entry.SignedBytes, value) {
				t.Errorf("a %s entry of the Team's record holds %s", kind, label)
			}
		}
	}
	// the start's own copy in her vault is titled with the words that held the token
	for _, kind := range []sidecar.RecordKind{sidecar.RecordKindContext, sidecar.RecordKindCoverage} {
		if kinds[kind] == 0 {
			t.Errorf("the Team's record has no %s entry of Dana's run, so Ben's audit says nothing: %v", kind, kinds)
		}
	}

	// the hosted audit he reads as an Admin
	var events model.GetNetworkAdminEventsResult
	var body []byte
	awaitPassiveVaultT3(t, ctx, "Ben's audit of the Team", func(ctx context.Context) (bool, error) {
		status, answer, err := desk.world.T3().Api().Call(ctx, http.MethodGet, "/network/admin-events?limit=100", desk.team.ben.Root, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("Ben's audit answers %d: %v", status, err)
		}
		body, events = answer, model.GetNetworkAdminEventsResult{}
		return json.Unmarshal(answer, &events) == nil && len(events.Events) != 0, nil
	})
	if bytes.Contains(bytes.ToLower(body), []byte("redact")) {
		t.Error("the Team's hosted audit speaks of a redaction")
	}
	for label, value := range secrets {
		if bytes.Contains(body, value) {
			t.Errorf("the Team's hosted audit holds %s", label)
		}
	}

	// Dana's vault is not his to read
	client, err := desk.team.admin.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	var note bytes.Buffer
	if _, err := client.Repo(desk.vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userBot5VaultPath, Fresh: true}, &note); !userCloudVaultReadScopeRefused(err) || note.Len() != 0 {
		t.Errorf("Ben's device read %d bytes of Dana's vault: %v", note.Len(), err)
	}
}

// A run on Dana's laptop meets a token and Dana answers Redact. No service and no store holds the token, its hash, its
// kind, its marker or the key, the vault takes nothing but the question's end, and Ben, an Admin of her Team, finds no
// trace of it.
func TestE2eUserScrub18(t *testing.T) {
	args := &userParDeskArgs{Who: "dana", Team: true, Models: []*sidecar.InferManifestModel{userParDeskModel(userScrub18Model, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "SCRUB-18", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		app := serveUserScrub(ctx, t, desk.laptop)
		audit := newUserScrub18Audit(ctx, t, desk)
		token := userScrub18Token("Ps4Jq8Lm1Oh5")
		agent := desk.laptop.open(ctx, t, "dana-desk", userParDeskModelName(userScrub18Model))
		desk.script(t, agent.told(userScrub18Task, userBot12Said(userScrub18Said)))
		from := agent.prompt(t, userScrub18Task+" It takes "+token+".")
		agent.settled(t, from)
		agent.finish(t)
		userBot4Flush(ctx, t, desk.laptop.writer)
		entry := userScrub18Asked(t, app, token)
		secrets := forbidUserScrub18Entry(desk, t, token, entry)
		before := map[sidecar.Id]bool{}
		for _, held := range userScrubEntries(ctx, t, desk.reader.Reader(), desk.vaultId) {
			before[held.EntryId] = true
		}

		redactUserScrub18(t, app, entry, token)
		desk.outage(ctx, t, desk.vaultId, userBot5VaultPath)
		userBot4Flush(ctx, t, desk.laptop.writer)
		checkUserScrubReserved(ctx, t, desk)
		// what the answer itself wrote: the end of the thread that asked, which names no value
		for _, held := range userScrubEntries(ctx, t, desk.reader.Reader(), desk.vaultId) {
			if before[held.EntryId] {
				continue
			}
			if held.Kind() != sidecar.RecordKindThread {
				t.Errorf("the answer Redact left a %s entry in the vault", held.Kind())
			}
			for label, value := range secrets {
				if bytes.Contains(held.Opened, value) {
					t.Errorf("the entry the answer left holds %s", label)
				}
			}
		}
		shown := desk.laptop.cli.planRun(t, ctx, "redactions")
		if !strings.Contains(shown, "kept on this device alone") || !strings.Contains(shown, userScrub18Rule) || !strings.Contains(shown, " redact") || strings.Contains(shown, token) {
			t.Errorf("ur redactions printed\n%s", shown)
		}
		audit.check(ctx, t, desk, secrets)
		forbidUserScrub18Keys(t, desk, 1)
	})
}

// Also: Dana's enclave masks what its own tools read. Its list and key are its own, as the laptop's are the laptop's: her
// answer on one decides nothing on the other, and one token has another marker on each.
func TestE2eUserScrub18Enclave(t *testing.T) {
	const path, readme = "staging.txt", "README.md"
	container := newUserParContainer(t)
	args := &userParDeskArgs{Who: "dana", Build: container, Models: []*sidecar.InferManifestModel{userParDeskModel(userScrub18Model, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "SCRUB-18", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		laptop, enclave := serveUserScrub(ctx, t, desk.laptop), serveUserScrub(ctx, t, desk.build)
		repoId := desk.repo(ctx, t, map[string]string{readme: desk.canary("The staging desk's notes") + "\n"})
		token := userScrub18Token("Hy9Ro2Vt6Ek3")
		line := "The staging desk takes " + token + " at the door."
		if err := os.WriteFile(filepath.Join(container.root, path), []byte(line+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		agent := desk.build.open(ctx, t, "dana-build", userParDeskModelName(userScrub18Model))
		read := func(id, prompt string) string {
			t.Helper()
			script := desk.script(t, agent.told(prompt, userBot12Does(userParRead(id, path))), agent.then(id, userBot12Said(userScrub18Said)))
			from := agent.prompt(t, prompt)
			agent.settled(t, from)
			results := userParResults(t, script.request(t, 1), id)
			return results[0].Text()
		}
		// the first time the value is new: the enclave asks about it, and its model reads it as written
		if text := read("read-first", "Read what the staging desk takes."); !strings.Contains(text, token) {
			t.Errorf("before any answer the enclave's model read %q", text)
		}
		entry := userScrub18Asked(t, enclave, token)
		secrets := forbidUserScrub18Entry(desk, t, token, entry)
		if view, raw := userScrubList(t, laptop); len(view.Entries) != 0 || !view.DeviceOnly {
			t.Errorf("the laptop's list has the enclave's value: %s", raw)
		}

		// Dana redacts it on her laptop, whose list is not the enclave's
		raw, err := laptop.Redactions().Redact([]byte(token))
		if decided := userReviewJson[sidecar.RedactionDecided](t, raw, err); len(decided.EntryIds) != 1 || decided.EntryIds[0] == entry.Id {
			t.Errorf("the laptop redacts the enclave's token as %s, beside the enclave's %s", raw, entry.Id)
		} else {
			view, _ := userScrubList(t, laptop)
			for label, value := range forbidUserScrub18Entry(desk, t, token, view.Entries[0]) {
				secrets["the laptop's name of "+label] = value
			}
		}
		if still := userScrub18Asked(t, enclave, token); still.Id != entry.Id {
			t.Errorf("the enclave asks about %s, want %s", still.Id, entry.Id)
		}
		redactUserScrub18(t, enclave, entry, token)
		desk.outage(ctx, t, repoId, readme)

		// from then on the enclave masks its own tool's result, before its model and in the record
		marker := userScrubMarkerOf(entry)
		if text := read("read-again", "Read it once more."); !strings.Contains(text, strings.ReplaceAll(line, token, marker)) || strings.Contains(text, token) {
			t.Errorf("after her answer the enclave's model read %q, want the marker %s", text, marker)
		}
		runId := agent.Run().Id()
		agent.finish(t)
		userBot4Flush(ctx, t, desk.build.writer)
		view, err := desk.reader.SessionReader().Open(ctx, desk.vaultId, runId)
		if err != nil {
			t.Fatalf("open the enclave's run on the second device: %v", err)
		}
		results := desk.recorded(ctx, t, runId, view).results
		for _, id := range []string{"read-first", "read-again"} {
			if !strings.Contains(results[id], marker) || strings.Contains(results[id], token) {
				t.Errorf("the record holds the result of %s as %q", id, results[id])
			}
		}
		checkUserScrubReserved(ctx, t, desk)
		// neither key nor anything made with it is in the vault, sealed or not
		for _, held := range userScrubEntries(ctx, t, desk.reader.Reader(), desk.vaultId) {
			for _, label := range []string{"the token", "the token's hash", "the token's keyed hash", "the laptop's name of the token's keyed hash"} {
				if value := secrets[label]; len(value) != 0 && bytes.Contains(held.Opened, value) {
					t.Errorf("a %s entry of the vault holds %s", held.Kind(), label)
				}
			}
		}
		forbidUserScrub18Keys(t, desk, 2)
	})
}

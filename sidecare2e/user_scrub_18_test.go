//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-18: nothing a person redacts, and nothing that says what it was, leaves her devices in the clear. The list's
// entry, the bodies put in the old ones' place and the erasures are sealed entries of her vault, and the key all of them
// are named by stands sealed in a secret repo of her own (DESIGN-COMPUTE 37.6, 37.9 and 37.23).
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
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userScrub18Model = "clerk"
	userScrub18Task  = "Note what the staging desk takes."
	userScrub18Again = "Note it for the gate too."
	userScrub18Said  = "I noted it."
	userScrub18Rule  = "github-pat"
	// where the key is shared among Dana's devices
	userScrub18KeyFile = "redaction-key.json"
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
		"the token's kind": []byte(userScrub18Rule), "the token's marker": []byte(userScrubMarkerOf(entry))}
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
		len(view.Asks) != 1 || !view.Asks[0].Open() || strings.Contains(raw, token) {
		t.Fatalf("the list after the run reads %s", raw)
	}
	return view.Entries[0]
}

// Dana answers Redact for entry in app, which closes askCount questions, and its list then holds it as redacted.
func redactUserScrub18(t testing.TB, app *sdk.Sidecar, entry *sidecar.RedactionEntry, token string, askCount int) {
	t.Helper()
	raw, err := app.Redactions().Decide(string(userProgramJson(t, []*sidecar.RedactionDecision{{EntryId: entry.Id, Answer: sidecar.RedactionAnswerRedact}})))
	if decided := userReviewJson[sidecar.RedactionDecided](t, raw, err); !slices.Equal(decided.EntryIds, []string{entry.Id}) || len(decided.ClosedAskIds) != askCount || !decided.HistoryRewritePending {
		t.Errorf("the answer Redact gives %s", raw)
	}
	view, list := userScrubList(t, app)
	if held := userRedactEntry(view, entry.Id); held == nil || held.State != sidecar.RedactionStateRedact || held.DecidedMs == 0 || strings.Contains(list, token) {
		t.Errorf("the list after the answer reads %s", list)
	}
}

// What Dana's devices wrote to rewrite her history: the list's entry, a replacement for each entry of signed and the
// erasures, all the laptop's. Each stands at evs as the sealed file of its writer's own push, of a padded size and with a
// time, and neither the file nor what her key opens of it shows any of secrets.
func checkUserScrub18Sealed(ctx context.Context, t testing.TB, desk *userParDesk, before map[sidecar.Id]bool, signed map[sidecar.Id][]byte, secrets map[string][]byte) {
	t.Helper()
	words := []string{}
	for _, value := range secrets {
		words = append(words, string(value))
	}
	laptopId, reader := desk.laptop.core.Identity().SidecarId, desk.reader.Reader()
	vault, kinds := desk.witness.Sidecar().EvsClient().Repo(desk.vaultId), map[sidecar.RecordKind]int{}
	if err := reader.Sync(ctx, desk.vaultId); err != nil {
		t.Fatalf("read the vault on the second device: %v", err)
	}
	for _, entry := range reader.Entries(desk.vaultId) {
		kind := entry.Kind()
		if before[entry.EntryId] {
			// her Keep is on the list by now, and it rewrote nothing
			if kind == userScrubBodyKind {
				t.Errorf("the vault held a %s entry before Dana redacted anything", kind)
			}
			continue
		}
		writerId, err := sidecar.IdFromBytes(entry.Header.Header.GetWriterSidecarId())
		if err != nil {
			t.Fatal(err)
		}
		switch kind {
		case userScrubListKind, userScrubBodyKind, sidecar.RecordKindErasure:
			kinds[kind]++
			writerId = laptopId
		// the thread that asked, each device's word that it holds no copy, and the run's coverage, which counts her answer
		// again, with the vault's copy of what the Team's record takes of it
		case sidecar.RecordKindThread, sidecar.RecordKindRedactionConfirm, sidecar.RecordKindCoverage, sidecar.RecordKindCopy:
		default:
			t.Errorf("the answer Redact left a %s entry in the vault", kind)
		}
		thr16WantSealed(ctx, t, vault, words, "a "+kind.String()+" entry", entry, writerId)
	}
	if kinds[userScrubListKind] == 0 || kinds[userScrubBodyKind] != len(signed) || kinds[sidecar.RecordKindErasure] == 0 {
		t.Errorf("the laptop wrote %v, want the list's entry, %d replacements and their erasures", kinds, len(signed))
	}
}

// The key's file in Dana's one secret repo: it holds each redaction key a device drew or read, sealed again inside.
// stranger, where given, is another member's device, which may not read it.
func checkUserScrub18KeyFile(ctx context.Context, t testing.TB, desk *userParDesk, stranger *sidecart3.T3Device) {
	t.Helper()
	engine, _ := desk.laptop.device.Follower().StandingPolicy()
	repoIds := slices.DeleteFunc(engine.State().RepoIds(), func(repoId sidecar.Id) bool {
		return engine.State().Repo(repoId).GetKind() != protocol.RepoKind_REPO_KIND_SECRET
	})
	if len(repoIds) != 1 {
		t.Fatalf("the network has %d secret repos, want the one that holds Dana's redaction key", len(repoIds))
	}
	var content bytes.Buffer
	if _, err := desk.laptop.core.EvsClient().Repo(repoIds[0]).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userScrub18KeyFile, Fresh: true}, &content); err != nil {
		t.Fatalf("read the key's file on the laptop: %v", err)
	}
	capture, held := sidecartest.NewPrivacyCapture(), desk.world.T3().Net().HeldSecrets()
	for _, actor := range held.Actors() {
		for _, key := range held.Secrets(actor, "K_r") {
			capture.AddSecret("K_r", key)
		}
	}
	capture.Add(sidecartest.PrivacyClassHandler, "the key's file", content.Bytes())
	for _, finding := range capture.Scan() {
		t.Errorf("the key's file holds the key itself as %s", finding.Form)
	}
	if stranger == nil {
		return
	}
	client, err := stranger.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	content.Reset()
	if _, err := client.Repo(repoIds[0]).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userScrub18KeyFile, Fresh: true}, &content); !userCloudVaultReadScopeRefused(err) || content.Len() != 0 {
		t.Errorf("Ben's device read %d bytes of the key's file: %v", content.Len(), err)
	}
}

// Whether a redaction stands on every computer of the desk: each place rewritten, and neither of names waited for.
func userScrub18Rewritten(placeCount int, computers ...sidecar.Id) func(progress *sidecar.RedactionProgress) bool {
	return func(progress *sidecar.RedactionProgress) bool {
		return progress.LeftCount == 0 && placeCount <= progress.PlaceCount && (progress.Done || len(progress.WaitingFor) != 0 &&
			!slices.ContainsFunc(progress.WaitingFor, func(holder sidecar.RedactionHolder) bool { return slices.Contains(computers, holder.SidecarId) }))
	}
}

// Ben's copy of the Team's record, which he administers and reads as an Admin.
type userScrub18Audit struct {
	logId  sidecar.Id
	record *sidecar.SidecarRecord
}

// Ben takes the Team's record on before Dana's run, and her laptop learns of it: the Owner's device that filed the record makes
// his its admin.
func newUserScrub18Audit(ctx context.Context, t testing.TB, desk *userParDesk) *userScrub18Audit {
	t.Helper()
	ben, team := desk.team.admin, desk.team.team
	audit := &userScrub18Audit{logId: team.RecordId()}
	pin, err := team.FileStatement(ctx, team.Owner.Devices()[0], bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
		RepoId: audit.logId.Bytes(), SidecarId: ben.Sidecar().Identity().SidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
	})
	if err != nil {
		t.Fatalf("make Ben's device an admin of the Team's record: %v", err)
	}
	if _, err := ben.Follower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
		t.Fatalf("Ben's device does not learn that it is one: %v", err)
	}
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
			t.Errorf("Ben's audit lists a %s entry", kind)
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
	// its JSON would have a hash in hex or in base64, which the capture's scan looks for beside the bytes
	audit := sidecartest.NewPrivacyCapture()
	for label, value := range secrets {
		audit.Forbid(label, value)
	}
	audit.Add(sidecartest.PrivacyClassHandler, "the Team's hosted audit", body)
	for _, finding := range audit.Scan() {
		t.Errorf("the Team's hosted audit holds %s as %s", finding.Needle, finding.Form)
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

// A run on Dana's laptop asks about a token. Dana keeps it, so the run's next words are sealed as she wrote them, and then
// she redacts it. The stores and services see sealed entries of her laptop's
// come and go, and none of them holds the token, its hash, its kind, its marker or the key. Ben, an Admin of her Team,
// finds no trace of it.
func TestE2eUserScrub18(t *testing.T) {
	args := &userParDeskArgs{Who: "dana", Team: true, Close: newUserScrubDeskClose(t, "SCRUB-18"), Device: userRedactSharing,
		Models: []*sidecar.InferManifestModel{userParDeskModel(userScrub18Model, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "SCRUB-18", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		app := serveUserScrub(ctx, t, desk.laptop)
		confirmUserScrub(t, desk)
		audit := newUserScrub18Audit(ctx, t, desk)
		token := userScrub18Token("Ps4Jq8Lm1Oh5")
		agent := desk.laptop.open(ctx, t, "dana-desk", userParDeskModelName(userScrub18Model))
		desk.script(t, agent.told(userScrub18Task, userBot12Said(userScrub18Said)), agent.told(userScrub18Again, userBot12Said(userScrub18Said)))
		agent.settled(t, agent.prompt(t, userScrub18Task+" It takes "+token+". "+desk.canary("The desk is by the river.")))
		entry := userScrub18Asked(t, app, token)
		if kept := userRedactDecides(t, app, entry.Id, sidecar.RedactionAnswerKeep); len(kept.ClosedAskIds) != 1 || kept.HistoryRewritePending {
			t.Errorf("the answer Keep gives %+v", kept)
		}
		agent.settled(t, agent.prompt(t, userScrub18Again+" It takes "+token+" as well."))
		agent.finish(t)
		userBot4Flush(ctx, t, desk.laptop.writer)
		secrets, forms := forbidUserScrub18Entry(desk, t, token, entry), newUserRedactForms(t, token)
		signed, before := forms.held(ctx, t, desk.reader, desk.vaultId), map[sidecar.Id]bool{}
		if len(signed) == 0 {
			t.Fatal("no entry of the vault holds the token Dana kept, so there is nothing to rewrite")
		}
		for _, held := range desk.reader.Reader().Entries(desk.vaultId) {
			before[held.EntryId] = true
		}

		redactUserScrub18(t, app, entry, token, 0)
		desk.outage(ctx, t, desk.vaultId, userBot5VaultPath)
		progress := awaitUserRedactProgress(ctx, t, app, "both computers", entry.Id,
			userScrub18Rewritten(len(signed), desk.laptop.core.Identity().SidecarId, desk.witness.Sidecar().Identity().SidecarId))
		userBot4Flush(ctx, t, desk.laptop.writer)
		checkUserScrub18Sealed(ctx, t, desk, before, signed, secrets)
		// the plain hash of the token goes with it
		forms.checkReplaced(ctx, t, "the second device", desk.reader, desk.vaultId, signed, userScrubMarkerOf(entry), token)
		shown := desk.laptop.cli.planRun(t, ctx, "redactions")
		if strings.Contains(shown, "kept on this device alone") || !strings.Contains(shown, userScrub18Rule) || !strings.Contains(shown, progress.Text()) || strings.Contains(shown, token) {
			t.Errorf("ur redactions, with the redaction at %q, printed\n%s", progress.Text(), shown)
		}
		audit.check(ctx, t, desk, secrets)
		checkUserScrub18KeyFile(ctx, t, desk, desk.team.admin)
		forbidUserScrub18Keys(t, desk, 1)
	})
}

// Also: Dana's agents' enclave masks what its own tools read, with the key it reads from her vault, and decides nothing.
// What she redacts on her laptop its model never reads. What nobody was asked about yet it seals as a marker under the
// same key: the one her laptop gives that token once she redacts it too.
func TestE2eUserScrub18Enclave(t *testing.T) {
	const path, readme = "staging.txt", "README.md"
	closing := newUserScrubDeskClose(t, "SCRUB-18")
	container := newUserParContainer(t)
	args := &userParDeskArgs{Who: "dana", Close: closing, Device: userRedactSharing,
		Models: []*sidecar.InferManifestModel{userParDeskModel(userScrub18Model, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "SCRUB-18", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		room := openUserRedactEnclave(ctx, t, desk, args, container)
		laptop := serveUserScrub(ctx, t, desk.laptop)
		shareUserRedact(t, room)
		confirmUserScrub(t, desk)
		repoId := desk.repo(ctx, t, map[string]string{readme: "The staging desk keeps its notes here.\n"})
		known, met := userScrub18Token("Hy9Ro2Vt6Ek3"), userScrub18Token("Bd8Nc5Wr0Lq7")
		line := "The staging desk takes " + known + " at the door and " + met + " at the gate. " + desk.canary("Ask for Ivo.")
		if err := os.WriteFile(filepath.Join(container.root, path), []byte(line+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		desk.private(met)
		// Dana redacts on her laptop, and the redaction is done once the enclave, which needs the key for it, confirmed
		redact := func(token string) *sidecar.RedactionEntry {
			t.Helper()
			raw, err := laptop.Redactions().Redact([]byte(token))
			decided := userReviewJson[sidecar.RedactionDecided](t, raw, err)
			if len(decided.EntryIds) != 1 {
				t.Fatalf("the redaction on the laptop answers %s", raw)
			}
			progress := awaitUserRedactProgress(ctx, t, laptop, "the laptop", decided.EntryIds[0], func(progress *sidecar.RedactionProgress) bool { return progress.Done })
			if progress.DeviceCount != 3 || progress.LeftCount != 0 {
				t.Errorf("the redaction ended as %q, want the laptop, the second device and the enclave", progress.Text())
			}
			listed, _ := userScrubList(t, laptop)
			return userRedactEntry(listed, decided.EntryIds[0])
		}
		first := redact(known)
		secrets := forbidUserScrub18Entry(desk, t, known, first)
		desk.outage(ctx, t, repoId, readme)

		const prompt = "Read what the staging desk takes."
		agent := room.open(ctx, t, "dana-room", userParDeskModelName(userScrub18Model))
		script := desk.script(t, agent.told(prompt, userBot12Does(userParRead("read-staging", path))), agent.then("read-staging", userBot12Said(userScrub18Said)))
		agent.settled(t, agent.prompt(t, prompt))
		if text := userParResults(t, script.request(t, 1), "read-staging")[0].Text(); !strings.Contains(text, "takes "+userScrubMarkerOf(first)+" at the door") || strings.Contains(text, known) {
			t.Errorf("the enclave's model read %q, want the marker %s", text, userScrubMarkerOf(first))
		}
		runId := agent.Run().Id()
		agent.finish(t)
		userBot4Flush(ctx, t, room.writer)
		view, err := desk.reader.SessionReader().Open(ctx, desk.vaultId, runId)
		if err != nil {
			t.Fatalf("open the enclave's run on the second device: %v", err)
		}
		result := desk.recorded(ctx, t, runId, view).results["read-staging"]
		if !strings.Contains(result, userScrubMarkerOf(first)) || strings.Contains(result, known) || strings.Contains(result, met) {
			t.Errorf("the record holds what the enclave read as %q", result)
		}
		if listed, raw := userScrubList(t, laptop); len(listed.Entries) != 1 || len(listed.Asks) != 0 {
			t.Errorf("the enclave asked Dana about what it read: %s", raw)
		}

		// the other token's marker was made with the laptop's key
		second := redact(met)
		if marker := userScrubMarkerOf(second); !strings.Contains(result, "at the door and "+marker+" at the gate") {
			t.Errorf("the enclave sealed %q, want the laptop's marker %s for the token it had no answer for", result, marker)
		}
		for label, value := range forbidUserScrub18Entry(desk, t, met, second) {
			secrets["the second one's "+strings.TrimPrefix(label, "the ")] = value
		}
		// no entry of the vault opens to either token or its hash
		for _, held := range userRedactEntries(ctx, t, desk.reader.Reader(), desk.vaultId) {
			for _, label := range []string{"the token", "the token's hash", "the second one's token", "the second one's token's hash"} {
				if bytes.Contains(held.Opened, secrets[label]) {
					t.Errorf("a %s entry of the vault holds %s", held.Kind(), label)
				}
			}
		}
		checkUserScrub18KeyFile(ctx, t, desk, nil)
		forbidUserScrub18Keys(t, desk, 1)
	})
}

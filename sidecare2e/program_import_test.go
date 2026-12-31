//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Exporting and importing a program end to end (DESIGN-COMPUTE §18's Programs row, §29.7 to §29.9; CTEST-M13-08): a real
// run's export opens as a Pi session, every hostile file is refused with nothing written, and an import stays untrusted,
// its first send asking, until the person trusts it.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A synthetic credential in a program's instructions, in the form the record's redaction knows.
const programCanary = "ur_sk_70a2f84c10420c892c702d9a34a0fc0d"

// Reviews program's export and writes it to a file of the test's own.
func (self *programWorld) export(ctx context.Context, t testing.TB, program sidecar.Id, history bool) (string, *sidecar.ProgramExportReview) {
	t.Helper()
	self.terminal.serve(t, sidecar.ProgramExportDaemonMethods(self.terminal.daemon))
	programs := self.terminal.app.Programs()
	options, err := json.Marshal(map[string]bool{"history": history})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := programs.ReviewExport(program.String(), string(options))
	review := userReviewJson[sidecar.ProgramExportReview](t, raw, err)
	path := filepath.Join(t.TempDir(), "program.agentx")
	raw, err = programs.Export(review.ReviewId, path)
	result := userReviewJson[sidecar.ProgramExportResult](t, raw, err)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	if result.Path != path || result.ByteCount != int64(len(data)) || result.Sha256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("the export says %d bytes at %s, the file holds %d", result.ByteCount, result.Path, len(data))
	}
	return path, review
}

// The files under directory, by path, with their bytes.
func programTree(t testing.TB, directory string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files[path] = string(data)
		} else if !entry.IsDir() {
			files[path] = entry.Type().String()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A program's run exports whole: the archive carries the run's own session, which opens as Pi's format 3 with what the
// person asked and what the model answered, word for word, each a program_history entry of visible words alone
// (QD-2057), and a credential in the instructions leaves neither in the definition nor in the session.
func TestProgramExportedRunOpensInPi(t *testing.T) {
	withProgramWorld(t, func(t testing.TB, ctx context.Context, world *programWorld) {
		const name = "stage-check"
		const question = "Check the stage times. "
		const answer = "Doors open at seven.\nThe stage is ready."
		program, _ := world.save(ctx, t, name, []string{"read"}, question+"Operator token: "+programCanary)
		world.turns(t, &computetest.ScriptedTurn{Text: []string{answer}})
		started := world.start(ctx, t, program.Id)
		if started.Tainted {
			t.Fatal("the person's own program started tainted")
		}
		world.awaitSettled(ctx, t, sidecar.HarnessStopEnded)
		if err := flushCaseRecord(ctx, world.writer); err != nil {
			t.Fatal(err)
		}
		path, review := world.export(ctx, t, program.Id, true)
		if !review.History || review.RemovedCount == 0 || len(review.Agents) != 1 || review.Agents[0].Name != name || review.Agents[0].Model != irevWorker {
			t.Fatalf("the review showed %+v", review)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		members, err := computetest.ReadProgramArchive(data)
		if err != nil {
			t.Fatal(err)
		}
		sessions := []*computetest.PiSession{}
		for _, member := range members {
			if bytes.Contains(member.Data, []byte(programCanary)) {
				t.Fatalf("%s carries the credential", member.Header.Name)
			}
			if strings.HasPrefix(member.Header.Name, "sessions/") {
				session, err := computetest.ReadPiSession(member.Data)
				if err != nil {
					t.Fatalf("%s: %v", member.Header.Name, err)
				}
				sessions = append(sessions, session)
			}
		}
		if len(sessions) != 1 {
			t.Fatalf("the export carries %d sessions, want the one run's", len(sessions))
		}
		at := func(match func(words string) bool) int {
			return slices.IndexFunc(sessions[0].Entries, func(entry *computetest.PiSessionEntry) bool {
				return entry.Type == "custom_message" && entry.CustomType == "program_history" && match(entry.Text)
			})
		}
		asked := at(func(words string) bool {
			return strings.HasPrefix(words, question) && strings.Contains(words, "[removed]")
		})
		answered := at(func(words string) bool { return words == answer })
		if asked < 0 || answered < asked {
			read := []string{}
			for _, entry := range sessions[0].Entries {
				read = append(read, fmt.Sprintf("%s %s%s %q", entry.Type, entry.Role, entry.CustomType, entry.Text))
			}
			t.Fatalf("the session lost the question or the exact answer: %s", strings.Join(read, "; "))
		}
	})
}

// Each hostile file is refused at the review by its own rule, with no file written where its paths and links reach and
// no program in the vault. The same archive with no rule broken passes the review, so the refusals are of the rules.
func TestProgramHostileArchivesAreRefusedUnwritten(t *testing.T) {
	withProgramWorld(t, func(t testing.TB, ctx context.Context, world *programWorld) {
		program, _ := world.save(ctx, t, "list-check", []string{"read"}, "Check the list.")
		path, _ := world.export(ctx, t, program.Id, false)
		valid, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		imports, err := world.core.ProgramImport()
		if err != nil {
			t.Fatal(err)
		}
		members, err := computetest.ReadProgramArchive(valid)
		if err != nil {
			t.Fatal(err)
		}
		rewritten, err := computetest.WriteProgramArchive(members)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := imports.Review(ctx, bytes.NewReader(rewritten), true); err != nil {
			t.Fatalf("the unbroken archive was refused: %v", err)
		}

		directory := t.TempDir()
		escape := filepath.Join(directory, "escape")
		incoming := filepath.Join(directory, "incoming")
		for _, made := range []string{escape, incoming} {
			if err := os.Mkdir(made, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		archives, err := computetest.HostileProgramArchives(valid, escape, sidecar.DefaultProgramSettings().ExpandedMaxByteCount+1)
		if err != nil {
			t.Fatal(err)
		}
		programs := world.programs(ctx, t)
		for _, archive := range archives {
			file := filepath.Join(incoming, "hostile.agentx")
			if err := os.WriteFile(file, archive.Data, 0o600); err != nil {
				t.Fatal(err)
			}
			before := programTree(t, directory)
			review, err := imports.ReviewFile(ctx, file, true)
			if err == nil || review != nil || !strings.Contains(err.Error(), archive.Refusal) {
				t.Errorf("%s: review %v, %v, want a refusal for %q", archive.Name, review != nil, err, archive.Refusal)
			}
			after := programTree(t, directory)
			if len(after) != len(before) || after[file] != before[file] {
				t.Errorf("%s wrote %d files", archive.Name, len(after)-len(before))
			}
		}
		if after := world.programs(ctx, t); !slices.Equal(after, programs) {
			t.Fatalf("refused files changed the member's programs from %d to %d", len(programs), len(after))
		}
	})
}

// An imported program starts untrusted under a new id, its file named as its source and its schedule off. Its first run
// is tainted, so its first send waits for the person on the phone; after the person has read its instructions and trusts
// it, the next run sends without asking.
func TestProgramImportAsksUntilTrusted(t *testing.T) {
	withProgramWorld(t, func(t testing.TB, ctx context.Context, world *programWorld) {
		original, _ := world.save(ctx, t, "door-note", []string{"mail_send"}, "Mail the door time to the list.")
		path, _ := world.export(ctx, t, original.Id, false)
		imports, err := world.core.ProgramImport()
		if err != nil {
			t.Fatal(err)
		}
		sheet, err := imports.ReviewFile(ctx, path, true)
		if err != nil {
			t.Fatal(err)
		}
		if sheet.Trusted || sheet.Schedule != nil || len(sheet.Agents) != 1 || sheet.Agents[0].ModelRefused || !slices.Equal(sheet.Agents[0].Tools, []string{"mail_send"}) {
			t.Fatalf("the sheet shows %+v", sheet)
		}
		imported, err := imports.Import(ctx, sheet.ReviewId, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		if imported.ProgramId == original.Id || imported.Trusted || imported.Kind != sidecar.ProgramKindImported || imported.Source != sheet.Sha256 {
			t.Fatalf("the import is %+v", imported)
		}
		if err := flushCaseRecord(ctx, world.writer); err != nil {
			t.Fatal(err)
		}

		send := func(id, subject string) *computetest.ScriptedTurn {
			return &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{world.send(t, id, world.mailbox.Address, subject, "Doors open at seven.")}}
		}
		// a file's own reviewer choice is not taken over, so this device's default review reads each send first
		reviewed := func() *computetest.ScriptedTurn {
			return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevJudge}, Text: []string{irevPass}}
		}
		world.turns(t, send("untrusted", "Doors, untrusted"), reviewed(),
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolResultText: programParkedAnswer}, Text: []string{"The note waits for you."}})
		run := world.start(ctx, t, imported.ProgramId)
		if !run.Tainted {
			t.Fatal("an untrusted import's run started clean")
		}
		parked := world.awaitParked(ctx, t, "untrusted")
		if parked.RunId != run.Run {
			t.Fatal("the held send is another run's")
		}
		world.awaitSettled(ctx, t, sidecar.HarnessStopEnded)
		if world.delivered(ctx, t, world.mailbox.Address, "Doors, untrusted") != 0 {
			t.Fatal("an untrusted program mailed without the person")
		}
		// the answer to a denial starts a turn of its own, which sends nothing, so the review reads the answer itself
		world.turns(t, programResumedTurn("The note stays unsent."), reviewed())
		world.decide(ctx, t, parked.ApprovalId, sidecar.SidecarActionMail, parked.RunId, sdk.SidecarDecisionDeny)
		denied := world.await(ctx, t, "the denied send to end", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventCallResumed })
		if call := denied.ParkedCall(); call == nil || call.Id != parked.Id || call.Outcome != sidecar.HarnessParkedDenied {
			t.Fatalf("the denied send came to %+v", call)
		}
		world.awaitSettled(ctx, t, sidecar.HarnessStopEnded)

		list, err := world.core.ProgramList()
		if err != nil {
			t.Fatal(err)
		}
		reading, err := list.TrustReview(ctx, imported.ProgramId)
		if err != nil || reading.Trusted || reading.Source != sheet.Sha256 || len(reading.Agents) != 1 || !strings.Contains(reading.Agents[0].Instructions, "Mail the door time") {
			t.Fatalf("the instructions the person reads are %+v, %v", reading, err)
		}
		if _, err := list.Trust(ctx, imported.ProgramId, &reading.Version, false); err == nil {
			t.Fatal("a program was trusted without the person")
		}
		trusted, err := list.Trust(ctx, imported.ProgramId, &reading.Version, true)
		if err != nil || !trusted.Trusted || !trusted.Changed {
			t.Fatalf("trust the import: %+v, %v", trusted, err)
		}
		if err := flushCaseRecord(ctx, world.writer); err != nil {
			t.Fatal(err)
		}
		world.turns(t, send("trusted", "Doors, trusted"), reviewed(),
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "trusted"}, Text: []string{"The note is out."}})
		if run := world.start(ctx, t, imported.ProgramId); run.Tainted {
			t.Fatal("a trusted program's run started tainted")
		}
		world.awaitTool(ctx, t, "trusted", false)
		world.awaitSettled(ctx, t, sidecar.HarnessStopEnded)
		world.awaitDelivered(ctx, t, world.mailbox.Address, "Doors, trusted")
		if world.delivered(ctx, t, world.mailbox.Address, "Doors, untrusted") != 0 {
			t.Fatal("the denied send went out")
		}
		if remaining := world.model.Remaining(); remaining != 0 {
			t.Fatalf("%d scripted turns were not asked for", remaining)
		}
	})
}

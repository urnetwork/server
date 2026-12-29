//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// REC-3 restores a harness worktree through the shipped MCP catalog. Hosted
// records and approvals use the two enrolled devices and the private stack.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	rec3WorkingPath       = "01-working.txt"
	rec3SharedPath        = "02-shared.txt"
	rec3MovedPath         = "03-moving.txt"
	rec3ScratchPath       = "04-scratch.txt"
	rec3MovedTo           = "dana-moved.txt"
	rec3ShellCopy         = "shell-copy.txt"
	rec3ShellLink         = "shell-link"
	rec3ShellMode         = "shell-mode.txt"
	rec3OriginalShellCopy = "Original shell notes.\n"
	rec3OriginalShellMode = "Original permissions fixture.\n"
	rec3ChangedShellCopy  = "Shell wrote rehearsal notes.\n"
	rec3LinkBefore        = "target-a.txt"
	rec3LinkAfter         = "target-b.txt"
)

// REC-3: Dana has a harness put back what it did to her files, with the `ur`
// she installed (user_record_undo_test.go).
func TestE2eUserRec3(t *testing.T) {
	runUserRec3(t, newUserVariantRun(t, "REC-3", userVariantHosted))
}

// Dana previews ordinary edits, saves her own changes during apply, and later
// decides a shell restore and a tainted run's separate restore on her phone.
// The apply is held before its first move and both storage services are
// stopped, which only a daemon inside the test allows.
func TestE2eUserRec3HostedInterruptions(t *testing.T) {
	stock := readUserRec3Schedule(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	requireUserSdkFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires the fixture's local shell")
	}
	closing := newCaseClose(t, "REC-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				stock.storeFaults.Add(1)
			})
		}
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "dana", 1, nil)
		if err != nil {
			world.FailProgress(t, "enroll Dana's restore laptop", err, nil)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable the member's hosted vault: %v", err)
		}
		laptop := network.Owner()
		writerId := laptop.Sidecar().Identity().SidecarId
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatalf("create Dana's signed record vault: %v", err)
		}
		phoneConfig := phone.app.Core().ConfigFollower().Client()
		if _, err := phoneConfig.WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("read the vault registration on the phone: %v", err)
		}
		writer, err := laptop.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.BindMemberReplica(laptop.Follower().Client(), laptop.Sidecar().EvsClient()); err != nil {
			t.Fatal(err)
		}
		if err := writer.PrepareDirectWrites(ctx); err != nil {
			t.Fatalf("prepare the real signed restore writer: %v", err)
		}
		phoneRecord, err := phone.app.Core().Record()
		if err != nil {
			t.Fatal(err)
		}
		reader := phoneRecord.Reader()
		checkHostedRestore := func(checkpoint, previewId string) {
			stock.checkRestore(ctx, t, world, phone.app, writer, reader, vaultId, writerId, checkpoint, previewId)
		}
		restores := newUserRestoreMcp(t, laptop, git)
		defer restores.ingest.Close(ctx)

		directPaths := []string{rec3WorkingPath, rec3SharedPath, rec3MovedPath, rec3ScratchPath}
		for index := 5; index <= 12; index++ {
			directPaths = append(directPaths, fmt.Sprintf("%02d-note.txt", index))
		}
		headContents := map[string]string{
			rec3ShellCopy:  rec3OriginalShellCopy,
			rec3ShellMode:  rec3OriginalShellMode,
			rec3LinkBefore: "Original link target.\n",
			rec3LinkAfter:  "Other link target.\n",
		}
		for _, path := range directPaths {
			if path != rec3ScratchPath {
				headContents[path] = "Committed rehearsal notes for " + path + "\n"
			}
		}
		repo := newUserRestoreWorktree(ctx, t, git, headContents)
		runUserDayTeamGit(ctx, t, git, repo, "config", "core.fileMode", "true")
		runUserDayTeamGit(ctx, t, git, repo, "config", "core.symlinks", "true")
		if err := os.Chmod(filepath.Join(repo, rec3ShellMode), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(rec3LinkBefore, filepath.Join(repo, rec3ShellLink)); err != nil {
			t.Fatal(err)
		}
		runUserDayTeamGit(ctx, t, git, repo, "add", "--", rec3ShellLink, rec3ShellMode)
		runUserDayTeamGit(ctx, t, git, repo, "commit", "-q", "-m", "Record fixture link and mode")

		const localWorking = "Dana's pre-run working notes " + userRestoreCanary + "\n"
		const agentWorking = "Agent's new working notes " + userRestoreCanary + "\n"
		const humanEdit = "Dana revised the shared notes while apply was running.\n"
		capture := world.T3().Net().Capture()
		closing.Plant(capture, "an agent's edit", "Agent's new working notes")
		for _, line := range []string{"Dana's pre-run working notes", "Dana revised the shared notes"} {
			closing.Plant(capture, "a file of Dana's own", line)
		}
		closing.settings.Privacy.UnshownKindReasons["a file of Dana's own"] = "it stays in her worktree, whose files the case reads"
		userRestoreWriteFile(t, repo, rec3WorkingPath, localWorking)
		run, closeRun := restores.openRun(ctx, t, repo, "rehearsal-twelve-edits")
		defer closeRun()
		editedContents := map[string]string{}
		for _, path := range directPaths {
			content := "Agent changed " + path + "\n"
			if path == rec3WorkingPath {
				content = agentWorking
			}
			run.edit(t, path, content)
			editedContents[path] = content
		}
		shellPaths := []string{rec3ShellCopy, rec3ShellLink, rec3ShellMode}
		const command = "set -eu\n" +
			"printf '%s\\n' 'Shell wrote rehearsal notes.' > shell-copy.txt\n" +
			"chmod 755 shell-mode.txt\n" +
			"rm shell-link\n" +
			"ln -s target-b.txt shell-link\n"
		input := map[string]any{"command": command}
		if err := run.harness.ToolCall(run.sessionId, true, "Bash", input); err != nil {
			t.Fatalf("capture the start of the local shell edit: %v", err)
		}
		edit := exec.CommandContext(ctx, shell, "-c", command)
		edit.Dir = repo
		if err := edit.Run(); err != nil {
			t.Fatalf("edit the three disposable shell paths: %v", err)
		}
		if err := run.harness.ToolCall(run.sessionId, false, "Bash", input); err != nil {
			t.Fatalf("capture the shell's three changed paths: %v", err)
		}
		checkUserRec3ShellFiles(t, repo, false)
		if restores.runs.Tainted(run.runId) {
			t.Fatal("the ordinary local edit run became tainted before its preview")
		}

		preview, err := run.call(ctx, &userRestoreArgs{DryRun: true})
		if err != nil || preview == nil || preview.Status != "preview" || preview.PreviewId == "" || len(preview.Restored) != 0 ||
			!slices.Equal(preview.pathNames(), directPaths) || len(preview.Conflicts) != len(shellPaths) {
			t.Fatalf("preview twelve direct edits and three withheld shell paths: %v", err)
		}
		for index, conflict := range preview.Conflicts {
			if conflict.Path != shellPaths[index] || conflict.Reason != mcp.RestoreReasonShell || len(conflict.Copies) != 0 {
				t.Fatalf("dry run's shell refusal for %s has reason %q", shellPaths[index], conflict.Reason)
			}
		}
		for _, diff := range preview.Diff {
			if diff.Shell {
				t.Fatalf("the direct edit of %s was classified as a shell change", diff.Path)
			}
			if diff.Path == rec3ScratchPath {
				if diff.To.Kind != string(mcp.RestoreKindAbsent) {
					t.Fatal("the preview did not identify the new scratch file for removal")
				}
				continue
			}
			target := headContents[diff.Path]
			if diff.Path == rec3WorkingPath {
				target = localWorking
			}
			digest := sha256.Sum256([]byte(target))
			if diff.To.Kind != string(mcp.RestoreKindFile) || diff.To.Sha256 != hex.EncodeToString(digest[:]) {
				t.Fatalf("the preview did not bind the exact pre-run bytes of %s", diff.Path)
			}
		}
		for _, path := range directPaths {
			userRestoreCheckFile(t, repo, path, editedContents[path])
		}

		if err := writer.Flush(ctx); err != nil {
			t.Fatalf("file the observed edits before going offline: %v", err)
		}
		// The phone's sealed history has the agent's edit as redacted, and the hash of those bytes alone: a hash of the
		// file's own would let whoever reads it try out what was redacted (QD-1925).
		unredacted := sha256.Sum256([]byte(agentWorking))
		awaitPassiveVaultT3(t, ctx, "the phone's independently verified redacted file record", func(step context.Context) (bool, error) {
			err := reader.Sync(step, vaultId)
			if err == nil {
				// a device reads headers as it follows, and a body once it opens it
				_, err = reader.FetchBodies(step, vaultId, func(entry *sidecar.RecordReadEntry) bool { return entry.Kind() == sidecar.RecordKindBlob })
			}
			if err != nil {
				if churnLoadTransient(err) != "" || errors.Is(err, sidecar.ErrGkmKeyMissing) {
					return false, nil
				}
				return false, err
			}
			entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindBlob)
			for _, entry := range entries {
				header := entry.Header.Header
				if !bytes.Equal(header.GetRunId(), run.runId.Bytes()) || !bytes.Equal(header.GetWriterSidecarId(), writerId.Bytes()) {
					continue
				}
				var blob protocol.BlobBody
				if err := proto.Unmarshal(entry.Body, &blob); err != nil {
					return false, err
				}
				if bytes.Equal(blob.GetSha256(), unredacted[:]) {
					return false, errors.New("the hosted file record has the hash of the file before its redaction")
				}
				if blob.GetPath() != rec3WorkingPath || !bytes.HasPrefix(blob.GetContent(), []byte("Agent's new working notes ")) {
					continue
				}
				sealed := sha256.Sum256(blob.GetContent())
				if entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 || !blob.GetRedacted() || !bytes.Equal(blob.GetSha256(), sealed[:]) ||
					!bytes.Contains(blob.GetContent(), []byte("[REDACTED:")) || bytes.Contains(blob.GetContent(), []byte(userRestoreCanary)) {
					return false, errors.New("the hosted file record did not retain the expected redaction")
				}
				showUserNet(closing, "phone", "the agent's edit", string(blob.GetContent()), "Agent's new working notes", "[REDACTED:")
				return true, nil
			}
			return false, nil
		})
		evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
		evsRuns, gkmRuns := evs.RunCount(), gkm.RunCount()
		for _, name := range []string{WorldBlockEvs, WorldBlockGkm} {
			if err := world.Stop(name); err != nil {
				t.Fatalf("disconnect hosted %s during local restore: %v", name, err)
			}
			if _, available := world.Block(name).Status(); available {
				t.Fatalf("%s still answers after being stopped", name)
			}
		}

		// The first aside is held before any path moves. Dana's writes use
		// the ordinary filesystem outside the daemon's apply lock.
		barriers := world.T3().Net().Barriers()
		beforeAside := sidecartest.BarrierSite("restore.aside.before", run.runId.String())
		if err := barriers.Arm(beforeAside, "", 0); err != nil {
			t.Fatal(err)
		}
		// Carries the original MCP reply while Dana is writing locally.
		type applyReply struct {
			reply *userRestoreReply
			err   error
		}
		applyCtx, cancelApply := context.WithTimeout(ctx, 25*time.Second)
		apply := &userRestoreArgs{PreviewId: preview.PreviewId}
		appliedReplies := make(chan applyReply, 1)
		applyDone := make(chan struct{})
		released := false
		defer func() {
			cancelApply()
			if !released {
				// Clear the private driver's arm as well as any held handler.
				barriers.Close()
			}
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			select {
			case <-applyDone:
			case <-cleanup.Done():
				t.Errorf("the original restore caller did not return during cleanup: %v", cleanup.Err())
			}
		}()
		go func() {
			defer close(applyDone)
			reply, err := run.call(applyCtx, apply)
			appliedReplies <- applyReply{reply: reply, err: err}
		}()
		if err := barriers.AwaitHeld(applyCtx, beforeAside, ""); err != nil {
			select {
			case result := <-appliedReplies:
				t.Fatalf("apply finished before the held concurrent edit: %v", result.err)
			default:
				t.Fatalf("wait for the original apply's first aside: %v", err)
			}
		}
		userRestoreWriteFile(t, repo, rec3SharedPath, humanEdit)
		if err := os.Rename(filepath.Join(repo, rec3MovedPath), filepath.Join(repo, rec3MovedTo)); err != nil {
			t.Fatal(err)
		}
		if err := barriers.Release(beforeAside); err != nil {
			t.Fatal(err)
		}
		released = true
		// Nobody can read Dana's model rule while her store is away, so the restore runs and its session hears only that:
		// what it did is for later, by the same preview (DESIGN 16.7, DESIGN-COMPUTE 47.6).
		const ranAway = "the restore ran, and what it did is not returned"
		select {
		case result := <-appliedReplies:
			if result.reply != nil || result.err == nil || !strings.Contains(result.err.Error(), ranAway) {
				t.Fatalf("apply the held preview with both hosted data services stopped: %+v, %v", result.reply, result.err)
			}
		case <-applyCtx.Done():
			t.Fatalf("the local restore did not complete offline: %v", applyCtx.Err())
		}
		restoredPaths := slices.DeleteFunc(slices.Clone(directPaths), func(path string) bool {
			return path == rec3SharedPath || path == rec3MovedPath
		})
		conflictReasons := []struct {
			path   string
			reason string
		}{
			{path: rec3SharedPath, reason: mcp.RestoreConflictChanged},
			{path: rec3MovedPath, reason: mcp.RestoreConflictDeleted},
		}
		savedCopies := map[string]string{}
		for _, want := range conflictReasons {
			copies, err := filepath.Glob(filepath.Join(repo, want.path+".ur-restored-*"))
			if err != nil || len(copies) != 1 {
				t.Fatalf("the original of %s was saved beside the changed path %d times: %v", want.path, len(copies), err)
			}
			savedCopies[want.path] = filepath.Base(copies[0])
			userRestoreCheckFile(t, repo, savedCopies[want.path], headContents[want.path])
		}
		userRestoreCheckFile(t, repo, rec3SharedPath, humanEdit)
		userRestoreCheckFile(t, repo, rec3MovedTo, editedContents[rec3MovedPath])
		userRestoreCheckFile(t, repo, rec3WorkingPath, localWorking)
		for _, path := range []string{rec3ScratchPath, rec3MovedPath} {
			if _, err := os.Lstat(filepath.Join(repo, path)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s should be absent after apply: %v", path, err)
			}
		}
		for _, path := range directPaths[4:] {
			userRestoreCheckFile(t, repo, path, headContents[path])
		}
		checkUserRec3ShellFiles(t, repo, false)
		const laterWorking = "Dana edits the working file after restoration.\n"
		userRestoreWriteFile(t, repo, rec3WorkingPath, laterWorking)
		if replay, err := run.call(ctx, apply); replay != nil || err == nil || !strings.Contains(err.Error(), ranAway) {
			t.Fatalf("retry the same saved apply offline: %+v, %v", replay, err)
		}
		userRestoreCheckFile(t, repo, rec3WorkingPath, laterWorking)
		for _, name := range []string{WorldBlockEvs, WorldBlockGkm} {
			if _, available := world.Block(name).Status(); available {
				t.Fatalf("%s returned before the offline apply and replay completed", name)
			}
		}
		for _, name := range []string{WorldBlockGkm, WorldBlockEvs} {
			if err := world.Start(name); err != nil {
				t.Fatalf("restore the hosted %s service: %v", name, err)
			}
		}
		if evs.RunCount() != evsRuns+1 || gkm.RunCount() != gkmRuns+1 {
			t.Fatal("both storage services must return on the same stores after the cut")
		}
		// the same preview answers what it did once the rule can be read, and moves nothing again
		var applied *userRestoreReply
		awaitPassiveVaultT3(t, ctx, "the restore's own answer after the cut", func(ctx context.Context) (bool, error) {
			reply, err := run.call(ctx, apply)
			if err != nil && strings.Contains(err.Error(), "model_refused: ") {
				return false, nil
			}
			applied = reply
			return err == nil, err
		})
		if applied == nil || applied.Status != "applied" || applied.PreviewId != preview.PreviewId ||
			!slices.Equal(applied.Restored, restoredPaths) || len(applied.Conflicts) != len(conflictReasons) {
			t.Fatalf("the offline apply did not restore the ten attributable paths and report both concurrent changes: %+v", applied)
		}
		for index, want := range conflictReasons {
			conflict := applied.Conflicts[index]
			if conflict.Path != want.path || conflict.Reason != want.reason || !slices.Equal(conflict.Copies, []string{savedCopies[want.path]}) {
				t.Fatalf("the conflict for %s reports %q and the copies %q, not %q and %q", want.path, conflict.Reason, conflict.Copies,
					want.reason, savedCopies[want.path])
			}
		}
		userRestoreCheckFile(t, repo, rec3WorkingPath, laterWorking)
		if err := writer.Flush(ctx); err != nil {
			t.Fatalf("upload the one signed restore recorded during the cut: %v", err)
		}
		t.Log("the local restore used the pre-run working bytes while EVS and GKM were down, preserving Dana's changes")
		checkHostedRestore("after-local-restore", preview.PreviewId)

		gate, err := world.InstallApprovalGate(ctx, laptop)
		if err != nil {
			t.Fatalf("install the ordinary signed restore approval gate: %v", err)
		}
		shellPreview, err := run.call(ctx, &userRestoreArgs{DryRun: true, Paths: shellPaths})
		if err != nil || shellPreview == nil || shellPreview.Status != "preview" || shellPreview.PreviewId == "" ||
			!slices.Equal(shellPreview.pathNames(), shellPaths) || len(shellPreview.Conflicts) != 0 {
			t.Fatalf("preview the three explicitly selected shell changes: %v", err)
		}
		for _, diff := range shellPreview.Diff {
			if !diff.Shell {
				t.Fatalf("the approved preview did not mark %s as shell-attributed", diff.Path)
			}
		}
		unnamed, err := run.call(ctx, &userRestoreArgs{PreviewId: shellPreview.PreviewId, Paths: shellPaths[:2]})
		if unnamed != nil || err == nil || !strings.Contains(err.Error(), "shell paths") {
			t.Fatal("applying a preview without every shell path did not receive the ordinary refusal")
		}
		checkUserRec3ShellFiles(t, repo, false)
		shellApproval := approveUserRec3Restore(ctx, t, gate, phone.app, writer, phoneRecord, writerId, run, shellPreview, shellPaths, false,
			func() { checkUserRec3ShellFiles(t, repo, false) })
		checkUserRec3ShellFiles(t, repo, true)
		checkHostedRestore("after-shell-restore", shellPreview.PreviewId)

		const taintedPath = "local-review.txt"
		const taintedInitial = "The review starts here.\n"
		const taintedEdited = "The agent's revised review.\n"
		secondRepo := newUserRestoreWorktree(ctx, t, git, map[string]string{taintedPath: taintedInitial})
		tainted, closeTainted := restores.openRun(ctx, t, secondRepo, "tainted-rehearsal")
		defer closeTainted()
		tainted.edit(t, taintedPath, taintedEdited)
		if err := restores.runs.Taint(ctx, tainted.runId, sidecar.RunTaintUntrustedData); err != nil {
			t.Fatalf("persist the fixture run's real taint: %v", err)
		}
		taintedPreview, err := tainted.call(ctx, &userRestoreArgs{DryRun: true})
		if err != nil || taintedPreview == nil || taintedPreview.Status != "preview" || taintedPreview.PreviewId == "" ||
			len(taintedPreview.Diff) != 1 ||
			taintedPreview.Diff[0].Path != taintedPath || taintedPreview.Diff[0].Shell || len(taintedPreview.Conflicts) != 0 {
			t.Fatalf("preview the tainted run's ordinary file edit: %v, %+v", err, taintedPreview)
		}
		taintedApproval := approveUserRec3Restore(ctx, t, gate, phone.app, writer, phoneRecord, writerId, tainted, taintedPreview, nil, true,
			func() { userRestoreCheckFile(t, secondRepo, taintedPath, taintedEdited) })
		if taintedApproval == shellApproval {
			t.Fatal("the tainted run and shell preview reused one approval")
		}
		userRestoreCheckFile(t, secondRepo, taintedPath, taintedInitial)
		const laterReview = "Dana's revision after the approved restore.\n"
		userRestoreWriteFile(t, secondRepo, taintedPath, laterReview)
		approvedReplay, err := tainted.call(ctx, &userRestoreArgs{PreviewId: taintedPreview.PreviewId})
		if err != nil || approvedReplay == nil || approvedReplay.Status != "applied" ||
			!slices.Equal(approvedReplay.Restored, []string{taintedPath}) {
			t.Fatalf("replay the one-use restore after Dana saves again: %v", err)
		}
		userRestoreCheckFile(t, secondRepo, taintedPath, laterReview)
		use, err := gate.Inbox().Status(taintedApproval)
		if err != nil || use == nil || use.UsedCount != 1 || !use.Tainted {
			t.Fatalf("the tainted preview did not retain exactly one reserved use after replay: %v", err)
		}
		checkHostedRestore("after-tainted-replay", taintedPreview.PreviewId)

		if err := writer.Flush(ctx); err != nil {
			t.Fatalf("upload the approved restore receipts: %v", err)
		}
		if err := reader.Sync(ctx, vaultId); err != nil {
			t.Fatalf("open the signed history on Dana's independent phone: %v", err)
		}
		entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindRestore)
		// Pairs each locally verified conflict with its exact saved names.
		type recordedConflict struct {
			reason string
			copies []string
		}
		offlineConflicts := map[string]recordedConflict{}
		for _, conflict := range applied.Conflicts {
			offlineConflicts[conflict.Path] = recordedConflict{reason: conflict.Reason, copies: conflict.Copies}
		}
		// Correlates locally observed path results with the signed record.
		type recordedRestore struct {
			runId      sidecar.Id
			approvalId *sidecar.Id
			restored   []string
			conflicts  map[string]recordedConflict
		}
		expected := map[string]recordedRestore{
			preview.PreviewId:        {runId: run.runId, restored: restoredPaths, conflicts: offlineConflicts},
			shellPreview.PreviewId:   {runId: run.runId, approvalId: &shellApproval, restored: shellPaths},
			taintedPreview.PreviewId: {runId: tainted.runId, approvalId: &taintedApproval, restored: []string{taintedPath}},
		}
		if len(entries) != len(expected) {
			t.Fatalf("Dana's phone read %d signed restores, want %d", len(entries), len(expected))
		}
		// each of the three was asked for again, and is in the signed history once
		const restore = "signed restore"
		for previewId := range expected {
			closing.Effects().Did(restore, previewId)
		}
		closing.Effects().Read(restore, func(ctx context.Context) ([]string, error) {
			if err := reader.Sync(ctx, vaultId); err != nil {
				return nil, err
			}
			previewIds := []string{}
			entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindRestore)
			for _, entry := range entries {
				var body protocol.RestoreBody
				if err := proto.Unmarshal(entry.Body, &body); err != nil {
					return nil, err
				}
				previewIds = append(previewIds, hex.EncodeToString(body.GetPreviewId()))
			}
			return previewIds, nil
		})
		for _, entry := range entries {
			var body protocol.RestoreBody
			if err := proto.Unmarshal(entry.Body, &body); err != nil {
				t.Fatal(err)
			}
			id := hex.EncodeToString(body.GetPreviewId())
			want, exists := expected[id]
			if !exists || bytes.Contains(entry.Body, []byte(userRestoreCanary)) {
				t.Fatal("Dana's signed history contains an unexpected, duplicate or unredacted restore")
			}
			checkUserRestoreRecord(t, entry, want.runId, writerId, id, want.approvalId,
				uint32(len(want.restored)), uint32(len(want.conflicts)))
			restored := []string{}
			seenConflicts := map[string]bool{}
			for _, path := range body.GetPaths() {
				if path.GetResult() == mcp.RestoreResultRestored {
					if len(path.GetCopies()) != 0 {
						t.Fatal("the signed restore assigned a conflict copy to a restored path")
					}
					restored = append(restored, path.GetPath())
					continue
				}
				relative := path.GetPath()
				conflict, exists := want.conflicts[relative]
				if !exists || seenConflicts[relative] || conflict.reason != path.GetResult() || !slices.Equal(conflict.copies, path.GetCopies()) {
					t.Fatalf("the signed restore recorded an unexpected conflict for %s", relative)
				}
				seenConflicts[relative] = true
			}
			if !slices.Equal(restored, want.restored) || len(seenConflicts) != len(want.conflicts) {
				t.Fatal("the signed restore's path list disagrees with the applied preview")
			}
			delete(expected, id)
		}
		for _, dir := range []string{repo, secondRepo} {
			worktree, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range worktree {
				if strings.HasPrefix(item.Name(), ".ur-restore-") {
					t.Fatal("the completed restore left a hidden stage or aside in the worktree")
				}
			}
		}
		t.Log("Dana's independent phone verified the three signed restores, including the two one-use approvals")
		deviceNames := map[sidecar.Id]string{writerId: "laptop", phone.app.Core().Identity().SidecarId: "phone"}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: phoneConfig, deviceNames: deviceNames,
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			// her phone may have filed the vault before the laptop did
			statements: append([]string{"sidecar_admit by laptop"}, lostVaultStatements(ctx, t, phoneConfig, network.MemberId(), deviceNames)...),
		})
		closing.finish(ctx, t)
		if stock != nil {
			stock.completed = true
		}
	})
}

type userRec3StockRun struct {
	seed        string
	checkpoint  string
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

func readUserRec3Schedule(t testing.TB) *userRec3StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("REC-3 requires the hosted stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	stock := &userRec3StockRun{seed: seedText}
	if chaos == "1" {
		checkpoints := [...]string{"after-shell-restore", "after-tainted-replay", "after-local-restore"}
		stock.checkpoint = checkpoints[seed%uint64(len(checkpoints))]
	}
	return stock
}

func (stock *userRec3StockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	chaos := stock.checkpoint != ""
	wantCuts := 0
	if chaos {
		wantCuts = 1
	}
	if storeFaults := stock.storeFaults.Load(); !stock.completed || stock.cuts != wantCuts || storeFaults != 0 {
		t.Fatalf("REC-3 completed=%t, verified %d additional EVS outages (want %d), and observed %d store fault plans",
			stock.completed, stock.cuts, wantCuts, storeFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"REC-3","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		stock.seed, chaos, stock.cuts)
}

// The enrolled phone reads one completed restore from the laptop's signed
// stream before, during and after the additional hosted EVS outage.
func (stock *userRec3StockRun) checkRestore(ctx context.Context, t testing.TB, world *World, phone *sdk.Sidecar,
	writer *sidecar.SidecarRecord, reader *sidecar.RecordReader, vaultId, writerId sidecar.Id, checkpoint, previewId string) {
	t.Helper()
	if stock == nil || stock.checkpoint != checkpoint {
		return
	}
	if err := writer.Flush(ctx); err != nil {
		t.Fatalf("publish the restore selected for the additional outage: %v", err)
	}
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("verify the selected restore on Dana's phone: %v", err)
	}
	entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindRestore)
	var selected *sidecar.RecordReadEntry
	for _, entry := range entries {
		var restore protocol.RestoreBody
		if err := proto.Unmarshal(entry.Body, &restore); err != nil {
			t.Fatalf("decode the signed restore body: %v", err)
		}
		if hex.EncodeToString(restore.GetPreviewId()) == previewId {
			selected = entry
			break
		}
	}
	if selected == nil || selected.State != sidecar.RecordEntryLive || selected.BodyInvalid || len(selected.Copies) != 1 ||
		!bytes.Equal(selected.Header.Header.GetWriterSidecarId(), writerId.Bytes()) {
		t.Fatal("the phone did not verify the selected restore in the laptop's signed record stream")
	}
	source := selected.Copies[0]
	if source == nil || source.Path == "" || source.StreamSidecarId != writerId {
		t.Fatal("the phone did not verify the path of the selected restore")
	}
	var signed bridge.Signed
	if err := proto.Unmarshal(selected.SignedBytes, &signed); err != nil || len(signed.GetSignature()) == 0 {
		t.Fatalf("open the selected restore's verified signed header: %v", err)
	}
	repo := phone.Core().EvsClient().Repo(vaultId)
	args := &sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(writerId), Path: source.Path, Fresh: true}
	var before bytes.Buffer
	baseline, err := repo.ReadHead(ctx, args, &before)
	if err != nil || baseline == nil || baseline.Path != source.Path || baseline.Version == 0 ||
		baseline.CommitVersion != source.Version || baseline.RefId == (sidecar.Id{}) ||
		baseline.PushId == (sidecar.Id{}) || baseline.SignerSidecarId != writerId {
		t.Fatalf("read the original signed EVS file for the selected restore: %v", err)
	}
	var original protocol.RecordEntry
	if err := proto.Unmarshal(before.Bytes(), &original); err != nil || !proto.Equal(original.GetHeader(), &signed) ||
		sidecar.RecordLeafHash(original.GetHeader().GetBody()) != selected.Leaf {
		t.Fatalf("read the verified restore signature and leaf from its original EVS file: %v", err)
	}

	args.Version = baseline.Version
	readVersion := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var content bytes.Buffer
		info, err := repo.ReadVersion(window, args, &content)
		return info, content.Bytes(), err
	}
	evs := world.Block(WorldBlockEvs)
	runs := evs.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the fixture's hosted EVS for the independent restore read: %v", err)
	}
	info, content, err := readVersion()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(content) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the fresh restore read did not return a retryable EVS 503 with zero bytes: %v", err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != runs {
		t.Fatal("EVS did not stay stopped through the independent phone read")
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the fixture's hosted EVS on its original stores: %v", err)
	}
	if evs.RunCount() != runs+1 {
		t.Fatal("the fixture's hosted EVS did not restart exactly once")
	}
	info, content, err = readVersion()
	if err != nil || info == nil || info.Path != baseline.Path || info.RefId != baseline.RefId ||
		info.Version != baseline.Version || info.CommitVersion != baseline.CommitVersion || info.PushId != baseline.PushId ||
		info.SignerSidecarId != writerId || info.GitOid != baseline.GitOid || !bytes.Equal(content, before.Bytes()) {
		t.Fatalf("the fresh read after EVS recovered did not verify the original signed restore: %v", err)
	}
	stock.cuts++
	t.Logf("REC-3 observed EVS 503 with zero bytes at %s and the phone recovered the original signed restore after restart", checkpoint)
}

// Checks that the live worktree has the expected content, executable bit,
// relative symlink and untouched targets before or after explicit approval.
func checkUserRec3ShellFiles(t testing.TB, worktree string, restored bool) {
	t.Helper()
	content, target := rec3ChangedShellCopy, rec3LinkAfter
	executable := true
	if restored {
		content, target = rec3OriginalShellCopy, rec3LinkBefore
		executable = false
	}
	userRestoreCheckFile(t, worktree, rec3ShellCopy, content)
	userRestoreCheckFile(t, worktree, rec3ShellMode, rec3OriginalShellMode)
	info, err := os.Stat(filepath.Join(worktree, rec3ShellMode))
	if err != nil || !info.Mode().IsRegular() || (info.Mode().Perm()&0o111 != 0) != executable {
		t.Fatalf("the shell path's executable bit did not match the approved state: %v", err)
	}
	actual, err := os.Readlink(filepath.Join(worktree, rec3ShellLink))
	if err != nil || actual != target {
		t.Fatalf("the shell path's symlink did not match the expected local target: %v", err)
	}
	userRestoreCheckFile(t, worktree, rec3LinkBefore, "Original link target.\n")
	userRestoreCheckFile(t, worktree, rec3LinkAfter, "Other link target.\n")
}

// Reads the exact pending action independently on the phone and spends the
// phone's ordinary device-key decision in the MCP session.
func approveUserRec3Restore(ctx context.Context, t testing.TB, gate *sidecar.ApprovalGate, phone *sdk.Sidecar,
	writer, phoneRecord *sidecar.SidecarRecord, writerId sidecar.Id, run *userRestoreRun, preview *userRestoreReply, shellPaths []string,
	tainted bool, checkPendingFiles func()) sidecar.Id {
	t.Helper()
	apply := &userRestoreArgs{PreviewId: preview.PreviewId, Paths: shellPaths}
	pending, err := run.call(ctx, apply)
	if err != nil || pending == nil || pending.Status != "approval_pending" || pending.PreviewId != preview.PreviewId ||
		pending.ApprovalId == "" || len(pending.Restored) != 0 {
		t.Fatalf("request a one-use decision for the exact preview: %v", err)
	}
	checkPendingFiles()
	approvalId, err := sidecar.ParseId(pending.ApprovalId)
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := run.call(ctx, apply)
	if err != nil || repeated == nil || repeated.Status != "approval_pending" || repeated.ApprovalId != pending.ApprovalId {
		t.Fatalf("repeat the pending request without creating another approval: %v", err)
	}
	checkPendingFiles()
	if err := writer.Flush(ctx); err != nil {
		t.Fatalf("publish the signed restore request: %v", err)
	}
	approvals := phone.GetApprovals()
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
	if shown.Kind != sdk.SidecarApprovalKindRequest || shown.Action != "restore" || shown.Uses != 1 ||
		shown.Channel != "device" || !strings.Contains(shown.Text, preview.PreviewId) {
		t.Fatal("the SDK did not display the exact one-use restore")
	}
	for _, path := range shellPaths {
		if !strings.Contains(shown.Text, path) {
			t.Fatalf("the SDK approval did not show shell path %s", path)
		}
	}
	showUserNet(caseCloseRunning.Load(), "phone", "the restore's card", shown.Text, append([]string{preview.PreviewId}, shellPaths...)...)
	rows, err := phoneRecord.Approvals().Pending(ctx)
	if err != nil {
		t.Fatalf("read the phone's signed pending restore from the vault: %v", err)
	}
	var requested *sidecar.StoredApprovalRequest
	for _, row := range rows {
		if row.Request != nil && row.Request.ApprovalId() == approvalId {
			if row.Refused != nil || row.Flagged != tainted || row.WriterSidecarId != writerId {
				t.Fatal("the signed pending record did not have the expected approval posture")
			}
			requested = row.Request
			break
		}
	}
	if requested == nil || requested.Action == nil || requested.Request.GetTainted() != tainted ||
		requested.Action.Action.GetKind() != uint32(sidecar.SidecarActionRestore) || !bytes.Equal(requested.Request.GetRequesterSidecarId(), writerId.Bytes()) ||
		!bytes.Equal(requested.Request.GetRunId(), run.runId.Bytes()) ||
		!bytes.Equal(requested.Action.Action.GetRestoreRunId(), run.runId.Bytes()) ||
		hex.EncodeToString(requested.Action.Action.GetRestorePreviewId()) != preview.PreviewId ||
		!slices.Equal(requested.Action.Action.GetRestorePaths(), shellPaths) {
		t.Fatal("the phone did not verify a signed request binding the run, preview, paths and taint")
	}
	if uses, known := requested.Uses(); !known || uses != 1 {
		t.Fatal("the signed restore request did not ask for exactly one use")
	}
	s12SdkResult(ctx, t, "approve the exact restore on Dana's phone", func(callback sdk.SidecarResultCallback) {
		decideShownApproval(approvals, shown, sdk.SidecarDecisionApprove, callback)
	})
	if err := phoneRecord.Flush(ctx); err != nil {
		t.Fatalf("publish the decision from the phone's own signer: %v", err)
	}
	decision, err := writer.Approvals().Decision(ctx, approvalId)
	requestHash := requested.Sha256()
	if err != nil || decision == nil || decision.Decision.GetUses() != 1 || decision.Decision.GetDecision() != uint32(protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE) ||
		decision.Decision.GetChannel() != uint32(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE) ||
		!bytes.Equal(decision.Decision.GetApprovalId(), approvalId.Bytes()) || !bytes.Equal(decision.Decision.GetRequestSha256(), requestHash[:]) ||
		!bytes.Equal(decision.Decision.GetPayloadSha256(), requested.Request.GetPayloadSha256()) ||
		!bytes.Equal(decision.Decision.GetRequesterSidecarId(), writerId.Bytes()) ||
		!bytes.Equal(decision.Signed.GetSignerId(), phone.Core().Identity().SidecarId.Bytes()) {
		t.Fatalf("the laptop did not verify the phone's one-use decision: %v", err)
	}
	if err := gate.Inbox().Poll(ctx); err != nil {
		t.Fatalf("load the phone's verified approval into the laptop gate: %v", err)
	}
	checkPendingFiles()
	applied, err := run.call(ctx, apply)
	if err != nil || applied == nil || applied.Status != "applied" || applied.PreviewId != preview.PreviewId ||
		!slices.Equal(applied.Restored, preview.pathNames()) || len(applied.Conflicts) != 0 {
		t.Fatalf("apply the exact approved preview once: %v", err)
	}
	status, err := gate.Inbox().Status(approvalId)
	if err != nil || status == nil || status.UsedCount != 1 || status.Tainted != tainted ||
		!slices.Equal(status.Channels, []protocol.ApprovalChannel{protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE}) {
		t.Fatalf("the restore did not consume the approved device decision once: %v", err)
	}
	return approvalId
}

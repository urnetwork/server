//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the record keeps of a private input an attached harness's call waits on (DESIGN-COMPUTE §37.17), in the room of
// user_human_room_test.go. Such a run has no journal of ur's own, so the daemon keeps the end beside it by itself.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// Dana's recorded session asks for one value three times through enclave_exec. She types it once and cancels twice, the
// second time after the session ended with the dialog still open. The run's record says of each who answered, on which
// device, when and how. It says neither what the dialog called the value, nor where it was to go, nor the value. The
// run's newest Coverage counts all three, so the last answer has it written again (37.22).
func TestE2eUserHuman10AttachedRecord(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-10")
	t.Cleanup(func() { stock.report(t) })
	runUserHumanRoom(t, "HUMAN-10", "dana-human10r", func(ctx context.Context, t testing.TB, dana *userHumanRoom) {
		const token, label, command = "synthetic-harbor-token-31", "Harbor registry", `cat ⟦ask:token:Harbor registry⟧; echo; echo logged in`
		dana.values["the registry token"] = token
		run, relay := dana.openSession(ctx, t, "dana-harbor-session", "Log in to my registry.")
		began := time.Now()
		type called struct {
			result *mcpclient.CallToolResult
			err    error
		}
		ask := func(answer func()) called {
			t.Helper()
			done := make(chan called, 1)
			go func() {
				result, err := relay.CallTool(ctx, &mcpclient.CallToolParams{Name: "enclave_exec", Arguments: map[string]any{"enclave": userHumanRoomName, "command": command}})
				done <- called{result: result, err: err}
			}()
			answer()
			ended := <-done
			if ran := len(dana.room.system.privates()); ran != 1 {
				t.Fatalf("%d private commands ran in build1, want the answered one: %v", ran, ended.err)
			}
			return ended
		}
		if ended := ask(func() {
			shown := dana.requireDialog(ctx, t, 0, "enclave_exec", command, "token", label)
			stock.outage(ctx, t, dana.dana, func() { dana.dialog.submit(t, shown, userHumanUse{}, token) })
		}); ended.err != nil || ended.result.IsError {
			t.Fatalf("the answered call: %v, %s", ended.err, userHumanRoomJson(t, ended.result))
		}
		if ended := ask(func() {
			dana.dialog.cancel(t, dana.requireDialog(ctx, t, 1, "enclave_exec", command, "token", label))
		}); ended.err == nil && !ended.result.IsError {
			t.Fatalf("the canceled call: %s", userHumanRoomJson(t, ended.result))
		}
		private := []string{label, token, "Harbor", "echo logged in", userHumanRoomName}
		counted := func(declined uint64) {
			t.Helper()
			awaitUserPrivateCounts(ctx, t, dana.phoneRecord, dana.phoneRecord.Reader(), dana.vaultId, run.RunId,
				&protocol.PrivateCounts{InputsAsked: 3, InputsAnswered: 1, InputsDeclined: declined}, private...)
		}
		if ended := ask(func() {
			shown := dana.requireDialog(ctx, t, 1, "enclave_exec", command, "token", label)
			dana.harness.hook(ctx, t, "dana-harbor-session", "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
			counted(1)
			dana.dialog.cancel(t, shown)
		}); ended.err == nil && !ended.result.IsError {
			t.Fatalf("the call canceled after its session ended: %s", userHumanRoomJson(t, ended.result))
		}
		counted(2)

		kept := dana.awaitHumanRecord(ctx, t, run.RunId, 3, private...)
		answered, declined := kept[0], kept[1]
		if late := kept[2]; late.State != sidecar.HarnessHumanInputDeclined || late.Why != "declined" {
			t.Errorf("the run's record says %s of the last", userHumanRoomJson(t, late))
		}
		if answered.State != sidecar.HarnessHumanInputAnswered || answered.Fields[0].Filled != sidecar.HarnessHumanFilledTyped || answered.Why != "" ||
			declined.State != sidecar.HarnessHumanInputDeclined || declined.Fields[0].Filled != "" || declined.Why != "declined" {
			t.Errorf("the run's record says %s and %s", userHumanRoomJson(t, answered), userHumanRoomJson(t, declined))
		}
		for _, input := range kept {
			if input.RunId != run.RunId || input.ToolName != "enclave_exec" || input.MemberId != dana.dana.owner.MemberId ||
				input.DeviceId != dana.phone.app.Core().Identity().SidecarId || input.At.Before(began) || time.Now().Before(input.At) {
				t.Errorf("the run's record says %s", userHumanRoomJson(t, input))
			}
		}
		stock.pass()
	})
}

// Waits until the run's record holds count ends of private inputs, as her app's copy of the vault reads them, oldest
// first. None may hold a text of private.
func (self *userHumanRoom) awaitHumanRecord(ctx context.Context, t testing.TB, runId sidecar.Id, count int, private ...string) []*sidecar.HarnessHumanInput {
	t.Helper()
	kept := []*sidecar.HarnessHumanInput{}
	reader := self.phoneRecord.Reader()
	awaitPassiveVaultT3(t, ctx, "the run's private inputs on record", func(ctx context.Context) (bool, error) {
		userBot4Flush(ctx, t, self.phoneRecord)
		if err := reader.Sync(ctx, self.vaultId); err != nil {
			return false, err
		}
		if _, err := reader.FetchBodies(ctx, self.vaultId, nil); err != nil {
			return false, err
		}
		entries := slices.Clone(reader.Entries(self.vaultId))
		entries = slices.DeleteFunc(entries, func(entry *sidecar.RecordReadEntry) bool {
			return entry.Kind() != sidecar.RecordKindHookEvent || !slices.Equal(entry.Header.Header.GetRunId(), runId.Bytes())
		})
		slices.SortFunc(entries, func(a, b *sidecar.RecordReadEntry) int {
			return int(int64(a.Header.Header.GetSeq()) - int64(b.Header.Header.GetSeq()))
		})
		kept = kept[:0]
		for _, entry := range entries {
			body := &protocol.HookEventBody{}
			if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || proto.Unmarshal(entry.BodyBytes(), body) != nil {
				return false, errors.New("a hook_event entry of the run's does not read")
			}
			if body.GetEvent() != string(sidecar.HarnessEventHumanInput) {
				continue
			}
			for _, text := range private {
				if strings.Contains(string(body.GetPayload()), text) {
					return false, fmt.Errorf("the record of a private input holds %q", text)
				}
			}
			input := &sidecar.HarnessHumanInput{}
			if err := json.Unmarshal(body.GetPayload(), input); err != nil {
				return false, err
			}
			if len(input.Fields) != 1 {
				return false, fmt.Errorf("a private input on record has %d fields", len(input.Fields))
			}
			kept = append(kept, input)
		}
		return count <= len(kept), nil
	})
	if len(kept) != count {
		t.Fatalf("the run's record holds %d private inputs, want %d", len(kept), count)
	}
	return kept
}

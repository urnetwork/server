//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

func gatewaySessionRecords(t testing.TB, ctx context.Context, world *World, network *WorldNetwork) (sidecar.Id, *sidecar.SidecarRecord, *sidecar.RecordReader) {
	t.Helper()
	for _, device := range network.Clients {
		if _, err := device.EvsClient(); err != nil {
			world.FailProgress(t, "the gateway history EVS client on "+device.Name, err, nil)
		}
	}
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		world.FailProgress(t, "create the member's gateway history vault", err, nil)
	}
	awaitWorldRepoKeys(t, ctx, world, network, vaultId)
	records := make([]*sidecar.SidecarRecord, 0, len(network.Clients))
	for _, device := range network.Clients {
		running := device.Sidecar()
		record, err := running.Record()
		if err == nil {
			err = record.BindMemberReplica(device.Follower().Client(), running.EvsClient())
		}
		if err != nil {
			world.FailProgress(t, "bind gateway history on "+device.Name, err, nil)
		}
		records = append(records, record)
	}
	return vaultId, records[0], records[1].Reader()
}

// Bridges the gateway hook into the device's actual session recorder. The hook's production installation and the
// model_call writer are separate from the session entries this fixture verifies across EVS.
type gatewaySessionRecorder struct {
	journal *sidecar.SessionGatewayRecorder
	mu      sync.Mutex
	ended   []gatewaySessionEnd
}

type gatewaySessionEnd struct {
	binding sidecar.GatewayBinding
	result  *sidecar.SessionGatewayEnded
}

func (self *gatewaySessionRecorder) Begin(ctx context.Context, begin *sidecar.GatewayRecordBegin) (sidecar.GatewayRecordCall, error) {
	binding := begin.Binding
	if binding == nil || binding.Handle == "" || len(binding.Marks) != 0 {
		return nil, errors.New("the gateway test requires a bound run with no marks")
	}
	call, err := self.journal.Begin(ctx, &sidecar.SessionGatewayBinding{
		RunId: binding.RunId, AgentId: &binding.AgentId, GrantId: binding.GrantId, Handle: binding.Handle, Tainted: binding.Tainted,
	}, &sidecar.SessionGatewayRequest{Api: begin.Api, Renderer: begin.Renderer, Body: begin.Body})
	if err != nil {
		return nil, err
	}
	return &gatewaySessionRecordCall{recorder: self, call: call, binding: *binding}, nil
}

func (self *gatewaySessionRecorder) Cut(context.Context, *sidecar.GatewayRecordCut) error {
	return errors.New("the gateway test does not restore cut calls")
}

type gatewaySessionRecordCall struct {
	recorder *gatewaySessionRecorder
	call     *sidecar.SessionGatewayCall
	binding  sidecar.GatewayBinding
}

func (self *gatewaySessionRecordCall) ResponseItem(ctx context.Context, item []byte) (sidecar.Id, error) {
	return self.call.ResponseItem(ctx, item)
}

func (self *gatewaySessionRecordCall) End(ctx context.Context, end *sidecar.GatewayRecordEnd) error {
	result, err := self.call.End(ctx, &sidecar.SessionGatewayEnd{RequestId: end.RequestId})
	if err != nil {
		return err
	}
	if end.Outcome != sidecar.GatewayRecordCompleted || result.Unrendered != nil {
		return errors.New("the gateway test's call did not complete with a renderable context")
	}
	self.recorder.mu.Lock()
	defer self.recorder.mu.Unlock()
	self.recorder.ended = append(self.recorder.ended, gatewaySessionEnd{binding: self.binding, result: result})
	return nil
}

type gatewaySessionContent struct {
	renderer, prompt, answer string
}

func checkGatewaySessionHistory(t testing.TB, ctx context.Context, world *World, recorder *gatewaySessionRecorder,
	writer *sidecar.SidecarRecord, reader *sidecar.RecordReader, vaultId sidecar.Id, calls []*computetest.ScriptedCall, content map[sidecar.Id]gatewaySessionContent) {
	t.Helper()
	var ended []gatewaySessionEnd
	func() {
		recorder.mu.Lock()
		defer recorder.mu.Unlock()
		ended = append(ended, recorder.ended...)
	}()
	if len(ended) != len(calls) {
		t.Fatalf("%d recorded calls, want %d", len(ended), len(calls))
	}
	byRun := make(map[sidecar.Id]gatewaySessionEnd, len(ended))
	for _, event := range ended {
		call := event.result.Context
		want, expected := content[event.binding.GrantId]
		if !expected || event.result.Continues != nil || call.Renderer != want.renderer || !call.Exact || len(call.RequestSha256) != sha256.Size ||
			len(call.InputNodeId) != len(sidecar.Id{}) || len(call.OutputNodeIds) != 1 || len(call.OutputNodeIds[0]) != len(sidecar.Id{}) {
			t.Fatalf("the gateway recorded the wrong context for %s", want.renderer)
		}
		byRun[event.binding.RunId] = event
	}
	if len(byRun) != len(calls) {
		t.Fatal("two independent gateway sessions shared a run")
	}
	for _, modelCall := range calls {
		request := modelCall.Request
		if modelCall.Err != nil || request.RunId == nil || request.AgentId == nil || request.Binding == nil {
			t.Fatal("a gateway model request lacked its recorded binding")
		}
		event, found := byRun[*request.RunId]
		if !found || request.Binding.GrantId != event.binding.GrantId || *request.AgentId != event.binding.AgentId {
			t.Fatal("a gateway model request used a different binding from its recorded context")
		}
	}
	if err := flushCaseRecord(ctx, writer); err != nil {
		world.FailProgress(t, "flush gateway session history to EVS", err, nil)
	}
	if err := reader.Sync(ctx, vaultId); err != nil {
		world.FailProgress(t, "sync gateway session history on a second device", err, nil)
	}
	if _, err := reader.FetchBodies(ctx, vaultId, nil); err != nil {
		world.FailProgress(t, "open gateway session entry bodies on the second device", err, nil)
	}
	entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindSessionEntry)
	if len(entries) != 2*len(calls) {
		t.Fatalf("the peer reads %d session entries, want one input and one output per call", len(entries))
	}
	nodes := make(map[sidecar.Id]*protocol.SessionEntryBody, len(entries))
	for _, entry := range entries {
		body := &protocol.SessionEntryBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatalf("open a gateway session entry: %v", err)
		}
		nodeId := sidecar.Id(body.GetNodeId())
		runId := sidecar.Id(entry.Header.Header.GetRunId())
		event, found := byRun[runId]
		if !found || nodes[nodeId] != nil || len(body.GetParentRunId()) != 0 || !bytes.Equal(entry.Header.Header.GetAgentId(), event.binding.AgentId.Bytes()) ||
			(!bytes.Equal(body.GetNodeId(), event.result.Context.InputNodeId) && !bytes.Equal(body.GetNodeId(), event.result.Context.OutputNodeIds[0])) {
			t.Fatal("the peer read a duplicate or cross-run gateway session node")
		}
		nodes[nodeId] = body
	}
	for _, event := range ended {
		call := event.result.Context
		input := nodes[sidecar.Id(call.InputNodeId)]
		output := nodes[sidecar.Id(call.OutputNodeIds[0])]
		if input == nil || output == nil || len(input.GetParentNodeId()) != 0 || !bytes.Equal(output.GetParentNodeId(), call.InputNodeId) {
			t.Fatal("the peer's gateway session history did not link the recorded input and output")
		}
		want := content[event.binding.GrantId]
		checkGatewayHistoryMessage(t, input.GetItem(), "user", want.prompt)
		checkGatewayHistoryMessage(t, output.GetItem(), "assistant", want.answer)
		renderer, err := sidecar.SessionRendererOf(want.renderer)
		if err != nil {
			t.Fatal(err)
		}
		node := &sidecar.SessionRenderNode{NodeId: sidecar.Id(call.InputNodeId), Type: sidecar.SessionNodeMessage, Item: input.GetItem(), Parts: input.GetParts()}
		render, err := renderer.Context([]*sidecar.SessionRenderNode{node}, nil, func(id sidecar.Id) (*sidecar.SessionRenderNode, bool) {
			return node, id == node.NodeId
		})
		if err != nil {
			t.Fatal(err)
		}
		render.Params = call.Params
		digest, err := sidecar.SessionRequestSha256(renderer, render)
		if err != nil || !bytes.Equal(digest[:], call.RequestSha256) {
			t.Fatalf("the peer could not reconstruct the recorded request for %s: %v", want.renderer, err)
		}
	}
}

func checkGatewayHistoryMessage(t testing.TB, item []byte, role, text string) {
	t.Helper()
	var message struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(item, &message); err != nil || message.Role != role {
		t.Fatalf("the peer stored a %q item, want %q: %v", message.Role, role, err)
	}
	var got string
	if err := json.Unmarshal(message.Content, &got); err != nil {
		var blocks []struct{ Text string }
		if err := json.Unmarshal(message.Content, &blocks); err != nil || len(blocks) != 1 {
			t.Fatalf("the peer stored invalid %s message content: %v", role, err)
		}
		got = blocks[0].Text
	}
	if got != text {
		t.Fatalf("the peer's %s text was %q, want %q", role, got, text)
	}
}

//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A watching device's attachment over an in-process byte stream, with the shipped origin check and codec at both ends and
// the desktop's own daemon behind it. DUE's cases watch a run this way. BOT-5 itself goes through the product's remote
// Harness (user_bot_remote_link_test.go).
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
)

// What the desktop answers another member's device.
var errUserBot5OtherMember = errors.New("the device is not a consented device of this desktop's member")

// The fixture's transport ends here. The shipped verifier checks a fresh,
// session-bound origin using the key from the receiving desktop's signed log.
func userBot5AttachHeader(daemon *userBot5Daemon, peer *sidecar.Sidecar) (*sidecar.HarnessAttachHeader, error) {
	identity := peer.Identity()
	if identity == nil {
		return nil, sidecar.ErrSidecarNoIdentity
	}
	var exchangeHash [sha256.Size]byte
	if _, err := rand.Read(exchangeHash[:]); err != nil {
		return nil, err
	}
	desktopId := daemon.desktop.Sidecar().Identity().SidecarId
	statement, err := sidecar.NewHarnessAttachOrigin(&sidecar.HarnessAttachOriginArgs{
		NetworkId: identity.NetworkId, SidecarId: identity.SidecarId, DeviceSidecarId: desktopId, Mode: sidecar.HarnessAttachModeCarried,
		ExchangeHash: exchangeHash[:], Origin: sidecar.HarnessPersonOrigin(),
	})
	if err != nil {
		return nil, err
	}
	signed, err := peer.SignHarnessAttachOrigin(statement)
	if err != nil {
		return nil, err
	}
	state := daemon.desktop.Follower().VerifiedState()
	header, err := sidecar.VerifyHarnessAttachOrigin(signed, ed25519.PublicKey(state.IdentityKey(identity.SidecarId)), &sidecar.HarnessAttachExpect{
		NetworkId: daemon.desktop.Sidecar().Identity().NetworkId, SidecarId: identity.SidecarId, DeviceSidecarId: desktopId, ExchangeHash: exchangeHash[:],
	})
	if err != nil {
		return nil, err
	}
	row := state.SidecarRow(header.SidecarId)
	acl, err := state.Acl()
	if err != nil {
		return nil, err
	}
	memberId := daemon.desktop.MemberId
	if row == nil || row.GetRevokedAt() != 0 || len(row.GetTagIds()) != 0 || !bytes.Equal(row.GetMemberId(), memberId.Bytes()) ||
		!acl.ConsentedFor(header.SidecarId, memberId) || header.Origin == nil || header.Origin.Kind != sidecar.HarnessOriginPerson {
		return nil, errUserBot5OtherMember
	}
	return header, nil
}

// One fixture attachment, with a separate byte stream and local daemon session.
type userBot5Attach struct {
	codec *sidecar.HarnessRpcCodec
	done  chan error
	stop  func() bool
	once  sync.Once
}

// Runs the shipped codec at both ends of the in-process byte stream.
func openUserBot5Attach(ctx context.Context, daemon *userBot5Daemon, peer *sidecar.Sidecar) (*userBot5Attach, error) {
	header, err := userBot5AttachHeader(daemon, peer)
	if err != nil {
		return nil, err
	}
	left, right := sidecar.NewHarnessAttachPipe(header, nil)
	codec := sidecar.NewHarnessRpcCodec(left, sidecar.HarnessRpcCaller, nil)
	receiver := sidecar.NewHarnessRpcCodec(right, sidecar.HarnessRpcReceiver, nil)
	finished := make(chan error, 1)
	go func() { finished <- serveUserBot5Attach(ctx, daemon, receiver) }()
	cancelClose := context.AfterFunc(ctx, func() { codec.Close() })
	hello := sidecar.NewHarnessRpcHelloArgs(sidecar.HarnessRpcModeManage, sidecar.HarnessRpcHarnessUr)
	if _, err := codec.Hello(hello); err != nil {
		codec.Close()
		<-finished
		cancelClose()
		return nil, err
	}
	return &userBot5Attach{codec: codec, done: finished, stop: cancelClose}, nil
}

// Opens an attachment for a device whose genuine admission should stand.
func requireUserBot5Attach(ctx context.Context, t testing.TB, daemon *userBot5Daemon, peer *sidecar.Sidecar) *userBot5Attach {
	t.Helper()
	link, err := openUserBot5Attach(ctx, daemon, peer)
	if err != nil {
		t.Fatalf("open the admitted person's desktop attachment: %v", err)
	}
	return link
}

// Closes only this view. The desktop daemon owns the run.
func (self *userBot5Attach) close(t testing.TB) {
	t.Helper()
	self.once.Do(func() {
		self.codec.Close()
		if err := <-self.done; err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, sidecar.ErrHarnessRpcClosed) && !errors.Is(err, context.Canceled) {
			t.Errorf("the private attachment ended with a receiver error: %v", err)
		}
		self.stop()
	})
}

// The fixture only dispatches the supported view and control methods. The
// normal daemon, rather than the attach client, decides their meaning.
func serveUserBot5Attach(ctx context.Context, daemon *userBot5Daemon, wire *sidecar.HarnessRpcCodec) error {
	defer wire.Close()
	client, err := daemon.dial(ctx)
	if err != nil {
		return err
	}
	defer client.Close()
	if _, err := wire.AcceptHello(sidecar.NewHarnessRpcHelloArgs(sidecar.HarnessRpcModeManage, sidecar.HarnessRpcHarnessUr)); err != nil {
		return err
	}
	for {
		command, err := wire.ReadCommand()
		if errors.Is(err, sidecar.ErrHarnessRpcRefused) {
			continue
		}
		if err != nil {
			return err
		}
		result, err := dispatchUserBot5Attach(ctx, daemon, client, wire, command)
		if err != nil {
			if err := wire.WriteResponse(sidecar.NewHarnessRpcFailure(command.Id, command.Type, err.Error())); err != nil {
				return err
			}
			continue
		}
		reply, err := sidecar.NewHarnessRpcSuccess(command.Id, command.Type, result)
		if err != nil {
			return err
		}
		if err := wire.WriteResponse(reply); err != nil {
			return err
		}
	}
}

// Translates the minimal hosted fixture view to existing native daemon calls.
func dispatchUserBot5Attach(ctx context.Context, daemon *userBot5Daemon, client *sidecar.DaemonClient,
	wire *sidecar.HarnessRpcCodec, command *sidecar.HarnessRpcCommand) (any, error) {
	agentId := daemon.agent.Id().String()
	if command.Origin == nil || command.Origin.Kind != sidecar.HarnessOriginPerson {
		return nil, sidecar.ErrHarnessPersonOnly
	}
	switch command.Type {
	case sidecar.HarnessRpcListAgents:
		var agent sidecar.HarnessAgentReply
		err := client.Call(ctx, sidecar.HarnessDaemonMethodAgent, &sidecar.HarnessAgentParams{Network: daemon.network, Agent: agentId}, true, &agent)
		return []sidecar.HarnessAgentReply{agent}, err
	case sidecar.HarnessRpcManageSubscribe:
		var after map[string]uint64
		if !command.Decode("from", &after) || len(after) != 1 {
			return nil, errors.New("the private viewer must give this agent's cursor")
		}
		cursor, ok := after[agentId]
		if !ok {
			return nil, sidecar.ErrHarnessAgentUnknown
		}
		reply, err := daemon.events(ctx, client, cursor, 0)
		if err != nil {
			return nil, err
		}
		for _, raw := range reply.Events {
			var event sidecar.HarnessEvent
			if err := json.Unmarshal(raw, &event); err != nil {
				return nil, err
			}
			if userBot5ApprovalEvent(&event) {
				continue
			}
			if err := wire.WriteEvent(&event); err != nil {
				return nil, err
			}
		}
		return userBot5CursorReply{Next: reply.Next, Gap: reply.Gap}, nil
	case sidecar.HarnessRpcPrompt, sidecar.HarnessRpcSteer, sidecar.HarnessRpcFollowUp, sidecar.HarnessRpcAbort:
		if command.Agent() != agentId {
			return nil, sidecar.ErrHarnessAgentUnknown
		}
		var prompt string
		if command.Type != sidecar.HarnessRpcAbort && !command.Decode("message", &prompt) {
			return nil, errors.New("the prompt names no message")
		}
		var reply sidecar.HarnessPromptReply
		err := client.Call(ctx, sidecar.HarnessDaemonMethodPrompt,
			&sidecar.HarnessPromptParams{Network: daemon.network, Agent: agentId, Mode: command.Type, Text: prompt}, true, &reply)
		return &reply, err
	default:
		return nil, sidecar.ErrHarnessRpcRefused
	}
}

// Sends one command over the fixture attachment and reads its matching acknowledgement.
func (self *userBot5Attach) call(t testing.TB, method string, fields map[string]any, result any) []*sidecar.HarnessEvent {
	t.Helper()
	id := sidecar.NewId().String()
	command := sidecar.NewHarnessRpcCommand(id, method)
	for key, value := range fields {
		if err := command.SetField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := self.codec.WriteCommand(nil, command); err != nil {
		t.Fatalf("send %s to the desktop: %v", method, err)
	}
	var events []*sidecar.HarnessEvent
	for {
		reply, event, err := self.codec.ReadRecord()
		if err != nil {
			t.Fatalf("read %s from the desktop: %v", method, err)
		}
		if event != nil {
			events = append(events, event)
			continue
		}
		if reply == nil || !reply.Success || reply.Id != id || reply.Command != method {
			t.Fatalf("the desktop did not acknowledge %s: %+v", method, reply)
		}
		if err := json.Unmarshal(reply.Data, result); err != nil {
			t.Fatalf("decode %s acknowledgement: %v", method, err)
		}
		return events
	}
}

// The next native sequence is independent of which approval events the view can carry.
type userBot5CursorReply struct {
	Next uint64 `json:"next"`
	Gap  bool   `json:"gap,omitempty"`
}

// The fixture's persistent view cursor across successive byte streams.
type userBot5Cursor struct {
	after  uint64
	events []*sidecar.HarnessEvent
}

// Reads precisely the events after this view's last native cursor.
func (self *userBot5Cursor) take(t testing.TB, link *userBot5Attach, agent sidecar.HarnessAgent) {
	t.Helper()
	id := agent.Id().String()
	var reply userBot5CursorReply
	events := link.call(t, sidecar.HarnessRpcManageSubscribe, map[string]any{"from": map[string]uint64{id: self.after}}, &reply)
	if reply.Gap || reply.Next < self.after {
		t.Fatalf("the desktop reported a replay gap or rewound the cursor from %d to %d", self.after, reply.Next)
	}
	last := self.after
	for _, event := range events {
		if event.Agent != id || event.Seq <= last || event.Seq > reply.Next || userBot5ApprovalEvent(event) {
			t.Fatalf("the attachment delivered an invalid event or repeated sequence %d after %d", event.Seq, last)
		}
		last = event.Seq
	}
	self.after = reply.Next
	self.events = append(self.events, events...)
}

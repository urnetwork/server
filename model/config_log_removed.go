package model

// The one entry api tells a removed device of (§5.6, §7.10; D-CORE-29). A signed removal ends its subject's clients in
// the effects of the very entry the device would have learned it from, so a device whose follower reads a moment later
// is refused before it reads the entry. The refusal of its read of the log carries that entry alone, which the device
// verifies with the keys it holds: api's word that a device is removed says nothing (I-4).

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// The signed statement's entry by which networkId's log removed sidecarId, as its bytes were sequenced: its own
// SidecarRevoke or MemberRevoke, or the cosign that completed one. Nil for a sidecar the log holds unrevoked or not at
// all, one an ApiTick reaped, which no member signed, and an entry past the log's retention.
func (self *ConfigLogSequencer) SidecarRemovalEntry(ctx context.Context, networkId server.Id, sidecarId server.Id) ([]byte, error) {
	state, err := self.CaughtUpState(ctx, networkId)
	if err != nil || state == nil {
		return nil, err
	}
	revokedAt := state.SidecarRow(sidecar.Id(sidecarId)).GetRevokedAt()
	if revokedAt == 0 {
		return nil, nil
	}
	read, err := self.Read(ctx, networkId, revokedAt-1)
	if err != nil {
		return nil, err
	}
	for _, entryBytes := range read.Entries {
		entry := &bridge.AuthEntry{}
		if err := proto.Unmarshal(entryBytes, entry); err != nil {
			return nil, err
		}
		if entry.GetN() == revokedAt {
			if entry.GetKind() != bridge.AuthEntryKindStatement {
				return nil, nil
			}
			return entryBytes, nil
		}
	}
	return nil, nil
}

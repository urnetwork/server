//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_indexer_test.go -- another person's Team in the server of the journeys, whose Owner sets its mail up on a cloud
// computer (DESIGN-COMPUTE.md §11.10), for what the app of a colleague is told of it. The Owner has one device, of the world's own.
// It does what an Owner's app does: it invites, lets the invited person's device in by the number that they read out, lets the
// computer in, and names it as the one that receives the Team's mail. The app under test is given no other yes than this colleague's.
//
// The computer is indexer_enclave_notice_test.go's room, whose header says what is real of it. Not here: the seller, its price, our
// broker, and a receiver of mail. So nothing here shows that a person's own app gets a computer to run.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

type aloneIndexers struct {
	// the server's life, which a computer runs for
	ctx   context.Context
	world *World

	stateLock sync.Mutex
	// by the network's id
	teams map[string]*aloneIndexerTeam
}

type aloneIndexerTeam struct {
	// held for a whole step: the Owner's device does one after another
	stepLock sync.Mutex
	*WorldTeam
}

func newAloneIndexers(ctx context.Context, world *World) *aloneIndexers {
	return &aloneIndexers{ctx: ctx, world: world, teams: map[string]*aloneIndexerTeam{}}
}

func (self *aloneIndexers) make(ctx context.Context) (*WorldTeam, error) {
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "studio", 1, nil
	// the server has a Team's limits already (alone_world_people_test.go)
	settings.SidecarLimits = nil
	settings.OwnerDeviceSettings = func(_ string, device *sidecar.SidecarSettings) {
		device.Enclave = sidecar.DefaultEnclaveSettings()
		device.Enclave.IndexerMail = true
		// this world serves the policy at the product's own place (aloneCompute), which a test's program has to name
		device.Attest.FetchBaseUrls = []string{sidecar.ComputePolicyServingUrlForTest()}
	}
	team, err := self.world.AddTeamNetwork(ctx, settings)
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.teams[team.NetworkId.String()] = &aloneIndexerTeam{WorldTeam: team}
	return team, nil
}

// The Owner lets the invited person's device in whose number is number. No other device gets in by it.
func (self *aloneIndexers) letIn(ctx context.Context, team *WorldTeam, number string) error {
	device := team.Owner.Devices()[0].Sidecar()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		_, readErr := device.ReadMemberJoins(ctx)
		waiting, err := device.PendingApprovals()
		if err != nil {
			return err
		}
		at := slices.IndexFunc(waiting, func(item *sidecar.SidecarApprovalItem) bool {
			return item.SafetyNumber != "" && strings.ReplaceAll(item.SafetyNumber, " ", "") == number
		})
		if 0 <= at {
			return device.DecideApproval(ctx, waiting[at].ApprovalId, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("no device with the number %s waits for the Owner: %w", number, errors.Join(ctx.Err(), readErr))
		case <-time.After(time.Second):
		}
	}
}

// The Owner's device lets a computer in, and names it as the Team's indexer once it answers.
func (self *aloneIndexers) start(ctx context.Context, team *WorldTeam) (enclaveId sidecar.Id, err error) {
	owner := team.Owner.Devices()[0]
	enclaveId = sidecar.NewEnclaveId()
	room, err := newWorldIndexerRoom(team, enclaveId, owner.Sidecar().Identity().SidecarId)
	if err != nil {
		return enclaveId, err
	}
	if err := room.admitBy(self.world, owner); err != nil {
		return enclaveId, err
	}
	go func() { room.ended <- room.guest.Boot(self.ctx) }()
	select {
	case <-room.ready:
	case err := <-room.ended:
		return enclaveId, fmt.Errorf("the computer's start: %w", err)
	case <-ctx.Done():
		return enclaveId, fmt.Errorf("the computer isn't ready: %w", ctx.Err())
	}
	return enclaveId, owner.Sidecar().DesignateIndexerSidecar(ctx, &sidecar.IndexerDesignation{
		Scope: protocol.IndexerScope_INDEXER_SCOPE_NETWORK, EnclaveId: &enclaveId, ConfigKey: owner.Follower().CurrentConfigKey,
		Services: []protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_MAIL, protocol.IndexerService_INDEXER_SERVICE_SEARCH},
	}, sidecar.SidecarActConfirmed, nil)
}

func (self *aloneIndexers) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	step := func(path string, do func(ctx context.Context, team *WorldTeam, value func(name string) string) (string, error)) {
		of(path, func(ctx context.Context, value func(name string) string) (string, error) {
			self.stateLock.Lock()
			team := self.teams[value("network_id")]
			self.stateLock.Unlock()
			if team == nil {
				return "", fmt.Errorf("no such Team: %q", value("network_id"))
			}
			team.stepLock.Lock()
			defer team.stepLock.Unlock()
			return do(ctx, team.WorldTeam, value)
		})
	}
	of("/colleague/team", func(ctx context.Context, _ func(name string) string) (string, error) {
		team, err := self.make(ctx)
		if err != nil {
			return "", err
		}
		encoded, err := json.Marshal(map[string]string{"network_id": team.NetworkId.String(), "owner": team.Owner.Email})
		return string(encoded), err
	})
	step("/colleague/invite", func(ctx context.Context, team *WorldTeam, value func(name string) string) (string, error) {
		invite, err := team.Invite(ctx, team.Owner, team.Owner.Devices()[0], value("address"), bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			return "", err
		}
		return invite.Link, nil
	})
	step("/colleague/let-in", func(ctx context.Context, team *WorldTeam, value func(name string) string) (string, error) {
		return "", self.letIn(ctx, team, value("number"))
	})
	step("/colleague/start-indexer", func(ctx context.Context, team *WorldTeam, _ func(name string) string) (string, error) {
		enclaveId, err := self.start(ctx, team)
		return enclaveId.String(), err
	})
}

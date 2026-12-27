//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How ENC-6's cases end in the shared close (INTEGRATION.md 10.3). Its schedules run on a Net at api's own sequencer, with
// no World: once the person's last step is done, the test states what is left of Sam's network, his clouds and his app, and
// the close reads the log, the stores and both clouds before they go.

package sidecare2e

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/fault"
)

// Why nothing of ENC-6's networks draws on a balance.
const userEnc6Idle = "the network is a log at api: no file, mail or site of it crosses an edge, and each cloud bills its own account"

// What a schedule's steps left, as its test states it. A machine is named "<stack> 1", or "<stack> 2" for the second one of
// its stack, the stack by the schedule's own name for it.
type userEnc6End struct {
	// the machines Sam's network admitted, one whose device was removed again too
	admitted []string
	// the machines made in his clouds, and those of them that a delete, an update or a refusal took away again
	made    []string
	deleted []string
	// the network's log, as caseNetwork has it: his desktop began it, and his app runs on the laptop
	statements []string
	// what the app must have said, by what it showed
	says map[string][]string
}

// The app of a case that ends in a close: what it shows is noted as it answers, and what the steps left is read by left.
type userEnc6ClosingApp struct {
	*userEnc6App
	left func(ctx context.Context, world *sidecartest.CloudWorld, names map[string]sidecar.Id) error
}

// See fault.Fs145AppReader.
func (self *userEnc6ClosingApp) Left(ctx context.Context, world *sidecartest.CloudWorld, names map[string]sidecar.Id) error {
	return self.left(ctx, world, names)
}

// Holds a close on net to end, once the person of a schedule is done.
func (self *userEnc6End) close(ctx context.Context, t testing.TB, closing *caseClose, notes *userEnc5Notes, world *sidecartest.CloudWorld, names map[string]sidecar.Id) {
	t.Helper()
	capture, admission := closing.currentCapture(), world.Admission()
	for index, secret := range world.CredentialSecrets() {
		capture.Forbid(fmt.Sprintf("cloud credential %d", index), secret)
	}
	for cloud, account := range world.Settings().Accounts {
		if slices.ContainsFunc(world.Cloud(cloud).Stacks(), func(*sidecartest.FakeCloudStack) bool { return true }) {
			closing.Plant(capture, "his account at "+cloud, account)
		}
	}
	expectUserEnc6Invites(t, closing)
	notes.state(closing)
	for what, parts := range self.says {
		closing.Screens().Says("laptop", what, parts...)
	}

	// each cloud's own list of its machines, by the names the case has for them
	for _, machine := range self.made {
		closing.Effects().Did(userEnc5MachineEffect, machine)
	}
	for _, machine := range self.deleted {
		closing.Effects().Undid(userEnc5MachineEffect, machine)
	}
	closing.Effects().Read(userEnc5MachineEffect, func(context.Context) ([]string, error) {
		stackNames, machines := map[sidecar.Id]string{}, []string{}
		for name, stackId := range names {
			stackNames[stackId] = name
		}
		for _, cloud := range world.Clouds() {
			for _, stack := range world.Cloud(cloud).Stacks() {
				if stack.State == sidecartest.FakeCloudGone {
					continue
				}
				for _, vm := range stack.Vms {
					// a stack's later machines carry their number behind its id
					_, number, _ := strings.Cut(vm.Name, stack.Resources.StackId.String())
					machines = append(machines, stackNames[stack.Resources.StackId]+" "+cmp.Or(strings.TrimPrefix(number, "-"), "1"))
				}
			}
		}
		return machines, nil
	})

	deviceNames := map[sidecar.Id]string{admission.Owner().SidecarId: "desktop", world.Host.Device.SidecarId: "laptop"}
	for name, stackId := range names {
		for index, vm := range world.EnclaveVms(stackId) {
			if machine := fmt.Sprintf("%s %d", name, index+1); slices.Contains(self.admitted, machine) {
				deviceNames[vm.SidecarId] = machine
			}
		}
	}
	if len(deviceNames) != 2+len(self.admitted) {
		t.Errorf("of the machines %q, the clouds started %v", self.admitted, slices.Collect(maps.Values(deviceNames)))
	}
	closing.expect(userEnc6Network(admission, deviceNames, self.statements))
	closing.finish(ctx, t)
}

// Sam's network as a log at api alone, on a Net.
func userEnc6Network(admission *sidecartest.AdmissionNet, deviceNames map[sidecar.Id]string, statements []string) *caseNetwork {
	return &caseNetwork{
		network: &sidecart3.T3Network{Name: "sam", NetworkId: server.Id(admission.NetworkId())},
		client:  admission.Follower(), deviceNames: deviceNames, idle: userEnc6Idle, statements: statements,
	}
}

// Hands closing a Net, whose log api serves in the test's own process: no request crosses a wire.
func watchUserEnc6(t testing.TB, closing *caseClose, net *fault.Net) {
	t.Helper()
	closing.watchNet(t, net, nil)
	closing.settings.Privacy.Classes = []sidecartest.PrivacyClass{
		sidecartest.PrivacyClassObject, sidecartest.PrivacyClassRedis, sidecartest.PrivacyClassPostgres,
	}
}

// The checks of a case with no network: two of Sam's adapters, a guest and the clouds' fakes. reads says where the case
// reads what came of each step.
func closeUserEnc6Alone(t *testing.T, reads string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, "ENC-6", nil)
	const none = "the case has no network: nothing of it reaches a server of URnetwork's, a store or a ledger"
	closing.leaveOut(none, sidecartest.CaseCheckSurprises, sidecartest.CaseCheckPrivacy, sidecartest.CaseCheckMetadata, sidecartest.CaseCheckMoney, sidecartest.CaseCheckRecord)
	closing.leaveOut(reads, sidecartest.CaseCheckScreen)
	return closing
}

// What Sam's project holds of machines and disks, by the cloud's own names.
const userEnc6HeldEffect = "machine or disk in his project"

// The last step of a case with no network.
func (self *caseClose) finishAlone(ctx context.Context) {
	self.TurnOn(sidecartest.CaseCheckOnce, sidecartest.CaseCheckLeftovers, sidecartest.CaseCheckBounds, sidecartest.CaseCheckReplay)
	self.CheckWorld(ctx)
}

// Runs a schedule of enclaves in the person's own cloud, which holds each step's screen, machine and statement itself, and
// ends it in closing: once the schedule's world has closed, the close reads the Net's stores, its captures and what is
// left. restarts is how many of the schedule's steps can be the one a chaos run restarts the device at.
func runUserOwnCloudSchedule(t *testing.T, caseId string, restarts uint64, schedule func(net *fault.Net, restartAt int) *fault.Schedule) {
	t.Helper()
	qualification := readUserTeeQualification(t, caseId)
	restartAt := -1
	if qualification != nil {
		if qualification.chaos {
			seed, err := strconv.ParseUint(qualification.seed, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			restartAt = int(seed % restarts)
			qualification.faults = 1
		}
		qualification.completed = true
	}
	// last of the cleanups, so that what the shared close finds withholds it
	t.Cleanup(func() { qualification.report(t) })
	closing := newCaseClose(t, caseId, nil)
	closing.leaveOut("each step of the schedule reads its own sheet, refusal, card or list (sidecartest/fault)", sidecartest.CaseCheckScreen)
	closing.leaveOut("the schedule holds the cloud to delete only what the person asked for or the device refused (FI-2/cloud-enclave-unknown)", sidecartest.CaseCheckOnce)
	closing.leaveOut("no step makes a paid call: a cloud bills its own account", sidecartest.CaseCheckMoney)
	closing.leaveOut("each step reads in the log whether its machine was admitted, and no step writes a record", sidecartest.CaseCheckRecord)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything of their own: the schedule makes machines and reads their evidence"
	e2eTestEnv().Run(t, func(t testing.TB) {
		sidecart3.Run(t, func(net *fault.Net) *fault.Schedule {
			watchUserEnc6(t, closing, net)
			steps := schedule(net, restartAt)
			steps.Steps = append(steps.Steps, &fault.Step{Actor: "setup", Action: func(ctx context.Context, _ *fault.Net) error {
				expectUserEnc6Invites(t, closing)
				closing.finish(ctx, t)
				closing.readClosed()
				return nil
			}})
			return steps
		}, nil)
	})
}

// Lets the scan pass the key of an invite where api keeps the answer of an admin command, for a retry of the same command
// (DESIGN.md 7.8).
func expectUserEnc6Invites(t testing.TB, closing *caseClose) {
	t.Helper()
	if err := closing.currentCapture().ExpectCredential("cloud_invite", sidecartest.PrivacyClassPostgres, "postgres admin_token_use"); err != nil {
		t.Fatal(err)
	}
}

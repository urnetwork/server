//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How ENC-5's cases end in the shared close (INTEGRATION.md 10.3). Each step of Sam's notes, as he makes it, what it
// signs into his network's log, which machine it makes or deletes and what his device shows, so that the close holds the
// log, both clouds and every screen to what he did and to nothing else.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The effect the close counts: a machine in one of Sam's clouds, by its cloud and its stack.
const userEnc5MachineEffect = "machine in a cloud"

// What one case's steps did, in their order.
type userEnc5Notes struct {
	stateLock sync.Mutex
	// every device the network admitted, by what the case calls it
	deviceNames map[sidecar.Id]string
	// every statement signed into the network's log, as caseNetwork has them
	statements []string
	// the machines made, and which of them were deleted again
	machines []string
	deleted  map[string]bool
	// those a cloud or Sam refused
	refused []string
	// what each device showed, and what it must have said among it
	shown []*userEnc5Shown
	says  []*userEnc5Shown
}

// What one device showed as one thing.
type userEnc5Shown struct {
	device string
	what   string
	texts  []string
}

func newUserEnc5Notes() *userEnc5Notes {
	return &userEnc5Notes{deviceNames: map[sidecar.Id]string{}, deleted: map[string]bool{}}
}

// device signs a statement of kind into the network's log.
func (self *userEnc5Notes) sign(kind string, device string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.statements = append(self.statements, kind+" by "+device)
}

// Names a device, for the close to read the log by.
func (self *userEnc5Notes) admit(id sidecar.Id, name string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.deviceNames[id] = name
}

// How the close names a stack's machine.
func userEnc5MachineKey(cloud string, stackId sidecar.Id) string {
	return cloud + " " + stackId.String()
}

// Notes a machine that a cloud made.
func (self *userEnc5Notes) make(cloud string, stackId sidecar.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.machines = append(self.machines, userEnc5MachineKey(cloud, stackId))
}

// Notes that a machine was deleted again.
func (self *userEnc5Notes) delete(cloud string, stackId sidecar.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.deleted[userEnc5MachineKey(cloud, stackId)] = true
}

// Notes a machine that a cloud or Sam refused.
func (self *userEnc5Notes) refuse(cloud string, stackId sidecar.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refused = append(self.refused, userEnc5MachineKey(cloud, stackId))
}

// device showed text as what.
func (self *userEnc5Notes) show(device string, what string, text string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.shown = append(self.shown, &userEnc5Shown{device: device, what: what, texts: []string{text}})
}

// device must have said every part of parts as what.
func (self *userEnc5Notes) say(device string, what string, parts ...string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.says = append(self.says, &userEnc5Shown{device: device, what: what, texts: parts})
}

// What an app or a control session answered, as text: a refusal in its own words, bytes as they are, all else as JSON.
func userEnc5Text(value any, err error) string {
	if err != nil {
		return err.Error()
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("%+v", value)
	}
	return string(encoded)
}

// Hands a close what the case did in both clouds and what each device showed.
func (self *userEnc5Notes) state(closing *caseClose) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, machine := range self.machines {
		closing.Effects().Did(userEnc5MachineEffect, machine)
		if self.deleted[machine] {
			closing.Effects().Undid(userEnc5MachineEffect, machine)
		}
	}
	for _, machine := range self.refused {
		closing.Effects().Refused(userEnc5MachineEffect, machine)
	}
	for _, shown := range self.shown {
		closing.Screens().Showed(shown.device, shown.what, shown.texts[0])
	}
	for _, said := range self.says {
		closing.Screens().Says(said.device, said.what, said.texts...)
	}
}

// The machines that stand in both clouds, as the close names them.
func (self *userEnc5Sam) machinesStanding() ([]string, error) {
	machines := []string{}
	for _, resource := range self.gcp.Resources() {
		instance, ok := strings.CutPrefix(resource, "instance:")
		if !ok {
			continue
		}
		stackId, err := sidecar.ParseId(strings.TrimPrefix(instance, "ur-"))
		if err != nil {
			return nil, fmt.Errorf("Google Cloud holds the machine %s: %w", instance, err)
		}
		machines = append(machines, userEnc5MachineKey(sidecar.CloudGcp, stackId))
	}
	for _, stackId := range self.aws.VmStacks() {
		machines = append(machines, userEnc5MachineKey(sidecar.CloudAws, stackId))
	}
	return machines, nil
}

// Sam's network as his steps left it, read by one of his devices that is still admitted.
func (self *userEnc5Sam) caseNetwork(reader *userEnc5Device) *caseNetwork {
	notes := self.notes
	notes.stateLock.Lock()
	defer notes.stateLock.Unlock()
	return &caseNetwork{
		network: self.network.T3Network, client: reader.core.ConfigFollower().Client(), deviceNames: maps.Clone(notes.deviceNames),
		// the machines' records in his vault
		draws: map[string]int64{sidecar.QuotaMeterEvs: 1}, statements: slices.Clone(notes.statements),
	}
}

// What the close looks for beside each secret a cloud gave (requirePrivate): the project and the account Sam's clouds know
// him by, which his devices show and no server of URnetwork's learns. The invites the machines enroll with are api's own to
// mint and take.
func (self *userEnc5Sam) plant(t testing.TB, closing *caseClose) {
	t.Helper()
	for _, body := range []string{"api response body", "api request body"} {
		if err := closing.currentCapture().ExpectCredential("cloud_invite", sidecartest.PrivacyClassHandler, body); err != nil {
			t.Fatal(err)
		}
	}
	used := func(cloud string) bool {
		self.notes.stateLock.Lock()
		defer self.notes.stateLock.Unlock()
		return slices.ContainsFunc(self.notes.machines, func(machine string) bool { return strings.HasPrefix(machine, cloud+" ") })
	}
	google, aws := used(sidecar.CloudGcp), used(sidecar.CloudAws)
	if google {
		closing.Plant(closing.currentCapture(), "his project at Google Cloud", userEnc5Project)
	}
	if aws {
		closing.Plant(closing.currentCapture(), "his account at AWS", self.aws.Account())
	}
	if !google && !aws {
		closing.settings.Privacy.NoCanaryReason = "nobody writes anything: the case asks for invites, which the scan knows as keys"
	}
}

// The last step of a case on Sam's network, after requirePrivate. others are networks the case has beside his.
func (self *userEnc5Sam) endCase(ctx context.Context, t testing.TB, closing *caseClose, reader *userEnc5Device, others ...*caseNetwork) {
	t.Helper()
	self.plant(t, closing)
	self.notes.state(closing)
	closing.Effects().Read(userEnc5MachineEffect, func(context.Context) ([]string, error) { return self.machinesStanding() })
	closing.expect(append([]*caseNetwork{self.caseNetwork(reader)}, others...)...)
	closing.finish(ctx, t)
}

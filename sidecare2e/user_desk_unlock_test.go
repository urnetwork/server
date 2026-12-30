//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/urnetwork/sidecar"
)

// How much of a device's id a prompt shows for one that has no name.
const userDeskShortIdLength = 8

// A computer's own unlock with its person at it. They unlock it for a link to a device that they have just asked for in
// the app, and for a login as root to their cloud computer that they have just typed, each as the prompt names it, and
// turn every other prompt down: no program unlocks it in their place.
type userDeskUnlock struct {
	stateLock sync.Mutex
	opening   []string
	links     []string
	logins    []sidecar.PersonUnlockPrompt
	refused   []string
}

// The person logs in as root to their cloud computer name for command, so one prompt that says both is theirs until done.
func (self *userDeskUnlock) logsIn(name string, command string) (done func()) {
	login := sidecar.PersonUnlockPrompt{Purpose: sidecar.PersonUnlockEnclaveRoot, Device: name, Command: command}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.logins = append(self.logins, login)
	return func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if index := slices.Index(self.logins, login); 0 <= index {
			self.logins = slices.Delete(self.logins, index, index+1)
		}
	}
}

// The person opens deviceId from the app, so one prompt that names it is theirs until done, which they call once it is
// open or was refused.
func (self *userDeskUnlock) opens(deviceId sidecar.Id) (done func()) {
	shown := deviceId.String()[:userDeskShortIdLength]
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.opening = append(self.opening, shown)
	return func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if index := slices.Index(self.opening, shown); 0 <= index {
			self.opening = slices.Delete(self.opening, index, index+1)
		}
	}
}

// See sidecar.PersonUnlock.
func (self *userDeskUnlock) Unlock(ctx context.Context, prompt *sidecar.PersonUnlockPrompt) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if index := slices.Index(self.opening, prompt.Device); prompt.Purpose == sidecar.PersonUnlockDeviceLink && 0 <= index {
		self.opening = slices.Delete(self.opening, index, index+1)
		self.links = append(self.links, prompt.Device)
		return nil
	}
	login := sidecar.PersonUnlockPrompt{Purpose: prompt.Purpose, Device: prompt.Device, Command: prompt.Command}
	if index := slices.Index(self.logins, login); 0 <= index && prompt.Network != "" {
		self.logins = slices.Delete(self.logins, index, index+1)
		return nil
	}
	self.refused = append(self.refused, fmt.Sprintf("%s of %q: %s", prompt.Purpose, prompt.Device, prompt.Words()))
	return &sidecar.PersonUnlockRefusal{Reason: sidecar.PersonUnlockDeclined}
}

// The devices that the person unlocked the computer for a link to, each as its prompt named it, in order.
func (self *userDeskUnlock) linked() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.links)
}

// The prompts that the person had no reason to answer.
func (self *userDeskUnlock) unasked() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.refused)
}

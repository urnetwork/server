//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The real one-use network invite and the anchor carried in the fixture's
// startup data. Cloud credentials travel through a separate TLS connection.
type cloudIndexerFixtureInvite struct {
	AuthKey string                       `json:"invite"`
	Anchor  *sidecar.SidecarEnrollAnchor `json:"anchor"`
}

// A small fixture protocol for the two cloud accounts. The setup credential
// can create resources, and each device's kept credential is scoped to its
// assigned stack. A separate guest interface represents startup metadata and
// the serial console. The protocol is private to this test.
type cloudIndexerFixture struct {
	server           *httptest.Server
	clock            *sidecartest.FakeClock
	cloud            string
	setupToken       string
	phoneToken       string
	laptopToken      string
	monthlyNanoUsd   int64
	stateLock        sync.Mutex
	stackId          string
	resource         *cloudIndexerFixtureResource
	startup          []byte
	serial           cloudIndexerFixtureSerial
	runningSince     time.Time
	phoneAuthorized  bool
	laptopAuthorized bool
	createCount      int
	calls            []cloudIndexerFixtureCall
}

// A recorded provider operation, with credentials and startup bytes omitted.
type cloudIndexerFixtureCall struct {
	action  string
	stackId string
	status  int
}

// A fixture account command and its optional provisioning input.
type cloudIndexerFixtureRequest struct {
	Action  string `json:"action"`
	StackId string `json:"stack_id,omitempty"`
	Size    string `json:"size,omitempty"`
	Startup []byte `json:"startup,omitempty"`
}

// The three resources in the account's stack and what it bills for the VM.
type cloudIndexerFixtureResource struct {
	VmId          string `json:"vm_id"`
	DiskId        string `json:"disk_id"`
	NetworkId     string `json:"network_id"`
	Size          string `json:"size"`
	InboundRules  int    `json:"inbound_rules"`
	State         string `json:"state"`
	StopReason    string `json:"stop_reason,omitempty"`
	BilledSeconds int64  `json:"billed_seconds"`
}

// The serial console's public identity fields.
type cloudIndexerFixtureSerial struct {
	SidecarId    sidecar.Id `json:"sidecar_id"`
	SafetyNumber string     `json:"safety_number"`
}

// Read-only plan or account state returned to the device.
type cloudIndexerFixtureReply struct {
	Cloud          string                       `json:"cloud"`
	MonthlyNanoUsd int64                        `json:"monthly_nano_usd"`
	Resource       *cloudIndexerFixtureResource `json:"resource,omitempty"`
	Serial         *cloudIndexerFixtureSerial   `json:"serial,omitempty"`
}

// Starts a loopback provider with its own synthetic credential set and clock.
func newCloudIndexerFixture(t testing.TB, cloud string, monthlyNanoUsd int64, capture *sidecartest.PrivacyCapture) *cloudIndexerFixture {
	t.Helper()
	self := &cloudIndexerFixture{
		clock: sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), cloud: cloud, monthlyNanoUsd: monthlyNanoUsd,
		setupToken:  capture.CanaryText("cloud credential " + cloud + " setup"),
		phoneToken:  capture.CanaryText("cloud credential " + cloud + " phone"),
		laptopToken: capture.CanaryText("cloud credential " + cloud + " laptop"),
	}
	self.server = httptest.NewTLSServer(http.HandlerFunc(self.serve))
	t.Cleanup(self.server.Close)
	return self
}

// Sends a provider operation over the fixture's private TLS transport.
func (self *cloudIndexerFixture) request(ctx context.Context, t testing.TB, bearer string, command cloudIndexerFixtureRequest, want int) cloudIndexerFixtureReply {
	t.Helper()
	data, err := json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.server.URL+"/fixture/cloud", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+bearer)
	response, err := self.server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != want {
		t.Fatalf("%s %s returned HTTP %d, want %d", self.cloud, command.Action, response.StatusCode, want)
	}
	var reply cloudIndexerFixtureReply
	if want == http.StatusOK {
		if err := json.NewDecoder(response.Body).Decode(&reply); err != nil {
			t.Fatal(err)
		}
	}
	return reply
}

// Serves one cloud-side command and returns only public resource information.
func (self *cloudIndexerFixture) serve(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost || request.URL.Path != "/fixture/cloud" {
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	command := cloudIndexerFixtureRequest{}
	decoder := json.NewDecoder(io.LimitReader(request.Body, 16*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&command); err != nil {
		writer.WriteHeader(http.StatusBadRequest)
		return
	}
	bearer, _ := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	now := self.clock.Now()
	status, reply := self.apply(bearer, command, now)
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	if status == http.StatusOK {
		json.NewEncoder(writer).Encode(reply)
	}
}

// Applies the provider's own grant, quota and resource transitions. The first
// create's response is deliberately unavailable after the resources exist.
func (self *cloudIndexerFixture) apply(bearer string, command cloudIndexerFixtureRequest, now time.Time) (status int, reply cloudIndexerFixtureReply) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	defer func() {
		self.calls = append(self.calls, cloudIndexerFixtureCall{action: command.Action, stackId: command.StackId, status: status})
	}()
	reply = cloudIndexerFixtureReply{Cloud: self.cloud, MonthlyNanoUsd: self.monthlyNanoUsd}
	if command.Action == "plan" || command.Action == "create" {
		if bearer != self.setupToken {
			return http.StatusForbidden, reply
		}
		if command.Action == "plan" {
			return http.StatusOK, reply
		}
		if command.StackId == "" || command.Size == "" || len(command.Startup) == 0 {
			return http.StatusBadRequest, reply
		}
		if self.resource != nil && self.stackId != command.StackId {
			return http.StatusTooManyRequests, reply
		}
		if self.resource == nil {
			self.stackId = command.StackId
			self.resource = &cloudIndexerFixtureResource{
				VmId: command.StackId + "-vm", DiskId: command.StackId + "-disk", NetworkId: command.StackId + "-network",
				Size: command.Size, State: "running",
			}
			self.startup = bytes.Clone(command.Startup)
			self.phoneAuthorized = true
			self.runningSince = now
			self.createCount++
			return http.StatusServiceUnavailable, reply
		}
		resource := *self.resource
		reply.Resource = &resource
		return http.StatusOK, reply
	}
	if self.resource == nil {
		return http.StatusNotFound, reply
	}
	phone := bearer == self.phoneToken && self.phoneAuthorized
	laptop := bearer == self.laptopToken && self.laptopAuthorized
	authorized := phone || laptop
	if command.Action == "replace-startup" {
		// The kept lifecycle credentials cannot rewrite startup input.
		authorized = bearer == self.setupToken
	}
	if command.StackId != self.stackId || !authorized {
		return http.StatusForbidden, reply
	}
	switch command.Action {
	case "status":
	case "serial":
		serial := self.serial
		reply.Serial = &serial
	case "share-with-laptop":
		if !phone {
			return http.StatusForbidden, reply
		}
		self.laptopAuthorized = true
	case "revoke-phone":
		if !laptop {
			return http.StatusForbidden, reply
		}
		self.phoneAuthorized = false
	case "stop":
		self.stopWithLock(now, "requested")
	case "start":
		if self.resource.State == "stopped" {
			self.resource.State = "running"
			self.resource.StopReason = ""
			self.runningSince = now
		}
	case "resize":
		if self.resource.State != "stopped" || command.Size == "" {
			return http.StatusConflict, reply
		}
		self.resource.Size = command.Size
	case "replace-startup":
		// This test-only operation updates the original VM's input before it
		// has enrolled. As with EC2 user data, the VM must be stopped.
		if self.resource.State != "stopped" || self.serial.SidecarId != (sidecar.Id{}) {
			return http.StatusConflict, reply
		}
		if command.Size != "" || len(command.Startup) == 0 {
			return http.StatusBadRequest, reply
		}
		clear(self.startup)
		self.startup = bytes.Clone(command.Startup)
	case "delete":
		self.resource = nil
		clear(self.startup)
		self.startup = nil
		self.serial = cloudIndexerFixtureSerial{}
		self.phoneAuthorized, self.laptopAuthorized = false, false
		return http.StatusOK, reply
	default:
		return http.StatusNotFound, reply
	}
	resource := *self.resource
	if resource.State == "running" {
		resource.BilledSeconds += int64(now.Sub(self.runningSince) / time.Second)
	}
	reply.Resource = &resource
	return http.StatusOK, reply
}

// Counts committed creates separately from request attempts.
func (self *cloudIndexerFixture) resources() (createCount int, present bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.createCount, self.resource != nil
}

// The provider's independent operation trace.
func (self *cloudIndexerFixture) history() []cloudIndexerFixtureCall {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.calls)
}

// Reads the provider-supplied startup bytes available inside its guest.
func (self *cloudIndexerFixture) guestStartup() ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.resource == nil || self.resource.State != "running" {
		return nil, fmt.Errorf("the %s fixture guest is not running", self.cloud)
	}
	return bytes.Clone(self.startup), nil
}

// Copies the guest's public identity onto its serial console.
func (self *cloudIndexerFixture) guestSerial(serial cloudIndexerFixtureSerial) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.serial = serial
}

// Stops the running guest at the fake cloud's billing boundary.
func (self *cloudIndexerFixture) stopForBilling() {
	now := self.clock.Now()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.stopWithLock(now, "billing")
}

// Closes the account's billed interval when it changes the VM's state.
func (self *cloudIndexerFixture) stopWithLock(now time.Time, reason string) {
	if self.resource.State == "running" {
		self.resource.BilledSeconds += int64(now.Sub(self.runningSince) / time.Second)
	}
	self.resource.State = "stopped"
	self.resource.StopReason = reason
}

// Revokes the device through a confirmed act on the surviving member device.
func revokeCloudIndexerFixtureDevice(ctx context.Context, t testing.TB, laptop *sidecar.Sidecar, config *sidecar.ConfigClient, deviceId sidecar.Id) {
	t.Helper()
	plan, err := laptop.PreviewDeviceRevoke(ctx, deviceId, "lost", time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	result, err := laptop.RevokeDevicePlan(ctx, plan.PlanId, nil, sidecar.SidecarActConfirmed, nil)
	if err != nil || result == nil || result.Entry == nil {
		t.Fatalf("revoke %s: %+v, %v", deviceId, result, err)
	}
	state, err := config.WaitFor(ctx, result.Entry.GetVersion())
	if err != nil || state == nil || state.Sidecar(deviceId) == nil || state.Sidecar(deviceId).Row.GetRevokedAt() == 0 {
		t.Fatalf("the verified config did not revoke %s: %v", deviceId, err)
	}
}

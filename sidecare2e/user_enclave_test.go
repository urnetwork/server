//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-5, an indexer in my own cloud: Sam's phone and his laptop's daemon each run the real wizard over the real Google
// Cloud and AWS adapters against the fake clouds (user_enclave_cloud_world_test.go). The live legs need test accounts of
// both clouds and are not run here.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// How long one step of the journey may take: a create polls every five seconds while it waits for Sam.
const userEnc5StepTimeout = 90 * time.Second

// Sam builds, runs and deletes an indexer in each of his clouds from each of his devices.
func TestE2eUserEnc5(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readUserParStockOn(t, "ENC-5", "fake-clouds")
	// last of the cleanups, so that what the shared close finds withholds it
	t.Cleanup(func() { stock.report(t) })
	closing := newCaseClose(t, "ENC-5", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		sam := newUserEnc5Sam(ctx, t, world, space, "sam", false, nil)
		sam.stock = stock
		laptop := sam.openLaptop(ctx, t)
		phone := sam.openPhone(ctx, t, nil)
		defer func() { phone.phone.close(t) }()

		sam.requireNothingBeforeCreate(ctx, t, phone, laptop)

		// one stack on each cloud from each device
		phoneGoogle, laptopAws := sam.buildPair(ctx, t, phone, sidecar.CloudGcp, laptop, sidecar.CloudAws)
		phoneAws, laptopGoogle := sam.buildPair(ctx, t, phone, sidecar.CloudAws, laptop, sidecar.CloudGcp)
		all := []*userEnc5Machine{phoneGoogle, laptopAws, phoneAws, laptopGoogle}
		sam.requireClosedMachines(t, all)
		sam.requireNoAgentTool(ctx, t)
		sam.outage(ctx, t, phone, laptop)

		for _, machine := range []*userEnc5Machine{phoneGoogle, laptopAws} {
			machine.stopResizeStart(ctx, t)
		}
		phoneGoogle.requireKeyKeepsTo(ctx, t, laptopGoogle)
		laptopAws.requireKeyKeepsTo(ctx, t, phoneAws)

		// the phone lets go of its own AWS machine; TestE2eUserEnc5SignInHereAws signs a computer in to one
		phoneAws.delete(ctx, t, phone)

		sam.requireSignInHere(ctx, t, laptop, phoneGoogle, phone, laptopGoogle)
		// the laptop deletes the one it made, which the phone had signed in to
		laptopGoogle.delete(ctx, t, laptop)
		sam.requireDeletedListed(ctx, t, phone, laptopGoogle, phoneGoogle)
		laptop.revoke(ctx, t, phone.core.Identity().SidecarId)
		sam.awaitProviders(ctx, t, phoneGoogle, 1)
		if resource := laptop.requireState(ctx, t, phoneGoogle.stack, "running"); resource.SidecarId.String() != phoneGoogle.vm.id.String() {
			t.Fatalf("the laptop lost the machine as the phone was removed: %+v", resource)
		}

		sam.requireOthersListed(ctx, t, laptop, phoneGoogle, laptopAws)
		sam.requireCloudStops(ctx, t, laptop, phoneGoogle, laptopAws)
		sam.requireQuotaRefusesSecond(ctx, t, laptop, phoneGoogle)

		for _, machine := range []*userEnc5Machine{phoneGoogle, laptopAws} {
			machine.delete(ctx, t, laptop)
		}
		if left := sam.gcp.Resources(); len(left) != 0 {
			t.Errorf("Google Cloud still holds %v after Sam deleted every machine", left)
		}
		// a stack whose record is gone is refused before any page opens
		opened := laptop.browser.count()
		laptop.refused(ctx, t, "sign in to a deleted machine", sidecar.CloudCodeUnknownStack, func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
			setup.SignInTo(phoneGoogle.stack, callback)
		})
		if laptop.browser.count() != opened {
			t.Error("a deleted machine's sign-in opened the browser")
		}
		sam.requirePrivate(t, phone, laptop)
		sam.endCase(ctx, t, closing, laptop)
		stock.completed = true
	})
}

// A machine Sam made, and the device he made it from.
type userEnc5Machine struct {
	sam    *userEnc5Sam
	cloud  string
	maker  *userEnc5Device
	stack  *sdk.Id
	id     sidecar.Id
	planId *sdk.Id
	create *userEnc5Create
	vm     *userEnc5Vm
	// what its record names in the cloud, read once it runs
	resources *sidecar.CloudStackResources
	// the devices that can read its VM
	readers []*userEnc5Device
}

// Clouds, the sign-in and the plan make and bill nothing, a project outside the sign-in and a selection after its lapse
// are refused, and neither leaves a credential.
func (self *userEnc5Sam) requireNothingBeforeCreate(ctx context.Context, t testing.TB, devices ...*userEnc5Device) {
	t.Helper()
	pickers := map[*userEnc5Device]*userEnc5Picker{}
	for _, device := range devices {
		google, aws, opened := len(self.gcp.Calls()), len(self.aws.Calls()), device.browser.count()
		answer, err := userEnc5Answer(ctx, t, device, "list the clouds", func(callback connect.ApiCallback[*sdk.SidecarBytes]) {
			device.app.CloudSetup().Clouds(callback)
		})
		offers := []*sidecar.CloudOffer{}
		if err != nil || answer == nil || !answer.Ok || json.Unmarshal(answer.Data, &offers) != nil || len(offers) != 2 ||
			offers[0].Cloud != sidecar.CloudAws || offers[1].Cloud != sidecar.CloudGcp {
			t.Fatalf("Sam's %s offers other clouds: %+v, %v", device.name, answer, err)
		}
		if len(self.gcp.Calls()) != google || len(self.aws.Calls()) != aws || device.browser.count() != opened {
			t.Errorf("listing the clouds on Sam's %s reached one, or opened the browser", device.name)
		}
		picker := device.projects(ctx, t)
		if !*picker.Projects[0].BillingEnabled {
			t.Error("the project's billing shows as off")
		}
		device.refused(ctx, t, "pick a project outside the sign-in", sidecar.CloudCodeInvalid, func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
			setup.SignInProject(picker.SignInId, "another-home-project", callback)
		})
		pickers[device] = picker

		plan := device.plan(ctx, t, userEnc5Spec(sidecar.CloudAws))
		monthlyVm := int64(userEnc5AwsSmallNanoUsd) * 730 / 1000
		monthlyDisk := int64(userEnc5AwsDiskNanoUsd) * (plan.Spec.DiskByteCount >> 30) * 730 / 1000
		// the machine's own small disk and its public address cost by the hour too
		monthlyBoot, monthlyAddress := int64(userEnc5AwsDiskNanoUsd)*sidecar.CloudAwsBootDiskGiB*730/1000, int64(userEnc5AwsAddressNanoUsd)*730/1000
		if plan.MachineType != "m6a.large" || plan.Currency != "USD" || plan.ShapeMicros != monthlyVm || plan.DiskMicros != monthlyDisk ||
			plan.BootDiskMicros != monthlyBoot || plan.AddressMicros != monthlyAddress ||
			plan.MonthlyMicros != monthlyVm+monthlyDisk+monthlyBoot+monthlyAddress || monthlyDisk == 0 {
			t.Errorf("AWS's price on Sam's %s: %+v, want %d, %d, %d and %d micro-USD a month", device.name, plan, monthlyVm, monthlyDisk, monthlyBoot, monthlyAddress)
		}
	}
	// a sign-in's ten minutes pass before he picks
	self.clock.Skip(11 * time.Minute)
	for _, device := range devices {
		device.refused(ctx, t, "pick the project after the sign-in lapsed", sidecar.CloudCodeSignIn, func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
			setup.SignInProject(pickers[device].SignInId, userEnc5Project, callback)
		})
		if kept := device.inventory(ctx, t); len(kept) != 0 {
			t.Errorf("a refused sign-in left %d credentials on Sam's %s", len(kept), device.name)
		}
	}
	if made := self.gcp.Resources(); len(made) != 0 || self.pagesApproved(t, devices) != 0 {
		t.Fatalf("something was made before Create: %v", made)
	}
}

// How many quick-create pages the devices opened.
func (self *userEnc5Sam) pagesApproved(t testing.TB, devices []*userEnc5Device) int {
	t.Helper()
	pages := 0
	for _, device := range devices {
		func() {
			device.browser.stateLock.Lock()
			defer device.browser.stateLock.Unlock()
			pages += len(device.browser.returns)
		}()
	}
	return pages
}

// Two machines made at once, one from each device, so their waits overlap.
func (self *userEnc5Sam) buildPair(ctx context.Context, t testing.TB, first *userEnc5Device, firstCloud string, second *userEnc5Device, secondCloud string) (*userEnc5Machine, *userEnc5Machine) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*userEnc5StepTimeout)
	defer cancel()
	one, two := self.begin(ctx, t, first, firstCloud), self.begin(ctx, t, second, secondCloud)
	for _, machine := range []*userEnc5Machine{one, two} {
		machine.vm = self.boot(ctx, t, machine.cloud, machine.stack, "")
	}
	for _, machine := range []*userEnc5Machine{one, two} {
		machine.maker.approve(ctx, t, machine.vm)
		machine.finish(ctx, t)
	}
	return one, two
}

// Sam signs in, sees the plan and creates. The plan is spent by that one act.
func (self *userEnc5Sam) begin(ctx context.Context, t testing.TB, device *userEnc5Device, cloud string) *userEnc5Machine {
	t.Helper()
	if cloud == sidecar.CloudGcp {
		device.signInGoogle(ctx, t)
	}
	plan := device.plan(ctx, t, userEnc5Spec(cloud))
	machine := &userEnc5Machine{sam: self, cloud: cloud, maker: device, planId: plan.PlanId, readers: []*userEnc5Device{device}}
	machine.create = device.create(ctx, t, plan.PlanId)
	machine.stack = machine.create.stack
	machine.id = userEnc5Id(t, machine.stack)
	device.refuseCreate(ctx, t, plan.PlanId, sidecar.CloudCodeInvalid)
	return machine
}

// A create refused before it names a stack.
func (self *userEnc5Device) refuseCreate(ctx context.Context, t testing.TB, planId *sdk.Id, code string) {
	t.Helper()
	create := newUserEnc5Create(self, nil)
	self.app.CloudSetup().Create(planId, create)
	if resource := create.failed(ctx, t, code); resource.ResourceId != nil {
		t.Fatalf("a refused plan named a machine: %+v", resource)
	}
}

// The create ends with the machine Sam approved running, its record naming the VM's own device.
func (self *userEnc5Machine) finish(ctx context.Context, t testing.TB) {
	t.Helper()
	resource := self.create.running(ctx, t)
	if resource.SidecarId.String() != self.vm.id.String() || resource.Cloud != self.cloud || resource.Kind != sidecar.CloudKindIndexer ||
		resource.HoldsStore || resource.EnclaveId != nil {
		t.Fatalf("Sam's %s runs another machine than the one that booted: %+v", self.maker.name, resource)
	}
	userEnc5Await(ctx, t, "the VM sees that Sam admitted it", func() bool { return self.vm.device.Sidecar().Admitted() })
	wizard, err := userEnc5Wizard(self.maker.core)
	if err != nil {
		t.Fatal(err)
	}
	status, err := wizard.Status(ctx, self.id)
	if err != nil || status.Record == nil || status.Record.Resources == nil {
		t.Fatalf("read the machine's record: %+v, %v", status, err)
	}
	self.resources = status.Record.Resources
	userEnc5Await(ctx, t, "the network lists the machine as its indexer", func() bool {
		if err := self.maker.core.ConfigFollower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		indexers, err := self.maker.core.Indexers()
		if err != nil {
			t.Fatalf("read the network's indexers: %v", err)
		}
		return slices.ContainsFunc(indexers, func(indexer sidecar.ConfigIndexer) bool { return indexer.SidecarId == self.vm.id })
	})
	if shown := self.maker.inventory(ctx, t)[self.stack.String()]; shown == nil || shown.State != "running" {
		t.Fatalf("Sam's %s does not list the machine it made as running: %+v", self.maker.name, shown)
	}
}

// Every machine starts with its invite and nothing of Sam's sign-in, and no rule lets anything in.
func (self *userEnc5Sam) requireClosedMachines(t testing.TB, machines []*userEnc5Machine) {
	t.Helper()
	secrets := self.cloudSecrets()
	for _, machine := range machines {
		text := ""
		if machine.cloud == sidecar.CloudGcp {
			data, err := json.Marshal(self.gcp.InstanceMetadata(userEnc5Instance(machine.id)))
			if err != nil {
				t.Fatal(err)
			}
			text = string(data)
		} else if data, ok := self.aws.UserData(machine.id); ok {
			text = data
		}
		if text == "" {
			t.Errorf("the machine on %s has no startup data to check", machine.cloud)
		}
		for name, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Errorf("the startup data on %s holds %s", machine.cloud, name)
			}
		}
	}
	for _, resource := range self.gcp.Resources() {
		if strings.HasPrefix(resource, "firewall:") {
			t.Errorf("the wizard opened a port: %s", resource)
		}
	}
}

// The tools an agent on Sam's laptop has, none of which reaches the wizard or a stack's key.
func (self *userEnc5Sam) requireNoAgentTool(ctx context.Context, t testing.TB) {
	t.Helper()
	session, closeSession, err := openAgentsMcp(ctx, self.network.Owner(), "sam-agent")
	if err != nil {
		t.Fatal(err)
	}
	defer closeSession()
	tools, err := session.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) == 0 {
		t.Fatalf("list the agent's tools: %v", err)
	}
	for _, tool := range tools.Tools {
		if strings.HasPrefix(tool.Name, "cloud") || strings.Contains(tool.Name, "stack") {
			t.Errorf("an agent is given the tool %s", tool.Name)
		}
	}
}

// Sam stops the machine, moves it to a larger size and starts it.
func (self *userEnc5Machine) stopResizeStart(ctx context.Context, t testing.TB) {
	t.Helper()
	device := self.maker
	device.do(ctx, t, "stop the machine", func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
		setup.Stop(self.stack, callback)
	})
	stopped := self.awaitState(ctx, t, device, "stopped")
	if stopped.Reason != "" {
		t.Errorf("Sam's own stop on %s shows a reason of the cloud's: %q", self.cloud, stopped.Reason)
	}
	const grownByteCount = 64 * 1024 * 1024 * 1024
	device.do(ctx, t, "resize the machine", func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
		setup.Resize(self.stack, "cpu-4", grownByteCount, callback)
	})
	device.do(ctx, t, "start the machine", func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
		setup.Start(self.stack, callback)
	})
	if resource := self.awaitState(ctx, t, device, "running"); resource.Size != "cpu-4" || resource.DiskByteCount != grownByteCount {
		t.Errorf("the resized machine on %s: %+v", self.cloud, resource)
	}
	if self.cloud == sidecar.CloudAws {
		if _, machineType, diskGiB, ok := self.sam.aws.Vm(self.id); !ok || machineType != "m6a.xlarge" || diskGiB != 64 {
			t.Errorf("AWS runs %s with %d GiB after the resize", machineType, diskGiB)
		}
	} else if instance, _ := self.sam.gcp.Instance(userEnc5Instance(self.id)); !strings.HasSuffix(fmt.Sprint(instance["machineType"]), "/n2d-standard-4") {
		t.Errorf("Google Cloud runs %v after the resize", instance["machineType"])
	}
}

// Waits until device shows the machine in state.
func (self *userEnc5Machine) awaitState(ctx context.Context, t testing.TB, device *userEnc5Device, state string) *sdk.SidecarCloudResource {
	t.Helper()
	var last *sdk.SidecarCloudResource
	userEnc5Await(ctx, t, "Sam's "+device.name+" shows the machine "+state, func() bool {
		resource, err := device.resource(ctx, t, self.stack)
		if err != nil {
			t.Fatalf("read the machine on Sam's %s: %v", device.name, err)
		}
		last = resource
		return resource.State == state
	})
	return last
}

// The key kept for this machine is refused by the cloud on another machine of the same account, and on anything new.
func (self *userEnc5Machine) requireKeyKeepsTo(ctx context.Context, t testing.TB, other *userEnc5Machine) {
	t.Helper()
	if self.cloud == sidecar.CloudAws {
		adapter, err := self.maker.core.NewCloudAwsAdapterOn(nil)
		if err != nil {
			t.Fatal(err)
		}
		crossed := *self.resources
		crossed.Names = other.resources.Names
		calls := len(self.sam.aws.Calls())
		if err := adapter.Stop(ctx, &crossed); err == nil {
			t.Error("AWS let one machine's key stop another")
		}
		if refused := self.sam.aws.Calls()[calls:]; !slices.ContainsFunc(refused, func(call *sidecartest.FakeAwsCall) bool {
			return call.Action == "StopInstances" && call.Refused != ""
		}) {
			t.Error("AWS never refused the other machine's stop")
		}
		return
	}
	base := self.sam.gcp.EndpointUrls()[sidecar.CloudGcpServiceCompute] + "/compute/v1/projects/" + userEnc5Project + "/zones/" + other.resources.Names["zone"] + "/instances"
	client := &http.Client{Transport: self.sam.gcp.Transport()}
	call := func(method, url, token, body string) (int, string) {
		request, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			t.Fatal(err)
		}
		calls := self.sam.gcp.Calls()
		for i := len(calls) - 1; 0 <= i; i-- {
			if strings.HasSuffix(url, calls[i].Path) {
				return response.StatusCode, calls[i].Principal
			}
		}
		return response.StatusCode, ""
	}
	kept := 0
	for i, token := range self.sam.gcp.IssuedTokens() {
		// a read of a VM nobody has tells whose token this is, and harms nothing
		_, principal := call(http.MethodGet, fmt.Sprintf("%s/enc5-probe-%d", base, i), token, "")
		if !strings.HasPrefix(principal, "service_account") {
			continue
		}
		if strings.Contains(principal, other.resources.Names["service_account"]) {
			continue
		}
		kept++
		if status, _ := call(http.MethodPost, base+"/"+userEnc5Instance(other.id)+"/stop", token, ""); status != http.StatusForbidden {
			t.Errorf("Google Cloud answered %d to a stop of another machine by this one's key", status)
		}
		if status, _ := call(http.MethodPost, base, token, `{"name":"enc5-other"}`); status != http.StatusForbidden {
			t.Errorf("Google Cloud answered %d to a new machine by a kept key", status)
		}
	}
	if kept == 0 {
		t.Error("the kept key was never used, so its refusal was not checked")
	}
}

// The laptop signs in to the phone's Google machine and the phone to the laptop's, through control and local calls. The
// record alone is read before the browser opens, and an id, a cloud or a region that is not the stack's opens nothing.
func (self *userEnc5Sam) requireSignInHere(ctx context.Context, t testing.TB, laptop *userEnc5Device, phoneGoogle *userEnc5Machine, phone *userEnc5Device, laptopGoogle *userEnc5Machine) {
	t.Helper()
	for _, visit := range []struct {
		device  *userEnc5Device
		machine *userEnc5Machine
	}{{device: laptop, machine: phoneGoogle}, {device: phone, machine: laptopGoogle}} {
		device, machine := visit.device, visit.machine
		opened, called := device.browser.count(), len(self.gcp.Calls())
		// the record names the machine and its VM stays unread: this device holds no key for it
		if resource, err := device.resource(ctx, t, machine.stack); userEnc5Code(err) != sidecar.CloudCodeSignIn && (resource == nil || resource.Code != sidecar.CloudCodeSignIn) {
			t.Errorf("Sam's %s read a machine it has no key for: %+v, %v", device.name, resource, err)
		}
		device.refused(ctx, t, "sign in to a machine nobody made", sidecar.CloudCodeUnknownStack, func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
			setup.SignInTo(sdk.NewId(), callback)
		})
		for _, wrong := range []*sidecar.CloudSignInBeginArgs{
			{StackId: machine.id, Cloud: sidecar.CloudGcp, Region: "europe-west1"},
			{StackId: machine.id, Cloud: sidecar.CloudAws, Region: userEnc5AwsRegion},
		} {
			var err error
			if device.socket != "" {
				_, err = device.control(ctx, t, sidecar.DaemonMethodCloudSignInBegin, &sidecar.DaemonCloudSignInBeginParams{CloudSignInBeginArgs: *wrong}, false)
			} else {
				wizard, wizardErr := userEnc5Wizard(device.core)
				if wizardErr != nil {
					t.Fatal(wizardErr)
				}
				_, err = wizard.SignInBegin(ctx, wrong)
			}
			if userEnc5Code(err) != sidecar.CloudCodeInvalid {
				t.Errorf("a sign-in for %s in %s on Sam's %s answered %v", wrong.Cloud, wrong.Region, device.name, err)
			}
		}
		if device.browser.count() != opened || len(self.gcp.Calls()) != called {
			t.Errorf("before a sign-in, or by a refused one, Sam's %s opened the browser or reached the cloud", device.name)
		}
		device.do(ctx, t, "sign in here", func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
			setup.SignInTo(machine.stack, callback)
		})
		machine.readers = append(machine.readers, device)
		if resource := machine.awaitState(ctx, t, device, "running"); resource.SidecarId == nil || resource.SidecarId.String() != machine.vm.id.String() {
			t.Errorf("Sam's %s reads another machine after its sign-in: %+v", device.name, resource)
		}
		self.awaitProviders(ctx, t, machine, 2)
	}
	if _, err := laptop.control(ctx, t, sidecar.DaemonMethodCloudShare, &sidecar.DaemonCloudStackParams{StackId: laptopGoogle.id}, true); userEnc5Code(err) != sidecar.CloudCodeNotShared {
		t.Errorf("a confirmed share answered %v", err)
	}
}

// Waits until Google trusts exactly count of Sam's devices for the machine.
func (self *userEnc5Sam) awaitProviders(ctx context.Context, t testing.TB, machine *userEnc5Machine, count int) {
	t.Helper()
	pool := machine.resources.Names["pool"]
	userEnc5Await(ctx, t, fmt.Sprintf("Google trusts %d of Sam's devices for the machine", count), func() bool {
		return len(self.gcp.Providers(pool)) == count
	})
}

// Another device of Sam's deleted one machine, and its record with it. device, which had signed in to it, lists it as deleted
// under its own id, and the other as it runs.
func (self *userEnc5Sam) requireDeletedListed(ctx context.Context, t testing.TB, device *userEnc5Device, deleted *userEnc5Machine, other *userEnc5Machine) {
	t.Helper()
	var listed map[string]*sdk.SidecarCloudResource
	userEnc5Await(ctx, t, "Sam's "+device.name+" lists the machine as deleted", func() bool {
		listed = device.inventory(ctx, t)
		shown := listed[deleted.stack.String()]
		return shown != nil && shown.State == "deleted"
	})
	if shown := listed[other.stack.String()]; shown == nil || shown.State != "running" || len(listed) != 2 {
		t.Errorf("beside a deleted machine, Sam's %s lists %d machines and the one that runs as %+v", device.name, len(listed), shown)
	}
	self.notes.say(device.name, "list the machines", `"state":"deleted"`)
}

// Google's answer about one machine is lost. The laptop's list shows that one as failed under its own id, and the others as
// they run.
func (self *userEnc5Sam) requireOthersListed(ctx context.Context, t testing.TB, laptop *userEnc5Device, unread *userEnc5Machine, others ...*userEnc5Machine) {
	t.Helper()
	instance := "/" + userEnc5Instance(unread.id)
	self.gcp.LoseAnswers(func(call sidecartest.FakeGcpCall) bool {
		return call.Service == "compute" && call.Method == http.MethodGet && strings.Contains(call.Path, instance)
	})
	listed := laptop.inventory(ctx, t)
	self.gcp.LoseAnswers(nil)
	if shown := listed[unread.stack.String()]; shown == nil || shown.State != "failed" || shown.Message == "" {
		t.Errorf("a machine whose read failed shows as %+v", shown)
	}
	for _, machine := range others {
		if shown := listed[machine.stack.String()]; shown == nil || shown.State != "running" {
			t.Errorf("beside a machine whose read failed, the one on %s shows as %+v", machine.cloud, shown)
		}
	}
	if len(listed) != 1+len(others) {
		t.Errorf("the laptop lists %d machines, want %d", len(listed), 1+len(others))
	}
}

// Each cloud stops its machine for a payment problem. The app shows the cloud's own words, a start is refused as the
// cloud refuses it, and the machine starts again once Sam has paid.
func (self *userEnc5Sam) requireCloudStops(ctx context.Context, t testing.TB, laptop *userEnc5Device, google, aws *userEnc5Machine) {
	t.Helper()
	start := func(machine *userEnc5Machine) func(*sdk.SidecarCloudSetup, sdk.SidecarResultCallback) {
		return func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
			setup.Start(machine.stack, callback)
		}
	}
	self.gcp.StopForBilling()
	self.aws.HoldAccount()
	for _, stop := range []struct {
		machine *userEnc5Machine
		words   string
	}{{machine: google, words: sidecartest.FakeGcpBillingStop}, {machine: aws, words: sidecartest.FakeAwsAccountStop}} {
		if resource := stop.machine.awaitState(ctx, t, laptop, "stopped"); resource.Reason != stop.words {
			t.Errorf("the stop %s made shows as %q, want its words %q", stop.machine.cloud, resource.Reason, stop.words)
		}
		laptop.refused(ctx, t, "start the held machine", sidecar.CloudCodeRefused, start(stop.machine))
	}
	self.gcp.SetBilling(true)
	self.aws.ReleaseAccount()
	// AWS's own quota holds the stopped machine once more
	self.aws.SetQuotaSpent(true)
	if err := laptop.refused(ctx, t, "start past the quota", sidecar.CloudCodeRefused, start(aws)); !strings.Contains(err.Error(), "VcpuLimitExceeded") {
		t.Errorf("AWS's quota shows as %v", err)
	}
	self.aws.SetQuotaSpent(false)
	for _, machine := range []*userEnc5Machine{google, aws} {
		laptop.do(ctx, t, "start the machine once paid", start(machine))
		if resource := machine.awaitState(ctx, t, laptop, "running"); resource.Reason != "" {
			t.Errorf("a running machine on %s still shows the stop: %q", machine.cloud, resource.Reason)
		}
	}
}

// Google's quota refuses a second machine in its own words. The first is untouched, and deleting the refused one removes
// what its create had made.
func (self *userEnc5Sam) requireQuotaRefusesSecond(ctx context.Context, t testing.TB, laptop *userEnc5Device, first *userEnc5Machine) {
	t.Helper()
	before := self.gcp.Resources()
	self.gcp.SetQuotaSpent(true)
	defer self.gcp.SetQuotaSpent(false)
	laptop.signInGoogle(ctx, t)
	create := laptop.create(ctx, t, laptop.plan(ctx, t, userEnc5Spec(sidecar.CloudGcp)).PlanId)
	if resource := create.failed(ctx, t, sidecar.CloudCodeRefused); !strings.Contains(resource.Message, "QUOTA_EXCEEDED") {
		t.Errorf("Google's quota shows as %q", resource.Message)
	}
	self.notes.refuse(sidecar.CloudGcp, userEnc5Id(t, create.stack))
	if instance, _ := self.gcp.Instance(userEnc5Instance(userEnc5Id(t, create.stack))); instance != nil {
		t.Error("a machine runs past the quota")
	}
	laptop.requireState(ctx, t, first.stack, "running")
	laptop.do(ctx, t, "delete what the refused create made", func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
		setup.Delete(create.stack, false, callback)
	})
	after := self.gcp.Resources()
	slices.Sort(before)
	slices.Sort(after)
	if !slices.Equal(before, after) {
		t.Errorf("the refused create left %v beside %v", after, before)
	}
}

// Sam deletes the machine from device: its own device is removed first, and Google asks for a sign-in again before it
// lets go of what the kept key cannot delete.
func (self *userEnc5Machine) delete(ctx context.Context, t testing.TB, device *userEnc5Device) {
	t.Helper()
	act := func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
		setup.Delete(self.stack, false, callback)
	}
	device.refused(ctx, t, "delete a machine still admitted", sidecar.CloudCodeRevokeFirst, act)
	device.revoke(ctx, t, self.vm.id)
	self.sam.notes.delete(self.cloud, self.id)
	var err error
	userEnc5Await(ctx, t, "Sam's "+device.name+" sees the machine's device removed", func() bool {
		err = device.act(ctx, t, "delete the machine", act)
		return userEnc5Code(err) != sidecar.CloudCodeRevokeFirst
	})
	if self.cloud == sidecar.CloudGcp && userEnc5Code(err) == sidecar.CloudCodeSignIn {
		device.do(ctx, t, "sign in to finish the delete", func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
			setup.SignInTo(self.stack, callback)
		})
		err = device.act(ctx, t, "finish the delete", act)
	}
	if err != nil {
		t.Fatalf("delete the machine on %s from Sam's %s: %v", self.cloud, device.name, err)
	}
	if _, err := device.resource(ctx, t, self.stack); userEnc5Code(err) != sidecar.CloudCodeUnknownStack {
		t.Errorf("the deleted machine still reads on Sam's %s: %v", device.name, err)
	}
	if device.inventory(ctx, t)[self.stack.String()] != nil {
		t.Errorf("Sam's %s keeps a credential for the deleted machine", device.name)
	}
	if self.cloud == sidecar.CloudAws && !self.sam.aws.VolumeAndAnchorsGone(self.id) {
		t.Error("AWS still holds the deleted machine's disk or trust anchor")
	}
	for _, reader := range self.readers {
		if reader == device || reader.core.Identity() == nil || !reader.core.Admitted() {
			continue
		}
		// a device that had signed in too now lists it as deleted
		if shown := reader.inventory(ctx, t)[self.stack.String()]; shown != nil && shown.State != "deleted" {
			t.Errorf("Sam's %s shows the deleted machine as %+v", reader.name, shown)
		}
	}
}

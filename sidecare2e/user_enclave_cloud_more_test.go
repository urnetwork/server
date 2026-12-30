//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-5's further cases, over the same clouds and devices as user_enclave_test.go: the app killed at each step of a
// create, a first image slow to boot on each cloud, a further device's sign-in on AWS, the invite a VM starts with, and a
// machine that holds the network's store.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The route a member's device asks for a cloud VM's invite on.
const userEnc5InvitePath = "/sidecar/cloud-invite"

// Runs one of ENC-5's further cases in a world of its own, which story ends in the shared close.
func runUserEnc5(t *testing.T, name string, story func(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, stock *userParStock, closing *caseClose), configure ...func(*WorldSettings)) {
	t.Helper()
	requireUserSdkFixture(t)
	stock := readUserParStockOn(t, name, "fake-clouds")
	// last of the cleanups, so that what the shared close finds withholds it
	t.Cleanup(func() { stock.report(t) })
	closing := newCaseClose(t, "ENC-5", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, append(configure, closing.join)...)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		story(ctx, t, world, space, stock, closing)
		stock.completed = true
	})
}

// The app is killed at each step of a create. The id its first callback named finds the stack again: Resume watches a
// create that still runs and goes on with one that stopped, only on the phone that began it, and one machine is made.
func TestE2eUserEnc5Resume(t *testing.T) {
	runUserEnc5(t, "ENC-5 resume", func(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, stock *userParStock, closing *caseClose) {
		sam := newUserEnc5Sam(ctx, t, world, space, "sam-resume", false, nil)
		sam.stock = stock
		laptop := sam.openLaptop(ctx, t)
		phone := sam.openPhone(ctx, t, nil)
		defer func() { phone.phone.close(t) }()
		barriers := world.T3().Net().Barriers()
		hold := func(step string) string {
			t.Helper()
			site := "cloud.create." + step
			if err := barriers.Arm(site, "", 0); err != nil {
				t.Fatal(err)
			}
			return site
		}
		reach := func(create *userEnc5Create, site string) {
			t.Helper()
			live, cancel := create.live(ctx)
			defer cancel()
			if err := barriers.AwaitHeld(live, site, ""); err != nil {
				t.Fatalf("the create did not reach %s: %v, %v", site, err, context.Cause(live))
			}
		}
		// kills the app while the create is held at site, and opens it again
		kill := func(create *userEnc5Create, site string) {
			t.Helper()
			reach(create, site)
			phone.reopen(ctx, t, func() {
				if err := barriers.Release(site); err != nil {
					t.Fatal(err)
				}
			})
		}

		phone.signInGoogle(ctx, t)
		plan := phone.plan(ctx, t, userEnc5Spec(sidecar.CloudGcp))
		site := hold(sidecar.CloudStepInvite)
		create := phone.create(ctx, t, plan.PlanId)
		stackId := userEnc5Id(t, create.stack)
		kill(create, site)
		phone.refuseCreate(ctx, t, plan.PlanId, sidecar.CloudCodeInvalid)

		// the laptop reads the record and cannot take the create over
		userEnc5Await(ctx, t, "the laptop reads the stopped create", func() bool {
			_, err := laptop.resource(ctx, t, create.stack)
			return userEnc5Code(err) != sidecar.CloudCodeUnknownStack
		})
		laptop.resume(create.stack).failed(ctx, t, sidecar.CloudCodeInvalid)
		sam.outage(ctx, t, phone, laptop)

		var vm *userEnc5Vm
		for _, step := range []string{sidecar.CloudStepCreate, sidecar.CloudStepBoot, sidecar.CloudStepEnroll, sidecar.CloudStepEvidence,
			sidecar.CloudStepAdmit, sidecar.CloudStepDesignate} {
			site := hold(step)
			if step == sidecar.CloudStepCreate || step == sidecar.CloudStepBoot {
				// the setup sign-in was the closed app's memory: Sam picks his project again
				phone.signInGoogle(ctx, t)
			}
			resumed := phone.resume(create.stack)
			switch step {
			case sidecar.CloudStepEnroll:
				vm = sam.boot(ctx, t, sidecar.CloudGcp, create.stack, "")
			case sidecar.CloudStepDesignate:
				phone.approve(ctx, t, vm)
			}
			reach(resumed, site)
			if first := resumed.next(ctx, t); first.State != "creating" {
				t.Fatalf("the resumed create stands at %+v before %s", first, step)
			}
			if step == sidecar.CloudStepBoot {
				// a second request while the first still runs only watches it
				if watching := phone.resume(create.stack).next(ctx, t); watching.State != "creating" || watching.ResourceId.String() != create.stack.String() {
					t.Fatalf("a second resume answered %+v", watching)
				}
			}
			kill(resumed, site)
		}
		phone.resume(create.stack).running(ctx, t)
		userEnc5Await(ctx, t, "the VM sees that Sam admitted it", func() bool { return vm.device.Sidecar().Admitted() })

		// what a create makes in a project, each once however often it was killed
		kindCounts := map[string]int{}
		for _, resource := range sam.gcp.Resources() {
			kind, _, _ := strings.Cut(resource, ":")
			kindCounts[kind]++
		}
		if want := map[string]int{
			"service_account": 1, "account_binding": 1, "role": 3, "project_binding": 2, "pool": 1, "provider": 1,
			"network": 1, "subnetwork": 1, "disk": 1, "instance": 1,
		}; !maps.Equal(kindCounts, want) || !slices.Contains(sam.gcp.Resources(), "instance:"+userEnc5Instance(stackId)) {
			t.Errorf("the killed and resumed create made %q", sam.gcp.Resources())
		}
		if listed := phone.inventory(ctx, t); len(listed) != 1 || listed[create.stack.String()] == nil {
			t.Errorf("the phone lists %d machines after one create", len(listed))
		}
		sam.requirePrivate(t, phone, laptop)
		sam.endCase(ctx, t, closing, laptop)
	})
}

// The app is killed while the AWS console makes the stack, before Return to the app. The stack stands when the app is
// back: resumed, the create finds it by the same name, takes the console's Return and makes no second one.
func TestE2eUserEnc5ConsoleKill(t *testing.T) {
	runUserEnc5(t, "ENC-5 console kill", func(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, stock *userParStock, closing *caseClose) {
		sam := newUserEnc5Sam(ctx, t, world, space, "sam-console", false, nil)
		sam.stock = stock
		phone := sam.openPhone(ctx, t, nil)
		defer func() { phone.phone.close(t) }()
		stands, back := make(chan struct{}, 1), make(chan struct{})
		phone.browser.setBefore(func() {
			stands <- struct{}{}
			<-back
		})
		create := phone.create(ctx, t, phone.plan(ctx, t, userEnc5Spec(sidecar.CloudAws)).PlanId)
		select {
		case <-stands:
		case <-create.over.Done():
			t.Fatal(context.Cause(create.over))
		case <-ctx.Done():
			t.Fatalf("the console never made the stack: %v", ctx.Err())
		}
		invite := sam.awaitStartup(ctx, t, sidecar.CloudAws, userEnc5Id(t, create.stack), "")
		phone.browser.setBefore(nil)
		phone.reopen(ctx, t, func() { close(back) })
		sam.outage(ctx, t, phone)

		resumed := phone.resume(create.stack)
		vm := sam.boot(ctx, t, sidecar.CloudAws, create.stack, invite)
		phone.approve(ctx, t, vm)
		if resource := resumed.running(ctx, t); resource.SidecarId.String() != vm.id.String() {
			t.Errorf("the resumed create runs another machine: %+v", resource)
		}
		if stacks := sam.pagesApproved(t, []*userEnc5Device{phone}); stacks != 1 {
			t.Errorf("the console made %d stacks for one create", stacks)
		}
		sam.requirePrivate(t, phone)
		sam.endCase(ctx, t, closing, phone)
	})
}

// The first image is slow: its invite's fifteen minutes pass before the VM boots. The wizard writes the VM a new one,
// and the VM joins by it.
func TestE2eUserEnc5SlowBoot(t *testing.T) {
	runUserEnc5(t, "ENC-5 slow boot", func(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, stock *userParStock, closing *caseClose) {
		sam := newUserEnc5Sam(ctx, t, world, space, "sam-slow", false, nil)
		sam.stock = stock
		phone := sam.openPhone(ctx, t, nil)
		defer func() { phone.phone.close(t) }()
		phone.signInGoogle(ctx, t)
		sam.outage(ctx, t, phone)
		create := phone.create(ctx, t, phone.plan(ctx, t, userEnc5Spec(sidecar.CloudGcp)).PlanId)
		stackId := userEnc5Id(t, create.stack)
		lapsed := sam.awaitStartup(ctx, t, sidecar.CloudGcp, stackId, "")
		for create.steps[len(create.steps)-1] != sidecar.CloudStepBoot {
			create.next(ctx, t)
		}
		sam.clock.Skip(16 * time.Minute)
		invite := sam.awaitStartup(ctx, t, sidecar.CloudGcp, stackId, lapsed)
		vm := sam.boot(ctx, t, sidecar.CloudGcp, create.stack, invite)
		phone.approve(ctx, t, vm)
		if resource := create.running(ctx, t); resource.SidecarId.String() != vm.id.String() {
			t.Errorf("the slow machine is not the one that joined: %+v", resource)
		}
		sam.requirePrivate(t, phone)
		sam.endCase(ctx, t, closing, phone)
	})
}

// What the app did to a VM on AWS among calls, in order.
func userEnc5AwsActs(calls []*sidecartest.FakeAwsCall) []string {
	acts := []string{}
	for _, call := range calls {
		switch call.Action {
		case "StopInstances", "ModifyInstanceAttribute", "StartInstances", "TerminateInstances":
			acts = append(acts, call.Action)
		}
	}
	return acts
}

// The slow image on AWS, which changes what a VM starts with only while it is stopped. The wizard stops the VM once,
// writes the new invite and starts it again, by the key the phone keeps: Sam is asked for nothing, his console makes no
// second stack, and the VM joins by the new invite.
func TestE2eUserEnc5SlowBootAws(t *testing.T) {
	runUserEnc5(t, "ENC-5 slow boot on AWS", func(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, stock *userParStock, closing *caseClose) {
		sam := newUserEnc5Sam(ctx, t, world, space, "sam-slow-aws", false, nil)
		sam.stock = stock
		// EC2 answers stopping before it answers stopped
		sam.aws.SetStopReads(2)
		phone := sam.openPhone(ctx, t, nil)
		defer func() { phone.phone.close(t) }()
		sam.outage(ctx, t, phone)
		create := phone.create(ctx, t, phone.plan(ctx, t, userEnc5Spec(sidecar.CloudAws)).PlanId)
		stackId := userEnc5Id(t, create.stack)
		lapsed := sam.awaitStartup(ctx, t, sidecar.CloudAws, stackId, "")
		for create.steps[len(create.steps)-1] != sidecar.CloudStepBoot {
			create.next(ctx, t)
		}
		opened, asked := phone.browser.count(), len(sam.aws.Calls())
		sam.clock.Skip(16 * time.Minute)
		invite := sam.awaitStartup(ctx, t, sidecar.CloudAws, stackId, lapsed)
		userEnc5Await(ctx, t, "AWS runs the VM again", func() bool {
			state, _, _, ok := sam.aws.Vm(stackId)
			return ok && state == "running"
		})
		vm := sam.boot(ctx, t, sidecar.CloudAws, create.stack, invite)
		phone.approve(ctx, t, vm)
		if resource := create.running(ctx, t); resource.SidecarId.String() != vm.id.String() {
			t.Errorf("the slow machine is not the one that joined: %+v", resource)
		}
		if acts := userEnc5AwsActs(sam.aws.Calls()[asked:]); !slices.Equal(acts, []string{"StopInstances", "ModifyInstanceAttribute", "StartInstances"}) {
			t.Errorf("the new invite took %v on AWS", acts)
		}
		if phone.browser.count() != opened || sam.pagesApproved(t, []*userEnc5Device{phone}) != 1 {
			t.Error("the new invite asked for Sam's console again")
		}
		sam.requirePrivate(t, phone)
		sam.endCase(ctx, t, closing, phone)
	})
}

// "Sign in here" on AWS. The phone made the machine. A computer signs in to it with a key of its own: Sam approves a
// small stack that trusts that one computer, and the machine, what it started with and the phone's access stay as they
// were. The phone is lost and removed, its access at AWS goes with it, and the computer reads the machine and deletes it.
// A computer whose release names no such template is refused before the browser opens.
func TestE2eUserEnc5SignInHereAws(t *testing.T) {
	runUserEnc5(t, "ENC-5 sign in here on AWS", func(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, stock *userParStock, closing *caseClose) {
		const name = "sam-second-aws"
		sam := newUserEnc5SamWith(ctx, t, world, space, name, 2, false, func(computer string, settings *sidecar.SidecarSettings) {
			if computer == name+"-1" {
				settings.Cloud.Aws.DeviceTemplateUrl = sidecar.DefaultCloudAwsSettings().DeviceTemplateUrl
			}
		})
		sam.stock = stock
		laptop := sam.openLaptop(ctx, t)
		tower := sam.openComputer(ctx, t, sam.network.Clients[1], "tower")
		phone := sam.openPhone(ctx, t, nil)
		defer func() { phone.phone.close(t) }()
		machine := sam.begin(ctx, t, phone, sidecar.CloudAws)
		machine.vm = sam.boot(ctx, t, sidecar.CloudAws, machine.stack, "")
		phone.approve(ctx, t, machine.vm)
		machine.finish(ctx, t)
		sam.outage(ctx, t, laptop, tower, phone)

		signIn := func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
			setup.SignInTo(machine.stack, callback)
		}
		// the record reaches both computers, and neither holds a key for the machine
		for _, computer := range []*userEnc5Device{laptop, tower} {
			var resource *sdk.SidecarCloudResource
			var err error
			userEnc5Await(ctx, t, "Sam's "+computer.name+" reads the machine's record", func() bool {
				resource, err = computer.resource(ctx, t, machine.stack)
				return userEnc5Code(err) != sidecar.CloudCodeUnknownStack
			})
			if userEnc5Code(err) != sidecar.CloudCodeSignIn && (resource == nil || resource.Code != sidecar.CloudCodeSignIn) {
				t.Errorf("Sam's %s read a machine it has no key for: %+v, %v", computer.name, resource, err)
			}
		}
		before, asked := sam.aws.TrustAnchors(machine.id), len(sam.aws.Calls())
		startup := sam.startup(sidecar.CloudAws, machine.id)
		if len(before) != 1 {
			t.Fatalf("AWS trusts %d devices for a machine one phone made", len(before))
		}
		tower.refused(ctx, t, "sign in with no device template", sidecar.CloudCodeNotOffered, signIn)
		if tower.browser.count() != 0 || len(sam.aws.Calls()) != asked {
			t.Error("the refused sign-in opened the browser or reached AWS")
		}

		laptop.do(ctx, t, "sign in here", signIn)
		machine.readers = append(machine.readers, laptop)
		if resource := machine.awaitState(ctx, t, laptop, "running"); resource.SidecarId == nil || resource.SidecarId.String() != machine.vm.id.String() {
			t.Errorf("the laptop reads another machine after its sign-in: %+v", resource)
		}
		trusted := sam.aws.TrustAnchors(machine.id)
		if len(trusted) != 2 || !slices.Contains(trusted, before[0]) {
			t.Errorf("AWS trusts %v after the laptop's sign-in, and %v before", trusted, before)
		}
		// signing in once more opens the laptop's own stack, and makes no second one
		laptop.do(ctx, t, "sign in here again", signIn)
		if again := sam.aws.TrustAnchors(machine.id); !slices.Equal(again, trusted) {
			t.Errorf("AWS trusts %v after a second sign-in, want %v", again, trusted)
		}
		if acts := userEnc5AwsActs(sam.aws.Calls()[asked:]); len(acts) != 0 || sam.startup(sidecar.CloudAws, machine.id) != startup {
			t.Errorf("the laptop's sign-in changed the machine: %v", acts)
		}
		phone.requireState(ctx, t, machine.stack, "running")

		laptop.revoke(ctx, t, phone.core.Identity().SidecarId)
		userEnc5Await(ctx, t, "AWS trusts the laptop alone", func() bool {
			left := sam.aws.TrustAnchors(machine.id)
			return len(left) == 1 && left[0] != before[0]
		})
		if resource := laptop.requireState(ctx, t, machine.stack, "running"); resource.SidecarId.String() != machine.vm.id.String() {
			t.Errorf("the laptop lost the machine as the phone was removed: %+v", resource)
		}
		machine.delete(ctx, t, laptop)
		sam.requirePrivate(t, phone, laptop, tower)
		sam.endCase(ctx, t, closing, laptop)
	})
}

// Google Cloud's price before Create: what its Billing Catalog, which each device reads with Sam's own sign-in there, says
// the machine and its disks cost, by the month, and its public address beside them. With no sign-in there is none and Google is not asked; while the catalog
// has no price for the disk there is none either, rather than a part of one. The machine Sam then makes shows it.
func TestE2eUserEnc5GooglePrice(t *testing.T) {
	runUserEnc5(t, "ENC-5 google price", func(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, stock *userParStock, closing *caseClose) {
		sam := newUserEnc5Sam(ctx, t, world, space, "sam-price", false, nil)
		sam.stock = stock
		laptop := sam.openLaptop(ctx, t)
		phone := sam.openPhone(ctx, t, nil)
		defer func() { phone.phone.close(t) }()
		requireNoPrice := func(device *userEnc5Device, when string) {
			t.Helper()
			if plan := device.plan(ctx, t, userEnc5Spec(sidecar.CloudGcp)); plan.MonthlyMicros != 0 || plan.ShapeMicros != 0 || plan.DiskMicros != 0 ||
				plan.Currency != "" || plan.PricedMillis != 0 || plan.MachineType != "n2d-standard-2" {
				t.Errorf("Sam's %s plans a Google Cloud machine %s as %+v", device.name, when, plan)
			}
		}
		skus := sidecartest.FakeGcpEnclaveSkus("n2d", userEnc5GcpRegion)
		disk := len(skus) - 1

		// the laptop signs in while Google lists no price for the disk
		sam.gcp.SetCatalogPages(sidecartest.FakeGcpCatalogPages(skus[:disk]))
		for _, device := range []*userEnc5Device{phone, laptop} {
			requireNoPrice(device, "with no sign-in")
		}
		if calls := sam.gcp.Calls(); len(calls) != 0 {
			t.Fatalf("a plan with no sign-in asked Google: %+v", calls)
		}
		laptop.signInGoogle(ctx, t)
		requireNoPrice(laptop, "without the disk's price")

		sam.gcp.SetCatalogPages(sidecartest.FakeGcpCatalogPages(skus))
		phone.signInGoogle(ctx, t)
		sam.outage(ctx, t, phone, laptop)
		var picked *sdk.SidecarCloudPlan
		gcp := sidecar.DefaultCloudGcpSettings()
		for _, size := range []struct {
			shape     string
			machine   string
			vcpuCount int64
		}{
			{shape: "cpu-4", machine: "n2d-standard-4", vcpuCount: 4},
			{shape: "cpu-2", machine: "n2d-standard-2", vcpuCount: 2},
		} {
			spec := userEnc5Spec(sidecar.CloudGcp)
			spec.Size = size.shape
			picked = phone.plan(ctx, t, spec)
			// a vCPU and its four GiB of memory; a plain machine pays no confidential fee
			shape := size.vcpuCount * (sidecartest.FakeGcpCoreNanoUsd + 4*sidecartest.FakeGcpRamNanoUsd) * 730 / 1000
			storage := sidecartest.FakeGcpDiskNanoUsd * (picked.Spec.DiskByteCount >> 30) * 730 / 1000
			// the machine's own disk and its address cost too
			boot, address := sidecartest.FakeGcpDiskNanoUsd*gcp.BootDiskGiB*730/1000, gcp.PriceAddressNanoUsdPerHour*730/1000
			if picked.MachineType != size.machine || picked.Currency != "USD" || picked.ShapeMicros != shape || picked.DiskMicros != storage ||
				picked.BootDiskMicros != boot || picked.AddressMicros != address || boot == 0 || address == 0 ||
				picked.MonthlyMicros != shape+storage+boot+address || storage == 0 || picked.PricedMillis == 0 {
				t.Errorf("Google Cloud's price of a %s machine: %+v, want %d, %d, %d and %d micro-USD a month", size.shape, picked, shape, storage, boot, address)
			}
		}
		if made := sam.gcp.Resources(); len(made) != 0 {
			t.Fatalf("pricing a machine made %v", made)
		}

		create := phone.create(ctx, t, picked.PlanId)
		phone.approve(ctx, t, sam.boot(ctx, t, sidecar.CloudGcp, create.stack, ""))
		if resource := create.running(ctx, t); resource.MonthlyMicros != picked.MonthlyMicros {
			t.Errorf("the machine Sam made at %d micro-USD a month shows %d", picked.MonthlyMicros, resource.MonthlyMicros)
		}
		sam.requirePrivate(t, phone, laptop)
		sam.endCase(ctx, t, closing, laptop)
	})
}

// A device's request for the invite a cloud VM starts with: its token, and a proof its key signed for that one request.
type userEnc5Ask struct {
	token string
	proof string
}

// Signs one request as core's device does.
func (self *userEnc5Sam) signAsk(t testing.TB, core *sidecar.Sidecar) *userEnc5Ask {
	t.Helper()
	ask := &userEnc5Ask{token: self.world.T3().Api().ClientToken(core.Identity().ClientId)}
	signer, err := core.DpopSigner()
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(ask.token))
	ask.proof, err = signer(http.MethodPost, self.network.Owner().Settings.ApiUrl+userEnc5InvitePath, base64.RawURLEncoding.EncodeToString(digest[:]))
	if err != nil {
		t.Fatal(err)
	}
	return ask
}

// Sends one signed request, and answers its status and body.
func (self *userEnc5Sam) sendAsk(ctx context.Context, t testing.TB, ask *userEnc5Ask, body string) (int, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.network.Owner().Settings.ApiUrl+userEnc5InvitePath, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+ask.token)
	request.Header.Set("DPoP", ask.proof)
	request.Header.Set("Content-Type", "application/json")
	response, err := self.world.T3().Api().Transport().RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, answer
}

// How many auth keys Sam's network has.
func (self *userEnc5Sam) keyCount(ctx context.Context) int {
	count := 0
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM network_auth_key WHERE network_id = $1`, self.network.NetworkId).Scan(&count))
	})
	return count
}

// The invite a cloud's VM starts with (QD-2030): a member's own device asks for five or fifteen minutes and nothing
// else, one client enrolls with it and waits for its admission, and a create Sam never confirmed asks for none.
func TestE2eUserEnc5Invite(t *testing.T) {
	runUserEnc5(t, "ENC-5 invite", func(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, stock *userParStock, closing *caseClose) {
		// api ends a removed device's reach as it applies the removal from the log
		defer worldRunConfigLogEffects(ctx)()
		sam := newUserEnc5Sam(ctx, t, world, space, "sam-invite", false, nil)
		sam.stock = stock
		laptop := sam.openLaptop(ctx, t)
		owner := sam.network.Owner()
		stranger, err := world.AddNetwork(ctx, "tara-invite", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		anchor, err := owner.Sidecar().Anchor()
		if err != nil {
			t.Fatal(err)
		}
		pin := owner.Follower().Client().State().Pin()

		// the two bounds each give one key
		bearers := []string{}
		invite := func(seconds int) {
			t.Helper()
			before := sam.keyCount(ctx)
			status, answer := sam.sendAsk(ctx, t, sam.signAsk(t, owner.Sidecar()), fmt.Sprintf(`{"duration_seconds":%d}`, seconds))
			var key struct {
				AuthKey string `json:"auth_key"`
			}
			if err := json.Unmarshal(answer, &key); status != http.StatusOK || err != nil || key.AuthKey == "" {
				t.Fatalf("an invite for %d seconds answered %d, %v", seconds, status, err)
			}
			if made := sam.keyCount(ctx) - before; made != 1 {
				t.Errorf("an invite for %d seconds made %d keys", seconds, made)
			}
			bearers = append(bearers, key.AuthKey)
			sam.stateLock.Lock()
			defer sam.stateLock.Unlock()
			sam.invites = append(sam.invites, key.AuthKey)
		}
		for _, seconds := range []int{300, 900} {
			invite(seconds)
		}
		sam.outage(ctx, t, laptop)

		// one enrollment each, and no admission with it
		enroll := func(name, bearer string) (*sidecart3.T3Sidecar, error) {
			t.Helper()
			t3 := world.T3()
			guest, err := sidecart3.StartT3Sidecar(t3.Context(), t3.Net(), name, t3.Api(), t3.Exchange(), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(guest.Close)
			enrollCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			return guest, guest.EnrollOnline(enrollCtx, &sidecar.SidecarEnrollCredential{AuthKey: bearer, Anchor: &sidecar.SidecarEnrollAnchor{
				GenesisSha256: bytes.Clone(anchor.GenesisSha256), HeadVersion: pin.GetVersion(), HeadChain: bytes.Clone(pin.GetChain()),
			}})
		}
		vms := []*sidecart3.T3Sidecar{}
		for i, bearer := range bearers {
			vm, err := enroll(fmt.Sprintf("vm-%d", i), bearer)
			if err != nil {
				t.Fatalf("a VM's enrollment with its invite: %v", err)
			}
			userEnc5Follow(ctx, t, vm)
			if vm.Sidecar().Admitted() {
				t.Error("an invite admitted its VM")
			}
			vms = append(vms, vm)
			if _, err := enroll(fmt.Sprintf("again-%d", i), bearer); err == nil {
				t.Error("one invite enrolled two devices")
			}
			number, err := vm.Sidecar().SafetyNumber()
			if err != nil {
				t.Fatal(err)
			}
			laptop.approve(ctx, t, &userEnc5Vm{device: vm, id: vm.Sidecar().Identity().SidecarId, safety: number})
			userEnc5Await(ctx, t, "the VM sees that Sam admitted it", func() bool { return vm.Sidecar().Admitted() })
		}

		// every wider or foreign request is refused, and makes no key
		before := sam.keyCount(ctx)
		refused := func(what string, status int, answer []byte) {
			t.Helper()
			if status < 400 || 500 <= status || bytes.Contains(answer, []byte("ur-authkey-")) {
				t.Errorf("%s answered %d", what, status)
			}
		}
		for _, body := range []string{
			`{}`, `{"duration_seconds":299}`, `{"duration_seconds":901}`, `{"duration_seconds":3600}`, `{"duration_seconds":300.5}`,
			`{"duration_seconds":300,"tags":["indexer"]}`, `{"duration_seconds":300,"pre_approved":true}`, `{"duration_seconds":300,"max_uses":2}`,
			fmt.Sprintf(`{"duration_seconds":300,"member_id":%q}`, stranger.Owner().MemberId.String()),
			fmt.Sprintf(`{"duration_seconds":300,"network_id":%q}`, stranger.NetworkId.String()),
		} {
			status, answer := sam.sendAsk(ctx, t, sam.signAsk(t, owner.Sidecar()), body)
			refused("the request "+body, status, answer)
		}
		// a proof is spent by its one request, binds the client that signed it, and dies with its device
		spent := sam.signAsk(t, owner.Sidecar())
		status, answer := sam.sendAsk(ctx, t, spent, `{"duration_seconds":299}`)
		refused("a request for 299 seconds", status, answer)
		status, answer = sam.sendAsk(ctx, t, spent, `{"duration_seconds":300}`)
		refused("a replayed proof", status, answer)
		crossed := sam.signAsk(t, stranger.Owner().Sidecar())
		crossed.token = sam.signAsk(t, owner.Sidecar()).token
		status, answer = sam.sendAsk(ctx, t, crossed, `{"duration_seconds":300}`)
		refused("Sam's token under Tara's proof", status, answer)
		removed := vms[0].Sidecar().Identity()
		stale := sam.signAsk(t, vms[0].Sidecar())
		laptop.revoke(ctx, t, removed.SidecarId)
		userEnc5Await(ctx, t, "api applies the device's removal", func() bool {
			active, err := worldNetworkActiveClientIds(ctx, sam.network.NetworkId)
			if err != nil {
				t.Fatal(err)
			}
			return !active[server.Id(removed.ClientId)]
		})
		status, answer = sam.sendAsk(ctx, t, stale, `{"duration_seconds":300}`)
		refused("a removed device's request", status, answer)

		// a create that was never confirmed
		stack := sidecar.NewId()
		reply, err := laptop.control(ctx, t, sidecar.DaemonMethodCloudCreate, &sidecar.DaemonCloudCreateParams{CloudCreateParams: sidecar.CloudCreateParams{
			NewStackId: &stack, Plan: sidecar.CloudPlanArgs{Cloud: sidecar.CloudAws, Kind: sidecar.CloudKindIndexer, Shape: "cpu-2", Region: userEnc5AwsRegion},
		}}, false)
		if err == nil {
			t.Errorf("an unconfirmed create answered %s", reply)
		}
		sam.notes.refuse(sidecar.CloudAws, stack)
		if made := sam.keyCount(ctx) - before; made != 0 {
			t.Errorf("the refused requests made %d keys", made)
		}
		// each refusal was for what it asked: Sam's laptop still gets a key
		invite(300)
		sam.requirePrivate(t, laptop)
		sam.endCase(ctx, t, closing, laptop, &caseNetwork{
			network: stranger.T3Network, client: stranger.Owner().Follower().Client(),
			deviceNames: map[sidecar.Id]string{stranger.Owner().Sidecar().Identity().SidecarId: "Tara's laptop"},
			// her laptop syncs its own store all the same
			draws:     map[string]int64{sidecar.QuotaMeterEvs: 1},
			unwritten: "Tara's network, for which Sam's laptop asks an invite and gets none",
		})
	})
}

// On Community, his log still with our servers, Sam's machine is his network's store by an older app's statement: today's
// app names no store there (owner decision 1188). Its deletion asks for the store to move first, and even "delete the
// store too" waits until its device is removed.
func TestE2eUserEnc5Store(t *testing.T) {
	runUserEnc5(t, "ENC-5 store", func(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, stock *userParStock, closing *caseClose) {
		sam := newUserEnc5Sam(ctx, t, world, space, "sam-store", true, nil)
		sam.stock = stock
		laptop := sam.openLaptop(ctx, t)
		machine := sam.begin(ctx, t, laptop, sidecar.CloudAws)
		machine.vm = sam.boot(ctx, t, sidecar.CloudAws, machine.stack, "")
		laptop.approve(ctx, t, machine.vm)
		machine.finish(ctx, t)
		sam.outage(ctx, t, laptop)
		vmId, err := sdk.ParseId(machine.vm.id.String())
		if err != nil {
			t.Fatal(err)
		}
		// our servers hold his network's log until he moves it home, so the network has no store of its own to give (owner
		// decision 1188)
		const direct = "make the machine the store indexer before the move"
		result, err := userEnc5Answer(ctx, t, laptop, direct, func(callback connect.ApiCallback[*sdk.SidecarResult]) {
			laptop.app.Storage().SetStoreIndexer(vmId, nil, callback)
		})
		if err != nil || result == nil || result.Ok || result.Code != sidecar.StorageRefusalRefused ||
			!strings.Contains(result.Message, "a store indexer is for networks that keep their own storage") {
			t.Fatalf("%s answered %+v, %v, want %s", direct, result, err, sidecar.StorageRefusalRefused)
		}
		// the move that brings it to the machine names the machine in the log, by an Owner's device, and its bytes follow
		// (storage_home_mover.go)
		if _, err := sam.network.FileStatement(ctx, sam.network.Owner(), bridge.SignedType_SIGNED_INDEXER_SET, &protocol.IndexerSet{
			SidecarId: machine.vm.id.Bytes(), Scope: protocol.IndexerScope_INDEXER_SCOPE_NETWORK, Store: true,
		}); err != nil {
			t.Fatalf("name the machine the network's store: %v", err)
		}
		sam.notes.sign("indexer_set", laptop.name)
		userEnc5Await(ctx, t, "the network names the machine its store", func() bool {
			state := laptop.core.ConfigFollower().Client().State()
			indexer, ok := state.StoreIndexer()
			return ok && indexer.SidecarId == machine.vm.id
		})
		laptop.refused(ctx, t, "delete the machine that holds the store", sidecar.CloudCodeHoldsStore, func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
			setup.Delete(machine.stack, false, callback)
		})
		if state, _, _, ok := sam.aws.Vm(machine.id); !ok || state != "running" {
			t.Errorf("the refused delete left the machine %q", state)
		}
		laptop.refused(ctx, t, "delete the store too, its device still admitted", sidecar.CloudCodeRevokeFirst, func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
			setup.Delete(machine.stack, true, callback)
		})
		sam.requirePrivate(t, laptop)
		sam.endCase(ctx, t, closing, laptop)
	}, func(settings *WorldSettings) {
		if settings.T3 == nil {
			settings.T3 = sidecart3.DefaultT3WorldSettings()
		}
		settings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
	})
}

// A real indexer in each cloud.
func TestE2eUserEnc5Live(t *testing.T) {
	t.Skip("not run: needs a Google Cloud and an AWS test account, URnetwork's OAuth client at Google, published ur-indexer images and " +
		"the two AWS stack templates at their public addresses. A release's settings name them (CloudGcpSettings.OauthClientId and " +
		"KindImages, CloudAwsSettings.TemplateUrl and DeviceTemplateUrl), and every default is empty")
}

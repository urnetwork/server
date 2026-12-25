//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The one fault a chaos run adds to its case, on its seed: requests of the case's world that a service refuses or whose
// answer is lost, or a block that is down while a person acts. Each counts only once it was seen to act.
package sidecare2e

import (
	"bytes"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/sidecart3"
)

// Whether this run's fault belongs at point, one of count a case names from 0. Never without chaos.
func (self *userVariantRun) Picks(point, count uint64) bool {
	return self.Chaos && self.Seed%count == point
}

// Puts fault on the world's requests to api and its services where the run's seed picks this point. The func it returns
// is called once the step is over: it ends the fault, which must have met a request by then, and counts it.
func (self *userVariantRun) Disturb(t testing.TB, world *World, point, count uint64, fault sidecart3.T3ApiFault) (over func()) {
	t.Helper()
	if !self.Picks(point, count) {
		return func() {}
	}
	run, err := world.T3().Api().AddFault(fault)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		acted := run.Stop()
		if acted == 0 {
			t.Fatalf("%s: no request met the fault at point %d: %+v", self.Case, point, fault)
		}
		self.AddFaults(acted)
		t.Logf("%s: %d requests (%s %s%s) met the fault at point %d", self.Case, acted, fault.Method, fault.Service, fault.PathPrefix, point)
	}
}

// Where the run's seed picks this point, takes the world's block down, has a person act while it is, and brings it back.
// act answers what the person was told, which must be a refusal, and the lb must have refused a request of it.
func (self *userVariantRun) TakeDown(t testing.TB, world *World, point, count uint64, name string, act func() error) {
	t.Helper()
	if !self.Picks(point, count) {
		return
	}
	block := world.Block(name)
	if block == nil {
		t.Fatalf("%s: the world runs no %s to take down", self.Case, name)
	}
	runs, refusals := block.RunCount(), block.RefusalCount()
	if err := world.Stop(name); err != nil {
		t.Fatalf("%s: take %s down: %v", self.Case, name, err)
	}
	told := act()
	refused := block.RefusalCount() - refusals
	if err := world.Start(name); err != nil {
		t.Fatalf("%s: bring %s back: %v", self.Case, name, err)
	}
	if told == nil || refused == 0 || block.RunCount() != runs+1 {
		t.Fatalf("%s: with %s down the act was told %v after %d refused requests, and it runs for the %d. time, not the %d.", self.Case, name, told, refused, block.RunCount(), runs+1)
	}
	self.AddFaults(1)
	t.Logf("%s: with %s down (%d requests refused) the act was told: %v", self.Case, name, refused, told)
}

// Takes evs down and brings it back on the stores it had. While it is down a device of the world's reads its person's vault
// and must be told to come again, so that the outage met somebody.
func userEvsOutage(t testing.TB, world *World) {
	t.Helper()
	ctx, cancel := world.StepContext(t.Context(), time.Minute)
	defer cancel()
	var device *sidecart3.T3Device
	var vaultId sidecar.Id
	for _, network := range world.T3().Networks() {
		for _, each := range network.Devices() {
			follower := each.Follower()
			if device != nil || follower == nil {
				continue
			}
			if id, ok := sidecar.NewRecordAuthView(follower.Client().State()).Vault(each.MemberId); ok {
				device, vaultId = each, id
			}
		}
	}
	if device == nil {
		t.Fatal("no device of the world holds a vault to read while evs is down")
	}
	evs := world.Block(WorldBlockEvs)
	runs, refusals := evs.RunCount(), evs.RefusalCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop evs: %v", err)
	}
	var body bytes.Buffer
	_, err := device.Sidecar().EvsClient().Repo(vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "absent", Fresh: true, NoWait: true}, &body)
	refusal, ok := sidecar.EvsErrorOf(err)
	if !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() || body.Len() != 0 || evs.RefusalCount() == refusals {
		t.Fatalf("%s read %d bytes with evs down and heard %v", device.Name, body.Len(), err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != runs {
		t.Fatal("evs did not stay down until its device had asked")
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("start evs on the stores it had: %v", err)
	}
	if evs.RunCount() != runs+1 {
		t.Fatalf("evs runs for the %d. time after one outage, not the %d.", evs.RunCount(), runs+1)
	}
}

// Loses the answer of one push that evs took, the nth from now to one of repoIds (any repo for none), so its sender
// must ask again and evs must know it for the same push.
func userLostPush(nth int, repoIds ...sidecar.Id) sidecart3.T3ApiFault {
	paths := []string{}
	for _, repoId := range repoIds {
		paths = append(paths, "/evs/v1/repos/"+sidecar.EvsKeyId(repoId)+"/push")
	}
	return sidecart3.T3ApiFault{Service: WorldBlockEvs, Method: http.MethodPost, Nth: nth, Count: 1, Match: func(request *http.Request) bool {
		if len(paths) == 0 {
			return strings.HasSuffix(request.URL.Path, "/push")
		}
		return slices.Contains(paths, request.URL.Path)
	}}
}

// Loses the answer to one read of what repoId holds, the nth from now, so its reader must ask again.
func userLostRead(nth int, repoId sidecar.Id) sidecart3.T3ApiFault {
	return sidecart3.T3ApiFault{Service: WorldBlockEvs, Method: http.MethodPost, PathPrefix: "/evs/v1/repos/" + sidecar.EvsKeyId(repoId) + "/read", Nth: nth, Count: 1}
}

// Loses api's answer to one change of a network's signed config that it took, so the device must find its own change in
// the log rather than make it twice.
func userLostConfigDelta() sidecart3.T3ApiFault {
	return sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/config/delta", Count: 1}
}

// Loses api's answer to one new base of a network's config that it took, such as a saved policy: its writer must know its
// own base for saved.
func userLostConfigBase() sidecart3.T3ApiFault {
	return sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/config/projection", Count: 1}
}

// Loses gkm's answer to one device's registration of the key it reads by, which it must make again for the one key.
func userLostReaderKey() sidecart3.T3ApiFault {
	return sidecart3.T3ApiFault{Service: WorldBlockGkm, Method: http.MethodPost, PathPrefix: "/gkm/reader-key", Count: 1, Match: func(request *http.Request) bool {
		return request.URL.Path == "/gkm/reader-key"
	}}
}

// Loses the broker's answer to the nth request from now below path that it served, which its device must make again
// under the same operation and be charged for once.
func userLostBrokerAnswer(nth int, path string) sidecart3.T3ApiFault {
	return sidecart3.T3ApiFault{Service: worldBlockComputeLedger, Method: http.MethodPost, PathPrefix: path, Nth: nth, Count: 1}
}

// Loses the broker's answer to one device's next reading of the model catalog, which it has to ask for again.
func userLostCatalog() sidecart3.T3ApiFault {
	return sidecart3.T3ApiFault{Service: worldBlockComputeLedger, PathPrefix: "/v1/catalog", Count: 1}
}

// The lb answers the next authorization of a direct call with a 503 and the broker never sees it, so its device asks
// again.
func userRefusedAuthorization() sidecart3.T3ApiFault {
	return sidecart3.T3ApiFault{
		Service: worldBlockComputeLedger, Method: http.MethodPost, PathPrefix: "/v1/infer/authorize", Status: http.StatusServiceUnavailable, Count: 1,
	}
}

// What a chaos run puts on a direct call where the case counts the broker's signatures, one for each call: on an odd
// seed the answer to its settlement is lost, and it must be charged once, on an even one its authorization is refused
// before the broker sees it. An authorization whose answer is lost is signed twice.
func (self *userVariantRun) directCallFault() sidecart3.T3ApiFault {
	if self.Seed%2 == 1 {
		return userLostBrokerAnswer(1, "/v1/infer/settle")
	}
	return userRefusedAuthorization()
}

//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What tells a search's requests to evs from those a device makes of its own beside it.

package sidecare2e

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

// The route that lists a device's leases on a repo.
const userFindListingPath = "/evs/v1/subscriptions"

// A case's measurements that a device's own pass fell beside. Once an hour from a random moment on, and once more after a
// start or a notice it lost, a device reads every repo it follows afresh (DESIGN 11.10's gap row). It lists its leases on
// each of them before it reads, which nothing else asks for, so a listing tells that a pass began.
type userFindPasses struct {
	devices map[string]bool
}

// The devices that began a pass between two counts of their listings: what those asked says nothing of the case's own
// act, which has to be done again, and what every other device asked does. A device that passes beside the act a second
// time has it from the act and not from its hour, which is the error.
func (self *userFindPasses) between(before map[string]int, after map[string]int) (map[string]bool, error) {
	fell := map[string]bool{}
	for device, count := range after {
		if count == before[device] {
			continue
		}
		if self.devices[device] {
			return nil, fmt.Errorf("the %s read every repo it follows beside it again, which it does of its own once an hour", device)
		}
		fell[device] = true
	}
	if self.devices == nil {
		self.devices = map[string]bool{}
	}
	for device := range fell {
		self.devices[device] = true
	}
	return fell, nil
}

// The listings among a device's calls at the front.
func userFindListings(calls []userVariantCall) int {
	count := 0
	for _, call := range calls {
		if call.Method == http.MethodGet && call.Path == userFindListingPath {
			count += 1
		}
	}
	return count
}

// The listings a world's own capture saw, which does not tell its devices apart.
func userFindLoggedListings(requests []string) map[string]int {
	count := 0
	for _, request := range requests {
		if strings.Contains(request, " "+http.MethodGet+" "+userFindListingPath+"?") {
			count += 1
		}
	}
	return map[string]int{"device": count}
}

// A pass excuses the device it is of, once, and nothing else: no lease that a device takes or gives back, no other
// device, and no pass that comes with every search.
func TestUserFindOwnPassIsToldFromASearch(t *testing.T) {
	repoPath := "/evs/v1/repos/" + sidecar.EvsKeyId(sidecar.NewId())
	lease := userVariantCall{Method: http.MethodPost, Path: userFindListingPath}
	calls := []userVariantCall{lease, {Method: http.MethodPost, Path: repoPath + "/read"}, {Method: http.MethodGet, Path: repoPath + "/refs"}, {Method: http.MethodDelete, Path: userFindListingPath}}
	if count := userFindListings(calls); count != 0 {
		t.Fatalf("a device's leases and reads count as %d listings", count)
	}
	calls = append(calls, userVariantCall{Method: http.MethodGet, Path: userFindListingPath})
	if count := userFindListings(calls); count != 1 {
		t.Fatalf("a pass over one repo counts as %d listings", count)
	}
	logged := []string{"evs1 POST /evs/v1/subscriptions 20", "evs1 GET " + repoPath + "/refs 0", "evs1 GET /evs/v1/subscriptions?repo_id=00 0"}
	if count := userFindLoggedListings(logged)["device"]; count != 1 {
		t.Fatalf("a logged pass over one repo counts as %d listings", count)
	}

	passes := &userFindPasses{}
	steps := []struct {
		attic  int
		laptop int
		fell   []string
		again  bool
	}{
		{attic: 4, laptop: 0},
		{attic: 8, laptop: 0, fell: []string{"attic"}},
		{attic: 8, laptop: 0},
		{attic: 8, laptop: 3, fell: []string{userVariantLaptop}},
		{attic: 12, laptop: 3, again: true},
	}
	before := map[string]int{"attic": 4, userVariantLaptop: 0}
	for index, step := range steps {
		after := map[string]int{"attic": step.attic, userVariantLaptop: step.laptop}
		fell, err := passes.between(before, after)
		if again := err != nil; again != step.again {
			t.Fatalf("measurement %d ends with %v", index, err)
		}
		devices := []string{}
		for device := range fell {
			devices = append(devices, device)
		}
		if !slices.Equal(devices, append([]string{}, step.fell...)) {
			t.Fatalf("measurement %d excuses %q, not %q", index, devices, step.fell)
		}
		before = after
	}
}

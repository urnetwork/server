//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The shared close of the FIND cases on Dana's devices (INTEGRATION.md 10.3): what her devices showed, the files each
// case wrote and their versions, what they drew and every statement of her network's log.

package sidecare2e

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

const (
	// The app on Dana's laptop, beside the laptop's own `ur` daemon.
	userFindDeskName = "the laptop's app"
	// The phone in acme, FIND-2's team.
	userFindSamDevice = "Sam's phone"
)

// What a FIND case left behind, for its close.
type userFindClose struct {
	// the repos whose files the close reads back, each file with every version the case wrote
	repos []*userFindRepo
	// devices beyond the ones every FIND case has
	natives []*userVariantNative
	// the least each meter drew beyond the files' bytes
	draws map[string]int64
	// the network's log, as caseNetwork.statements says
	statements []string
	// a device's search went to an indexer, over a stream the relay carried
	reached bool
	// networks beside Dana's own
	others []*caseNetwork
}

// Tells the case's close what a device showed.
func showUserFind(device string, what string, text string) {
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Screens().Showed(device, what, text)
	}
}

// Holds the case's close to what it left behind. Call it last, while every device is open.
func (self *userFindWorld) finish(ctx context.Context, t testing.TB, closing *caseClose, left *userFindClose) {
	t.Helper()
	devices := map[sidecar.Id]string{
		self.phone.core.Identity().SidecarId: self.phone.device, self.desk.core.Identity().SidecarId: self.desk.device,
	}
	if self.Owner != nil {
		devices[self.Owner.Sidecar().Identity().SidecarId] = userStore1Owner
	}
	for _, native := range append([]*userVariantNative{self.Laptop, self.Nas}, left.natives...) {
		if native != nil {
			devices[native.Binding.SidecarId] = native.Name
		}
	}
	files := []*caseRepoFile{}
	for _, repo := range left.repos {
		for _, path := range slices.Sorted(maps.Keys(repo.written)) {
			files = append(files, &caseRepoFile{repo: self.phone.core.EvsClient().Repo(repo.id), path: path, versions: repo.written[path]})
		}
	}
	// each app makes its member's agents repo and its agent's own in the background, while the case makes others
	statements, anywhere := []string{}, []string{}
	for _, statement := range left.statements {
		switch kind, _, _ := strings.Cut(statement, " by "); kind {
		case "repo_create(agents)", "repo_create(agent)":
			anywhere = append(anywhere, statement)
		default:
			statements = append(statements, statement)
		}
	}
	closing.expect(append([]*caseNetwork{{
		network: self.Network, client: self.phone.core.ConfigFollower().Client(), community: self.Settings.Variant == userVariantStore,
		deviceNames: devices, files: files, draws: left.draws, statements: statements, anywhere: anywhere, reached: left.reached,
	}}, left.others...)...)
	closing.finish(ctx, t)
}

// The log of Dana's network as every FIND case leaves it: her devices, the phone's mail key among them where she reads
// mail there, an agent on each app, then each repo her phone made and shared with her.
func (self *userFindWorld) statements(repos ...string) []string {
	admitted, statements := "sidecar_admit by "+userStore1Owner, []string{}
	if self.Settings.Variant == userVariantStore {
		// her NAS began the network, and says that it holds the store
		admitted = "sidecar_admit by nas"
		statements = append(statements, "indexer_set by nas")
	}
	statements = append(statements, admitted, admitted)
	if slices.Contains(self.Settings.PhoneComponents, sdk.SidecarComponentMail) {
		statements = append(statements, "key_register by phone")
	}
	statements = append(statements, admitted,
		"repo_create(agents) by "+userFindDeskName, "repo_create(agent) by "+userFindDeskName, "repo_create(agent) by phone")
	for range repos {
		statements = append(statements, "repo_create by phone", "repo_grant by phone")
	}
	return statements
}

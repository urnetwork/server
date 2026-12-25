//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The shared close (INTEGRATION.md 10.3) of PAY-1 to PAY-4 and the cases beside them that move compute credit. A case
// says what came into each network's wallet, what went back and what its work cost, and the close holds the ledger's
// own tables to it once the broker has stopped, the signed log to the devices and the note, and what the person's
// `ur compute status` says at the end to the balance those come to.
package sidecare2e

import (
	"context"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server/sidecart3"
)

// The first thing a PAY case of the Stripe fixture makes, once its run is read: only the fixture's child has a world to
// close, so its parent gets nil.
func newPayStripeClose(t *testing.T, caseId string) *caseClose {
	t.Helper()
	return newTierWholeClose(t, caseId, true)
}

// The same for a case whose child runs against the budget broker's private host (runUserPayLedger).
func newPayBudgetClose(t *testing.T, caseId string) *caseClose {
	t.Helper()
	if os.Getenv(computeBudgetChildEnv) != strconv.Itoa(os.Getppid()) {
		return nil
	}
	return newCaseCloseFor(t, &tierCloseChildReporter{T: t}, caseId, nil)
}

// One network's wallet as its case leaves it, in nano-USD.
type payWallet struct {
	network *WorldNetwork
	// what its lots hold, one that a store or a failed invoice reversed excepted, and what of them went back to the
	// buyer's card or lapsed
	credited  int64
	givenBack int64
	// what its work cost, by the kind of its charges
	kindSpent map[computemodel.ComputeChargeKind]int64
	// what its people wrote in its store, the case's private note among it
	files []*caseRepoFile
	// what it drew on its transfer balance beside its files, by meter, at least
	draws map[string]int64
	// its signed log, a statement that names no device by the laptop, the network's first
	statements []string
	// why its log holds nothing beyond its first device, in place of statements
	unwritten string
	// a device that is no fixture's, by the name the close uses
	others map[sidecar.Id]string
	// what `ur compute status` says on the laptop beside the balance
	says []string
	// how the laptop's status is read where the case has a daemon of its own there; nil for one the close starts
	status func(ctx context.Context) (string, error)
}

// What is left of what was credited.
func (self *payWallet) balance() int64 {
	balance := self.credited - self.givenBack
	for _, spent := range self.kindSpent {
		balance -= spent
	}
	return balance
}

// A network's devices by the names the close uses: its first is the laptop, any other keeps its own.
func payDeviceNames(network *sidecart3.T3Network) map[sidecar.Id]string {
	names := map[sidecar.Id]string{}
	for index, device := range network.Devices() {
		names[device.Sidecar().Identity().SidecarId] = device.Name
		if index == 0 {
			names[device.Sidecar().Identity().SidecarId] = "laptop"
		}
	}
	return names
}

// Tells the close what each wallet came to: its compute ledger, its devices, files and log, and what its laptop says.
func (self *caseClose) expectWallets(ctx context.Context, t testing.TB, wallets ...*payWallet) {
	t.Helper()
	networks, stores := []*sidecart3.T3Network{}, []*caseNetwork{}
	for _, wallet := range wallets {
		networks = append(networks, wallet.network.T3Network)
	}
	ledger := self.computeLedger(networks...)
	for _, wallet := range wallets {
		name := wallet.network.Name
		ledger.Moves("credits "+name, name, wallet.credited)
		ledger.Moves("given back "+name, name, -wallet.givenBack)
		for kind, spent := range wallet.kindSpent {
			ledger.Moves(kind.String()+" "+name, name, -spent)
		}
		laptop := wallet.network.Devices()[0]
		statements := []string{}
		for _, statement := range wallet.statements {
			if !strings.Contains(statement, " by ") {
				statement += " by laptop"
			}
			statements = append(statements, statement)
		}
		deviceNames := payDeviceNames(wallet.network.T3Network)
		maps.Copy(deviceNames, wallet.others)
		stores = append(stores, &caseNetwork{
			network: wallet.network.T3Network, client: laptop.Follower().Client(), files: wallet.files, draws: wallet.draws,
			deviceNames: deviceNames, statements: statements, unwritten: wallet.unwritten,
		})
		const status = "ur compute status"
		device, read := name+"'s laptop", wallet.status
		if read == nil {
			terminal := openTierLaptop(ctx, t, laptop)
			read = func(ctx context.Context) (string, error) { return terminal.ur(ctx, "compute", "status") }
		}
		self.Screens().Reads(device, status, read)
		self.Screens().Says(device, status, append([]string{"balance    " + sidecar.ComputeMoneyText(wallet.balance()) + ", holds left out ($0.00 held"}, wallet.says...)...)
	}
	self.expect(stores...)
}

// One buyer whose only file is the case's note, with the kinds of work it paid for.
func paySoloWallet(network *WorldNetwork, note *caseRepoFile, credited int64, givenBack int64, kindSpent map[computemodel.ComputeChargeKind]int64) *payWallet {
	return &payWallet{
		network: network, credited: credited, givenBack: givenBack, kindSpent: kindSpent,
		files: []*caseRepoFile{note}, statements: []string{"repo_create", "repo_grant"},
	}
}

const payWordsKind = "words of a paid call"

// Plants what the case's people asked and what they were answered, for the scan the close makes once everything has
// stopped too.
func (self *caseClose) plantPayWords(texts ...string) {
	capture := self.currentCapture()
	for _, text := range texts {
		self.Plant(capture, payWordsKind, text)
	}
	self.settings.Privacy.UnshownKindReasons[payWordsKind] = "the case's own steps hold the caller to each answer, and its close prints the wallet alone"
}

// Ends a case that spent one network's credits: writes the private note last, since the case counts what its network
// holds until then, and closes with nothing held, given back or left out. The log holds the admission of each device
// after the first, then statements, then the note's own.
func (self *caseClose) finishPayWallet(ctx context.Context, t testing.TB, network *WorldNetwork, credited int64, kindSpent map[computemodel.ComputeChargeKind]int64,
	statements ...string,
) {
	t.Helper()
	wallet := paySoloWallet(network, self.tierNote(ctx, t, network), credited, 0, kindSpent)
	wallet.statements = slices.Concat(slices.Repeat([]string{"sidecar_admit"}, len(network.Devices())-1), statements, wallet.statements)
	self.expectWallets(ctx, t, wallet)
	self.finish(ctx, t)
}

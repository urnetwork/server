//go:build (darwin || linux) && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-12 runs a real receiving device and its search daemon inside FakeEnclaveProvider.
// The archive is seeded as signed index shards. New messages use the private world's
// SMTP receiver and EVS. The requesting device uses the mobile settings and a separate
// admission. The provider, the server and the indexer share one process: tierMemory says what of it counts.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/mxedgeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The release workload with five years of mail and the full burst.
func TestE2eTier12(t *testing.T) {
	runTierIndexer(t, 5*365, 100, 24, nil)
}

// A short archive with the same five distinct mailbox grants and full burst.
func TestE2eTierIndexerPath(t *testing.T) {
	runTierIndexer(t, 2, 100, 1, nil)
}

// The most memory the indexer held, counted as the smallest enclave would have to hold it (DESIGN-COMPUTE §48.14):
//
//   - everything resident in this process but the pages of its own program file: heap, stacks, the runtime's own and any
//     file the product maps. The private servers and the devices share the process, so theirs counts as the indexer's;
//   - the whole `ur` program of the run, for that is what an enclave runs, whether or not its pages were all needed. It
//     lacks only what the tag ur_enclave adds, far less than the optimization that most runs build it without.
//
// The pages of the test program don't count: it holds all our servers and tests, grows with them, and no enclave has it.
// macOS doesn't tell the two apart, so there the whole process counts, test program included.
type tierMemory struct {
	// the size of `ur`
	program int64
	// the resident pages of the test program at the last look
	own int64
	// the most that was resident beyond the test program, and with it
	peak, resident int64
	err            error
	end            func()
}

// Counts from here on, without what the schedule's earlier tests in the same process held.
func startTierMemory(t *testing.T) *tierMemory {
	t.Helper()
	debug.FreeOSMemory()
	memory := &tierMemory{end: func() {}}
	if runtime.GOOS != "linux" {
		return memory
	}
	ur, err := os.Stat(os.Getenv("UR_S5_NATIVE_BINARY"))
	if err != nil {
		t.Fatalf("UR_S5_NATIVE_BINARY names no ur, whose size counts: %v", err)
	}
	memory.program = ur.Size()
	if err := memory.look(); err != nil {
		t.Fatal(err)
	}
	memory.peak, memory.resident = 0, 0
	ending, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		for memory.err == nil {
			select {
			case <-ending:
				memory.err = memory.look()
				return
			case <-time.After(time.Second):
				memory.err = memory.look()
			}
		}
	}()
	memory.end = sync.OnceFunc(func() {
		close(ending)
		<-ended
	})
	t.Cleanup(memory.end)
	return memory
}

// Takes the kernel's own peak since the last look, so a short one between two looks counts too, and starts it over.
// Pages of the test program come in as they are first used: the fewer of the two looks are left out, never too many.
func (self *tierMemory) look() error {
	own, err := tierProgramPages()
	if err != nil {
		return err
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return err
	}
	_, line, _ := strings.Cut(string(status), "\nVmHWM:")
	var kib int64
	if _, err := fmt.Sscan(line, &kib); err != nil {
		return fmt.Errorf("the process's memory peak: %w", err)
	}
	if err := os.WriteFile("/proc/self/clear_refs", []byte("5"), 0o200); err != nil {
		return fmt.Errorf("start the process's memory peak over: %w", err)
	}
	self.resident = max(self.resident, kib<<10)
	self.peak = max(self.peak, kib<<10-min(self.own, own))
	self.own = own
	return nil
}

// Ends the count and returns it in bytes.
func (self *tierMemory) held(t testing.TB) int64 {
	t.Helper()
	self.end()
	if self.err != nil {
		t.Fatal(self.err)
	}
	if runtime.GOOS != "linux" {
		var usage syscall.Rusage
		if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
			t.Fatal(err)
		}
		self.peak, self.resident = usage.Maxrss, usage.Maxrss
	}
	if self.peak <= 0 {
		t.Fatalf("no memory peak was read: %d bytes", self.peak)
	}
	return self.peak + self.program
}

// The resident pages of this process's program file, without the copies of those it wrote to, which are its own memory.
func tierProgramPages() (int64, error) {
	program, err := os.Readlink("/proc/self/exe")
	if err != nil {
		return 0, err
	}
	mappings, err := os.Open("/proc/self/smaps")
	if err != nil {
		return 0, err
	}
	defer mappings.Close()
	var pages int64
	found, ours := false, false
	for lines := bufio.NewScanner(mappings); lines.Scan(); {
		name, value, _ := strings.Cut(lines.Text(), " ")
		if !strings.HasSuffix(name, ":") {
			// the head of a mapping, which ends in its file; the kernel counts the pages of each as it is read
			ours = strings.HasSuffix(value, " "+program)
			if found && !ours {
				break
			}
			found = found || ours
			continue
		}
		if ours && (name == "Rss:" || name == "Anonymous:") {
			var kib int64
			if _, err := fmt.Sscan(value, &kib); err != nil {
				return 0, fmt.Errorf("%s of %s: %w", name, program, err)
			}
			if name == "Anonymous:" {
				kib = -kib
			}
			pages += kib << 10
		}
	}
	if pages <= 0 {
		return 0, fmt.Errorf("%s has %d bytes resident", program, pages)
	}
	return pages, nil
}

// A received message and its deadline on the wall clock.
type tierIndexerMessage struct {
	subject   string
	repo      sidecar.Id
	delivered time.Time
}

// Each run owns its private stores, fixture clock and device identities. between runs after the burst is searchable (0)
// and after the last hourly message is (1).
func runTierIndexer(t *testing.T, days, burst, hours int, between func(t testing.TB, world *World, checkpoint int)) {
	if between == nil {
		between = func(testing.TB, *World, int) {}
	}
	memory := startTierMemory(t)
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)
	// Go's soft limit is the one ur sets for itself on cpu-1 (sidecar.SetEnclaveGoMemoryLimit), whose 2 GiB
	// bootTierIndexer holds the shape to. As in ur there, the search cache is in the process's own memory.
	previousLimit := debug.SetMemoryLimit(-1)
	limit := sidecar.DefaultEnclaveSettings().Memory.GoLimitByteCount(2 << 30)
	if limit <= 0 {
		t.Fatal("ur sets no limit for Go's memory on cpu-1")
	}
	debug.SetMemoryLimit(min(previousLimit, limit))
	defer debug.SetMemoryLimit(previousLimit)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultMailConcurrencySettings()
		settings.NetworkCount = 1
		settings.ClientsPerNetwork = 3
		settings.CaseTimeout = time.Hour
		settings.Aliases = []string{"inbox"}
		settings.Groups = []string{"studio", "school", "orders", "news"}
		local := DefaultWorldSettings()
		local.NetworkCount = settings.NetworkCount
		local.ClientsPerNetwork = settings.ClientsPerNetwork
		local.Hosts.CaseTimeout = settings.CaseTimeout
		local.T3 = sidecart3.DefaultT3WorldSettings()
		world := NewWorld(t, local)
		defer world.Close()
		ctx, cancel := context.WithTimeout(t.Context(), settings.CaseTimeout)
		defer cancel()
		// Pro before the owner anchors its log, which our servers hold (T3Network.HoldLog).
		account, err := world.T3().AddNetwork(ctx, "acme")
		if err != nil {
			t.Fatal(err)
		}
		if err := worldAgeNetwork(ctx, account.NetworkId, settings.NetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, &WorldNetwork{T3Network: account}, true, nil); err != nil {
			t.Fatal(err)
		}
		network, err := world.addNetworkDevices(ctx, account, settings.ClientsPerNetwork, func(name string, settings *sidecar.SidecarSettings) {
			if name == "acme-2" {
				settings.Search.RemoteServe = true
				settings.Search.CacheByteCount = (10 << 30) / 4
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), worldAclPolicy(append(tierStartingGrants(), settings.AclGrants...)...)); err != nil {
			t.Fatal(err)
		}
		for _, client := range network.Clients {
			evs, err := client.EvsClient()
			if err != nil {
				t.Fatal(err)
			}
			if err := client.Sidecar().BindSearchWrites(evs); err != nil {
				t.Fatal(err)
			}
		}
		clock := sidecartest.NewFakeClock(time.Now().UTC())
		provider, vm, mail := bootTierIndexer(ctx, t, clock, world, settings, network)
		defer provider.Close()
		if len(mail.Mailboxes) != 5 || mail.Receiver.Name != "acme-2" {
			t.Fatalf("got %d mailboxes and receiver %s", len(mail.Mailboxes), mail.Receiver.Name)
		}
		seedTierIndexer(ctx, t, mail, days)
		connectTierArchives(ctx, t, world, mail, settings)
		stop := hostTierIndexer(ctx, t, network, mail.Receiver)
		defer stop()
		indexer := mail.Receiver.Sidecar()
		cached := syncTierIndexer(ctx, t, indexer, mail)
		if days == 5*365 && (cached < 550_000_000 || 830_000_000 < cached) {
			t.Fatalf("TIER-12 expects 550 to 830 MB of signed index shards, got %d bytes", cached)
		}
		if cached >= (10<<30)/4 {
			t.Fatalf("archive of %d bytes exceeds cpu-1 cache", cached)
		}
		t.Logf("indexed %d historical messages in five mailboxes, %d archive bytes", days*100*5, cached)
		phone, closePhone := addTierIndexerPhone(ctx, t, world, network)
		defer closePhone()
		closeTierLaptops(t, network, mail.Receiver)
		messages := sendTierBurst(ctx, t, world, mail, settings, burst)
		late := waitTierSearch(ctx, t, mail, messages)
		between(t, world, 0)
		// The sender's clock supplies a day of hourly traffic. Service readiness,
		// SMTP latency and all search deadlines are measured on the wall clock.
		if advance := time.Since(clock.Now()); advance > 0 {
			clock.Advance(advance)
		}
		for hour := 0; hour < hours; hour++ {
			clock.Advance(time.Hour)
			message, err := sendTierMessage(ctx, world, mail, settings, burst+hour, clock.Now(), false)
			if err != nil {
				t.Fatalf("hour %d: %v", hour+1, err)
			}
			late = max(late, waitTierSearch(ctx, t, mail, []*tierIndexerMessage{message}))
			messages = append(messages, message)
			t.Logf("hour %d searchable, longest %v", hour+1, late)
		}
		awaitTierMailboxes(ctx, t, "Cleo's phone", openTierIndexerPhone(t, phone, mail.Receiver), mail, settings)
		between(t, world, 1)
		requireTierRemote(ctx, t, phone, mail.Receiver, messages[0])
		current, err := provider.VmStatus(ctx, vm.VmId)
		if err != nil || current.State != computeservice.ComputeVmRunning {
			t.Fatalf("indexer lost its VM: %+v, %v", current, err)
		}
		held := memory.held(t)
		t.Logf("TIER-12 days=%d burst=%d hourly=%d searchable=%d longest=%v memory=%d: at most %d beyond the test's own program, and ur's %d (peak RSS with the test's program %d)",
			days, burst, hours, len(messages), late, held, memory.peak, memory.program, memory.resident)
		if held*5 >= 8<<30 {
			t.Fatalf("cpu-1 requires the indexer's memory below 1.6 GiB, measured %d bytes", held)
		}
	})
}

// The rules a personal network starts with (acl_implicit.hujson), which a saved policy replaces. The second lets each of
// the member's devices file a group's mail, not only the one that made the group.
func tierStartingGrants() []string {
	return []string{
		`{"src": ["autogroup:member", "autogroup:untagged"], "dst": ["*"], "allow": ["*"]}`,
		`{"src": ["autogroup:member"], "dst": ["evs:*"], "allow": ["write", "admin"]}`,
	}
}

// The provider's boot callback starts the actual mail service for the named indexer.
func bootTierIndexer(ctx context.Context, t testing.TB, clock *sidecartest.FakeClock, world *World, settings *mailConcurrencySettings, network *WorldNetwork) (*computetest.FakeEnclaveProvider, *computeservice.ComputeVm, *mailNetwork) {
	t.Helper()
	tee, err := computetest.NewFakeTeeEvidence(&computetest.FakeTeeEvidenceArgs{Seed: "tier fit", Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tee.Close)
	type bootResult struct {
		mail *mailNetwork
		err  error
	}
	booted := make(chan bootResult, 1)
	var bootstrap []byte
	provider, err := computetest.NewFakeEnclaveProvider(&computetest.FakeEnclaveProviderArgs{
		Tee: tee, Clock: clock, Seed: "tier fit",
		Boot: func(guestCtx context.Context, guest *computetest.FakeEnclaveGuest) error {
			if !bytes.Equal(guest.Bootstrap(), bootstrap) {
				booted <- bootResult{err: computetest.ErrFakeEnclaveBootRefused}
				return computetest.ErrFakeEnclaveBootRefused
			}
			setup, cancel := context.WithTimeout(guestCtx, settings.PhaseTimeout)
			mail, err := setUpMailNetwork(setup, world, settings, network)
			cancel()
			booted <- bootResult{mail: mail, err: err}
			if err != nil {
				return err
			}
			<-guestCtx.Done()
			return guestCtx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	small := sidecar.EnclaveIndexerShapeFor(nil, 5)
	large := sidecar.EnclaveIndexerShapeFor(nil, 8)
	if small.StepUp || small.ShapeId != "cpu-1" || !large.StepUp || large.ShapeId != "cpu-2s" {
		t.Fatalf("wrong indexer choices: %+v and %+v", small, large)
	}
	catalog, err := provider.Catalog(ctx)
	if err != nil || catalog.GammaNanoUsd != model.ComputeCreditNanoUsd {
		t.Fatalf("indexer catalog: %v", err)
	}
	ledger := model.DefaultComputeLedgerSettings()
	price := func(id string, cpu, gib int64) int64 {
		t.Helper()
		for _, shape := range catalog.Shapes {
			if shape.ShapeId != id {
				continue
			}
			if shape.VcpuCount != cpu || shape.MemoryByteCount != gib<<30 || shape.DiskByteCount != 10<<30 {
				t.Fatalf("bad resources: %+v", shape)
			}
			hour, err := model.ComputeRetailPrice(ledger, model.ComputePriceClassHour, shape.HourNanoGamma)
			if err != nil {
				t.Fatal(err)
			}
			return hour * int64(ledger.TierEnclaveMonthTime/time.Hour)
		}
		t.Fatalf("missing %s", id)
		return 0
	}
	base, upgrade := price(small.ShapeId, 1, 2), price(large.ShapeId, 2, 4)
	if base != 4_380_000_000 || upgrade != 8_760_000_000 || upgrade-base > ledger.TierPlans[0].ComputeCredits*model.ComputeCreditNanoUsd {
		t.Fatalf("month prices %d and %d do not fit the allowance", base, upgrade)
	}
	t.Logf("indexer quote cpu-1=%d, eight mailboxes cpu-2s=%d, from allowance=%d nano-USD", base, upgrade, upgrade-base)
	const version = "computetest-1"
	root := provider.Image(version).PayloadRootSha256()
	id := sidecar.NewId()
	bootstrap, err = sidecar.NewEnclaveBootstrap(&sidecar.EnclaveBootstrapArgs{
		EnclaveId: id, Incarnation: 1, NetworkId: sidecar.Id(network.NetworkId),
		Role: protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, ImageVersion: version, PayloadRootSha256: root[:],
		BrokerUrl: "https://broker.example", SidecarId: network.Clients[2].Sidecar().Identity().SidecarId,
	}, sidecar.DefaultEnclaveFormatSettings())
	if err != nil {
		t.Fatal(err)
	}
	digest := sidecar.EnclaveBootstrapSha256(bootstrap)
	token := sha256.Sum256(id.Bytes())
	vm, err := provider.CreateVm(ctx, &computeservice.ComputeVmSpec{
		ShapeId: small.ShapeId, EnclaveId: id, Incarnation: 1, ImageVersion: version,
		Bootstrap: bootstrap, BootstrapSha256: digest[:], VmToken: token[:],
	})
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(provider.Settings().BootDelay)
	select {
	case result := <-booted:
		if result.err != nil {
			t.Fatal(result.err)
		}
		return provider, vm, result.mail
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil, nil, nil
	}
}

// The historical archive ends before the two active windows. Each of its five
// signed refs has one hundred paths a day with realistic MIME header fields.
func seedTierIndexer(ctx context.Context, t testing.TB, mail *mailNetwork, days int) {
	t.Helper()
	writer, err := mail.Reader.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	end := time.Now().UTC().Truncate(24 * time.Hour).Add(-90 * 24 * time.Hour)
	start := end.Add(-time.Duration(days) * 24 * time.Hour)
	for _, box := range mail.Mailboxes {
		batches := make([]*sidecar.SearchTestMailBatch, 0, 4*days)
		for day := range days {
			for section := range 4 {
				at := start.Add(time.Duration(4*day+section) * 6 * time.Hour)
				// Vary real body terms and headers. Repeating one short note across
				// every archive collapses postings and misses the §48.14 size.
				digest := func(name string) [32]byte {
					return sha256.Sum256([]byte(fmt.Sprintf("%s/%d/%d/%s", box.Name, day, section, name)))
				}
				message := fmt.Sprintf("From: Acme Regional Dispatch and Workshop Coordination Team <depot-%d@logistics.example.test>\r\n"+
					"To: Acme Project Office <%s>\r\n"+
					"Cc: Workshop coordinators <workshops@example.test>, Dispatch desk <dispatch@example.test>\r\n"+
					"Subject: Project day %d shift %d, delivery schedule for the regional workshop and revised warehouse dispatch instructions\r\n"+
					"Date: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n"+
					"The updated schedule lists the next workshop, warehouse departure and arrival times. "+
					"Please confirm the new delivery times with each driver before the next shift.\r\n"+
					"Checksums for the updated files\r\nSchedule %x\r\nManifest %x\r\nRoutes %x\r\n",
					section, box.Addresses[0], day, section, at.Format(time.RFC1123Z), digest("schedule"), digest("manifest"), digest("routes"))
				batches = append(batches, &sidecar.SearchTestMailBatch{
					First: at, Interval: 24 * time.Hour / 100, Count: 25, Message: []byte(message),
				})
			}
		}
		if err := sidecar.WriteSearchTestEvsMailArchive(ctx, writer.Repo(box.RepoId), sidecar.SearchTestBucketStartDay(end), batches); err != nil {
			t.Fatalf("sign %s archive: %v", box.Name, err)
		}
		t.Logf("signed %d historical rows on %s", len(batches)*25, box.Name)
	}
}

// The subject of the setup message to the mailbox at index.
func tierSetupSubject(index int) string {
	return fmt.Sprintf("Mailbox setup %04d", 1000+index)
}

// Mail search can include a group only through the member's r/ references.
// Deliver a separate setup message to each mailbox and wait for the receiving
// member's joined view before measuring the burst.
func connectTierArchives(ctx context.Context, t testing.TB, world *World, mail *mailNetwork, settings *mailConcurrencySettings) {
	t.Helper()
	for i := range mail.Mailboxes {
		if _, err := sendTierMessage(ctx, world, mail, settings, 1000+i, time.Now(), true); err != nil {
			t.Fatalf("setup message for %s: %v", mail.Mailboxes[i].Name, err)
		}
	}
	awaitTierMailboxes(ctx, t, "the receiving member", mail.ReceiverMail, mail, settings)
}

// Waits until client lists the setup message of every mailbox.
func awaitTierMailboxes(ctx context.Context, t testing.TB, who string, client *sidecar.MailClient, mail *mailNetwork, settings *mailConcurrencySettings) {
	t.Helper()
	waiting := make(map[sidecar.Id]string)
	for i, box := range mail.Mailboxes {
		waiting[box.RepoId] = tierSetupSubject(i)
	}
	window, cancel := context.WithTimeout(ctx, settings.PhaseTimeout)
	defer cancel()
	for {
		entries, err := mailListAll(window, client, settings.ListPageCount)
		if err == nil {
			for _, entry := range entries {
				if expected, ok := waiting[entry.RepoId]; ok && entry.Entry.GetSubject() == expected && !entry.Waiting {
					delete(waiting, entry.RepoId)
				}
			}
		}
		if len(waiting) == 0 {
			t.Logf("%s joined all five mailboxes", who)
			return
		}
		select {
		case <-window.Done():
			t.Fatalf("%d mailboxes missing from the joined view of %s: %v", len(waiting), who, err)
		case <-time.After(time.Second):
		}
	}
}

// The receiver signs both services into the network configuration. The installed
// daemon answers remote requests from the same cached snapshots it searches locally.
func hostTierIndexer(ctx context.Context, t testing.TB, network *WorldNetwork, device *sidecart3.T3Device) func() {
	t.Helper()
	running := device.Sidecar()
	running.BindMemberSearch(ctx, device.EvsClient)
	running.SetSearchConditions(true, true, false)
	running.SetSearchForeground(true)
	directory, err := os.MkdirTemp("", "tier-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	settings := sidecar.DefaultSidecarSettings()
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: "tier", StateDirectory: directory, SocketPath: filepath.Join(directory, "s"), Home: directory,
		Local: settings.LocalSettings, Version: sidecar.Version,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	closeDaemon := sync.OnceFunc(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close indexer: %v", err)
		}
	})
	t.Cleanup(closeDaemon)
	networkId := sidecar.Id(network.NetworkId)
	if err := daemon.AddSidecar(networkId, running); err != nil {
		t.Fatal(err)
	}
	budget, err := sidecar.NewSidecarRemoteBudget(settings.Search, nil)
	if err != nil {
		t.Fatal(err)
	}
	remove, err := daemon.HostRemoteSearch(networkId, budget)
	if err != nil {
		t.Fatal(err)
	}
	services := []protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_MAIL, protocol.IndexerService_INDEXER_SERVICE_SEARCH}
	if err := running.DesignateIndexer(ctx, protocol.IndexerScope_INDEXER_SCOPE_MEMBER, services, false,
		device.Follower().CurrentConfigKey, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("designate indexer: %v", err)
	}
	config := device.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if err := network.Sync(ctx, config.Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	return func() {
		remove()
		closeDaemon()
	}
}

// All five archives must actually be held by the service before the burst.
func syncTierIndexer(ctx context.Context, t testing.TB, indexer *sidecar.Sidecar, mail *mailNetwork) int64 {
	t.Helper()
	ready, cancel := context.WithTimeout(ctx, 25*time.Minute)
	defer cancel()
	var nextReport time.Time
	for {
		if err := indexer.RunSearchBackgroundSync(ready); err != nil {
			t.Fatal(err)
		}
		// The large cold download can outlast mail's thirty-second flag view.
		// Open a local mail search to refresh the authenticated mailbox set
		// before reading coverage. Each setup message must also be searchable.
		setupHits := readTierSearch(ready, t, mail.ReceiverMail, "Mailbox setup")
		found := make(map[sidecar.Id]bool)
		for _, hit := range setupHits {
			if hit.By == "" && strings.HasPrefix(tierSearchSubject(hit), "Mailbox setup ") {
				found[hit.Repo] = true
			}
		}
		var bytes int64
		complete := 0
		for _, box := range mail.Mailboxes {
			status, err := indexer.GetSearchStatus(&box.RepoId)
			if err != nil {
				t.Fatalf("archive status for %s: %v", box.Name, err)
			}
			if !time.Now().Before(nextReport) {
				t.Logf("archive status on %s: %+v", box.Name, status)
			}
			if found[box.RepoId] && status != nil && status.IndexOn && status.AllCachedByteCount > 0 && status.AllMissingByteCount == 0 {
				complete++
				bytes += status.AllCachedByteCount
			}
		}
		if !time.Now().Before(nextReport) {
			nextReport = time.Now().Add(time.Minute)
		}
		if complete == len(mail.Mailboxes) {
			return bytes
		}
		select {
		case <-ready.Done():
			t.Fatalf("only %d of %d mailbox archives were held", complete, len(mail.Mailboxes))
		case <-time.After(time.Second):
		}
	}
}

// The phone-side native core has a fresh enrollment and uses the production
// remote requester. No public SDK endpoints or public DNS are involved. Its
// app is closed until openTierIndexerPhone, so it files none of the mail.
func addTierIndexerPhone(ctx context.Context, t testing.TB, world *World, network *WorldNetwork) (*sidecar.Sidecar, func()) {
	t.Helper()
	window, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	authKey, err := network.OwnerAuthKey(window, 5*time.Minute, 1)
	if err != nil {
		t.Fatal(err)
	}
	settings := sidecar.DefaultSidecarSettings()
	sidecar.ApplyMobileSidecarSearchSettings(settings.Search)
	stack := world.T3()
	device, err := sidecart3.StartT3Sidecar(ctx, stack.Net(), "cleo", stack.Api(), stack.Exchange(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(device.Close)
	if err := device.EnrollOnline(window, &sidecar.SidecarEnrollCredential{AuthKey: authKey}); err != nil {
		t.Fatal(err)
	}
	phone := device.Sidecar()
	owner := network.Owner().Sidecar()
	anchor, err := owner.Anchor()
	if err != nil {
		t.Fatal(err)
	}
	if err := phone.TrustFirstUse(anchor.GenesisSha256); err != nil {
		t.Fatal(err)
	}
	replica, err := phone.OpenMemberReplica(ctx)
	if err != nil {
		t.Fatal(err)
	}
	identity := phone.Identity()
	approval, err := owner.OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: identity.SidecarId, MemberId: network.MemberId(), IdentityPublicKey: identity.IdentityPublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.DecideApproval(window, approval, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := phone.ConfigFollower().WaitStanding(window); err != nil {
		t.Fatal(err)
	}
	return phone, func() {
		replica.Close()
		device.Close()
	}
}

// Cleo opens the app, which starts her mail and may ask her indexer.
func openTierIndexerPhone(t testing.TB, phone *sidecar.Sidecar, receiver *sidecart3.T3Device) *sidecar.MailClient {
	t.Helper()
	// The requester verifies every remote mail hit against its own mailbox
	// flags and group references. It runs no receiving service.
	mailSettings := sidecar.DefaultMailSettings()
	mailSettings.Receive.Enabled = false
	if _, err := phone.MailWith(mailSettings); err != nil {
		t.Fatal(err)
	}
	client, err := phone.StartMail()
	if err != nil {
		t.Fatal(err)
	}
	phone.SetSearchForeground(true)
	phone.SetSearchConditions(true, false, false)
	if err := phone.SetSearchRemote(sidecar.SearchRemoteOwn); err != nil {
		t.Fatal(err)
	}
	choices := phone.GetSearchIndexers()
	if len(choices) != 1 || choices[0].SidecarId != receiver.Sidecar().Identity().SidecarId {
		t.Fatalf("the signed mail indexer was absent on the requesting device: %d choices", len(choices))
	}
	return client
}

// Every computer of acme's is off from here on, which is what the indexer is for. They would otherwise follow and index
// the same mail on the one processor this process gives the indexer.
func closeTierLaptops(t testing.TB, network *WorldNetwork, receiver *sidecart3.T3Device) {
	t.Helper()
	closed := 0
	for _, device := range network.Clients {
		if device == receiver {
			continue
		}
		network.Retire(device)
		device.Close()
		closed++
	}
	if closed != len(network.Clients)-1 {
		t.Fatalf("%d of %d laptops are off, want all but the indexer", closed, len(network.Clients)-1)
	}
}

// Only the setup mail waits for MX routing to settle. Every measured
// arrival must complete on the first SMTP transaction.
func sendTierMessage(ctx context.Context, world *World, mail *mailNetwork, settings *mailConcurrencySettings, sequence int, at time.Time, setup bool) (*tierIndexerMessage, error) {
	box := mail.Mailboxes[sequence%len(mail.Mailboxes)]
	to := box.Addresses[0]
	sender := world.dnssec.sender
	from := sender.Address(worldSenderAligned.String())
	subject := fmt.Sprintf("orchardquartz parcel %04d", sequence)
	if setup {
		subject = tierSetupSubject(sequence - 1000)
	}
	body := "Delivery scheduled for " + at.UTC().Format(time.RFC3339)
	messageId := fmt.Sprintf("tier-%d@%s", sequence, sender.Domain())
	message, err := sender.messageAt(ctx, worldSenderAligned, from, to, subject, messageId, body, at)
	if err != nil {
		return nil, err
	}
	delivery := &WorldMailDelivery{Dns: mail.MailDns, From: from, To: []string{to}, Message: message}
	options := *settings.Mail
	source := sender.Source(worldSenderAligned)
	options.SenderAddress = netip.AddrPortFrom(source.Addr(), source.Port()+uint16(sequence))
	options.SenderHelo = sender.settings.MtaHost
	deliver := world.DeliverMail
	if setup {
		deliver = world.AwaitMailDelivery
	}
	if err := deliver(ctx, delivery, &options); err != nil {
		return nil, err
	}
	return &tierIndexerMessage{subject: subject, repo: box.RepoId, delivered: time.Now()}, nil
}

// Spread arrivals across the minute, allowing independent transactions to overlap.
func sendTierBurst(ctx context.Context, t testing.TB, world *World, mail *mailNetwork, settings *mailConcurrencySettings, count int) []*tierIndexerMessage {
	t.Helper()
	start := time.Now()
	window, cancel := context.WithDeadline(ctx, start.Add(time.Minute))
	defer cancel()
	messages := make([]*tierIndexerMessage, count)
	errs := make([]error, count)
	took := make([]time.Duration, count)
	edgeBefore := offlineMailWakeCounters()
	processorBefore, waitBefore := tierProcessorTimes(t)
	// One private MTA uses the stock simultaneous-session limit for its /24.
	// Time queued at the sender still counts against the one-minute deadline.
	sessions := min(count, mxedgeservice.DefaultMxEdgeSettings().NetworkSenderSessionCount)
	var group sync.WaitGroup
	for session := range sessions {
		group.Go(func() {
			for i := session; i < count; i += sessions {
				at := start.Add(time.Duration(i) * 550 * time.Millisecond)
				select {
				case <-window.Done():
					errs[i] = fmt.Errorf("never begun, the sender's sessions were at earlier ones until the minute ended: %w", window.Err())
				case <-time.After(time.Until(at)):
					began := time.Now()
					messages[i], errs[i] = sendTierMessage(window, world, mail, settings, i, at, false)
					took[i] = time.Since(began)
					if errs[i] != nil {
						errs[i] = fmt.Errorf("%w, %v after the burst began, the indexer's receiver then %s", errs[i], time.Since(start), tierReceiverStatus(ctx, mail))
					}
				}
			}
		})
	}
	group.Wait()
	failed := 0
	for i, err := range errs {
		if err != nil {
			failed++
			t.Errorf("delivery %d of %d failed on the first attempt after %v: %v", i+1, count, took[i], err)
		} else if messages[i].delivered.Sub(start) > time.Minute {
			failed++
			t.Errorf("delivery %d exceeded the one-minute burst", i+1)
		}
	}
	sorted := slices.Sorted(slices.Values(took))
	t.Logf("%d of %d first-attempt SMTP transactions accepted in %v, each in %v at the median and %v at the most",
		count-failed, count, time.Since(start), sorted[count/2], sorted[count-1])
	// cpu-1's processor is the indexer's own, and here the machine shares its processors with whatever else runs
	processor, wait := tierProcessorTimes(t)
	t.Logf("in the burst the process ran for %v, and its threads waited %v for a processor", processor-processorBefore, wait-waitBefore)
	if 0 < failed {
		// the edge closes a handshake for its own reasons too, which only its counts tell from the indexer's
		for name, now := range offlineMailWakeCounters() {
			if now != edgeBefore[name] {
				t.Logf("%s rose by %v in the burst", name, now-edgeBefore[name])
			}
		}
		t.FailNow()
	}
	return messages
}

// The processor time this process has had, and how long its live threads were ready to run and had no processor, which
// tells a machine that was too busy from an indexer that is too slow. The wait is 0 where the system doesn't count it.
func tierProcessorTimes(t testing.TB) (processor time.Duration, wait time.Duration) {
	t.Helper()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		t.Fatal(err)
	}
	processor = time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
	threads, err := filepath.Glob("/proc/self/task/*/schedstat")
	if err != nil {
		t.Fatal(err)
	}
	for _, thread := range threads {
		data, err := os.ReadFile(thread)
		if err != nil {
			// it has ended
			continue
		}
		var ran, waited, slices int64
		if _, err := fmt.Sscan(string(data), &ran, &waited, &slices); err != nil {
			t.Fatalf("the scheduler's counts read %q: %v", data, err)
		}
		wait += time.Duration(waited)
	}
	return
}

// What the indexer's receiver says of itself, which tells a refusal by an indexer that stopped serving from the rest.
func tierReceiverStatus(ctx context.Context, mail *mailNetwork) string {
	status, err := mail.ReceiverMail.Status(ctx)
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("%+v", status.Receiver)
}

// Track each subject on its own mailbox and measure when the indexer first returns it.
func waitTierSearch(ctx context.Context, t testing.TB, mail *mailNetwork, messages []*tierIndexerMessage) time.Duration {
	t.Helper()
	waiting := make(map[string]*tierIndexerMessage)
	first := messages[0].delivered
	for _, message := range messages {
		waiting[message.subject] = message
		if message.delivered.Before(first) {
			first = message.delivered
		}
	}
	window, cancel := context.WithDeadline(ctx, first.Add(10*time.Minute))
	defer cancel()
	var longest time.Duration
	for {
		if err := mail.Receiver.Sidecar().RunSearchBackgroundSync(window); err != nil {
			t.Fatalf("sync with %d messages outstanding: %v", len(waiting), err)
		}
		hits := readTierSearch(window, t, mail.ReceiverMail, "orchardquartz")
		for _, hit := range hits {
			message := waiting[tierSearchSubject(hit)]
			if message == nil {
				continue
			}
			if message.repo != hit.Repo || hit.By != "" || hit.DocKind != int(sidecar.IndexDocMail) {
				t.Fatal("message was answered outside its mailbox or local index")
			}
			elapsed := time.Since(message.delivered)
			if elapsed > 10*time.Minute {
				t.Fatalf("%s took %v to be searchable", message.subject, elapsed)
			}
			longest = max(longest, elapsed)
			delete(waiting, message.subject)
		}
		if len(waiting) == 0 {
			return longest
		}
		select {
		case <-window.Done():
			missing := []string{}
			for _, box := range mail.Mailboxes {
				count := 0
				for _, message := range waiting {
					if message.repo == box.RepoId {
						count++
					}
				}
				missing = append(missing, fmt.Sprintf("%d in %s", count, box.Name))
			}
			t.Fatalf("%d of %d messages missing after ten minutes: %s", len(waiting), len(messages), strings.Join(missing, ", "))
		case <-time.After(2 * time.Second):
		}
	}
}

// Read every page so a truncated response cannot masquerade as a complete index.
func readTierSearch(ctx context.Context, t testing.TB, client *sidecar.MailClient, text string) []sidecar.SearchHit {
	t.Helper()
	stream, err := client.Search(ctx, &sidecar.MailSearchArgs{Text: text})
	if err != nil {
		if ctx.Err() != nil {
			// The caller says what its deadline left missing.
			return nil
		}
		t.Fatal(err)
	}
	defer stream.Close()
	var hits []sidecar.SearchHit
	for {
		page, progress, done, err := stream.Next()
		// A new deposit can replace the pinned mailbox while the readiness
		// probe reads it. Discard every page and probe again on the same clock.
		if errors.Is(err, sidecar.ErrSearchCursorExpired) || ctx.Err() != nil {
			return nil
		}
		if err != nil || progress.TooBroad || progress.FallbackReason != "" {
			t.Fatalf("search failed or fell back: %v, %q", err, progress.FallbackReason)
		}
		hits = append(hits, page...)
		if done {
			return hits
		}
	}
}

// A search hit's subject is field 1.
func tierSearchSubject(hit sidecar.SearchHit) string {
	for _, field := range hit.Fields {
		if field.Field == 1 {
			return field.Text
		}
	}
	return ""
}

// What the indexer itself holds of the mailboxes a search left out.
func tierArchiveStatus(receiver *sidecart3.T3Device, excluded []sidecar.SearchExclusion) string {
	holding := []string{}
	for _, repo := range excluded {
		status, err := receiver.Sidecar().GetSearchStatus(&repo.RepoId)
		holding = append(holding, fmt.Sprintf("%s: %+v %v", repo.RepoId, status, err))
	}
	return strings.Join(holding, "; ")
}

// When the phone sent each request of its search and when the indexer had each page, from now on: a phone that gives up
// on its indexer does not say whether the page was late or the way to it. The caller removes the hooks.
func watchTierRemote() func() string {
	started := time.Now()
	stateLock := sync.Mutex{}
	steps := []string{}
	// the time each shard of the archive took, the phone's own shards with them
	shardStart, shardTime, shardMost, shardCount := time.Time{}, time.Duration(0), time.Duration(0), 0
	sidecar.SetTestHooks(&sidecar.TestHooks{Barrier: func(name string, key string) {
		step := ""
		switch name {
		case "search.shard.read.before":
			stateLock.Lock()
			defer stateLock.Unlock()
			shardStart = time.Now()
			return
		case "search.shard.read.after":
			stateLock.Lock()
			defer stateLock.Unlock()
			took := time.Since(shardStart)
			shardTime, shardMost, shardCount = shardTime+took, max(shardMost, took), shardCount+1
			return
		case "search.remote.asked":
			step = "asked"
		case "search.remote.reply":
			step = "page ready"
		default:
			return
		}
		stateLock.Lock()
		defer stateLock.Unlock()
		steps = append(steps, fmt.Sprintf("%s at %v", step, time.Since(started).Round(time.Millisecond)))
	}})
	return func() string {
		stateLock.Lock()
		defer stateLock.Unlock()
		shards := fmt.Sprintf("%d shards read, one in %v on average and %v at most", shardCount,
			(shardTime / time.Duration(max(shardCount, 1))).Round(time.Microsecond), shardMost.Round(time.Microsecond))
		return strings.Join(append(slices.Clone(steps), shards), ", ")
	}
}

// Where the goroutines stand that compute a page of a remote search: what an ask that got no answer is still about.
func tierRemoteServing() string {
	stacks := make([]byte, 16<<20)
	stacks = stacks[:runtime.Stack(stacks, true)]
	serving := []string{}
	for _, stack := range strings.Split(string(stacks), "\n\n") {
		if strings.Contains(stack, "SearchRemoteServer).Handle") {
			serving = append(serving, stack)
		}
	}
	if len(serving) == 0 {
		return "no page"
	}
	return strings.Join(serving, "\n\n")
}

// The requesting device must receive its result from the signed indexer.
func requireTierRemote(ctx context.Context, t testing.TB, phone *sidecar.Sidecar, receiver *sidecart3.T3Device, message *tierIndexerMessage) {
	t.Helper()
	window, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	choices := phone.GetSearchIndexers()
	if len(choices) != 1 || choices[0].SidecarId != receiver.Sidecar().Identity().SidecarId || choices[0].Name == "" {
		t.Fatal("indexer designation changed before search more")
	}
	client, err := phone.Mail()
	if err != nil {
		t.Fatal(err)
	}
	steps := watchTierRemote()
	defer sidecar.SetTestHooks(nil)
	asked := time.Now()
	stream, err := client.Search(window, &sidecar.MailSearchArgs{Text: strings.Fields(message.subject)[0], More: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var hits []sidecar.SearchHit
	for {
		page, progress, done, err := stream.Next()
		if err != nil || progress.TooBroad || progress.FallbackReason != "" {
			t.Fatalf("search more failed after %v (%s): %v, %+v, the indexer holding %s, and at work on\n%s", time.Since(asked), steps(), err, progress,
				tierArchiveStatus(receiver, progress.Excluded), tierRemoteServing())
		}
		hits = append(hits, page...)
		if done {
			if progress.Remote != sidecar.SearchRemoteStateAnswered || progress.RemoteBy == nil || *progress.RemoteBy != choices[0].SidecarId {
				t.Fatalf("unexpected search more source: %+v", progress)
			}
			t.Logf("the named indexer returned %d mail hits in %v (%s)", len(hits), time.Since(asked), steps())
			break
		}
	}
	for _, hit := range hits {
		if hit.By == choices[0].Name && hit.Repo == message.repo && hit.DocKind == int(sidecar.IndexDocMail) && tierSearchSubject(hit) == message.subject {
			t.Log("search more returned the first burst message from the designated indexer")
			return
		}
	}
	t.Fatalf("none of %d hits identified the designated indexer's response", len(hits))
}

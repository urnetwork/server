//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What TIER-19 reads of a hosted store's bill: the hours on the spend view and on its charges, the search index in the
// count, the store after its balance ran out, and a Team's warnings by mail and on its devices.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

const (
	// The notes a person writes: this many words no other note has, so an index of them is far larger than its frame.
	tierNoteWords = 4000

	// The device's own daily budget (§16.4), which a model call may use to the last credit.
	tierDeviceDayNanoUsd = 20 * computeLedgerCredit
)

// Credits with the five decimals an hour of storage needs.
func tierFineCredits(nanoUsd int64) string {
	return strconv.FormatFloat(float64(nanoUsd)/float64(computemodel.ComputeCreditNanoUsd), 'f', 5, 64)
}

// Credits a purchase as a paid checkout leaves it, under its own reference.
func (self *userTierStorageWorld) tierTopUp(ctx context.Context, networkId server.Id, reference string, amount int64) {
	self.t.Helper()
	credited, err := computeledger.ComputeCreditLot(self.env, ctx, self.settings, &computeledger.ComputeCreditRequest{
		NetworkId: sidecar.Id(networkId), Kind: computemodel.ComputeLotKindPurchase, Market: computemodel.ComputeMarketStripe,
		MarketRef: reference, AmountNanoUsd: amount,
	})
	if err != nil || !credited.Credited || !credited.Projected {
		self.t.Fatalf("credit %s: %+v, %v", reference, credited, err)
	}
}

// Writes two notes of one length, the second with the laptop's search index bound to its pushes, and returns how many
// bytes of the network's count are the index alone.
func (self *userTierStorageOwner) tierIndexNotes(ctx context.Context, repoId sidecar.Id) int64 {
	self.t.Helper()
	client, err := self.laptop.EvsClient()
	if err != nil {
		self.t.Fatal(err)
	}
	awaitPassiveVaultT3(self.t, ctx, "the laptop's format-2 admission", func(context.Context) (bool, error) {
		return client.Format2Admitted(), nil
	})
	networkId, repo := self.network.NetworkId, client.Repo(repoId)
	count := self.world.count(ctx, networkId)
	note := func(path string, seed byte) int64 {
		self.t.Helper()
		// seeded, so a note reads the same on every run
		words, text := rand.New(rand.NewChaCha8([32]byte{seed})), &strings.Builder{}
		for index := range tierNoteWords {
			for range 8 {
				text.WriteByte(byte('a' + words.IntN(26)))
			}
			text.WriteByte(" \n"[index%12/11])
		}
		if written, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(text.String()), Size: int64(text.Len())}); err != nil || written == nil {
			self.t.Fatalf("write %s: %+v, %v", path, written, err)
		}
		before := count
		count = self.world.count(ctx, networkId)
		return count - before
	}
	plain := note("notes/before.txt", 61)
	if err := self.laptop.Sidecar().BindSearchWrites(client); err != nil {
		self.t.Fatal(err)
	}
	indexed := note("notes/after.txt", 62)
	index, err := sidecar.ReadSearchTestEvsIndex(ctx, repo, sidecar.EvsMainRefName, func(signer sidecar.Id) bool {
		return signer == self.laptop.Sidecar().Identity().SidecarId
	})
	if err != nil || len(index.Files) == 0 || len(index.Live) == 0 {
		self.t.Fatalf("the repo holds no search index: %+v, %v", index, err)
	}
	if indexed-plain < tierNoteWords {
		self.t.Fatalf("a note counted %d bytes, and one of its length with its index %d", plain, indexed)
	}
	return indexed - plain
}

// The spend view and the charges show hours of storage and nothing else: amount on the network's own line, from no
// budget, in the app and with ur.
func (self *userTierStorageWorld) checkTierStorageSpend(ctx context.Context, app *sdk.SidecarCompute, cli func(...string) string, amount, hours int64) {
	t := self.t
	t.Helper()
	word, err := app.Spend(`{"by":"member"}`)
	for label, view := range map[string]*sidecar.ComputeSpendView{
		"the app":          tierDecode[sidecar.ComputeSpendView](t, "the app's spend view", word, err),
		"ur compute spend": tierDecode[sidecar.ComputeSpendView](t, "ur's spend view", cli("compute", "spend", "--by=member", "--json"), nil),
	} {
		if len(view.Lines) != 1 || view.HeldNanoUsd != 0 || view.AllTotal == nil || view.AllTotal.AmountNanoUsd != amount || view.AllTotal.Count != hours {
			t.Fatalf("%s shows %d lines, %d held and %+v in all, want storage's %d nano-USD of %d hours alone", label, len(view.Lines), view.HeldNanoUsd,
				view.AllTotal, amount, hours)
		}
		line := view.Lines[0]
		if line.Service != sidecar.ComputeServiceStorage || line.Kind != sidecar.ComputeChargeKindStorage || line.Total == nil ||
			line.Total.AmountNanoUsd != amount || line.Total.Count != hours || line.Total.RefundedNanoUsd != 0 {
			t.Fatalf("%s shows the line %+v with %+v, want storage's %d nano-USD of %d hours", label, line, line.Total, amount, hours)
		}
		if len(line.Rows) != 1 || line.Rows[0].Row == nil || line.Rows[0].Row.MemberId != nil || line.Rows[0].Row.Total == nil ||
			line.Rows[0].Row.Total.AmountNanoUsd != amount {
			t.Fatalf("%s breaks storage down by member as %+v, want the network's own line", label, line.Rows)
		}
	}
	if text := cli("compute", "spend", "--by=member"); !strings.Contains(text, "storage (storage)  "+sidecar.ComputeMoneyText(amount)+" in all") {
		t.Fatalf("ur compute spend does not show %s of storage:\n%s", sidecar.ComputeMoneyText(amount), text)
	}

	var charged, count int64
	seen, cursor := map[sidecar.ComputeChargeId]bool{}, ""
	for {
		word, err := app.Charges(fmt.Sprintf(`{"cursor":%q}`, cursor))
		page := tierDecode[sidecar.ComputeChargesView](t, "the app's charges", word, err)
		for _, row := range page.Charges {
			charge := row.Charge
			if charge.Kind != sidecar.ComputeChargeKindStorage || charge.MemberId != nil || charge.AgentId != nil || charge.EnclaveId != nil ||
				charge.BindingBudget != "" || charge.AbsorbedNanoUsd != 0 || charge.AmountNanoUsd <= 0 || seen[charge.ChargeId] {
				t.Fatalf("a storage hour's charge reads %+v", charge)
			}
			seen[charge.ChargeId] = true
			charged += charge.AmountNanoUsd
			count++
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	if charged != amount || count != hours {
		t.Fatalf("the charges come to %d nano-USD in %d hours, want %d in %d", charged, count, amount, hours)
	}
}

// Runs ur as this person does and returns what it printed.
func (self *userTierStorageOwner) tierCli(ctx context.Context) func(...string) string {
	return func(args ...string) string {
		self.t.Helper()
		text, err := self.cli.command(ctx, self.cli.executable, args...).Output()
		if err != nil {
			self.t.Fatalf("ur %s: %v, %s", strings.Join(args, " "), err, text)
		}
		return string(text)
	}
}

// Lets one hour of a suspended store pass as taskworker runs it: the deletions due, the hour's charge from the reserve
// with its warnings, and the state's review. Returns whether the hour was paid: a store whose reserve is spent, or that
// the hour deleted, books nothing (sidecar's controller/compute_storage.go).
func (self *userTierStorageWorld) tierSuspendedHour(ctx context.Context, networkId server.Id, jobs *userTierStorageJobs) (paid bool) {
	self.t.Helper()
	self.clock.AdvanceTo(self.clock.Now().Truncate(time.Hour).Add(time.Hour))
	jobs.run(ctx)
	reserve, booked := self.reserve(ctx, networkId), 0
	if self.storageDeletedAt(ctx, networkId) == nil && reserve != nil && 0 < reserve.AmountNanoUsd {
		booked = 1
	}
	runPay3NativeWalletJob(ctx, self.t, work.ComputeJobStorage)
	self.book(ctx, sidecar.Id(networkId), booked)
	runPay3NativeWalletJob(ctx, self.t, work.ComputeJobSuspend)
	return booked == 1
}

// A small repo of papers whose every version has a key of its own, so one paper can be erased.
type tierPapers struct {
	repoId sidecar.Id
	repo   *sidecar.EvsRepo
}

const (
	tierPaperKept, tierPaperKeptText     = "contract.txt", "The studio lets the hall for ten evenings.\n"
	tierPaperErased, tierPaperErasedText = "payroll.txt", "The synthetic payroll nobody should keep.\n"
)

// Their names and their words are the case's canaries.
func (self *userTierStorageOwner) tierWritePapers(ctx context.Context, closing *caseClose) *tierPapers {
	self.t.Helper()
	client, err := self.laptop.EvsClient()
	if err != nil {
		self.t.Fatal(err)
	}
	repo, err := client.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_GENERAL, Inbox: protocol.RepoInbox_REPO_INBOX_GROUP, Confirmed: true})
	if err != nil {
		self.t.Fatalf("create the papers' repo: %v", err)
	}
	if _, err := self.network.Grant(ctx, self.laptop, repo.RepoId(), self.network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		self.t.Fatal(err)
	}
	awaitWorldRepoKeys(self.t, ctx, self.world.World, self.network, repo.RepoId())
	for path, text := range map[string]string{tierPaperKept: tierPaperKeptText, tierPaperErased: tierPaperErasedText} {
		if written, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(text), Size: int64(len(text))}); err != nil || written == nil {
			self.t.Fatalf("write %s: %+v, %v", path, written, err)
		}
		closing.Plant(closing.currentCapture(), "paper name", path)
		closing.Plant(closing.currentCapture(), "paper", text)
	}
	return &tierPapers{repoId: repo.RepoId(), repo: repo}
}

// Exports the papers as plain git and reads them back with git.
func (self *userTierStorageOwner) tierExportPapers(ctx context.Context, closing *caseClose, papers *tierPapers) {
	self.t.Helper()
	archive := filepath.Join(self.t.TempDir(), "papers.git")
	exported, err := papers.repo.Export(ctx, &sidecar.EvsExportArgs{Dir: archive})
	if err != nil || exported == nil || len(exported.Refs) != 1 || len(exported.Refs[0].Refused) != 0 {
		self.t.Fatalf("export the papers from the read-only store: %+v, %v", exported, err)
	}
	for path, want := range map[string]string{tierPaperKept: tierPaperKeptText, tierPaperErased: tierPaperErasedText} {
		text, err := exec.CommandContext(ctx, "git", "-C", archive, "show", exported.Refs[0].Tip.String()+":"+path).Output()
		if err != nil || string(text) != want {
			self.t.Fatalf("the export holds %s as %q, %v", path, text, err)
		}
		closing.Screens().Showed("laptop", "the exported papers", path+"\n"+string(text))
	}
}

// Erases one paper from the read-only store: its key is gone, and the other paper still reads.
func (self *userTierStorageOwner) tierErasePaper(ctx context.Context, papers *tierPapers) {
	self.t.Helper()
	keys, err := papers.repo.SlotKeysOf(ctx, nil, []string{tierPaperErased})
	if err != nil || len(keys) != 1 {
		self.t.Fatalf("%s has %d keys, %v", tierPaperErased, len(keys), err)
	}
	args := &sidecar.EvsEraseArgs{ErasureId: sidecar.NewId(), Keys: keys, Note: []byte("Erase the payroll")}
	if erased, err := papers.repo.Erase(ctx, args); err != nil || erased == nil || erased.Version == 0 {
		self.t.Fatalf("the read-only store refused an erasure: %+v, %v", erased, err)
	}
	args.Complete, args.Completion = true, true
	if completed, err := papers.repo.Erase(ctx, args); err != nil || completed == nil {
		self.t.Fatalf("complete the erasure: %+v, %v", completed, err)
	}
	var body bytes.Buffer
	if _, err := papers.repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: tierPaperErased, Fresh: true}, &body); !errors.Is(err, sidecar.ErrEvsErased) || body.Len() != 0 {
		self.t.Fatalf("the erased paper still gives %d bytes: %v", body.Len(), err)
	}
	if _, err := papers.repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: tierPaperKept, Fresh: true}, &body); err != nil || body.String() != tierPaperKeptText {
		self.t.Fatalf("the other paper reads %q after the erasure: %v", body.String(), err)
	}
}

// The app may add nothing either, and is told that a payment lifts it: a suspended store refuses as storage the person can
// pay to write to again (server's networkStorageSuspendedRefusal), and the app's own warning names the balance.
func (self *userTierStorageOwner) tierAppRefused(ctx context.Context, repoId sidecar.Id) {
	self.t.Helper()
	appId, err := sdk.ParseId(repoId.String())
	if err != nil {
		self.t.Fatal(err)
	}
	type answer struct {
		result *sdk.SidecarResult
		err    error
	}
	answers := make(chan *answer, 1)
	self.phone.app.GetEvs().Write(appId, "late-from-the-phone.txt", []byte("one more file\n"), "",
		s12SdkCallback(func(result *sdk.SidecarResult, err error) { answers <- &answer{result: result, err: err} }))
	select {
	case got := <-answers:
		if got.err != nil || got.result == nil || got.result.Ok || got.result.Code != "EVS_QUOTA_PAYMENT" {
			self.t.Fatalf("the read-only store answered the app's new file with %+v, %v", got.result, got.err)
		}
	case <-ctx.Done():
		self.t.Fatalf("the app's write to the read-only store: %v", ctx.Err())
	}
}

// Every file of paths reads back whole from the repo.
func (self *userTierStorageOwner) tierReadAll(ctx context.Context, repoId sidecar.Id, paths ...string) {
	self.t.Helper()
	client, err := self.laptop.EvsClient()
	if err != nil {
		self.t.Fatal(err)
	}
	for _, path := range paths {
		var body bytes.Buffer
		if file, err := client.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body); err != nil || file == nil || body.Len() != self.world.storage.FileByteCount {
			self.t.Fatalf("%s reads as %d bytes: %v", path, body.Len(), err)
		}
	}
}

// One person of a Team at their own laptop: the app and ur there, and the hints pushed to it.
type tierStorageMember struct {
	name   string
	email  string
	laptop *tierLaptop
	hints  *pay3NoticeDevice
	mayBuy bool
}

// A member with their laptop, whose app counts the days by the ledger.
func openTierStorageMember(ctx context.Context, t testing.TB, world *userTierStorageWorld, member *WorldTeamMember, name string, mayBuy bool) *tierStorageMember {
	t.Helper()
	device := member.Devices()[0]
	laptop := openTierLaptop(ctx, t, device)
	// the app counts the days to a deletion by the ledger's days
	sdk.SetSidecarComputeClockForTest(t, laptop.compute, world.clock)
	return &tierStorageMember{
		name: name, email: member.Email, laptop: laptop, mayBuy: mayBuy,
		hints: &pay3NoticeDevice{id: connect.Id(device.Sidecar().Identity().ClientId), redis: model.NewSidecarPushRedis(nil)},
	}
}

// The Owner and the Billing admin see the network's storage in the app and with ur. A Member's view holds what counts to
// them alone, and storage counts to the network.
func (self *tierStorageMember) checkStorageSpend(ctx context.Context, t testing.TB, world *userTierStorageWorld, amount, hours int64) {
	t.Helper()
	cli := func(args ...string) string {
		text, err := self.laptop.ur(ctx, args...)
		if err != nil {
			t.Fatalf("%s's ur %v: %v, %s", self.name, args, err, text)
		}
		return text
	}
	if self.mayBuy {
		world.checkTierStorageSpend(ctx, self.laptop.compute, cli, amount, hours)
		return
	}
	word, err := self.laptop.compute.Spend(`{"by":"member"}`)
	for label, view := range map[string]*sidecar.ComputeSpendView{
		"app":              tierDecode[sidecar.ComputeSpendView](t, self.name+"'s app", word, err),
		"ur compute spend": tierDecode[sidecar.ComputeSpendView](t, self.name+"'s ur", cli("compute", "spend", "--by=member", "--json"), nil),
	} {
		if len(view.Lines) != 0 || view.HeldNanoUsd != 0 || view.AllTotal == nil || view.AllTotal.AmountNanoUsd != 0 || view.AllTotal.Count != 0 {
			t.Fatalf("%s's %s shows %d lines and %+v of a store that counts to the network", self.name, label, len(view.Lines), view.AllTotal)
		}
	}
	charges, err := self.laptop.compute.Charges(`{}`)
	if page := tierDecode[sidecar.ComputeChargesView](t, self.name+"'s charges", charges, err); len(page.Charges) != 0 || page.NextCursor != "" {
		t.Fatalf("%s sees %d of the network's charges", self.name, len(page.Charges))
	}
}

// The app of whoever may buy says the store is due for deletion in days and offers the wizard; no one else's does.
func (self *tierStorageMember) checkWarning(t testing.TB, world *userTierStorageWorld, days int64) {
	t.Helper()
	warning := world.appStorageWarning(self.laptop.app)
	if !self.mayBuy {
		if warning != nil {
			t.Fatalf("%s, who may not buy, is asked about the store: %+v", self.name, warning)
		}
		return
	}
	if warning == nil || !warning.MoveToIslands || warning.DaysLeft != days {
		t.Fatalf("%s's app shows %+v, want %d days and the move to local islands", self.name, warning, days)
	}
}

// ur says the same to whoever may buy. Returns what it printed.
func (self *tierStorageMember) checkCliWarning(ctx context.Context, t testing.TB, deleteTime time.Time) string {
	t.Helper()
	text, err := self.laptop.ur(ctx, "compute", "status")
	if err != nil {
		t.Fatalf("%s's ur compute status: %v, %s", self.name, err, text)
	}
	due := "Hosted files are read-only and due for deletion on " + deleteTime.UTC().Format(time.RFC3339)
	if strings.Contains(text, due) != self.mayBuy || strings.Contains(text, "ur storage migrate") != self.mayBuy {
		t.Fatalf("%s's ur compute status, due %s:\n%s", self.name, deleteTime, text)
	}
	return text
}

// Delivers the account mail and returns who got a deletion warning of days, checking what each says.
func tierDeliverWarnings(ctx context.Context, t testing.TB, mailbox *pay3BillingMailbox, days int64, deleteTime time.Time) []string {
	t.Helper()
	mailSession := session.Testing_CreateClientSession(ctx, nil)
	defer mailSession.Cancel()
	sent := len(mailbox.messages)
	if _, err := controller.DeliverAccountMessages(&controller.DeliverAccountMessagesArgs{}, mailSession); err != nil {
		t.Fatalf("deliver the account mail: %v", err)
	}
	recipients, lead := []string{}, fmt.Sprintf("in %d days", days)
	if days == 1 {
		lead = "tomorrow"
	}
	when := fmt.Sprintf("deleted %s, on %s", lead, deleteTime.UTC().Format("January 2, 2006"))
	for _, message := range mailbox.messages[sent:] {
		if message.kind != computeledger.ComputeNoticeStorageDelete {
			continue
		}
		if !strings.Contains(message.body, "read-only") || !strings.Contains(message.body, "migration wizard") || !strings.Contains(message.body, when) {
			t.Fatalf("the warning %d days ahead does not say %q: %q", days, when, message.body)
		}
		recipients = append(recipients, message.recipient)
	}
	slices.Sort(recipients)
	return recipients
}

// The Team's first Owner as the storage cases' readers take one person.
func tierTeamOwner(t testing.TB, world *userTierStorageWorld, team *WorldTeam) *userTierStorageOwner {
	return &userTierStorageOwner{t: t, world: world, network: team.WorldNetwork, laptop: team.Owner.Devices()[0]}
}

//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How a TOOL case ends with the shared close (INTEGRATION.md 10.3, case_close_test.go). The world says what holds for
// every case in it: the person's devices and what each showed, the statements its setup signs, the contracts that carry
// the person's traffic to the exits, and the compute ledger. A case adds what it did.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userToolLaptop = "laptop"
	userToolPhone  = "phone"
	// what each device showed, as the close names it
	userToolAppShown      = "agents"
	userToolTerminalShown = "terminal"
	userToolSessionShown  = "signed session"
	userToolCardShown     = "approval card"
)

// One case's close in the TOOL world.
type userToolClose struct {
	*caseClose
	world       *userToolWorld
	deviceNames map[sidecar.Id]string
	// every signed statement of the person's network, as caseNetwork takes them
	statements []string
	// the repo that lists the person's agents stands, which the first of them made
	agentsListed bool
	// what each meter must have drawn at least
	draws map[string]int64
	// One of the person's devices asked another over the network, which a relay may carry (caseNetwork.reached).
	reached bool
	// Nothing of the case goes out by an exit, so none may carry anything for it.
	staysHome bool
}

// Opens caseId's close. It is the first thing of a test, but for its qualification.
func openUserToolClose(t *testing.T, caseId string) *userToolClose {
	t.Helper()
	return &userToolClose{caseClose: newCaseClose(t, caseId, nil), deviceNames: map[sidecar.Id]string{}, draws: map[string]int64{sidecar.QuotaMeterEvs: 1}}
}

// Joins the case once its devices and desk stand. mail says that the network receives mail, whose setup makes the
// mailbox's two repos before the phone joins.
func (self *userToolClose) begin(ctx context.Context, t testing.TB, world *userToolWorld, mail bool) {
	t.Helper()
	self.world = world
	for index, device := range world.network.Devices() {
		name := userToolLaptop
		if 0 < index {
			name = fmt.Sprintf("%s %d", userToolLaptop, index+1)
			self.signed("sidecar_admit by " + userToolLaptop)
		}
		self.deviceNames[device.Sidecar().Identity().SidecarId] = name
	}
	self.deviceNames[world.phone.app.Core().Identity().SidecarId] = userToolPhone
	if mail {
		self.draws[sidecar.QuotaMeterMx] = 1
		self.signed("repo_create(mailcfg) by "+userToolLaptop, "repo_create(mailbox) by "+userToolLaptop)
	}
	self.signed("sidecar_admit by " + userToolLaptop)
	self.signed(userToolVaultStatements(ctx, t, world, self.deviceNames)...)
	world.desk.printed = func(text string) { self.shows(userToolLaptop, userToolTerminalShown, text) }
	world.desk.carded = func(text string) { self.shows(userToolPhone, userToolCardShown, text) }
	world.desk.decided = self.decided
}

// What the devices of a tool world's person signed for the one vault that stands, once one does, by deviceNames.
func userToolVaultStatements(ctx context.Context, t testing.TB, world *userToolWorld, deviceNames map[sidecar.Id]string) []string {
	t.Helper()
	owner := world.network.Owner()
	config := owner.Follower().Client()
	maker, later := "", ""
	awaitPassiveVaultT3(t, ctx, "the person to have one vault", func(step context.Context) (bool, error) {
		if err := config.CatchUp(step); err != nil {
			return false, err
		}
		state, err := config.State().Acl()
		if err != nil {
			return false, err
		}
		standing := 0
		for _, repoId := range state.RepoIds() {
			repo := state.Repo(repoId)
			if repo.GetKind() != protocol.RepoKind_REPO_KIND_VAULT || !bytes.Equal(repo.GetOwnerMemberId(), owner.MemberId.Bytes()) {
				continue
			}
			signer := repo.GetDeletion().GetSigner()
			if repo.GetDeletion() == nil {
				standing += 1
				signer = userRepoMade(repo).GetSigner()
			}
			signerId, err := sidecar.IdFromBytes(signer)
			if err != nil {
				return false, err
			}
			if repo.GetDeletion() == nil {
				maker = deviceNames[signerId]
			} else {
				later = deviceNames[signerId]
			}
		}
		return standing == 1, nil
	})
	// the first of her devices to stand made it, whichever that was (DESIGN 11.12). Where both filed one, the earlier in
	// the log stands and the other's maker took it away again (createUserToolVault)
	statements := []string{"repo_create(vault) by " + maker}
	if later != "" {
		statements = append(statements, "repo_create(vault) by "+later, "repo_delete by "+later)
	}
	return statements
}

// Another person of the case may have filed a vault from two devices at once. The later one deletes its own before
// anything is written there (sidecar/record_vault.go's race row), so one stands, and the record holds the other's two
// statements. client is that person's, whose device is named already.
func (self *userToolClose) lostVaults(ctx context.Context, t testing.TB, client *sidecar.ConfigClient, memberId sidecar.Id) {
	t.Helper()
	self.signed(lostVaultStatements(ctx, t, client, memberId, self.deviceNames)...)
}

// Waits until one vault of the member stands in the log client reads: a device whose own came later takes it away in its
// own time, beside whatever else it signs, and nothing promises which comes first. A case that has a device sign
// something after such a race waits here before, so that its record has one order.
func awaitOneMemberVault(ctx context.Context, t testing.TB, client *sidecar.ConfigClient, memberId sidecar.Id) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the member to have one vault", func(step context.Context) (bool, error) {
		if err := client.CatchUp(step); err != nil {
			return false, err
		}
		state, err := client.State().Acl()
		if err != nil {
			return false, err
		}
		standing := 0
		for _, repoId := range state.RepoIds() {
			repo := state.Repo(repoId)
			if repo.GetKind() == protocol.RepoKind_REPO_KIND_VAULT && bytes.Equal(repo.GetOwnerMemberId(), memberId.Bytes()) &&
				repo.GetDeletion() == nil {
				standing += 1
			}
		}
		return standing == 1, nil
	})
}

// What the vaults that lost such a race signed, by the names of the member's devices.
func lostVaultStatements(ctx context.Context, t testing.TB, client *sidecar.ConfigClient, memberId sidecar.Id, deviceNames map[sidecar.Id]string) []string {
	t.Helper()
	statements := []string{}
	for _, entry := range lostVaultEntries(ctx, t, client, memberId, deviceNames) {
		statements = append(statements, entry.statement)
	}
	return statements
}

// One statement of a network's log.
type userLogEntry struct {
	// "<type> by <device>"
	statement string
	// its position in the log
	n uint64
}

// The entries of the vaults that lost such a race: the product takes a losing vault away again whenever its device gets
// to it, beside what the case does meanwhile. No device makes more than one, and each takes away its own.
func lostVaultEntries(ctx context.Context, t testing.TB, client *sidecar.ConfigClient, memberId sidecar.Id, deviceNames map[sidecar.Id]string) []*userLogEntry {
	t.Helper()
	entries := []*userLogEntry{}
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := client.State().Acl()
	if err != nil {
		t.Fatal(err)
	}
	standing, made := 0, map[sidecar.Id]int{}
	for _, repoId := range state.RepoIds() {
		repo := state.Repo(repoId)
		if repo.GetKind() != protocol.RepoKind_REPO_KIND_VAULT || !bytes.Equal(repo.GetOwnerMemberId(), memberId.Bytes()) {
			continue
		}
		makerId, err := sidecar.IdFromBytes(userRepoMade(repo).GetSigner())
		if err != nil {
			t.Fatal(err)
		}
		if made[makerId] += 1; 1 < made[makerId] {
			t.Errorf("a person's %s made %d vaults", deviceNames[makerId], made[makerId])
		}
		if repo.GetDeletion() == nil {
			standing += 1
			continue
		}
		signerId, err := sidecar.IdFromBytes(repo.GetDeletion().GetSigner())
		if err != nil {
			t.Fatal(err)
		}
		if signerId != makerId {
			t.Errorf("a person's %s took away the vault that the %s made", deviceNames[signerId], deviceNames[makerId])
		}
		entries = append(entries, &userLogEntry{statement: "repo_create(vault) by " + deviceNames[signerId], n: userRepoCreatedAt(repo)},
			&userLogEntry{statement: "repo_delete by " + deviceNames[signerId], n: repo.GetDeletion().GetDeletedAt()})
	}
	if 1 < standing {
		t.Errorf("a person has %d vaults", standing)
	}
	return entries
}

// Where the log created repo, whose rows keep it as its first admin's.
func userRepoCreatedAt(repo *protocol.AclRepo) uint64 {
	if first := userRepoMade(repo); first != nil {
		return first.GetAt()
	}
	return math.MaxUint64
}

// The row of repo's creation, its first admin's; nil for a repo without one.
func userRepoMade(repo *protocol.AclRepo) *protocol.AclRepoAdminRow {
	var first *protocol.AclRepoAdminRow
	for _, admin := range repo.GetAdmins() {
		if first == nil || admin.GetAt() < first.GetAt() {
			first = admin
		}
	}
	return first
}

// The person is a member of a team that others set up (settings.Person): names is the devices of its other members, and
// statements what its log held before the person's phone joined it. Called before the case's first step.
func (self *userToolClose) inTeam(names map[sidecar.Id]string, statements ...string) {
	// begin named every computer but the first by its number, in what it stated of a vault that gave way too
	for id, name := range names {
		numbered := self.deviceNames[id]
		if !strings.HasPrefix(numbered, userToolLaptop+" ") {
			continue
		}
		for i, statement := range self.statements {
			if signed, ok := strings.CutSuffix(statement, " by "+numbered); ok {
				self.statements[i] = signed + " by " + name
			}
		}
	}
	maps.Copy(self.deviceNames, names)
	// begin took each computer but the first for one the person let in on a network of their own
	computerCount := len(self.world.network.Devices())
	self.statements = slices.Concat(statements, self.statements[computerCount-1:])
}

// The next statements the case's steps signed, in order, each "<type> by <device>".
func (self *userToolClose) signed(statements ...string) {
	self.statements = append(self.statements, statements...)
}

// One more device of the person, admitted by the laptop.
func (self *userToolClose) admitted(core *sidecar.Sidecar, name string) {
	self.deviceNames[core.Identity().SidecarId] = name
	self.signed("sidecar_admit by " + userToolLaptop)
}

// The person's agents have a list, which device made unless one stood.
func (self *userToolClose) listed(device string) {
	if !self.agentsListed {
		self.agentsListed = true
		self.signed("repo_create(agents) by " + device)
	}
}

// Each of devices registered an agent, which has a repo of its own beside the list.
func (self *userToolClose) registered(devices ...string) {
	for _, device := range devices {
		self.listed(device)
		self.signed("repo_create(agent) by " + device)
	}
}

// Each of devices saved a connection or a calendar's link, which seals its secret in a repo of its own.
func (self *userToolClose) sealed(devices ...string) {
	for _, device := range devices {
		self.signed("repo_create(secret) by " + device)
	}
}

// What device showed as what, which must say each of parts.
func (self *userToolClose) shows(device string, what string, text string, parts ...string) {
	screens := self.Screens()
	screens.Showed(device, what, text)
	if 0 < len(parts) {
		screens.Says(device, what, parts...)
	}
}

// What the terminal must have said by the end of the case.
func (self *userToolClose) terminalSays(parts ...string) {
	self.Screens().Says(userToolLaptop, userToolTerminalShown, parts...)
}

// What the person typed, wrote and received, by what it is: some device showed it, and no service of URnetwork's holds it.
func (self *userToolClose) plant(values map[string]string) {
	capture := self.currentCapture()
	for kind, value := range values {
		self.Plant(capture, "planted: "+kind, value)
	}
}

// A canary no device shows, and why.
func (self *userToolClose) plantUnshown(kind string, value string, reason string) {
	self.plant(map[string]string{kind: value})
	self.settings.Privacy.UnshownKindReasons["planted: "+kind] = reason
}

// Each of keys landed once, as read finds them at the close.
func (self *userToolClose) once(kind string, read func() []string, keys ...string) {
	for _, key := range keys {
		self.Effects().Did(kind, key)
	}
	self.Effects().Read(kind, func(context.Context) ([]string, error) { return read(), nil })
}

// The case causes minCount to maxCount alarms or errors that match pattern, for reason.
func (self *userToolClose) causes(kind sidecartest.CaseSurpriseKind, reason string, pattern string, minCount int, maxCount int) {
	if err := self.Surprises().Expect(reason, kind, pattern, minCount, maxCount); err != nil {
		self.world.t.Fatal(err)
	}
}

// A service raised one of the compute services' alarms at least once, as the case made it.
func (self *userToolClose) causesAlarm(kind string, reason string) {
	self.causes(sidecartest.CaseSurpriseAlarm, reason, `compute_alarms_total\{kind=`+kind+`\}`, 1, 1)
}

// Every charge of the person's network, as its own device reads them.
func userToolChargeRows(ctx context.Context, client *sidecar.ComputeClient) ([]*sidecar.ComputeChargeRow, error) {
	rows := []*sidecar.ComputeChargeRow{}
	for cursor := ""; ; {
		view, err := client.Charges(ctx, cursor)
		if err != nil {
			return nil, err
		}
		for _, each := range view.Charges {
			rows = append(rows, each.Charge)
		}
		if cursor = view.NextCursor; cursor == "" {
			return rows, nil
		}
	}
}

// The compute ledger of the network name as client's device reads it: its balance, and one line for each charge, by its
// kind and what it paid for.
func userToolComputeState(ctx context.Context, client *sidecar.ComputeClient, name string, openingNanoUsd int64) (*sidecartest.CaseLedgerState, error) {
	balance, err := client.Balance(ctx)
	if err != nil {
		return nil, err
	}
	if balance.HeldNanoUsd != 0 {
		return nil, fmt.Errorf("%d nanodollars are still held", balance.HeldNanoUsd)
	}
	rows, err := userToolChargeRows(ctx, client)
	if err != nil {
		return nil, err
	}
	state := &sidecartest.CaseLedgerState{
		OpeningAmounts: map[string]int64{name: openingNanoUsd}, Amounts: map[string]int64{name: balance.BalanceNanoUsd},
	}
	for _, row := range rows {
		state.Lines = append(state.Lines, &sidecartest.CaseLedgerLine{
			Id: hex.EncodeToString(row.ChargeId[:]), Cause: userToolChargeCause(row.Kind, row.SubjectRef), Account: name, Amount: -row.AmountNanoUsd,
		})
	}
	return state, nil
}

// Holds the compute ledger to openingNanoUsd and the charges the case says it made.
func (self *userToolClose) computeLedger(openingNanoUsd int64) *sidecartest.CaseLedger {
	name := self.world.network.Name
	client := self.world.client(self.world.network.Owner())
	return self.Ledgers().Add("compute", "nanodollars", func(ctx context.Context) (*sidecartest.CaseLedgerState, error) {
		return userToolComputeState(ctx, client, name, openingNanoUsd)
	})
}

// What a compute ledger read by its sums calls everything the network was charged.
const userToolSpendCause = "every charge of the window"

// As computeLedger, from the sums the network's days keep once the rows of single charges are gone.
func (self *userToolClose) computeSums(openingNanoUsd int64) *sidecartest.CaseLedger {
	name := self.world.network.Name
	client := self.world.client(self.world.network.Owner())
	return self.Ledgers().Add("compute", "nanodollars", func(ctx context.Context) (*sidecartest.CaseLedgerState, error) {
		balance, err := client.Balance(ctx)
		if err != nil {
			return nil, err
		}
		spend, err := client.Spend(ctx, sidecar.ComputeSpendByNone)
		if err != nil {
			return nil, err
		}
		if balance.HeldNanoUsd != 0 || spend.AllTotal == nil {
			return nil, fmt.Errorf("%d nanodollars are still held, and the spend reads %+v", balance.HeldNanoUsd, spend.AllTotal)
		}
		state := &sidecartest.CaseLedgerState{
			OpeningAmounts: map[string]int64{name: openingNanoUsd}, Amounts: map[string]int64{name: balance.BalanceNanoUsd},
		}
		if amount := spend.AllTotal.AmountNanoUsd; amount != 0 {
			state.Lines = append(state.Lines, &sidecartest.CaseLedgerLine{
				Id: userToolSpendCause, Cause: userToolSpendCause, Account: name, Amount: -amount,
			})
		}
		return state, nil
	})
}

// What a charge was for, as the close counts it.
func userToolChargeCause(kind sidecar.ComputeChargeKind, subject sidecar.Id) string {
	return fmt.Sprintf("%v %s", kind, subject)
}

// The case's work is free: no charge may name it, and no other may stand.
func (self *userToolClose) costsNothing(openingNanoUsd int64, work ...string) {
	ledger := self.computeLedger(openingNanoUsd)
	for _, each := range work {
		ledger.MovesNothing(each, self.world.network.Name)
	}
}

// Every approval of the case was the person's own. The stored switch reads auto until they set it, but nothing is
// decided for them before they accept what automatic approvals do (DESIGN-COMPUTE 27.10), and the phone's history of
// automatic approvals is empty.
func (self *userToolClose) asksThePerson(t testing.TB) {
	t.Helper()
	approvals := self.world.phone.app.AutoApprovals()
	shown, err := approvals.Settings()
	settings := &sidecar.SafetyApprovalOverview{}
	if err != nil || json.Unmarshal([]byte(shown), settings) != nil || settings.DisclosureVersion == 0 || settings.Acknowledged ||
		settings.TodayCount == nil || *settings.TodayCount != 0 {
		t.Errorf("the phone's approval settings read %s: %v", shown, err)
	}
	self.shows(userToolPhone, "approval settings", shown, `"acknowledged":false`, `"today_count":0`)
	shown, err = approvals.History()
	history := &sidecar.SafetyHistory{}
	if err != nil || json.Unmarshal([]byte(shown), history) != nil || !history.Complete || len(history.Items) != 0 {
		t.Errorf("the phone's history of automatic approvals reads %s: %v", shown, err)
	}
}

const userToolConnections = "connection"

// The connections the case made that stand at its end, each once in the list the phone shows.
func (self *userToolClose) connections(app *sdk.Sidecar, labels ...string) {
	for _, label := range labels {
		self.Effects().Did(userToolConnections, label)
	}
	self.Effects().Read(userToolConnections, func(context.Context) ([]string, error) {
		text, err := app.Connections().List()
		if err != nil {
			return nil, err
		}
		statuses := []*sidecar.ConnectionStatus{}
		if err := json.Unmarshal([]byte(text), &statuses); err != nil {
			return nil, err
		}
		listed := []string{}
		for _, status := range statuses {
			listed = append(listed, status.Label)
		}
		return listed, nil
	})
}

// A connection the case made and the person ended.
func (self *userToolClose) disconnected(label string) {
	self.Effects().Did(userToolConnections, label)
	self.Effects().Undid(userToolConnections, label)
}

// The case's last step, while every device still stands.
func (self *userToolClose) end(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	self.shows(userToolLaptop, userToolAppShown, world.desk.events.shown())
	if last := world.desk.last; last != nil {
		self.shows(userToolLaptop, "last answer", last.answer, last.answer)
		if session, err := self.phoneSession(ctx, last.agent.Run().Id()); err != nil {
			t.Errorf("read the desk's last session on the phone: %v", err)
		} else {
			self.shows(userToolPhone, userToolSessionShown, session, last.answer)
		}
	}
	if !self.LeftOut(sidecartest.CaseCheckRecord) {
		self.expect(&caseNetwork{
			network: world.network.T3Network, client: world.network.Owner().Follower().Client(), deviceNames: self.deviceNames,
			draws: self.draws, reached: self.reached, carried: !self.staysHome, statements: self.statements,
		})
	}
	self.finish(ctx, t)
}

// The text of a signed session as the phone reads it now.
func (self *userToolClose) phoneSession(ctx context.Context, runId sidecar.Id) (string, error) {
	entries, err := readUserToolSession(ctx, self.world.phoneRecord.SessionReader(), self.world.vaultId, runId)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "", errors.New("the phone holds nothing of it")
	}
	texts := []string{}
	for _, entry := range entries {
		texts = append(texts, entry.message.Text(), string(entry.message.Details()))
	}
	return strings.Join(texts, "\n"), nil
}

// The person decided a request on a device: the vault holds that one answer.
func (self *userToolClose) decided(approvalId sidecar.Id) {
	const kind = "approval"
	self.Effects().Did(kind, approvalId.String())
	self.Effects().Read(kind, func(ctx context.Context) ([]string, error) {
		answered := []string{}
		for _, entry := range self.world.phoneRecord.Reader().Entries(self.world.vaultId) {
			if entry.Kind() != sidecar.RecordKindApprovalDecision {
				continue
			}
			decision, err := sidecar.ParseStoredApprovalDecision(entry.Body)
			if err != nil {
				return nil, err
			}
			id, err := sidecar.IdFromBytes(decision.Decision.GetApprovalId())
			if err != nil {
				return nil, err
			}
			answered = append(answered, id.String())
		}
		return answered, nil
	})
}

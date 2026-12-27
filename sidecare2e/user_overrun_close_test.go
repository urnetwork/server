//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How the overrun cases end (OVR-1 to OVR-5 by user_overrun_end_test.go too): in the shared close (INTEGRATION.md 10.3, case_close_test.go), which each case tells what its
// networks came to. The case names every charge by hand from what its sellers were scripted to bill, so the ledger, the
// charge rows and the case are three accounts of the same money.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// An agent's earlier work of its day, which openWithLeft charges in one sum at no seller of the case.
	userOvrDayWork = "an agent's earlier work"
	// What openWithLeft leaves userOvrLeft of a $5 day with.
	userOvrDayWorkCharge = 5*computeLedgerCredit - userOvrLeft

	// What each device showed, as the close names it.
	userOvrShownAgents    = "agents"
	userOvrShownProviders = "model providers"
	// What the case's people and agents wrote.
	userOvrSaid = "what people and agents wrote"
)

// A case that ends in the shared close within 10.3's five minutes.
func userOvrClosedSettings() *userOvrSettings {
	settings := defaultUserOvrSettings()
	settings.Close = true
	return settings
}

// What the broker tells its operator of the case's sellers, by the alarm's kind.
const (
	userOvrAlarmMismatch     = "direct_mismatch"
	userOvrAlarmSubstitution = "direct_substitution"
	userOvrAlarmReceipts     = "direct_receipts"
)

var userOvrAlarmReasons = map[string]string{
	userOvrAlarmMismatch:     "a seller answers from another model than the call declared, told once a call (QD-1476)",
	userOvrAlarmSubstitution: "a seller answers from a model it never listed, told once a call (§9.7)",
	userOvrAlarmReceipts:     "a day's receipts of a seller fail in three networks, told once a day and seller (QD-1475)",
}

// What each network's log holds after its genesis, in its order, written out by hand from what the case's people do.

// A person's laptop makes their vault as their app first opens.
func userOvrVaultLog(names ...string) []string {
	log := []string{}
	for _, name := range names {
		log = append(log, "repo_create(vault) by "+name+"'s laptop")
	}
	return log
}

// Their first agent makes the repo of their agents, and each agent one of its own.
func userOvrAgentsLog(name string, count int) []string {
	return append([]string{"repo_create(agents) by " + name + "'s laptop"}, slices.Repeat([]string{"repo_create(agent) by " + name + "'s laptop"}, count)...)
}

// openDana: her laptop adds her phone. The vault her app makes is one the close takes by itself.
func userOvrDanaLog(agents int) []string {
	return append([]string{"sidecar_admit by Dana's laptop"}, userOvrAgentsLog("Dana", agents)...)
}

// Ana takes count people in, each with a laptop.
func userOvrAdmitLog(count int) []string {
	return slices.Repeat([]string{"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop"}, count)
}

// openTeam: Ana adds her phone and takes Cleo in, and each opens their app.
func userOvrTeamLog() []string {
	return slices.Concat([]string{"sidecar_admit by Ana's laptop", "repo_create(directory) by Ana's laptop"}, userOvrAdmitLog(1), userOvrVaultLog("Ana", "Cleo"))
}

// count charges of amount for one served model, as the charge names it.
type userOvrCharge struct {
	model  string
	amount int64
	count  int
}

// What one network of a case came to.
type userOvrEnd struct {
	// everyone at its devices, whoever holds its first device first
	people []*userOvrPerson
	// each provider's state, as ur names it
	saygm, engy string
	// every charge of the network
	charges []userOvrCharge
	// what the broker tells its operator of the network's calls, by the alarm's kind, how many times
	alarms map[string]int
	// every signed statement of its log, as caseNetwork takes them
	statements []string
}

// What a device of the person's is called in the close.
func (self *userOvrPerson) laptopName() string { return self.name + "'s laptop" }

// All that the desktop app was shown of its agents' sessions, as its view binds it.
func (self *userOvrDesk) shownAgents() string {
	self.events.stateLock.Lock()
	defer self.events.stateLock.Unlock()
	shown := &strings.Builder{}
	for _, event := range self.events.events {
		if encoded, err := event.Json(); err == nil {
			shown.Write(encoded)
			shown.WriteByte('\n')
		}
	}
	return shown.String()
}

// What the phone's Model providers says of each provider.
func (self *userOvrPhone) shownProviders() (string, error) {
	answer, err := self.compute.Providers()
	if err != nil {
		return "", err
	}
	view := &sidecar.ComputeOverrunsView{}
	if err := json.Unmarshal([]byte(answer), view); err != nil {
		return "", err
	}
	lines := []string{}
	for _, status := range view.Providers {
		lines = append(lines, status.Provider+": "+strings.ReplaceAll(status.State, "_", " "))
	}
	return strings.Join(lines, "\n"), nil
}

// Every charge of a network, by the model it names and its amount.
func (self *userOvrWorld) chargeKeys(ctx context.Context, networkId sidecar.Id) ([]string, error) {
	db, err := self.env.Db()
	if err != nil {
		return nil, err
	}
	var keys []string
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		keys = []string{}
		counts := map[userOvrCharge]int{}
		result, err := tx.Query(ctx, `SELECT provider, coalesce(catalog_id, ''), amount_nano_usd FROM compute_charge WHERE network_id = $1`, networkId)
		if err != nil {
			return err
		}
		defer result.Close()
		for result.Next() {
			var provider int16
			var model string
			var amount int64
			if err := result.Scan(&provider, &model, &amount); err != nil {
				return err
			}
			if _, direct := computemodel.ComputeDirectProviderSlug(provider); !direct {
				model = userOvrDayWork
			}
			// charges of one model and amount are told apart by their number alone
			charge := userOvrCharge{model: model, amount: amount}
			keys = append(keys, userOvrChargeKey(model, amount, counts[charge]))
			counts[charge] += 1
		}
		return result.Err()
	}, operator.DbIsolationReadCommitted, operator.DbReadOnly)
	return keys, err
}

// The key a charge is counted under, by its number since two may be alike.
func userOvrChargeKey(model string, amount int64, number int) string {
	return fmt.Sprintf("%s at %d nanodollars, number %d", model, amount, number+1)
}

// The case's last step: what was said stands on the devices alone, each network was charged once for each call and for
// nothing else, its balance is its credit less those charges, its log holds what its devices signed, and every device
// says where its network's providers stand.
func (self *userOvrWorld) end(ctx context.Context, said []string, networks ...*userOvrEnd) {
	t, closing := self.t, self.closing
	t.Helper()
	checkUserPayPrivacy(t, self.World, self.serviceLog, said...)
	for _, text := range said {
		closing.Plant(closing.currentCapture(), userOvrSaid, text)
	}
	screens, effects := closing.Screens(), closing.Effects()
	alarms := map[string]int{}
	t3Networks, caseNetworks := []*sidecart3.T3Network{}, []*caseNetwork{}
	for _, each := range networks {
		t3Networks = append(t3Networks, each.people[0].caller.device.Network)
	}
	ledger := closing.computeLedger(t3Networks...)
	for index, each := range networks {
		network, networkId, first := t3Networks[index], each.people[0].networkId(), each.people[0].caller.device
		self.bookNetworks(ctx, networkId)
		for alarm, count := range each.alarms {
			alarms[alarm] += count
		}
		kind, spent := "charge of "+network.Name, int64(0)
		for _, charge := range each.charges {
			spent += int64(charge.count) * charge.amount
			for number := range charge.count {
				effects.Did(kind, userOvrChargeKey(charge.model, charge.amount, number))
			}
		}
		effects.Read(kind, func(ctx context.Context) ([]string, error) { return self.chargeKeys(ctx, networkId) })
		ledger.Moves("credits "+network.Name, network.Name, self.settings.FundingNanoUsd)
		ledger.Moves(computemodel.ComputeChargeKindInference.String()+" "+network.Name, network.Name, -spent)
		deviceNames := map[sidecar.Id]string{}
		for _, person := range each.people {
			laptop := person.laptopName()
			deviceNames[person.core().Identity().SidecarId] = laptop
			screens.Showed(laptop, userOvrShownAgents, person.shownAgents())
			screens.Reads(laptop, userOvrShownProviders, func(ctx context.Context) (string, error) { return person.ur(ctx, "compute", "providers") })
			screens.Says(laptop, userOvrShownProviders, "SayGM (saygm)  "+each.saygm, "Engy (engy)  "+each.engy)
			if phone := person.phone; phone != nil {
				deviceNames[phone.caller.device.Sidecar().Identity().SidecarId] = phone.name
				screens.Reads(phone.name, userOvrShownProviders, func(context.Context) (string, error) { return phone.shownProviders() })
				screens.Says(phone.name, userOvrShownProviders, "saygm: "+each.saygm, "engy: "+each.engy)
			}
		}
		caseNetworks = append(caseNetworks, &caseNetwork{
			network: network, client: first.Follower().Client(), deviceNames: deviceNames, statements: each.statements,
			// each network's own log and vault
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
		})
	}
	self.expectAlarms(alarms)
	closing.expect(caseNetworks...)
	closing.finish(ctx, t)
}

// The close takes the alarms the case raises on purpose, each kind as often as alarms says and no oftener.
func (self *userOvrWorld) expectAlarms(alarms map[string]int) {
	self.t.Helper()
	for alarm, count := range alarms {
		if err := self.closing.Surprises().Expect(userOvrAlarmReasons[alarm], sidecartest.CaseSurpriseAlarm,
			fmt.Sprintf(`^urnetwork_compute_alarms_total\{kind=%s\} rose by %d$`, alarm, count), 1, 1); err != nil {
			self.t.Fatal(err)
		}
	}
}

// The charges of runs calls of userOvrPast at SayGM, each by an agent with userOvrLeft of its day.
func userOvrPastCharges(runs int) []userOvrCharge {
	return []userOvrCharge{{model: userOvrDayWork, amount: userOvrDayWorkCharge, count: runs}, {model: "saygm-" + userOvrR2, amount: userOvrPastCharge, count: runs}}
}

// The person's app and phone agree on who gave the answer that stands: whose, as each device's owner knows them.
func (self *userOvrScreen) checkAnsweredBy(ctx context.Context, whose string) {
	self.t.Helper()
	_, saygm := self.overruns(ctx, "saygm")
	if name := saygm.AnsweredByName; name == nil || name.Text != whose || name.Trust != sidecar.ComputeNamePlain {
		self.t.Errorf("%s says SayGM was answered by %+v, want %s", self.name, name, whose)
	}
}

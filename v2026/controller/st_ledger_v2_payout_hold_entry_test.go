package controller

// st_ledger_v2_payout_hold_entry_test.go — the payout holds through the
// entry points that existed before them: st.yml text read by the live loader
// (stConfigForProfile), the builder's installation, and the metrics a process
// exports. These helpers and the tests that use them name no payout hold API,
// so they also build on a tree without the holds, where they fail on their
// assertions: that tree ignores st.yml's payout holds block.

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"gopkg.in/yaml.v3"

	"github.com/urfoundation/sn/v2026/ss58"

	"github.com/urnetwork/server/v2026"
)

// Reads document as the live loader reads st.yml for cfg's profile and gives
// cfg each raw block the document sets, as an operator's st.yml would.
func payoutHoldStYml(t testing.TB, cfg *StConfig, document string) {
	t.Helper()
	var file stVaultFile
	if err := yaml.Unmarshal([]byte(document), &file); err != nil {
		t.Fatal(err)
	}
	parsed, err := stConfigForProfile(cfg.Profile, file, []string{"http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	source, target := reflect.ValueOf(parsed).Elem(), reflect.ValueOf(cfg).Elem()
	for i := 0; i < source.NumField(); i++ {
		if !source.Type().Field(i).IsExported() {
			continue
		}
		if node, ok := source.Field(i).Interface().(yaml.Node); ok && !node.IsZero() {
			target.Field(i).Set(source.Field(i))
		}
	}
}

// One payout hold entry as st.yml writes it, under the block key.
func payoutHoldEntry(networkId string, epochs string, payTo string, reason string) string {
	return fmt.Sprintf("  - network_id: %q\n    epochs: %s\n    pay_to: %q\n    reason: %q\n", networkId, epochs, payTo, reason)
}

// A coldkey whose bytes are all b.
func payoutHoldColdkey(b byte) [32]byte {
	var coldkey [32]byte
	for i := range coldkey {
		coldkey[i] = b
	}
	return coldkey
}

func payoutHoldSs58(t testing.TB, coldkey [32]byte, prefix uint16) string {
	t.Helper()
	address, err := ss58.Encode(coldkey, prefix)
	if err != nil {
		t.Fatal(err)
	}
	return address
}

// The value of a counter or gauge this process exports, by name and labels;
// false without the series.
func payoutHoldMetric(t testing.TB, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
	metrics:
		for _, metric := range family.GetMetric() {
			if len(metric.GetLabel()) != len(labels) {
				continue
			}
			for _, label := range metric.GetLabel() {
				if labels[label.GetName()] != label.GetValue() {
					continue metrics
				}
			}
			if counter := metric.GetCounter(); counter != nil {
				return counter.GetValue(), true
			}
			if gauge := metric.GetGauge(); gauge != nil {
				return gauge.GetValue(), true
			}
		}
	}
	return 0, false
}

// The malformed testnet blocks, each of which the builder must refuse whole,
// by what is wrong with it.
func payoutHoldMalformedBlocks(t testing.TB, networkId server.Id, payTo [32]byte) map[string]string {
	t.Helper()
	address := payoutHoldSs58(t, payTo, ss58.BittensorPrefix)
	block := "testnet-payout-holds:\n"
	return map[string]string{
		"a mapping":            block + "  network_id: " + networkId.String() + "\n",
		"a bad network id":     block + payoutHoldEntry("not-a-network", "[2]", address, "r"),
		"the zero network id":  block + payoutHoldEntry(server.Id{}.String(), "[2]", address, "r"),
		"no epochs":            block + payoutHoldEntry(networkId.String(), "[]", address, "r"),
		"a scalar epoch":       block + payoutHoldEntry(networkId.String(), "2", address, "r"),
		"epoch 0":              block + payoutHoldEntry(networkId.String(), "[0]", address, "r"),
		"an epoch held twice":  block + payoutHoldEntry(networkId.String(), "[2]", address, "r") + payoutHoldEntry(networkId.String(), "[3, 2]", address, "r"),
		"no pay_to":            block + payoutHoldEntry(networkId.String(), "[2]", "", "r"),
		"a pay_to typo":        block + payoutHoldEntry(networkId.String(), "[2]", address[:len(address)-1]+"x", "r"),
		"another ss58 network": block + payoutHoldEntry(networkId.String(), "[2]", payoutHoldSs58(t, payTo, 0), "r"),
		"the zero coldkey":     block + payoutHoldEntry(networkId.String(), "[2]", payoutHoldSs58(t, [32]byte{}, ss58.BittensorPrefix), "r"),
		"the zero hex coldkey": block + payoutHoldEntry(networkId.String(), "[2]", "0x"+strings.Repeat("00", 32), "r"),
		"short hex":            block + payoutHoldEntry(networkId.String(), "[2]", fmt.Sprintf("0x%x", payTo[:31]), "r"),
		"not hex":              block + payoutHoldEntry(networkId.String(), "[2]", "0x"+strings.Repeat("zz", 32), "r"),
		"no reason":            block + payoutHoldEntry(networkId.String(), "[2]", address, " "),
		"two lines of reason":  block + payoutHoldEntry(networkId.String(), "[2]", address, "one\ntwo"),
		"a long reason":        block + payoutHoldEntry(networkId.String(), "[2]", address, strings.Repeat("r", 201)),
		"a misspelled pay_to":  block + "  - network_id: " + networkId.String() + "\n    epochs: [2]\n    payto: " + address + "\n    reason: r\n",
		// a hold's own end (sn EPOCH-CLOSE-AUTONOMY.md A9)
		"from_epoch 0":                    block + payoutHoldRange(networkId.String(), "from_epoch: 0", address, "r"),
		"through_epoch alone":             block + payoutHoldRange(networkId.String(), "through_epoch: 5", address, "r"),
		"through_epoch before from_epoch": block + payoutHoldRange(networkId.String(), "from_epoch: 5\n    through_epoch: 4", address, "r"),
		"a misspelled through_epoch":      block + payoutHoldRange(networkId.String(), "from_epoch: 5\n    through_epcoh: 6", address, "r"),
		"an until_epoch":                  block + payoutHoldRange(networkId.String(), "from_epoch: 5\n    until_epoch: 6", address, "r"),
		"a list inside another's range":   block + payoutHoldRange(networkId.String(), "from_epoch: 5", address, "r") + payoutHoldEntry(networkId.String(), "[9]", address, "r"),
		"two open ranges":                 block + payoutHoldRange(networkId.String(), "from_epoch: 5", address, "r") + payoutHoldRange(networkId.String(), "from_epoch: 50", address, "r"),
		"ranges that meet":                block + payoutHoldRange(networkId.String(), "from_epoch: 5\n    through_epoch: 8", address, "r") + payoutHoldRange(networkId.String(), "from_epoch: 8\n    through_epoch: 9", address, "r"),
	}
}

// One payout hold entry that names its epochs with the given lines (from_epoch,
// through_epoch), under the block key.
func payoutHoldRange(networkId string, epochs string, payTo string, reason string) string {
	return fmt.Sprintf("  - network_id: %q\n    %s\n    pay_to: %q\n    reason: %q\n", networkId, epochs, payTo, reason)
}

// A process that installs the builder reports st.yml's payout holds at start:
// how many network epochs a valid block holds, with no refusal; and, for each
// malformed block, the refusal, which stops every epoch's new rows, with none
// held. Without a block it holds nothing and refuses nothing.
func TestStLedgerV2InstallReportsThePayoutHolds(t *testing.T) {
	previous := stLedgerBuilder()
	t.Cleanup(func() {
		SetStConfig(nil)
		SetStLedgerBuilder(previous)
	})
	networkId := server.NewId()
	payTo := payoutHoldColdkey(0xa1)
	address := payoutHoldSs58(t, payTo, ss58.BittensorPrefix)
	install := func(document string) (float64, float64) {
		t.Helper()
		cfg := ledgerV2TestConfig()
		payoutHoldStYml(t, cfg, document)
		SetStConfig(cfg)
		if !InstallStLedgerBuilder() {
			t.Fatal("the builder was not installed")
		}
		held, ok := payoutHoldMetric(t, "urnetwork_st_ledger_v2_payout_hold_network_epochs", map[string]string{})
		if !ok {
			t.Fatalf("%q: no held network epochs are exported", document)
		}
		refused, ok := payoutHoldMetric(t, "urnetwork_st_ledger_v2_payout_hold_refused", map[string]string{})
		if !ok {
			t.Fatalf("%q: no refusal is exported", document)
		}
		return held, refused
	}

	valid := "testnet-payout-holds:\n" + payoutHoldEntry(networkId.String(), "[9, 11]", address, "test hold") +
		payoutHoldEntry(server.NewId().String(), "[9]", fmt.Sprintf("0x%x", payTo), "test hold in hex")
	if held, refused := install(valid); held != 3 || refused != 0 {
		t.Fatalf("a valid block: %v held, %v refused", held, refused)
	}
	for name, document := range payoutHoldMalformedBlocks(t, networkId, payTo) {
		if held, refused := install(document); held != 0 || refused != 1 {
			t.Fatalf("%s: %v held, %v refused", name, held, refused)
		}
	}
	for _, document := range []string{"", "testnet-payout-holds: []\n"} {
		if held, refused := install(document); held != 0 || refused != 0 {
			t.Fatalf("%q: %v held, %v refused", document, held, refused)
		}
	}
}

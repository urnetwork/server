package controller

import (
	"encoding/json"
	"strings"
	"testing"
)

// A payment to one of ours that does not read fails its block without naming
// the transaction: the error reaches the scan's log (crypto_pay_scan.go) and
// the scan cursor's row, and a txid finds the buyer's payment on a public
// ledger (2026-12-09 review).
func TestCryptoBitcoinTxPaymentsErrorNamesNoTransaction(t *testing.T) {
	// BIP-173's example address, and a synthetic txid
	address := "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
	canonical, err := cryptoBitcoinAddressCanonical(address)
	if err != nil {
		t.Fatal(err)
	}
	txId := strings.Repeat("5e", 32)
	tx := &bitcoinTx{
		Txid: txId,
		Vout: []*bitcoinVout{
			{Value: json.Number("1e-08"), N: 3, ScriptPubKey: bitcoinScriptPubKey{Address: address}},
		},
	}
	_, err = cryptoBitcoinTxPayments(tx, map[string]int64{canonical: 7})
	if err == nil {
		t.Fatal("an amount that does not read was accepted")
	}
	if strings.Contains(err.Error(), txId) || !strings.Contains(err.Error(), "output 3") {
		t.Fatalf("the error names the transaction, or not its output: %q", err)
	}
}

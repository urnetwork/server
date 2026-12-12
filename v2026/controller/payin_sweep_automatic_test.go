package controller

// The pay-in sweep's automatic defaults and self-settling sends (the owner's
// rule "Defaults that just work", 2026-12-10), and the spending zecd's send
// dialect.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

// fakeSpendingZecd is a spending zecd in the dialect of zecd 0.9.0 (zecrocks/zecd
// v0.9.0, src/rpc/wallet_methods.rs): getbalance is the spendable balance,
// listunspent lists the unspent notes, and listtransactions the history.
// sendtoaddress refuses an engaged subtractfeefromamount (param 4) with -8,
// pays the ZIP-317 fee on top of the amount (5,000 zatoshi a logical action,
// at least 2), and refuses a send whose amount and fee exceed the balance with
// -6.
type fakeSpendingZecd struct {
	balance uint64
	notes   int
	sent    [][]any
	history []map[string]any
	server  *httptest.Server
}

func newFakeSpendingZecd(t *testing.T, balance uint64, notes int) *fakeSpendingZecd {
	zecd := &fakeSpendingZecd{balance: balance, notes: notes}
	zecd.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Id     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params []any           `json:"params"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		decoder.Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		answer := func(result any) {
			encoded, _ := json.Marshal(map[string]any{"result": result, "error": nil, "id": request.Id})
			w.Write(encoded)
		}
		refuse := func(code int, message string) {
			encoded, _ := json.Marshal(map[string]any{"result": nil, "error": map[string]any{"code": code, "message": message}, "id": request.Id})
			w.WriteHeader(http.StatusInternalServerError)
			w.Write(encoded)
		}
		switch request.Method {
		case "getbalance":
			answer(json.Number(payinSweepDecimal(zecd.balance)))
		case "listunspent":
			notes := []map[string]any{}
			for i := 0; i < zecd.notes; i += 1 {
				notes = append(notes, map[string]any{"txid": fmt.Sprintf("note-%d", i), "vout": 0, "pool": "orchard", "amount": json.Number("0.1")})
			}
			answer(notes)
		case "listtransactions":
			answer(zecd.history)
		case "sendtoaddress":
			zecd.sent = append(zecd.sent, request.Params)
			if 4 < len(request.Params) && request.Params[4] != nil && request.Params[4] != false {
				refuse(-8, "subtractfeefromamount is not supported (fees are ZIP-317, paid by the sender)")
				return
			}
			amount, err := payinSweepUnits8(fmt.Sprint(request.Params[1]))
			if err != nil {
				refuse(-3, "Invalid amount")
				return
			}
			fee := uint64(5_000 * max(2, zecd.notes+1))
			if zecd.balance < amount+fee {
				refuse(-6, "Insufficient funds")
				return
			}
			// the change is one note
			zecd.balance, zecd.notes = zecd.balance-amount-fee, 1
			answer(fmt.Sprintf("zec-tx-%d", len(zecd.sent)))
		default:
			refuse(-32601, "Method not found")
		}
	}))
	t.Cleanup(zecd.server.Close)
	return zecd
}

func (self *fakeSpendingZecd) wallet() *payinZcashWallet {
	return newPayinZcashWallet(&payinSweepRpc{RpcUrl: self.server.URL, User: "u", Password: "p"})
}

// The spending zecd sends what it says is spendable. zecd pays the ZIP-317 fee
// on top of the amount and refuses subtractfeefromamount, so the wallet keeps
// a bound on the fee back and sends the address and the amount only. The send
// waits for zecd to prove it, longer than a read, inside the task's 10 minutes.
func TestPayinZcashWalletSendsWhatItSaysIsSpendable(t *testing.T) {
	ctx := context.Background()
	zecd := newFakeSpendingZecd(t, 1_250_000_000, 40)
	wallet := zecd.wallet()
	spendable, err := wallet.Spendable(ctx)
	// 40 notes: the bound is 5,000 zatoshi times 40 + 8
	if err != nil || spendable != 1_250_000_000-5_000*48 {
		t.Fatalf("spendable %d %v", spendable, err)
	}
	txId, err := wallet.Send(ctx, payinTestZecDeposit, spendable)
	if err != nil || txId != "zec-tx-1" {
		t.Fatalf("sending what it said is spendable: %q %v", txId, err)
	}
	if params := zecd.sent[0]; len(params) != 2 || params[0] != payinTestZecDeposit || fmt.Sprint(params[1]) != payinSweepDecimal(spendable) {
		t.Fatalf("sendtoaddress params %v", params)
	}
	// the daemon's error is a refusal: nothing was sent
	var refused *errPayinSweepWalletRefused
	if _, err := wallet.Send(ctx, payinTestZecDeposit, 1_000_000_000); !errors.As(err, &refused) {
		t.Fatalf("a daemon error is not a refusal: %v", err)
	}
	// fewer zatoshi than the bound: nothing is spendable
	if spendable, err := newFakeSpendingZecd(t, 30_000, 3).wallet().Spendable(ctx); err != nil || spendable != 0 {
		t.Fatalf("a balance under the fee: spendable %d %v", spendable, err)
	}
	if wallet.sendRpc.settings.CallTimeout != payinZecSendTimeout || payinZecSendTimeout <= DefaultCryptoRpcSettings().CallTimeout || 9*time.Minute < payinZecSendTimeout {
		t.Fatalf("the send's timeout is %s", wallet.sendRpc.settings.CallTimeout)
	}
}

// The spending zecd's history settles a send whose outcome was unknown: a send
// of exactly its amount to its destination since it was journaled is sent, an
// abandoned one failed, and nothing else matches.
func TestPayinZcashWalletFindsItsSend(t *testing.T) {
	ctx := context.Background()
	since := time.Date(2027, 1, 18, 0, 5, 0, 0, time.UTC)
	zecd := newFakeSpendingZecd(t, 0, 0)
	zecd.history = []map[string]any{
		{"category": "receive", "address": payinTestZecDeposit, "amount": json.Number("1.50000000"), "txid": "a-receive", "time": since.Unix() + 60},
		{"category": "send", "address": "t1-elsewhere", "amount": json.Number("-1.50000000"), "txid": "another-address", "time": since.Unix() + 60, "abandoned": false},
		{"category": "send", "address": payinTestZecDeposit, "amount": json.Number("-1.40000000"), "txid": "another-amount", "time": since.Unix() + 60, "abandoned": false},
		{"category": "send", "address": payinTestZecDeposit, "amount": json.Number("-1.50000000"), "txid": "weeks-before", "time": since.AddDate(0, 0, -14).Unix(), "abandoned": false},
	}
	wallet := zecd.wallet()
	if found, err := wallet.FindSend(ctx, payinTestZecDeposit, 150_000_000, since); err != nil || found != nil {
		t.Fatalf("found %+v %v in a history without the send", found, err)
	}
	zecd.history = append(zecd.history, map[string]any{"category": "send", "address": payinTestZecDeposit, "amount": json.Number("-1.50000000"), "fee": json.Number("-0.00025000"), "txid": "the-send", "time": since.Unix() + 600, "abandoned": false})
	if found, err := wallet.FindSend(ctx, payinTestZecDeposit, 150_000_000, since); err != nil || found == nil || found.TxId != "the-send" || found.Failed {
		t.Fatalf("the send: %+v %v", found, err)
	}
	zecd.history[len(zecd.history)-1]["abandoned"] = true
	if found, err := wallet.FindSend(ctx, payinTestZecDeposit, 150_000_000, since); err != nil || found == nil || !found.Failed {
		t.Fatalf("an abandoned send: %+v %v", found, err)
	}
}

// The spending monero-wallet-rpc's history settles a send whose outcome was
// unknown: the fee came out of the one output, so its amount and the fee make
// the amount sent. A failed transfer is failed.
func TestPayinMoneroWalletFindsItsSend(t *testing.T) {
	ctx := context.Background()
	since := time.Date(2027, 1, 18, 0, 5, 0, 0, time.UTC)
	transfer := func(txId string, address string, amount int64, fee int64, at time.Time) string {
		return fmt.Sprintf(`{"txid":"%s","amount":%d,"fee":%d,"timestamp":%d,"destinations":[{"address":"%s","amount":%d}]}`, txId, amount, fee, at.Unix(), address, amount)
	}
	others := strings.Join([]string{
		transfer("another-address", "elsewhere", 1_499_970_000_000, 30_000_000, since.Add(time.Minute)),
		transfer("another-amount", payinTestAsbMonero, 1_399_970_000_000, 30_000_000, since.Add(time.Minute)),
		transfer("weeks-before", payinTestAsbMonero, 1_499_970_000_000, 30_000_000, since.AddDate(0, 0, -14)),
	}, ",")
	answer := func(pending string, failed string) string {
		return `{"id":"0","jsonrpc":"2.0","result":{"in":[` + transfer("a-receive", payinTestAsbMonero, 1_500_000_000_000, 0, since.Add(time.Minute)) + `],"out":[` + others + `],"pending":[` + pending + `],"failed":[` + failed + `]}}`
	}
	wallet := func(answer string) *payinMoneroWallet {
		daemon := newFakeRelayedDaemon(t, cryptoRpcAuthDigest, 0, map[string]string{"get_transfers": answer})
		return newPayinMoneroWallet(&payinSweepRpc{RpcUrl: daemon.server.URL, User: fakeRelayedUser, Password: fakeRelayedPassword})
	}
	if found, err := wallet(answer("", "")).FindSend(ctx, payinTestAsbMonero, 150_000_000, since); err != nil || found != nil {
		t.Fatalf("found %+v %v in a history without the send", found, err)
	}
	theSend := transfer("the-send", payinTestAsbMonero, 1_499_970_000_000, 30_000_000, since.Add(10*time.Minute))
	if found, err := wallet(answer(theSend, "")).FindSend(ctx, payinTestAsbMonero, 150_000_000, since); err != nil || found == nil || found.TxId != "the-send" || found.Failed {
		t.Fatalf("the send: %+v %v", found, err)
	}
	if found, err := wallet(answer("", theSend)).FindSend(ctx, payinTestAsbMonero, 150_000_000, since); err != nil || found == nil || !found.Failed {
		t.Fatalf("a failed send: %+v %v", found, err)
	}
}

// A send whose outcome was unknown settles itself once the wallet's history
// shows it: the coin's transfers go on, and nothing is sent twice. One the
// history never shows keeps the coin stopped until an operator settles it;
// settled as never sent, its amount goes with the next week's transfer.
func TestPayinSweepUnknownSendSettlesItself(t *testing.T) {
	_, shadowEnd := payinSweepShadowWeek(payinTestStart)
	nextWeek := shadowEnd.AddDate(0, 0, 7)

	h := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	h.cfg.Enabled = map[string]bool{"zec": true}
	h.approved()
	h.receipt(model.CryptoAssetZec, 500_000_000, 200, payinTestStart.Add(time.Hour))
	h.zec.spendable, h.zec.unknown, h.zec.sentAnyway = 500_000_000, true, true
	if _, err := h.runErr(shadowEnd.Add(time.Minute)); err == nil {
		t.Fatal("an unknown send did not fail the run")
	}
	h.zec.unknown = false
	h.run(shadowEnd.Add(time.Hour))
	state := h.state(model.PayinSweepModeLive)
	if len(h.zec.sent) != 1 || state.Stopped["zec"] != "" || state.Transfers[0].Stage != payinSweepTransferSent || state.Transfers[0].TxId != "tx-1" {
		t.Fatalf("zec sends %v, stopped %v, transfers %+v", h.zec.sent, state.Stopped, state.Transfers[0])
	}
	h.receipt(model.CryptoAssetZec, 100_000_000, 40, nextWeek.Add(-time.Hour))
	h.zec.spendable = 100_000_000
	h.run(nextWeek.Add(time.Hour))
	if len(h.zec.sent) != 2 || h.zec.sent[1] != payinTestZecDeposit+" 100000000" {
		t.Fatalf("the next week's zec sends %v", h.zec.sent)
	}

	never := newPayinTestHarness(t, payinTestYaml("shadow", "", ""), true)
	never.cfg.Enabled = map[string]bool{"zec": true}
	never.approved()
	never.receipt(model.CryptoAssetZec, 500_000_000, 200, payinTestStart.Add(time.Hour))
	never.zec.spendable, never.zec.unknown = 500_000_000, true
	never.runErr(shadowEnd.Add(time.Minute))
	never.zec.unknown = false
	never.run(shadowEnd.Add(time.Hour))
	stopped := never.state(model.PayinSweepModeLive)
	id := stopped.Transfers[0].Id
	if stopped.Transfers[0].Stage != payinSweepTransferUnknown || !strings.Contains(stopped.Stopped["zec"], "bringyourctl payins settle --transfer "+id) {
		t.Fatalf("stopped %v, transfers %+v", stopped.Stopped, stopped.Transfers[0])
	}
	if err := settlePayinSweepTransferById(stopped, "zec/none", "", true, shadowEnd.Add(2*time.Hour)); err == nil {
		t.Fatal("settled a transfer that does not exist")
	}
	if err := settlePayinSweepTransferById(stopped, id, "", true, shadowEnd.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := settlePayinSweepTransferById(stopped, id, "", true, shadowEnd.Add(2*time.Hour)); err == nil {
		t.Fatal("settled a transfer twice")
	}
	encoded, _ := json.Marshal(stopped)
	never.store.SaveState(context.Background(), model.PayinSweepModeLive, encoded, never.store.versions[model.PayinSweepModeLive])
	never.run(nextWeek.Add(time.Hour))
	if len(never.zec.sent) != 2 || never.zec.sent[1] != payinTestZecDeposit+" 500000000" {
		t.Fatalf("after settling as never sent, zec sends %v", never.zec.sent)
	}
}

// With no start in payins.yml, the first run sets one: the first Monday
// 00:00 UTC at or after it, kept in the shadow state, so later runs, the
// status and the approval read the same start. Live waits for the shadow week
// that follows it. Before any run there is no start, and a live config is
// refused.
func TestPayinSweepStartDefaultsToTheMondayAfterTheFirstRun(t *testing.T) {
	noStart := strings.Replace(payinTestYaml("shadow", "", ""), "  start: "+payinTestStart.Format(time.RFC3339)+"\n", "", 1)
	h := newPayinTestHarness(t, noStart, true)
	h.cfg.Enabled = map[string]bool{"btc": true}
	if !h.cfg.Start.IsZero() {
		t.Fatalf("a config without a start parsed one: %s", h.cfg.Start)
	}
	// a Wednesday
	firstRun := time.Date(2027, 1, 6, 15, 0, 0, 0, time.UTC)
	monday := time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC)
	h.run(firstRun)
	if !h.cfg.Start.Equal(monday) || !h.cfg.StartAutomatic || !h.state(model.PayinSweepModeShadow).AutoStart.Equal(monday) {
		t.Fatalf("start %s (automatic %t), shadow state's %s", h.cfg.Start, h.cfg.StartAutomatic, h.state(model.PayinSweepModeShadow).AutoStart)
	}

	// a config read afresh, weeks on, reads the same start
	reread := func() *payinSweepConfig {
		cfg, err := parsePayinSweepConfig([]byte(noStart), []byte(payinTestCoinbaseYaml), []byte(payinTestDemandYaml))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Enabled = map[string]bool{"btc": true}
		return cfg
	}
	h.cfg = reread()
	h.run(monday.AddDate(0, 0, 3))
	if !h.cfg.Start.Equal(monday) {
		t.Fatalf("a later run's start %s", h.cfg.Start)
	}
	readOnly := reread()
	if err := payinSweepResolveStart(context.Background(), readOnly, h.store, nil, monday.AddDate(0, 1, 0), false); err != nil || !readOnly.Start.Equal(monday) {
		t.Fatalf("the status's start %s %v", readOnly.Start, err)
	}

	// approved on that start, live waits for its shadow week to end
	h.cfg = reread()
	h.run(monday.AddDate(0, 0, 3))
	h.approved()
	if result := h.run(monday.AddDate(0, 0, 4)); result.Mode != model.PayinSweepModeShadow || !strings.Contains(result.Waiting, "shadow week") {
		t.Fatalf("inside the shadow week: %+v", result)
	}
	if result := h.run(monday.AddDate(0, 0, 7).Add(time.Hour)); result.Mode != model.PayinSweepModeLive || result.Refused != "" {
		t.Fatalf("after the shadow week: %+v", result)
	}

	// before any run, the status reads no start, and live is refused
	fresh := reread()
	fresh.Mode, fresh.ApprovedConfigSha256 = model.PayinSweepModeLive, fresh.approvalHash()
	if err := payinSweepResolveStart(context.Background(), fresh, newFakePayinStore(), nil, firstRun, false); err != nil || !fresh.Start.IsZero() {
		t.Fatalf("a read before any run set the start %s %v", fresh.Start, err)
	}
	if mode, refused, _ := decidePayinSweepMode(fresh, firstRun); mode != "" || !strings.Contains(refused, "start") {
		t.Fatalf("a live config without a start: mode %q, refused %q", mode, refused)
	}
}

// payins.yml's defaults: an empty file, or one with no coins, sweeps every
// exchange coin in shadow mode; a wallet coin's block turns that coin on;
// enabled: false turns a coin off; a config that turns every coin off is
// refused.
func TestPayinSweepConfigDefaultsSweepEveryConfiguredCoin(t *testing.T) {
	exchangeCoins := []string{"btc", "eth", "sol", "tao", "usdc"}
	for _, raw := range []string{"", "payins: {}\n", "payins:\n  coins: {}\n"} {
		cfg, err := parsePayinSweepConfig([]byte(raw), nil, []byte(payinTestDemandYaml))
		if err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
		if cfg.Mode != model.PayinSweepModeShadow || !cfg.Start.IsZero() || len(cfg.Enabled) != len(exchangeCoins) || cfg.XmrAsb != nil {
			t.Fatalf("%q: %+v", raw, cfg)
		}
		for _, coin := range exchangeCoins {
			if !cfg.Enabled[coin] {
				t.Fatalf("%q: %s is not on", raw, coin)
			}
		}
	}
	withZec := "payins:\n  coins:\n    btc: {enabled: false}\n    zec:\n      coinbase_deposit_address: " + payinTestZecDeposit + "\n"
	cfg, err := parsePayinSweepConfig([]byte(withZec), nil, []byte(payinTestDemandYaml))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Enabled["btc"] || !cfg.Enabled["zec"] || !cfg.Enabled["eth"] || cfg.Enabled["xmr"] || cfg.ZecDepositAddress != payinTestZecDeposit {
		t.Fatalf("a zec block and btc off: %+v", cfg)
	}
	allOff := "payins:\n  coins:\n"
	for _, coin := range exchangeCoins {
		allOff += "    " + coin + ": {enabled: false}\n"
	}
	if _, err := parsePayinSweepConfig([]byte(allOff), nil, []byte(payinTestDemandYaml)); err == nil || !strings.Contains(err.Error(), "enables no coin") {
		t.Fatalf("every coin off: %v", err)
	}
}

// XMR goes to the swap venue daily, so the venue on the validator's host holds
// about a day's pay-ins (owner 2026-12-10: keep its balances minimal); ZEC goes
// to the exchange weekly.
func TestPayinSweepXmrGoesToTheVenueDaily(t *testing.T) {
	h := newPayinTestHarness(t, payinTestYaml("shadow", "", payinTestAsbYaml), true)
	h.cfg.Enabled = map[string]bool{"xmr": true, "zec": true}
	h.approved()
	_, shadowEnd := payinSweepShadowWeek(payinTestStart)
	// $300 of each in the shadow week: each cap is $600 a week
	h.receipt(model.CryptoAssetXmr, 2_000_000_000_000, 300, payinTestStart.Add(time.Hour))
	h.receipt(model.CryptoAssetZec, 750_000_000, 300, payinTestStart.Add(time.Hour))
	h.xmr.spendable, h.zec.spendable = 1_000_000_000, 1_000_000_000
	h.run(shadowEnd.Add(time.Hour))
	if len(h.xmr.sent) != 1 || len(h.zec.sent) != 1 {
		t.Fatalf("Monday: xmr sends %v, zec sends %v", h.xmr.sent, h.zec.sent)
	}
	h.receipt(model.CryptoAssetXmr, 1_000_000_000_000, 150, shadowEnd.Add(20*time.Hour))
	h.receipt(model.CryptoAssetZec, 250_000_000, 100, shadowEnd.Add(20*time.Hour))
	h.run(shadowEnd.Add(25 * time.Hour))
	h.run(shadowEnd.Add(26 * time.Hour))
	if len(h.xmr.sent) != 2 || h.xmr.sent[1] != payinTestAsbMonero+" 100000000" {
		t.Fatalf("Tuesday: xmr sends %v", h.xmr.sent)
	}
	if len(h.zec.sent) != 1 {
		t.Fatalf("Tuesday: zec sends %v, want the week's one", h.zec.sent)
	}
	state := h.state(model.PayinSweepModeLive)
	if week := payinSweepWeek(shadowEnd); state.CommittedMicro[week+"/xmr"] != 450_000_000 || state.WalletBase8["zec"] != 250_000_000 {
		t.Fatalf("committed %v, zec waiting %d", state.CommittedMicro, state.WalletBase8["zec"])
	}
}

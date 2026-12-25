package controller

// The wallet, Circle transfer and pay-data routes' refusals declare their
// statuses, now that the router answers an undeclared error with a fixed 500.
// The apps show the wallet refusals' text as the reason a wallet was refused.

import (
	"errors"
	"net/http"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

func TestCreateAccountWalletRefusesInvalidWalletsAsBadRequest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		clientSession := session.Testing_CreateClientSession(tb.Context(), &session.ByJwt{NetworkId: server.NewId()})
		defer clientSession.Cancel()
		_, err := CreateAccountWalletExternal(&model.CreateAccountWalletExternalArgs{Blockchain: "BTC"}, clientSession)
		requireRefusalAnswer(tb, err, http.StatusBadRequest, "invalid blockchain, use SOL, MATIC, or TAO")
		_, err = CreateAccountWalletExternal(&model.CreateAccountWalletExternalArgs{Blockchain: "SOL", WalletAddress: "1234"}, clientSession)
		requireRefusalAnswer(tb, err, http.StatusBadRequest, "invalid wallet address: a Solana address is a base58 public key of 32 bytes")
	})
}

// USDC provider payouts ended (owner decisions 2026-11-12 and 2026-11-13).
// Every selection is refused with a 400, a Solana or Polygon wallet of the
// network on its chain too; before, those were selected. The wallet selected
// while payouts ran is still the one apps read.
func TestSetPayoutWalletRefusesEverySelectionAsBadRequest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		networkId := server.NewId()
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId})
		defer clientSession.Cancel()
		legacyWalletId := model.CreateAccountWalletExternal(clientSession, &model.CreateAccountWalletExternalArgs{NetworkId: networkId, Blockchain: "SOL", WalletAddress: walletAddressTestSolana("legacy payout"), DefaultTokenType: "USDC"})
		taoWalletId := model.CreateAccountWalletExternal(clientSession, &model.CreateAccountWalletExternalArgs{NetworkId: networkId, Blockchain: model.TAO.String(), WalletAddress: "synthetic-tao-address"})
		if legacyWalletId == nil || taoWalletId == nil {
			tb.Fatal("no synthetic wallet")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO payout_wallet (network_id, wallet_id) VALUES ($1, $2)`, networkId, *legacyWalletId))
		})
		solanaWallet, err := CreateAccountWalletExternal(&model.CreateAccountWalletExternalArgs{Blockchain: "SOL", WalletAddress: walletAddressTestSolana("payout"), DefaultTokenType: "USDC"}, clientSession)
		if err != nil {
			tb.Fatal(err)
		}
		polygonWallet, err := CreateAccountWalletExternal(&model.CreateAccountWalletExternalArgs{Blockchain: "MATIC", WalletAddress: walletAddressTestPolygon("payout"), DefaultTokenType: "USDC"}, clientSession)
		if err != nil {
			tb.Fatal(err)
		}
		for _, walletId := range []server.Id{solanaWallet.WalletId, polygonWallet.WalletId, *taoWalletId, server.NewId()} {
			_, err := SetPayoutWallet(model.SetPayoutWalletArgs{WalletId: walletId}, clientSession)
			requireRefusalAnswer(tb, err, http.StatusBadRequest, "USDC payouts have ended, so a payout wallet is no longer used.")
		}
		if result, err := GetPayoutWallet(clientSession); err != nil || result.WalletId == nil || *result.WalletId != *legacyWalletId {
			tb.Fatal("the wallet selected while payouts ran is not the one apps read", result, err)
		}
	})
}

func TestCircleTransferRefusesMalformedRequestsAsBadRequest(t *testing.T) {
	f := newCustomerTransferFixture(t, func(*http.Request) (*http.Response, error) {
		return nil, errors.New("unexpected external call")
	})
	_, err := WalletCircleTransferOut(&WalletCircleTransferOutArgs{Terms: true, ToAddress: "synthetic-destination", AmountUsdcNanoCents: 1000}, f.owner)
	requireRefusalAnswer(t, err, http.StatusBadRequest, "customer transfer requires a caller-retained request_id; reuse it for every retry")
	f.args.Terms = false
	_, err = WalletCircleTransferOut(f.args, f.owner)
	requireRefusalAnswer(t, err, http.StatusBadRequest, "transfer requires accepted terms and an exact bounded destination")
	f.args.Terms = true
	f.args.AmountUsdcNanoCents = 1001
	_, err = WalletCircleTransferOut(f.args, f.owner)
	requireRefusalAnswer(t, err, http.StatusBadRequest, "USDC transfer requires a positive exact six-decimal amount")
}

// A retry names the retained request with other terms.
func TestCircleTransferRefusesChangedTermsAsConflict(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		f := newCustomerTransferFixture(tb, func(*http.Request) (*http.Response, error) {
			return nil, errors.New("synthetic-transport-detail")
		})
		// the first call retains the request, with an unknown outcome
		if _, err := WalletCircleTransferOut(f.args, f.owner); !errors.Is(err, ErrCircleTransferUnknown) {
			tb.Fatal(err)
		}
		f.args.ToAddress = "different-destination"
		_, err := WalletCircleTransferOut(f.args, f.owner)
		requireRefusalAnswer(tb, err, http.StatusConflict, "customer transfer request ID already binds different immutable terms")
	})
}

// The customer has no wallet a transfer can come from.
func TestCircleTransferRefusesNoWalletAsConflict(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		f := newCustomerTransferFixture(tb, nil)
		f.client.core.readHooks.do = func(*http.Request) (*http.Response, error) {
			return customerTransferResponse(200, map[string]any{"data": map[string]any{"wallets": []any{}}}), nil
		}
		_, err := WalletCircleTransferOut(f.args, f.owner)
		requireRefusalAnswer(tb, err, http.StatusConflict, "no transferable customer wallet")
	})
}

// Circle's answer to the submit is lost. Its transport error was sent after
// the retry instruction, joined to it.
func TestCircleTransferUnknownOutcomeHidesItsCause(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		f := newCustomerTransferFixture(tb, func(*http.Request) (*http.Response, error) {
			return nil, errors.New("synthetic-transport-detail")
		})
		_, err := WalletCircleTransferOut(f.args, f.owner)
		requireRefusalAnswer(tb, err, http.StatusInternalServerError, ErrCircleTransferUnknown.Error())
	})
}

func TestPayDataLookupsRefuseAnExhaustedAddressAsTooManyRequests(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		previous := payDataLookupLimiter
		payDataLookupLimiter = &payDataIpLimiter{limitPerMinute: 0}
		defer func() { payDataLookupLimiter = previous }()
		clientSession := session.Testing_CreateClientSession(tb.Context(), nil)
		defer clientSession.Cancel()
		clientSession.ClientAddress = "192.0.2.61:4500"
		_, err := PayDataNetworkLookup(&PayDataNetworkLookupArgs{NetworkName: "synthetic-network"}, clientSession)
		requireRefusalAnswer(tb, err, http.StatusTooManyRequests, "Too many lookups from this address. Try again in a minute.")
		_, err = PayDataSolanaStatus(&PayDataSolanaStatusArgs{Reference: solanaSyntheticReference("exhausted address")}, clientSession)
		requireRefusalAnswer(tb, err, http.StatusTooManyRequests, "Too many status checks from this address. Try again in a minute.")
		// a reference no intent can have is answered before the limit: it is
		// looked up nowhere
		status, err := PayDataSolanaStatus(&PayDataSolanaStatusArgs{Reference: "synthetic-reference"}, clientSession)
		if err != nil || status.Status != PayDataSolanaStatusUnknown {
			tb.Fatalf("an impossible reference is answered %+v, %v", status, err)
		}
	})
}

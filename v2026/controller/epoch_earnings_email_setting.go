package controller

// The account Settings switch for the epoch earnings email (owner,
// 2026-12-09: "Keep it, add a toggle (Recommended)"): the earnings email
// (epoch_earnings_email.go) is a subscribed stream its recipient can stop with
// one click (email_unsubscribe.go), and this is how the account turns it back
// on, or off, itself.
//
// The email goes to the network admin's login when it is an email address,
// and the opt-out is the address's row in email_unsubscribe for the
// epoch_earnings stream (model.AddEmailUnsubscribe), the same row the
// one-click link records and the send checks (dbEmailUnsubscribeGate). Off
// records the row, on removes it, so the next earnings email goes out again.
// A network whose admin signs in another way (a seed phrase, a wallet, a phone
// or as a guest) gets no earnings email, so the setting does not apply and a
// change is refused with no_email_login.
//
// The routes follow the product-updates preference's
// (account_preferences_controller.go): GET /preferences/epoch-earnings-email
// serves any credential of the network, as GET /preferences does, and
// POST /preferences/set-epoch-earnings-email is an app admin route, as
// POST /preferences/set-preferences is. A change sends no email, so unlike the
// product-updates address's confirmation it has no limit of its own.

import (
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The refusal a change can carry (sdk EarningsEmailError*).
const (
	// the network has no email login, so it gets no earnings email and
	// nothing changed
	epochEarningsEmailErrorNoEmailLogin = "no_email_login"
)

// The setting as the Settings row draws it.
type EpochEarningsEmailResult struct {
	// the network's admin signs in with an email, where the earnings email
	// goes; without one no earnings email is sent and the setting does not
	// apply
	EmailLogin bool `json:"email_login"`
	// the earnings email goes to the email login: its address has not turned
	// it off
	EpochEarningsEmail bool `json:"epoch_earnings_email"`
}

type EpochEarningsEmailSetArgs struct {
	// true turns the earnings email on, false turns it off
	EpochEarningsEmail bool `json:"epoch_earnings_email"`
}

// The setting after the change, or as it is with a refusal.
type EpochEarningsEmailSetResult struct {
	EmailLogin         bool                        `json:"email_login"`
	EpochEarningsEmail bool                        `json:"epoch_earnings_email"`
	Error              *EpochEarningsEmailSetError `json:"error,omitempty"`
}

type EpochEarningsEmailSetError struct {
	// no_email_login
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

// GET /preferences/epoch-earnings-email: the network's earnings email setting.
func EpochEarningsEmailGet(clientSession *session.ClientSession) (*EpochEarningsEmailResult, error) {
	ctx := clientSession.Ctx
	address, ok := model.GetNetworkEmailLogin(ctx, clientSession.ByJwt.NetworkId)
	if !ok {
		return &EpochEarningsEmailResult{}, nil
	}
	return &EpochEarningsEmailResult{
		EmailLogin:         true,
		EpochEarningsEmail: !model.HasEmailUnsubscribe(ctx, address, string(EmailUnsubscribeStreamEpochEarnings)),
	}, nil
}

// POST /preferences/set-epoch-earnings-email: on removes the email login's
// opt-out of the earnings email, off records it. A repeat of either changes
// nothing. The result is the setting read back after the change.
func EpochEarningsEmailSet(
	args *EpochEarningsEmailSetArgs,
	clientSession *session.ClientSession,
) (*EpochEarningsEmailSetResult, error) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	stream := string(EmailUnsubscribeStreamEpochEarnings)

	address, ok := model.GetNetworkEmailLogin(ctx, networkId)
	if !ok {
		return &EpochEarningsEmailSetResult{
			Error: &EpochEarningsEmailSetError{Code: epochEarningsEmailErrorNoEmailLogin},
		}, nil
	}
	state := "off"
	if args.EpochEarningsEmail {
		state = "on"
	}
	server.Tx(ctx, func(tx server.PgTx) {
		changed := false
		if args.EpochEarningsEmail {
			changed = model.RemoveEmailUnsubscribeInTx(tx, ctx, address, stream)
		} else {
			changed = model.AddEmailUnsubscribeInTx(tx, ctx, address, stream, server.NowUtc())
		}
		if changed {
			model.RecordAccountChangeInTx(tx, ctx, networkId, model.AccountChangeTrail{
				Change: model.AccountChangeEpochEarningsEmail,
				New:    state,
			})
		}
	})
	// the line names the network, never the address
	glog.Infof("[email]network %s turned the epoch earnings email %s in settings\n", networkId, state)

	return &EpochEarningsEmailSetResult{
		EmailLogin:         true,
		EpochEarningsEmail: !model.HasEmailUnsubscribe(ctx, address, stream),
	}, nil
}

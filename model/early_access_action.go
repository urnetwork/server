// The network credential owns both actions. Redis replays a keyed retry before
// it can spend another attempt, and the table's natural key protects the row
// even when callers send no key.
package model

import (
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The body never identifies another network.
type EarlyAccessArgs struct {
	Program string `json:"program"`
}

// A stable code for clients and a short fallback message.
type EarlyAccessError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Success is empty. Read the plan for current membership.
type EarlyAccessResult struct {
	Error *EarlyAccessError `json:"error,omitempty"`
}

// The budgets are separate so that requests cannot prevent leaving.
type EarlyAccessActionSettings struct {
	// Maximum attempts of either action per network in Window. Zero refuses all.
	AttemptLimit int
	// A rolling hour allows corrections and retries while bounding churn.
	Window time.Duration
}

// Each caller owns its settings.
func DefaultEarlyAccessActionSettings() *EarlyAccessActionSettings {
	return &EarlyAccessActionSettings{AttemptLimit: 10, Window: time.Hour}
}

// Repeating the request keeps the existing place or membership.
func RequestEarlyAccess(args *EarlyAccessArgs, clientSession *session.ClientSession) (*EarlyAccessResult, error) {
	return changeEarlyAccess(args, clientSession, false, DefaultEarlyAccessActionSettings())
}

// Repeating a leave when already out has no effect.
func LeaveEarlyAccess(args *EarlyAccessArgs, clientSession *session.ClientSession) (*EarlyAccessResult, error) {
	return changeEarlyAccess(args, clientSession, true, DefaultEarlyAccessActionSettings())
}

// Budget only open programs, by network. Neither action needs a caller address.
func changeEarlyAccess(args *EarlyAccessArgs, clientSession *session.ClientSession, leave bool, settings *EarlyAccessActionSettings) (*EarlyAccessResult, error) {
	refuse := func(code, message string) (*EarlyAccessResult, error) {
		return &EarlyAccessResult{Error: &EarlyAccessError{Code: code, Message: message}}, nil
	}
	if !networkEmbedUserSession(clientSession) {
		return refuse("not_sign_in_token", "Sign in to manage the beta.")
	}
	program := EarlyAccess().Program(args.Program)
	if program == nil || !program.Open() {
		return refuse("closed", "This beta is unavailable.")
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	action := "early_access_request"
	if leave {
		action = "early_access_leave"
	}
	if err := CheckAndRecordAccountActionRateLimit(ctx, networkId, action, settings.AttemptLimit, settings.Window); err != nil {
		return refuse("rate_limited", "Please try again later.")
	}
	if clientSession.ByJwt.LagGuest || !HasAnyAuthMethod(ctx, clientSession.ByJwt.UserId) {
		return refuse("guest", "Create an account to join the beta.")
	}
	if leave {
		if access := LeaveNetworkEarlyAccess(ctx, networkId, program.Program); access != nil {
			from := "waitlist"
			if access.Admitted() {
				from = "beta"
			}
			earlyAccessLeaves.WithLabelValues(program.Program, from).Inc()
			updateEarlyAccessWaiting(ctx, program.Program)
		}
	} else if _, joined, err := RequestNetworkEarlyAccess(ctx, networkId, program.Program, server.NowUtc()); err != nil {
		return nil, err
	} else if joined {
		earlyAccessRequests.WithLabelValues(program.Program).Inc()
		updateEarlyAccessWaiting(ctx, program.Program)
	}
	return &EarlyAccessResult{}, nil
}

package model

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

// Sign-ups by kind and result, for every kind NetworkCreate takes. The
// seed-phrase sign-ups have metrics of their own, which say what each budget
// decided (network_create_source_limit.go).

// The sign-in an account is made with, as a metric label value: a closed set.
type networkSignupKind string

const (
	networkSignupSeedphrase networkSignupKind = "seedphrase"
	networkSignupWallet     networkSignupKind = "wallet"
	networkSignupEmail      networkSignupKind = "email"
	networkSignupPhone      networkSignupKind = "phone"
	networkSignupGoogle     networkSignupKind = "google"
	networkSignupApple      networkSignupKind = "apple"
	networkSignupMicrosoft  networkSignupKind = "microsoft"
	networkSignupX          networkSignupKind = "x"
)

var networkSignupKinds = []networkSignupKind{
	networkSignupSeedphrase,
	networkSignupWallet,
	networkSignupEmail,
	networkSignupPhone,
	networkSignupGoogle,
	networkSignupApple,
	networkSignupMicrosoft,
	networkSignupX,
}

// What became of a sign-up, as a metric label value: a closed set.
type networkSignupResult string

const (
	// the account was made
	networkSignupAllowed networkSignupResult = "allowed"
	// one of the sign-up rate limits refused it
	networkSignupLimited networkSignupResult = "limited"
)

var networkSignupResults = []networkSignupResult{
	networkSignupAllowed,
	networkSignupLimited,
}

var networkSignupsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Name:      "signups_total",
		Help:      "Sign-ups by kind (seedphrase, wallet, email, phone, google, apple, microsoft, x) and result: allowed, the account was made (an email or phone account before its address is confirmed), or limited, one of the sign-up rate limits refused it. A sign-up refused for anything else is not counted.",
	},
	[]string{"kind", "result"},
)

func init() {
	// every kind and result from the start, so none reads as one that does not
	// report
	for _, kind := range networkSignupKinds {
		for _, result := range networkSignupResults {
			networkSignupsCounter.WithLabelValues(string(kind), string(result))
		}
	}
	prometheus.MustRegister(networkSignupsCounter)
}

// Counts what NetworkCreate answered a sign-up. Limited is every refusal by
// the auth attempt, address, source network and extender budgets, which all
// return a rateLimitError. Not counted: any other refusal, such as a mistake in
// the form or a name that is taken, a failure, and a paid agent sign-up over
// the paid sign-ups' daily budget, which has a refusal and a counter of its own
// (controller/agent_signup.go).
func noteNetworkSignup(networkCreate *NetworkCreateArgs, createResult *NetworkCreateResult, err error) {
	var result networkSignupResult
	var limited *rateLimitError
	switch {
	case errors.As(err, &limited):
		result = networkSignupLimited
	case err == nil && createResult != nil && createResult.Error == nil && createResult.Network != nil:
		result = networkSignupAllowed
	default:
		return
	}
	if kind, ok := networkSignupKindOf(networkCreate); ok {
		networkSignupsCounter.WithLabelValues(string(kind), string(result)).Inc()
	}
}

// The kind of a sign-up, by the sign-in NetworkCreate uses when a request
// carries several: email or phone, then a sign-in token with its type, then a
// wallet, and a seed phrase when it carries none. ok is false for a request
// that names none of the kinds, which makes no account.
func networkSignupKindOf(networkCreate *NetworkCreateArgs) (kind networkSignupKind, ok bool) {
	switch {
	case networkCreate.UserAuth != nil:
		switch _, userAuthType := NormalUserAuthV1(networkCreate.UserAuth); userAuthType {
		case UserAuthTypeEmail:
			return networkSignupEmail, true
		case UserAuthTypePhone:
			return networkSignupPhone, true
		}
	case networkCreate.AuthJwt != nil && networkCreate.AuthJwtType != nil:
		switch *networkCreate.AuthJwtType {
		case AuthTypeGoogle:
			return networkSignupGoogle, true
		case AuthTypeApple:
			return networkSignupApple, true
		case AuthTypeMicrosoft:
			return networkSignupMicrosoft, true
		case AuthTypeX:
			return networkSignupX, true
		}
	case networkCreate.WalletAuth != nil:
		return networkSignupWallet, true
	case networkCreate.AuthJwt == nil:
		return networkSignupSeedphrase, true
	}
	return "", false
}

package model

import (
	"errors"
	"fmt"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func networkSignupCount(kind networkSignupKind, result networkSignupResult) float64 {
	return testutil.ToFloat64(networkSignupsCounter.WithLabelValues(string(kind), string(result)))
}

// The sum over every kind and result.
func networkSignupTotal() (total float64) {
	for _, kind := range networkSignupKinds {
		for _, result := range networkSignupResults {
			total += networkSignupCount(kind, result)
		}
	}
	return
}

// Each request is counted under the sign-in NetworkCreate uses for it, also
// when it carries several, and one that names no known sign-in under none.
func TestNetworkSignupKindOf(t *testing.T) {
	token := "token"
	wallet := &WalletAuthArgs{}
	of := func(value string) *string { return &value }
	for _, c := range []struct {
		name string
		args NetworkCreateArgs
		want networkSignupKind
	}{
		{name: "no sign-in", args: NetworkCreateArgs{}, want: networkSignupSeedphrase},
		{name: "wallet", args: NetworkCreateArgs{WalletAuth: wallet}, want: networkSignupWallet},
		{name: "email", args: NetworkCreateArgs{UserAuth: of("Person@Example.com")}, want: networkSignupEmail},
		{name: "phone", args: NetworkCreateArgs{UserAuth: of("+1 415 555 0100")}, want: networkSignupPhone},
		{name: "google", args: NetworkCreateArgs{AuthJwt: &token, AuthJwtType: of(AuthTypeGoogle)}, want: networkSignupGoogle},
		{name: "apple", args: NetworkCreateArgs{AuthJwt: &token, AuthJwtType: of(AuthTypeApple)}, want: networkSignupApple},
		{name: "microsoft", args: NetworkCreateArgs{AuthJwt: &token, AuthJwtType: of(AuthTypeMicrosoft)}, want: networkSignupMicrosoft},
		{name: "x", args: NetworkCreateArgs{AuthJwt: &token, AuthJwtType: of(AuthTypeX)}, want: networkSignupX},
		{name: "email before a token and a wallet", args: NetworkCreateArgs{UserAuth: of("person@example.com"), AuthJwt: &token, AuthJwtType: of(AuthTypeGoogle), WalletAuth: wallet}, want: networkSignupEmail},
		{name: "token before a wallet", args: NetworkCreateArgs{AuthJwt: &token, AuthJwtType: of(AuthTypeApple), WalletAuth: wallet}, want: networkSignupApple},
		{name: "wallet with a token of no type", args: NetworkCreateArgs{AuthJwt: &token, WalletAuth: wallet}, want: networkSignupWallet},
		{name: "neither email nor phone", args: NetworkCreateArgs{UserAuth: of("nobody")}},
		{name: "unknown token type", args: NetworkCreateArgs{AuthJwt: &token, AuthJwtType: of("unknown")}},
		{name: "token of no type", args: NetworkCreateArgs{AuthJwt: &token}},
	} {
		kind, ok := networkSignupKindOf(&c.args)
		if kind != c.want || ok != (c.want != "") {
			t.Errorf("%s: kind = %q, %t, want %q", c.name, kind, ok, c.want)
		}
	}
	// every sign-in token NetworkCreate takes has a kind
	for _, authType := range []AuthType{AuthTypePassword, AuthTypeApple, AuthTypeGoogle, AuthTypeMicrosoft, AuthTypeX, AuthTypeBringYour, AuthTypeGuest, AuthTypeSolana, AuthTypeBittensor, AuthTypeSeedphrase} {
		if _, ok := networkSignupKindOf(&NetworkCreateArgs{AuthJwt: &token, AuthJwtType: of(authType)}); ok != isSsoAuthType(authType) {
			t.Errorf("a sign-in token of type %s: counted = %t, taken = %t", authType, ok, isSsoAuthType(authType))
		}
	}
}

// An account made and a rate limit's refusal are counted once each, under
// their own result. Other refusals and failures are not counted.
func TestNoteNetworkSignupResults(t *testing.T) {
	made := &NetworkCreateResult{Network: &NetworkCreateResultNetwork{}}
	args := &NetworkCreateArgs{WalletAuth: &WalletAuthArgs{}}
	for _, c := range []struct {
		name   string
		result *NetworkCreateResult
		err    error
		want   networkSignupResult
	}{
		{name: "made", result: made, want: networkSignupAllowed},
		{name: "limited", err: maxNetworkCreateAttemptsError(1), want: networkSignupLimited},
		{name: "limited, wrapped", err: fmt.Errorf("sign-up: %w", maxUserAuthAttemptsError(nil)), want: networkSignupLimited},
		{name: "refused", result: &NetworkCreateResult{Error: &NetworkCreateResultError{Message: AgreeToTerms}}},
		{name: "failed", err: errors.New("500 invalid login")},
		{name: "no answer"},
	} {
		before := networkSignupTotal()
		counts := map[networkSignupResult]float64{}
		for _, result := range networkSignupResults {
			counts[result] = networkSignupCount(networkSignupWallet, result)
		}
		noteNetworkSignup(args, c.result, c.err)
		added := 0.0
		for _, result := range networkSignupResults {
			want := 0.0
			if result == c.want {
				want = 1
			}
			added += want
			if got := networkSignupCount(networkSignupWallet, result) - counts[result]; got != want {
				t.Errorf("%s: %s counted %v, want %v", c.name, result, got, want)
			}
		}
		if got := networkSignupTotal() - before; got != added {
			t.Errorf("%s: %v sign-ups counted in all, want %v", c.name, got, added)
		}
	}
}

// Every kind and result is exported from the start, and nothing else is.
func TestNetworkSignupsCounterIsAClosedSet(t *testing.T) {
	if got, want := testutil.CollectAndCount(networkSignupsCounter), len(networkSignupKinds)*len(networkSignupResults); got != want {
		t.Errorf("%d series, want %d", got, want)
	}
}

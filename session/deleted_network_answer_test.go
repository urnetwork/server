package session

import (
	"errors"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server"
)

// The deletion's answer is still the refusal it stands over: a lease, a memory or a proxy that asks which one it is
// decides as before.
func TestADeletedNetworksAnswerStaysTheRefusalItWas(t *testing.T) {
	for _, refusal := range []error{ErrByJwtInactive, ErrSessionRevoked, rejectByJwt(AuthRejectionExpired, "synthetic")} {
		answer := &networkDeletedError{refusal: refusal}
		if !errors.Is(answer, refusal) || !authorizationRejectionDefinitive(answer) || authDependencyUnavailable(answer) || !IsNetworkDeletedRefusal(answer) {
			t.Errorf("%v over %v is no longer the refusal it was", answer, refusal)
		}
		if coded := AuthenticationRefusal(answer); coded == nil || coded.Status != 401 || coded.Code != "network_deleted" {
			t.Errorf("over %v answers %+v", refusal, coded)
		}
		if IsNetworkDeletedRefusal(refusal) {
			t.Errorf("%v alone reads as a deletion", refusal)
		}
	}
	if coded := AuthenticationRefusal(ErrSessionRevoked); coded == nil || coded.Code != "session_revoked" {
		t.Errorf("a revoked session answers %+v", coded)
	}
	if coded := AuthenticationRefusal(ErrByJwtInactive); coded != nil {
		t.Errorf("a plain refusal answers %+v", coded)
	}
}

// Which refusals a deletion may be why of. A signature that didn't hold is none, nor a store that didn't answer.
func TestWhichRefusalsAskForADeletion(t *testing.T) {
	for _, c := range []struct {
		name    string
		refusal error
		asks    bool
	}{
		{name: "no live row", refusal: ErrByJwtInactive, asks: true},
		{name: "a session that was ended", refusal: ErrSessionRevoked, asks: true},
		{name: "expired", refusal: rejectByJwt(AuthRejectionExpired, "synthetic"), asks: true},
		{name: "a signature", refusal: rejectByJwt(AuthRejectionSignature, "synthetic")},
		{name: "a claim", refusal: rejectByJwtClaims(AuthRejectionInvalidClaims, "synthetic")},
		{name: "unavailable", refusal: ErrAuthUnavailable},
		{name: "revoked, over a store that failed", refusal: errors.Join(ErrSessionRevoked, ErrSessionStoreUnavailable)},
		{name: "none"},
	} {
		if asks := deletedNetworkRefusal(c.refusal); asks != c.asks {
			t.Errorf("%s asks %t, want %t", c.name, asks, c.asks)
		}
	}
}

// Every claim a sign-in token is minted with has to be there and hold; only its exp may have passed, within the limit.
func TestATokenThatNamesItsNetwork(t *testing.T) {
	now := server.NowUtc()
	const limit = 180 * 24 * time.Hour
	for _, c := range []struct {
		name   string
		change func(byJwt *ByJwt)
		names  bool
	}{
		{name: "as minted", change: func(byJwt *ByJwt) {}, names: true},
		{name: "expired within the limit", change: func(byJwt *ByJwt) { byJwt.ExpiresAt = gojwt.NewNumericDate(now.Add(time.Hour - limit)) }, names: true},
		{name: "expired at the limit", change: func(byJwt *ByJwt) { byJwt.ExpiresAt = gojwt.NewNumericDate(now.Add(-limit)) }},
		{name: "no exp", change: func(byJwt *ByJwt) { byJwt.ExpiresAt = nil }},
		{name: "not valid yet", change: func(byJwt *ByJwt) { byJwt.NotBefore = gojwt.NewNumericDate(now.Add(time.Hour)) }},
		{name: "issued later", change: func(byJwt *ByJwt) { byJwt.IssuedAt = gojwt.NewNumericDate(now.Add(time.Hour)) }},
		{name: "another issuer", change: func(byJwt *ByJwt) { byJwt.Issuer = "synthetic" }},
		{name: "another audience", change: func(byJwt *ByJwt) { byJwt.Audience = gojwt.ClaimStrings{ByJwtAudienceConnect} }},
		{name: "another subject", change: func(byJwt *ByJwt) { byJwt.Subject = server.NewId().String() }},
		{name: "no token id", change: func(byJwt *ByJwt) { byJwt.ID = "" }},
		{name: "no network", change: func(byJwt *ByJwt) { byJwt.NetworkId = server.Id{} }},
	} {
		byJwt := NewByJwt(server.NewId(), server.NewId(), "synthetic", false, false)
		c.change(byJwt)
		if names := namesItsNetwork(defaultByJwtKeyring, byJwt, now, limit); names != c.names {
			t.Errorf("%s names its network %t, want %t", c.name, names, c.names)
		}
	}
}

// What was true for one old token a moment before the deletion is not said to another device after it.
func TestTheDeletedNetworkMemoryKeepsAStandingNetworkForItsTokenAlone(t *testing.T) {
	memory := newDeletedNetworkMemory(2)
	now := time.Now()
	networkId := server.NewId()
	old, device := NewByJwt(networkId, server.NewId(), "synthetic", false, false), NewByJwt(networkId, server.NewId(), "synthetic", false, false)
	memory.rememberStands(old, now.Add(time.Minute))
	if deleted, known := memory.lookup(old, now); deleted || !known {
		t.Errorf("the token that asked reads %t, %t", deleted, known)
	}
	if _, known := memory.lookup(old, now.Add(time.Minute)); known {
		t.Error("it is remembered past its time")
	}
	if _, known := memory.lookup(device, now); known {
		t.Error("another token of the network isn't asked for")
	}
	memory.rememberDeleted(networkId)
	for _, byJwt := range []*ByJwt{old, device} {
		if deleted, known := memory.lookup(byJwt, now); !deleted || !known {
			t.Errorf("after the deletion reads %t, %t", deleted, known)
		}
	}
	for range 5 {
		memory.rememberDeleted(server.NewId())
		memory.rememberStands(NewByJwt(server.NewId(), server.NewId(), "synthetic", false, false), now)
	}
	if 2 < len(memory.deleted) || 2 < len(memory.standsUntil) {
		t.Errorf("the memory holds %d and %d, more than 2", len(memory.deleted), len(memory.standsUntil))
	}
}

package session

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

func limitedSignInTestByJwt(createTime time.Time) *ByJwt {
	return NewByJwtWithCreateTime(server.NewId(), server.NewId(), "limited", createTime, false, false)
}

func pushFullSignInsSince(since time.Time) func() {
	return server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  full_sign_ins_since: %s\n", since.UTC().Format(time.RFC3339)))
}

// The claim is kept by a renewal, a copy and a client made from the sign-in, and
// survives the token.
func TestTheLimitedClaimIsKept(t *testing.T) {
	defer server.Testing_PushSidecarConfig("")()

	full := limitedSignInTestByJwt(server.NowUtc())
	if full.LimitedSignIn() || full.Renew().Limited || full.Client(server.NewId(), server.NewId()).Limited {
		t.Fatal("a full sign-in reads as a limited one")
	}
	limited := limitedSignInTestByJwt(server.NowUtc())
	limited.Limited = true
	client := limited.Client(server.NewId(), server.NewId())
	for name, byJwt := range map[string]*ByJwt{
		"itself":               limited,
		"its renewal":          limited.Renew(),
		"its copy":             limited.clone(),
		"its client":           client,
		"its client's renewal": client.Renew(),
	} {
		if !byJwt.Limited || !byJwt.LimitedSignIn() {
			t.Errorf("%s is no limited sign-in", name)
		}
		parsed, err := ParseByJwt(t.Context(), byJwt.Testing_Sign())
		if err != nil {
			t.Fatal(err)
		}
		if !parsed.LimitedSignIn() {
			t.Errorf("the token of %s is no limited sign-in", name)
		}
	}
}

// A sign-in first made before full_sign_ins_since is limited, whatever renewed it
// since. A time still to come, none and one that does not parse limit nobody.
func TestSignInsFirstMadeBeforeTheTimeAreLimited(t *testing.T) {
	now := server.NowUtc()
	since := now.Add(-time.Hour)
	before := limitedSignInTestByJwt(since.Add(-time.Minute))
	after := limitedSignInTestByJwt(since.Add(time.Minute))
	beforeToken := before.Testing_Sign()
	afterToken := after.Testing_Sign()

	func() {
		defer pushFullSignInsSince(since)()
		if !before.LimitedSignIn() || !before.Renew().LimitedSignIn() ||
			!before.Client(server.NewId(), server.NewId()).LimitedSignIn() || !ByJwtLimitedSignInUnverified(beforeToken) {
			t.Error("a sign-in first made before the time is a full one")
		}
		if after.LimitedSignIn() || ByJwtLimitedSignInUnverified(afterToken) {
			t.Error("a sign-in first made after the time is a limited one")
		}
	}()
	for name, yaml := range map[string]string{
		"no file":            "",
		"no time":            "sidecar:\n  preview_networks: []\n",
		"no RFC 3339 time":   "sidecar:\n  full_sign_ins_since: soon\n",
		"a time still ahead": fmt.Sprintf("sidecar:\n  full_sign_ins_since: %s\n", now.Add(24*time.Hour).Format(time.RFC3339)),
	} {
		func() {
			defer server.Testing_PushSidecarConfig(yaml)()
			if before.LimitedSignIn() || after.LimitedSignIn() || ByJwtLimitedSignInUnverified(beforeToken) {
				t.Errorf("%s limits a sign-in", name)
			}
		}()
	}
}

// A sidecar's credential, an API key's session and an unsigned identity are no
// sign-ins, however old.
func TestOnlySignInsAreLimited(t *testing.T) {
	since := server.NowUtc().Add(-time.Hour)
	defer pushFullSignInsSince(since)()

	sidecarByJwt := limitedSignInTestByJwt(since.Add(-24*time.Hour)).Client(server.NewId(), server.NewId())
	sidecarByJwt.SetStrictExp(true)
	if sidecarByJwt.LimitedSignIn() || ByJwtLimitedSignInUnverified(sidecarByJwt.Testing_Sign()) {
		t.Error("a sidecar's credential is a limited sign-in")
	}
	old := limitedSignInTestByJwt(since.Add(-24 * time.Hour))
	if clientSession := (&ClientSession{ByJwt: old}); !clientSession.LimitedSignIn() {
		t.Error("an old sign-in's session is not limited")
	}
	if clientSession := (&ClientSession{ByJwt: old, ApiKeyAuthenticated: true}); clientSession.LimitedSignIn() {
		t.Error("an API key's session is limited")
	}
	if clientSession := (&ClientSession{ByJwt: old, UnsignedIdentity: true}); clientSession.LimitedSignIn() {
		t.Error("an unsigned identity is limited")
	}
	if (&ClientSession{}).LimitedSignIn() {
		t.Error("a signed-out caller is limited")
	}
	if ByJwtLimitedSignInUnverified("no token") {
		t.Error("what is no token is limited")
	}
}

// The refusal every app reads by its code: 403, never 401.
func TestSignInAgainRequiredIsAStableRefusal(t *testing.T) {
	var refusal *SessionError
	if !errors.As(SignInAgainRequired(), &refusal) || refusal.Status != http.StatusForbidden || refusal.Code != "sign_in_again" {
		t.Fatalf("refusal = %+v", refusal)
	}
	body, ok := refusal.HttpErrorResultBody().(map[string]any)
	if !ok || body["code"] != "sign_in_again" || body["error"] != "Sign in again to do this." {
		t.Fatalf("body = %v", refusal.HttpErrorResultBody())
	}
}

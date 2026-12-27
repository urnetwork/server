package session

import (
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// A terminal's sign-in is one until its end and nothing after it, whatever the leniency of the other tokens.
func TestATerminalsSignInEndsAtItsEnd(t *testing.T) {
	defer server.Testing_PushSidecarConfig("")()
	now := server.NowUtc()
	byJwt := NewByJwt(server.NewId(), server.NewId(), "terminal", false, false)
	if byJwt.TerminalEnd() != nil {
		t.Fatal("an ordinary sign-in has a terminal's end")
	}
	end := now.Add(15*time.Minute + 300*time.Millisecond)
	if err := byJwt.EndTerminalSignIn(end); err != nil {
		t.Fatal(err)
	}
	if held := byJwt.TerminalEnd(); held == nil || end.Before(*held) || end.Sub(*held) >= time.Second {
		t.Fatalf("it ends at %v, asked %v", held, end)
	}
	signed := byJwt.Testing_Sign()
	if !ByJwtTerminalUnverified(signed) || ByJwtTerminalUnverified(NewByJwt(server.NewId(), server.NewId(), "other", false, false).Testing_Sign()) {
		t.Fatal("the token does not say what it is")
	}
	parsed, err := ParseByJwt(t.Context(), signed)
	if err != nil || !parsed.Terminal || !parsed.TerminalEnd().Equal(*byJwt.TerminalEnd()) {
		t.Fatalf("parsed %+v %v", parsed, err)
	}
	if err := validateTerminalSignIn(parsed, end.Add(-2*time.Second)); err != nil {
		t.Errorf("before its end: %v", err)
	}
	for _, after := range []time.Duration{0, time.Second, 24 * time.Hour} {
		if err := validateTerminalSignIn(parsed, end.Truncate(time.Second).Add(after)); err == nil {
			t.Errorf("%s after its end it still signs in", after)
		}
	}
	// what is copied from one ends with it, and no client comes of one
	if renewed := parsed.Renew(); !renewed.Terminal || !renewed.TerminalEnd().Equal(*parsed.TerminalEnd()) {
		t.Errorf("a renewal lasts until %v", renewed.TerminalEnd())
	}
	client := parsed.Client(server.NewId(), server.NewId())
	if !client.Terminal || validateTerminalSignIn(client, now) == nil {
		t.Error("a client made from one is served")
	}
}

func TestATerminalsSignInHasAnEndToCome(t *testing.T) {
	now := server.NowUtc()
	for name, end := range map[string]time.Time{
		"past":                   now.Add(-time.Minute),
		"later than the token's": now.Add(10 * 365 * 24 * time.Hour),
	} {
		byJwt := NewByJwt(server.NewId(), server.NewId(), "terminal", false, false)
		if err := byJwt.EndTerminalSignIn(end); err == nil || byJwt.Terminal {
			t.Errorf("an end that is %s is taken", name)
		}
	}
	client := NewByJwt(server.NewId(), server.NewId(), "terminal", false, false).Client(server.NewId(), server.NewId())
	if err := client.EndTerminalSignIn(now.Add(time.Minute)); err == nil {
		t.Error("a client's credential is made a terminal's sign-in")
	}
	var refusal *SessionError
	if err := TerminalSignInRefused(); !errors.As(err, &refusal) || refusal.Code != TerminalSignInCode || refusal.Status != 403 {
		t.Errorf("the refusal is %v", err)
	}
}

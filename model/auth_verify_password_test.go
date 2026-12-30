package model

import (
	"testing"

	"github.com/urnetwork/server"
)

// The password sent with a code decides only where the code doesn't prove it by
// itself: never without one, and not on the network the code was sent to after
// the sign-up, where a person who stays spends no sign-in try.
func TestSignUpPasswordDecidesOnlyAwayFromTheSignUp(t *testing.T) {
	previousKey := verifyCodeKey
	verifyCodeKey = func() []byte { return []byte("synthetic-verify-code-key") }
	defer func() { verifyCodeKey = previousKey }()

	userId := server.NewId()
	userAuth := "decides@example.com"
	verifyCode := "123456"
	here := [32]byte{1}
	there := [32]byte{2}
	bound := liveVerifyCode{
		userAuthVerifyId: newVerifyCodeId(userId, verifyCode, userAuth, &here),
		verifyCode:       verifyCode,
	}
	resent := liveVerifyCode{
		userAuthVerifyId: newVerifyCodeId(userId, verifyCode, userAuth, nil),
		verifyCode:       verifyCode,
	}
	for _, c := range []struct {
		name      string
		password  string
		code      liveVerifyCode
		clientKey *[32]byte
		want      bool
	}{
		{"on the sign-up's network", "own-password", bound, &here, false},
		{"on another network", "own-password", bound, &there, true},
		{"on another network, none sent", "", bound, &there, false},
		{"a code asked for again elsewhere", "own-password", resent, &there, true},
		{"no client address", "own-password", bound, nil, true},
	} {
		if got := signUpPasswordDecides(c.password, c.code, userId, verifyCode, userAuth, c.clientKey); got != c.want {
			t.Errorf("%s: decides = %t, want %t", c.name, got, c.want)
		}
	}
}

// A proof holds for the sign-up's own address, and for the password that was
// compared: not for an address added later, nor once the password changed or
// was retired.
func TestSignUpPasswordProof(t *testing.T) {
	proven := signUpPasswordProof{passwordHash: []byte("synthetic-hash")}
	signUp := userAuthHold{passwordRow: true, legacy: true, createAuthType: AuthTypePassword, passwordHash: []byte("synthetic-hash")}
	added := userAuthHold{passwordRow: true, createAuthType: AuthTypeSeedphrase, passwordHash: []byte("synthetic-hash")}
	changed := signUp
	changed.passwordHash = []byte("another-hash!!")
	retired := signUp
	retired.passwordHash = nil
	for _, c := range []struct {
		name  string
		proof signUpPasswordProof
		hold  userAuthHold
		want  bool
	}{
		{"the sign-up's own password", proven, signUp, true},
		{"nothing proved", signUpPasswordProof{}, signUp, false},
		{"nothing proved, password retired", signUpPasswordProof{}, retired, false},
		{"an added address", proven, added, false},
		{"the password changed meanwhile", proven, changed, false},
		{"the password was retired meanwhile", proven, retired, false},
	} {
		if got := c.proof.proves(&c.hold); got != c.want {
			t.Errorf("%s: proves = %t, want %t", c.name, got, c.want)
		}
	}
}

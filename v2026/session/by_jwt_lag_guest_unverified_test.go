package session

import (
	"encoding/base64"
	"math/rand/v2"
	"strings"
	"testing"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server/v2026"
)

// The lag guest gate answers false for a token whose claims cannot name the
// claim without decoding them (CPUOPT10.md, api item 8). These tests hold it
// to the answer of the full decode.

// The gate's read before the change: the full decode of every token.
func byJwtLagGuestUnverifiedByDecode(jwtStr string) bool {
	byJwt := &ByJwt{}
	if _, _, err := gojwt.NewParser().ParseUnverified(jwtStr, byJwt); err != nil {
		return false
	}
	return byJwt.LagGuest
}

// A keyring that has read no keys remembers no claims, so the gate reads the
// token itself.
func newByJwtLagGuestTestKeyring() *byJwtKeyring {
	return &byJwtKeyring{}
}

func byJwtLagGuestTestSegment(text string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(text))
}

// Tokens of every shape the gate can see. Names: the claim's in every case,
// with '-' and '_' moved, escaped, with letters outside ASCII that fold to its
// letters, and near misses. Values: every JSON kind. Bodies: objects, broken
// JSON and nested claims. Segments: base64 the parser refuses, line breaks,
// padding, and two or four segments. A fixed seed keeps the set the same on
// every run.
func generatedByJwtLagGuestTokens(n int) []string {
	r := rand.New(rand.NewPCG(1204, 8))
	names := []string{
		`lag_guest`, `LAG_GUEST`, `Lag_Guest`, `laG_gUesT`, `lag-guest`, `lagguest`, `lag__guest`,
		`_lag_guest`, `lag_guest_`, `lag_gues`, `ag_guest`, `xlag_guest`, `lag_guesty`, `lag guest`,
		`lag_guest`, `lag_guest`, `lag_gueſt`, "lag_gueſt", "Kag_guest",
		`lag_\"guest`, `network_id`, `user_id`, `client_id`, `pro`, `guest_mode`, `roles`, `principal`,
		`create_time`, `exp`, `Pro`, `PRO`,
	}
	values := []string{
		`true`, `false`, `null`, `"true"`, `1`, `0`, `{}`, `[]`, `"x"`, `{"lag_guest":true}`, `[true]`,
		`"00000000-0000-0000-0000-000000000000"`, `"not an id"`, `1767225600`, `"2026-12-04T00:00:00Z"`,
	}
	headers := []string{
		byJwtLagGuestTestSegment(`{"alg":"ES256","typ":"JWT"}`),
		byJwtLagGuestTestSegment(`{"alg":"ES384","typ":"JWT","kid":"1.0.0"}`),
		byJwtLagGuestTestSegment(`{"alg":"none"}`),
		byJwtLagGuestTestSegment(`{"alg":"XX"}`),
		byJwtLagGuestTestSegment(`{}`),
		byJwtLagGuestTestSegment(`{"alg":`),
		`!!`,
		``,
	}
	signatures := []string{
		byJwtLagGuestTestSegment("a signature"),
		``,
		`!!`,
		"c2ln\nbmF0dXJl",
	}

	tokens := []string{}
	for range n {
		// the claims body
		var body string
		switch r.IntN(10) {
		case 0:
			body = `{"lag_guest":tru`
		case 1:
			body = `[{"lag_guest":true}]`
		case 2:
			body = ``
		default:
			members := []string{}
			for range r.IntN(6) {
				value := values[r.IntN(len(values))]
				if r.IntN(3) == 0 {
					value = `true`
				}
				members = append(members, `"`+names[r.IntN(len(names))]+`":`+value)
			}
			body = "{" + strings.Join(members, ",") + "}"
		}

		// the claims segment
		claimSegment := byJwtLagGuestTestSegment(body)
		switch r.IntN(12) {
		case 0:
			claimSegment += "="
		case 1:
			if 2 < len(claimSegment) {
				claimSegment = claimSegment[:2] + "\n" + claimSegment[2:]
			}
		case 2:
			claimSegment = base64.StdEncoding.EncodeToString([]byte(body))
		case 3:
			claimSegment += "!"
		}

		header := headers[r.IntN(len(headers))]
		if r.IntN(3) != 0 {
			header = headers[0]
		}
		signature := signatures[r.IntN(len(signatures))]
		if r.IntN(3) != 0 {
			signature = signatures[0]
		}
		switch r.IntN(20) {
		case 0:
			tokens = append(tokens, header+"."+claimSegment)
		case 1:
			tokens = append(tokens, header+"."+claimSegment+"."+signature+"."+signature)
		case 2:
			tokens = append(tokens, claimSegment)
		default:
			tokens = append(tokens, header+"."+claimSegment+"."+signature)
		}
	}
	return tokens
}

// Every generated token gets the answer of the full decode, and the set holds
// guests, tokens that decode to no guest, refused tokens, and tokens the gate
// answers without a decode.
func TestByJwtLagGuestUnverifiedMatchesTheFullDecode(t *testing.T) {
	keyring := newByJwtLagGuestTestKeyring()
	guestCount := 0
	skipCount := 0
	tokens := generatedByJwtLagGuestTokens(20000)
	for _, token := range tokens {
		expectGuest := byJwtLagGuestUnverifiedByDecode(token)
		if guest := byJwtLagGuestUnverified(keyring, token); guest != expectGuest {
			t.Errorf("token %q: guest %t, the decode says %t", token, guest, expectGuest)
		}
		if expectGuest {
			guestCount += 1
		}
		if !byJwtTokenMayClaimLagGuest(token) {
			skipCount += 1
		}
	}
	if guestCount < 200 || len(tokens)-guestCount < 200 || skipCount < 200 || len(tokens)-skipCount < 200 {
		t.Fatalf("the set does not cover both answers and both paths: %d tokens, %d guests, %d answered without a decode",
			len(tokens), guestCount, skipCount)
	}
}

// Spellings of the claim's name the json package matches, each of which must
// be decoded: the answer is a guest for every one.
func TestByJwtLagGuestUnverifiedDecodesEverySpellingOfTheName(t *testing.T) {
	keyring := newByJwtLagGuestTestKeyring()
	header := byJwtLagGuestTestSegment(`{"alg":"ES256","typ":"JWT"}`)
	signature := byJwtLagGuestTestSegment("a signature")
	for _, name := range []string{
		`lag_guest`, `LAG_GUEST`, `Lag_Guest`, `lAg_GuEsT`,
		// escapes
		`lag_guest`, `lag_guest`, `lag_guest`, `LAG_GUEST`,
		// letters outside ASCII that fold to the name's: the long s and the Kelvin sign
		"lag_gueſt", "lag_gue\\u017ft",
	} {
		token := header + "." + byJwtLagGuestTestSegment(`{"network_id":"00000000-0000-0000-0000-000000000000","`+name+`":true}`) + "." + signature
		if !byJwtLagGuestUnverifiedByDecode(token) {
			t.Fatalf("%q: the decode does not read a guest; the test token is wrong", name)
		}
		if !byJwtLagGuestUnverified(keyring, token) {
			t.Errorf("%q: the gate answered without reading a guest's claim", name)
		}
	}
}

// A client's token, which names no guest, is answered without the claims
// decode, which is the saving: the decode allocates about 50 times a token.
func TestByJwtLagGuestUnverifiedSkipsTheDecodeOfATokenThatNamesNoGuest(t *testing.T) {
	keyring := newByJwtLagGuestTestKeyring()
	clientId := server.NewId()
	claims := NewByJwt(server.NewId(), server.NewId(), "test", false, false).Client(server.NewId(), clientId)
	token, err := gojwt.NewWithClaims(gojwt.SigningMethodNone, claims).SignedString(gojwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	if byJwtLagGuestUnverifiedByDecode(token) || byJwtLagGuestUnverified(keyring, token) {
		t.Fatal("a client token was read as a guest's")
	}
	allocs := testing.AllocsPerRun(100, func() {
		byJwtLagGuestUnverified(keyring, token)
	})
	if 1 < allocs {
		t.Fatalf("the gate allocated %.1f times for a token that names no guest; it decoded the claims", allocs)
	}
	decodeAllocs := testing.AllocsPerRun(100, func() {
		byJwtLagGuestUnverifiedByDecode(token)
	})
	if decodeAllocs <= 10 {
		t.Fatalf("the decode allocated only %.1f times, so this test cannot tell it from the read without it", decodeAllocs)
	}
}

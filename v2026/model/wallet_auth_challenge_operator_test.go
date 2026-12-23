package model

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/ChainSafe/go-schnorrkel"
	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
)

// Sign-in challenges name the operator that issued them, so a hotkey that
// signs in to several operators cannot have one operator's challenge passed
// on and signed for another (a relay). These tests pin who gets which
// challenge and which signed challenges sign in, without a database, then the
// same end to end.

func TestWalletAuthChallengeOperatorBindsToThisOperator(t *testing.T) {
	before := walletAuthUnboundChallengeEnd.Add(-time.Second)
	after := walletAuthUnboundChallengeEnd
	for _, test := range []struct {
		name, requested, domain string
		now                     time.Time
		want, refusal           string
	}{
		{name: "no operator named, before the end", domain: "bringyour.com", now: before, want: ""},
		{name: "no operator named, from the end", domain: "bringyour.com", now: after, want: "bringyour.com"},
		{name: "no operator named, no domain", now: after, want: ""},
		{name: "this operator", requested: "bringyour.com", domain: "bringyour.com", now: before, want: "bringyour.com"},
		{name: "its api host", requested: "api.bringyour.com", domain: "bringyour.com", now: before, want: "bringyour.com"},
		{name: "spelled loosely", requested: " API.BringYour.com. ", domain: "bringyour.com", now: before, want: "bringyour.com"},
		{name: "an address", requested: "127.0.0.1", domain: "bringyour.com", now: before, want: "bringyour.com"},
		{name: "a v6 address", requested: "::1", domain: "bringyour.com", now: before, want: "bringyour.com"},
		{name: "loopback", requested: "localhost", domain: "bringyour.com", now: before, want: "bringyour.com"},
		{name: "another operator", requested: "operator-b.example", domain: "bringyour.com", now: before, refusal: "400 this operator is bringyour.com, not operator-b.example"},
		{name: "a lookalike", requested: "evilbringyour.com", domain: "bringyour.com", now: before, refusal: "400 this operator is bringyour.com, not evilbringyour.com"},
		{name: "no domain to bind to", requested: "bringyour.com", now: before, refusal: "400 this operator has no domain to bind a sign-in challenge to"},
	} {
		operator, err := walletAuthChallengeOperator(test.requested, test.domain, test.now)
		switch {
		case test.refusal != "" && (err == nil || err.Error() != test.refusal):
			t.Errorf("%s: %q, %v; want the refusal %q", test.name, operator, err, test.refusal)
		case test.refusal == "" && (err != nil || operator != test.want):
			t.Errorf("%s: %q, %v; want %q", test.name, operator, err, test.want)
		}
	}
}

func TestCheckWalletAuthChallengeOperator(t *testing.T) {
	before := walletAuthUnboundChallengeEnd.Add(-time.Second)
	after := walletAuthUnboundChallengeEnd
	for _, test := range []struct {
		name, value, domain string
		now                 time.Time
		refusal             string
	}{
		{name: "unbound before the end", value: "dG9rZW4=", domain: "bringyour.com", now: before},
		{name: "unbound with no domain", value: "dG9rZW4=", now: after},
		{name: "bound to this operator", value: "dG9rZW4= for bringyour.com", domain: "bringyour.com", now: after},
		{name: "unbound from the end", value: "dG9rZW4=", domain: "bringyour.com", now: after, refusal: "400 the challenge names no operator; sign-in challenges name their operator since 2027-01-12"},
		{name: "bound to another operator", value: "dG9rZW4= for operator-a.example", domain: "operator-b.example", now: before, refusal: "400 the challenge is for the operator operator-a.example, not this operator operator-b.example"},
		{name: "bound on a server with no domain", value: "dG9rZW4= for bringyour.com", now: before, refusal: "400 the challenge is for the operator bringyour.com, and this operator has no domain"},
		{name: "no token", value: " for bringyour.com", domain: "bringyour.com", now: before, refusal: "400 invalid message format"},
		{name: "more after the operator", value: "dG9rZW4= for bringyour.com and more", domain: "bringyour.com", now: before, refusal: "400 invalid message format"},
	} {
		err := checkWalletAuthChallengeOperator(test.value, test.domain, test.now)
		switch {
		case test.refusal == "" && err != nil:
			t.Errorf("%s: refused: %v", test.name, err)
		case test.refusal != "" && (err == nil || err.Error() != test.refusal):
			t.Errorf("%s: %v; want %q", test.name, err, test.refusal)
		}
	}
}

// Every client signs message_template as issued, and the apps, the web app and
// the sdk read it with the sdk's parser, which takes the challenge line as any
// non-empty value. A bound challenge reads the same way, so binding every
// challenge breaks no client.
func TestBoundWalletAuthChallengeReadsAsAChallengeEverywhere(t *testing.T) {
	message := FormatWalletAuthChallengeMessage("dG9rZW4tdG9rZW4tdG9rZW4= for bringyour.com", 1765000000)
	connect.AssertEqual(t, message, "Sign in to URnetwork\nChallenge: dG9rZW4tdG9rZW4tdG9rZW4= for bringyour.com\nTimestamp: 1765000000")
	challenge, timestamp, err := parseWalletAuthChallengeMessage(message)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, challenge, "dG9rZW4tdG9rZW4tdG9rZW4= for bringyour.com")
	connect.AssertEqual(t, timestamp, int64(1765000000))
	parsed, err := sdk.ParseBittensorChallengeMessage(message)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, parsed.Challenge, challenge)
}

// A Bittensor hotkey, as a miner holds it.
type walletAuthTestHotkey struct {
	address string
	sign    func(message string) string
}

func newWalletAuthTestHotkey(t testing.TB) walletAuthTestHotkey {
	t.Helper()
	secretKey, publicKey, err := schnorrkel.GenerateKeypair()
	connect.AssertEqual(t, err, nil)
	return walletAuthTestHotkey{
		address: testingSS58Encode(42, publicKey.Encode()),
		// as hotkeyauth signs: wrapped in <Bytes>, in the substrate context
		sign: func(message string) string {
			signature, err := secretKey.Sign(schnorrkel.NewSigningContext([]byte("substrate"), []byte("<Bytes>"+message+"</Bytes>")))
			connect.AssertEqual(t, err, nil)
			encoded := signature.Encode()
			return "0x" + hex.EncodeToString(encoded[:])
		},
	}
}

func useWalletAuthTestChallenge(t testing.TB, ctx context.Context, hotkey walletAuthTestHotkey, message string) *UseWalletAuthChallengeResult {
	t.Helper()
	result, err := UseWalletAuthChallenge(&UseWalletAuthChallengeArgs{
		Blockchain: TAO.String(),
		PublicKey:  hotkey.address,
		Message:    message,
		Signature:  hotkey.sign(message),
	}, ctx)
	connect.AssertEqual(t, err, nil)
	return result
}

// The relay: operator A issued a challenge naming itself, and someone passes
// it on to operator B. B refuses it even when its own store holds a challenge
// of that value.
func TestWalletAuthChallengeForAnotherOperatorDoesNotSignIn(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		t.Setenv("WARP_DOMAIN", "operator-b.example")
		hotkey := newWalletAuthTestHotkey(t)
		value := make([]byte, 32)
		_, err := rand.Read(value)
		connect.AssertEqual(t, err, nil)
		challenge := base64.URLEncoding.EncodeToString(value) + " for operator-a.example"
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO wallet_auth_challenge (challenge_id, challenge_value, wallet_address, blockchain, create_time, expire_time, used)
					VALUES ($1, $2, $3, $4, $5, $6, false)
				`,
				server.NewId(),
				challenge,
				hotkey.address,
				TAO.String(),
				now,
				now.Add(WalletAuthChallengeLifetime),
			))
		})
		result := useWalletAuthTestChallenge(t, ctx, hotkey, FormatWalletAuthChallengeMessage(challenge, now.Unix()))
		if result.Valid || result.Error == nil || !strings.Contains(result.Error.Message, "for the operator operator-a.example, not this operator operator-b.example") {
			t.Fatalf("operator B accepted operator A's challenge: %+v %+v", result, result.Error)
		}
	})
}

// A challenge issued bound to operator A signs in at A, once, and never at B.
func TestWalletAuthChallengeBoundToTheOperatorSignsInOnlyThere(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		t.Setenv("WARP_DOMAIN", "operator-a.example")
		hotkey := newWalletAuthTestHotkey(t)
		tao := TAO.String()
		operator := "api.operator-a.example"
		issued := CreateWalletAuthChallenge(WalletAuthChallengeArgs{WalletAddress: &hotkey.address, Blockchain: &tao, Operator: &operator}, ctx)
		if issued.Error != nil {
			t.Fatal(issued.Error.Message)
		}
		connect.AssertEqual(t, issued.Operator, "operator-a.example")
		connect.AssertEqual(t, strings.HasSuffix(issued.Challenge, " for operator-a.example"), true)
		connect.AssertEqual(t, issued.MessageTemplate, FormatWalletAuthChallengeMessage(issued.Challenge, issued.Timestamp))

		t.Setenv("WARP_DOMAIN", "operator-b.example")
		relayed := useWalletAuthTestChallenge(t, ctx, hotkey, issued.MessageTemplate)
		if relayed.Valid || relayed.Error == nil || !strings.Contains(relayed.Error.Message, "not this operator operator-b.example") {
			t.Fatalf("operator B accepted operator A's challenge: %+v", relayed)
		}

		// taken out or changed, the operator finds no challenge at A
		t.Setenv("WARP_DOMAIN", "operator-a.example")
		token, _, _ := strings.Cut(issued.Challenge, " for ")
		stripped := useWalletAuthTestChallenge(t, ctx, hotkey, FormatWalletAuthChallengeMessage(token, issued.Timestamp))
		connect.AssertEqual(t, stripped.Valid, false)

		signedIn := useWalletAuthTestChallenge(t, ctx, hotkey, issued.MessageTemplate)
		if !signedIn.Valid {
			t.Fatalf("operator A refused its own challenge: %+v", signedIn.Error)
		}
		replayed := useWalletAuthTestChallenge(t, ctx, hotkey, issued.MessageTemplate)
		connect.AssertEqual(t, replayed.Valid, false)
		connect.AssertEqual(t, strings.HasPrefix(replayed.Error.Message, "403 "), true)

		other := "operator-b.example"
		refused := CreateWalletAuthChallenge(WalletAuthChallengeArgs{WalletAddress: &hotkey.address, Blockchain: &tao, Operator: &other}, ctx)
		if refused.Error == nil || refused.Error.Message != "400 this operator is operator-a.example, not operator-b.example" {
			t.Fatalf("a challenge for another operator was issued: %+v", refused)
		}
	})
}

// Until the end, a client that names no operator gets the challenge it always
// had. From the end every challenge is bound, and one naming no operator does
// not sign in.
func TestWalletAuthUnboundChallengesEnd(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		t.Setenv("WARP_DOMAIN", "operator-a.example")
		end := walletAuthUnboundChallengeEnd
		defer func() { walletAuthUnboundChallengeEnd = end }()
		hotkey := newWalletAuthTestHotkey(t)
		tao := TAO.String()

		walletAuthUnboundChallengeEnd = server.NowUtc().Add(time.Hour)
		unbound := CreateWalletAuthChallenge(WalletAuthChallengeArgs{WalletAddress: &hotkey.address, Blockchain: &tao}, ctx)
		if unbound.Error != nil || unbound.Operator != "" || strings.Contains(unbound.Challenge, " for ") {
			t.Fatalf("an unbound request was bound before the end: %+v", unbound)
		}

		walletAuthUnboundChallengeEnd = server.NowUtc().Add(-time.Hour)
		late := useWalletAuthTestChallenge(t, ctx, hotkey, unbound.MessageTemplate)
		if late.Valid || late.Error == nil || !strings.Contains(late.Error.Message, "names no operator") {
			t.Fatalf("an unbound challenge signed in after the end: %+v", late)
		}
		bound := CreateWalletAuthChallenge(WalletAuthChallengeArgs{WalletAddress: &hotkey.address, Blockchain: &tao}, ctx)
		if bound.Error != nil || bound.Operator != "operator-a.example" {
			t.Fatalf("a request after the end was not bound: %+v", bound)
		}
		if result := useWalletAuthTestChallenge(t, ctx, hotkey, bound.MessageTemplate); !result.Valid {
			t.Fatalf("a bound challenge did not sign in: %+v", result.Error)
		}
	})
}

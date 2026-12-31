package controller

// The one-click unsubscribe token: only a token signed with a held key, for
// its stream, its network and the address it is checked against, verifies.
// A forged token, one changed to name another stream or network, and one
// checked against another address are refused. The link's pages need no
// database for a GET or for a token that is not well formed.

import (
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

func emailUnsubscribeTestToken(t *testing.T, key []byte, stream EmailUnsubscribeStream, networkId server.Id, userAuth string) string {
	t.Helper()
	token, err := signEmailUnsubscribeToken(key, stream, networkId, userAuth)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// The check of a deployment whose keys are keys alone.
func emailUnsubscribeTestVerifyKey(keys ...[]byte) emailUnsubscribeVerifyKey {
	return func(matches func(key []byte) bool) bool { return slices.ContainsFunc(keys, matches) }
}

// Whether the token verifies for the address, as the POST checks it.
func emailUnsubscribeTestVerifies(keys [][]byte, token string, userAuth string) (EmailUnsubscribeStream, server.Id, bool) {
	stream, networkId, payload, mac, err := parseEmailUnsubscribeToken(token)
	if err != nil {
		return "", server.Id{}, false
	}
	return stream, networkId, verifyEmailUnsubscribeToken(emailUnsubscribeTestVerifyKey(keys...), payload, mac, userAuth)
}

func TestEmailUnsubscribeTokenVerifiesOnlyForItsStreamNetworkAndAddress(t *testing.T) {
	keys := [][]byte{emailUnsubscribeTestKey}
	networkId := server.NewId()
	token := emailUnsubscribeTestToken(t, emailUnsubscribeTestKey, EmailUnsubscribeStreamEpochEarnings, networkId, "reader@synthetic.example")

	stream, tokenNetworkId, ok := emailUnsubscribeTestVerifies(keys, token, "reader@synthetic.example")
	if !ok || stream != EmailUnsubscribeStreamEpochEarnings || tokenNetworkId != networkId {
		t.Fatalf("the token verifies %v for %q %s, want true for its stream and network", ok, stream, tokenNetworkId)
	}
	// the address is checked normalized, as the sender mints it
	if _, _, ok := emailUnsubscribeTestVerifies(keys, token, " Reader@Synthetic.EXAMPLE "); !ok {
		t.Fatal("the token does not verify for its address written differently")
	}
	if _, _, ok := emailUnsubscribeTestVerifies(keys, token, "other@synthetic.example"); ok {
		t.Fatal("the token verifies for another address")
	}
	if _, _, ok := emailUnsubscribeTestVerifies(keys, token, ""); ok {
		t.Fatal("the token verifies for no address")
	}
	if len(token) > 64 || strings.Contains(token, "reader") {
		t.Fatalf("token %q is long or names the address", token)
	}
}

// A token changed to name the other stream, or another network, no longer
// verifies: the stream and the network are under the MAC.
func TestEmailUnsubscribeTokenForAnotherStreamOrNetworkIsRefused(t *testing.T) {
	keys := [][]byte{emailUnsubscribeTestKey}
	networkId := server.NewId()
	token := emailUnsubscribeTestToken(t, emailUnsubscribeTestKey, EmailUnsubscribeStreamEpochEarnings, networkId, "reader@synthetic.example")
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}

	otherStream := append([]byte{}, raw...)
	otherStream[1] = emailUnsubscribeStreamCodes[EmailUnsubscribeStreamProductUpdates]
	stream, _, ok := emailUnsubscribeTestVerifies(keys, base64.RawURLEncoding.EncodeToString(otherStream), "reader@synthetic.example")
	if stream != EmailUnsubscribeStreamProductUpdates {
		t.Fatalf("the changed token names %q", stream)
	}
	if ok {
		t.Fatal("a token for the epoch earnings email unsubscribes from product updates")
	}

	otherNetwork := append([]byte{}, raw...)
	copy(otherNetwork[2:18], server.NewId().Bytes())
	if _, _, ok := emailUnsubscribeTestVerifies(keys, base64.RawURLEncoding.EncodeToString(otherNetwork), "reader@synthetic.example"); ok {
		t.Fatal("a token changed to another network verifies")
	}

	// and a token minted for the other stream verifies only for that stream
	productUpdates := emailUnsubscribeTestToken(t, emailUnsubscribeTestKey, EmailUnsubscribeStreamProductUpdates, networkId, "reader@synthetic.example")
	if stream, _, ok := emailUnsubscribeTestVerifies(keys, productUpdates, "reader@synthetic.example"); !ok || stream != EmailUnsubscribeStreamProductUpdates {
		t.Fatalf("the product updates token: %q %v", stream, ok)
	}
	if productUpdates == token {
		t.Fatal("two streams minted one token")
	}
}

// A token not signed with a held key is refused: one signed with another key,
// one with a forged MAC, and every malformed token. A key the deployment holds
// besides its signing key still verifies (a rotated key's old links).
func TestEmailUnsubscribeForgedTokenIsRefused(t *testing.T) {
	keys := [][]byte{emailUnsubscribeTestKey}
	networkId := server.NewId()
	userAuth := "reader@synthetic.example"

	otherKey := emailUnsubscribeTestToken(t, []byte("another-synthetic-key-0123456789abcdef"), EmailUnsubscribeStreamEpochEarnings, networkId, userAuth)
	if _, _, ok := emailUnsubscribeTestVerifies(keys, otherKey, userAuth); ok {
		t.Fatal("a token signed with another key verifies")
	}
	if _, _, ok := emailUnsubscribeTestVerifies([][]byte{[]byte("current-synthetic-key-0123456789abcd"), []byte("another-synthetic-key-0123456789abcdef")}, otherKey, userAuth); !ok {
		t.Fatal("a token signed with a held older key does not verify")
	}

	token := emailUnsubscribeTestToken(t, emailUnsubscribeTestKey, EmailUnsubscribeStreamEpochEarnings, networkId, userAuth)
	raw, _ := base64.RawURLEncoding.DecodeString(token)
	forged := append([]byte{}, raw...)
	forged[len(forged)-1] ^= 0x01
	if _, _, ok := emailUnsubscribeTestVerifies(keys, base64.RawURLEncoding.EncodeToString(forged), userAuth); ok {
		t.Fatal("a token with a changed MAC verifies")
	}
	unknownStream := append([]byte{}, raw...)
	unknownStream[1] = 99
	wrongVersion := append([]byte{}, raw...)
	wrongVersion[0] = 2
	for _, malformed := range []string{
		"",
		"not-a-token",
		token + "A",
		token[:len(token)-1],
		token + "=",
		base64.RawURLEncoding.EncodeToString(unknownStream),
		base64.RawURLEncoding.EncodeToString(wrongVersion),
		base64.RawURLEncoding.EncodeToString(make([]byte, emailUnsubscribeTokenLength)),
		strings.Repeat("A", 80),
	} {
		if _, _, _, _, err := parseEmailUnsubscribeToken(malformed); err == nil {
			t.Errorf("malformed token %q parses", malformed)
		}
	}
	if _, err := signEmailUnsubscribeToken(nil, EmailUnsubscribeStreamEpochEarnings, networkId, userAuth); err == nil {
		t.Fatal("a token was signed with no key")
	}
	if _, err := signEmailUnsubscribeToken(emailUnsubscribeTestKey, EmailUnsubscribeStreamEpochEarnings, server.Id{}, userAuth); err == nil {
		t.Fatal("a token was signed for no network")
	}
	if _, err := signEmailUnsubscribeToken(emailUnsubscribeTestKey, "", networkId, userAuth); err == nil {
		t.Fatal("a token was signed for no stream")
	}
}

// The link is https, under the API's origin, and carries the token alone.
func TestEmailUnsubscribeUrl(t *testing.T) {
	t.Setenv("WARP_DOMAIN", emailUnsubscribeTestDomain)
	networkId := server.NewId()
	link, err := emailUnsubscribeUrl(func() ([]byte, error) { return emailUnsubscribeTestKey, nil }, EmailUnsubscribeStreamProductUpdates, networkId, "reader@synthetic.example")
	if err != nil {
		t.Fatal(err)
	}
	token, ok := strings.CutPrefix(link, "https://api."+emailUnsubscribeTestDomain+"/email/unsubscribe/")
	if !ok || strings.ContainsAny(token, "/?#") {
		t.Fatalf("link %q", link)
	}
	if stream, tokenNetworkId, ok := emailUnsubscribeTestVerifies([][]byte{emailUnsubscribeTestKey}, token, "reader@synthetic.example"); !ok || stream != EmailUnsubscribeStreamProductUpdates || tokenNetworkId != networkId {
		t.Fatalf("the link's token: %q %s %v", stream, tokenNetworkId, ok)
	}
}

// A GET changes nothing: it shows a page whose button POSTs the one-click
// body to the same link. A malformed link gets a 400 page.
func TestEmailUnsubscribeGetShowsAConfirmation(t *testing.T) {
	token := emailUnsubscribeTestToken(t, emailUnsubscribeTestKey, EmailUnsubscribeStreamEpochEarnings, server.NewId(), "reader@synthetic.example")
	response := EmailUnsubscribeGet(token)
	if response.StatusCode != 200 {
		t.Fatalf("GET status %d", response.StatusCode)
	}
	for _, want := range []string{`<form method="post">`, `name="List-Unsubscribe" value="One-Click"`, "epoch earnings"} {
		if !strings.Contains(response.Html, want) {
			t.Errorf("the page lacks %q:\n%s", want, response.Html)
		}
	}
	if invalid := EmailUnsubscribeGet("not-a-token"); invalid.StatusCode != 400 || strings.Contains(invalid.Html, "<form") {
		t.Fatalf("a malformed link: status %d, page %s", invalid.StatusCode, invalid.Html)
	}
}

// A POST of a malformed token is refused before any database read.
func TestEmailUnsubscribePostRefusesAMalformedToken(t *testing.T) {
	verifyKey := func(matches func(key []byte) bool) bool {
		t.Fatal("the keys were read for a malformed token")
		return false
	}
	response := emailUnsubscribePost(context.Background(), "not-a-token", verifyKey, time.Now())
	if response.StatusCode != 400 {
		t.Fatalf("status %d, want 400", response.StatusCode)
	}
}

package session

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// What a provider's identity token is known by where it may be used once
// (model sign_in_token_use.go).

// A client that asks a provider for a token with a nonce of its own can make
// the nonce from the secret it sends along with the token: this prefix and the
// secret's sha-256 in base64url. The provider signs the nonce, so whoever holds
// the token alone can neither sign in with it first nor take the nonce off.
// Every character is one of base64url.
const signInNoncePrefix = "ur1-"

// SignInNonce is the nonce a client makes from its secret. The clients compute
// the same (sdk sign_in_secret.go).
func SignInNonce(secret string) string {
	sum := sha256.Sum256([]byte("urnetwork sign-in nonce v1\x00" + secret))
	return signInNoncePrefix + base64.RawURLEncoding.EncodeToString(sum[:])
}

type SignInToken struct {
	// the sha-256 of the token's signed part, its header and claims as they
	// were sent. The signature is left out: the same one can be written in
	// more than one way, and a respelled one still verifies.
	Hash [sha256.Size]byte
	// the `exp` claim
	ExpireTime time.Time
	// the `nonce` claim, "" for a token without one
	Nonce string
}

// ReadSignInToken reads a token that its provider's parser has accepted
// (ParseGoogleJwt and the others). It verifies nothing.
func ReadSignInToken(verifiedJwt string) (*SignInToken, error) {
	parts := strings.Split(verifiedJwt, ".")
	if len(parts) != 3 {
		return nil, errors.New("Malformed jwt.")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("Malformed jwt.")
	}
	claims := map[string]any{}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, errors.New("Malformed jwt.")
	}
	expireTime, _ := claims["exp"].(float64)
	if expireTime <= 0 {
		return nil, errors.New("Malformed jwt.")
	}
	nonce, _ := claims["nonce"].(string)
	return &SignInToken{
		Hash:       sha256.Sum256([]byte("urnetwork sign-in token v1\x00" + parts[0] + "." + parts[1])),
		ExpireTime: time.Unix(int64(expireTime), 0),
		Nonce:      nonce,
	}, nil
}

// NonceNamesSecret says whether the provider signed a nonce that a client made
// from its secret.
func (self *SignInToken) NonceNamesSecret() bool {
	return strings.HasPrefix(self.Nonce, signInNoncePrefix) && len(self.Nonce) == len(signInNoncePrefix)+base64.RawURLEncoding.EncodedLen(sha256.Size)
}

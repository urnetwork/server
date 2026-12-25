package session

import (
	"context"
	"errors"
	"sync"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
)

type AppleJwt struct {
	UserAuth string
	UserName string
	// the `sub` of a verified token (ssoSubject); "" when re-read unverified
	Subject string
}

type AppleJwtSettings struct {
	// How long after its issue (`iat`) a token still signs in or adds a sign-in.
	// Apple's tokens last about a day, and nothing counts how often one is
	// presented, while a browser keeps the address one came back in: on a
	// shared computer the next person could take it from the history. An hour
	// is what Google's tokens last, and leaves room for the step that names a
	// new network, which presents the same token again.
	MaxAge time.Duration
	// The skew between Apple's clock and ours, for an `iat` ahead of ours and
	// for MaxAge.
	ClockLeeway time.Duration
}

func DefaultAppleJwtSettings() *AppleJwtSettings {
	return &AppleJwtSettings{
		MaxAge:      time.Hour,
		ClockLeeway: 30 * time.Second,
	}
}

func NewAppleJwkValidator(ctx context.Context) *JwkValidator {
	return NewJwkValidator(
		ctx,
		"apple",
		"https://appleid.apple.com/auth/keys",
	)
}

var appleJwkValidator = sync.OnceValue(func() *JwkValidator {
	return NewAppleJwkValidator(context.Background())
})

// fixme use cache-control header in the response to know when to refresh the list

// https://developer.apple.com/documentation/sign_in_with_apple/fetch_apple_s_public_key_for_verifying_token_signature
// save the keys to a file
// https://appleid.apple.com/auth/keys
// we do not do real time lookups against the api. new versions of the api will contain up to date keys

func ParseAppleJwt(jwtSigned string) (*AppleJwt, error) {
	return parseAppleJwtWithKeys(jwtSigned, ssoJwkKeys(appleJwkValidator), ssoClientIds(appleSsoClientIds))
}

// ErrAppleTokenTooOld is ParseAppleJwt's answer to a token that Apple signed
// for us and that is past its use: the person signs in with Apple again.
var ErrAppleTokenTooOld = errors.New("Issued too long ago.")

func parseAppleJwtWithKeys(jwtSigned string, keys []any, allowedClientIds []string) (*AppleJwt, error) {
	for _, key := range keys {
		token, err := gojwt.Parse(
			jwtSigned,
			func(token *gojwt.Token) (interface{}, error) {
				return key, nil
			},
			// the apple jwks signs id tokens with RS256; pinning the method
			// prevents algorithm confusion against the rsa public keys
			gojwt.WithValidMethods([]string{"RS256"}),
			gojwt.WithExpirationRequired(),
		)
		if errors.Is(err, gojwt.ErrTokenExpired) {
			// the parser reads the claims only after the signature verified
			return nil, ErrAppleTokenTooOld
		}
		if err == nil {
			var userAuthString string
			var userNameString string
			var ok bool

			claims := token.Claims.(gojwt.MapClaims)

			/*
				example:

				{
				  "iss": "https://appleid.apple.com",
				  "aud": "com.server.service",
				  "exp": 1681336265,
				  "iat": 1681249865,
				  "sub": "000001.00000000000000000000000000000001.0001",
				  "nonce": "00000000-0000-4000-8000-000000000001",
				  "c_hash": "c2FtcGxlLWNvZGUtaGFzaA",
				  "email": "sample.person@example.com",
				  "email_verified": "true",
				  "auth_time": 1681249865,
				  "nonce_supported": true
				}
			*/

			if err := validateSsoClaims(
				claims,
				[]string{"https://appleid.apple.com"},
				allowedClientIds,
			); err != nil {
				return nil, err
			}

			if err := validateAppleTokenAge(claims, time.Now(), DefaultAppleJwtSettings()); err != nil {
				return nil, err
			}

			userAuthString, ok = claims["email"].(string)
			if !ok {
				return nil, errors.New("Malformed jwt.")
			}
			// the email is the account identity: an unverified email on the
			// provider account must not authenticate it here
			if !ssoEmailVerified(claims) {
				return nil, errors.New("Email not verified.")
			}
			userNameString = ""

			jwt := &AppleJwt{
				UserAuth: userAuthString,
				UserName: userNameString,
				Subject:  ssoSubject(claims),
			}
			return jwt, nil
		}
	}

	return nil, errors.New("Could not verify signed token.")
}

// validateAppleTokenAge refuses a token issued longer than MaxAge ago, one from
// the future, and one that does not say when it was issued.
func validateAppleTokenAge(claims gojwt.MapClaims, now time.Time, settings *AppleJwtSettings) error {
	issuedAt, err := claims.GetIssuedAt()
	if err != nil || issuedAt == nil {
		return errors.New("Missing issue time.")
	}
	age := now.Sub(issuedAt.Time)
	if age < -settings.ClockLeeway {
		return errors.New("Issued in the future.")
	}
	if settings.MaxAge+settings.ClockLeeway < age {
		return ErrAppleTokenTooOld
	}
	return nil
}

// ParseAppleJwtUnverified does not verify the signature or claims. It must
// only be used to re-read an auth jwt that was verified with `ParseAppleJwt`
// when it was first presented (e.g. the stored network_user auth_jwt), never
// on untrusted input.
func ParseAppleJwtUnverified(jwtStr string) (*AppleJwt, error) {
	token, _, err := gojwt.NewParser().ParseUnverified(jwtStr, &gojwt.MapClaims{})
	if err != nil {
		return nil, err
	}

	var userAuthString string
	var userNameString string
	var ok bool

	claims := token.Claims.(*gojwt.MapClaims)

	if claims == nil {
		return nil, errors.New("Malformed jwt.")
	}

	userAuthString, ok = (*claims)["email"].(string)
	if !ok {
		return nil, errors.New("Malformed jwt.")
	}
	userNameString = ""

	jwt := &AppleJwt{
		UserAuth: userAuthString,
		UserName: userNameString,
	}
	return jwt, nil
}

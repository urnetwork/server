package model

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math/big"
	"net/mail"
	"strings"
	"sync"

	// "github.com/urnetwork/glog/v2026"

	"github.com/nyaruka/phonenumbers/v2"
	"github.com/urnetwork/server/v2026"
	"golang.org/x/crypto/argon2"
)

type UserAuthType string

const (
	UserAuthTypeNone  UserAuthType = "none"
	UserAuthTypeEmail UserAuthType = "email"
	UserAuthTypePhone UserAuthType = "phone"
)

// BE CAREFUL do not change without a backwards-compatible migration
var passwordPepper = sync.OnceValue(func() []byte {
	password := server.Vault.RequireSimpleResource("password.yml")
	return []byte(password.RequireString("password", "pepper"))
})

// BE CAREFUL do not change without a backwards-compatible migration
func NormalUserAuthV1(userAuth *string) (*string, UserAuthType) {
	if userAuth == nil {
		return nil, UserAuthTypeNone
	}

	// server.Logger().Printf("Evaluating user auth %s\n", *userAuth)

	normalUserAuth := strings.TrimSpace(*userAuth)
	normalUserAuth = strings.ToLower(normalUserAuth)

	var emailAddress *mail.Address
	var phoneNumber *phonenumbers.PhoneNumber
	var err error

	emailAddress, err = mail.ParseAddress(normalUserAuth)
	if err == nil {
		normalEmailAddress := emailAddress.Address
		// server.Logger().Printf("Parsed email %s\n", normalEmailAddress)
		return &normalEmailAddress, UserAuthTypeEmail
	}

	phoneNumber, err = phonenumbers.Parse(normalUserAuth, "US")
	if err == nil && phonenumbers.IsPossibleNumber(phoneNumber) {
		normalPhoneNumber := phonenumbers.Format(phoneNumber, phonenumbers.INTERNATIONAL)
		// server.Logger().Printf("Parsed phone %s\n", normalPhoneNumber)
		return &normalPhoneNumber, UserAuthTypePhone
	}

	// not recognized
	return nil, UserAuthTypeNone
}

func NormalUserAuth(userAuth string) (string, UserAuthType) {
	normalUserAuth_, userAuthType := NormalUserAuthV1(&userAuth)
	var normalUserAuth string
	if normalUserAuth_ != nil {
		normalUserAuth = *normalUserAuth_
	}
	return normalUserAuth, userAuthType
}

// BE CAREFUL do not change without a backwards-compatible migration
func computePasswordHashV1(password []byte, passwordSalt []byte) []byte {
	pepperedPassword := []byte{}
	pepperedPassword = append(pepperedPassword, passwordPepper()...)
	pepperedPassword = append(pepperedPassword, password...)
	// use RFC recommendations from https://pkg.go.dev/golang.org/x/crypto/argon2
	// 3 seconds
	// 32MiB memory
	// 32 byte key length
	passwordHash := argon2.Key(pepperedPassword, passwordSalt, 3, 32*1024, 4, 32)
	return passwordHash
}

func createPasswordSalt() []byte {
	passwordSalt := make([]byte, 32)
	_, err := rand.Read(passwordSalt)
	if err != nil {
		panic(err)
	}
	return passwordSalt
}

type VerifyCodeType int

const (
	VerifyCodeDefault VerifyCodeType = iota
	VerifyCodeNumeric
)

func createVerifyCode(verifyCodeType VerifyCodeType) string {

	if verifyCodeType == VerifyCodeNumeric {
		// crypto/rand for an unbiased 6-digit code (this is an auth credential)
		code, err := rand.Int(rand.Reader, big.NewInt(1000000))
		if err != nil {
			panic(err)
		}
		return fmt.Sprintf("%06d", code.Int64())
	} else {
		verifyCode := make([]byte, 4)
		_, err := rand.Read(verifyCode)
		if err != nil {
			panic(err)
		}
		return strings.ToLower(hex.EncodeToString(verifyCode))
	}
}

// Whether code has the form createVerifyCode gives a code of verifyCodeType:
// six decimal digits for a numeric code, eight lowercase hex digits otherwise.
func verifyCodeIsOfType(code string, verifyCodeType VerifyCodeType) bool {
	digits := "0123456789abcdef"
	length := 8
	if verifyCodeType == VerifyCodeNumeric {
		digits = "0123456789"
		length = 6
	}
	if len(code) != length {
		return false
	}
	for _, c := range code {
		if !strings.ContainsRune(digits, c) {
			return false
		}
	}
	return true
}

func Testing_CreateVerifyCode() string {
	return createVerifyCode(VerifyCodeNumeric)
}

func createResetCode() string {
	resetCode := make([]byte, 64)
	_, err := rand.Read(resetCode)
	if err != nil {
		panic(err)
	}
	return hex.EncodeToString(resetCode)
}

func computeSeedphraseHash(seedphrase []byte, salt []byte) []byte {
	pepperedSeedphrase := []byte{}
	pepperedSeedphrase = append(pepperedSeedphrase, passwordPepper()...)
	pepperedSeedphrase = append(pepperedSeedphrase, seedphrase...)
	return argon2.Key(pepperedSeedphrase, salt, 3, 32*1024, 4, 32)
}

func createSeedphraseSalt() []byte {
	salt := make([]byte, 32)
	_, err := rand.Read(salt)
	if err != nil {
		panic(err)
	}
	return salt
}

package oauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
)

// Testing_InstallSigner replaces the oauth issuer and signer keys of vault
// auth.yml with a synthetic issuer and a P-256 key of its own, so a test in
// another package can mint access tokens and have them verified where the
// test vault holds no auth.yml (the checked-in fixture vault does not). It is
// installTestOauthSigner of this package's tests, exported. It returns a
// function that restores the vault's. Tests that use it must not run in
// parallel.
func Testing_InstallSigner() (restore func(), err error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	kid, err := SignerKid(&privateKey.PublicKey)
	if err != nil {
		return nil, err
	}
	config := &oauthConfig{
		Issuer:                "https://oauth.example",
		AuthorizationEndpoint: "https://oauth.example/authorize",
		SignerKeys:            []*signerKeyConfig{{Kid: kid, Alg: signerAlgEs256}},
	}
	keys := []*SignerKey{{Kid: kid, Alg: signerAlgEs256, PrivateKey: privateKey}}
	previousConfig, previousSignerKeys := Config, signerKeys
	Config = func() *oauthConfig { return config }
	signerKeys = func() []*SignerKey { return keys }
	return func() {
		Config, signerKeys = previousConfig, previousSignerKeys
	}, nil
}

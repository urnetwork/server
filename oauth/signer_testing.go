package oauth

// Testing_InstallSigner replaces the oauth issuer and signer keys of vault
// auth.yml with a synthetic issuer and a signing pair of its own, so a test in
// another package can mint access tokens and have them verified where the
// test vault holds no auth.yml (the checked-in fixture vault does not). It
// returns a function that restores the vault's. Tests that use it must not run
// in parallel.
func Testing_InstallSigner() (restore func(), err error) {
	restoreIssuer := Testing_SetIssuer("https://oauth.example")
	restoreKeys := Testing_SetSignerKeys(Testing_NewSignerKeyPair(SignerKeySetMcp))
	return func() {
		restoreKeys()
		restoreIssuer()
	}, nil
}

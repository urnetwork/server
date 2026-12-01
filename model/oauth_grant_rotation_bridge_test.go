package model

// The model fixtures of the external oauth_grant_rotation_db_test.go (package
// model_test), which reads oauth's grant fixtures: oauth imports model, so a
// test in package model cannot import oauth.

var (
	Testing_CountRows             = countRows
	Testing_EmailClaimTestAddress = emailClaimTestAddress
	Testing_EmailClaimSignUp      = emailClaimSignUp
	Testing_EmailClaimTestSession = emailClaimTestSession
	Testing_EmailClaimCode        = emailClaimCode
	Testing_EmailClaimVerify      = emailClaimVerify
)

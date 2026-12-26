package model

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

func ssoSubjectTestArgs(authType AuthType, userAuth string, subject string) *HandleLoginParsedAuthJwtArgs {
	args := ssoLoginTestArgs(authType, userAuth)
	args.AuthJwt.Subject = subject
	return args
}

// a sign-in row of the provider for the email, with the subject it keeps (""
// for a row from before subjects were kept)
func (self *ssoLoginFakeStore) addSsoRow(userId server.Id, authType SsoAuthType, userAuth string, providerSub string) {
	ssoAuth := NetworkUserSsoAuth{
		UserId:   &userId,
		AuthType: authType,
		UserAuth: &userAuth,
	}
	if providerSub != "" {
		ssoAuth.ProviderSub = &providerSub
	}
	self.ssoAuths = append(self.ssoAuths, ssoAuth)
}

func (self *ssoLoginFakeStore) providerSub(t *testing.T, userId server.Id, authType SsoAuthType) string {
	t.Helper()
	for _, ssoAuth := range self.ssoAuths {
		if *ssoAuth.UserId == userId && ssoAuth.AuthType == authType {
			if ssoAuth.ProviderSub == nil {
				return ""
			}
			return *ssoAuth.ProviderSub
		}
	}
	t.Fatalf("no %s row for %s", authType, userId)
	return ""
}

func requireSsoSubjectRefused(t *testing.T, fake *ssoLoginFakeStore, result *AuthLoginResult, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("refused sign-in errored: %v", err)
	}
	if result == nil || result.Network != nil || result.Error == nil || result.Error.Message != ssoSubjectRefusedMessage {
		t.Fatalf("a token with another subject for the email signed in: result=%+v signed=%v", result, fake.signed)
	}
	if len(fake.signed) != 0 || fake.success != 0 || len(fake.addedSso) != 0 {
		t.Fatalf("a refused sign-in signed %v, marked %d successes, linked %d", fake.signed, fake.success, len(fake.addedSso))
	}
}

func requireSsoSignedIn(t *testing.T, fake *ssoLoginFakeStore, result *AuthLoginResult, err error, networkName string) {
	t.Helper()
	if err != nil || result == nil || result.Error != nil || result.Network == nil {
		t.Fatalf("sign-in failed: result=%+v err=%v", result, err)
	}
	if !strings.Contains(result.Network.ByJwt, "name="+networkName) {
		t.Fatalf("signed in to %q, want network %s", result.Network.ByJwt, networkName)
	}
}

// The provider can give an email to another of its accounts. A sign-in row
// that keeps the provider's subject refuses a token with the same email and
// another subject; before, the email alone signed in to the account.
func TestSsoLoginRefusesAnotherSubjectForTheEmail(t *testing.T) {
	for _, authType := range []AuthType{AuthTypeGoogle, AuthTypeApple, AuthTypeX} {
		fake := newSsoLoginFakeStore()
		userId := server.NewId()
		fake.addNetwork(userId, "owner")
		userAuth := "owner@example.invalid"
		fake.addSsoRow(userId, authType, userAuth, "subject-owner")

		result, err := handleLoginParsedAuthJwtWithStore(
			ssoSubjectTestArgs(authType, " Owner@Example.invalid", "subject-other"),
			context.Background(),
			fake.store(),
		)
		if err != nil || result == nil || result.Network != nil || result.Error == nil || result.Error.Message != ssoSubjectRefusedMessage {
			t.Fatalf("%s: a token with another subject for the email signed in: result=%+v err=%v signed=%v", authType, result, err, fake.signed)
		}
		if len(fake.signed) != 0 || fake.success != 0 || len(fake.addedSso) != 0 {
			t.Fatalf("%s: a refused sign-in signed %v, marked %d successes, linked %d", authType, fake.signed, fake.success, len(fake.addedSso))
		}
		if got := fake.providerSub(t, userId, authType); got != "subject-owner" {
			t.Fatalf("%s: the refused sign-in changed the kept subject to %q", authType, got)
		}

		// the account's own subject still signs in
		result, err = handleLoginParsedAuthJwtWithStore(
			ssoSubjectTestArgs(authType, userAuth, "subject-owner"),
			context.Background(),
			fake.store(),
		)
		if err != nil || result == nil || result.Error != nil || result.Network == nil || !strings.Contains(result.Network.ByJwt, "name=owner") {
			t.Fatalf("%s: the account's own subject did not sign in: result=%+v err=%v", authType, result, err)
		}
	}
}

// A row from before subjects were kept signs in by its email as before, keeps
// the subject of that sign-in, and from then on matches only it.
func TestSsoLoginRecordsSubjectOnRowWithoutOneThenMatches(t *testing.T) {
	fake := newSsoLoginFakeStore()
	userId := server.NewId()
	fake.addNetwork(userId, "legacy")
	userAuth := "legacy@example.invalid"
	fake.addSsoRow(userId, SsoAuthTypeGoogle, userAuth, "")

	result, err := handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeGoogle, userAuth, "subject-legacy"),
		context.Background(),
		fake.store(),
	)
	requireSsoSignedIn(t, fake, result, err, "legacy")
	if got := fake.providerSub(t, userId, SsoAuthTypeGoogle); got != "subject-legacy" {
		t.Fatalf("the sign-in kept subject %q, want subject-legacy", got)
	}
	if len(fake.addedSso) != 0 {
		t.Fatalf("the sign-in added %d rows to an account that had the provider", len(fake.addedSso))
	}

	// matched by the kept subject
	result, err = handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeGoogle, userAuth, "subject-legacy"),
		context.Background(),
		fake.store(),
	)
	requireSsoSignedIn(t, fake, result, err, "legacy")

	// another subject for the email is now refused
	fake.signed = nil
	fake.success = 0
	result, err = handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeGoogle, userAuth, "subject-other"),
		context.Background(),
		fake.store(),
	)
	requireSsoSubjectRefused(t, fake, result, err)
}

// A sign-in that loses the race to record the first subject to another
// subject is refused, like one that came after it.
func TestSsoLoginRefusesWhenAConcurrentSignInRecordedAnotherSubject(t *testing.T) {
	fake := newSsoLoginFakeStore()
	fake.concurrentProviderSub = "subject-first"
	userId := server.NewId()
	fake.addNetwork(userId, "raced")
	userAuth := "raced@example.invalid"
	fake.addSsoRow(userId, SsoAuthTypeApple, userAuth, "")

	result, err := handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeApple, userAuth, "subject-second"),
		context.Background(),
		fake.store(),
	)
	requireSsoSubjectRefused(t, fake, result, err)
	if fake.recorded != 1 {
		t.Fatalf("recorded %d times, want 1", fake.recorded)
	}
}

// An account whose email changed at the provider still signs in to its
// account by the subject its row keeps, and adds no row for the new email. A
// subject of another provider is not this provider's. Once one person's
// subject is kept by two accounts (two sign-ups with two emails), a third
// email matches neither and goes on by its email, while each email still
// signs in to its own account.
func TestSsoLoginFindsTheAccountBySubjectWhenTheEmailChanged(t *testing.T) {
	fake := newSsoLoginFakeStore()
	userId := server.NewId()
	fake.addNetwork(userId, "renamed")
	fake.addSsoRow(userId, SsoAuthTypeGoogle, "before@example.invalid", "subject-renamed")

	result, err := handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeGoogle, "after@example.invalid", "subject-renamed"),
		context.Background(),
		fake.store(),
	)
	requireSsoSignedIn(t, fake, result, err, "renamed")
	if len(fake.addedSso) != 0 || fake.recorded != 0 {
		t.Fatalf("the sign-in added %d rows and recorded %d subjects", len(fake.addedSso), fake.recorded)
	}

	// the subject of another provider is not this provider's
	result, err = handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeApple, "after@example.invalid", "subject-renamed"),
		context.Background(),
		fake.store(),
	)
	if err != nil || result.Network != nil || result.Error != nil {
		t.Fatalf("another provider's subject signed in: result=%+v err=%v", result, err)
	}

	// the same subject on a second account
	second := server.NewId()
	fake.addNetwork(second, "second")
	fake.addSsoRow(second, SsoAuthTypeGoogle, "second@example.invalid", "subject-renamed")
	fake.signed = nil
	result, err = handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeGoogle, "after@example.invalid", "subject-renamed"),
		context.Background(),
		fake.store(),
	)
	if err != nil || result.Network != nil || result.Error != nil || len(fake.signed) != 0 {
		t.Fatalf("a subject of two accounts signed in: result=%+v err=%v signed=%v", result, err, fake.signed)
	}
	result, err = handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeGoogle, "second@example.invalid", "subject-renamed"),
		context.Background(),
		fake.store(),
	)
	requireSsoSignedIn(t, fake, result, err, "second")
}

// The store failing under the subject check: a failed lookup by subject fails
// the sign-in and signs nothing, and a row removed while its subject is
// recorded leaves the sign-in to go on by its email, as before subjects.
func TestSsoLoginStoreFailuresDuringTheSubjectCheck(t *testing.T) {
	fake := newSsoLoginFakeStore()
	fake.subjectLookupErr = errors.New("synthetic lookup failure")
	userId := server.NewId()
	fake.addNetwork(userId, "failing")
	fake.addSsoRow(userId, SsoAuthTypeGoogle, "kept@example.invalid", "subject-failing")

	result, err := handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeGoogle, "moved@example.invalid", "subject-failing"),
		context.Background(),
		fake.store(),
	)
	if err == nil || !strings.Contains(err.Error(), "synthetic lookup failure") {
		t.Fatalf("a failed lookup by subject did not fail the sign-in: result=%+v err=%v", result, err)
	}
	if len(fake.signed) != 0 || fake.success != 0 || len(fake.addedSso) != 0 {
		t.Fatalf("a failed sign-in signed %v, marked %d successes, linked %d", fake.signed, fake.success, len(fake.addedSso))
	}

	gone := newSsoLoginFakeStore()
	gone.rowGoneOnRecord = true
	goneUserId := server.NewId()
	gone.addNetwork(goneUserId, "gone")
	gone.addSsoRow(goneUserId, SsoAuthTypeApple, "gone@example.invalid", "")
	result, err = handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeApple, "gone@example.invalid", "subject-gone"),
		context.Background(),
		gone.store(),
	)
	requireSsoSignedIn(t, gone, result, err, "gone")
	if gone.recorded != 1 {
		t.Fatalf("recorded %d times, want 1", gone.recorded)
	}
}

// A token without a subject (Microsoft) matches by its email as before and
// records nothing; a row that keeps a subject refuses it.
func TestSsoLoginWithoutSubjectMatchesByEmail(t *testing.T) {
	fake := newSsoLoginFakeStore()
	userId := server.NewId()
	fake.addNetwork(userId, "nosubject")
	userAuth := "nosubject@example.invalid"
	fake.addSsoRow(userId, SsoAuthTypeMicrosoft, userAuth, "")

	result, err := handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeMicrosoft, userAuth, ""),
		context.Background(),
		fake.store(),
	)
	requireSsoSignedIn(t, fake, result, err, "nosubject")
	if fake.recorded != 0 || fake.providerSub(t, userId, SsoAuthTypeMicrosoft) != "" {
		t.Fatal("a token without a subject recorded one")
	}

	kept := server.NewId()
	fake.addNetwork(kept, "kept")
	fake.addSsoRow(kept, SsoAuthTypeGoogle, "kept@example.invalid", "subject-kept")
	fake.signed = nil
	fake.success = 0
	result, err = handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeGoogle, "kept@example.invalid", ""),
		context.Background(),
		fake.store(),
	)
	requireSsoSubjectRefused(t, fake, result, err)
}

// A provider linked to an account by its email keeps the token's subject.
func TestSsoLinkKeepsTheSubject(t *testing.T) {
	fake := newSsoLoginFakeStore()
	userId := server.NewId()
	fake.addNetwork(userId, "linked")
	userAuth := "linked@example.invalid"
	fake.addSsoRow(userId, SsoAuthTypeGoogle, userAuth, "subject-google")

	result, err := handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeApple, userAuth, "subject-apple"),
		context.Background(),
		fake.store(),
	)
	requireSsoSignedIn(t, fake, result, err, "linked")
	if len(fake.addedSso) != 1 || fake.providerSub(t, userId, SsoAuthTypeApple) != "subject-apple" {
		t.Fatalf("the linked provider kept %q", fake.providerSub(t, userId, SsoAuthTypeApple))
	}

	// the linked row now refuses another subject for its email
	fake.signed = nil
	fake.success = 0
	fake.addedSso = nil
	result, err = handleLoginParsedAuthJwtWithStore(
		ssoSubjectTestArgs(AuthTypeApple, userAuth, "subject-other"),
		context.Background(),
		fake.store(),
	)
	requireSsoSubjectRefused(t, fake, result, err)
}

// A subject wider than the column, which no provider issues, binds nothing.
func TestSsoProviderSubFitsTheColumn(t *testing.T) {
	fits := strings.Repeat("s", ssoProviderSubMaxLength)
	if ssoProviderSub(fits) != fits {
		t.Fatal("a subject that fits was dropped")
	}
	if ssoProviderSub(fits+"s") != "" {
		t.Fatal("a subject wider than the column was kept")
	}
}

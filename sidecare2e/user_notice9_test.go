//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// NOTICE-9 (QD-1705, QD-1828, QD-1829): Dana's phone fills a password, a code and a passkey, each in the one window its
// system opens for the request, over the app the way its fill service opens it. The request's end ends the reads, however
// it ends, and leaves no second copy of her login. Her other phone, whose network's mail is on a device that is away,
// says so and makes no address. The site's assetlinks.json and the pinned browsers are the app's own check, over its own
// system's signers, before it asks for anything here.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	notice9Site   = "shop.example"
	notice9Origin = "https://" + notice9Site
	// a site Dana has no login for
	notice9Other = "https://bank.example"
	notice9User  = "dana"

	// a request whose person answers, and one nobody does
	notice9Window = 45 * time.Second
	notice9Unread = 2 * time.Second

	// where §15.4 keeps the mail of a Community network whose receiver is away (B8)
	notice9Away       = "Mail is on another of your devices, offline"
	notice9OnReceiver = "MAIL_ON_RECEIVER"

	// WebAuthn's flag of an authenticator that verified its person
	notice9Verified = 0x04
)

// What the app's book answers a fill, each call filling the parts it has.
type notice9Answer struct {
	Ok         bool   `json:"ok"`
	Code       string `json:"code"`
	Address    string `json:"address"`
	ApprovalId string `json:"approval_id"`
	EntryId    string `json:"entry_id"`
	Accounts   *struct {
		Logins []*sidecar.MailFillLogin `json:"logins"`
	} `json:"accounts"`
	Credential *struct {
		Origin      string `json:"origin"`
		Username    string `json:"username"`
		Password    string `json:"password"`
		OneTimeCode string `json:"one_time_code"`
		UntilMs     int64  `json:"until_ms"`
	} `json:"credential"`
	Categories *struct {
		Ready     bool     `json:"ready"`
		Receiver  string   `json:"receiver"`
		Addresses []string `json:"addresses"`
	} `json:"categories"`
	Registration *notice9Passkey `json:"registration"`
	Assertion    *notice9Passkey `json:"assertion"`
}

// WebAuthn's answer of either kind, its bytes in base64url.
type notice9Passkey struct {
	Id       string `json:"id"`
	Response struct {
		ClientDataJson    string `json:"clientDataJSON"`
		AuthenticatorData string `json:"authenticatorData"`
		PublicKey         string `json:"publicKey"`
		Signature         string `json:"signature"`
		UserHandle        string `json:"userHandle"`
	} `json:"response"`
}

// The parts of the book's state the case reads.
type notice9Book struct {
	Place *struct {
		Mode   string   `json:"mode"`
		Copy   string   `json:"copy"`
		Offers []string `json:"offers"`
	} `json:"place"`
	Addresses  []json.RawMessage `json:"addresses"`
	Categories []json.RawMessage `json:"categories"`
	Entries    []json.RawMessage `json:"entries"`
}

// Asks one of the book's calls, whose request must at least have parsed.
func askNotice9(t testing.TB, what string, call func(string) (string, error), request map[string]any) *notice9Answer {
	t.Helper()
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	text, err := call(string(encoded))
	answer := &notice9Answer{}
	if err != nil || json.Unmarshal([]byte(text), answer) != nil {
		t.Fatalf("%s was answered %d bytes that do not read: %v", what, len(text), err)
	}
	return answer
}

// Holds an answer to a refusal that carries nothing of the login.
func (self *notice9Answer) requireNothing(t testing.TB, when string) {
	t.Helper()
	if self.Ok || self.Code == "" || self.Accounts != nil || self.Credential != nil || self.Assertion != nil || self.Registration != nil {
		t.Errorf("%s the book still answered: ok %t, code %q, logins %t, credential %t, passkey %t", when, self.Ok, self.Code,
			self.Accounts != nil, self.Credential != nil, self.Assertion != nil || self.Registration != nil)
	}
}

// The app's address book as it stands.
func readNotice9Book(t testing.TB, app *sdk.Sidecar) *notice9Book {
	t.Helper()
	text, err := app.GetMail().Book().State()
	book := &notice9Book{}
	if err != nil || json.Unmarshal([]byte(text), book) != nil {
		t.Fatalf("the app's book did not read: %v", err)
	}
	return book
}

// The phone's key store, which answers nothing while the phone is locked.
type notice9Keys struct {
	*s12SdkKeyStore
	locked atomic.Bool
}

// Answers that it is locked while the phone is.
func (self *notice9Keys) GetSecret(name string) *sdk.SidecarSecret {
	if self.locked.Load() {
		return &sdk.SidecarSecret{Status: sdk.SidecarSecretLocked}
	}
	return self.s12SdkKeyStore.GetSecret(name)
}

// Answers that it is locked while the phone is.
func (self *notice9Keys) PutSecret(name, value string) int32 {
	if self.locked.Load() {
		return sdk.SidecarKeyStoreLocked
	}
	return self.s12SdkKeyStore.PutSecret(name, value)
}

// Answers that it is locked while the phone is.
func (self *notice9Keys) DeleteSecret(name string) int32 {
	if self.locked.Load() {
		return sdk.SidecarKeyStoreLocked
	}
	return self.s12SdkKeyStore.DeleteSecret(name)
}

// One request of the phone's system: the app opened for it alone, paused but for the request's one window, as the
// provider's activity opens it when the app is closed.
type notice9Fill struct {
	name  string
	phone *userSdkPhone
	app   *sdk.Sidecar
	mail  *sdk.SidecarMail
	// closed when the app heard that the window ended
	ended chan struct{}
}

// Opens the phone's app as the system does to fill in a sign-in: paused, then in one window as long as budget.
func openNotice9Fill(ctx context.Context, t testing.TB, name string, phone *userSdkPhone, keys sdk.SidecarKeyStore, budget time.Duration) *notice9Fill {
	t.Helper()
	phone.settings.InitiallyPaused = true
	app, err := sdk.NewSidecarLocal(phone.space, keys, phone.presence, phone.settings)
	if err != nil {
		t.Fatalf("open the app for %s: %v", name, err)
	}
	hearCaseApp(t, app)
	phone.app = app
	self := &notice9Fill{name: name, phone: phone, app: app, ended: make(chan struct{})}
	if !app.GetPaused() {
		t.Errorf("for %s the app ran before its system gave it a window", name)
	}
	if mail := app.GetMail(); mail != nil {
		askNotice9(t, name+" before its window", mail.Book().FillLogins, map[string]any{"origin": notice9Origin, "max": 4}).requireNothing(t, name+" before its window:")
	}
	app.RunWindow(sidecar.SidecarWindowFill, budget.Milliseconds(), s12SdkCallback(func(*sdk.SidecarResult, error) { close(self.ended) }))
	if app.GetPaused() {
		t.Errorf("for %s the app stayed paused in its window", name)
	}
	return self
}

// The book of the request's window, once the app attached its mail.
func (self *notice9Fill) book(ctx context.Context, t testing.TB) *sdk.SidecarMailBook {
	t.Helper()
	userRecoveryWait(ctx, t, "the mail of "+self.name, func() (bool, error) {
		self.mail = self.app.GetMail()
		return self.mail != nil, nil
	})
	return self.mail.Book()
}

// The activity ends, on the answer it gave or on the person's cancel: the window ends with it, and a book kept from it
// answers no more.
func (self *notice9Fill) close(ctx context.Context, t testing.TB, entryId string) {
	t.Helper()
	if err := self.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("close the app of %s: %v", self.name, err)
	}
	self.awaitEnd(ctx, t)
	if self.mail != nil {
		self.requireOver(t, entryId)
	}
}

// Waits until the window has closed.
func (self *notice9Fill) awaitEnd(ctx context.Context, t testing.TB) {
	t.Helper()
	select {
	case <-self.ended:
	case <-ctx.Done():
		t.Fatalf("the window of %s did not end: %v", self.name, ctx.Err())
	}
}

// Holds that nothing is filled in once the window has closed.
func (self *notice9Fill) requireOver(t testing.TB, entryId string) {
	t.Helper()
	book := self.mail.Book()
	when := self.name + " after its window:"
	askNotice9(t, when, book.FillLogins, map[string]any{"origin": notice9Origin, "max": 4}).requireNothing(t, when)
	askNotice9(t, when, book.FillCredential, map[string]any{"entry_id": entryId, "origin": notice9Origin}).requireNothing(t, when)
	askNotice9(t, when, book.GetPasskeyAssertion, map[string]any{
		"entry_id": entryId, "rp_id": notice9Site, "challenge": notice9Text([]byte("late")), "origin": notice9Origin, "user_verified": true,
	}).requireNothing(t, when)
}

// base64url without padding, as WebAuthn writes bytes.
func notice9Text(value []byte) string { return base64.RawURLEncoding.EncodeToString(value) }

// The bytes of a value in base64url.
func readNotice9Text(t testing.TB, what string, text string) []byte {
	t.Helper()
	value, err := base64.RawURLEncoding.Strict().DecodeString(text)
	if err != nil {
		t.Fatalf("%s is not base64url: %v", what, err)
	}
	return value
}

// Checks an assertion as the site does: made for this site, over this challenge and origin, by the key it registered.
func (self *notice9Passkey) requireSigned(t testing.TB, publicKey string, challenge []byte) {
	t.Helper()
	clientData := readNotice9Text(t, "the client data", self.Response.ClientDataJson)
	client := &struct{ Type, Challenge, Origin string }{}
	if err := json.Unmarshal(clientData, client); err != nil || client.Type != "webauthn.get" || client.Challenge != notice9Text(challenge) || client.Origin != notice9Origin {
		t.Fatalf("the passkey signed another request: %+v, %v", client, err)
	}
	authenticator := readNotice9Text(t, "the authenticator data", self.Response.AuthenticatorData)
	site := sha256.Sum256([]byte(notice9Site))
	if len(authenticator) < 37 || !bytes.Equal(authenticator[:32], site[:]) || authenticator[32]&notice9Verified == 0 {
		t.Fatal("the assertion is not for the shop, or does not say Dana was verified")
	}
	parsed, err := x509.ParsePKIXPublicKey(readNotice9Text(t, "the public key", publicKey))
	key, ok := parsed.(*ecdsa.PublicKey)
	if err != nil || !ok {
		t.Fatalf("the registered key is a %T: %v", parsed, err)
	}
	clientHash := sha256.Sum256(clientData)
	signed := sha256.Sum256(append(slices.Clone(authenticator), clientHash[:]...))
	if !ecdsa.VerifyASN1(key, signed[:], readNotice9Text(t, "the signature", self.Response.Signature)) {
		t.Fatal("the shop's registered key did not make this signature")
	}
}

// Holds the phone to one sealed copy of the login: none of its secrets stands in a file of the app's or its key store.
func requireNotice9Sealed(t testing.TB, phone *userSdkPhone, secrets map[string][]byte) {
	t.Helper()
	read := 0
	look := func(place string, data []byte) {
		for what, secret := range secrets {
			if bytes.Contains(data, secret) {
				t.Errorf("the phone keeps the %s readable in %s", what, place)
			}
		}
	}
	err := filepath.WalkDir(phone.settings.StateDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		read++
		look(filepath.Base(path), data)
		return nil
	})
	if err != nil || read == 0 {
		t.Fatalf("read the closed app's %d files: %v", read, err)
	}
	for name, value := range phone.keyStore.held() {
		data, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			t.Fatalf("the key store holds %s as something else than base64: %v", name, err)
		}
		look("its key store, as "+name, data)
	}
}

// The next point of the case, where a chaos run has the services turn count calls of the phone's apps away with a 503, or
// every one for 0. The func it returns ends that, which must have met one by then.
func (self *userReviewQualification) turnsPhoneAway(t testing.TB, world *userVariantWorld, count int) (over func()) {
	t.Helper()
	if !self.falls() {
		return func() {}
	}
	run := world.Ingress.AddFault(userVariantFault{Device: userVariantPhone, Status: http.StatusServiceUnavailable, Count: count})
	return func() {
		t.Helper()
		acted := run.Stop()
		if acted == 0 {
			t.Fatalf("%s: no call of the phone's was turned away", self.name)
		}
		self.faults++
		t.Logf("%s: %d calls of the phone's were turned away at checkpoint %d", self.name, acted, self.at)
	}
}

// What each read behind the offer of a new address is told on this phone, which the book sums up in one code.
func notice9MailReads(ctx context.Context, core *sidecar.Sidecar) string {
	mail, err := core.Mail()
	if err != nil {
		return fmt.Sprintf("the phone's mail: %v", err)
	}
	reading, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	place, placeErr := mail.Place(reading)
	status, statusErr := mail.Status(reading)
	burners, burnersErr := mail.Burners(reading)
	aliases, aliasesErr := mail.Aliases(reading)
	told := fmt.Sprintf("its place: %+v, %v; %d burners, %v; %d addresses, %v; its status: %v", place, placeErr, len(burners), burnersErr, len(aliases), aliasesErr, statusErr)
	if status != nil {
		told += fmt.Sprintf(", on %t, the receiver's problem %q", status.Enabled, status.Receiver.Problem)
	}
	// which of the network's label's two sources holds it
	labels, labelsErr := core.NetworkLabels()
	if labelsErr != nil {
		return told + fmt.Sprintf("; its label table: %v", labelsErr)
	}
	told += fmt.Sprintf("; its label table: %+v; its private zones: %v", labels.Networks(), core.PrivateNameZones())
	return told
}

// NOTICE-9.
func TestE2eUserNotice9(t *testing.T) {
	qualification := qualifyUserReview(t, "NOTICE-9", 2)
	closing := newCaseClose(t, "NOTICE-9", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Blocks = userMailWorldBlocks()
		settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
		settings.OpenApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			phone.settings.HostClass = sdk.SidecarHostClassAndroid
			return openUserSdkApp(t, phone)
		}
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenPhone(ctx, t)
		awaitWorldMemberVault(ctx, t, world.Phone.app.Core().ConfigFollower(), world.Network.MemberId())
		world.AllowMail(ctx, t)
		phone, screens := world.Phone, closing.Screens()
		identity := phone.app.Core().Identity()
		address := makeUserStart1Address(ctx, t, phone.app, "dana")

		// the shop's login, with a password and an authenticator key, saved in the open app
		capture := world.World.T3().Net().Capture()
		password := capture.CanaryText("shop password")
		seed := make([]byte, 20)
		rand.Read(seed)
		seedText := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(seed)
		saved := askNotice9(t, "saving the shop's login", phone.app.GetMail().Book().PutEntry, map[string]any{
			"address": address, "title": "Shop", "username": notice9User, "password": password, "urls": []string{notice9Origin + "/account?from=mail"},
			"totp": map[string]any{"secret_base32": seedText, "algorithm": "sha1", "digits": 6, "period": 30},
		})
		if !saved.Ok || saved.EntryId == "" {
			t.Fatalf("the open app did not save the shop's login: %s", saved.Code)
		}
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app: %v", err)
		}
		keys := &notice9Keys{s12SdkKeyStore: phone.keyStore}
		secrets := map[string][]byte{"shop's password": []byte(password), "shop's authenticator key": seed, "shop's authenticator key's text": []byte(seedText)}
		open := func(name string, budget time.Duration) *notice9Fill {
			t.Helper()
			return openNotice9Fill(ctx, t, name, phone, keys, budget)
		}
		// each request ends with its window, and leaves the phone as it was
		done := func(fill *notice9Fill) {
			t.Helper()
			fill.close(ctx, t, saved.EntryId)
			requireNotice9Sealed(t, phone, secrets)
		}
		selection := func(origin string, code bool) map[string]any {
			return map[string]any{"entry_id": saved.EntryId, "origin": origin, "code": code}
		}

		// 1. The password, for the login's own site alone. The choice shows her login and none of its secrets.
		// Under chaos every service turns the phone away for as long as the request lasts: what it fills is on the phone.
		served := qualification.turnsPhoneAway(t, world, 0)
		fill := open("the password request", notice9Window)
		book := fill.book(ctx, t)
		listed := askNotice9(t, "the shop's logins", book.FillLogins, map[string]any{"origin": notice9Origin, "max": 4})
		if !listed.Ok || listed.Accounts == nil || len(listed.Accounts.Logins) != 1 {
			t.Fatalf("the shop's sign-in offers no login: %q, %+v", listed.Code, listed.Accounts)
		}
		login := listed.Accounts.Logins[0]
		if login.EntryId.String() != saved.EntryId || login.Username != notice9User || !login.HasPassword || !login.HasTotp || !slices.Equal(login.Urls, []string{notice9Origin}) {
			t.Errorf("the shop's sign-in offers another login than Dana's: %+v", login)
		}
		if elsewhere := askNotice9(t, "another site's logins", book.FillLogins, map[string]any{"origin": notice9Other, "max": 4}); !elsewhere.Ok || elsewhere.Accounts == nil || len(elsewhere.Accounts.Logins) != 0 {
			t.Error("another site's sign-in offers Dana's shop login")
		}
		askNotice9(t, "the shop's password for another site", book.FillCredential, selection(notice9Other, false)).requireNothing(t, "for another site")
		filled := askNotice9(t, "the shop's password", book.FillCredential, selection(notice9Origin, false))
		if !filled.Ok || filled.Credential == nil || filled.Credential.Username != notice9User || filled.Credential.Password != password || filled.Credential.OneTimeCode != "" {
			t.Fatalf("the request did not get the shop's password alone: %q", filled.Code)
		}
		served()
		// the shop's own form, as the request filled it
		screens.Showed("phone", "the shop's sign-in", filled.Credential.Username+"\n"+filled.Credential.Password)
		screens.Says("phone", "the shop's sign-in", notice9User)
		offers := func() error {
			ready := askNotice9(t, "a sign-up's addresses", book.FillCategories, map[string]any{"max": 4})
			if !ready.Ok || ready.Categories == nil || !ready.Categories.Ready {
				return fmt.Errorf("%q, %+v", ready.Code, ready.Categories)
			}
			return nil
		}
		err := offers()
		if err != nil && 0 < qualification.faults {
			// the phone was turned away until just now: it finds the services again by itself, within the same request
			returned, cancel := context.WithTimeout(ctx, notice9Window/2)
			err = s5Wait(returned, offers)
			cancel()
		}
		if err != nil {
			t.Errorf("the phone that keeps the mail offers no new address: %v\n%s", err, notice9MailReads(ctx, phone.app.Core()))
		}
		done(fill)

		// the code, without the key that makes it
		fill = open("the code request", notice9Window)
		code := askNotice9(t, "the shop's code", fill.book(ctx, t).FillCredential, selection(notice9Origin, true))
		if !code.Ok || code.Credential == nil || code.Credential.Password != "" {
			t.Fatalf("the request did not get the shop's code alone: %q", code.Code)
		}
		until := time.UnixMilli(code.Credential.UntilMs)
		want, _, err := sidecar.MailTotpCode(&protocol.VaultTotp{
			Secret: seed, Algorithm: protocol.VaultTotpAlgorithm_VAULT_TOTP_SHA1, Digits: 6, Period: 30,
		}, until.Add(-time.Second))
		if err != nil || code.Credential.OneTimeCode != want {
			t.Errorf("the shop would refuse the code: %v", err)
		}
		done(fill)

		// a passkey made in one request and used in the next
		registering := []byte("the shop's registration")
		fill = open("the new passkey's request", notice9Window)
		made := askNotice9(t, "the shop's passkey", fill.book(ctx, t).CreatePasskey, map[string]any{
			"entry_id": saved.EntryId, "rp_id": notice9Site, "user_handle": notice9Text([]byte("shop-user-7")), "user_name": notice9User,
			"challenge": notice9Text(registering), "origin": notice9Origin, "user_verified": true,
		})
		if !made.Ok || made.Registration == nil || made.Registration.Id == "" || made.Registration.Response.PublicKey == "" {
			t.Fatalf("the request made no passkey: %q", made.Code)
		}
		done(fill)
		challenge := []byte("the shop's sign-in")
		assertion := map[string]any{
			"entry_id": saved.EntryId, "rp_id": notice9Site, "challenge": notice9Text(challenge), "origin": notice9Origin, "user_verified": true,
			"allow_credentials": []string{made.Registration.Id},
		}
		fill = open("the passkey request", notice9Window)
		book = fill.book(ctx, t)
		foreign := map[string]any{"entry_id": saved.EntryId, "rp_id": "bank.example", "challenge": notice9Text(challenge), "origin": notice9Other, "user_verified": true}
		askNotice9(t, "the passkey for another site", book.GetPasskeyAssertion, foreign).requireNothing(t, "a passkey for another site:")
		signed := askNotice9(t, "the shop's sign-in by passkey", book.GetPasskeyAssertion, assertion)
		if !signed.Ok || signed.Assertion == nil || signed.Assertion.Id != made.Registration.Id {
			t.Fatalf("the request got no answer of the shop's passkey: %q", signed.Code)
		}
		signed.Assertion.requireSigned(t, made.Registration.Response.PublicKey, challenge)
		done(fill)

		// she cancels, before anything was read
		fill = open("the canceled request", notice9Window)
		fill.book(ctx, t)
		done(fill)

		// nobody answers, and her system's time runs out with the sheet still open
		fill = open("the unanswered request", notice9Unread)
		fill.book(ctx, t)
		fill.awaitEnd(ctx, t)
		userRecoveryWait(ctx, t, "the unanswered request's app to pause", func() (bool, error) { return fill.app.GetPaused(), nil })
		fill.requireOver(t, saved.EntryId)
		done(fill)

		// the phone stays locked: her keys do not open, and the request gets nothing
		keys.locked.Store(true)
		fill = open("the locked phone's request", notice9Unread)
		userRecoveryWait(ctx, t, "the locked phone's app to say so", func() (bool, error) { return fill.app.GetState() == string(sidecar.SidecarStateLocked), nil })
		if fill.mail = fill.app.GetMail(); fill.mail != nil {
			askNotice9(t, "the locked phone's password", fill.mail.Book().FillCredential, selection(notice9Origin, false)).requireNothing(t, "on a locked phone")
		}
		fill.awaitEnd(ctx, t)
		done(fill)
		keys.locked.Store(false)
		t.Log("Each request read its own login in its own window, and nothing after it. A cancel, a timeout and a locked phone read nothing.")

		// 2. Dana's spare phone keeps no mail, and the phone that does is closed: it says where the mail is and makes no
		// address.
		spare := world.AddPhone(ctx, t)
		spareIdentity := spare.app.Core().Identity()
		if err := spare.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the spare phone's app: %v", err)
		}
		// or the first call of the spare phone's app is turned away as it opens
		opened := qualification.turnsPhoneAway(t, world, 1)
		signUp := openNotice9Fill(ctx, t, "the spare phone's sign-up", spare, spare.keyStore, notice9Window)
		// what it says of the mail is in the network's log, which an app just opened reads first
		world.standApp(ctx, t, spare)
		book = signUp.book(ctx, t)
		opened()
		choices := askNotice9(t, "the spare phone's addresses", book.FillCategories, map[string]any{"max": 4})
		if !choices.Ok || choices.Categories == nil || choices.Categories.Ready || choices.Categories.Receiver != "" || len(choices.Categories.Addresses) != 0 {
			t.Errorf("the spare phone's sign-up offers an address its network's mail cannot give: %q, %+v", choices.Code, choices.Categories)
		}
		for what, asked := range map[string]*notice9Answer{
			"a new category": askNotice9(t, "a new category", book.CreateCategory, map[string]any{"site": notice9Origin}),
			"a new address":  askNotice9(t, "a new address", book.CreateAddress, map[string]any{"local_part": "shop"}),
		} {
			if asked.Ok || asked.Code != notice9OnReceiver || asked.Address != "" || asked.ApprovalId != "" || asked.EntryId != "" {
				t.Errorf("with the mail's device away, %s was answered ok %t, %q, address %t, approval %t", what, asked.Ok, asked.Code, asked.Address != "", asked.ApprovalId != "")
			}
		}
		state := readNotice9Book(t, signUp.app)
		if state.Place == nil {
			t.Fatal("the spare phone does not say where its mail is")
		}
		screens.Showed("spare phone", "a sign-up's sheet", state.Place.Copy)
		screens.Says("spare phone", "a sign-up's sheet", notice9Away)
		if state.Place.Copy != notice9Away || len(state.Place.Offers) != 2 || len(state.Addresses)+len(state.Categories)+len(state.Entries) != 0 {
			t.Errorf("the spare phone's sheet says %+v over %d addresses", state.Place, len(state.Addresses)+len(state.Categories))
		}
		signUp.close(ctx, t, saved.EntryId)
		t.Log("The spare phone names the device its mail is on and that it is away, and makes no address.")

		// she opens her phone's app again: the one login, the one address, and nothing the spare phone asked for
		phone.settings.InitiallyPaused = false
		phone.app = openUserSdkApp(t, phone)
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		world.StandPhone(ctx, t)
		userRecoveryWait(ctx, t, "Dana's address in the reopened app", func() (bool, error) { return userStart1HoldsAddress(phone.app, address), nil })
		whole := readNotice9Book(t, phone.app)
		if len(whole.Entries) != 1 || len(whole.Addresses) != 1 || len(whole.Categories) != 0 {
			t.Errorf("after the requests the phone keeps %d logins, %d addresses and %d categories", len(whole.Entries), len(whole.Addresses), len(whole.Categories))
		}

		// the password is the capture's own canary; no device shows the key that makes the codes, and no service may hold it
		capture.AddSecret("shop authenticator key", seed)
		capture.Forbid("shop authenticator key's text", []byte(seedText))
		effects := closing.Effects()
		for _, sidecarId := range []sidecar.Id{identity.SidecarId, spareIdentity.SidecarId} {
			effects.Did("enrollment", sidecarId.String())
		}
		effects.Read("enrollment", func(ctx context.Context) ([]string, error) {
			return caseEnrolledSidecars(ctx, world.Network.NetworkId)
		})
		// the spare phone keeps an island of its own
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{spareIdentity.SidecarId})
		closing.expect(&caseNetwork{
			network: world.Network, client: phone.app.Core().ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{identity.SidecarId: "phone"},
			// the app makes Dana's vault as it opens, before she sets up her mail
			statements: []string{"repo_create(vault) by phone", "key_register by phone", "repo_create(mailcfg) by phone", "repo_create(mailbox) by phone"},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

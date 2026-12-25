//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAIL-2 on the hosted store: a category's address, label and password for a shop's sign-up, and what the shop's mail
// does.

package sidecare2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	userMail2ShopHost   = "notebook-shop.example"
	userMail2ShopSite   = "https://" + userMail2ShopHost + "/signup"
	userMail2BinderHost = "binder-shop.example"
	userMail2BinderSite = "https://" + userMail2BinderHost + "/account"
	userMail2ShopCode   = "583902"
	// The second shop's one-time auth, as its page shows the key.
	userMail2BinderTotp = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
)

// One answer of an agent's tool, whole, as the agent's model reads it, and whether it was a refusal.
func askUserMailAgent(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return err.Error(), true
	}
	return userMailJson(t, reply), reply.IsError
}

// The shop's side of a passkey: it checks that signature is the registered key's over the challenge it sent.
func checkUserMail2Passkey(t testing.TB, publicKey string, authenticatorData, clientDataJson, signature string) {
	t.Helper()
	decode := func(text string) []byte {
		t.Helper()
		value, err := base64.RawURLEncoding.DecodeString(text)
		if err != nil || len(value) == 0 {
			t.Fatalf("the passkey answered %q: %v", text, err)
		}
		return value
	}
	parsed, err := x509.ParsePKIXPublicKey(decode(publicKey))
	if err != nil {
		t.Fatalf("the shop cannot read the passkey's public key: %v", err)
	}
	key, ok := parsed.(*ecdsa.PublicKey)
	if !ok {
		t.Fatalf("the passkey's public key is a %T", parsed)
	}
	clientDataHash := sha256.Sum256(decode(clientDataJson))
	signed := sha256.Sum256(append(decode(authenticatorData), clientDataHash[:]...))
	if !ecdsa.VerifyASN1(key, signed[:], decode(signature)) {
		t.Fatal("the shop does not verify the passkey's signature")
	}
}

// MAIL-2 as Sam does it on the phone, on the hosted store.
func TestE2eUserMail2Category(t *testing.T) {
	requireUserSdkFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	qualification := newUserVariantRun(t, "MAIL-2", string(userVariantHosted))
	closing := newCaseClose(t, "MAIL-2", nil)
	executable := buildUserGatewayUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserMailSdkWorld(t, closing, nil)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		cut := &userMailCut{run: qualification, world: world, points: 4, blocks: []string{WorldBlockEvs, WorldBlockMxedge, WorldBlockSockets}}
		home := openUserMailHome(ctx, t, world, space, "sam-shop-category", &userMailHomeSettings{Receives: true})
		// the laptop indexes what it takes in, as its daemon does (sidecar/cli's daemon_clients.go)
		laptopEvs, err := home.laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if err := home.laptop.Sidecar().BindSearchWrites(laptopEvs); err != nil {
			t.Fatal(err)
		}
		home.searches = true
		runUserMail2Category(ctx, t, closing, cut, home, executable, git)
		qualification.Complete()
	})
}

// The phone's password provider offers no category for the shop, so he makes one there by his face, signs up with a
// password and a passkey, and takes the code from its chip. A second shop joins the category, the first password is
// rotated, and the laptop signs in. An agent on the laptop sees none of it. Then his two devices make a category for
// the same site at once.
func runUserMail2Category(ctx context.Context, t testing.TB, closing *caseClose, cut *userMailCut, home *userMailHome, executable, git string) {
	t.Helper()
	world := home.world
	phone, closePhone := home.openPhone(ctx, t, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
	defer closePhone()
	sam := newCasePerson(closing, "sam", nil)
	book, inbox := phone.app.GetMail().Book(), phone.app.GetMail().Inbox()
	phoneMail, err := phone.app.Core().Mail()
	if err != nil {
		t.Fatal(err)
	}
	capture := world.T3().Net().Capture()

	// The shop's form. Sam's vault knows no login there and offers no category, so he takes a new one.
	fill := func(call func(string) (string, error), request any) *userMailBookAnswer {
		t.Helper()
		return userMailBook(t, func() (string, error) { return call(userMailJson(t, request)) })
	}
	shopOrigin := map[string]any{"origin": "https://" + userMail2ShopHost, "max": 8}
	if known := fill(book.FillLogins, shopOrigin); !known.Ok || known.Accounts == nil || len(known.Accounts.Logins) != 0 {
		t.Fatalf("a new phone already offers a login at the shop: %+v", known)
	}
	offered := func() []string {
		t.Helper()
		answer := fill(book.FillCategories, map[string]any{"max": 8})
		var categories struct {
			Ready     bool
			Addresses []string
		}
		if !answer.Ok || json.Unmarshal(answer.Categories, &categories) != nil || !categories.Ready {
			t.Fatalf("the phone's provider offers no categories: %+v", answer)
		}
		return categories.Addresses
	}
	if addresses := offered(); len(addresses) != 0 {
		t.Fatalf("the provider offers %q before Sam made a category", addresses)
	}
	shop := makeUserMailCategory(ctx, t, sam, "Sam's phone", phone.app, userMail2ShopSite, "notebookshop")
	if shop.Address != "notebookshop@"+shop.Label+"."+home.domain || shop.EntryId == "" || shop.NoVaultEntry {
		t.Fatalf("Sam's new category is %+v", shop)
	}
	closing.Plant(capture, "the category's address", shop.Address)
	if addresses := offered(); !slices.Equal(addresses, []string{shop.Address}) {
		t.Fatalf("the provider offers %q, not the category Sam made", addresses)
	}
	category := awaitUserMailCategory(ctx, t, phone.app, shop.Label, 1)
	if category.CurrentAddress != shop.Address || category.Replying || category.State != "live" || len(category.AddressHistory) != 1 {
		t.Errorf("the phone shows the category as %+v", category)
	}
	closing.Screens().Showed("Sam's phone", "the category", userMailJson(t, category))
	burnerOf := func(label string) *sidecar.MailBurnerInfo {
		t.Helper()
		burners, err := phoneMail.Burners(ctx)
		if err != nil {
			t.Fatal(err)
		}
		index := slices.IndexFunc(burners, func(burner *sidecar.MailBurnerInfo) bool { return burner.Label == label })
		if index < 0 {
			t.Fatalf("the phone holds no burner %s", label)
		}
		return burners[index]
	}
	zone, err := worldDeviceZone(ctx, home.laptop)
	if err != nil {
		t.Fatal(err)
	}
	checkBurnerDnsRecords(ctx, t, zone.Root, home.network, shop.Label+"."+home.domain, false)
	awaitBurnerRecipient(ctx, t, home.mail, burnerOf(shop.Label), home.settings)

	cut.point(t)

	// He signs up with a password the phone draws and a passkey.
	draw := func() string {
		t.Helper()
		answer := fill(book.GeneratePassword, map[string]any{"policy": map[string]any{"length": 24, "classes": []string{"lowercase", "uppercase", "digits"}}})
		if len(answer.Password) != 24 {
			t.Fatalf("the phone drew no password: %+v", answer)
		}
		closing.Plant(capture, "a site's password", answer.Password)
		closing.Screens().Showed("Sam's phone", "a drawn password", answer.Password)
		return answer.Password
	}
	firstPassword := draw()
	if saved := fill(book.PutEntry, map[string]any{"entry_id": shop.EntryId, "username": shop.Address, "password": firstPassword}); !saved.Ok {
		t.Fatalf("save the shop's password: %+v", saved)
	}
	var passkey struct {
		Ok           bool
		Code         string
		Registration *struct {
			Id       string
			Response struct{ PublicKey string }
		}
		Assertion *struct {
			Id       string
			Response struct{ AuthenticatorData, ClientDataJSON, Signature string }
		}
	}
	text := func(value string) string { return base64.RawURLEncoding.EncodeToString([]byte(value)) }
	userMailAnswer(t, &passkey, func() (string, error) {
		return book.CreatePasskey(userMailJson(t, map[string]any{"entry_id": shop.EntryId, "rp_id": userMail2ShopHost, "user_handle": text("sam-1"),
			"user_name": shop.Address, "challenge": text("the shop's first challenge"), "origin": "https://" + userMail2ShopHost, "user_verified": true}))
	})
	if !passkey.Ok || passkey.Registration == nil {
		t.Fatalf("the phone made no passkey for the shop: %s", passkey.Code)
	}
	credentialId, publicKey := passkey.Registration.Id, passkey.Registration.Response.PublicKey

	// Mail to Sam's own address is in All inboxes. The shop's is in its category alone.
	const ownSubject, codeSubject, orderSubject = "Your library card", "Verify your notebook shop signup", "Your notebook order"
	home.deliver(ctx, t, home.route(ctx, t, home.laptop.Sidecar(), home.domain), "library", home.address, ownSubject, "card@"+world.dnssec.sender.Domain(), "Your card is ready.")
	shopRoute := home.route(ctx, t, home.laptop.Sidecar(), shop.Label+"."+home.domain)
	home.deliver(ctx, t, shopRoute, "account", shop.Address, codeSubject, "verify@"+world.dnssec.sender.Domain(), "Your verification code is "+userMail2ShopCode+".")
	inCategory := userMailJson(t, map[string]any{"folder": "inbox", "burner_labels": []string{shop.Label}})
	row := awaitUserMailRow(ctx, t, inbox, inCategory, codeSubject)
	if row.Code != userMail2ShopCode || row.BurnerLabel != shop.Label || row.Address != shop.Address {
		t.Errorf("the category's row is %+v", row)
	}
	awaitUserMailRow(ctx, t, inbox, `{"folder":"inbox","inboxes":true}`, ownSubject)
	if subjects := userMailSubjects(t, inbox, `{"folder":"inbox","inboxes":true}`); !slices.Equal(subjects, []string{ownSubject}) {
		t.Errorf("All inboxes shows %q", subjects)
	}
	if subjects := userMailSubjects(t, inbox, inCategory); !slices.Equal(subjects, []string{codeSubject}) {
		t.Errorf("the category's inbox shows %q", subjects)
	}
	codes := userMailBook(t, func() (string, error) { return book.Codes(0) })
	if !codes.Ok || len(codes.Codes) != 1 || codes.Codes[0].Code != userMail2ShopCode || codes.Codes[0].Address != shop.Address ||
		!strings.HasSuffix(row.Id, codes.Codes[0].MessageId) {
		t.Errorf("the phone's code chips are %s", userMailJson(t, codes))
	}
	closing.Screens().Showed("Sam's phone", "the code chip", userMailJson(t, codes.Codes))
	closing.Screens().Says("Sam's phone", "the code chip", userMail2ShopCode)

	cut.point(t)

	// A second shop in the same category keeps its own password and one-time auth.
	binderPassword := draw()
	binder := fill(book.PutEntry, map[string]any{"address": shop.Address, "title": userMail2BinderSite, "urls": []string{userMail2BinderSite},
		"username": shop.Address, "password": binderPassword, "notes": "Send binders to the rehearsal studio.",
		"totp": map[string]any{"secret_base32": userMail2BinderTotp, "algorithm": "sha1", "digits": 6, "period": 30}})
	if !binder.Ok || binder.EntryId == "" || binder.EntryId == shop.EntryId || !binder.Entry.HasTotp {
		t.Fatalf("the second shop's entry is %s", userMailJson(t, binder))
	}
	for _, site := range awaitUserMailCategory(ctx, t, phone.app, shop.Label, 2).Sites {
		if first := site.EntryId == shop.EntryId; site.Address != shop.Address || !site.HasPassword || site.HasPasskey != first || site.HasTotp == first {
			t.Errorf("a site's card is %+v", site)
		}
	}

	// He rotates the shop's password. The old one is dated in that site's notes and kept in its history.
	const ownNote = "Pick up notebooks on Thursdays."
	if noted := fill(book.PutEntry, map[string]any{"entry_id": shop.EntryId, "notes": ownNote}); !noted.Ok {
		t.Fatalf("write the shop's note: %+v", noted)
	}
	secondPassword := draw()
	rotatedOn := time.Now()
	rotated := fill(book.PutEntry, map[string]any{"entry_id": shop.EntryId, "password": secondPassword, "rotate": true})
	if !rotated.Ok || rotated.Entry == nil || rotated.Entry.Password != secondPassword {
		t.Fatalf("rotate the shop's password: %+v", rotated)
	}
	lines := strings.Split(rotated.Entry.Notes, "\n")
	if len(lines) != 2 || lines[0] != ownNote || !strings.Contains(lines[1], firstPassword) ||
		!strings.HasPrefix(lines[1], rotatedOn.Format(time.DateOnly)) && !strings.HasPrefix(lines[1], time.Now().Format(time.DateOnly)) {
		t.Errorf("the shop's notes after the rotation are %q", rotated.Entry.Notes)
	}
	shopEntryId, err := sidecar.ParseId(shop.EntryId)
	if err != nil {
		t.Fatal(err)
	}
	binderEntryId, err := sidecar.ParseId(binder.EntryId)
	if err != nil {
		t.Fatal(err)
	}
	var onLaptop *protocol.VaultEntry
	userRecoveryWait(ctx, t, "the rotated password on the laptop", func() (bool, error) {
		entry, err := home.mail.VaultEntry(ctx, shopEntryId)
		onLaptop = entry
		return err == nil && entry.GetPassword() == secondPassword, err
	})
	if !slices.Equal(onLaptop.GetPasswordHistory(), []string{firstPassword}) || onLaptop.GetNotes() != rotated.Entry.Notes {
		t.Errorf("the laptop holds %d earlier passwords and the notes %q", len(onLaptop.GetPasswordHistory()), onLaptop.GetNotes())
	}
	if other, err := home.mail.VaultEntry(ctx, binderEntryId); err != nil || other.GetPassword() != binderPassword || len(other.GetPasswordHistory()) != 0 ||
		other.GetNotes() != "Send binders to the rehearsal studio." {
		t.Errorf("the second shop's entry changed with the first's: %v", err)
	}

	cut.point(t)

	// The laptop signs in at each shop with that shop's login and nothing of the other's.
	for _, site := range []struct {
		host, password string
		entryId        sidecar.Id
	}{{userMail2ShopHost, secondPassword, shopEntryId}, {userMail2BinderHost, binderPassword, binderEntryId}} {
		origin := "https://" + site.host
		logins, err := home.mail.FillLogins(ctx, &sidecar.MailFillQuery{Origin: origin, Max: 8})
		if err != nil || len(logins.Logins) != 1 || logins.Logins[0].EntryId != site.entryId {
			t.Errorf("the laptop's logins at %s are %s, %v", site.host, userMailJson(t, logins), err)
			continue
		}
		login, err := home.mail.FillCredential(ctx, &sidecar.MailFillSelection{EntryId: site.entryId, Origin: origin})
		if err != nil || login.Username != shop.Address || login.Password != site.password {
			t.Errorf("the laptop's login at %s did not fill: %v", site.host, err)
		}
	}
	if _, err := home.mail.FillCredential(ctx, &sidecar.MailFillSelection{EntryId: shopEntryId, Origin: "https://" + userMail2BinderHost}); err == nil {
		t.Error("the laptop filled the first shop's password at the second")
	}
	oneTime := fill(book.FillCredential, map[string]any{"entry_id": binder.EntryId, "origin": "https://" + userMail2BinderHost, "code": true})
	if !oneTime.Ok || oneTime.Credential == nil || len(oneTime.Credential.OneTimeCode) != 6 || oneTime.Credential.Password != "" {
		t.Errorf("the second shop's one-time code filled as %+v", oneTime)
	}
	userMailAnswer(t, &passkey, func() (string, error) {
		return book.GetPasskeyAssertion(userMailJson(t, map[string]any{"entry_id": shop.EntryId, "rp_id": userMail2ShopHost, "challenge": text("the shop's second challenge"),
			"origin": "https://" + userMail2ShopHost, "user_verified": true, "allow_credentials": []string{credentialId}}))
	})
	if !passkey.Ok || passkey.Assertion == nil || passkey.Assertion.Id != credentialId {
		t.Fatalf("the passkey did not sign in: %s", passkey.Code)
	}
	checkUserMail2Passkey(t, publicKey, passkey.Assertion.Response.AuthenticatorData, passkey.Assertion.Response.ClientDataJSON, passkey.Assertion.Response.Signature)
	var elsewhere struct {
		Ok   bool
		Code string
	}
	userMailAnswer(t, &elsewhere, func() (string, error) {
		return book.GetPasskeyAssertion(userMailJson(t, map[string]any{"entry_id": shop.EntryId, "rp_id": userMail2BinderHost, "challenge": text("another shop's challenge"),
			"origin": "https://" + userMail2BinderHost, "user_verified": true}))
	})
	if elsewhere.Ok || elsewhere.Code != "MAIL_PASSKEY_SITE" {
		t.Errorf("another site got %+v for the shop's passkey", elsewhere)
	}

	cut.point(t)

	// The order, whose confirmation the agent may read.
	home.deliver(ctx, t, shopRoute, "account", shop.Address, orderSubject, "order@"+world.dnssec.sender.Domain(), "Your marigold hardcover notebook is ready for pickup.")
	awaitUserMailRow(ctx, t, inbox, inCategory, orderSubject)
	if home.searches {
		findUserMail2Order(ctx, t, home, phone.app, orderSubject, "marigold")
	}

	checkUserMail2Agent(ctx, t, home, executable, t.TempDir(), git, row.Id, []string{shop.EntryId, binder.EntryId}, map[string]string{
		"the sign-in code": userMail2ShopCode, "the shop's password": secondPassword, "the shop's old password": firstPassword,
		"the second shop's password": binderPassword, "the one-time auth's secret": userMail2BinderTotp, "a passkey": credentialId,
	})

	makeUserMail2TwoAtOnce(ctx, t, home, sam, phone, shop.Label)
	// what the library and the shop sent is in Sam's mailbox once each
	for _, name := range []string{"card", "verify", "order"} {
		closing.Effects().Did(userMail1ListEffect, name+"@"+world.dnssec.sender.Domain())
	}
	closing.Effects().Read(userMail1ListEffect, userMailHeld(home.mail))
	leaveOutUserMailReads(closing)
	home.finish(ctx, t, closing)
}

// Sam looks for a word of the order on the phone, and finds that one message.
func findUserMail2Order(ctx context.Context, t testing.TB, home *userMailHome, phone *sdk.Sidecar, subject, word string) {
	t.Helper()
	order, err := home.world.AwaitMailMessage(ctx, home.laptop, home.mail, subject, nil, home.settings)
	if err != nil {
		t.Fatal(err)
	}
	search := phone.GetSearch()
	if search == nil {
		t.Fatal("the phone has no search")
	}
	search.SetForeground(true)
	search.SetConditions(true, true, false)
	repoId, err := sdk.IdFromBytes(order.Read.RepoId.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	repos := sdk.NewIdList()
	repos.Add(repoId)
	var hits []*sdk.SidecarSearchHit
	defer func() {
		if len(hits) == 0 {
			t.Log(userMail2SearchState(ctx, home, phone.Core(), order.Read.RepoId, word))
		}
	}()
	userRecoveryWait(ctx, t, "the order in the phone's search", func() (bool, error) {
		hits = readUserFindResults(ctx, t, search, &sdk.SidecarSearchQuery{Text: word, Scope: sdk.SidecarSearchScopeLatest, RepoIds: repos, Remote: sdk.SidecarSearchRemoteOff})
		return 0 < len(hits), nil
	})
	requireUserMailShopOrderHit(t, ctx, phone.Core(), order.Read.RepoId, order, hits)
}

// What each of Sam's devices holds of his mailbox's index, and what the device that receives finds, for a search that
// found nothing.
func userMail2SearchState(ctx context.Context, home *userMailHome, phone *sidecar.Sidecar, repoId sidecar.Id, word string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lines := []string{}
	for name, core := range map[string]*sidecar.Sidecar{"phone": phone, "receiver": home.laptop.Sidecar()} {
		status, err := core.GetSearchStatus(&repoId)
		lines = append(lines, fmt.Sprintf("the %s's index: %+v (%v)", name, status, err))
	}
	stream, err := home.mail.Search(ctx, &sidecar.MailSearchArgs{Text: word})
	if err != nil {
		return strings.Join(append(lines, fmt.Sprintf("the receiver's search: %v", err)), "\n")
	}
	defer stream.Close()
	page, progress, done, err := stream.Next()
	return strings.Join(append(lines, fmt.Sprintf("the receiver's search: %d hits, %+v, done %t (%v)", len(page), progress, done, err)), "\n")
}

// An agent on the laptop reads Sam's mail. The sign-in code is withheld from it, no tool of its opens the vault, and
// nothing it is answered holds one of secrets.
func checkUserMail2Agent(ctx context.Context, t testing.TB, home *userMailHome, executable, project, git, codeMessageId string, entryIds []string, secrets map[string]string) {
	t.Helper()
	harness := newUserRecordHarness(ctx, t, executable, project, git, home.laptop)
	// ur holds each hook to its own bound and says when the daemon missed it, which fails the hook here; how fast this
	// host starts ur is REC-1's to time
	harness.startAllowance = userRecordHarnessStart
	harness.install(ctx, t)
	const sessionId = "sam-orders"
	harness.writeTranscript(t, sessionId, "I will look for your order.")
	harness.hook(ctx, t, sessionId, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
	harness.hook(ctx, t, sessionId, "UserPromptSubmit", map[string]any{"prompt": "Is my notebook ready, and what is the shop's sign-in code?"})
	session, _ := openUserRecordApprovalRelay(ctx, t, harness)
	defer session.Close()
	answers := map[string]string{}
	ask := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		answer, refused := askUserMailAgent(ctx, t, session, tool, args)
		answers[tool+" "+userMailJson(t, args)] = answer
		return answer, refused
	}
	list, refused := ask("mail_list", map[string]any{})
	if refused || !strings.Contains(list, "Your notebook order") || !strings.Contains(list, `"sign_in"`) {
		t.Errorf("the agent's list is %s", list)
	}
	if read, refused := ask("mail_read", map[string]any{"id": codeMessageId}); refused || !strings.Contains(read, "sign-in code") {
		t.Errorf("the agent's read of the code's message is %s", read)
	}
	mailboxId, ok := worldMemberMailboxId(home.laptop)
	if !ok {
		t.Fatal("Sam's laptop has no mailbox")
	}
	for _, entryId := range entryIds {
		id, err := sidecar.ParseId(entryId)
		if err != nil {
			t.Fatal(err)
		}
		if read, refused := ask("evs_read", map[string]any{"repo": mailboxId.String(), "path": sidecar.MailVaultPath(id)}); !refused {
			t.Errorf("an agent opened a vault entry: %s", read)
		}
	}
	if listed, refused := ask("evs_list", map[string]any{"repo": mailboxId.String(), "path": "vault"}); !refused {
		t.Errorf("an agent listed the vault: %s", listed)
	}
	for _, secret := range secrets {
		ask("search", map[string]any{"query": secret})
	}
	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			t.Fatalf("list the agent's tools: %v", err)
		}
		for _, word := range []string{"password", "passkey", "vault", "burner", "code"} {
			if strings.Contains(tool.Name, word) {
				t.Errorf("an agent has the tool %s", tool.Name)
			}
		}
	}
	for asked, answer := range answers {
		for name, secret := range secrets {
			// a search's answer repeats the words it was asked for
			if strings.Contains(answer, secret) && !strings.Contains(asked, secret) {
				t.Errorf("%s told an agent %s", asked, name)
			}
		}
	}
	harness.hook(ctx, t, sessionId, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
	if err := session.Close(); err != nil {
		t.Error(err)
	}
}

// The phone and the laptop make a category for the same new site at the same moment. Each gets an address of its own,
// both devices show both, and neither takes the other's entry.
func makeUserMail2TwoAtOnce(ctx context.Context, t testing.TB, home *userMailHome, sam *casePerson, phone *userSdkPhone, usedLabel string) {
	t.Helper()
	const site = "https://garden-seeds.example/join"
	ask := func() *userMailBookAnswer {
		t.Helper()
		return userMailBook(t, func() (string, error) { return phone.app.GetMail().Book().CreateCategory(`{"site":"` + site + `"}`) })
	}
	held := ask()
	if held.Ok || held.ApprovalId == "" {
		t.Fatalf("the phone's second category did not wait for Sam: %+v", held)
	}
	sam.approve(ctx, t, "Sam's phone", phone.app, &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "alias_create", Reads: []string{"gardenseeds"}})
	type made struct {
		address, label string
		entryId        sidecar.Id
		err            error
	}
	start, onLaptop := make(chan struct{}), make(chan made, 1)
	go func() {
		<-start
		created, err := home.mail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: site})
		if err != nil {
			onLaptop <- made{err: err}
			return
		}
		onLaptop <- made{address: created.Address, label: created.Label, entryId: created.EntryId}
	}()
	close(start)
	var onPhone *userMailBookAnswer
	userRecoveryWait(ctx, t, "the phone's second category", func() (bool, error) {
		onPhone = ask()
		return onPhone.Ok, fmt.Errorf("it answered %s %s", onPhone.Code, onPhone.Message)
	})
	laptop := <-onLaptop
	if laptop.err != nil {
		t.Fatalf("the laptop's category made at the same moment: %v", laptop.err)
	}
	if onPhone.Label == laptop.label || onPhone.Label == usedLabel || laptop.label == usedLabel || onPhone.EntryId == laptop.entryId.String() {
		t.Fatalf("two devices share a category: %s and %s", onPhone.Label, laptop.label)
	}
	for _, label := range []string{onPhone.Label, laptop.label} {
		category := awaitUserMailCategory(ctx, t, phone.app, label, 1)
		if want := "gardenseeds@" + label + "." + home.domain; category.Sites[0].Address != want || category.Sites[0].Title != site {
			t.Errorf("the phone shows %s as %+v", label, category.Sites[0])
		}
	}
	userRecoveryWait(ctx, t, "both entries on the laptop", func() (bool, error) {
		entries, err := home.mail.VaultEntries(ctx)
		if err != nil {
			return false, err
		}
		addresses := []string{}
		for _, entry := range entries {
			addresses = append(addresses, entry.GetAddress())
		}
		return slices.Contains(addresses, onPhone.Address) && slices.Contains(addresses, laptop.address), fmt.Errorf("the laptop holds %d entries", len(entries))
	})
}

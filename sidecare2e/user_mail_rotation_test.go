//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAIL-3: a category's address is replaced, for a shop that moves over and a spammer who does not, on the hosted
// store.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userMail3NotebookSite = "https://notebook-shop.example/account"
	userMail3GardenSite   = "https://garden-seeds.example/account"
	// How long the laptop keeps an address it rotates: long enough for one more message to it.
	userMail3ShortKeep = 40 * time.Second
)

// One of Sam's categories as a correspondent knows it.
type userMail3Category struct {
	made  *userMailBookAnswer
	route *WorldMailDns
	// The reply its correspondent got, and the selector that signed it.
	reply    *sidecartest.MxTransaction
	selector string
}

// What MAIL-3 asks of its world, on either store.
func configureUserMail3World(settings *WorldSettings) {
	settings.Blocks = append(settings.Blocks, WorldBlockSmtpedge)
	// Sam makes five addresses here in one day, and Community takes three. The limit has cases of its own.
	settings.T3.SidecarLimits.LimitKeyValues["mail_burner_creates_per_day"] = 10
}

// A home that takes and sends mail, and keeps a rotated key for only a short time.
func userMail3Home() *userMailHomeSettings {
	return &userMailHomeSettings{Receives: true, Sends: true, RotationKeep: userMail3ShortKeep}
}

// MAIL-3 as Sam does it in the app, on the hosted store.
func TestE2eUserMail3Rotation(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := newUserVariantRun(t, "MAIL-3", string(userVariantHosted))
	closing := newCaseClose(t, "MAIL-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserMailSdkWorld(t, closing, configureUserMail3World)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		cut := &userMailCut{run: qualification, world: world, points: 4, blocks: []string{WorldBlockEvs, WorldBlockMxedge, WorldBlockSmtpedge}}
		runUserMail3Rotation(ctx, t, closing, cut, openUserMailHome(ctx, t, world, space, "sam-rotation", userMail3Home()))
		qualification.Complete()
	})
}

// He makes two categories on the phone and answers both shops from them, and nothing the shops can put side by side but
// the network's name tells that one person wrote. He rotates the first address on the phone, which keeps it for 30
// days, moves the shop over, and burns it when a spammer has it. The second he rotates on a laptop that keeps an old
// address for seconds, and that one ends by itself.
func runUserMail3Rotation(ctx context.Context, t testing.TB, closing *caseClose, cut *userMailCut, home *userMailHome) {
	t.Helper()
	world := home.world
	home.settings.DeliveryTimeout = time.Minute
	phone, closePhone := home.openPhone(ctx, t, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
	defer closePhone()
	sam := newCasePerson(closing, "sam", nil)
	book, inbox := phone.app.GetMail().Book(), phone.app.GetMail().Inbox()
	shop := world.dnssec.sender
	support := shop.Address("support")
	capture := world.T3().Net().Capture()
	effects := closing.Effects()
	zone, err := worldDeviceZone(ctx, home.laptop)
	if err != nil {
		t.Fatal(err)
	}

	// The burner of label as the laptop holds it now, and nil before it reads one.
	burnerOf := func(label string) *sidecar.MailBurnerInfo {
		t.Helper()
		burners, err := home.mail.Burners(ctx)
		if err != nil {
			return nil
		}
		index := slices.IndexFunc(burners, func(burner *sidecar.MailBurnerInfo) bool { return burner.Label == label })
		if index < 0 {
			return nil
		}
		return burners[index]
	}
	awaitBurner := func(label string) {
		t.Helper()
		var burner *sidecar.MailBurnerInfo
		userRecoveryWait(ctx, t, "the laptop's burner "+label, func() (bool, error) {
			burner = burnerOf(label)
			return burner != nil, nil
		})
		awaitBurnerRecipient(ctx, t, home.mail, burner, home.settings)
	}
	deliver := func(route *WorldMailDns, address, subject, id, body string) {
		t.Helper()
		home.deliver(ctx, t, route, "support", address, subject, id+"@"+shop.Domain(), body)
		effects.Did(userMail1ListEffect, id+"@"+shop.Domain())
		if _, err := world.AwaitMailMessage(ctx, home.laptop, home.mail, subject, nil, home.settings); err != nil {
			t.Fatalf("%q did not reach Sam: %v", subject, err)
		}
	}
	replies := 0
	reply := func(from string, route *WorldMailDns, subject, body, inReplyTo string) (*sidecartest.MxTransaction, string) {
		t.Helper()
		sent, err := home.mail.Reply(ctx, &sidecar.MailReplyArgs{From: from, To: []string{support}, Subject: subject, Text: body, InReplyTo: inReplyTo})
		if err != nil || sent == nil || len(sent.Recipients) != 1 || sent.Recipients[0].Outcome != sidecar.MailSendQueued {
			t.Fatalf("queue the reply %q: %+v, %v", subject, sent, err)
		}
		awaitBurnerSendResult(ctx, t, world, home.laptop, home.mail, sent.SendId, shop.Domain(), home.settings)
		effects.Did(userMail4TakenEffect, userMailTakenKey(subject, shop.Domain()))
		replies++
		transactions := shop.Mx().Transactions()
		if len(transactions) != replies {
			t.Fatalf("the shops' server took %d messages after reply %d", len(transactions), replies)
		}
		transaction := transactions[replies-1]
		_, selector := checkBurnerWireReply(ctx, t, world, transaction, from, support, home.address, route, subject, body, inReplyTo)
		return transaction, selector
	}

	// Two categories, each its own correspondent's.
	open := func(site, name string) *userMail3Category {
		t.Helper()
		made := makeUserMailCategory(ctx, t, sam, "Sam's phone", phone.app, site, name)
		closing.Plant(capture, "the "+name+" address", made.Address)
		closing.Screens().Showed("Sam's phone", "the "+name+" category", made.Address)
		awaitBurner(made.Label)
		return &userMail3Category{made: made, route: home.route(ctx, t, home.laptop.Sidecar(), made.Label+"."+home.domain)}
	}
	notebook, garden := open(userMail3NotebookSite, "notebookshop"), open(userMail3GardenSite, "gardenseeds")
	for _, category := range []*userMail3Category{notebook, garden} {
		checkBurnerDnsRecords(ctx, t, zone.Root, home.network, category.route.Domain, false)
	}
	const notebookOrder, gardenOrder = "Your notebook order", "Your seed order"
	deliver(notebook.route, notebook.made.Address, notebookOrder, "notebook-order", "Your notebooks are packed.")
	deliver(garden.route, garden.made.Address, gardenOrder, "garden-order", "Your seeds are packed.")
	cut.point(t)

	// He answers both, and the two shops compare what they got.
	notebook.reply, notebook.selector = reply(notebook.made.Address, notebook.route, "Re: "+notebookOrder, "Please ship them on Monday.", "notebook-order@"+shop.Domain())
	garden.reply, garden.selector = reply(garden.made.Address, garden.route, "Re: "+gardenOrder, "Please add the marigolds.", "garden-order@"+shop.Domain())
	compareUserMail3Correspondents(t, home, notebook, garden)
	checkBurnerDnsRecords(ctx, t, zone.Root, home.network, notebook.route.Domain, true)
	cut.point(t)

	// He rotates the first address on the phone. Both receive, in one inbox that says which address each came to.
	before := time.Now()
	rotated := approveUserMailBook(ctx, t, sam, "Sam's phone", phone.app, "notebookshop", func() (string, error) {
		return book.RotateAddress(userMailJson(t, map[string]string{"address": notebook.made.Address}))
	})
	if rotated.PreviousAddress != notebook.made.Address || rotated.Label == notebook.made.Label || rotated.Label == garden.made.Label ||
		rotated.Address != "notebookshop@"+rotated.Label+"."+home.domain {
		t.Fatalf("the rotated address is %+v", rotated)
	}
	closing.Plant(capture, "the rotated address", rotated.Address)
	ends := time.UnixMilli(rotated.EndsAtMs)
	if ends.Before(before.Add(userMailRotationKeep-time.Minute)) || ends.After(time.Now().Add(userMailRotationKeep+time.Minute)) {
		t.Errorf("the old address ends at %s, not 30 days on", ends)
	}
	awaitBurner(rotated.Label)
	newRoute := home.route(ctx, t, home.laptop.Sidecar(), rotated.Label+"."+home.domain)
	checkBurnerDnsRecords(ctx, t, zone.Root, home.network, newRoute.Domain, false)
	const reminder, welcome = "A reminder to your old address", "Welcome to your new address"
	deliver(notebook.route, notebook.made.Address, reminder, "notebook-reminder", "Your order leaves tomorrow.")
	deliver(newRoute, rotated.Address, welcome, "notebook-welcome", "We noted your new address.")
	inCategory := userMailJson(t, map[string]any{"folder": "inbox", "burner_labels": []string{rotated.Label}})
	for _, expected := range []struct{ subject, address, label string }{
		{subject: notebookOrder, address: notebook.made.Address, label: notebook.made.Label},
		{subject: reminder, address: notebook.made.Address, label: notebook.made.Label},
		{subject: welcome, address: rotated.Address, label: rotated.Label},
	} {
		if row := awaitUserMailRow(ctx, t, inbox, inCategory, expected.subject); row.Address != expected.address || row.BurnerLabel != expected.label ||
			row.CategoryLabel != rotated.Label {
			t.Errorf("the category shows %q as %+v", expected.subject, row)
		}
	}
	if subjects := userMailSubjects(t, inbox, inCategory); !slices.Equal(subjects, []string{reminder, welcome, notebookOrder}) {
		t.Errorf("the rotated category's inbox shows %q", subjects)
	}
	category := awaitUserMailCategory(ctx, t, phone.app, rotated.Label, 1)
	if history := category.AddressHistory; category.CurrentAddress != rotated.Address || len(history) != 2 ||
		history[0].Address != notebook.made.Address || history[0].Current || history[0].State != "live" || history[0].EndsAtMs != rotated.EndsAtMs ||
		history[0].EndsAtMs-history[0].RotatedMillis != userMailRotationKeep.Milliseconds() ||
		history[1].Address != rotated.Address || !history[1].Current || history[1].EndsAtMs != 0 {
		t.Errorf("the phone shows the rotated category as %s", userMailJson(t, category))
	}
	closing.Screens().Showed("Sam's phone", "the rotated category", userMailJson(t, category))
	closing.Screens().Says("Sam's phone", "the rotated category", notebook.made.Address, rotated.Address)

	// The shop has the new address now. The site's card moves with it, and he answers from it.
	if category.Sites[0].Address != notebook.made.Address {
		t.Errorf("the site's card moved to %s before Sam told the shop", category.Sites[0].Address)
	}
	if moved := userMailBook(t, func() (string, error) {
		return book.PutEntry(userMailJson(t, map[string]string{"entry_id": notebook.made.EntryId, "address": rotated.Address}))
	}); !moved.Ok {
		t.Fatalf("move the site's card to the new address: %+v", moved)
	}
	_, newSelector := reply(rotated.Address, newRoute, "Re: "+welcome, "Thank you, use this one.", "notebook-welcome@"+shop.Domain())
	if newSelector == notebook.selector || newSelector == garden.selector {
		t.Error("the new address signs with another address's selector")
	}
	cut.point(t)

	refused := func(category *userMail3Category) {
		t.Helper()
		const spammer = "promotions@unsolicited.example"
		spam := *home.settings
		spam.SenderAddress = shop.Source(worldSenderSpfFail)
		checkBurnerRcptRefused(ctx, t, world, &WorldMailDelivery{Dns: category.route, From: spammer, To: []string{category.made.Address},
			Message: worldMailMessageBytes(spammer, category.made.Address, "An offer", "offer@unsolicited.example", "Buy now.")}, &spam)
	}
	// A spammer writes to the old address, and he burns it while one last message of the shop's is on its way there. The
	// receiver had taken that one's envelope, so it lands, and the spammer's next is refused meanwhile.
	const last = "One last note to your old address"
	home.deliverDuring(ctx, t, notebook.route, "support", notebook.made.Address, last, "notebook-last@"+shop.Domain(), "We removed your old address.", func() error {
		if burned := userMailBook(t, func() (string, error) {
			return book.BurnCategory(userMailJson(t, map[string]string{"address": notebook.made.Address}))
		}); !burned.Ok {
			return fmt.Errorf("burn the old address: %+v", burned)
		}
		requireOfflineMailBurnObserved(t, ctx, home.mail, notebook.made.Label, home.settings)
		refused(notebook)
		return nil
	})
	effects.Did(userMail1ListEffect, "notebook-last@"+shop.Domain())
	awaitUserMailRow(ctx, t, inbox, inCategory, last)
	const shipped = "Your notebooks have shipped"
	deliver(newRoute, rotated.Address, shipped, "notebook-shipped", "They arrive on Wednesday.")
	checkBurnerInbox(ctx, t, home.mail, notebook.made.Address, notebookOrder, reminder, last)
	checkBurnerInbox(ctx, t, home.mail, rotated.Address, welcome, shipped)
	userRecoveryWait(ctx, t, "the burned address in the phone's category", func() (bool, error) {
		category = awaitUserMailCategory(ctx, t, phone.app, rotated.Label, 1)
		return len(category.AddressHistory) == 2 && category.AddressHistory[0].State == "burned", fmt.Errorf("it shows %s", userMailJson(t, category))
	})
	if category.State != "live" || category.Sites[0].Address != rotated.Address || category.Sites[0].State != "live" {
		t.Errorf("burning the old address changed the category to %s", userMailJson(t, category))
	}
	if back := userMailBook(t, func() (string, error) {
		return book.PauseCategory(userMailJson(t, map[string]any{"address": notebook.made.Address, "paused": false}))
	}); back.Ok {
		t.Error("a burned address was taken back")
	}
	checkBurnerDkimRetirement(ctx, t, world, notebook.route, notebook.selector, newRoute, newSelector, home.settings)
	// the old address was burned above: its null MX, and nothing else of its own
	checkBurnedDnsRecords(ctx, t, zone.Root, home.network, notebook.route.Domain)
	awaitBurnedNullMx(ctx, t, world, notebook.route.Domain)
	checkBurnerDnsRecords(ctx, t, zone.Root, home.network, newRoute.Domain, true)
	cut.point(t)

	// The laptop's rotation keeps the garden shop's old address for seconds. It takes one more message and ends.
	short, err := home.mail.RotateBurner(ctx, &sidecar.MailBurnerRotateArgs{Address: garden.made.Address})
	if err != nil || short.PreviousAddress != garden.made.Address || short.EndsMillis <= uint64(time.Now().UnixMilli()) {
		t.Fatalf("rotate the garden shop's address on the laptop: %+v, %v", short, err)
	}
	if again, err := home.mail.RotateBurner(ctx, &sidecar.MailBurnerRotateArgs{Address: garden.made.Address}); err != nil || again.Label != short.Label {
		t.Errorf("the same rotation asked again answered %+v, %v", again, err)
	}
	const lastCall = "One more thing about your seeds"
	deliver(garden.route, garden.made.Address, lastCall, "garden-last", "The marigolds are in the parcel.")
	if early := time.Until(time.UnixMilli(int64(short.EndsMillis))); early <= 0 {
		t.Fatalf("the message took longer than the old address lived, by %s", -early)
	}
	requireOfflineMailBurnObserved(t, ctx, home.mail, garden.made.Label, home.settings)
	if ended := time.Now(); ended.Before(time.UnixMilli(int64(short.EndsMillis))) {
		t.Errorf("the old address burned %s before its end", time.UnixMilli(int64(short.EndsMillis)).Sub(ended))
	}
	refused(garden)
	awaitBurner(short.Label)
	shortRoute := home.route(ctx, t, home.laptop.Sidecar(), short.Label+"."+home.domain)
	const sprouted = "Have your seeds sprouted?"
	deliver(shortRoute, short.Address, sprouted, "garden-sprouted", "Tell us how they grow.")
	ended := userMailJson(t, map[string]any{"folder": "inbox", "burner_labels": []string{short.Label}})
	awaitUserMailRow(ctx, t, inbox, ended, sprouted)
	if subjects := userMailSubjects(t, inbox, ended); !slices.Equal(subjects, []string{sprouted, lastCall, gardenOrder}) {
		t.Errorf("the ended address's mail left its category, which shows %q", subjects)
	}

	// A burned label is never given again.
	labels := []string{notebook.made.Label, garden.made.Label, rotated.Label, short.Label}
	fresh, err := home.mail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: userMail3NotebookSite})
	if err != nil || slices.Contains(labels, fresh.Label) {
		t.Errorf("a new category for the shop got %+v, %v", fresh, err)
	}
	for _, label := range []string{notebook.made.Label, garden.made.Label} {
		if burner := burnerOf(label); burner == nil || burner.State != protocol.MailBurnerState_MAIL_BURNER_BURNED {
			t.Errorf("the burned label %s reads %+v", label, burner)
		}
	}
	if _, err := home.mail.Reply(ctx, &sidecar.MailReplyArgs{From: notebook.made.Address, To: []string{support}, Subject: "Re: An offer", Text: "Stop.",
		InReplyTo: "notebook-order@" + shop.Domain()}); !errors.Is(err, sidecar.ErrMailSendFromRefused) {
		t.Errorf("a reply from the burned address answered %v", err)
	}

	effects.Read(userMail1ListEffect, userMailListed(home.mail, sidecar.MailFolderInbox, ""))
	effects.Read(userMail4TakenEffect, userMailTaken(shop.Mx()))
	leaveOutUserMailReads(closing)
	home.finish(ctx, t, closing)
}

// Two shops put the replies they got side by side. Nothing of one is in the other but what every reply through this
// service carries, and the network's name, which a burner never hides (R-MAIL-7).
func compareUserMail3Correspondents(t testing.TB, home *userMailHome, first, second *userMail3Category) {
	t.Helper()
	read := func(category *userMail3Category) mail.Header {
		t.Helper()
		message, err := mail.ReadMessage(bytes.NewReader(category.reply.Message))
		if err != nil {
			t.Fatal(err)
		}
		return message.Header
	}
	if first.selector == second.selector {
		t.Error("two addresses sign with one selector")
	}
	// the envelope is where a bounce goes: a random name in the network's bounce zone (section 14.6), which holds neither
	// address. It is the mailbox's one for all it sends, as a network's burners may be linked (owner decision 32).
	for _, category := range []*userMail3Category{first, second} {
		if sender := strings.Trim(category.reply.Sender, "<>"); !regexp.MustCompile(`^bounces\+[a-z2-7]{26}@b\.` + regexp.QuoteMeta(home.domain) + `$`).MatchString(sender) {
			t.Errorf("the reply from %s has the envelope %s", category.made.Address, category.reply.Sender)
		}
	}
	t.Logf("the replies' envelopes are one: %t", first.reply.Sender == second.reply.Sender)
	if first.reply.Helo != second.reply.Helo || strings.Contains(first.reply.Helo, home.domain) {
		t.Errorf("the replies greeted as %q and %q", first.reply.Helo, second.reply.Helo)
	}
	for _, pair := range [][2]*userMail3Category{{first, second}, {second, first}} {
		if text := string(pair[0].reply.Message); strings.Contains(text, pair[1].made.Label) || strings.Contains(text, pair[1].selector) {
			t.Errorf("the reply from %s names the other address", pair[0].made.Address)
		}
	}
	firstHeader, secondHeader := read(first), read(second)
	names := func(header mail.Header) []string {
		names := []string{}
		for name, values := range header {
			for range values {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		return names
	}
	if !slices.Equal(names(firstHeader), names(secondHeader)) {
		t.Errorf("the replies carry different headers: %q and %q", names(firstHeader), names(secondHeader))
	}
	// what any two messages of the service may share: the recipient, the minute, and the form. A provider's feedback goes
	// by the network's report token, which its public _dmarc record names too (section 14.8): its name for the network,
	// and nothing of an address.
	shared := []string{"To", "Date", "Mime-Version", "Content-Type", "Content-Transfer-Encoding", "Feedback-Id"}
	if first, second := firstHeader.Get("Feedback-Id"), secondHeader.Get("Feedback-Id"); first == "" || first != second {
		t.Errorf("one network's replies carry the feedback names %q and %q", first, second)
	}
	for name, values := range firstHeader {
		if slices.Contains(shared, name) {
			continue
		}
		for _, value := range values {
			if slices.Contains(secondHeader[name], value) {
				t.Errorf("both replies carry %s: %s", name, value)
			}
		}
	}
}

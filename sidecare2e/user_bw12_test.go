//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-12 (INTEGRATION.md): the phone counts the blocks Dana takes back and the senders its wizard missed, apart and by
// month, shows fewer Spam cards for the first, and tells nobody, her laptop included.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The phone's own clock for mail, which the case moves into the next month.
type userBw12Clock struct {
	sidecar.RealClock
	ahead atomic.Int64
}

// See sidecar.Clock.
func (self *userBw12Clock) Now() time.Time {
	return self.RealClock.Now().Add(time.Duration(self.ahead.Load()))
}

// Moves the clock to at.
func (self *userBw12Clock) advanceTo(at time.Time) {
	self.ahead.Store(int64(at.Sub(self.RealClock.Now())))
}

// One month's two counts as a device keeps them.
type userBw12Counts struct {
	Wrong  int `json:"wrong"`
	Missed int `json:"missed"`
}

// The device's own counts for the month at is in, and the file's bytes: none where it keeps no count of that month.
func readUserBw12Counts(t testing.TB, device *bwApp, at time.Time) (*userBw12Counts, string) {
	t.Helper()
	store, err := device.app.Core().LocalStore().Directory("mail", "mail")
	if err != nil {
		t.Fatalf("open the %s's own mail store: %v", device.Name, err)
	}
	reader, err := store.Open("mail-block-" + device.MailboxId(t).String() + "-" + at.UTC().Format("200601") + ".json")
	if errors.Is(err, sidecar.ErrSidecarStoreAbsent) {
		return nil, ""
	}
	if err != nil {
		t.Fatalf("open the %s's counts: %v", device.Name, err)
	}
	defer reader.Close()
	content, err := io.ReadAll(reader)
	counts := &userBw12Counts{}
	if err != nil || json.Unmarshal(content, counts) != nil {
		t.Fatalf("the %s's counts do not read: %v", device.Name, err)
	}
	return counts, string(content)
}

// Dana takes three blocks back and rescues one message from Trash's Blocked, and blocks two senders the wizard never
// showed her. Her phone counts four wrong and two missed and offers one spammer where it offered five, until the next
// month starts its counts again.
func TestE2eUserBw12(t *testing.T) {
	// what a device opens of a deposit while bounded: the case's one long message stays sealed until her laptop's app
	// is opened again, by when its sender is blocked, as mail taken just before a block reaches the receiver is
	const boundedByteCount = 48 * 1024
	bounded, clock := &atomic.Bool{}, &userBw12Clock{}
	bounded.Store(true)
	adjust := func(settings *bwHomeSettings) {
		settings.AdjustMail = func(name string, mail *sidecar.MailSettings) {
			if name == "phone" {
				mail.SetClockForTest(clock)
			}
			if name == "phone" || bounded.Load() {
				mail.Ingest.DepositMaxByteCount = boundedByteCount
			}
		}
	}
	runBwCase(t, "BW-12", adjust, func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone, laptop, to, screens := bw.Handset, bw.Receiver, bw.Address, bw.closing.Screens()
		prizes, shop, friends := bw.Domains.Get(t, "prizes.example"), bw.Domains.Get(t, "shop.example"), bw.Domains.Get(t, "friends.example")
		month := clock.Now()
		// one a device, however often its mailbox changes meanwhile
		if err := bw.closing.Surprises().Expect("each device leaves the one long message sealed while it may not open it", sidecartest.CaseSurpriseAlarm,
			"^"+string(sidecar.SidecarEventMailReceiverAlarm)+" "+string(sidecar.SidecarMailReceiverAlarmDeposit)+
				" repo "+phone.MailboxId(t).String()+" peer "+laptop.app.Core().Identity().SidecarId.String()+"$", 1, 4); err != nil {
			t.Fatal(err)
		}

		// nine spammers of three messages each, two shops of one each and a friend
		const spammerCount, blockedCount = 9, 4
		spammers := []string{}
		deliveries := []*bwDelivery{}
		for index := range spammerCount {
			name := fmt.Sprintf("winner%d", index+1)
			spammers = append(spammers, "address:"+prizes.Address(name))
			for issue := range 3 {
				deliveries = append(deliveries, newBw9Forgery(prizes, bw.settings.Sender, name, to, fmt.Sprintf("Lucky draw %d.%d", index+1, issue+1), "Answer today."))
			}
		}
		missed := []string{"Kettles in every color", "Lamps for the winter"}
		for index, subject := range missed {
			deliveries = append(deliveries, newBw9Letter(shop, fmt.Sprintf("deals%d", index+1), to, subject, "Come and see."))
		}
		const letter = "Saturday by the river"
		deliveries = append(deliveries, newBw9Letter(friends, "robin", to, letter, "Shall we walk?"))
		capture := bw.World.T3().Net().Capture()
		bw.closing.Plant(capture, "blocked address", prizes.Address("winner1"))
		bw.closing.Plant(capture, "subject", missed[0])
		bw.mailBw9(ctx, t, deliveries...)
		phone.awaitBw9Messages(ctx, t, "spam", "Lucky draw ", 3*spammerCount)
		phone.AwaitMessages(ctx, t, len(missed)+1, 3*spammerCount)

		// The batch before: all nine. She blocks four and puts off five, which come back.
		choices := map[string]string{}
		for index, key := range spammers {
			choices[key] = "later"
			if index < blockedCount {
				choices[key] = "block"
			}
		}
		slipped := newBw9Forgery(prizes, bw.settings.Sender, "winner4", to, "Lucky draw, the long one", strings.Repeat("Answer today.\r\n", 6*1024))
		bw.mailBw9(ctx, t, slipped)
		cards := phone.answerBw9(ctx, t, choices)
		screens.Showed("phone", "cleanup", userBw1CardText(cards[spammers[0]]))
		screens.Says("phone", "cleanup", cards[spammers[0]].Name, "Blocks only")
		if len(phone.bw9Messages(ctx, t, "spam", slipped.Message.Subject)) != 0 {
			t.Fatal("the long message was opened before its sender was blocked")
		}
		bw.AwaitRefused(ctx, t, prizes.Address("winner1"))
		offered := func(device *bwApp, want int, when string) {
			t.Helper()
			if count := device.ToReview(ctx, t); count != fmt.Sprint(want) {
				t.Errorf("%s the %s would show %s senders, not %d", when, device.Name, count, want)
			}
		}
		offered(phone, spammerCount-blockedCount, "before any block was wrong")
		if counts, _ := readUserBw12Counts(t, phone, month); counts != nil {
			t.Errorf("before any block was wrong the phone counts %+v", counts)
		}
		bw.Chaos(t)

		// Three blocks taken back in the history.
		for _, key := range spammers[:blockedCount-1] {
			userVariantResult(ctx, t, "unblock "+key, func(callback sdk.SidecarResultCallback) { phone.app.GetMail().Unblock(key, callback) })
		}
		// One message rescued: the laptop opens it now, files it in Trash's Blocked, and Dana moves it out on her phone.
		bounded.Store(false)
		bw.restartsBw9(t)
		laptop.Stop(ctx, t)
		laptop.Start(ctx, t)
		rescued := phone.awaitBw9Messages(ctx, t, "trash", slipped.Message.Subject, 1)[0]
		if !slices.Contains(rescued.Labels, sidecar.MailLabelBlocked) {
			t.Errorf("the message taken just before the block has the labels %q", rescued.Labels)
		}
		phone.Mark(ctx, t, map[string]any{"trash": false}, rescued)
		phone.awaitBw9Messages(ctx, t, "trash", slipped.Message.Subject, 0)
		// Two senders blocked from their one message, which no batch has shown.
		for index, subject := range missed {
			if key := phone.BlockSenderOf(ctx, t, subject, "block"); key != "address:"+shop.Address(fmt.Sprintf("deals%d", index+1)) {
				t.Errorf("the sender of %q was blocked as %s", subject, key)
			}
		}
		screens.Showed("phone", "blocked sender", missed[0])

		// 1. The phone's counts for the month, which its own store alone holds.
		counts, content := readUserBw12Counts(t, phone, month)
		if counts == nil || *counts != (userBw12Counts{Wrong: 4, Missed: 2}) {
			t.Fatalf("the phone counts %+v, not 4 wrong and 2 missed", counts)
		}
		bw.closing.Plant(capture, "month's counts", content)
		screens.Showed("phone", "its own counts", content)
		if counts, _ := readUserBw12Counts(t, laptop, month); counts != nil {
			t.Errorf("the laptop counts %+v of what she did on her phone", counts)
		}

		// 2. The next batch: one spammer of the five left on her phone, all five on a device that counted nothing.
		offered(phone, 1, "after four wrong blocks")
		offered(laptop, spammerCount-blockedCount, "after her phone's four wrong blocks")
		next := bwCards(phone.Batch(ctx, t))
		if len(next) != 1 || next[0].Kind != "spam" || !slices.Contains(spammers[blockedCount:], next[0].Key) {
			t.Fatalf("the next batch shows %d senders, not one of the five she put off", len(next))
		}
		phone.Decide(ctx, t, next[0].Key, "later")
		phone.Done(ctx, t)

		// Also: a new month starts at nothing, so all five are back, and leaves the last one's counts as they were.
		clock.advanceTo(time.Date(month.UTC().Year(), month.UTC().Month()+1, 1, 12, 0, 0, 0, time.UTC))
		offered(phone, spammerCount-blockedCount, "in the new month")
		phone.Mark(ctx, t, map[string]any{"verdict": "spam"}, phone.awaitBw9Messages(ctx, t, "inbox", letter, 1)...)
		if counts, _ := readUserBw12Counts(t, phone, clock.Now()); counts == nil || *counts != (userBw12Counts{Missed: 1}) {
			t.Errorf("the phone counts %+v in the new month, not 1 missed", counts)
		}
		if counts, _ := readUserBw12Counts(t, phone, month); counts == nil || *counts != (userBw12Counts{Wrong: 4, Missed: 2}) {
			t.Errorf("the phone's counts for the last month became %+v", counts)
		}
		bw.statements = append(bw.statements, userBwSecretBy(t, bw))
	}, "prizes.example", "shop.example", "friends.example")
}

//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-7 (D-BW-5, D-BW-6, Q-BW-18): each receiver of Dana's mail holds her newest block set within seconds, one that
// leaves holds nothing that says whom she blocks now, and mail let in meanwhile is in her Trash.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	bw7Domain = "harbor.example"
	// The longest a receiver may take to hold a set after Dana's Done. Its own pass comes only every 2 minutes, so what
	// arrives sooner came by the push.
	bw7LoadTimeout   = 20 * time.Second
	bw7PassInterval  = 2 * time.Minute
	bw7LoadBarrier   = "mail.block.load.before"
	bw7TrashFolder   = "trash"
	bw7MessageSuffix = " sends word"
)

// One sender's message, which her devices list once it is taken.
func bw7Message(bw *bwCase, t testing.TB, name string) *bwDelivery {
	t.Helper()
	return newBw5Delivery(bw.Domains.Get(t, bw7Domain), name, "", bw.Address, name+bw7MessageSuffix, "What "+name+" has to say.")
}

// Has each sender's message taken, by whichever receiver the edge picks, and waits until the phone lists them.
func bw7Introduce(ctx context.Context, t testing.TB, bw *bwCase, names ...string) {
	t.Helper()
	for _, name := range names {
		if answer := sendBw5Mail(ctx, t, bw.World, bw.Dns, bw.settings.Sender, bw7Message(bw, t, name)); !answer.taken() {
			t.Fatalf("mail of %s, whom nobody blocks, was answered %q", name, answer.Reply)
		}
	}
	for _, name := range names {
		awaitBw5Message(ctx, t, bw.Handset, "inbox", name+bw7MessageSuffix)
	}
}

// Dana blocks a sender from the message on her phone. Answers the block's key and the set's new version.
func bw7Block(ctx context.Context, t testing.TB, bw *bwCase, name string) (string, uint64) {
	t.Helper()
	key := bw.Handset.BlockSenderOf(ctx, t, name+bw7MessageSuffix, "block")
	if want := "address:" + name + "@" + bw7Domain; key != want {
		t.Errorf("the block of %s has the key %s", name, key)
	}
	bw.closing.Plant(bw.World.T3().Net().Capture(), "sender "+name, name+"@"+bw7Domain)
	if entry := bwEntries(t, bw.Handset.History(ctx, t))[key]; entry == nil || entry.State != "blocked" {
		t.Errorf("the history of %s reads %+v", name, entry)
	} else {
		bw.closing.Screens().Showed("phone", "history", entry.Card.Name+" "+entry.Card.Key)
	}
	return key, readBw5Publication(ctx, t, bw.Handset.Mail(ctx, t)).Version
}

// Waits until a receiver holds the set of version, which must take it seconds, and holds it to cards.
func bw7AwaitLoaded(ctx context.Context, t testing.TB, mailboxId sidecar.Id, name string, mail *sidecar.MailClient, version uint64, cards []string) *sidecar.MailBlockSetForTest {
	t.Helper()
	set, took := awaitBw5Set(ctx, t, name, mail, mailboxId, version)
	t.Logf("%s held set %d %s after Dana's Done", name, set.Version, took)
	if bw7LoadTimeout < took {
		t.Errorf("%s took %s to load a new block set", name, took)
	}
	checkBw5Set(t, name, set, cards, nil)
	return set
}

// One receiver's answer to a sender, over a connection that is its own. Nothing is sent on after a refusal.
func bw7Send(ctx context.Context, t testing.TB, mta *bwMta, delivery *bwDelivery) *bw5Answer {
	t.Helper()
	defer mta.Close()
	message, err := delivery.Message.Bytes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	replies, err := mta.Begin(delivery.From, delivery.To...)
	if err != nil {
		t.Fatal(err)
	}
	if !replies[0].Is(250) {
		return &bw5Answer{Reply: replies[0].String(), AtEnvelope: true}
	}
	reply, err := mta.End(message)
	if err != nil {
		t.Fatal(err)
	}
	return &bw5Answer{Reply: reply.String()}
}

// The badge a person sees on the phone's Burner: how much of her mail is new.
func bw7Unread(t testing.TB, device *bwApp) int64 {
	t.Helper()
	answer, err := device.app.Badges()
	badges := struct {
		Unread   *int64 `json:"burner_unread"`
		Complete bool   `json:"burner_unread_complete"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), &badges) != nil || badges.Unread == nil || !badges.Complete {
		t.Fatalf("the %s's badges read %s: %v", device.Name, answer, err)
	}
	return *badges.Unread
}

// Holds a blocked sender's message that a receiver took to Dana's Trash on each of devices: labelled Blocked, unread,
// in no other folder, and nothing that the app counts as new.
func bw7CheckFiled(ctx context.Context, t testing.TB, bw *bwCase, delivery *bwDelivery, unread map[string]int64, devices ...*bwApp) {
	t.Helper()
	for _, device := range devices {
		message := awaitBw5Message(ctx, t, device, bw7TrashFolder, delivery.Message.Subject)
		if !message.Trash || message.Seen || !slices.Contains(message.Labels, sidecar.MailLabelBlocked) {
			t.Errorf("the %s files %q as trash %t, seen %t, labels %q", device.Name, message.Subject, message.Trash, message.Seen, message.Labels)
		}
		for _, folder := range []string{"inbox", "spam"} {
			for _, listed := range device.Messages(ctx, t, folder) {
				if listed.Subject == message.Subject {
					t.Errorf("the %s lists %q in %s", device.Name, message.Subject, folder)
				}
			}
		}
		if count := bw7Unread(t, device); count != unread[device.Name] {
			t.Errorf("%q took the %s's count of new mail from %d to %d", message.Subject, device.Name, unread[device.Name], count)
		}
		bw.closing.Screens().Showed(device.Name, bw7TrashFolder, message.Subject+"\n"+sidecar.MailLabelBlocked)
		bw.closing.Screens().Says(device.Name, bw7TrashFolder, delivery.Message.Subject+"\n"+sidecar.MailLabelBlocked)
	}
}

// A receiver as bw7TakenUnderOldSet has mail reach it.
type bw7Returning struct {
	id sidecar.Id
	// Opens a sender's connection to that receiver alone.
	dial func() *bwMta
	// Takes it off its network and brings it back. Both nil for the device that holds a Community store, without which
	// Dana's phone has nowhere to write a block: it is only slow to read the set.
	leave    func()
	comeBack func()
}

// Mail that reaches a receiver as it comes back, before it has read the set that blocks its sender: taken under the
// old set, never bounced, and filed by Dana's devices. meanwhile runs once she has blocked the sender and before the
// receiver has read of it.
func bw7TakenUnderOldSet(ctx context.Context, t testing.TB, bw *bwCase, receiver *bw7Returning, sender string, meanwhile func(version uint64)) {
	t.Helper()
	unread := map[string]int64{}
	for _, device := range []*bwApp{bw.Handset, bw.Receiver} {
		awaitBw5Message(ctx, t, device, "inbox", sender+bw7MessageSuffix)
		unread[device.Name] = bw7Unread(t, device)
	}
	barriers := bw.World.T3().Net().Barriers()
	if receiver.leave != nil {
		receiver.leave()
	}
	site := bw7LoadBarrier + "@" + receiver.id.String()
	if err := barriers.Arm(site, "", 0); err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			barriers.Release(site)
		}
	}()
	_, version := bw7Block(ctx, t, bw, sender)
	meanwhile(version)
	if receiver.comeBack != nil {
		receiver.comeBack()
	}
	if err := barriers.AwaitHeld(ctx, site, ""); err != nil {
		t.Fatalf("the receiver that comes back never asked for the new set: %v", err)
	}
	late := newBw5Delivery(bw.Domains.Get(t, bw7Domain), sender, "", bw.Address, "One more thing", "It came as the receiver did.")
	if answer := bw7Send(ctx, t, receiver.dial(), late); !answer.taken() {
		t.Errorf("a receiver with the old set answered %q", answer.Reply)
	}
	bw.draws[sidecar.QuotaMeterMx] += int64(len(late.Message.Body))
	released = true
	if err := barriers.Release(site); err != nil {
		t.Fatal(err)
	}
	bw7CheckFiled(ctx, t, bw, late, unread, bw.Handset, bw.Receiver)
}

// BW-7. On Community the network has one receiver, the laptop that holds its store, and it is Dana's own: a set goes to
// it alone, nothing is shared, and there is nobody an admin could retire.
func TestE2eUserBw7(t *testing.T) {
	if bw6OnStore() {
		runBwCase(t, "BW-7", adjustBw5Home("BW-7", func(settings *bwHomeSettings) {
			settings.AdjustMail = func(name string, mail *sidecar.MailSettings) {
				if name == "laptop" {
					mail.CheckInterval = bw7PassInterval
				}
			}
		}), func(ctx context.Context, t testing.TB, bw *bwCase) {
			laptop := bw.Receiver
			if coverage := bw.Handset.app.GetMail().GetReceiverCoverage(); coverage != sdk.SidecarReceiverCoverageIndexer {
				t.Errorf("Dana's phone reads her receiver's coverage as %q", coverage)
			}
			bw7Introduce(ctx, t, bw, "ada", "eli")
			ada, version := bw7Block(ctx, t, bw, "ada")
			bw7AwaitLoaded(ctx, t, bw.Handset.MailboxId(t), "the laptop", laptop.Mail(ctx, t), version, []string{ada})
			dial := func() *bwMta {
				mta, err := openBwMta(ctx, bw.World, bw.Dns, bw.settings.Sender.SourceAddresses[0], bw.settings.Sender)
				if err != nil {
					t.Fatal(err)
				}
				return mta
			}
			bw7TakenUnderOldSet(ctx, t, bw, &bw7Returning{id: laptop.sidecarId, dial: dial}, "eli", func(next uint64) { version = next })
			bw7AwaitLoaded(ctx, t, bw.Handset.MailboxId(t), "the laptop", laptop.Mail(ctx, t), version, []string{ada, "address:eli@" + bw7Domain})
			for _, name := range []string{"ada", "eli"} {
				if answer := bw7Send(ctx, t, dial(), bw7Message(bw, t, name)); !answer.blocked() {
					t.Errorf("mail of %s was answered %q", name, answer.Reply)
				}
			}
			if receivers := readBw5Publication(ctx, t, bw.Handset.Mail(ctx, t)).Receivers; !slices.Equal(receivers, []sidecar.Id{laptop.sidecarId}) {
				t.Errorf("the set is for %v, not for the store's laptop alone", receivers)
			}
			bw.Chaos(t)
			bw.statements = append(bw.statements, userBwSecretBy(t, bw))
		}, bw7Domain)
		return
	}
	runBw6Team(t, "BW-7", bw7TeamSettings("idx-a", "idx-b", "enclave"), func(ctx context.Context, t testing.TB, team *bw6Team) {
		bw, phone, laptop := team.bwCase, team.Handset, team.Receiver
		departing, returning, enclave := team.indexers[0], team.indexers[1], team.indexers[2]
		// a device that has just joined opens the designations once another hands it their key
		bw.await(ctx, t, "Dana's phone to know the network's indexers", func() error {
			if coverage := phone.app.GetMail().GetReceiverCoverage(); coverage != sdk.SidecarReceiverCoverageIndexer {
				return fmt.Errorf("it reads her receivers' coverage as %q", coverage)
			}
			return nil
		})
		bw7Introduce(ctx, t, bw, "ada", "eli", "noor")

		// 1.
		ada, version := bw7Block(ctx, t, bw, "ada")
		for _, indexer := range team.indexers {
			bw7AwaitLoaded(ctx, t, bw.Handset.MailboxId(t), indexer.Name, indexer.mail, version, []string{ada})
		}
		secret := readBw5Publication(ctx, t, phone.Mail(ctx, t)).Repo
		if shares, want := team.shares(t, secret), team.indexerIds(); !slices.Equal(shares, want) {
			t.Errorf("the set is shared with %v, not with the receivers %v", shares, want)
		}
		for _, indexer := range team.indexers {
			if answer := bw7Send(ctx, t, team.dial(ctx, t, indexer), bw7Message(bw, t, "ada")); !answer.blocked() {
				t.Errorf("%s answered mail of ada %q", indexer.Name, answer.Reply)
			}
		}

		// 2.
		eli := "address:eli@" + bw7Domain
		bw7TakenUnderOldSet(ctx, t, bw, &bw7Returning{
			id: returning.id, dial: func() *bwMta { return team.awaitDial(ctx, t, returning) },
			leave: func() {
				if ended, err := returning.link.Down(); err != nil || ended == 0 {
					t.Fatalf("%s went offline with %d connections: %v", returning.Name, ended, err)
				}
			},
			comeBack: func() {
				if _, err := returning.link.Move("wifi"); err != nil {
					t.Fatal(err)
				}
			},
		}, "eli", func(next uint64) {
			version = next
			for _, indexer := range []*bw6Indexer{departing, enclave} {
				bw7AwaitLoaded(ctx, t, bw.Handset.MailboxId(t), indexer.Name, indexer.mail, version, []string{ada, eli})
			}
			if set := returning.mail.BlockSetForTest(phone.MailboxId(t)); set == nil || version <= set.Version {
				t.Errorf("%s holds %+v though it has read nothing since", returning.Name, set)
			}
		})
		bw7AwaitLoaded(ctx, t, bw.Handset.MailboxId(t), returning.Name, returning.mail, version, []string{ada, eli})
		if answer := bw7Send(ctx, t, team.dial(ctx, t, returning), bw7Message(bw, t, "eli")); !answer.blocked() {
			t.Errorf("%s answered mail of eli %q once it held the new set", returning.Name, answer.Reply)
		}
		team.checkBlockStatements(ctx, t, map[string]int{"repo_create(secret)": 1, "evs_share": 3})

		// 3. While Dana's devices are off nobody else can write her set again.
		before := readBw5Publication(ctx, t, phone.Mail(ctx, t))
		mailboxId := phone.MailboxId(t)
		stopBw5App(ctx, t, bw, phone)
		stopBw5App(ctx, t, bw, laptop)
		team.retire(ctx, t, departing)
		if set := returning.mail.BlockSetForTest(mailboxId); set == nil || set.Version != before.Version {
			t.Errorf("%s holds %+v before any device of Dana's has run", returning.Name, set)
		}
		laptop.Start(ctx, t)
		after := bw7AwaitNewKey(ctx, t, team, laptop, mailboxId, departing.mail, before, []string{ada, eli})
		phone.Start(ctx, t)
		// a block after it is nothing the departed copy could tell of
		noor, last := bw7Block(ctx, t, bw, "noor")
		if last <= after.Version {
			t.Errorf("the block after the new key left the set at version %d", last)
		}
		newest := bw7AwaitLoaded(ctx, t, mailboxId, enclave.Name, enclave.mail, last, []string{ada, eli, noor})
		bw7CheckNothingShared(t, departing.mail.BlockSetForTest(mailboxId), newest, []string{noor})
		if coverage := phone.app.GetMail().GetReceiverCoverage(); coverage != sdk.SidecarReceiverCoverageIndexer {
			t.Errorf("with %s gone Dana's phone reads her receivers' coverage as %q", departing.Name, coverage)
		}
		bw.Chaos(t)
	}, bw7Domain)
}

// The Team of the case: the network's indexers alone take its mail.
func bw7TeamSettings(indexers ...string) *bw6TeamSettings {
	return &bw6TeamSettings{
		Grants: []string{
			`{"src": ["autogroup:member"], "dst": ["mail:*"], "allow": ["listen", "send"]}`,
			`{"src": ["tag:mail"], "dst": ["sock:smtp/25/mx"], "allow": ["listen"]}`,
		},
		Indexers: indexers,
	}
}

// The Team's indexers now, in order.
func (self *bw6Team) indexerIds() []sidecar.Id {
	ids := []sidecar.Id{}
	for _, indexer := range self.indexers {
		ids = append(ids, indexer.id)
	}
	slices.SortFunc(ids, sidecar.Id.Cmp)
	return ids
}

// The Team's admin retires one of its indexers, and the others keep taking its mail.
func (self *bw6Team) retire(ctx context.Context, t testing.TB, indexer *bw6Indexer) {
	t.Helper()
	if err := self.closing.Surprises().Expect("a service still tries to tell a device that has gone as the services stop",
		sidecartest.CaseSurpriseError, `\[tls\][0-9a-f-]{36} client c=false [0-9a-f-]{36} completeHandshake failed: context canceled$`, 0, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := self.team.RevokeDevice(ctx, self.Owner, indexer.T3Device, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED); err != nil {
		t.Fatalf("retire %s: %v", indexer.Name, err)
	}
	self.statements = append(self.statements, "sidecar_revoke by first device")
	self.indexers = slices.DeleteFunc(self.indexers, func(each *bw6Indexer) bool { return each == indexer })
	self.sync(ctx, t)
	self.awaitKeys(ctx, t)
}

// Waits until device, the first of Dana's to run since a receiver left, has drawn a new key and written the set again
// from her decisions: the same blocks for the receivers there are now, and nothing of it that departed's copy matches.
func bw7AwaitNewKey(ctx context.Context, t testing.TB, team *bw6Team, device *bwApp, mailboxId sidecar.Id, departed *sidecar.MailClient,
	before *sidecar.MailBlockPublicationForTest, cards []string) *sidecar.MailBlockPublicationForTest {
	t.Helper()
	var after *sidecar.MailBlockPublicationForTest
	team.await(ctx, t, "the block set for the receivers there are now", func() error {
		var err error
		if after, err = device.Mail(ctx, t).BlockPublicationForTest(ctx); err != nil {
			return err
		}
		if after == nil || !slices.Equal(slices.SortedFunc(slices.Values(after.Receivers), sidecar.Id.Cmp), team.indexerIds()) {
			return fmt.Errorf("it is %+v", after)
		}
		return nil
	})
	if after.Repo != before.Repo || after.Version <= before.Version {
		t.Errorf("the set moved from version %d of %s to version %d of %s", before.Version, before.Repo, after.Version, after.Repo)
	}
	team.sync(ctx, t)
	file, err := sidecar.ReadMailBlockFileForTest(ctx, device.app.Core(), after.Repo)
	if err != nil || file == nil {
		t.Fatalf("read the block set's file: %+v %v", file, err)
	}
	if readers := slices.SortedFunc(slices.Values(file.Readers), sidecar.Id.Cmp); !slices.Equal(readers, team.indexerIds()) {
		t.Errorf("the set is sealed to %v, not to %v", readers, team.indexerIds())
	}
	state := device.app.Core().ConfigFollower().VerifiedState()
	for _, share := range state.Repo(after.Repo).GetShares() {
		id, err := sidecar.IdFromBytes(share.GetSubject())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(team.indexerIds(), id) {
			t.Errorf("the set is still shared with %s, which is gone", team.deviceNames[id])
		}
	}
	for _, indexer := range team.indexers {
		set := bw7AwaitLoaded(ctx, t, mailboxId, indexer.Name, indexer.mail, after.Version, cards)
		if departed != nil {
			bw7CheckNothingShared(t, departed.BlockSetForTest(mailboxId), set, nil)
		}
	}
	return after
}

// Holds the copy a receiver left with to saying nothing of the set as it is now: another key, no tag in common, and,
// by its own key, none of cards, which were blocked since.
func bw7CheckNothingShared(t testing.TB, kept *sidecar.MailBlockSetForTest, set *sidecar.MailBlockSetForTest, cards []string) {
	t.Helper()
	if kept == nil {
		t.Errorf("the receiver that left holds no copy to compare")
		return
	}
	if bytes.Equal(kept.Key, set.Key) {
		t.Errorf("the receiver that left holds the key of set %d", set.Version)
	}
	for _, tag := range set.Tags {
		if slices.ContainsFunc(kept.Tags, func(held []byte) bool { return bytes.Equal(held, tag) }) {
			t.Errorf("the receiver that left holds a tag of set %d", set.Version)
		}
	}
	for _, card := range cards {
		if bw5SetHolds(kept, card) {
			t.Errorf("the receiver that left can tell that %s is blocked", card)
		}
	}
}

// The enclave starts again as another incarnation while every device of Dana's is off. It takes her mail as any new
// receiver does, a blocked sender's too, until the first of her devices to come back shares the set with it, under a
// new key. One member with one receiver, a Community network has no such receiver.
func TestE2eUserBw7Receivers(t *testing.T) {
	if bw6OnStore() {
		t.Skip("a Community network's one receiver is the device that holds its store, Dana's own")
	}
	runBw6Team(t, "BW-7", bw7TeamSettings("idx-a", "enclave"), func(ctx context.Context, t testing.TB, team *bw6Team) {
		bw, phone, laptop := team.bwCase, team.Handset, team.Receiver
		old := team.indexers[1]
		bw7Introduce(ctx, t, bw, "ada", "noor")
		ada, version := bw7Block(ctx, t, bw, "ada")
		for _, indexer := range team.indexers {
			bw7AwaitLoaded(ctx, t, bw.Handset.MailboxId(t), indexer.Name, indexer.mail, version, []string{ada})
		}
		before, mailboxId := readBw5Publication(ctx, t, phone.Mail(ctx, t)), phone.MailboxId(t)
		unread := map[string]int64{}
		for _, device := range []*bwApp{phone, laptop} {
			awaitBw5Message(ctx, t, device, "inbox", "noor"+bw7MessageSuffix)
			unread[device.Name] = bw7Unread(t, device)
			stopBw5App(ctx, t, bw, device)
		}

		team.retire(ctx, t, old)
		enclave := team.addIndexer(ctx, t, "enclave's next incarnation")
		team.awaitKeys(ctx, t)
		if set := enclave.mail.BlockSetForTest(mailboxId); set != nil {
			t.Errorf("%s holds set %d with every device of Dana's off", enclave.Name, set.Version)
		}
		late := newBw5Delivery(bw.Domains.Get(t, bw7Domain), "ada", "", bw.Address, "Nobody home", "It came while her devices were off.")
		if answer := bw7Send(ctx, t, team.dial(ctx, t, enclave), late); !answer.taken() {
			t.Errorf("%s, which has no set, answered %q", enclave.Name, answer.Reply)
		}
		bw.draws[sidecar.QuotaMeterMx] += int64(len(late.Message.Body))
		// the receiver that was there keeps the set it holds
		if answer := bw7Send(ctx, t, team.dial(ctx, t, team.indexers[0]), bw7Message(bw, t, "ada")); !answer.blocked() {
			t.Errorf("%s answered mail of ada %q with Dana's devices off", team.indexers[0].Name, answer.Reply)
		}

		phone.Start(ctx, t)
		bw7AwaitNewKey(ctx, t, team, phone, mailboxId, old.mail, before, []string{ada})
		if answer := bw7Send(ctx, t, team.dial(ctx, t, enclave), bw7Message(bw, t, "ada")); !answer.blocked() {
			t.Errorf("%s answered mail of ada %q once it held the set", enclave.Name, answer.Reply)
		}
		if answer := bw7Send(ctx, t, team.dial(ctx, t, enclave), bw7Message(bw, t, "noor")); !answer.taken() {
			t.Errorf("%s answered mail of noor, whom nobody blocks, %q", enclave.Name, answer.Reply)
		}
		laptop.Start(ctx, t)
		bw.await(ctx, t, "noor's second message", func() error {
			for _, device := range []*bwApp{phone, laptop} {
				if held := len(listBw5Subjects(ctx, t, device, "inbox", "noor")); held != 2 {
					return errors.New("the " + device.Name + " lists " + fmt.Sprint(held) + " of her two")
				}
				unread[device.Name]++
			}
			return nil
		})
		bw7CheckFiled(ctx, t, bw, late, unread, phone, laptop)
		bw.Chaos(t)
	}, bw7Domain)
}

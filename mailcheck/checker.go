package mailcheck

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/monitor"
)

// The far end of the monitor's daily question: SendOnce and the receipts answer at once from memory and the journal,
// and Run does the work. The monitor asks each minute until every delivery is read, and each question starts a round.
// Safe for concurrent use; one Run at a time.
type Checker struct {
	settings  *Settings
	journal   *Journal
	sender    mailSender
	mailboxes mailboxes
	addresses sendingAddresses
	now       func() time.Time

	wake chan struct{}

	stateLock sync.Mutex
	day       string
	// what the monitor asked for on day, by key
	wanted map[string]monitor.MailAuthRoute
	// what the providers made of day's messages, by key: in memory alone, and read again after a restart
	landings map[string]*landing
	// day's messages that arrived by another address than theirs, by key
	strays map[string]bool
	// what the log last said of each thing
	said map[string]string
	// the day whose old mail was cleared
	clearedDay string
}

// smtpedge's sending addresses (model/smtp_test_address_model.go).
type sendingAddresses interface {
	// Has the edge send messageId from address.
	Name(ctx context.Context, messageId string, address netip.Addr) error
	// The address the edge took for messageId, the zero address for none.
	Taken(ctx context.Context, messageId string) (netip.Addr, error)
}

type edgeSendingAddresses struct{}

func (edgeSendingAddresses) Name(ctx context.Context, messageId string, address netip.Addr) error {
	return model.NameSmtpTestSendingAddress(ctx, messageId, address)
}

func (edgeSendingAddresses) Taken(ctx context.Context, messageId string) (netip.Addr, error) {
	return model.SmtpTestSendingAddressTaken(ctx, messageId)
}

var (
	errDeliveryFailed = errors.New("this day's test mail was refused, or nobody knows whether it went")
	errDeliveryStray  = errors.New("this day's test mail didn't leave by its sending address")
)

// A checker on journal, which sends through `ur` and reads the real mailboxes.
func NewChecker(settings *Settings, journal *Journal) *Checker {
	return newChecker(settings, journal, newUrSender(settings), newImapMailboxes(settings, newOutlookSignIn(settings)), edgeSendingAddresses{})
}

func newChecker(settings *Settings, journal *Journal, sender mailSender, mailboxes mailboxes, addresses sendingAddresses) *Checker {
	return &Checker{
		settings: settings, journal: journal, sender: sender, mailboxes: mailboxes, addresses: addresses, now: server.NowUtc,
		wake: make(chan struct{}, 1), said: map[string]string{},
	}
}

var _ monitor.MailAuthSender = (*Checker)(nil)

// See monitor.MailAuthSender.
func (self *Checker) SendOnce(ctx context.Context, day string, route monitor.MailAuthRoute) (monitor.MailAuthReceipt, error) {
	if self.settings.Mailboxes[route.Provider] == nil {
		return nil, errDeliveryFailed
	}
	key := deliveryKey(day, route)
	entry := self.journal.get(key)
	receipt := &receipt{day: day, route: route}
	stray := false
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.day != day {
			self.day, self.wanted, self.landings, self.strays = day, map[string]monitor.MailAuthRoute{}, map[string]*landing{}, map[string]bool{}
		}
		self.wanted[key] = route
		receipt.landing, stray = self.landings[key], self.strays[key]
	}()
	select {
	case self.wake <- struct{}{}:
	default:
	}
	if stray {
		return nil, errDeliveryStray
	}
	if entry != nil && (entry.State == stateRefused || entry.State == stateUncertain) {
		return nil, errDeliveryFailed
	}
	return receipt, nil
}

// One delivery as it stood when the monitor asked.
type receipt struct {
	day     string
	route   monitor.MailAuthRoute
	landing *landing
}

var _ monitor.MailAuthSpamReceipt = (*receipt)(nil)

func (self *receipt) Delivery() (string, monitor.MailAuthRoute) {
	return self.day, self.route
}

func (self *receipt) AuthenticationResults(ctx context.Context) (string, bool, error) {
	if self.landing == nil {
		return "", true, nil
	}
	return self.landing.results, false, nil
}

func (self *receipt) Spam() bool {
	return self.landing != nil && self.landing.spam
}

// Works off what the monitor asks for until ctx ends: a round for each question, at least ReadInterval apart.
func (self *Checker) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-self.wake:
		}
		self.round(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(self.settings.ReadInterval):
		}
	}
}

// Sends what isn't sent, names its address, reads what arrived, and once a day clears the old.
func (self *Checker) round(ctx context.Context) {
	day, wanted := "", map[string]monitor.MailAuthRoute{}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		day = self.day
		maps.Copy(wanted, self.wanted)
		for key := range self.landings {
			delete(wanted, key)
		}
		for key := range self.strays {
			delete(wanted, key)
		}
	}()
	keys := slices.Sorted(maps.Keys(wanted))
	for _, key := range keys {
		if ctx.Err() != nil {
			return
		}
		self.send(ctx, key, wanted[key])
		self.name(ctx, key, wanted[key])
	}
	for _, provider := range Providers() {
		self.read(ctx, day, provider, slices.DeleteFunc(slices.Clone(keys), func(key string) bool { return wanted[key].Provider != provider }), wanted)
	}
	if ctx.Err() == nil && self.clearedDay != day {
		self.clearedDay = day
		self.clear(ctx)
	}
}

// Sends key's mail unless it was sent, may have been, or was refused. The journal has it before `ur` is asked, so an end
// of this program at any point repeats nothing.
func (self *Checker) send(ctx context.Context, key string, route monitor.MailAuthRoute) {
	entry, now := self.journal.get(key), self.now()
	if entry != nil && (entry.State != stateWaiting || now.Sub(entry.Time) < self.settings.SendInterval) {
		return
	}
	name := ProviderName(route.Provider)
	if err := self.journal.put(key, &Entry{State: stateSending, Time: now}); err != nil {
		// what isn't written down isn't sent
		self.say("journal", "nothing is sent: "+err.Error())
		self.journal.put(key, &Entry{State: stateWaiting, Time: now})
		return
	}
	subject, text := testMail(key)
	// one that is asked for is waited for, also while the program stops
	messageId, outcome := self.sender.Send(context.WithoutCancel(ctx), self.settings.Mailboxes[route.Provider].Address, subject, text)
	next := &Entry{State: stateUncertain, Time: now}
	switch outcome {
	case sendQueued:
		next = &Entry{State: stateSent, Time: now, MessageId: messageId}
		self.say("send "+route.Provider, "test mail to "+name+" is sent")
	case sendUnapproved:
		next.State = stateWaiting
		self.say("send "+route.Provider, "test mail to "+name+" waits: a person approves this mailbox once with mailcheck approve")
	case sendLater:
		next.State = stateWaiting
		self.say("send "+route.Provider, "test mail to "+name+" waits: ur can't send now; mailcheck ur mail status says why")
	case sendRefused:
		next.State = stateRefused
		self.say("send "+route.Provider, "test mail to "+name+" was refused by ur, and isn't tried again today: see mailcheck ur mail status")
	default:
		self.say("send "+route.Provider, "nobody knows whether test mail to "+name+" went, so it isn't sent again today: mailcheck ur mail status says whether ur can send")
	}
	if err := self.journal.put(key, next); err != nil {
		self.say("journal", "what was sent can't be written down, so after a restart it counts as unknown: "+err.Error())
	}
}

// Names key's sending address at the edge, which waits some minutes for it.
func (self *Checker) name(ctx context.Context, key string, route monitor.MailAuthRoute) {
	entry := self.journal.get(key)
	if entry == nil || entry.State != stateSent || entry.Named {
		return
	}
	if err := self.addresses.Name(ctx, entry.MessageId, route.Address); err != nil {
		self.say("address", "the edge can't be told which address the test mail leaves by: Redis gives no answer")
		return
	}
	self.say("address", "")
	entry.Named = true
	if err := self.journal.put(key, entry); err != nil {
		self.say("journal", err.Error())
	}
}

// Reads what provider made of keys' messages. One counts only once the edge took the address it is the test of.
func (self *Checker) read(ctx context.Context, day string, provider string, keys []string, wanted map[string]monitor.MailAuthRoute) {
	byMessageId := map[string]string{}
	for _, key := range keys {
		if entry := self.journal.get(key); entry != nil && entry.State == stateSent {
			byMessageId[entry.MessageId] = key
		}
	}
	if len(byMessageId) == 0 || ctx.Err() != nil {
		return
	}
	found, err := self.mailboxes.Read(ctx, provider, slices.Sorted(maps.Keys(byMessageId)))
	if err != nil {
		self.say("read "+provider, ProviderName(provider)+"'s test mailbox: "+err.Error())
	} else {
		self.say("read "+provider, "")
	}
	for messageId, landed := range found {
		key, ok := byMessageId[messageId]
		if !ok {
			continue
		}
		taken, err := self.addresses.Taken(ctx, messageId)
		if err != nil {
			self.say("address", "the edge's answer about the test mail's address can't be read: Redis gives no answer")
			continue
		}
		stray := taken != wanted[key].Address.Unmap()
		if stray {
			self.say("stray", "test mail left by another address than its own: check that smtpedge runs a release that knows "+model.MailAuthFileName)
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if self.day != day {
				return
			}
			if stray {
				self.strays[key] = true
			} else {
				self.landings[key] = landed
			}
		}()
	}
}

// Deletes this program's own messages from the mailboxes once KeepTimeout passed, and forgets them. A message that can't
// be deleted is tried again each day until ForgetTimeout.
func (self *Checker) clear(ctx context.Context) {
	now := self.now()
	old := map[string]map[string]string{}
	for key, entry := range self.journal.all() {
		age := now.Sub(entry.Time)
		if age < self.settings.KeepTimeout {
			continue
		}
		if entry.State != stateSent || self.settings.ForgetTimeout <= age || !isTestMessageId(entry.MessageId, self.settings.Bridge.MailAuth.NetworkDomain) {
			self.journal.put(key, nil)
			continue
		}
		fields := strings.Fields(key)
		provider := fields[len(fields)-1]
		if old[provider] == nil {
			old[provider] = map[string]string{}
		}
		old[provider][entry.MessageId] = key
	}
	for _, provider := range Providers() {
		if len(old[provider]) == 0 {
			continue
		}
		gone, err := self.mailboxes.Delete(ctx, provider, slices.Sorted(maps.Keys(old[provider])))
		if err != nil {
			self.say("clear "+provider, ProviderName(provider)+"'s test mailbox: "+err.Error())
			continue
		}
		self.say("clear "+provider, "")
		for _, messageId := range gone {
			if key, ok := old[provider][messageId]; ok {
				self.journal.put(key, nil)
			}
		}
	}
}

// Logs text about a thing once, until it changes. text is constant or names a provider: no address, header or token.
func (self *Checker) say(about string, text string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.said[about] == text {
		return
	}
	self.said[about] = text
	if text != "" {
		glog.Infof("[mailcheck]%s\n", text)
	}
}

// key's message. The reference makes each one a text of its own, so no answer to an earlier one can stand for it.
func testMail(key string) (subject string, text string) {
	sum := sha256.Sum256([]byte(key))
	return "URnetwork's daily delivery test",
		"This message checks that URnetwork's mail arrives. Nobody needs to answer it, and it is deleted after a week.\n\n" +
			"Reference: " + hex.EncodeToString(sum[:6]) + "\n"
}

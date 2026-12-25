//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-8 (D-BW-8, D-BW-16, DESIGN-COMPUTE §22.4): "Unsubscribe and block" sends a list's one-click request after Done,
// once, through an exit of URnetwork's network, and asks a failing server again for two days while the block holds.
//
// The exits are the public net's (user_public_net_test.go): providers of volunteers' networks, which a device finds
// and opens as it does for any page, and beyond them the lists' own servers (bw_list_server_test.go). The two days run
// on the mail's clock alone: the network, its approvals and its exits stay at the real time.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The clocks Dana's devices run their mail on, by the device's name: real time, and as far ahead as a case moves one.
type bw8Clocks map[string]*sidecartest.CaseClock

func newBw8Clocks() bw8Clocks {
	return bw8Clocks{"laptop": sidecartest.NewCaseClock(nil, nil), "phone": sidecartest.NewCaseClock(nil, nil)}
}

// See bwHomeSettings.AdjustMail.
func (self bw8Clocks) adjust(name string, settings *sidecar.MailSettings) {
	settings.SetClockForTest(self[name])
}

// Moves one device's mail to a time ahead of its own.
func (self bw8Clocks) advanceTo(ctx context.Context, t testing.TB, name string, at time.Time) {
	t.Helper()
	if err := self[name].AdvanceTo(ctx, at); err != nil {
		t.Fatalf("move the %s's mail to %s: %v", name, at, err)
	}
}

// A list Dana leaves, and the server its one-click address names.
type bw8List struct {
	*bwList
	host   string
	target string
	addr   netip.Addr
}

func (self *bw8List) key() string { return "list:" + self.Id }

// A list whose messages each offer one click at a server of its own.
func newBw8List(domain *bwDomain, name string, localPart string, index int) *bw8List {
	host := fmt.Sprintf("leave%d.%s", index, domain.Name)
	list := &bw8List{
		bwList: newBwList(domain, name, localPart), host: host, target: fmt.Sprintf("/leave/dana-reader-%d?once=1", index),
		addr: netip.AddrFrom4([4]byte{203, 0, 113, byte(40 + index)}),
	}
	list.Unsubscribe, list.OneClick = "<https://"+host+list.target+">", true
	return list
}

// The unsubscribe as Dana's record of the list keeps it (§15.9.2's bw/ family), in the mail's own time.
type bw8Job struct {
	Card struct {
		Key string `json:"key"`
	} `json:"card"`
	Device       sidecar.Id `json:"device"`
	State        string     `json:"state"`
	Failure      string     `json:"failure"`
	Claim        sidecar.Id `json:"claim"`
	ClaimUntil   int64      `json:"claim_until"`
	NextTry      int64      `json:"next_try"`
	Attempts     int        `json:"attempts"`
	FirstAttempt int64      `json:"first_attempt"`
	LastExit     sidecar.Id `json:"last_exit"`
}

// Waits until the record of key, as device reads it now, is as done says.
func awaitBw8Job(ctx context.Context, t testing.TB, device *bwApp, key string, what string, done func(job *bw8Job) bool) *bw8Job {
	t.Helper()
	path := device.Records(ctx, t)[key].Path
	repo := device.app.Core().EvsClient().Repo(device.MailboxId(t))
	var job *bw8Job
	device.home.await(ctx, t, what, func() error {
		var content bytes.Buffer
		if _, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content); err != nil {
			return err
		}
		job = &bw8Job{}
		if err := json.Unmarshal(content.Bytes(), job); err != nil {
			return err
		}
		if !done(job) {
			return fmt.Errorf("its record is %s after %d attempts, claimed %t, failure %q", job.State, job.Attempts, job.Claim != (sidecar.Id{}), job.Failure)
		}
		return nil
	})
	return job
}

// Dana's yes to the one request each list's server is sent, on the device in her hand. The build asks it after Done.
func approveBw8(ctx context.Context, t testing.TB, person *casePerson, device *bwApp, lists ...*bw8List) {
	t.Helper()
	for _, list := range lists {
		item := person.approve(ctx, t, device.Name, device.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindRequest, Action: "mail_unsubscribe", Reads: []string{list.host},
		})
		approvalId, err := sidecar.IdFromBytes(item.ApprovalId.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		// Her yes reaches the vault in the device's next push, a moment after the tap, and the gate at its next look
		// there. A test that moves the clock a minute on at once would bring the job's next try before both, as no
		// person's minute does.
		device.home.await(ctx, t, "the "+device.Name+"'s record to hold the yes to "+list.Name, func() error {
			if err := device.stock.Inbox().Poll(ctx); err != nil {
				return err
			}
			status, err := device.stock.Inbox().Status(approvalId)
			if err != nil {
				return err
			}
			if status.State == sidecar.ApprovalStatusPending {
				return errors.New("the request still waits")
			}
			return nil
		})
	}
}

// Answers the wizard's open cards and taps Done.
func finishBw8Batch(ctx context.Context, t testing.TB, device *bwApp, choices map[string]string) {
	t.Helper()
	batch := device.Batch(ctx, t)
	keys := []string{}
	for _, card := range bwCards(batch) {
		choice, ok := choices[card.Key]
		if !ok || card.Unsubscribe != "post" {
			t.Fatalf("the wizard shows %s, which unsubscribes by %q", card.Key, card.Unsubscribe)
		}
		device.Decide(ctx, t, card.Key, choice)
		keys = append(keys, card.Key)
	}
	if len(keys) != len(choices) {
		t.Fatalf("the wizard shows %v of %d lists", keys, len(choices))
	}
	device.Done(ctx, t)
}

// One request as RFC 8058 fixes it, with nothing beside it that names Dana, her device or her app.
func checkBw8Request(t testing.TB, list *bw8List, request *bwListRequest) {
	t.Helper()
	if request.Method != "POST" || request.Target != list.target || request.Host != list.host {
		t.Errorf("%s was sent %s %s%s", list.Name, request.Method, request.Host, request.Target)
	}
	if len(request.Form) != 1 || !slices.Equal(request.Form["List-Unsubscribe"], []string{"One-Click"}) || request.FileCount != 0 {
		t.Errorf("%s was sent the form %v with %d files, and the body %q", list.Name, request.Form, request.FileCount, request.Body)
	}
	if contentType := request.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "multipart/form-data; boundary=") {
		t.Errorf("%s was sent a %q", list.Name, contentType)
	}
	version, product := strings.CutPrefix(request.Header.Get("User-Agent"), "ur-unsubscribe/")
	if !product || version == "" || (sidecar.Version != "" && version != sidecar.Version) {
		t.Errorf("%s was asked by %q", list.Name, request.Header.Get("User-Agent"))
	}
	for name := range request.Header {
		// a cookie, Authorization, Referer and Origin among what must not be there
		if !slices.Contains([]string{"Content-Type", "Content-Length", "User-Agent", "Connection"}, name) {
			t.Errorf("%s was sent the header %s", list.Name, name)
		}
	}
}

// The provider each connection to addr left by, oldest first. Every one must have asked a public resolver by the same
// exit since the connection before it.
func bw8Exits(t testing.TB, public *userPublicNet, addr netip.Addr) []sidecar.Id {
	t.Helper()
	exits, resolvers := []sidecar.Id{}, map[sidecar.Id]bool{}
	for _, dial := range public.exitDials() {
		switch {
		case dial.Resolver:
			resolvers[dial.ExitClientId] = true
		default:
			if dial.Address.Addr().Unmap() == addr {
				exits = append(exits, dial.ExitClientId)
				if !resolvers[dial.ExitClientId] || !dial.Served || !public.isExit(dial.ExitClientId) {
					t.Errorf("connection %d to %s left by %s, which had not looked the name up (served %t)", len(exits), addr, dial.ExitClientId, dial.Served)
				}
			}
			resolvers = map[sidecar.Id]bool{}
		}
	}
	return exits
}

// BW-8.
func TestE2eUserBw8(t *testing.T) {
	const claimTimeout = 10 * time.Minute
	clocks := newBw8Clocks()
	var public *userPublicNet
	runBwCase(t, "BW-8", adjustBw5Home("BW-8", func(settings *bwHomeSettings) {
		public = newUserPublicNet(t, nil)
		settings.Configure = append(settings.Configure, public.configureWorld)
		settings.AdjustMail = func(name string, mail *sidecar.MailSettings) {
			clocks.adjust(name, mail)
			// a retry takes another exit than the last, by chance among those on offer: of the world's three, the usual
			// three draws are all the last one once in 27 times, and her server would miss that retry
			if mail.Vault.Block == nil {
				mail.Vault.Block = sidecar.DefaultMailBlockSettings()
			}
			mail.Vault.Block.ExitAttemptMaxCount = 24
		}
	}), func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone, laptop := bw.Handset, bw.Receiver
		dana := newCasePerson(bw.closing, "dana", nil)
		public.start(ctx, bw.World)
		defer public.close()
		bw.carried = true
		public.expectWindowEnds(bw.closing, 40)

		harbor, orchard := bw.Domains.Get(t, "harbor.example"), bw.Domains.Get(t, "orchard.example")
		tides, letters, festival := newBw8List(harbor, "Harbor tide tables", "tides", 1), newBw8List(orchard, "Orchard letters", "letters", 2), newBw8List(harbor, "Lantern festival notes", "festival", 3)
		// its name points inside somebody's network until its owner mends it
		chess := newBw8List(orchard, "Cedar chess club", "chess", 4)
		// the one Dana's phone goes to sleep on
		ferns := newBw8List(harbor, "Moss and ferns", "ferns", 5)
		first := []*bw8List{tides, letters, festival, chess}
		lists := append(slices.Clone(first), ferns)
		const elsewhere = "elsewhere.harbor.example"
		inside, elsewhereAddr := netip.MustParseAddr("10.20.30.40"), netip.MustParseAddr("203.0.113.60")

		hosts := []string{elsewhere}
		for _, list := range lists {
			hosts = append(hosts, list.host)
		}
		servers := openBwListServers(t, hosts...)
		reach := func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", servers.server.Listener.Addr().String())
		}
		public.serve(elsewhere, elsewhereAddr, reach)
		for _, list := range lists {
			public.serve(list.host, list.addr, reach)
		}
		public.setAnswer(chess.host, inside)
		// what a case of real days would see: 503 for 30 hours, which is its first eight requests
		delays := []time.Duration{time.Minute, 10 * time.Minute, time.Hour, 6 * time.Hour, 6 * time.Hour, 6 * time.Hour, 6 * time.Hour, 6 * time.Hour}
		answers := []bwListAnswer{}
		for range delays {
			answers = append(answers, bwListAnswer{Status: 503})
		}
		servers.Script(letters.host, append(answers, bwListAnswer{Status: 200})...)
		servers.Script(festival.host, bwListAnswer{Status: 302, Location: "https://" + elsewhere + "/leave"})

		deliveries := []*bwDelivery{}
		for _, list := range lists {
			for index := range 3 {
				deliveries = append(deliveries, newBw5ListDelivery(list.bwList, bw.Address, fmt.Sprintf("%s, issue %d", list.Name, index+1)))
			}
		}
		if err := deliverBwMail(ctx, bw.World, bw.Dns, bw.settings.Sender, deliveries...); err != nil {
			t.Fatal(err)
		}
		for _, delivery := range deliveries {
			bw.draws[sidecar.QuotaMeterMx] += int64(len(delivery.Message.Body))
		}
		phone.AwaitMessages(ctx, t, len(deliveries), 0)
		capture := bw.World.T3().Net().Capture()
		bw.closing.Plant(capture, "list", tides.Id)
		bw.closing.Plant(capture, "list's server", letters.host)
		public.awaitPolicy(ctx, phone.app.Core())

		// Her laptop is off. On Community it cannot be, since it holds the network's store: there its mail's clock stays
		// behind the phone's, so nothing is due for it until the case says so.
		hosted := bw.settings.Variant == userVariantHosted
		if hosted {
			stopBw5App(ctx, t, bw, laptop)
		}
		clocks.advanceTo(ctx, t, "phone", clocks["phone"].Now().Add(time.Hour))
		requireRefused := func(when string) {
			t.Helper()
			for _, list := range first {
				if answer := sendBw5Mail(ctx, t, bw.World, bw.Dns, bw.settings.Sender, newBw5ListDelivery(list.bwList, bw.Address, "Refused "+list.Name)); !answer.blocked() {
					t.Errorf("%s, %s was answered %q", when, list.Name, answer.Reply)
				}
			}
		}

		// 1. All of them in one Done, and nothing has left yet.
		choices := map[string]string{ferns.key(): "later"}
		cards := []string{}
		for _, list := range first {
			choices[list.key()] = "unsubscribe_block"
			cards = append(cards, list.key())
		}
		finishBw8Batch(ctx, t, phone, choices)
		var publication *sidecar.MailBlockPublicationForTest
		bw.await(ctx, t, "her receiver's new block set", func() error {
			var err error
			if publication, err = phone.Mail(ctx, t).BlockPublicationForTest(ctx); err == nil && publication == nil {
				err = errors.New("none is published")
			}
			return err
		})
		if len(public.siteDials()) != 0 {
			t.Errorf("before her yes the lists' servers were reached: %+v", public.siteDials())
		}
		if !hosted {
			awaitBw5Set(ctx, t, "the laptop", laptop.Mail(ctx, t), phone.MailboxId(t), publication.Version)
			requireRefused("right after Done")
		}
		approveBw8(ctx, t, dana, phone, first...)
		earliest := clocks["phone"].Now().Add(time.Minute)
		clocks.advanceTo(ctx, t, "phone", earliest)

		// 2. The first is done, the third's redirect is not followed, the fourth was never dialed, and the second is asked
		// again after 1 minute, 10 minutes, 1 hour and then every 6 hours.
		if job := awaitBw8Job(ctx, t, phone, tides.key(), tides.Name+" to answer", func(job *bw8Job) bool { return job.State == "unsubscribed" }); job.Attempts != 1 {
			t.Errorf("%s took %d attempts", tides.Name, job.Attempts)
		}
		if job := awaitBw8Job(ctx, t, phone, festival.key(), festival.Name+" to answer", func(job *bw8Job) bool { return job.State == "failed" }); job.Attempts != 1 || job.Failure != "refused" {
			t.Errorf("%s failed as %q after %d attempts", festival.Name, job.Failure, job.Attempts)
		}
		awaitBw8Job(ctx, t, phone, chess.key(), chess.Name+"'s first attempt", func(job *bw8Job) bool { return job.State == "pending" && job.Attempts == 1 })
		if dials := bw8Exits(t, public, inside); len(dials) != 0 || !slices.Contains(public.asked(), chess.host) {
			t.Errorf("%s named an address inside a network, and the exits dialed it %d times", chess.Name, len(dials))
		}
		public.setAnswer(chess.host, chess.addr)

		var firstAttempt int64
		for index, delay := range delays {
			job := awaitBw8Job(ctx, t, phone, letters.key(), fmt.Sprintf("attempt %d at %s", index+1, letters.Name), func(job *bw8Job) bool {
				return index < job.Attempts && job.Claim == (sidecar.Id{})
			})
			now := clocks["phone"].Now()
			if job.Attempts != index+1 || job.State != "pending" {
				t.Fatalf("%s is %s after %d attempts, not pending after %d", letters.Name, job.State, job.Attempts, index+1)
			}
			if next := time.UnixMilli(job.NextTry); next.Before(earliest.Add(delay-time.Millisecond)) || next.After(now.Add(delay)) {
				t.Errorf("after attempt %d the next is due at %s, not %s after one between %s and %s", index+1, next, delay, earliest, now)
			}
			if taken := len(servers.Requests(letters.host)); taken != index+1 {
				t.Errorf("after attempt %d %s's server has taken %d requests", index+1, letters.Name, taken)
			}
			if index == 0 {
				firstAttempt = job.FirstAttempt
				if entry := bwEntries(t, phone.History(ctx, t))[letters.key()]; entry == nil || entry.State != "pending" {
					t.Errorf("the history of %s reads %+v while its server fails", letters.Name, entry)
				}
			}
			earliest = time.UnixMilli(job.NextTry)
			clocks.advanceTo(ctx, t, "phone", earliest)
		}
		last := awaitBw8Job(ctx, t, phone, letters.key(), letters.Name+" to answer at last", func(job *bw8Job) bool { return job.State == "unsubscribed" })
		if spent := earliest.Sub(time.UnixMilli(firstAttempt)); last.Attempts != len(delays)+1 || spent < 30*time.Hour || 36*time.Hour < spent {
			t.Errorf("%s was left after %d attempts and %s", letters.Name, last.Attempts, spent)
		}
		// the resolver on the way keeps the address inside for half a minute of its own (connect's MinCacheTtl), while the
		// phone's minutes pass in moments, so her second attempt may meet it too; the server's one request is held below
		if job := awaitBw8Job(ctx, t, phone, chess.key(), chess.Name+" to answer", func(job *bw8Job) bool { return job.State == "unsubscribed" }); job.Attempts < 2 {
			t.Errorf("%s answered at attempt %d, while its name led inside a network", chess.Name, job.Attempts)
		}

		for _, asked := range []struct {
			list  *bw8List
			count int
		}{{list: tides, count: 1}, {list: letters, count: len(delays) + 1}, {list: festival, count: 1}, {list: chess, count: 1}} {
			requests, exits := servers.Requests(asked.list.host), bw8Exits(t, public, asked.list.addr)
			if len(requests) != asked.count || len(exits) != asked.count {
				t.Errorf("%s took %d requests over %d connections, not %d", asked.list.Name, len(requests), len(exits), asked.count)
			}
			for _, request := range requests {
				checkBw8Request(t, asked.list, request)
			}
			for index := range exits {
				if 0 < index && exits[index] == exits[index-1] {
					t.Errorf("%s was asked again by the same exit, at request %d", asked.list.Name, index+1)
				}
			}
		}
		if taken := servers.Requests(elsewhere); len(taken) != 0 || len(bw8Exits(t, public, elsewhereAddr)) != 0 {
			t.Errorf("a redirect was followed: %+v", taken)
		}

		// 3. The phone goes to sleep between a server's answer and its own note of it.
		finishBw8Batch(ctx, t, phone, map[string]string{ferns.key(): "unsubscribe_block"})
		approveBw8(ctx, t, dana, phone, ferns)
		const answered, noted = "mail.unsubscribe.request.after", "mail.unsubscribe.gate.after"
		barriers := bw.World.T3().Net().Barriers()
		// the first answer is the phone's, and the laptop's passes
		if err := barriers.Arm(answered, "", 0); err != nil {
			t.Fatal(err)
		}
		released := false
		defer func() {
			if !released {
				barriers.Release(answered)
			}
		}()
		clocks.advanceTo(ctx, t, "phone", clocks["phone"].Now().Add(time.Minute))
		if err := barriers.AwaitHeld(ctx, answered, ""); err != nil {
			t.Fatalf("%s's server never answered the phone: %v", ferns.Name, err)
		}
		phone.app.SetForeground(false)
		if hosted {
			clocks.advanceTo(ctx, t, "laptop", clocks["phone"].Now())
			laptop.Start(ctx, t)
			public.awaitPolicy(ctx, laptop.app.Core())
		}
		claimed := awaitBw8Job(ctx, t, laptop, ferns.key(), "the phone's claim", func(job *bw8Job) bool { return job.Claim != (sidecar.Id{}) })
		if claimed.Claim != phone.sidecarId || len(servers.Requests(ferns.host)) != 1 {
			t.Errorf("before ten minutes are up the claim is %s's, and %s took %d requests", claimed.Claim, ferns.Name, len(servers.Requests(ferns.host)))
		}
		if length := time.UnixMilli(claimed.ClaimUntil).Sub(clocks["phone"].Now()); length <= 0 || claimTimeout < length {
			t.Errorf("the phone's claim stands for %s more", length)
		}
		clocks.advanceTo(ctx, t, "laptop", time.UnixMilli(claimed.ClaimUntil))
		taken := awaitBw8Job(ctx, t, laptop, ferns.key(), "the laptop to take over", func(job *bw8Job) bool { return job.State == "unsubscribed" })
		if err := barriers.Arm(noted, "", 0); err != nil {
			t.Fatal(err)
		}
		released = true
		if err := barriers.Release(answered); err != nil {
			t.Fatal(err)
		}
		if err := barriers.AwaitHeld(ctx, noted, ""); err != nil {
			t.Fatalf("the phone never came back from its request: %v", err)
		}
		if err := barriers.Release(noted); err != nil {
			t.Fatal(err)
		}
		phone.app.SetForeground(true)
		after := awaitBw8Job(ctx, t, laptop, ferns.key(), "the record after the phone woke", func(job *bw8Job) bool { return job.State != "" })
		if *after != *taken {
			t.Errorf("the phone that woke late wrote over the laptop's outcome: %+v, not %+v", after, taken)
		}
		requests, exits := servers.Requests(ferns.host), bw8Exits(t, public, ferns.addr)
		if len(requests) != 2 || len(exits) != 2 || exits[0] == exits[1] {
			t.Errorf("%s took %d requests by the exits %v, not two by two exits", ferns.Name, len(requests), exits)
		}
		for _, request := range requests {
			checkBw8Request(t, ferns, request)
		}

		// Every block holds, whatever its unsubscribe came to.
		publication = readBw5Publication(ctx, t, phone.Mail(ctx, t))
		set, _ := awaitBw5Set(ctx, t, "the laptop", laptop.Mail(ctx, t), phone.MailboxId(t), publication.Version)
		checkBw5Set(t, "the laptop's receiver", set, append(cards, ferns.key()), nil)
		first = lists
		bw.Chaos(t)
		requireRefused("at the end")

		texts := []string{}
		history := bwEntries(t, phone.History(ctx, t))
		for _, list := range lists {
			want := map[bool]string{false: "unsubscribed", true: "unsubscribe_failed"}[list == festival]
			entry := history[list.key()]
			if entry == nil || entry.State != want || entry.Card.Decision != "unsubscribe_block" {
				t.Errorf("the history of %s reads %+v, not %s", list.Name, entry, want)
				continue
			}
			texts = append(texts, entry.Card.Name+": "+entry.State+" "+entry.Card.Key)
		}
		bw.closing.Screens().Showed("phone", "history", strings.Join(texts, "\n"))
		bw.closing.Screens().Says("phone", "history", tides.Name+": unsubscribed", festival.Name+": unsubscribe_failed")
		bw.statements = append(bw.statements, userBwSecretBy(t, bw))
	}, "harbor.example", "orchard.example")
}

// A connection that counts what is read of it.
type bw8CountedConn struct {
	net.Conn
	count *atomic.Int64
}

// Counts what arrives.
func (self *bw8CountedConn) Read(content []byte) (int, error) {
	count, err := self.Conn.Read(content)
	self.count.Add(int64(count))
	return count, err
}

// An exit session whose connections to one host are counted.
type bw8CountedSession struct {
	*bwExitSession
	host  string
	count *atomic.Int64
}

// See sidecar.FetchSession.
func (self *bw8CountedSession) DialPinned(ctx context.Context, host string, port uint16, addrs []netip.Addr) (net.Conn, error) {
	conn, err := self.bwExitSession.DialPinned(ctx, host, port, addrs)
	if err != nil || host != self.host {
		return conn, err
	}
	return &bw8CountedConn{Conn: conn, count: self.count}, nil
}

// Two bad servers. One takes the request and never answers: after 48 hours her history says so. The other answers with
// 100 MB, of which her phone reads 64 KiB. The exits are the list servers' own, so what a request reads can be counted,
// and a request waits 3 seconds for its answer in place of 20.
func TestE2eUserBw8BadServers(t *testing.T) {
	const answerByteCount, readByteCount = 100 * 1024 * 1024, 64 * 1024
	clocks := newBw8Clocks()
	runBwCase(t, "BW-8", adjustBw5Home("BW-8", func(settings *bwHomeSettings) {
		settings.AdjustMail = func(name string, mail *sidecar.MailSettings) {
			clocks.adjust(name, mail)
			if mail.Inbox == nil {
				mail.Inbox = sidecar.DefaultMailInboxSettings()
			}
			mail.Inbox.Unsubscribe = sidecar.DefaultMailUnsubscribeSettings()
			mail.Inbox.Unsubscribe.Timeout = 3 * time.Second
		}
	}), func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone := bw.Handset
		silent := newBw8List(bw.Domains.Get(t, "harbor.example"), "Harbor tide tables", "tides", 1)
		endless := newBw8List(bw.Domains.Get(t, "orchard.example"), "Orchard letters", "letters", 2)
		servers := openBwListServers(t, silent.host, endless.host)
		servers.Script(silent.host, bwListAnswer{Silent: true})
		servers.Script(endless.host, bwListAnswer{Status: 200, BodyByteCount: answerByteCount})
		servers.Outside(t, "laptop", bw.Receiver.app.Core())
		authority, _ := userSdkWorldAuthority(t)
		roots := x509.NewCertPool()
		roots.AddCert(authority)
		var read atomic.Int64
		if err := sidecar.InstallWebFetchOutsideForTest(phone.app.Core(), roots, func(context.Context) (sidecar.FetchSession, error) {
			return &bw8CountedSession{
				bwExitSession: &bwExitSession{servers: servers, device: "phone", id: sidecar.NewId()}, host: endless.host, count: &read,
			}, nil
		}); err != nil {
			t.Fatal(err)
		}

		deliveries := []*bwDelivery{}
		for _, list := range []*bw8List{silent, endless} {
			for index := range 3 {
				deliveries = append(deliveries, newBw5ListDelivery(list.bwList, bw.Address, fmt.Sprintf("%s, issue %d", list.Name, index+1)))
			}
		}
		if err := deliverBwMail(ctx, bw.World, bw.Dns, bw.settings.Sender, deliveries...); err != nil {
			t.Fatal(err)
		}
		for _, delivery := range deliveries {
			bw.draws[sidecar.QuotaMeterMx] += int64(len(delivery.Message.Body))
		}
		phone.AwaitMessages(ctx, t, len(deliveries), 0)
		bw.closing.Plant(bw.World.T3().Net().Capture(), "list", silent.Id)
		bw.Chaos(t)

		// ahead of the laptop's clock, which has nothing due for as long as the case runs
		clocks.advanceTo(ctx, t, "phone", clocks["phone"].Now().Add(time.Hour))
		finishBw8Batch(ctx, t, phone, map[string]string{silent.key(): "unsubscribe_block", endless.key(): "unsubscribe_block"})
		approveBw8(ctx, t, newCasePerson(bw.closing, "dana", nil), phone, silent, endless)
		clocks.advanceTo(ctx, t, "phone", clocks["phone"].Now().Add(time.Minute))

		awaitBw8Job(ctx, t, phone, endless.key(), endless.Name+" to answer", func(job *bw8Job) bool { return job.State == "unsubscribed" })
		// TLS and the answer's header come beside the body, and a record is read whole
		if count := read.Load(); count < readByteCount || 2*readByteCount < count {
			t.Errorf("the phone read %d bytes of a %d-byte answer, not about %d", count, int64(answerByteCount), readByteCount)
		}
		if taken := servers.Requests(endless.host); len(taken) != 1 {
			t.Errorf("%s took %d requests", endless.Name, len(taken))
		}

		// 1 minute, 10 minutes and 1 hour later, then every 6 hours, and nothing after 48 hours.
		var firstAttempt time.Time
		attempts := 0
		for {
			job := awaitBw8Job(ctx, t, phone, silent.key(), fmt.Sprintf("attempt %d at %s", attempts+1, silent.Name), func(job *bw8Job) bool {
				return job.State == "failed" || (attempts < job.Attempts && job.Claim == (sidecar.Id{}))
			})
			if job.State == "failed" {
				if job.Failure != "timeout" || job.Attempts != attempts || job.NextTry != 0 {
					t.Errorf("%s failed as %q after %d attempts, with another due at %d", silent.Name, job.Failure, job.Attempts, job.NextTry)
				}
				break
			}
			if attempts += 1; job.Attempts != attempts || attempts != len(servers.Requests(silent.host)) {
				t.Fatalf("%s has %d attempts and took %d requests at attempt %d", silent.Name, job.Attempts, len(servers.Requests(silent.host)), attempts)
			}
			firstAttempt = time.UnixMilli(job.FirstAttempt)
			next := time.UnixMilli(job.NextTry)
			if firstAttempt.Add(48 * time.Hour).Before(next) {
				t.Fatalf("attempt %d is due %s after the first", attempts+1, next.Sub(firstAttempt))
			}
			clocks.advanceTo(ctx, t, "phone", next)
		}
		if spent := clocks["phone"].Now().Sub(firstAttempt); attempts != 11 || spent < 48*time.Hour || 49*time.Hour < spent {
			t.Errorf("%s was given up after %d attempts and %s", silent.Name, attempts, spent)
		}
		for _, request := range append(servers.Requests(silent.host), servers.Requests(endless.host)...) {
			list := silent
			if request.Host == endless.host {
				list = endless
			}
			checkBw8Request(t, list, request)
		}

		history := bwEntries(t, phone.History(ctx, t))
		if entry := history[silent.key()]; entry == nil || entry.State != "unsubscribe_failed" || entry.Failure == "" {
			t.Errorf("the history of %s reads %+v", silent.Name, entry)
		} else {
			bw.closing.Screens().Showed("phone", "history", entry.Card.Name+": "+entry.State+" "+entry.Card.Key)
			bw.closing.Screens().Says("phone", "history", silent.Name+": unsubscribe_failed")
		}
		publication := readBw5Publication(ctx, t, phone.Mail(ctx, t))
		awaitBw5Set(ctx, t, "the laptop", bw.Receiver.Mail(ctx, t), phone.MailboxId(t), publication.Version)
		for _, list := range []*bw8List{silent, endless} {
			if answer := sendBw5Mail(ctx, t, bw.World, bw.Dns, bw.settings.Sender, newBw5ListDelivery(list.bwList, bw.Address, "Refused "+list.Name)); !answer.blocked() {
				t.Errorf("%s was answered %q", list.Name, answer.Reply)
			}
		}
		bw.statements = append(bw.statements, userBwSecretBy(t, bw))
	}, "harbor.example", "orchard.example")
}

//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// MAIL-7's Also case of a large mailbox, and the mail app on another machine of Dana's own network
// (user_mail_app_variant_test.go).

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/smtp"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// Dana's mail of the last twenty-five months, 2,000 messages each, beside the one her phone sends itself first.
const (
	userMail7LargeMonthCount        = 25
	userMail7LargeMonthMessageCount = 2000
	userMail7LargeCount             = userMail7LargeMonthCount*userMail7LargeMonthMessageCount + 1
	userMail7LargeSubjectPrefix     = "Log entry "
	// how many files one push of them holds: with the hundred directories they lie in and the search index's files, near
	// the 1,024 entries of one part
	userMail7LargePushCount = 800
	// how many drives' writes the evs block is allotted
	userMail7LargeDriveCount = 100
	// what a relay may carry for each message where a home store has no direct path: its entry, record and key slot on
	// the way there, the search index's files that each push reads, merges and writes again, since a device's own store is
	// of storage format 2 from its first write (owner decision 1583), and all of it with proofs on the way back to the
	// laptop. That is some 21 KB. A mailbox that came down twice would be 7 KB a message more, and past this
	userMail7LargeRelayByteCount = 24 * 1024
)

// The numbered old message, oldest first from 1.
func userMail7LargeSubject(number int) string {
	return fmt.Sprintf(userMail7LargeSubjectPrefix+"%05d", number)
}

// The body of one message of the large mailbox, which its number alone decides.
func userMail7LargeBody(number int) string {
	return fmt.Sprintf("Entry %05d of the reading log.\r\nPages read: %d.", number, number*7%311)
}

// Puts the old months in Dana's mailbox as ingest leaves mail, each month's list right after the last of its messages, so
// no list names a message that is not there. extra is said by message 1 beside its own body. One push follows another, as
// one device's ingest pushes: evs merges a push onto a ref that moved under it ten times as slowly. Each push is about as
// large as one part may be, so all of them stay within evs's window: past 128 a push waits for a fold of the oldest 64,
// which writes one entry at a time. A month's messages take its 256 directories one after another, so a directory is
// written once, by the push that brings its messages, and not read and written again by every push of the month.
func (self *userMail7Home) fillMailbox(ctx context.Context, t testing.TB, repoId sidecar.Id, extra string) {
	t.Helper()
	repo := self.Phone.app.Core().EvsClient().Repo(repoId)
	now := time.Now().UTC()
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	writes := []*sidecar.EvsPathWrite{}
	add := func(monthIndex int) error {
		start := thisMonth.AddDate(0, monthIndex-userMail7LargeMonthCount, 0)
		month := sidecar.MailYearMonthOf(uint64(start.UnixMilli()))
		segment := &protocol.MailIndexSegment{}
		ids := map[string]sidecar.Id{}
		for range userMail7LargeMonthMessageCount {
			id := sidecar.NewId()
			ids[sidecar.MailMessagePath(month, id)] = id
		}
		for index, path := range slices.Sorted(maps.Keys(ids)) {
			number := monthIndex*userMail7LargeMonthMessageCount + index + 1
			at := start.Add(time.Duration(index) * 20 * time.Minute)
			subject, body := userMail7LargeSubject(number), userMail7LargeBody(number)
			if number == 1 {
				body += "\r\n" + extra
			}
			messageId := fmt.Sprintf("log-%05d@laptop.example", number)
			message := worldMailMessageBytesAt(self.Address, self.Address, subject, messageId, body, at)
			id := ids[path]
			segment.Entries = append(segment.Entries, &protocol.IndexEntry{
				Id: id.Bytes(), Address: self.Address, Time: uint64(at.UnixMilli()), From: self.Address, Subject: subject,
				Snippet: "Entry of the reading log.", MessageId: messageId, ThreadKey: id.Bytes(), Size: uint64(len(message)),
			})
			writes = append(writes, &sidecar.EvsPathWrite{Path: path, Content: bytes.NewReader(message)})
		}
		list, err := proto.Marshal(segment)
		if err != nil {
			return err
		}
		writes = append(writes, &sidecar.EvsPathWrite{Path: sidecar.MailIndexPath(month, 0), Content: bytes.NewReader(list)})
		return nil
	}
	for monthIndex := range userMail7LargeMonthCount {
		if err := add(monthIndex); err != nil {
			t.Fatalf("make Dana's mail of month %d: %v", monthIndex+1, err)
		}
	}
	for push := range slices.Chunk(writes, userMail7LargePushCount) {
		if _, err := repo.WritePaths(ctx, &sidecar.EvsWritePathsArgs{Writes: push}); err != nil {
			t.Fatalf("fill Dana's mailbox up to %s: %v", push[len(push)-1].Path, err)
		}
	}
}

// What one download got: each message's text by its UID.
type userMail7Download struct {
	stateLock sync.Mutex
	texts     map[int]string
	repeats   int
}

// Keeps a message's text, and counts one that came again.
func (self *userMail7Download) add(uid int, text string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if _, got := self.texts[uid]; got {
		self.repeats += 1
	}
	self.texts[uid] = text
}

// Downloads UIDs first to last whole on app, as Thunderbird does to keep mail offline, and adds each message to got.
func (self *userMail7App) download(first int, last int, got *userMail7Download) error {
	lines, status, err := self.try(fmt.Sprintf(`UID fetch %d:%d (UID RFC822.SIZE FLAGS BODY.PEEK[])`, first, last))
	if err != nil || !strings.HasPrefix(status, "OK") {
		return fmt.Errorf("messages %d to %d were answered %q: %w", first, last, status, err)
	}
	for _, line := range lines {
		// beside the messages asked for the server tells of flags that another app changed (RFC 9051, 7.5.2), here Apple
		// Mail's \Seen of the newest one
		fetched := userMail7Fetched.FindStringSubmatch(line)
		if fetched == nil || !strings.Contains(fetched[1], "BODY[]") {
			continue
		}
		uid := userMail7Uid.FindStringSubmatch(fetched[1])
		if uid == nil {
			return fmt.Errorf("a message has no UID: %.200q", line)
		}
		number, err := strconv.Atoi(uid[1])
		if err != nil {
			return err
		}
		got.add(number, fetched[1])
	}
	return nil
}

// MAIL-7's Also case: the client downloads a 50,000-message mailbox. Thunderbird keeps it offline over five
// connections, one of which breaks on the way, while Apple Mail and the phone go on using the same inbox.
func runUserMail7LargeMailbox(t *testing.T) {
	t.Helper()
	run := newUserVariantRun(t, "MAIL-7", userVariantHosted, userVariantStore)
	closing := newCaseClose(t, "MAIL-7", nil)
	// the mailbox itself goes to the store and comes back
	closing.settings.RelayMostByteCount = userMail7LargeCount * userMail7LargeRelayByteCount
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		home := openUserMail7Home(t, run, closing, privacy)
		// two years of mail, which came a message at a time, is put there first. evs paces its writes for the life of its
		// drives, at some fifty new files a second, so for this one drive to take them in minutes it is allotted as many
		home.World.AllotWrites(t, worldWriteBudgetOf(userMail7LargeDriveCount))
		filling, filled := home.World.StepContext(t.Context(), 8*time.Minute)
		defer filled()
		const newest, news = "First of the new year", "While it downloads"
		home.send(filling, t, newest, "The newest message there is.")
		var messages []*sidecar.MailInboxMessage
		userRecoveryWait(filling, t, "the phone's inbox to show the newest message", func() (bool, error) {
			var err error
			messages, err = home.onPhone("INBOX")
			if err != nil || len(messages) != 1 {
				return false, fmt.Errorf("the phone's inbox holds %d messages: %v", len(messages), err)
			}
			return true, nil
		})
		extra := privacy.Canary("message Dana's mail app reads")
		start := time.Now()
		home.fillMailbox(filling, t, messages[0].RepoId, extra)
		t.Logf("the mailbox took %s to fill", time.Since(start).Round(time.Second))
		ctx, cancel := home.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		home.makeCredential(ctx, t)

		// the folder opens whole, each message with the UID of its age
		start = time.Now()
		bird := home.open(ctx, t, "Thunderbird", userMail7ThunderbirdTag)
		opened := strings.Join(bird.do(`select "INBOX"`), "")
		if !strings.Contains(opened, fmt.Sprintf("* %d EXISTS\r\n", userMail7LargeCount)) {
			t.Fatalf("the inbox opens as %q", opened)
		}
		if took := time.Since(start); sidecar.DefaultMailImapServerSettings().CommandTimeout < took {
			t.Errorf("the inbox took %s to open", took)
		}
		t.Logf("the inbox opened in %s", time.Since(start).Round(time.Millisecond))
		listed := 0
		for _, line := range bird.do(`UID fetch 1:* (FLAGS)`) {
			if userMail7Fetched.MatchString(line) {
				listed += 1
			}
		}
		if listed != userMail7LargeCount {
			t.Errorf("the inbox lists the flags of %d messages, not %d", listed, userMail7LargeCount)
		}

		// five connections take the messages a range at a time, as fast as each is answered
		const rangeCount = 250
		got := &userMail7Download{texts: map[int]string{}}
		ranges := make(chan int, userMail7LargeCount/rangeCount+1)
		for first := 1; first <= userMail7LargeCount; first += rangeCount {
			ranges <- first
		}
		close(ranges)
		apps := []*userMail7App{bird}
		for range 4 {
			app := home.open(ctx, t, "Thunderbird", userMail7ThunderbirdTag)
			app.do(`select "INBOX"`)
			apps = append(apps, app)
		}
		start = time.Now()
		problems := make(chan error, len(apps))
		var downloading sync.WaitGroup
		for _, app := range apps {
			downloading.Go(func() {
				for first := range ranges {
					if err := app.download(first, min(first+rangeCount-1, userMail7LargeCount), got); err != nil {
						problems <- err
						return
					}
					if done := first + rangeCount - 1; done%5000 == 0 {
						t.Logf("message %d was down after %s", done, time.Since(start).Round(time.Second))
					}
				}
			})
		}

		// a sixth connection breaks with half a range on its way, and the app asks for that range again on a new one
		broken := home.open(ctx, t, "Thunderbird", userMail7ThunderbirdTag)
		broken.do(`select "INBOX"`)
		if _, err := broken.write(fmt.Sprintf(`UID fetch 1:%d (UID BODY.PEEK[])`, rangeCount)); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if line, err := broken.read(); err != nil || !userMail7Fetched.MatchString(line) {
				t.Errorf("the range starts with %.200q: %v", line, err)
			}
		}
		broken.conn.Close()
		again := &userMail7Download{texts: map[int]string{}}
		next := home.open(ctx, t, "Thunderbird", userMail7ThunderbirdTag)
		next.do(`select "INBOX"`)
		if err := next.download(1, rangeCount, again); err != nil || len(again.texts) != rangeCount || again.repeats != 0 {
			t.Errorf("the range after the break brought %d messages: %v", len(again.texts), err)
		}

		// meanwhile Dana reads and writes as ever
		apple := home.open(ctx, t, "Apple Mail", userMail7AppleTag)
		apple.choose("INBOX")
		asked := time.Now()
		apple.do(fmt.Sprintf(`UID STORE %d +FLAGS.SILENT (\Seen)`, userMail7LargeCount))
		home.send(ctx, t, news, "Still here.")
		userRecoveryWait(ctx, t, "the phone and Apple Mail during the download", func() (bool, error) {
			newestOnPhone, err := home.onPhone("INBOX")
			if err != nil || len(newestOnPhone) < 2 {
				return false, err
			}
			if newestOnPhone[0].Subject != news || newestOnPhone[0].Seen || newestOnPhone[1].Subject != newest || !newestOnPhone[1].Seen {
				return false, fmt.Errorf("the phone's newest are %q and %q", newestOnPhone[0].Subject, newestOnPhone[1].Subject)
			}
			heard := strings.Join(apple.do("NOOP"), "") + strings.Join(apple.do(fmt.Sprintf(`UID FETCH %d (UID)`, userMail7LargeCount+1)), "")
			return strings.Contains(heard, fmt.Sprintf("UID %d", userMail7LargeCount+1)), fmt.Errorf("Apple Mail heard %.200q", heard)
		})
		t.Logf("a change and a new message showed %s into the download", time.Since(asked).Round(time.Millisecond))

		downloading.Wait()
		close(problems)
		for err := range problems {
			t.Error(err)
		}
		t.Logf("%d messages came down in %s", len(got.texts), time.Since(start).Round(time.Second))
		if len(got.texts) != userMail7LargeCount || got.repeats != 0 {
			t.Errorf("the download brought %d messages, not %d, and %d twice", len(got.texts), userMail7LargeCount, got.repeats)
		}
		wrong := 0
		for number := 1; number < userMail7LargeCount; number += 1 {
			text := got.texts[number]
			if strings.Contains(text, "Subject: "+userMail7LargeSubject(number)+"\r\n") && strings.Contains(text, "\r\n\r\n"+userMail7LargeBody(number)+"\r\n") {
				continue
			}
			if wrong += 1; wrong <= 3 {
				t.Errorf("message %d reads %.400q", number, text)
			}
		}
		if wrong != 0 {
			t.Errorf("%d messages came down wrong", wrong)
		}
		if !strings.Contains(got.texts[userMail7LargeCount], "Subject: "+newest+"\r\n") {
			t.Errorf("the newest message reads %.400q", got.texts[userMail7LargeCount])
		}
		closing.Screens().Showed("Thunderbird", "message", got.texts[1])
		closing.Screens().Says("Thunderbird", "message", extra)
		closing.Screens().Reads("phone", "inbox", func(ctx context.Context) (string, error) {
			messages, err := home.onPhone("INBOX")
			if err != nil || len(messages) < 2 {
				return "", fmt.Errorf("the phone's inbox holds %d messages: %w", len(messages), err)
			}
			return messages[0].Subject + "\n" + messages[1].Subject, nil
		})
		closing.Screens().Says("phone", "inbox", news, newest)
		home.landed(map[string][]string{"INBOX": {userMail7Row(newest, true, false), news}, "Sent": {newest, news}})
		if run.Chaos {
			run.AddFaults(loseUserMail7Store(ctx, t, home, apple))
		}
		finishUserMail7(ctx, t, run, home)
	})
}

// The address beyond loopback that a worker gives its machine for a case with a second machine beside it. The test
// containers have none today: their network is loopback alone, and all of 127.0.0.0/8 and ::1 counts as this machine.
const userMail7LanAddressEnv = "UR_E2E_LAN_ADDRESS"

// MAIL-7's client on the LAN: Dana's laptop also listens on her home network's address, where her other machine's mail
// app is served TLS alone, on the laptop's own certificate, post-quantum. An app that has only X25519 reads and
// sends, and one of TLS 1.2 is refused, and `ur mail status` names both to her (DESIGN 2.6's Algorithms, D-MAIL-11).
func runUserMail7Lan(t *testing.T) {
	t.Helper()
	lan, err := netip.ParseAddr(os.Getenv(userMail7LanAddressEnv))
	if err != nil || lan.IsLoopback() {
		t.Skipf("not run: the worker has no address beyond loopback. Its entry has to give lo one (`ip addr add 192.0.2.7/32 dev lo`) and name it in %s", userMail7LanAddressEnv)
	}
	run := newUserVariantRun(t, "MAIL-7", userVariantHosted, userVariantStore)
	closing := newCaseClose(t, "MAIL-7", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		home := openUserMail7Home(t, run, closing, privacy)
		ctx, cancel := home.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		const subject = "Spare room"
		body := privacy.Canary("message Dana's mail app reads")
		home.send(ctx, t, subject, body)
		home.Laptop.Stop()
		home.Laptop.listenOn(ctx, t, "127.0.0.1", lan.String())
		home.Laptop.AwaitStorage(ctx, t, home.mode())
		home.Exposure = "LAN-exposed"
		home.makeCredential(ctx, t)
		port := netip.MustParseAddrPort(home.Imap).Port()
		address := netip.AddrPortFrom(lan, port).String()

		// spoken to in plaintext, it says nothing of mail
		plain := dialMailApp(t, ctx, address)
		if _, err := plain.Write([]byte("1 CAPABILITY\r\n")); err != nil {
			t.Fatal(err)
		}
		plain.SetReadDeadline(time.Now().Add(userMail7AnswerLimit))
		answer := make([]byte, 1024)
		if count, err := plain.Read(answer); err == nil && bytes.Contains(answer[:count], []byte("OK")) {
			t.Errorf("IMAP beyond loopback answers in plaintext: %q", answer[:count])
		}
		plain.Close()

		// the certificate is the laptop's own for this address, which the app asks its person about once
		conn := tls.Client(dialMailApp(t, ctx, address), &tls.Config{InsecureSkipVerify: true})
		if err := conn.HandshakeContext(ctx); err != nil {
			t.Fatalf("TLS on the home network: %v", err)
		}
		if err := conn.ConnectionState().PeerCertificates[0].VerifyHostname(lan.String()); err != nil {
			t.Errorf("the laptop's certificate is not for its address: %v", err)
		}
		if state := conn.ConnectionState(); state.Version != tls.VersionTLS13 || state.CurveID != tls.X25519MLKEM768 {
			t.Errorf("an app that has ML-KEM is served TLS %x on %v", state.Version, state.CurveID)
		}
		app := home.signInOnLan(t, "Thunderbird", conn)
		home.agree(ctx, t, "once Dana's letter is in", map[string][]string{"INBOX": {subject}, "Sent": {subject}}, app)
		app.choose("INBOX")
		read := strings.Join(app.do(`UID fetch 1:* (UID BODY.PEEK[])`), "")
		closing.Screens().Showed("Thunderbird", "message", read)
		closing.Screens().Says("Thunderbird", "message", body, subject)
		if told := home.toldApps(ctx, t); len(told) != 0 {
			t.Errorf("ur mail status tells of an app whose session is post-quantum: %q", told)
		}
		sending := netip.AddrPortFrom(lan, netip.MustParseAddrPort(home.Submission).Port()).String()
		const reply = "Spare room again"
		home.checkOlderAppsOnLan(ctx, t, address, sending, reply, privacy.Canary("message Dana's older mail app sends"))
		both := map[string][]string{"INBOX": {subject, reply}, "Sent": {subject, reply}}
		home.agree(ctx, t, "after the older app sent", both, app)
		home.landed(both)
		if run.Chaos {
			run.AddFaults(loseUserMail7Store(ctx, t, home, app))
		}
		finishUserMail7(ctx, t, run, home)
	})
}

// Greets an app on conn, a TLS session on the home network, and signs it in with the credential in force.
func (self *userMail7Home) signInOnLan(t testing.TB, name string, conn net.Conn) *userMail7App {
	t.Helper()
	app := &userMail7App{t: t, name: name, conn: conn, reader: bufio.NewReader(conn), tag: userMail7ThunderbirdTag}
	if greeting, err := app.read(); err != nil || !strings.HasPrefix(greeting, "* OK ") {
		t.Fatalf("%s was greeted %q: %v", name, greeting, err)
	}
	if status, err := app.signIn(self.Password); err != nil || !strings.HasPrefix(status, "OK") {
		t.Fatalf("%s signs in from the home network: %q %v", name, status, err)
	}
	return app
}

// The lines of `ur mail status` at the laptop that name a mail app on another computer.
func (self *userMail7Home) toldApps(ctx context.Context, t testing.TB) []string {
	t.Helper()
	output, err := self.Laptop.run(ctx, "mail", "status")
	if err != nil {
		t.Fatalf("ur mail status: %v\n%s", err, output)
	}
	told := []string{}
	for line := range strings.Lines(output) {
		if app, ok := strings.CutPrefix(line, "mail app:"); ok {
			told = append(told, strings.TrimSpace(app))
		}
	}
	return told
}

// Two older apps on the home network, at the laptop's IMAP and submission there: one whose TLS has no ML-KEM is served
// over X25519, sends Dana a letter of subject and body and reads it, one of TLS 1.2 is refused, and `ur mail status`
// names each, for each service, with what is wrong.
func (self *userMail7Home) checkOlderAppsOnLan(ctx context.Context, t testing.TB, reading string, sending string, subject string, body string) {
	t.Helper()
	dial := func(address string, config *tls.Config) (*tls.Conn, error) {
		config.InsecureSkipVerify = true
		conn := tls.Client(dialMailApp(t, ctx, address), config)
		return conn, conn.HandshakeContext(ctx)
	}
	groups := []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384}
	conn, err := dial(reading, &tls.Config{CurvePreferences: groups})
	if err != nil {
		t.Fatalf("an app that has no ML-KEM: %v", err)
	}
	if state := conn.ConnectionState(); state.Version != tls.VersionTLS13 || state.CurveID != tls.X25519 {
		t.Errorf("an app that has no ML-KEM is served TLS %x on %v", state.Version, state.CurveID)
	}
	// where the app comes from, as the laptop sees it
	computer := conn.LocalAddr().(*net.TCPAddr).IP.String()
	app := self.signInOnLan(t, "the older app", conn)
	if conn, err = dial(sending, &tls.Config{CurvePreferences: groups}); err != nil {
		t.Fatalf("an app that has no ML-KEM, to send: %v", err)
	}
	host := netip.MustParseAddrPort(sending).Addr().String()
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Auth(smtp.PlainAuth("", sidecar.MailLocalCredentialUser, self.Password, host)); err != nil {
		t.Fatalf("the older app signs in to send: %v", err)
	}
	if err := submitMailAppMessage(t, client, self.Address, self.Address, self.message(app.name, self.Address, self.Address, subject, body)); err != nil {
		t.Fatalf("the older app sends: %v", err)
	}
	if err := client.Quit(); err != nil {
		t.Errorf("the older app ends its session: %v", err)
	}
	app.choose("INBOX")
	read := ""
	userRecoveryWait(ctx, t, "the older app to read the letter it sent", func() (bool, error) {
		read = strings.Join(app.do(`UID fetch 1:* (UID BODY.PEEK[])`), "")
		return strings.Contains(read, body), nil
	})
	self.Closing.Screens().Showed(app.name, "message", read)
	self.Closing.Screens().Says(app.name, "message", body, subject)
	for _, address := range []string{reading, sending} {
		if _, err := dial(address, &tls.Config{MaxVersion: tls.VersionTLS12}); err == nil || !strings.Contains(err.Error(), "protocol version") {
			t.Errorf("an app of TLS 1.2 at %s: %v", address, err)
		}
	}
	told := self.toldApps(ctx, t)
	for _, words := range [][]string{
		{"signs in to read mail (IMAP) without post-quantum protection"},
		{"signs in to send mail (submission) without post-quantum protection"},
		{"was refused when it came to read mail (IMAP)", "TLS 1.2 or older", "needs TLS 1.3"},
		{"was refused when it came to send mail (submission)", "TLS 1.2 or older", "needs TLS 1.3"},
	} {
		if !slices.ContainsFunc(told, func(line string) bool {
			return strings.Contains(line, "the mail app at "+computer+" ") && strings.Contains(line, "Update that app") &&
				!slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(line, word) })
		}) {
			t.Errorf("no line of ur mail status says %q of %s: %q", words, computer, told)
		}
	}
	if len(told) != 4 {
		t.Errorf("ur mail status tells of %d apps: %q", len(told), told)
	}
}

// Starts the device's daemon again on its profile, listening on addresses, and opens its keychain as Start does.
func (self *userVariantNative) listenOn(ctx context.Context, t testing.TB, addresses ...string) {
	t.Helper()
	profile := *self.profile
	profile.listen = addresses
	self.s5NativeUr = startUserStartSelectionDaemon(context.WithoutCancel(ctx), t, &profile)
	if err := self.waitReady(ctx); err != nil {
		t.Fatalf("the %s's daemon did not start: %v", self.Name, err)
	}
	unlockUserStartSelectionKeyFile(ctx, t, self.s5NativeUr, self.dir)
}

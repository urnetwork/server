//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// MAIL-7 on every stack variant (INTEGRATION.md section 11): Dana makes a mail credential with the stock `ur` on her
// laptop and signs in to it from two mail apps, which send what Apple Mail and Thunderbird send, while her phone's app
// changes the same mailbox. On store her NAS holds the mail, on hosted evs does.
//
// The current rules where the case's words are older: one credential a network, which making another one replaces
// (`ls` and `rm` of named ones wait in DESIGN-DEFER.md), and no folder a client makes: a draft stays in the app, as
// both apps keep one whose server refuses the folder, and the copy in Sent is the one the submission made (§15.10).

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/smtp"
	"net/textproto"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// How long a mail app waits for one answer. An IDLE hears of another device's change by its next poll, 60 seconds at
// most, and the longest refusal of a wrong password takes 30.
const userMail7AnswerLimit = 100 * time.Second

// Dana's network with mail on, her address, and her laptop's mail server.
type userMail7Home struct {
	*userVariantWorld
	Closing *caseClose
	Privacy *userVariantPrivacy
	Address string
	// the credential in force and where the laptop's `ur` listens
	Password   string
	Imap       string
	Submission string
	// how `ur status` says who can reach them: "loopback only", as the variant world starts a daemon
	Exposure string
}

// The world of the run's variant, up to Dana's address on her phone and mail turned on at her laptop.
func openUserMail7Home(t testing.TB, run *userVariantRun, closing *caseClose, privacy *userVariantPrivacy) *userMail7Home {
	t.Helper()
	settings := DefaultUserVariantSettings(run.Variant)
	settings.PhoneComponents = append(settings.PhoneComponents, sdk.SidecarComponentMail)
	settings.Configure = append(settings.Configure, closing.join)
	home := &userMail7Home{userVariantWorld: newUserVariantMailWorld(t, settings), Closing: closing, Privacy: privacy, Exposure: "loopback only"}
	ctx, cancel := home.World.StepContext(t.Context(), 2*time.Minute)
	defer cancel()
	home.Address = makeUserStart1Address(ctx, t, home.Phone.app, "dana")
	enableUserMailOnLaptop(ctx, t, home.Laptop)
	return home
}

var (
	// What `ur mail credential` shows once on the terminal.
	userMail7ShownPassword = regexp.MustCompile(`(?m)^  password  (\S+)\r?$`)
	userMail7ShownImap     = regexp.MustCompile(`(?m)^  imap      ([0-9.:]+), plaintext on loopback and TLS elsewhere\r?$`)
	// A listener's line of `ur status`.
	userMail7Listening = regexp.MustCompile(`(?m)^listening:  (imap|submission) on ([0-9.:]+)[^(\n]* \(([^)]*)\)$`)
)

// `ur mail credential` on the laptop with Dana's yes. The password is hers alone from now on: no service, log or
// status may say it.
func (self *userMail7Home) makeCredential(ctx context.Context, t testing.TB) {
	t.Helper()
	terminal := self.Laptop.Terminal(ctx, t, "mail", "credential")
	if asked := terminal.Await("make a new mail credential? [y/N] "); !strings.Contains(asked, "shown once on this terminal") {
		t.Errorf("the question does not say the credential is shown once: %q", asked)
	}
	terminal.Answer("yes")
	words := terminal.Finish()
	password, imapAddress := userMail7ShownPassword.FindStringSubmatch(words), userMail7ShownImap.FindStringSubmatch(words)
	if password == nil || imapAddress == nil || strings.Count(words, password[1]) != 1 {
		t.Fatalf("the terminal shows no one password with where IMAP listens: %d bytes", len(words))
	}
	if password[1] == self.Password {
		t.Fatal("a new credential is the old one")
	}
	// where another computer's mail app can connect, the setup says which of them is not post-quantum
	if strings.Contains(words, "without post-quantum protection") != (self.Exposure == "LAN-exposed") {
		t.Errorf("listening %s, the setup says of other computers' mail apps: %d bytes", self.Exposure, len(words))
	}
	self.Password, self.Imap = password[1], imapAddress[1]
	for _, capture := range []*sidecartest.PrivacyCapture{self.Privacy.Capture, self.Closing.currentCapture()} {
		capture.AddSecret("mail credential", []byte(self.Password))
	}
	for _, command := range [][]string{{"mail", "status"}, {"status"}} {
		output, err := self.Laptop.run(ctx, command...)
		if err != nil {
			t.Fatalf("ur %s: %v\n%s", strings.Join(command, " "), err, output)
		}
		if strings.Contains(output, self.Password) {
			t.Errorf("ur %s shows the password again", strings.Join(command, " "))
		}
	}
	self.awaitListeners(ctx, t)
}

// Waits until `ur status` lists the laptop's two mail listeners, reachable from no more than its daemon was told.
func (self *userMail7Home) awaitListeners(ctx context.Context, t testing.TB) {
	t.Helper()
	imapAddress := self.Imap
	userRecoveryWait(ctx, t, "the laptop's mail listeners", func() (bool, error) {
		output, err := self.Laptop.run(ctx, "status")
		if err != nil {
			return false, fmt.Errorf("ur status: %w: %s", err, output)
		}
		listening := map[string]string{}
		for _, line := range userMail7Listening.FindAllStringSubmatch(output, -1) {
			if line[3] != self.Exposure {
				t.Errorf("the laptop's %s is %s", line[1], line[3])
			}
			listening[line[1]] = line[2]
		}
		if listening["imap"] == "" || listening["submission"] == "" {
			return false, fmt.Errorf("ur status lists %v", listening)
		}
		self.Imap, self.Submission = listening["imap"], listening["submission"]
		return true, nil
	})
	if imapAddress != "" && self.Imap != imapAddress {
		t.Errorf("IMAP moved from %s to %s", imapAddress, self.Imap)
	}
}

// Dana's phone sends a message to her own address.
func (self *userMail7Home) send(ctx context.Context, t testing.TB, subject string, body string) {
	t.Helper()
	to := sdk.NewStringList()
	to.Add(self.Address)
	userVariantResult(ctx, t, "send "+subject, func(callback sdk.SidecarResultCallback) {
		self.Phone.app.GetMail().Send(&sdk.SidecarDraft{From: self.Address, To: to, Subject: subject, Body: body}, callback)
	})
}

// The folders a mail app and the phone both show, and the phone's name for each.
var userMail7Folders = map[string]string{"INBOX": "inbox", "Sent": "sent", "Archive": "archive", "Trash": "trash", "Spam": "spam"}

// The messages of one of the phone's folders.
func (self *userMail7Home) onPhone(folder string) ([]*sidecar.MailInboxMessage, error) {
	answer, err := self.Phone.app.GetMail().Inbox().List(`{"folder":"` + userMail7Folders[folder] + `","limit":100}`)
	if err != nil {
		return nil, err
	}
	page := &userDecInbox{}
	if err := json.Unmarshal([]byte(answer), page); err != nil || !page.Ok {
		return nil, fmt.Errorf("the phone's %s was answered %q: %w", folder, answer, err)
	}
	return page.Messages, nil
}

// Changes the marks of the messages of folder with these subjects on the phone: changes is Flag's own fields.
func (self *userMail7Home) mark(folder string, changes string, subjects ...string) error {
	messages, err := self.onPhone(folder)
	if err != nil {
		return err
	}
	ids := []string{}
	for _, message := range messages {
		if slices.Contains(subjects, message.Subject) {
			ids = append(ids, message.Id)
		}
	}
	if len(ids) != len(subjects) {
		return fmt.Errorf("the phone's %s holds %d of %q", folder, len(ids), subjects)
	}
	named, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	answer, err := self.Phone.app.GetMail().Inbox().Flag(`{"ids":` + string(named) + `,` + changes + `}`)
	if err != nil {
		return err
	}
	decoded := &userDecInbox{}
	if err := json.Unmarshal([]byte(answer), decoded); err != nil || !decoded.Ok {
		return fmt.Errorf("the phone's change %s was answered %q: %w", changes, answer, err)
	}
	return nil
}

// A message as a list shows it, for comparing one screen with another: its subject and its marks.
func userMail7Row(subject string, seen bool, flagged bool) string {
	if seen {
		subject += " +read"
	}
	if flagged {
		subject += " +star"
	}
	return subject
}

// Waits until the letters Dana wrote to herself are in the folders an app opens, as the ingest brings them in a moment
// after each send.
func (self *userMail7Home) awaitMail(ctx context.Context, t testing.TB, subjects ...string) {
	t.Helper()
	app := self.open(ctx, t, "Apple Mail", userMail7AppleTag)
	self.agree(ctx, t, "once Dana's letters are in", map[string][]string{"INBOX": subjects, "Sent": subjects}, app)
	app.do("LOGOUT")
}

// Waits until the phone and each mail app show want in every folder, the same messages once each with the same marks,
// and the same count of unread ones. want names no empty folder.
func (self *userMail7Home) agree(ctx context.Context, t testing.TB, step string, want map[string][]string, apps ...*userMail7App) {
	t.Helper()
	userRecoveryWait(ctx, t, "the phone and the mail apps to agree "+step, func() (bool, error) {
		problems := []error{}
		for _, folder := range slices.Sorted(maps.Keys(userMail7Folders)) {
			wanted := slices.Sorted(slices.Values(want[folder]))
			unread := len(slices.DeleteFunc(slices.Clone(wanted), func(row string) bool { return strings.Contains(row, " +read") }))
			messages, err := self.onPhone(folder)
			if err != nil {
				return false, err
			}
			rows := []string{}
			for _, message := range messages {
				rows = append(rows, userMail7Row(message.Subject, message.Seen, message.Flagged))
			}
			if slices.Sort(rows); !slices.Equal(rows, wanted) {
				problems = append(problems, fmt.Errorf("the phone's %s shows %q, not %q", folder, rows, wanted))
			}
			for _, app := range apps {
				rows, counted, messageCount := app.rows(folder)
				if messageCount != len(rows) {
					// a message may arrive between the count and the list, and the next look counts it
					problems = append(problems, fmt.Errorf("%s: %s counts %d messages and lists %d", app.name, folder, messageCount, len(rows)))
				}
				if !slices.Equal(rows, wanted) || counted != unread {
					problems = append(problems, fmt.Errorf("%s's %s shows %q with %d unread, not %q with %d", app.name, folder, rows, counted, wanted, unread))
				}
			}
			if folder == "INBOX" {
				counted, err := self.unreadOnPhone()
				if err != nil {
					return false, err
				}
				if counted != unread {
					problems = append(problems, fmt.Errorf("the phone counts %d unread, not %d", counted, unread))
				}
			}
		}
		return len(problems) == 0, errors.Join(problems...)
	})
}

// Holds the close to Dana's messages: each row of want in its folder once, and nothing else there but the old mail a
// large mailbox starts with.
func (self *userMail7Home) landed(want map[string][]string) {
	const kind = "messages in Dana's folders"
	effects := self.Closing.Effects()
	for folder, rows := range want {
		for _, row := range rows {
			effects.Did(kind, folder+": "+row)
		}
	}
	effects.Read(kind, func(ctx context.Context) ([]string, error) {
		keys := []string{}
		for folder := range userMail7Folders {
			messages, err := self.onPhone(folder)
			if err != nil {
				return nil, err
			}
			for _, message := range messages {
				if strings.HasPrefix(message.Subject, userMail7LargeSubjectPrefix) {
					continue
				}
				keys = append(keys, folder+": "+userMail7Row(message.Subject, message.Seen, message.Flagged))
			}
		}
		return keys, nil
	})
}

// The unread count the phone's app shows beside Dana's address.
func (self *userMail7Home) unreadOnPhone() (int, error) {
	answer, err := self.Phone.app.GetMail().Inbox().State()
	if err != nil {
		return 0, err
	}
	state := &sidecar.MailInboxUnread{}
	if err := json.Unmarshal([]byte(answer), state); err != nil {
		return 0, err
	}
	for _, each := range state.Addresses {
		if each.Address == self.Address {
			return each.Unread, nil
		}
	}
	// an address with no unread mail is not listed
	if !state.Complete {
		return 0, fmt.Errorf("the phone counted a part of the inbox alone: %s", answer)
	}
	return 0, nil
}

// One connection of a stock mail app to the laptop's IMAP. It writes the commands its app writes, with its app's tags,
// and reads each answer whole.
type userMail7App struct {
	t       testing.TB
	name    string
	conn    net.Conn
	reader  *bufio.Reader
	tag     func(count int) string
	count   int
	idleTag string
}

// Apple Mail numbers a connection's commands 1.<n>, and Thunderbird counts them.
func userMail7AppleTag(count int) string { return fmt.Sprintf("1.%d", count) }

// See userMail7AppleTag.
func userMail7ThunderbirdTag(count int) string { return strconv.Itoa(count) }

// Connects an app and reads the server's greeting.
func openUserMail7App(ctx context.Context, t testing.TB, name string, address string, tag func(count int) string) *userMail7App {
	t.Helper()
	conn := dialMailApp(t, ctx, address)
	self := &userMail7App{t: t, name: name, conn: conn, reader: bufio.NewReader(conn), tag: tag}
	greeting, err := self.read()
	if err != nil || !strings.HasPrefix(greeting, "* OK ") {
		t.Fatalf("%s was greeted %q: %v", name, greeting, err)
	}
	return self
}

// The size of the literal a line ends with.
var userMail7Literal = regexp.MustCompile(`\{([0-9]+)\}\r\n$`)

// One answer, its literals read into it.
func (self *userMail7App) read() (string, error) {
	self.conn.SetReadDeadline(time.Now().Add(userMail7AnswerLimit))
	var answer strings.Builder
	for {
		line, err := self.reader.ReadString('\n')
		answer.WriteString(line)
		if err != nil {
			return answer.String(), err
		}
		literal := userMail7Literal.FindStringSubmatch(line)
		if literal == nil {
			return answer.String(), nil
		}
		size, err := strconv.ParseInt(literal[1], 10, 64)
		if err != nil {
			return answer.String(), err
		}
		if _, err := io.CopyN(&answer, self.reader, size); err != nil {
			return answer.String(), err
		}
	}
}

// Writes a command and answers its tag.
func (self *userMail7App) write(command string) (string, error) {
	self.count += 1
	tag := self.tag(self.count)
	_, err := io.WriteString(self.conn, tag+" "+command+"\r\n")
	return tag, err
}

// Reads up to the answer of tag: what came before it, and its status with its words.
func (self *userMail7App) until(tag string) ([]string, string, error) {
	lines := []string{}
	for {
		line, err := self.read()
		if err != nil {
			return lines, "", err
		}
		if status, ok := strings.CutPrefix(line, tag+" "); ok {
			return lines, strings.TrimSpace(status), nil
		}
		lines = append(lines, line)
	}
}

// One command and its whole answer.
func (self *userMail7App) try(command string) ([]string, string, error) {
	tag, err := self.write(command)
	if err != nil {
		return nil, "", err
	}
	return self.until(tag)
}

// A command the server must take.
func (self *userMail7App) do(command string) []string {
	self.t.Helper()
	lines, status, err := self.try(command)
	if err != nil || !strings.HasPrefix(status, "OK") {
		self.t.Fatalf("%s: %s was answered %q: %v", self.name, command, status, err)
	}
	return lines
}

// A command the server must refuse in words that hold want.
func (self *userMail7App) refused(command string, want string) {
	self.t.Helper()
	if _, status, err := self.try(command); err != nil || !strings.HasPrefix(status, "NO ") || !strings.Contains(status, want) {
		self.t.Errorf("%s: %s was answered %q: %v", self.name, command, status, err)
	}
}

// An APPEND, as an app stores a draft or its own copy of a sent message: the server asks for the literal, then refuses.
func (self *userMail7App) refusedAppend(folder string, flags string, message string) {
	self.t.Helper()
	tag, err := self.write(fmt.Sprintf(`APPEND %q (%s) {%d}`, folder, flags, len(message)))
	if err != nil {
		self.t.Fatal(err)
	}
	if asked, err := self.read(); err != nil || !strings.HasPrefix(asked, "+") {
		self.t.Fatalf("%s: APPEND to %s was answered %q: %v", self.name, folder, asked, err)
	}
	if _, err := io.WriteString(self.conn, message+"\r\n"); err != nil {
		self.t.Fatal(err)
	}
	if _, status, err := self.until(tag); err != nil || !strings.HasPrefix(status, "NO [CANNOT]") {
		self.t.Errorf("%s: APPEND to %s was answered %q: %v", self.name, folder, status, err)
	}
}

// Signs in with AUTHENTICATE PLAIN, as both apps do where the server offers it, and answers the status.
func (self *userMail7App) signIn(password string) (string, error) {
	tag, err := self.write("AUTHENTICATE PLAIN")
	if err != nil {
		return "", err
	}
	if asked, err := self.read(); err != nil || !strings.HasPrefix(asked, "+") {
		return "", fmt.Errorf("AUTHENTICATE was answered %q: %w", asked, err)
	}
	pair := base64.StdEncoding.EncodeToString([]byte("\x00" + sidecar.MailLocalCredentialUser + "\x00" + password))
	if _, err := io.WriteString(self.conn, pair+"\r\n"); err != nil {
		return "", err
	}
	_, status, err := self.until(tag)
	return status, err
}

// A new connection of an app, signed in with the credential in force.
func (self *userMail7Home) open(ctx context.Context, t testing.TB, name string, tag func(count int) string) *userMail7App {
	t.Helper()
	app := openUserMail7App(ctx, t, name, self.Imap, tag)
	// an app asks before it signs in and again after, when the server names what it offers a mailbox
	offers := func(wants ...string) {
		t.Helper()
		capabilities := strings.Join(app.do("CAPABILITY"), "")
		for _, want := range wants {
			if !strings.Contains(capabilities, want) {
				t.Errorf("%s is offered no %s: %q", name, want, capabilities)
			}
		}
	}
	offers("IMAP4rev1", "AUTH=PLAIN")
	if status, err := app.signIn(self.Password); err != nil || !strings.HasPrefix(status, "OK") {
		t.Fatalf("%s signs in: %q %v", name, status, err)
	}
	offers("IMAP4rev1", "UIDPLUS", "MOVE")
	return app
}

var (
	userMail7Fetched = regexp.MustCompile(`(?s)^\* [0-9]+ FETCH \((.*)\)\r\n$`)
	userMail7Uid     = regexp.MustCompile(`\bUID ([0-9]+)`)
	userMail7Flags   = regexp.MustCompile(`\bFLAGS \(([^)]*)\)`)
	userMail7Subject = regexp.MustCompile(`(?i)subject: ([^\r]*(?:\r\n[ \t][^\r]*)*)\r\n`)
	userMail7Count   = regexp.MustCompile(`\b(MESSAGES|UNSEEN|UIDVALIDITY|UIDNEXT|RECENT) ([0-9]+)`)
	userMail7Folded  = regexp.MustCompile(`\r\n[ \t]+`)
)

// A folder as the app shows it once it opened it again: each message's row, sorted, and how many unread messages, and
// messages in all, STATUS counted just before.
func (self *userMail7App) rows(folder string) (rows []string, unreadCount int, messageCount int) {
	self.t.Helper()
	counts := map[string]int{}
	// the items and their order are Thunderbird's
	for _, count := range userMail7Count.FindAllStringSubmatch(strings.Join(self.do(fmt.Sprintf(`STATUS %q (UIDNEXT MESSAGES UNSEEN RECENT)`, folder)), ""), -1) {
		counts[count[1]], _ = strconv.Atoi(count[2])
	}
	self.do(fmt.Sprintf(`SELECT %q`, folder))
	for _, line := range self.do(`UID FETCH 1:* (FLAGS BODY.PEEK[HEADER.FIELDS (Subject)])`) {
		fetched := userMail7Fetched.FindStringSubmatch(line)
		if fetched == nil {
			continue
		}
		flags, subject := userMail7Flags.FindStringSubmatch(fetched[1]), userMail7Subject.FindStringSubmatch(fetched[1])
		if flags == nil || subject == nil {
			self.t.Fatalf("%s: %s lists a message as %q", self.name, folder, line)
		}
		rows = append(rows, userMail7Row(userMail7Folded.ReplaceAllString(subject[1], " "), strings.Contains(flags[1], `\Seen`), strings.Contains(flags[1], `\Flagged`)))
	}
	return slices.Sorted(slices.Values(rows)), counts["UNSEEN"], counts["MESSAGES"]
}

// Opens folder and answers its UIDVALIDITY.
func (self *userMail7App) choose(folder string) string {
	self.t.Helper()
	validity := regexp.MustCompile(`UIDVALIDITY ([0-9]+)`).FindStringSubmatch(strings.Join(self.do(fmt.Sprintf(`SELECT %q`, folder)), ""))
	if validity == nil {
		self.t.Fatalf("%s: %s has no UIDVALIDITY", self.name, folder)
	}
	return validity[1]
}

// The UID of the one message with subject in the folder the app has open, found as the app's own search box asks.
func (self *userMail7App) find(subject string) string {
	self.t.Helper()
	search := fmt.Sprintf(`UID SEARCH ALL SUBJECT %q`, subject)
	if self.tag(1) == userMail7ThunderbirdTag(1) {
		search = fmt.Sprintf(`UID SEARCH UNDELETED (OR SUBJECT %q FROM %q)`, subject, "nobody.with.this.name")
	}
	found := []string{}
	for _, line := range self.do(search) {
		if uids, ok := strings.CutPrefix(line, "* SEARCH"); ok {
			found = strings.Fields(uids)
		}
	}
	if len(found) != 1 {
		self.t.Fatalf("%s found %q for %q", self.name, found, subject)
	}
	return found[0]
}

// Opens IDLE, as an app does with a folder in front of its person.
func (self *userMail7App) idle() {
	self.t.Helper()
	tag, err := self.write("IDLE")
	if err != nil {
		self.t.Fatal(err)
	}
	if asked, err := self.read(); err != nil || !strings.HasPrefix(asked, "+") {
		self.t.Fatalf("%s: IDLE was answered %q: %v", self.name, asked, err)
	}
	self.idleTag = tag
}

// Reads what IDLE tells until it has told each of wants, in any order, then ends it.
func (self *userMail7App) hear(wants ...*regexp.Regexp) {
	self.t.Helper()
	told := []string{}
	for waiting := slices.Clone(wants); 0 < len(waiting); {
		line, err := self.read()
		if err != nil {
			self.t.Fatalf("%s heard %q and not %v: %v", self.name, told, waiting, err)
		}
		told = append(told, line)
		waiting = slices.DeleteFunc(waiting, func(want *regexp.Regexp) bool { return want.MatchString(line) })
	}
	if _, err := io.WriteString(self.conn, "DONE\r\n"); err != nil {
		self.t.Fatal(err)
	}
	if _, status, err := self.until(self.idleTag); err != nil || !strings.HasPrefix(status, "OK") {
		self.t.Fatalf("%s: the end of IDLE was answered %q: %v", self.name, status, err)
	}
}

// The server ended this connection: answers what it said before.
func (self *userMail7App) ended() string {
	self.t.Helper()
	said := []string{}
	for {
		line, err := self.read()
		if err == nil {
			said = append(said, line)
			continue
		}
		if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
			self.t.Fatalf("%s's connection stands: %q", self.name, said)
		}
		return strings.Join(said, "")
	}
}

// A submission session signed in with password.
func (self *userMail7Home) submission(ctx context.Context, t testing.TB, password string) (*smtp.Client, error) {
	t.Helper()
	client := dialMailAppSubmission(t, ctx, self.Submission)
	if err := client.Hello("[192.0.2.10]"); err != nil {
		t.Fatal(err)
	}
	return client, client.Auth(smtp.PlainAuth("", sidecar.MailLocalCredentialUser, password, "127.0.0.1"))
}

// An app sends a message from Dana's address, and its connection ends as its person closes the window.
func (self *userMail7Home) submit(ctx context.Context, t testing.TB, app string, to string, subject string, body string) error {
	t.Helper()
	client, err := self.submission(ctx, t, self.Password)
	if err != nil {
		t.Fatalf("%s signs in to send: %v", app, err)
	}
	defer client.Close()
	if err := submitMailAppMessage(t, client, self.Address, to, self.message(app, self.Address, to, subject, body)); err != nil {
		return err
	}
	return client.Quit()
}

// A message as app writes it.
func (self *userMail7Home) message(app string, from string, to string, subject string, body string) []byte {
	return worldMailMessageBytes(from, to, subject, strings.ToLower(strings.ReplaceAll(subject+" "+app, " ", "-"))+"@laptop.example", body)
}

// Turns the network's mail on at the terminal of a laptop that just joined it, with its person's yes. The laptop answers
// that it has nothing to work on until it has read the network's settings and keys, so its person types the command
// again.
func enableUserMailOnLaptop(ctx context.Context, t testing.TB, laptop *userVariantNative) {
	t.Helper()
	userRecoveryWait(ctx, t, "ur mail enable on a laptop that just joined", func() (bool, error) {
		terminal := laptop.Terminal(ctx, t, "mail", "enable")
		terminal.Await("Turn mail on for your network?")
		terminal.Await("[y/N] ")
		terminal.Answer("yes")
		words, err := terminal.End()
		if err != nil && !strings.Contains(words, "nothing to work on yet") || err == nil && !strings.Contains(words, "mail is on for the network") {
			t.Fatalf("ur mail enable: %v\n%s", err, words)
		}
		return err == nil, err
	})
}

// The code of an SMTP refusal, 0 for none.
func userMail7Code(err error) int {
	if refusal, ok := errors.AsType[*textproto.Error](err); ok {
		return refusal.Code
	}
	return 0
}

// MAIL-7: The mail app I already use.
func runUserMail7(t *testing.T) {
	t.Helper()
	run := newUserVariantRun(t, "MAIL-7", userVariantHosted, userVariantStore)
	closing := newCaseClose(t, "MAIL-7", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		home := openUserMail7Home(t, run, closing, privacy)
		ctx, cancel := home.World.StepContext(t.Context(), 7*time.Minute)
		defer cancel()

		// Dana says no first: nothing is made and nothing listens
		declined := home.Laptop.Terminal(ctx, t, "mail", "credential")
		declined.Await("[y/N] ")
		declined.Answer("no")
		if words := declined.Finish(); !strings.Contains(words, "nothing changed") {
			t.Errorf("a no to a mail credential: %q", words)
		}
		if output, err := home.Laptop.run(ctx, "status"); err != nil || userMail7Listening.MatchString(output) {
			t.Errorf("mail listens before there is a credential: %v\n%s", err, output)
		}

		const boat, dinner, choir, receipts, parking = "Boat keys", "Dinner on Friday", "Choir times", "Old receipts", "Parking"
		body := privacy.Canary("message Dana's mail app reads")
		home.send(ctx, t, boat, "The keys hang by the door.\n"+body)
		for _, subject := range []string{dinner, choir, receipts} {
			home.send(ctx, t, subject, "A note to myself about "+subject+".")
		}
		home.makeCredential(ctx, t)
		home.awaitMail(ctx, t, boat, dinner, choir, receipts)

		// Apple Mail's first sync, as its connection log reads
		apple := home.open(ctx, t, "Apple Mail", userMail7AppleTag)
		apple.do(`LIST "" ""`)
		folders := strings.Join(apple.do(`LIST "" "*"`), "")
		for _, want := range []string{`INBOX`, `\Sent`, `\Trash`, `\Junk`, `\Archive`} {
			if !strings.Contains(folders, want) {
				t.Errorf("Apple Mail is shown no %s folder: %q", want, folders)
			}
		}
		apple.choose("INBOX")
		apple.do(`FETCH 1:* (FLAGS UID)`)
		apple.do(`UID FETCH 1:* (INTERNALDATE UID RFC822.SIZE FLAGS BODY.PEEK[HEADER.FIELDS (date subject from to cc message-id in-reply-to references content-type x-priority x-uniform-type-identifier x-universally-unique-identifier list-id list-unsubscribe)])`)
		boatUid := apple.find(boat)
		apple.do(`UID FETCH ` + boatUid + ` (BODYSTRUCTURE BODY.PEEK[HEADER])`)
		read := strings.Join(apple.do(`UID FETCH `+boatUid+` BODY.PEEK[TEXT]`), "")
		if !strings.Contains(read, body) {
			t.Errorf("Apple Mail does not read Dana's message: %q", read)
		}
		closing.Screens().Showed("Apple Mail", "message", read)
		closing.Screens().Says("Apple Mail", "message", body)

		// Thunderbird's
		bird := home.open(ctx, t, "Thunderbird", userMail7ThunderbirdTag)
		if subscribed := strings.Join(bird.do(`LSUB "" "*"`), ""); !strings.Contains(subscribed, "Archive") {
			t.Errorf("Thunderbird is subscribed to no Archive: %q", subscribed)
		}
		bird.do(`LIST "" "INBOX"`)
		bird.choose("INBOX")
		bird.do(`UID fetch 1:* (FLAGS)`)
		bird.do(`UID fetch 1:4 (UID RFC822.SIZE FLAGS BODY.PEEK[HEADER.FIELDS (From To Cc Bcc Subject Date Message-ID Priority X-Priority References Newsgroups In-Reply-To Content-Type Reply-To)])`)
		dinnerUid := bird.find(dinner)
		if whole := strings.Join(bird.do(`UID fetch `+dinnerUid+` (UID RFC822.SIZE BODY.PEEK[])`), ""); !strings.Contains(whole, "about "+dinner) {
			t.Errorf("Thunderbird does not read %s: %q", dinner, whole)
		}
		// neither app's look at a message marks it read
		all := []string{boat, dinner, choir, receipts}
		home.agree(ctx, t, "before anything is read", map[string][]string{"INBOX": all, "Sent": all}, apple, bird)

		// each app marks, files and deletes, and the phone shows it
		apple.choose("INBOX")
		apple.do(`UID STORE ` + boatUid + ` +FLAGS.SILENT (\Seen)`)
		apple.do(`UID MOVE ` + apple.find(receipts) + ` "Trash"`)
		bird.choose("INBOX")
		bird.do(`UID store ` + dinnerUid + ` +Flags (\Seen)`)
		bird.do(`UID move ` + bird.find(choir) + ` "Archive"`)
		home.agree(ctx, t, "after the apps filed the mail", map[string][]string{
			"INBOX": {userMail7Row(boat, true, false), userMail7Row(dinner, true, false)}, "Archive": {choir}, "Trash": {receipts}, "Sent": all,
		}, apple, bird)

		// a draft is the app's own, and so is no copy it would add to Sent beside the server's
		draft := string(home.message("Thunderbird", home.Address, home.Address, "Unsent", "Not yet."))
		bird.refused(`create "Drafts"`, "[CANNOT]")
		bird.refusedAppend("Drafts", `\Draft \Seen`, draft)
		apple.refusedAppend("Sent", `\Seen`, draft)

		// each app sends: once in the inbox and once in Sent, from any reply on
		const rehearsal, minutes = "Rehearsal confirmed", "Minutes"
		if err := home.submit(ctx, t, "Thunderbird", home.Address, rehearsal, "The studio is booked."); err != nil {
			t.Fatalf("Thunderbird sends: %v", err)
		}
		if err := home.submit(ctx, t, "Apple Mail", home.Address, minutes, "Attached to the note."); err != nil {
			t.Fatalf("Apple Mail sends: %v", err)
		}
		requireUserMail7SendsAsDanaAlone(ctx, t, home)
		sent := append(slices.Clone(all), rehearsal, minutes)
		home.agree(ctx, t, "after both apps sent", map[string][]string{
			"INBOX":   {userMail7Row(boat, true, false), userMail7Row(dinner, true, false), rehearsal, minutes},
			"Archive": {choir}, "Trash": {receipts}, "Sent": sent,
		}, apple, bird)

		// the phone and both apps at the same time, each on marks of its own
		apple.choose("INBOX")
		bird.choose("INBOX")
		starred := make(chan error, 1)
		go func() { starred <- home.mark("INBOX", `"flagged":true`, boat, dinner, minutes) }()
		apple.do(`UID STORE ` + apple.find(minutes) + ` +FLAGS.SILENT (\Seen)`)
		bird.do(`UID store ` + dinnerUid + ` -Flags (\Seen)`)
		if err := <-starred; err != nil {
			t.Fatal(err)
		}
		home.agree(ctx, t, "after all three changed the inbox at once", map[string][]string{
			"INBOX":   {userMail7Row(boat, true, true), userMail7Row(dinner, false, true), rehearsal, userMail7Row(minutes, true, true)},
			"Archive": {choir}, "Trash": {receipts}, "Sent": sent,
		}, apple, bird)

		// an app with the inbox open is told what the phone does
		bird.choose("INBOX")
		bird.idle()
		if err := home.mark("INBOX", `"flagged":false`, boat); err != nil {
			t.Fatal(err)
		}
		home.send(ctx, t, parking, "Level two.")
		bird.hear(regexp.MustCompile(`^\* 5 EXISTS\r\n$`), regexp.MustCompile(`^\* [0-9]+ FETCH \(UID `+boatUid+` FLAGS \(\\Seen\)\)\r\n$|^\* [0-9]+ FETCH \(FLAGS \(\\Seen\) UID `+boatUid+`\)\r\n$`))
		sent = append(sent, parking)

		if run.Chaos {
			run.AddFaults(loseUserMail7Store(ctx, t, home, bird))
		}

		// the daemon goes away with half a message in its hands, the phone goes on, and the daemon comes back
		const late = "Late thought"
		half, err := home.submission(ctx, t, home.Password)
		if err != nil {
			t.Fatal(err)
		}
		message := home.message("Thunderbird", home.Address, home.Address, late, "Half of this is on its way.")
		if err := errors.Join(half.Mail(home.Address), half.Rcpt(home.Address)); err != nil {
			t.Fatal(err)
		}
		writing, err := half.Data()
		if err != nil {
			t.Fatal(err)
		}
		_, err = writing.Write(message[:len(message)/2])
		if err := errors.Join(err, half.Text.W.Flush()); err != nil {
			t.Fatal(err)
		}
		validity := apple.choose("INBOX")
		home.Laptop.Stop()
		apple.ended()
		bird.ended()
		if err := writing.Close(); err == nil {
			t.Error("a message the daemon had half of was taken")
		}
		if err := errors.Join(home.mark("INBOX", `"trash":true`, dinner), home.mark("INBOX", `"seen":false`, minutes)); err != nil {
			t.Fatal(err)
		}
		home.Laptop.Start(ctx, t)
		home.Laptop.AwaitStorage(ctx, t, home.mode())
		home.awaitListeners(ctx, t)
		apple = home.open(ctx, t, "Apple Mail", userMail7AppleTag)
		bird = home.open(ctx, t, "Thunderbird", userMail7ThunderbirdTag)
		if again := apple.choose("INBOX"); again != validity || apple.find(boat) != boatUid {
			t.Errorf("the restart renumbered the inbox: UIDVALIDITY %s, then %s", validity, again)
		}
		if err := home.submit(ctx, t, "Thunderbird", home.Address, late, "Half of this is on its way."); err != nil {
			t.Fatalf("Thunderbird sends again after the restart: %v", err)
		}
		sent = append(sent, late)
		final := map[string][]string{
			"INBOX":   {userMail7Row(boat, true, false), rehearsal, userMail7Row(minutes, false, true), parking, late},
			"Archive": {choir}, "Trash": {receipts, userMail7Row(dinner, false, true)}, "Sent": sent,
		}
		home.agree(ctx, t, "after the restart", final, apple, bird)

		requireUserMail7ReplacedAtOnce(ctx, t, home, apple, bird)
		apple = home.open(ctx, t, "Apple Mail", userMail7AppleTag)
		home.agree(ctx, t, "on the new credential", final, apple)
		apple.do("LOGOUT")
		checkMailAppLocalTlsPolicy(t)

		// what went wrong left nothing, and each message is in its folder once
		home.landed(final)
		closing.Screens().Reads("phone", "inbox", func(ctx context.Context) (string, error) {
			messages, err := home.onPhone("INBOX")
			subjects := []string{}
			for _, message := range messages {
				subjects = append(subjects, message.Subject)
			}
			return strings.Join(subjects, "\n"), err
		})
		closing.Screens().Says("phone", "inbox", boat, rehearsal, minutes, parking, late)
		finishUserMail7(ctx, t, run, home)
	})
}

// The credential opens sending from Dana's network alone, whose names are hers to give (D-ACL-12): neither as the dana
// of the network next door nor as somebody at a domain outside, and not to a name nobody here has.
func requireUserMail7SendsAsDanaAlone(ctx context.Context, t testing.TB, home *userMail7Home) {
	t.Helper()
	_, domain, _ := strings.Cut(home.Address, "@")
	_, root, _ := strings.Cut(domain, ".")
	client, err := home.submission(ctx, t, home.Password)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for _, stranger := range []string{"dana@next-door." + root, "stranger@tuning-shop.example"} {
		if err := submitMailAppMessage(t, client, stranger, home.Address, home.message("Apple Mail", stranger, home.Address, "Not Dana", "Hello.")); userMail7Code(err) != 553 {
			t.Errorf("a message from %s: %v", stranger, err)
		}
		if err := client.Reset(); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(client.Mail(home.Address), client.Rcpt("nobody@"+domain)); userMail7Code(err) != 550 {
		t.Errorf("a message to nobody: %v", err)
	}
	home.Closing.Effects().Refused("messages in Dana's folders", "INBOX: Not Dana")
}

// A new credential ends the one before at once: the app in IDLE and the one between two commands, a sending session that
// was signed in, and every new sign-in. idle and quiet are the two connections.
func requireUserMail7ReplacedAtOnce(ctx context.Context, t testing.TB, home *userMail7Home, idle *userMail7App, quiet *userMail7App) {
	t.Helper()
	sending, err := home.submission(ctx, t, home.Password)
	if err != nil {
		t.Fatal(err)
	}
	defer sending.Close()
	quiet.choose("INBOX")
	idle.choose("INBOX")
	idle.idle()
	previous := home.Password
	home.makeCredential(ctx, t)

	const words = "The mail credential was replaced"
	said := idle.ended()
	if !strings.Contains(said, "* BYE "+words) {
		t.Errorf("%s was told %q as its credential ended", idle.name, said)
	}
	lines, status, err := quiet.try(`UID FETCH 1:* (FLAGS BODY.PEEK[])`)
	if answer := strings.Join(lines, ""); err == nil && strings.HasPrefix(status, "OK") || strings.Contains(answer, "FETCH") {
		t.Errorf("%s still reads mail with a credential that ended: %q %q", quiet.name, status, answer)
	}
	if err := sending.Mail(home.Address); userMail7Code(err) != 530 {
		t.Errorf("a sending session still stands on a credential that ended: %v", err)
	}
	late := openUserMail7App(ctx, t, "Thunderbird", home.Imap, userMail7ThunderbirdTag)
	if status, err := late.signIn(previous); err != nil || !strings.HasPrefix(status, "NO [AUTHENTICATIONFAILED]") {
		t.Errorf("a sign-in with the credential that ended: %q %v", status, err)
	}
	if _, err := home.submission(ctx, t, previous); userMail7Code(err) != 535 {
		t.Errorf("a sending sign-in with the credential that ended: %v", err)
	}
	home.Closing.Screens().Showed(idle.name, "ended credential", said)
	home.Closing.Screens().Says(idle.name, "ended credential", words)
}

// Takes the network's store away while Dana's mail is read, evs on hosted and her NAS on store, and brings it back: the
// phone's fresh read of a message fails with none of it, then answers what it answered before.
func loseUserMail7Store(ctx context.Context, t testing.TB, home *userMail7Home, app *userMail7App) int {
	t.Helper()
	messages, err := home.onPhone("INBOX")
	if err != nil || len(messages) == 0 {
		t.Fatalf("the phone's inbox before the fault: %d, %v", len(messages), err)
	}
	ref, err := sidecar.ParseMailMessageRef(messages[0].Id)
	if err != nil {
		t.Fatal(err)
	}
	repo := home.Phone.app.Core().EvsClient().Repo(messages[0].RepoId)
	read := func(limit time.Duration) (string, error) {
		readCtx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		var content bytes.Buffer
		_, err := repo.ReadHead(readCtx, &sidecar.EvsReadArgs{Path: sidecar.MailMessagePath(ref.Month, ref.Id), Fresh: true}, &content)
		return content.String(), err
	}
	before, err := read(userMail7AnswerLimit)
	if err != nil {
		t.Fatalf("read a message before the fault: %v", err)
	}
	if home.Nas != nil {
		home.Nas.Stop()
	} else if err := home.World.Stop(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	if content, err := read(10 * time.Second); err == nil || content != "" {
		t.Errorf("the phone read %d bytes of a message from a store that is off: %v", len(content), err)
	}
	if home.Nas != nil {
		home.Nas.Start(ctx, t)
		home.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
	} else if err := home.World.Start(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	userRecoveryWait(ctx, t, "the message once the store is back", func() (bool, error) {
		content, err := read(10 * time.Second)
		return err == nil && content == before, err
	})
	app.choose("INBOX")
	return 1
}

// The end of each MAIL-7 journey: on Community nothing of Dana's went to a server, no service holds a word of hers, and
// the shared close.
func finishUserMail7(ctx context.Context, t testing.TB, run *userVariantRun, home *userMail7Home) {
	t.Helper()
	community := run.Variant != userVariantHosted
	if community {
		if calls := append(home.Ingress.Calls("", "evs", ""), home.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("a Community network's mail went to the hosted services: %+v", calls)
		}
		if tip := home.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d", tip)
		}
	}
	home.Privacy.Check(ctx, t)
	phoneId := home.Phone.app.Core().Identity().SidecarId
	expected := &caseNetwork{
		network: home.Network, client: home.Phone.app.Core().ConfigFollower().Client(), community: community,
		deviceNames: map[sidecar.Id]string{phoneId: "phone", home.Laptop.Binding.SidecarId: "laptop"},
	}
	// the shared close knows the vault the phone makes by itself, wherever it lands among these
	mailRepos := []string{"key_register by phone", "repo_create(mailcfg) by phone", "repo_create(mailbox) by phone"}
	if community {
		expected.deviceNames[home.Nas.Binding.SidecarId] = "nas"
		expected.statements = append([]string{"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas"}, mailRepos...)
	} else {
		expected.deviceNames[home.Owner.Sidecar().Identity().SidecarId] = "first device"
		expected.statements = append([]string{"sidecar_admit by first device", "sidecar_admit by first device"}, mailRepos...)
		// the least a mailbox of a few short messages draws; what they weigh sealed is the store's own
		expected.draws = map[string]int64{sidecar.QuotaMeterEvs: 1}
	}
	if home.laptopIsMailboxAdmin(ctx, t, expected.client) {
		expected.statements = append(expected.statements, "repo_admin by laptop")
	}
	home.Closing.expect(expected)
	home.Closing.finish(ctx, t)
	run.Complete()
}

// Whether `ur mail enable` made the laptop an admin of the mailbox the phone made, so that no erasure waits for the
// phone (DESIGN 15.7): it does where the mailbox's key has reached the laptop by then.
func (self *userMail7Home) laptopIsMailboxAdmin(ctx context.Context, t testing.TB, client *sidecar.ConfigClient) bool {
	t.Helper()
	mail, err := self.Phone.app.Core().Mail()
	if err != nil {
		t.Fatal(err)
	}
	aliases, err := mail.Aliases(ctx)
	if err != nil {
		t.Fatalf("the phone lists Dana's addresses: %v", err)
	}
	for _, alias := range aliases {
		if alias.Address != self.Address {
			continue
		}
		for _, admin := range client.State().Repo(alias.MailboxRepoId).GetAdmins() {
			if bytes.Equal(admin.GetSidecarId(), self.Laptop.Binding.SidecarId.Bytes()) && sidecar.AclRepoAdminStands(admin) {
				return true
			}
		}
		return false
	}
	t.Fatalf("the phone lists no address of Dana's among %d", len(aliases))
	return false
}

// The guesses of MAIL-7's Also case, by what each may cost: a mail server that answers a guess at once would take a
// thousand in a second.
const userMail7GuessCount = 1000

// MAIL-7's Also case: a program beside Dana's mail app tries a thousand wrong passwords, over every connection the two
// mail services let it hold. Each guess but the first few waits half a minute, Dana's own app signs in at once all the
// while, and afterwards her password still opens her mail from the address that guessed.
func runUserMail7WrongPasswords(t *testing.T) {
	t.Helper()
	run := newUserVariantRun(t, "MAIL-7", userVariantHosted, userVariantStore)
	closing := newCaseClose(t, "MAIL-7", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		home := openUserMail7Home(t, run, closing, privacy)
		ctx, cancel := home.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		const subject = "Tide table"
		body := privacy.Canary("message Dana's mail app reads")
		home.send(ctx, t, subject, body)
		home.makeCredential(ctx, t)
		home.awaitMail(ctx, t, subject)

		// every guess begins alike, so one look finds any of them in a log
		guess := strings.Repeat("guessed-", 4)
		privacy.Capture.Forbid("a guessed password", []byte(guess))
		closing.currentCapture().Forbid("a guessed password", []byte(guess))
		login := sidecar.DefaultMailLocalCredentialSettings()
		// each service holds 64 sessions: the guesser takes most of both and leaves Dana hers
		const connectionCount = 60
		dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 66)}}
		var next, quick, refused atomic.Int64
		problems := make(chan error, 2*connectionCount)
		guessing := func(try func(password string) error) error {
			for {
				count := next.Add(1)
				if userMail7GuessCount < count {
					return nil
				}
				start := time.Now()
				if err := try(fmt.Sprintf("%s%d", guess, count)); err != nil {
					return err
				}
				refused.Add(1)
				if time.Since(start) < login.FailureDelayMax {
					quick.Add(1)
				}
			}
		}
		var guessers sync.WaitGroup
		for range connectionCount {
			guessers.Go(func() { problems <- guessUserMail7Imap(ctx, dialer, home.Imap, guessing) })
			guessers.Go(func() { problems <- guessUserMail7Submission(ctx, dialer, home.Submission, guessing) })
		}
		done := make(chan struct{})
		go func() {
			guessers.Wait()
			close(done)
		}()

		// Dana's own app signs in over and over while the guesses wait
		signIns := 0
		every := time.NewTicker(10 * time.Second)
		defer every.Stop()
		for guessesRun := true; guessesRun; {
			start := time.Now()
			apple := home.open(ctx, t, "Apple Mail", userMail7AppleTag)
			rows, _, _ := apple.rows("INBOX")
			if !slices.Equal(rows, []string{subject}) {
				t.Fatalf("Dana's app shows %q beside the guesses", rows)
			}
			apple.do("LOGOUT")
			if took := time.Since(start); login.FailureDelayMax <= took {
				t.Errorf("Dana's app waited %s for its mail beside the guesses", took)
			}
			signIns += 1
			select {
			case <-done:
				guessesRun = false
			case <-every.C:
			case <-ctx.Done():
				t.Fatalf("%d of %d guesses were answered: %v", refused.Load(), userMail7GuessCount, ctx.Err())
			}
		}
		close(problems)
		for problem := range problems {
			if problem != nil {
				t.Error(problem)
			}
		}
		if count := refused.Load(); count != userMail7GuessCount {
			t.Errorf("%d of %d guesses were refused", count, userMail7GuessCount)
		}
		// 1, 2, 4, 8 and 16 seconds, then half a minute each, whichever service took the guess
		if count := quick.Load(); 5 < count {
			t.Errorf("%d guesses were answered before their wait", count)
		}
		if signIns < 3 {
			t.Errorf("Dana's app signed in %d times beside the guesses", signIns)
		}

		// the address that guessed is not shut out: the right password opens at once and clears its count
		conn, err := dialer.DialContext(ctx, "tcp", home.Imap)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		start := time.Now()
		app := &userMail7App{t: t, name: "Apple Mail", conn: conn, reader: bufio.NewReader(conn), tag: userMail7AppleTag}
		if _, err := app.read(); err != nil {
			t.Fatal(err)
		}
		if status, err := app.signIn(home.Password); err != nil || !strings.HasPrefix(status, "OK") || login.FailureDelay < time.Since(start) {
			t.Errorf("the right password after the guesses: %q in %s: %v", status, time.Since(start), err)
		}
		app.choose("INBOX")
		read := strings.Join(app.do(`UID FETCH 1:* BODY.PEEK[TEXT]`), "")
		closing.Screens().Showed("Apple Mail", "message", read)
		closing.Screens().Says("Apple Mail", "message", body)
		closing.Screens().Reads("phone", "inbox", func(ctx context.Context) (string, error) {
			messages, err := home.onPhone("INBOX")
			if err != nil || len(messages) != 1 {
				return "", fmt.Errorf("the phone's inbox holds %d messages: %w", len(messages), err)
			}
			return messages[0].Subject, nil
		})
		closing.Screens().Says("phone", "inbox", subject)
		home.landed(map[string][]string{"INBOX": {subject}, "Sent": {subject}})
		if run.Chaos {
			run.AddFaults(loseUserMail7Store(ctx, t, home, app))
		}
		finishUserMail7(ctx, t, run, home)
	})
}

// One connection's guesses at IMAP, which keeps the connection after each refusal.
func guessUserMail7Imap(ctx context.Context, dialer *net.Dialer, address string, guessing func(try func(password string) error) error) error {
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	app := &userMail7App{name: "a guesser", conn: conn, reader: bufio.NewReader(conn), tag: userMail7ThunderbirdTag}
	if greeting, err := app.read(); err != nil || !strings.HasPrefix(greeting, "* OK ") {
		return fmt.Errorf("a guesser's connection was greeted %q: %w", greeting, err)
	}
	return guessing(func(password string) error {
		status, err := app.signIn(password)
		if err != nil || !strings.HasPrefix(status, "NO [AUTHENTICATIONFAILED]") {
			return fmt.Errorf("a guess at IMAP was answered %q: %w", status, err)
		}
		return nil
	})
}

// One connection's guesses at submission, which keeps the connection after each refusal as IMAP does.
func guessUserMail7Submission(ctx context.Context, dialer *net.Dialer, address string, guessing func(try func(password string) error) error) error {
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	client, err := smtp.NewClient(conn, "127.0.0.1")
	if err != nil {
		return err
	}
	if err := client.Hello("[192.0.2.66]"); err != nil {
		return err
	}
	return guessing(func(password string) error {
		// smtp.Client's own Auth leaves after a refusal, and a guesser does not
		pair := base64.StdEncoding.EncodeToString([]byte("\x00" + sidecar.MailLocalCredentialUser + "\x00" + password))
		id, err := client.Text.Cmd("AUTH PLAIN %s", pair)
		if err != nil {
			return err
		}
		client.Text.StartResponse(id)
		defer client.Text.EndResponse(id)
		if _, _, err := client.Text.ReadResponse(235); userMail7Code(err) != 535 {
			return fmt.Errorf("a guess at submission was not refused: %w", err)
		}
		return nil
	})
}

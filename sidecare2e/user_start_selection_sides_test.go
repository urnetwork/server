//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

// START-7's two networks side by side (INTEGRATION.md): what Cleo reads in each one in the app and through her harness,
// and that a key, a label, an address, a repo, a message, a found file or a record entry of one never shows in the
// other. The case itself is user_start_selection_test.go's.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// How START-7 waits.
type userStart7Settings struct {
	// How long one of the laptop's answers may take to show what the network already holds.
	ShowTimeout time.Duration
}

// The values the case runs with.
func defaultUserStart7Settings() *userStart7Settings {
	return &userStart7Settings{ShowTimeout: 45 * time.Second}
}

// One of Cleo's two networks as she meets it on the laptop.
type userStart7Side struct {
	settings *userStart7Settings
	name     string
	// another device of hers in it, which stands through the case
	reader *sidecart3.T3Device
	// the device that writes the notes there
	writer *sidecart3.T3Device
	// the laptop's own identity in it
	binding   *sidecar.SidecarIdentityBinding
	networkId server.Id
	repo      *sidecar.EvsRepo
	key       *sidecar.EvsRepoKey
	label     string
	domain    string
	// the folder on the laptop whose .ur names it
	project string
	// the note both of her networks have a file of that name for, as it now reads
	path string
	body string
	// her address there, and the one message sent to it
	address   string
	subject   string
	message   string
	messageId string
	mail      *sidecar.MailClient
	mailboxId sidecar.Id
	// what her harness notes in the record there, and the log that takes a note
	note string
	log  string
	// the desktop app paired to it
	app *sdk.Sidecar
}

// The one file of the network, by the name that says which network it is in.
func (self *userStart7Side) file() string {
	return self.folder() + "/" + self.path
}

// The repo's address for Git.
func (self *userStart7Side) folder() string {
	return (&sidecar.GitRemoteUrl{Network: self.label, RepoId: self.repo.RepoId()}).String()
}

// What only this network may show, by what it is.
func (self *userStart7Side) marks() map[string]string {
	marks := map[string]string{
		"name": self.domain, "folder": self.folder(), "address": self.address, "message": self.subject,
		"message's text": self.message, "note": strings.TrimSpace(self.body), "record entry": self.note,
	}
	for kind, id := range map[string]sidecar.Id{
		"network id": sidecar.Id(self.networkId), "repo id": self.repo.RepoId(), "mailbox id": self.mailboxId, "device id": self.binding.SidecarId,
	} {
		if id != (sidecar.Id{}) {
			// a tool may write an id either way
			marks[kind], marks[kind+" in hex"] = id.String(), sidecar.EvsKeyId(id)
		}
	}
	for kind, mark := range marks {
		if mark == "" {
			delete(marks, kind)
		}
	}
	return marks
}

// Finds each thing of the other network in what this one showed.
func (self *userStart7Side) requireOwn(t testing.TB, what string, shown string, other *userStart7Side) {
	t.Helper()
	for kind, mark := range other.marks() {
		if strings.Contains(shown, mark) {
			t.Errorf("%s in %s shows %s's %s", what, self.name, other.name, kind)
		}
	}
}

// The rules a network starts with, and that its members take and send mail at addresses of their own, which a network's
// own policy has to say before a device may make one.
func userStart7Policy(t testing.TB) string {
	t.Helper()
	const grants = `"grants": [`
	source := string(sidecar.AclImplicitPolicySource())
	if strings.Count(source, grants) != 1 {
		t.Fatalf("a network's first rules are written otherwise: %s", source)
	}
	return strings.Replace(source, grants, grants+strings.Join(defaultWorldSmokeMailSettings().AclGrants, ", ")+",", 1)
}

// Gives Cleo an address in each network before the laptop joins them. A shop writes to her own from outside, and Ana to
// the one at acme.
func openUserStart7Mail(ctx context.Context, t testing.TB, world *World, personalNetwork *WorldNetwork, team *WorldTeam, personal, work *userStart7Side) {
	t.Helper()
	settings := defaultWorldSmokeSettings()
	ana := team.WorldNetwork.Owner()
	if _, err := world.SaveAclPolicy(ctx, personalNetwork, personalNetwork.Owner(), userStart7Policy(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := team.SaveAclPolicy(ctx, ana, userStart7Policy(t)); err != nil {
		t.Fatal(err)
	}
	for _, networkId := range []server.Id{personalNetwork.NetworkId, team.NetworkId} {
		if err := worldAgeNetwork(ctx, networkId, settings.Mail.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
	}
	personal.subject, personal.message = "Your weekend boots are ready", "Collect the personalmarigold boots from the shop."
	settings.Mail.Alias, settings.Mail.Subject, settings.Mail.Body = "cleo-home", personal.subject, personal.message
	mailbox := worldSmokeMailInbound(t, world, settings, personalNetwork)
	personal.address, personal.mail, personal.mailboxId = mailbox.Address, mailbox.Mail, mailbox.MailboxId

	open := func(device *sidecart3.T3Device, name string) (*sidecar.MailClient, *sidecar.MailAddressLookup) {
		t.Helper()
		if _, err := world.InstallDeviceGate(ctx, device, sidecar.SidecarActionAliasCreate); err != nil {
			t.Fatal(err)
		}
		mail, err := world.StartMail(ctx, device, false, settings.Mail.Mail)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, device, mail, settings.Mail.Mail); err != nil {
			t.Fatal(err)
		}
		alias, err := mail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: name})
		if err != nil || alias == nil || !alias.Known {
			t.Fatalf("make %s's address at acme: %+v, %v", name, alias, err)
		}
		return mail, alias
	}
	anaMail, from := open(ana, "ana")
	cleoMail, to := open(work.reader, "cleo-desk")
	work.address, work.mail, work.mailboxId = to.Address, cleoMail, to.MailboxRepoId
	work.subject, work.message = "The planning review moves to Thursday", "Bring the workplacebasalt figures to the review."
	// Ana's laptop learns of the address and of the mailbox behind it from two logs, each at its own time
	known, cancel := context.WithTimeout(ctx, work.settings.ShowTimeout)
	defer cancel()
	if err := s5Wait(known, func() error {
		if !worldEvsAccess(ana, work.mailboxId).Rights.Has(sidecar.AclEvsDeposit) {
			return errors.New("she may not write to Cleo's mailbox yet")
		}
		return anaMail.CheckSubmitRecipient(known, work.address)
	}); err != nil {
		t.Fatalf("Ana's laptop learns Cleo's address: %v", err)
	}
	sent, err := anaMail.Send(ctx, &sidecar.MailSendArgs{From: from.Address, To: []string{work.address}, Subject: work.subject, Text: work.message})
	if err != nil || sent == nil || len(sent.Recipients) != 1 || sent.Recipients[0].Outcome != sidecar.MailSendDelivered {
		t.Fatalf("Ana writes to Cleo at acme: %+v, %v", sent, err)
	}
	if _, err := world.AwaitMailMessage(ctx, work.reader, cleoMail, work.subject, nil, settings.Mail.Mail); err != nil {
		t.Fatal(err)
	}
}

// Cleo opens the network in the app: her inbox, the message in it, her addresses, and the note, by its place and by its
// name.
func (self *userStart7Side) readApp(ctx context.Context, t testing.TB, closing *caseClose, other *userStart7Side) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, self.settings.ShowTimeout)
	defer cancel()
	inbox := self.app.GetMail().Inbox()
	list := ""
	if err := s5Wait(wait, func() error {
		answer, err := inbox.List(`{"folder":"inbox","limit":50}`)
		if err != nil {
			return err
		}
		page := struct {
			Ok       bool                        `json:"ok"`
			Code     string                      `json:"code"`
			Message  string                      `json:"message"`
			Messages []*sidecar.MailInboxMessage `json:"messages"`
		}{}
		if err := json.Unmarshal([]byte(answer), &page); err != nil {
			return err
		}
		if !page.Ok {
			return fmt.Errorf("the inbox answers %s: %s", page.Code, page.Message)
		}
		index := slices.IndexFunc(page.Messages, func(message *sidecar.MailInboxMessage) bool { return message.Subject == self.subject })
		if index < 0 {
			return fmt.Errorf("the inbox has %d messages and not %q", len(page.Messages), self.subject)
		}
		list, self.messageId = answer, page.Messages[index].Id
		return nil
	}); err != nil {
		t.Fatalf("the app's mail in %s: %v", self.name, err)
	}
	self.requireOwn(t, "the app's inbox", list, other)
	message, err := inbox.Read(self.messageId)
	if err != nil || !strings.Contains(message, self.message) {
		t.Errorf("the app does not open the message in %s: %s, %v", self.name, message, err)
	}
	self.requireOwn(t, "the app's message", message, other)
	device := "Cleo's app in " + self.name
	closing.Screens().Showed(device, "message", message)
	closing.Screens().Says(device, "message", self.message)

	addresses := []string{}
	aliases := self.app.GetMail().GetAliases()
	for i := range aliases.Len() {
		addresses = append(addresses, aliases.Get(i).Address)
	}
	if !slices.Contains(addresses, self.address) {
		t.Errorf("the app lists %v in %s, not %s", addresses, self.name, self.address)
	}
	self.requireOwn(t, "the app's addresses", strings.Join(addresses, "\n"), other)

	files := self.app.Files()
	request, err := json.Marshal(map[string]string{"path": self.file()})
	if err != nil {
		t.Fatal(err)
	}
	card, err := files.Card(string(request))
	cards := sidecar.FileCardResult{}
	if err != nil || json.Unmarshal([]byte(card), &cards) != nil || len(cards.Cards) != 1 || cards.Cards[0].Path != self.file() || cards.Cards[0].Name != self.path {
		t.Errorf("the app's card of %s in %s: %s, %v", self.file(), self.name, card, err)
	}
	self.requireOwn(t, "the app's file card", card, other)
	opened, err := files.Open(string(request))
	editor := sidecar.FileEditorResult{}
	if err != nil || json.Unmarshal([]byte(opened), &editor) != nil || strings.TrimSpace(editor.Text) != strings.TrimSpace(self.body) || editor.Path != self.file() {
		t.Errorf("the app opens %s in %s: %s, %v", self.file(), self.name, opened, err)
	}
	if editor.SessionId != "" {
		if err := files.Leave(editor.SessionId); err != nil {
			t.Errorf("the app closes the file in %s: %v", self.name, err)
		}
	}
	self.requireOwn(t, "the app's opened file", opened, other)
	closing.Screens().Showed(device, "note", opened)
	closing.Screens().Says(device, "note", strings.TrimSpace(self.body))
	query, err := json.Marshal(map[string]string{"query": self.path})
	if err != nil {
		t.Fatal(err)
	}
	found, err := files.Find(string(query))
	if err != nil || !strings.Contains(found, self.file()) {
		t.Errorf("the app looks for %s in %s and finds %s, %v", self.path, self.name, found, err)
	}
	self.requireOwn(t, "the app's found files", found, other)
}

// Asks the app for the other network's message and file by the names they go by there.
func (self *userStart7Side) requireShut(t testing.TB, other *userStart7Side) {
	t.Helper()
	message, err := self.app.GetMail().Inbox().Read(other.messageId)
	if err == nil {
		self.requireOwn(t, "the other network's message id, opened by the app", message, other)
		answer := struct {
			Ok bool `json:"ok"`
		}{}
		if json.Unmarshal([]byte(message), &answer) != nil || answer.Ok {
			t.Errorf("the app in %s opens %s's message: %s", self.name, other.name, message)
		}
	}
	request, err := json.Marshal(map[string]string{"path": other.file()})
	if err != nil {
		t.Fatal(err)
	}
	if card, err := self.app.Files().Card(string(request)); err == nil {
		self.requireOwn(t, "the other network's file name, asked of the app", card, other)
	}
	if opened, err := self.app.Files().Open(string(request)); err == nil {
		t.Errorf("the app in %s opens %s: %s", self.name, other.file(), opened)
	}
}

// Finds nothing of either network in the app that was paired to this one, once the laptop left it.
func (self *userStart7Side) requireGone(t testing.TB, other *userStart7Side) {
	t.Helper()
	require := func(what, shown string) {
		t.Helper()
		self.requireOwn(t, what+", after she left,", shown, other)
		for _, content := range []string{self.subject, self.message, strings.TrimSpace(self.body), self.file()} {
			if strings.Contains(shown, content) {
				t.Errorf("%s in %s still shows %q after she left", what, self.name, content)
			}
		}
	}
	inbox := self.app.GetMail().Inbox()
	for what, read := range map[string]func() (string, error){
		"the app's inbox":   func() (string, error) { return inbox.List(`{"folder":"inbox","limit":50}`) },
		"the app's message": func() (string, error) { return inbox.Read(self.messageId) },
	} {
		answer, err := read()
		if err != nil {
			continue
		}
		require(what, answer)
		result := struct {
			Ok bool `json:"ok"`
		}{}
		if json.Unmarshal([]byte(answer), &result) != nil || result.Ok {
			t.Errorf("%s in %s still answers after she left: %s", what, self.name, answer)
		}
	}
	if aliases := self.app.GetMail().GetAliases(); aliases.Len() != 0 {
		t.Errorf("the app still lists %d addresses of %s after she left", aliases.Len(), self.name)
	}
	request, err := json.Marshal(map[string]string{"path": self.file()})
	if err != nil {
		t.Fatal(err)
	}
	if opened, err := self.app.Files().Open(string(request)); err == nil {
		t.Errorf("the app still opens %s after she left: %s", self.file(), opened)
	}
	query, err := json.Marshal(map[string]string{"query": self.path})
	if err != nil {
		t.Fatal(err)
	}
	if found, err := self.app.Files().Find(string(query)); err == nil {
		require("the app's found files", found)
	}
}

// One tool of the harness in this network's folder, naming no network. Answers its data as the tool wrote it.
func (self *userStart7Side) tool(ctx context.Context, native *s5NativeUr, name string, arguments map[string]any) (string, error) {
	var data json.RawMessage
	refusal, err := callUserStartSelectionMcp(ctx, native, self.project, name, arguments, &data)
	if err != nil {
		return "", err
	}
	if refusal != nil {
		return "", &userStart7Refusal{tool: name, userStartSelectionMcpError: refusal}
	}
	return string(data), nil
}

// What a tool of the harness refused with.
type userStart7Refusal struct {
	tool string
	*userStartSelectionMcpError
}

// See error.
func (self *userStart7Refusal) Error() string {
	return fmt.Sprintf("%s refuses with %d: %s", self.tool, self.Code, self.Message)
}

// tool, asked again for as long as its refusal says it may be. A daemon that has just started refuses its harness until
// it holds its network's policy, whose file a vault host that has just started too answers late.
func (self *userStart7Side) startedTool(ctx context.Context, native *s5NativeUr, name string, arguments map[string]any) (answer string, err error) {
	wait, cancel := context.WithTimeout(ctx, self.settings.ShowTimeout)
	defer cancel()
	if waited := s5Wait(wait, func() error {
		answer, err = self.tool(wait, native, name, arguments)
		var refusal *userStart7Refusal
		var data mcp.McpErrorData
		if errors.As(err, &refusal) && json.Unmarshal(refusal.Data, &data) == nil && data.Retryable {
			return refusal
		}
		return nil
	}); waited != nil {
		return "", waited
	}
	return answer, err
}

// Asks the harness in this network's folder for its repos and addresses, each of which says which network it is in.
func (self *userStart7Side) readHarness(ctx context.Context, t testing.TB, native *s5NativeUr, other *userStart7Side) {
	t.Helper()
	for name, wanted := range map[string]string{"evs_repos": self.folder(), "mail_aliases": self.address} {
		answer, err := self.tool(ctx, native, name, map[string]any{})
		if err != nil || !strings.Contains(answer, wanted) {
			t.Errorf("the harness in %s's folder asks %s and misses %s: %s, %v", self.name, name, wanted, answer, err)
		}
		self.requireOwn(t, "the harness's "+name, answer, other)
	}
}

// Has the harness in this network's folder note something in the record.
func (self *userStart7Side) record(ctx context.Context, t testing.TB, native *s5NativeUr) {
	t.Helper()
	if answer, err := self.tool(ctx, native, "record_append", map[string]any{"kind": "note", "text": self.note}); err != nil {
		t.Errorf("the harness in %s's folder notes something in the record: %s, %v", self.name, answer, err)
	}
}

// Reads the record of this network through the harness, which has its own note and none of the other's.
func (self *userStart7Side) readRecord(ctx context.Context, t testing.TB, closing *caseClose, native *s5NativeUr, other *userStart7Side) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, self.settings.ShowTimeout)
	defer cancel()
	rows := ""
	if err := s5Wait(wait, func() error {
		answer, err := self.tool(wait, native, "record_query", map[string]any{"log": self.log, "kind": "note", "untrusted": "include"})
		if err != nil {
			return err
		}
		if rows = answer; !strings.Contains(rows, self.note) {
			return fmt.Errorf("the record's notes are %s", rows)
		}
		return nil
	}); err != nil {
		t.Errorf("the harness reads %s's record: %v", self.name, err)
		return
	}
	self.requireOwn(t, "the record", rows, other)
	device := "Cleo's harness in " + self.name
	closing.Screens().Showed(device, "record", rows)
	closing.Screens().Says(device, "record", self.note)
}

// What the network's devices signed and its members read: the head's files under their paths, the rows the verified log
// folds into, each of the log's entries, and each push that brought the note to its newest version. The entries are those
// that closing heard: a client lets the first ones go as its network saves its rules again (caseClose.followLog).
func (self *userStart7Side) signedTexts(ctx context.Context, t testing.TB, closing *caseClose) map[string][]byte {
	t.Helper()
	config := self.reader.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	state, head, _, err := config.ReadMemberView(ctx)
	if err != nil || state == nil || head == nil {
		t.Fatalf("read %s's head: %v", self.name, err)
	}
	files, err := head.ReadFiles()
	if err != nil {
		t.Fatalf("read the files of %s's head: %v", self.name, err)
	}
	texts := map[string][]byte{}
	for path, file := range files {
		texts["the head's "+path] = slices.Concat([]byte(path+"\n"), file)
	}
	if texts["the log's rows"], err = proto.Marshal(state.Rows()); err != nil {
		t.Fatal(err)
	}
	pin := config.Pin()
	closing.followLog(config)
	entries, err := closing.heardEntries(pin)
	if err != nil || uint64(len(entries)) != pin.GetVersion() {
		t.Fatalf("the case heard %d of the %d entries of %s's log: %v", len(entries), pin.GetVersion(), self.name, err)
	}
	for _, entry := range entries {
		texts[fmt.Sprintf("the log's entry %d", entry.N)] = entry.EntryBytes
	}
	repoId := self.repo.RepoId()
	note, err := self.repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: self.path, Fresh: true}, io.Discard)
	if err != nil {
		t.Fatalf("read the note of %s: %v", self.name, err)
	}
	pushes, err := self.repo.Client().Verifier().Walk(ctx, repoId, note.RefId, 0, sidecar.EvsChainStart(repoId, note.RefId), note.CommitVersion)
	if err != nil || len(pushes) == 0 {
		t.Fatalf("read the pushes of %s's repo: %d, %v", self.name, len(pushes), err)
	}
	for i, push := range pushes {
		texts[fmt.Sprintf("the repo's push %d", i+1)] = push.Statement.Bytes
	}
	return texts
}

// The keys and ids that signedTexts holds of a network, by what each is, in the forms a statement, a path or a text has
// them in.
func (self *userStart7Side) signedMarks(t testing.TB) map[string][][]byte {
	t.Helper()
	identityKeyHash := bridge.SigningKeyHash(self.binding.IdentityPublicKey)
	values := map[string][]byte{
		"network id": self.networkId.Bytes(), "repo id": self.repo.RepoId().Bytes(), "device id": self.binding.SidecarId.Bytes(),
		"key group": self.key.GroupId().Bytes(), "key commitment": self.key.Commitment(),
		"identity key": self.binding.IdentityPublicKey, "identity key's hash": identityKeyHash[:],
	}
	if self.address != "" {
		values["mailbox id"] = self.mailboxId.Bytes()
	}
	marks := map[string][][]byte{}
	for kind, value := range values {
		if len(value) == 0 {
			t.Fatalf("%s has no %s to look for", self.name, kind)
		}
		marks[kind] = [][]byte{value, []byte(hex.EncodeToString(value))}
		if len(value) == len(sidecar.Id{}) {
			marks[kind] = append(marks[kind], []byte(sidecar.Id(value).String()))
		}
	}
	return marks
}

// Finds no key, id, address or name of the other network in what this one's devices signed and its members read.
func (self *userStart7Side) checkLog(ctx context.Context, t testing.TB, closing *caseClose, other *userStart7Side) {
	t.Helper()
	texts := self.signedTexts(ctx, t, closing)
	holding := func(forms ...[]byte) []string {
		places := []string{}
		for where, text := range texts {
			if slices.ContainsFunc(forms, func(form []byte) bool { return bytes.Contains(text, form) }) {
				places = append(places, where)
			}
		}
		slices.Sort(places)
		return places
	}
	// a kind of mark that this network's own texts don't hold would be missed in them as the other's too
	for kind, forms := range self.signedMarks(t) {
		if len(holding(forms...)) == 0 {
			t.Errorf("%s holds its own %s in none of its %d texts, so this can't find the other's", self.name, kind, len(texts))
		}
	}
	for kind, forms := range other.signedMarks(t) {
		if places := holding(forms...); len(places) != 0 {
			t.Errorf("%s holds %s's %s in %q", self.name, other.name, kind, places)
		}
	}
	// These stand in their own network's texts neither, so nothing here shows that they would be found: a client key is signed
	// for a device that forwards alone, and requireUserStart7Apart tells the two apart; a name and an address are sealed, and
	// readHarness finds them where they are shown.
	for kind, mark := range map[string]string{"client key": string(other.binding.ClientPublicKey), "name": other.domain, "address": other.address} {
		if mark == "" {
			if kind != "address" {
				t.Fatalf("%s has no %s to look for", other.name, kind)
			}
			continue
		}
		if places := holding([]byte(mark), []byte(hex.EncodeToString([]byte(mark)))); len(places) != 0 {
			t.Errorf("%s holds %s's %s in %q", self.name, other.name, kind, places)
		}
	}
}

// Holds the close to the one message Cleo got in the network, and to what she was sent and noted staying sealed.
func (self *userStart7Side) atClose(closing *caseClose, world *World) {
	kind := "inbox message in " + self.name
	closing.Effects().Did(kind, self.subject)
	closing.Effects().Read(kind, func(ctx context.Context) ([]string, error) {
		page, err := self.mail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox, Limit: 10})
		if err != nil {
			return nil, err
		}
		subjects := []string{}
		for _, entry := range page.Entries {
			subjects = append(subjects, entry.Entry.GetSubject())
		}
		return subjects, nil
	})
	capture := world.T3().Net().Capture()
	closing.Plant(capture, "message in "+self.name, self.message)
	closing.Plant(capture, "record entry in "+self.name, self.note)
}

// START-7, also: Cleo's other work device removes the laptop from acme while the laptop's daemon is stopped, and acme
// writes on. The daemon comes back with one network removed: it says which and why, brings nothing of acme's, and works
// on in her own network.
func runUserStart7Removed(ctx context.Context, t testing.TB, closing *caseClose, native, profile *s5NativeUr, neutral string,
	personal, work *userStart7Side, cut func()) (awayBody, noteAfter string) {
	t.Helper()
	native.close()
	desk := work.reader.Sidecar()
	plan, err := desk.PreviewDeviceRevoke(ctx, work.binding.SidecarId, sidecar.DeviceRevokeLost, time.Time{}, 0)
	if err != nil {
		t.Fatalf("Cleo's work device previews the laptop's removal: %v", err)
	}
	if _, err := desk.RevokeDevicePlan(ctx, plan.PlanId, nil, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("Cleo's work device removes the laptop: %v", err)
	}
	// acme writes on with the key its devices make once the laptop is gone
	if _, err := worldKeysAwaitGeneration(ctx, work.writer, work.repo.RepoId(), work.key.Generation()+1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("acme's key after the laptop's removal: %v", err)
	}
	const away = "Acme's notes once the laptop was gone workplacefeldspar\n"
	writeUserStartSelectionRepo(ctx, t, work.repo, work.path, away)
	cut()

	restarted := startUserStartSelectionDaemon(ctx, t, profile)
	defer restarted.close()
	if err := restarted.waitReady(ctx); err != nil {
		t.Fatalf("start the laptop's daemon again: %v", err)
	}
	unlockUserStartSelectionKeyFile(ctx, t, restarted, neutral)
	wait, cancel := context.WithTimeout(ctx, work.settings.ShowTimeout)
	defer cancel()
	// one line for each network: its id, then its state and the reason
	line := func(screen string, side *userStart7Side) string {
		for each := range strings.Lines(screen) {
			if strings.HasPrefix(each, "network:") && strings.Contains(each, sidecar.Id(side.networkId).String()) {
				return strings.TrimSpace(each)
			}
		}
		return ""
	}
	// the laptop's client at acme went with it, so acme refuses it, and then shows it the signed statement that removed it
	const removed = "revoked (signed)"
	screen := ""
	if err := s5Wait(wait, func() error {
		networks, err := readUserStartSelectionNetworks(wait, restarted)
		if err != nil {
			return err
		}
		standing := slices.ContainsFunc(networks, func(entry userStartSelectionStatus) bool {
			return entry.NetworkId == personal.binding.NetworkId && entry.Config == string(sidecar.SidecarConfigFollowerStanding) && entry.ConfigPin != 0
		})
		// what ur status exits with is doctor's to explain; the screen is what counts here
		if screen, err = restarted.run(wait, "status"); !standing || !strings.Contains(line(screen, work), removed) {
			return fmt.Errorf("her own network standing %t, and ur status (%v):\n%s", standing, err, screen)
		}
		return nil
	}); err != nil {
		t.Errorf("the daemon does not say that acme removed the laptop: %v", err)
	}
	if own := line(screen, personal); strings.Contains(own, "unenrolled") {
		t.Errorf("ur status says of her own network %q", own)
	}
	closing.Screens().Showed("Cleo's laptop", "status", screen)
	closing.Screens().Says("Cleo's laptop", "status", removed)

	// in acme's folder the harness gets nothing the team wrote since, and changes nothing
	for name, arguments := range map[string]map[string]any{
		"evs_repos": {},
		"evs_read":  {"repo": work.repo.RepoId().String(), "path": work.path},
		"evs_write": {"repo": work.repo.RepoId().String(), "path": work.path, "content": "From the removed laptop\n", "base_version": 2},
	} {
		answer, err := work.tool(ctx, restarted, name, arguments)
		t.Logf("in acme's folder %s answers %s, %v", name, answer, err)
		if strings.Contains(answer, strings.TrimSpace(away)) {
			t.Errorf("the removed laptop's %s shows what acme wrote since: %s", name, answer)
		}
		if name == "evs_write" && err == nil {
			t.Errorf("the removed laptop still writes at acme: %s", answer)
		}
	}

	// her own network is whole: the old note, and a new one the laptop signs
	answer, err := personal.startedTool(ctx, restarted, "evs_read", map[string]any{"repo": personal.repo.RepoId().String(), "path": personal.path})
	if err != nil || !strings.Contains(answer, strings.TrimSpace(personal.body)) {
		t.Errorf("the harness in her own folder reads %s: %s, %v", personal.path, answer, err)
	}
	personal.requireOwn(t, "the harness's evs_read", answer, work)
	closing.Screens().Showed("Cleo's laptop", "personal note", answer)
	closing.Screens().Says("Cleo's laptop", "personal note", strings.TrimSpace(personal.body))
	const after = "Cleo's own notes after acme removed the laptop\n"
	writeUserStartSelectionRestartNote(ctx, t, restarted, personal.project, personal.repo, personal.binding, userStart7AfterPath, after)
	state := work.reader.Follower().Client()
	if err := state.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if row := state.State().SidecarRow(work.binding.SidecarId); row == nil || row.GetRevokedAt() == 0 {
		t.Errorf("the laptop still stands in acme: %+v", row)
	}
	if row := personal.reader.Follower().Client().State().SidecarRow(personal.binding.SidecarId); row == nil || row.GetRevokedAt() != 0 {
		t.Errorf("the laptop does not stand in her own network: %+v", row)
	}
	return away, after
}

// The laptop is another device in each network: neither an id nor a key of it is the same in both.
func requireUserStart7Apart(t testing.TB, personal, work *userStart7Side) {
	t.Helper()
	own, team := personal.binding, work.binding
	if own.SidecarId == team.SidecarId || own.ClientId == team.ClientId || bytes.Equal(own.IdentityPublicKey, team.IdentityPublicKey) ||
		bytes.Equal(own.ClientPublicKey, team.ClientPublicKey) {
		t.Error("the laptop shares an id or a key between her two networks")
	}
}

package mailcheck

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net/textproto"
	"slices"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
)

// Constant texts: a server's own words may name the mailbox.
var (
	errMailboxSignIn  = errors.New("the mailbox refuses the sign-in")
	errMailboxConnect = errors.New("the mail server can't be reached")
	errMailboxRead    = errors.New("the mailbox can't be read")
	errMailboxDelete  = errors.New("old test mail can't be deleted")
)

// What a provider made of one message.
type landing struct {
	// The topmost Authentication-Results on one line, the provider's own; "" where the message has none.
	results string
	// It lay in the spam folder.
	spam bool
}

// The test mailboxes. A message is looked for by its Message-ID alone, in the inbox and the spam folder.
type mailboxes interface {
	// What became of messageIds at provider, by Message-ID; one that hasn't arrived is missing. An error may come with
	// what was found before it.
	Read(ctx context.Context, provider string, messageIds []string) (map[string]*landing, error)
	// Deletes messageIds at provider, and tells which are gone or were never there.
	Delete(ctx context.Context, provider string, messageIds []string) (gone []string, err error)
}

// The mailboxes over IMAP with TLS.
type imapMailboxes struct {
	settings *Settings
	outlook  *outlookSignIn
}

func newImapMailboxes(settings *Settings, outlook *outlookSignIn) *imapMailboxes {
	return &imapMailboxes{settings: settings, outlook: outlook}
}

// A signed-in connection to provider's mailbox, which done ends. Nothing is sent before TLS stands.
func (self *imapMailboxes) open(ctx context.Context, provider string) (client *imapclient.Client, done func(), err error) {
	mailbox := self.settings.Mailboxes[provider]
	ctx, cancel := context.WithTimeout(ctx, self.settings.MailboxTimeout)
	conn, err := (&tls.Dialer{Config: self.settings.Tls}).DialContext(ctx, "tcp", mailbox.Server)
	if err != nil {
		cancel()
		return nil, nil, errMailboxConnect
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	client = imapclient.New(conn, nil)
	done = func() {
		stop()
		client.Close()
		cancel()
	}
	if err := self.signIn(ctx, client, provider, mailbox); err != nil {
		done()
		return nil, nil, err
	}
	return client, done, nil
}

func (self *imapMailboxes) signIn(ctx context.Context, client *imapclient.Client, provider string, mailbox *Mailbox) error {
	if provider != Outlook {
		return signInError(client.Login(mailbox.Address, mailbox.AppPassword).Wait())
	}
	token, err := self.outlook.AccessToken(ctx)
	if err != nil {
		return err
	}
	err = signInError(client.Authenticate(&xoauth2Client{address: mailbox.Address, token: token}))
	if errors.Is(err, errMailboxSignIn) {
		self.outlook.forget()
	}
	return err
}

// err of a sign-in, as errMailboxSignIn where the server refused it.
func signInError(err error) error {
	if err == nil {
		return nil
	}
	var refusal *imap.Error
	if errors.As(err, &refusal) && refusal.Type == imap.StatusResponseTypeNo &&
		!slices.Contains([]imap.ResponseCode{imap.ResponseCodeUnavailable, imap.ResponseCodeInUse, imap.ResponseCodeLimit, imap.ResponseCodeServerBug}, refusal.Code) {
		return errMailboxSignIn
	}
	return errMailboxConnect
}

// The spam folder's and the trash's names: those the server marks, else the provider's usual ones.
func (self *imapMailboxes) folders(client *imapclient.Client, provider string) (spam string, trash string) {
	mailbox := self.settings.Mailboxes[provider]
	spam, trash = mailbox.SpamFolder, mailbox.TrashFolder
	options := &imap.ListOptions{}
	if caps := client.Caps(); caps.Has(imap.CapSpecialUse) && caps.Has(imap.CapListExtended) {
		options.ReturnSpecialUse = true
	}
	folders, err := client.List("", "*", options).Collect()
	if err != nil {
		return spam, trash
	}
	for _, folder := range folders {
		if slices.Contains(folder.Attrs, imap.MailboxAttrJunk) {
			spam = folder.Mailbox
		}
		if slices.Contains(folder.Attrs, imap.MailboxAttrTrash) {
			trash = folder.Mailbox
		}
	}
	return spam, trash
}

// The two fields that are read, in textproto's spelling.
const (
	messageIdField   = "Message-Id"
	authResultsField = "Authentication-Results"
)

// Nothing else of a message is ever fetched.
var deliveryFields = &imap.FetchItemBodySection{
	Specifier: imap.PartSpecifierHeader, HeaderFields: []string{messageIdField, authResultsField}, Peek: true,
}

// The messages in the open folder whose Message-ID is messageId itself, with the topmost Authentication-Results of the
// first. A search matches parts of a field, so each hit's own field decides.
func findMessage(client *imapclient.Client, messageId string) (uids []imap.UID, results string, err error) {
	found, err := client.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: "<" + messageId + ">"}}}, nil).Wait()
	if err != nil {
		return nil, "", errMailboxRead
	}
	candidates := found.AllUIDs()
	if len(candidates) == 0 {
		return nil, "", nil
	}
	messages, err := client.Fetch(imap.UIDSetNum(candidates...), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{deliveryFields}}).Collect()
	if err != nil {
		return nil, "", errMailboxRead
	}
	for _, message := range messages {
		for _, section := range message.BodySection {
			// one field on several lines comes back as one line, in the message's order
			header, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(append(bytes.TrimRight(section.Bytes, "\r\n"), "\r\n\r\n"...)))).ReadMIMEHeader()
			if err != nil || len(header[messageIdField]) != 1 || header[messageIdField][0] != "<"+messageId+">" {
				continue
			}
			if fields := header[authResultsField]; len(uids) == 0 && 0 < len(fields) {
				results = fields[0]
			}
			uids = append(uids, message.UID)
		}
	}
	return uids, results, nil
}

func (self *imapMailboxes) Read(ctx context.Context, provider string, messageIds []string) (map[string]*landing, error) {
	client, done, err := self.open(ctx, provider)
	if err != nil {
		return nil, err
	}
	defer done()
	spam, _ := self.folders(client, provider)
	landings := map[string]*landing{}
	for _, folder := range []string{"INBOX", spam} {
		if len(landings) == len(messageIds) {
			break
		}
		// read only, so nothing is even marked as seen
		if _, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
			return landings, errMailboxRead
		}
		for _, messageId := range messageIds {
			if landings[messageId] != nil {
				continue
			}
			uids, results, err := findMessage(client, messageId)
			if err != nil {
				return landings, err
			}
			if 0 < len(uids) {
				landings[messageId] = &landing{results: results, spam: folder == spam}
			}
		}
	}
	return landings, nil
}

func (self *imapMailboxes) Delete(ctx context.Context, provider string, messageIds []string) (gone []string, err error) {
	client, done, err := self.open(ctx, provider)
	if err != nil {
		return nil, err
	}
	defer done()
	spam, trash := self.folders(client, provider)
	folders := []string{"INBOX", spam}
	// Gmail keeps a message that is expunged from a folder in All Mail: only one that is expunged from the trash is gone
	gmail := provider == Gmail
	if gmail {
		folders = append(folders, trash)
	}
	for _, folder := range folders {
		if _, err := client.Select(folder, nil).Wait(); err != nil {
			return nil, errMailboxDelete
		}
		uids := []imap.UID{}
		for _, messageId := range messageIds {
			found, _, err := findMessage(client, messageId)
			if err != nil {
				return nil, err
			}
			uids = append(uids, found...)
		}
		if len(uids) == 0 {
			continue
		}
		if gmail && folder != trash {
			if !client.Caps().Has(imap.CapMove) {
				return nil, errMailboxDelete
			}
			if _, err := client.Move(imap.UIDSetNum(uids...), trash).Wait(); err != nil {
				return nil, errMailboxDelete
			}
			continue
		}
		if err := expungeMessages(client, uids); err != nil {
			return nil, err
		}
	}
	return messageIds, nil
}

// Deletes uids of the open folder and nothing else. Without UIDPLUS an EXPUNGE takes every message that somebody marked
// deleted, so it's left alone where one other is.
func expungeMessages(client *imapclient.Client, uids []imap.UID) error {
	set := imap.UIDSetNum(uids...)
	if err := client.Store(set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		return errMailboxDelete
	}
	expunge := func() *imapclient.ExpungeCommand { return client.UIDExpunge(set) }
	if !client.Caps().Has(imap.CapUIDPlus) {
		marked, err := client.UIDSearch(&imap.SearchCriteria{Flag: []imap.Flag{imap.FlagDeleted}}, nil).Wait()
		if err != nil || slices.ContainsFunc(marked.AllUIDs(), func(uid imap.UID) bool { return !slices.Contains(uids, uid) }) {
			return errMailboxDelete
		}
		expunge = client.Expunge
	}
	if err := expunge().Close(); err != nil {
		return errMailboxDelete
	}
	return nil
}

// Outlook.com's sign-in with an OAuth 2 access token.
type xoauth2Client struct {
	address string
	token   string
}

var _ sasl.Client = (*xoauth2Client)(nil)

func (self *xoauth2Client) Start() (string, []byte, error) {
	return "XOAUTH2", []byte("user=" + self.address + "\x01auth=Bearer " + self.token + "\x01\x01"), nil
}

// A challenge tells why the token was refused. The empty answer to it makes the server end the attempt.
func (self *xoauth2Client) Next([]byte) ([]byte, error) {
	return []byte{}, nil
}

// Whether messageId is one of the test network's, as each that this program sent is.
func isTestMessageId(messageId string, domain string) bool {
	id, at, ok := strings.Cut(messageId, "@")
	return ok && at == domain && len(id) == 26
}

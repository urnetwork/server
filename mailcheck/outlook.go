package mailcheck

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

// Outlook.com takes no password over IMAP: `mailcheck login outlook` signs in once with a code on Microsoft's own page
// (RFC 8628), and the program keeps what renews that in its private folder.
type outlookSignIn struct {
	settings *Settings
	client   *http.Client

	stateLock sync.Mutex
	access    *oauth2.Token
}

// Constant texts: Microsoft's answers may name the account.
var (
	errOutlookNoSignIn = errors.New("Outlook.com's test mailbox isn't signed in: run mailcheck login outlook")
	errOutlookAgain    = errors.New("Outlook.com's sign-in has ended: run mailcheck login outlook again")
	errOutlookAnswer   = errors.New("Microsoft's sign-in can't be reached or gives no answer that reads")
	errOutlookDeclined = errors.New("the sign-in was declined or its code ran out: run mailcheck login outlook again")
	errOutlookClient   = errors.New("Microsoft refuses the app: check outlook_client_id in mail_auth.yml, and that the app allows personal accounts and public client flows")
)

// Reading this mailbox, and staying signed in.
var outlookScopes = []string{"https://outlook.office.com/IMAP.AccessAsUser.All", "offline_access"}

func newOutlookSignIn(settings *Settings) *outlookSignIn {
	return &outlookSignIn{settings: settings, client: &http.Client{
		Timeout: settings.TokenTimeout,
		// a code or a token follows no redirect
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (self *outlookSignIn) config() *oauth2.Config {
	return &oauth2.Config{
		ClientID: self.settings.OutlookClientId,
		Endpoint: oauth2.Endpoint{
			DeviceAuthURL: self.settings.OutlookDeviceUrl, TokenURL: self.settings.OutlookTokenUrl, AuthStyle: oauth2.AuthStyleInParams,
		},
		Scopes: outlookScopes,
	}
}

// outlook.json in the state folder.
type outlookFile struct {
	RefreshToken string `json:"refresh_token"`
}

func (self *outlookSignIn) path() string {
	return filepath.Join(self.settings.StateFolder, "outlook.json")
}

func (self *outlookSignIn) save(token *oauth2.Token) error {
	data, err := json.Marshal(&outlookFile{RefreshToken: token.RefreshToken})
	if err != nil {
		return err
	}
	return writePrivateFile(self.path(), data)
}

// Whether a sign-in is kept.
func (self *outlookSignIn) SignedIn() bool {
	_, err := self.refreshToken()
	return err == nil
}

func (self *outlookSignIn) refreshToken() (string, error) {
	data, err := os.ReadFile(self.path())
	if errors.Is(err, fs.ErrNotExist) {
		return "", errOutlookNoSignIn
	}
	file := &outlookFile{}
	if err != nil || json.Unmarshal(data, file) != nil || file.RefreshToken == "" {
		return "", errOutlookAgain
	}
	return file.RefreshToken, nil
}

// A token for IMAP that holds for some minutes. The file is read at each renewal, so a new `mailcheck login outlook`
// counts at once.
func (self *outlookSignIn) AccessToken(ctx context.Context) (string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.access != nil && self.access.Valid() && time.Until(self.access.Expiry) > self.settings.MailboxTimeout {
		return self.access.AccessToken, nil
	}
	kept, err := self.refreshToken()
	if err != nil {
		return "", err
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, self.client)
	token, err := self.config().TokenSource(ctx, &oauth2.Token{RefreshToken: kept}).Token()
	if err != nil {
		return "", outlookError(err)
	}
	if token.RefreshToken != "" && token.RefreshToken != kept {
		if err := self.save(token); err != nil {
			return "", err
		}
	}
	self.access = token
	return token.AccessToken, nil
}

// Forgets the access token, which the mailbox refused.
func (self *outlookSignIn) forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.access = nil
}

// Signs in once: tells the person where to type which code, waits until they did, and keeps the sign-in.
func (self *outlookSignIn) Login(ctx context.Context, out io.Writer, tell func(out io.Writer, page string, code string)) error {
	if err := privateFolder(self.settings.StateFolder); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, self.client)
	device, err := self.config().DeviceAuth(ctx)
	if err != nil {
		return outlookError(err)
	}
	if device.UserCode == "" || device.VerificationURI == "" {
		return errOutlookAnswer
	}
	tell(out, device.VerificationURI, device.UserCode)
	token, err := self.config().DeviceAccessToken(ctx, device)
	if err != nil {
		if ctx.Err() == nil && !device.Expiry.IsZero() && device.Expiry.Before(time.Now()) {
			return errOutlookDeclined
		}
		return outlookError(err)
	}
	if token.RefreshToken == "" {
		return errOutlookAnswer
	}
	self.forget()
	return self.save(token)
}

func outlookError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var refusal *oauth2.RetrieveError
	if !errors.As(err, &refusal) {
		return errOutlookAnswer
	}
	switch refusal.ErrorCode {
	case "invalid_grant", "interaction_required", "consent_required":
		return errOutlookAgain
	case "authorization_declined", "access_denied", "expired_token", "bad_verification_code":
		return errOutlookDeclined
	case "invalid_client", "unauthorized_client", "invalid_request", "invalid_scope":
		return errOutlookClient
	}
	return errOutlookAnswer
}

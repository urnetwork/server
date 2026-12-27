package controller

// POST /auth/terminal-sign-in: the person's own sign-in for one command of `ur`
// (sidecar's cli/person_sign_in_page.go), whichever way they sign in. A terminal
// can't show Google's, Apple's, Microsoft's or X's page, nor ask a wallet, so
// the person signs in on the consent page, in a browser of the same computer or
// of any other device, and lets the terminal in there.
//
//	caller   `ur`'s one-command admin token for this one command and scope
//	         alone (oauth/urcli_sign_in.go), which the person allowed on the
//	         consent page no more than minutes ago, signed in anew there and
//	         shown the code that their terminal shows. The token is bound to
//	         that terminal's key and spent here, once
//	asks     how many minutes, which the consent page shows, at most
//	         TerminalSignInSettings.MaxDuration
//	answers  a sign-in to the network that the person was signed in to, which
//	         ends when they said (session/terminal_sign_in.go): never renewed,
//	         and no client, code or further consent comes from it
//	refused  a token that was used, a person who may not sign in to the network
//	         any more or was signed out since they allowed it, and a team that takes its IdP alone where the consent
//	         didn't come through it
//	log      nothing: the session is listed among the person's own until `ur`
//	         ends it with the command, and what it does is logged as theirs
//
// The answer holds a credential: it is never stored, printed or logged here, so
// an answer that is lost is asked for with a new consent.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Why a terminal's sign-in was refused.
const (
	// the consent was used already, and its answer is given once
	TerminalSignInErrorUsed = "used"
	// the person has no sign-in to the network any more
	TerminalSignInErrorNoAccess = "no_access"
	// their password was reset, or they signed out everywhere, after they signed
	// in to allow it
	TerminalSignInErrorSignedOut = "signed_out"
	// the team takes its IdP's sign-in alone
	TerminalSignInErrorSsoRequired = "team_sso_required"
)

const (
	terminalSignInRefusedMessage   = "Only ur asks for this, once you allowed it."
	terminalSignInUsedMessage      = "This was used already. Please run the command again."
	terminalSignInNoAccessMessage  = "You can't sign in to this network any more."
	terminalSignInSignedOutMessage = "You were signed out after you allowed this. Please run the command again."
)

// Tunables of a terminal's sign-in.
type TerminalSignInSettings struct {
	// The longest one lasts: an hour, an admin token's life. `ur` asks for 15
	// minutes.
	MaxDuration time.Duration
}

func DefaultTerminalSignInSettings() *TerminalSignInSettings {
	return &TerminalSignInSettings{
		MaxDuration: time.Hour,
	}
}

// How long the sign-in lasts, the command's whole body, which the consent page
// shows.
type TerminalSignInArgs struct {
	Minutes int `json:"minutes"`
}

func (self *TerminalSignInArgs) duration(settings *TerminalSignInSettings) (time.Duration, error) {
	most := int(settings.MaxDuration / time.Minute)
	if self.Minutes < 1 || most < self.Minutes {
		return 0, fmt.Errorf("a terminal's sign-in lasts from 1 to %d minutes", most)
	}
	return time.Duration(self.Minutes) * time.Minute, nil
}

type TerminalSignInError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type TerminalSignInResult struct {
	// a secret
	ByJwt       string     `json:"by_jwt,omitempty"`
	NetworkId   *server.Id `json:"network_id,omitempty"`
	NetworkName string     `json:"network_name,omitempty"`
	// when it ends
	EndTime *time.Time           `json:"end_time,omitempty"`
	Error   *TerminalSignInError `json:"error,omitempty"`
}

// Never the credential, for a log line that formats the answer.
func (self *TerminalSignInResult) String() string {
	if self.Error != nil {
		return fmt.Sprintf("terminal sign-in refused: %s", self.Error.Code)
	}
	return "terminal sign-in"
}

// As String, for %#v.
func (self *TerminalSignInResult) GoString() string {
	return self.String()
}

func init() {
	session.RegisterAdminCommandRouteWithBodyCheck(http.MethodPost, "/auth/terminal-sign-in", checkTerminalSignInCommand)
}

// The command says how long, and nothing else that the consent page would show
// beside it.
func checkTerminalSignInCommand(body []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	args := &TerminalSignInArgs{}
	if err := decoder.Decode(args); err != nil || decoder.More() {
		return errors.New("a terminal's sign-in names its minutes")
	}
	_, err := args.duration(DefaultTerminalSignInSettings())
	return err
}

// POST /auth/terminal-sign-in (see the file header).
func TerminalSignIn(args *TerminalSignInArgs, clientSession *session.ClientSession) (*TerminalSignInResult, error) {
	adminCommand := clientSession.AdminCommand
	if adminCommand == nil || clientSession.ByJwt == nil || clientSession.ByJwt.ClientId != nil || adminCommand.SignInTime.IsZero() {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, terminalSignInRefusedMessage)
	}
	viaIdp := slices.Equal(adminCommand.Scopes, []string{model.AdminTokenScopeSignInTeam})
	if !viaIdp && !slices.Equal(adminCommand.Scopes, []string{model.AdminTokenScopeSignIn}) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, terminalSignInRefusedMessage)
	}
	duration, err := args.duration(DefaultTerminalSignInSettings())
	if err != nil {
		return nil, fmt.Errorf("%d %s", http.StatusBadRequest, err)
	}
	refuse := func(code string, message string) (*TerminalSignInResult, error) {
		return &TerminalSignInResult{Error: &TerminalSignInError{Code: code, Message: message}}, nil
	}
	now := server.NowUtc()
	// spent before anything is made: whoever repeats the request gets nothing
	first, err := model.SpendTerminalSignIn(clientSession.Ctx, adminCommand, now)
	if err != nil {
		return nil, err
	}
	if !first {
		return refuse(TerminalSignInErrorUsed, terminalSignInUsedMessage)
	}
	end := now.Add(duration).Truncate(time.Second)
	signed, signIn, err := model.MintTerminalSignIn(clientSession.Ctx, clientSession.ByJwt.UserId, clientSession.ByJwt.NetworkId, viaIdp, adminCommand.SignInTime, end)
	if errors.Is(err, model.ErrNetworkSsoRequired) {
		return refuse(TerminalSignInErrorSsoRequired, model.ErrNetworkSsoRequired.Error())
	}
	if errors.Is(err, session.ErrByJwtInactive) {
		return refuse(TerminalSignInErrorSignedOut, terminalSignInSignedOutMessage)
	}
	if err != nil {
		return nil, err
	}
	if signIn == nil {
		return refuse(TerminalSignInErrorNoAccess, terminalSignInNoAccessMessage)
	}
	networkId := signIn.NetworkId
	return &TerminalSignInResult{ByJwt: signed, NetworkId: &networkId, NetworkName: signIn.NetworkName, EndTime: &end}, nil
}

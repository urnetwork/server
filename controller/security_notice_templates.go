package controller

// The security notices (model/security_notice_model.go, owner decision
// 2026-10-29): the payout wallet notice, the sign-in method notice, the API key
// notice, the auth key notice and the network authority notice, owed by the
// model in the transaction of the change and delivered by the account message
// outbox. They are email only: none is in smsTemplateNames, and the model owes
// them to email addresses only. The password-changed notice is
// AuthPasswordSetTemplate.
//
// The notices about a network, the payout wallet, API key, auth key and
// network authority notices, reach a team's Owners and Admins, or its Owners
// and Billing admins, at their own sign-in addresses (QD-1215, QD-1217), so
// each names the network it is about (QD-1216): "your URnetwork network
// <name>". The delivery reads the name of the outbox row's network as it
// stands then (nameAccountMessageNetwork), so a renamed network's pending
// notice shows its current name and the outbox stores nothing new. The sign-in
// method and password notices are about a person's own account, and name none.
// §21.8's abuse action notice (abuse_action_controller.go), which reaches a
// team's Owners and Admins too, names its network by the same naming
// (QD-1225).

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The line every security notice carries, word for word.
const securityNoticeContactLine = "If you didn't make this change, contact security@ur.io right away."

// Where a reader reviews what changed, as the templates link it.
const (
	securityNoticePayoutWalletsUrl = "https://ur.io/app/account/earnings"
	securityNoticeSignInMethodsUrl = "https://ur.io/app/account/profile"
	securityNoticeOtherSessionsUrl = "https://ur.io/app/account/sessions"
	// the ur.io app's API keys screen, where the owner sees and deletes them
	// (owner decision 2026-10-29); the notice ships once the screen is live
	securityNoticeApiKeysUrl = "https://ur.io/app/account/api-keys"
)

const (
	securityNoticeTimeLayout        = "January 2, 2006, 15:04:05 UTC"
	securityNoticeNoWallet          = "None"
	securityNoticeUnknownWalletName = "Payout wallet"
)

// The network a notice is about, named at delivery: a security notice's
// (QD-1216) and the abuse action notice's (QD-1225). The name is never stored
// with the notice: the field is unexported, so the outbox's json neither holds
// nor reads it.
type securityNoticeNetwork struct {
	// as the notice shows it; "" until named, and for a network that is gone
	networkName string
}

// Names the network, as it stands at delivery.
func (self *securityNoticeNetwork) nameNetwork(networkName string) {
	self.networkName = securityNoticeNetworkName(networkName)
}

// The network as the notice names it, "your URnetwork network <name>", or
// "your URnetwork network" when it has no name to show.
func (self *securityNoticeNetwork) Network() string {
	if self.networkName == "" {
		return "your URnetwork network"
	}
	return "your URnetwork network " + self.networkName
}

// A network's name as a notice shows it, on one line in reading order, as an
// API key's name is (model.SecurityNoticeApiKeyName): control and format
// characters (line breaks, tabs, direction overrides, zero-width marks) count
// as space, each run of space is one space, and the ends are trimmed. So no
// name breaks the subject's one line or reorders the words around it. A name
// ValidateNetworkName passes shows as it is. The column bounds its length.
func securityNoticeNetworkName(networkName string) string {
	builder := strings.Builder{}
	pendingSpace := false
	for _, r := range networkName {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			pendingSpace = true
			continue
		}
		if pendingSpace && 0 < builder.Len() {
			builder.WriteRune(' ')
		}
		pendingSpace = false
		builder.WriteRune(r)
	}
	return builder.String()
}

// A template that names the network its outbox row is about.
type accountMessageNetworkNamer interface {
	nameNetwork(networkName string)
}

// Names the row's network in a template that names one, reading the network's
// name as it stands: a security notice's (QD-1216) or the abuse action
// notice's (QD-1225), and a billing or payout mail's, which also reads whether
// the network is a Team (QD-1223,
// team_billing_mail_copy.go). A Team is a network with a network_team row,
// which only team-create writes, so in a binary that does not link MG6, which
// has no Teams, a billing mail reads nothing and goes out as a personal
// network's, as it always did. A template that names none, or a row without a
// network, reads nothing. A network that is gone leaves the template unnamed,
// so its notice still goes out, a billing mail's as a personal network's did.
// A failed read returns its error, and the delivery tries the message again
// after its backoff rather than send it without the name, or a Team's mail as
// a personal network's.
func nameAccountMessageNetwork(ctx context.Context, networkId *server.Id, template Template) error {
	namer, names := template.(accountMessageNetworkNamer)
	billingNamer, billingNames := template.(accountMessageBillingNamer)
	readTeam := billingNames && server.SidecarMg6Linked()
	if !(names || readTeam) || networkId == nil {
		return nil
	}
	networkName := ""
	team := false
	var readErr error
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			if readTeam {
				result, err := conn.Query(
					ctx,
					`
						SELECT
							network.network_name,
							EXISTS (SELECT 1 FROM network_team WHERE network_team.network_id = network.network_id)
						FROM network
						WHERE network.network_id = $1
					`,
					*networkId,
				)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						server.Raise(result.Scan(&networkName, &team))
					}
				})
				return
			}
			result, err := conn.Query(
				ctx,
				`SELECT network_name FROM network WHERE network_id = $1`,
				*networkId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&networkName))
				}
			})
		})
	}, func(err error) {
		readErr = err
	})
	if readErr != nil {
		return fmt.Errorf("the network's name was not read: %w", readErr)
	}
	if names {
		namer.nameNetwork(networkName)
	}
	if readTeam {
		billingNamer.nameBillingMailNetwork(networkName, team)
	}
	return nil
}

// The line for changes made between the listed ones and not listed, or "".
func securityNoticeMoreChanges(moreCount int) string {
	switch {
	case moreCount <= 0:
		return ""
	case moreCount == 1:
		return "1 more change was made between these and is not listed. The last change listed is the latest."
	default:
		return strconv.Itoa(moreCount) + " more changes were made between these and are not listed. The last change listed is the latest."
	}
}

// The time of a change as a notice shows it, in UTC.
func securityNoticeTime(changeTime time.Time) string {
	if changeTime.IsZero() {
		return ""
	}
	return changeTime.UTC().Format(securityNoticeTimeLayout)
}

// How a change was made, as a notice says it, or "" when unknown.
func securityNoticeVia(via string) string {
	switch via {
	case model.SecurityNoticeViaAndroid:
		return "The URnetwork app for Android"
	case model.SecurityNoticeViaIos:
		return "The URnetwork app for iOS"
	case model.SecurityNoticeViaMacos:
		return "The URnetwork app for macOS"
	case model.SecurityNoticeViaWindows:
		return "The URnetwork app for Windows"
	case model.SecurityNoticeViaLinux:
		return "The URnetwork app for Linux"
	case model.SecurityNoticeViaCli:
		return "The URnetwork command-line tool"
	case model.SecurityNoticeViaWeb:
		return "The ur.io website"
	case model.SecurityNoticeViaApiKey:
		return "An API key"
	default:
		return ""
	}
}

// How a payout wallet change was made, as its notice says it: what it was made
// with, then whether the network's sign-in made it or one device's token did,
// which the server knows from the credential. "" when neither is known.
func securityNoticeMadeWith(via string, credential string) string {
	madeWith := securityNoticeVia(via)
	switch credential {
	case session.RequestCredentialSignIn:
		if madeWith == "" {
			return "A sign-in to your account"
		}
		return madeWith + ", signed in to your account"
	case session.RequestCredentialDevice:
		if madeWith == "" {
			return "One of your devices (no sign-in)"
		}
		return madeWith + ", by one of your devices (no sign-in)"
	default:
		// an API key names itself in via; a change listed before the
		// credential was kept has none
		return madeWith
	}
}

// A chain as a notice names it.
func securityNoticeChainName(chain string) string {
	switch strings.ToUpper(chain) {
	case "SOL":
		return "Solana"
	case "MATIC":
		return "Polygon"
	case "TAO":
		return "Bittensor"
	case "ETH":
		return "Ethereum"
	default:
		return chain
	}
}

// A masked wallet with its chain ("Solana 9WzD…AWWM"), or "None".
func securityNoticeWallet(chain string, wallet string) string {
	if wallet == "" {
		return securityNoticeNoWallet
	}
	if name := securityNoticeChainName(chain); name != "" {
		return name + " " + wallet
	}
	return wallet
}

// Where payouts go, as a notice names it.
func securityNoticeDestinationName(destination string) string {
	switch destination {
	case model.SecurityWalletDestinationUsdc:
		return "USDC payout wallet"
	case model.SecurityWalletDestinationSubnetNetwork:
		return "Bittensor wallet for your network's subnet earnings"
	case model.SecurityWalletDestinationSubnetProvider:
		return "Bittensor wallet for one of your providers"
	case model.SecurityWalletDestinationSubnetNetworkConsent:
		return "Bittensor wallet approved for your network's subnet earnings"
	case model.SecurityWalletDestinationSubnetHotkey:
		return "Bittensor hotkey for your network's subnet earnings"
	case model.SecurityWalletDestinationFleetHotkey:
		return "Bittensor hotkey for your network's Top 200 spot"
	default:
		return securityNoticeUnknownWalletName
	}
}

// The epochs a consent covers ("12 to 20"), or "".
func securityNoticeEpochs(fromEpoch uint64, throughEpoch uint64) string {
	switch {
	case fromEpoch == 0 && throughEpoch == 0:
		return ""
	case throughEpoch == 0 || throughEpoch == fromEpoch:
		return strconv.FormatUint(fromEpoch, 10)
	default:
		return strconv.FormatUint(fromEpoch, 10) + " to " + strconv.FormatUint(throughEpoch, 10)
	}
}

// One wallet change as the payout wallet notice shows it.
type SecurityWalletChangeRow struct {
	When   string
	Wallet string
	Before string
	After  string
	// the epochs of a consent, or ""
	Epochs string
	// how it was made, or ""
	Via string
}

// The payout wallet notice: the wallet a network's payouts go to was set,
// replaced or removed, on any chain: the USDC payout wallet and the subnet's
// Bittensor wallets. It names the network.
type SecurityPayoutWalletChangedTemplate struct {
	model.SecurityWalletNotice
	BaseTemplate
	securityNoticeNetwork
}

func (self *SecurityPayoutWalletChangedTemplate) Name() string {
	return model.SecurityPayoutWalletTemplateName
}

// The subject: what changed, and in which network.
func (self *SecurityPayoutWalletChangedTemplate) Subject() string {
	return "The payout wallet of " + self.Network() + " was changed"
}

// The changes, oldest first.
func (self *SecurityPayoutWalletChangedTemplate) Rows() []*SecurityWalletChangeRow {
	rows := []*SecurityWalletChangeRow{}
	for _, change := range self.Changes {
		if change == nil {
			continue
		}
		rows = append(rows, &SecurityWalletChangeRow{
			When:   securityNoticeTime(change.ChangeTime),
			Wallet: securityNoticeDestinationName(change.Destination),
			Before: securityNoticeWallet(change.PreviousChain, change.PreviousWallet),
			After:  securityNoticeWallet(change.NewChain, change.NewWallet),
			Epochs: securityNoticeEpochs(change.FromEpoch, change.ThroughEpoch),
			Via:    securityNoticeMadeWith(change.Via, change.Credential),
		})
	}
	return rows
}

// Whether the notice lists more than one change.
func (self *SecurityPayoutWalletChangedTemplate) Several() bool {
	return 1 < len(self.Changes) || 0 < self.MoreCount
}

func (self *SecurityPayoutWalletChangedTemplate) MoreChangesText() string {
	return securityNoticeMoreChanges(self.MoreCount)
}

// One sign-in method change as the sign-in notice shows it.
type SecuritySignInChangeRow struct {
	When string
	// the method, with its masked email, phone number or wallet
	Method string
	Action string
	// how it was made, or ""
	Via string
}

// The sign-in method notice: a way to sign in to the account was added,
// removed or replaced.
type SecuritySignInChangedTemplate struct {
	model.SecuritySignInNotice
	BaseTemplate
}

func (self *SecuritySignInChangedTemplate) Name() string {
	return model.SecuritySignInTemplateName
}

// A sign-in method as the notice names it, as the apps' Profile screen does.
func securityNoticeSignInMethod(method string) string {
	switch method {
	case model.SecuritySignInMethodEmail:
		return "Email"
	case model.SecuritySignInMethodPhone:
		return "Phone"
	case model.SecuritySignInMethodApple:
		return "Apple"
	case model.SecuritySignInMethodGoogle:
		return "Google"
	case model.SecuritySignInMethodMicrosoft:
		return "Microsoft"
	case model.SecuritySignInMethodX:
		return "X"
	case model.SecuritySignInMethodSolana:
		return "Solana wallet"
	case model.SecuritySignInMethodBittensor:
		return "Bittensor wallet"
	case model.SecuritySignInMethodSeedphrase:
		return "Seedphrase"
	default:
		return "Sign-in method"
	}
}

// What happened to a sign-in method, as the notice says it. An email change
// names the address it changes to.
func securityNoticeSignInAction(action string, newIdentity string) string {
	switch action {
	case model.SecuritySignInAdded:
		return "Added"
	case model.SecuritySignInRemoved:
		return "Removed"
	case model.SecuritySignInReplaced:
		return "Replaced"
	case model.SecuritySignInChangeRequested:
		if newIdentity != "" {
			return "Change to " + newIdentity + " requested"
		}
		return "Change requested"
	case model.SecuritySignInChanged:
		if newIdentity != "" {
			return "Changed to " + newIdentity
		}
		return "Changed"
	default:
		return "Changed"
	}
}

// The changes, oldest first.
func (self *SecuritySignInChangedTemplate) Rows() []*SecuritySignInChangeRow {
	rows := []*SecuritySignInChangeRow{}
	for _, change := range self.Changes {
		if change == nil {
			continue
		}
		method := securityNoticeSignInMethod(change.Method)
		if change.Identity != "" {
			method += " (" + change.Identity + ")"
		}
		rows = append(rows, &SecuritySignInChangeRow{
			When:   securityNoticeTime(change.ChangeTime),
			Method: method,
			Action: securityNoticeSignInAction(change.Action, change.NewIdentity),
			Via:    securityNoticeVia(change.Via),
		})
	}
	return rows
}

// The one action every listed change took, or "" when they differ.
func (self *SecuritySignInChangedTemplate) onlyAction() string {
	action := ""
	for _, change := range self.Changes {
		if change == nil {
			continue
		}
		if action != "" && action != change.Action {
			return ""
		}
		action = change.Action
	}
	return action
}

// The subject: what happened, without the details.
func (self *SecuritySignInChangedTemplate) Subject() string {
	several := 1 < len(self.Changes) || 0 < self.MoreCount
	switch self.onlyAction() {
	case model.SecuritySignInAdded:
		if several {
			return "Sign-in methods were added to your URnetwork account"
		}
		return "A sign-in method was added to your URnetwork account"
	case model.SecuritySignInRemoved:
		if several {
			return "Sign-in methods were removed from your URnetwork account"
		}
		return "A sign-in method was removed from your URnetwork account"
	case model.SecuritySignInChangeRequested:
		return "A change of your URnetwork account's email was requested"
	case model.SecuritySignInChanged:
		return "Your URnetwork account's email was changed"
	default:
		return "Your URnetwork sign-in methods were changed"
	}
}

// The headline: what happened, in a few words.
func (self *SecuritySignInChangedTemplate) Headline() string {
	switch self.onlyAction() {
	case model.SecuritySignInAdded:
		return "Sign-in method added"
	case model.SecuritySignInRemoved:
		return "Sign-in method removed"
	case model.SecuritySignInChangeRequested:
		return "Email change requested"
	case model.SecuritySignInChanged:
		return "Email changed"
	default:
		return "Sign-in methods changed"
	}
}

// The headline as the plain-text part sets it, in capitals.
func (self *SecuritySignInChangedTemplate) TextHeadline() string {
	return strings.ToUpper(self.Headline())
}

func (self *SecuritySignInChangedTemplate) MoreChangesText() string {
	return securityNoticeMoreChanges(self.MoreCount)
}

// One API key change as the API key notice shows it.
type SecurityApiKeyChangeRow struct {
	When string
	// the key's name in quotes, or "(no name)"
	Key string
	// when a deleted key was created, or ""
	KeyCreated string
	Action     string
	// how it was made, or ""
	Via string
}

// The API key notice: an API key was created for a network or deleted from
// it. It names the network, and each key by its name and creation time, never
// by the key.
type SecurityApiKeyChangedTemplate struct {
	model.SecurityApiKeyNotice
	BaseTemplate
	securityNoticeNetwork
}

func (self *SecurityApiKeyChangedTemplate) Name() string {
	return model.SecurityApiKeyTemplateName
}

// An API key's name as the notice shows it: in quotes, kept to one line
// (model.SecurityNoticeApiKeyName), or "(no name)".
func securityNoticeApiKeyName(name string) string {
	name = model.SecurityNoticeApiKeyName(name)
	if name == "" {
		return "(no name)"
	}
	return "“" + name + "”"
}

// What happened to an API key, as the notice says it.
func securityNoticeApiKeyAction(action string) string {
	switch action {
	case model.SecurityApiKeyCreated:
		return "Created"
	case model.SecurityApiKeyDeleted:
		return "Deleted"
	default:
		return "Changed"
	}
}

// The changes, oldest first.
func (self *SecurityApiKeyChangedTemplate) Rows() []*SecurityApiKeyChangeRow {
	rows := []*SecurityApiKeyChangeRow{}
	for _, change := range self.Changes {
		if change == nil {
			continue
		}
		row := &SecurityApiKeyChangeRow{
			When:   securityNoticeTime(change.ChangeTime),
			Key:    securityNoticeApiKeyName(change.Name),
			Action: securityNoticeApiKeyAction(change.Action),
			Via:    securityNoticeVia(change.Via),
		}
		if change.KeyCreateTime != nil {
			row.KeyCreated = securityNoticeTime(*change.KeyCreateTime)
		}
		rows = append(rows, row)
	}
	return rows
}

// The one action every listed change took, or "" when they differ.
func (self *SecurityApiKeyChangedTemplate) onlyAction() string {
	action := ""
	for _, change := range self.Changes {
		if change == nil {
			continue
		}
		if action != "" && action != change.Action {
			return ""
		}
		action = change.Action
	}
	return action
}

// Whether the notice lists more than one change.
func (self *SecurityApiKeyChangedTemplate) several() bool {
	return 1 < len(self.Changes) || 0 < self.MoreCount
}

// The subject: what happened, and in which network, without the details.
func (self *SecurityApiKeyChangedTemplate) Subject() string {
	network := self.Network()
	switch self.onlyAction() {
	case model.SecurityApiKeyCreated:
		if self.several() {
			return "API keys were created for " + network
		}
		return "An API key was created for " + network
	case model.SecurityApiKeyDeleted:
		if self.several() {
			return "API keys were deleted from " + network
		}
		return "An API key was deleted from " + network
	default:
		return "The API keys of " + network + " were changed"
	}
}

// The headline: what happened, in a few words.
func (self *SecurityApiKeyChangedTemplate) Headline() string {
	switch self.onlyAction() {
	case model.SecurityApiKeyCreated:
		if self.several() {
			return "API keys created"
		}
		return "API key created"
	case model.SecurityApiKeyDeleted:
		if self.several() {
			return "API keys deleted"
		}
		return "API key deleted"
	default:
		return "API keys changed"
	}
}

// The headline as the plain-text part sets it, in capitals.
func (self *SecurityApiKeyChangedTemplate) TextHeadline() string {
	return strings.ToUpper(self.Headline())
}

// Whether a listed change created a key, which can then act in the network.
func (self *SecurityApiKeyChangedTemplate) AnyCreated() bool {
	for _, change := range self.Changes {
		if change != nil && change.Action == model.SecurityApiKeyCreated {
			return true
		}
	}
	return false
}

func (self *SecurityApiKeyChangedTemplate) MoreChangesText() string {
	return securityNoticeMoreChanges(self.MoreCount)
}

// The password-changed notice's details: when and how the password changed.
// A notice owed before they were recorded shows neither.
func (self *AuthPasswordSetTemplate) When() string {
	if self.ChangeTime == nil {
		return ""
	}
	return securityNoticeTime(*self.ChangeTime)
}

func (self *AuthPasswordSetTemplate) ViaText() string {
	return securityNoticeVia(self.Via)
}

// One auth key change as the auth key notice shows it.
type SecurityAuthKeyChangeRow struct {
	When   string
	Action string
	// when the key expires
	Expires string
	// "1 use", "25 uses", or for a revoked key "3 of 25 uses"
	Uses string
	// what kind of key: "Ephemeral, pre-approved", or "" for a plain key
	Kind string
	// "2 tags", or "" for an untagged key
	Tags string
	// how it was made, or ""
	Via string
}

// The auth key notice (model/security_notice_auth_key.go): an auth key, which
// admits devices to the network, was created or revoked. It names the network.
// A key has no name, so the notice describes it, never naming the key or its
// tags.
type SecurityAuthKeyChangedTemplate struct {
	model.SecurityAuthKeyNotice
	BaseTemplate
	securityNoticeNetwork
}

func (self *SecurityAuthKeyChangedTemplate) Name() string {
	return model.SecurityAuthKeyTemplateName
}

// A count of things as words: "1 use", "2 uses".
func securityNoticeCount(count int, one string, many string) string {
	if count == 1 {
		return "1 " + one
	}
	return strconv.Itoa(count) + " " + many
}

// The changes, oldest first.
func (self *SecurityAuthKeyChangedTemplate) Rows() []*SecurityAuthKeyChangeRow {
	rows := []*SecurityAuthKeyChangeRow{}
	for _, change := range self.Changes {
		if change == nil {
			continue
		}
		row := &SecurityAuthKeyChangeRow{
			When:    securityNoticeTime(change.ChangeTime),
			Expires: securityNoticeTime(change.ExpireTime),
			Uses:    securityNoticeCount(change.MaxUses, "use", "uses"),
			Via:     securityNoticeVia(change.Via),
		}
		switch change.Action {
		case model.SecurityAuthKeyCreated:
			row.Action = "Created"
		case model.SecurityAuthKeyRevoked:
			row.Action = "Revoked"
			row.Uses = strconv.Itoa(change.UseCount) + " of " + row.Uses
		default:
			row.Action = "Changed"
		}
		kinds := []string{}
		if change.Ephemeral {
			kinds = append(kinds, "ephemeral")
		}
		if change.PreApproved {
			kinds = append(kinds, "pre-approved")
		}
		if 0 < len(kinds) {
			kind := strings.Join(kinds, ", ")
			row.Kind = strings.ToUpper(kind[:1]) + kind[1:]
		}
		if 0 < change.TagCount {
			row.Tags = securityNoticeCount(change.TagCount, "tag", "tags")
		}
		rows = append(rows, row)
	}
	return rows
}

// The one action every listed change took, or "" when they differ.
func (self *SecurityAuthKeyChangedTemplate) onlyAction() string {
	action := ""
	for _, change := range self.Changes {
		if change == nil {
			continue
		}
		if action != "" && action != change.Action {
			return ""
		}
		action = change.Action
	}
	return action
}

// Whether the notice lists more than one change.
func (self *SecurityAuthKeyChangedTemplate) several() bool {
	return 1 < len(self.Changes) || 0 < self.MoreCount
}

// The subject: what happened, and in which network, without the details.
func (self *SecurityAuthKeyChangedTemplate) Subject() string {
	network := self.Network()
	switch self.onlyAction() {
	case model.SecurityAuthKeyCreated:
		if self.several() {
			return "Auth keys were created for " + network
		}
		return "An auth key was created for " + network
	case model.SecurityAuthKeyRevoked:
		if self.several() {
			return "Auth keys were revoked from " + network
		}
		return "An auth key was revoked from " + network
	default:
		return "The auth keys of " + network + " were changed"
	}
}

// The headline: what happened, in a few words.
func (self *SecurityAuthKeyChangedTemplate) Headline() string {
	switch self.onlyAction() {
	case model.SecurityAuthKeyCreated:
		if self.several() {
			return "Auth keys created"
		}
		return "Auth key created"
	case model.SecurityAuthKeyRevoked:
		if self.several() {
			return "Auth keys revoked"
		}
		return "Auth key revoked"
	default:
		return "Auth keys changed"
	}
}

// The headline as the plain-text part sets it, in capitals.
func (self *SecurityAuthKeyChangedTemplate) TextHeadline() string {
	return strings.ToUpper(self.Headline())
}

func (self *SecurityAuthKeyChangedTemplate) MoreChangesText() string {
	return securityNoticeMoreChanges(self.MoreCount)
}

// Whether a listed change created a key, which can then add devices.
func (self *SecurityAuthKeyChangedTemplate) AnyCreated() bool {
	for _, change := range self.Changes {
		if change != nil && change.Action == model.SecurityAuthKeyCreated {
			return true
		}
	}
	return false
}

// Whether a listed change revoked a pre-approved key, whose bundle still admits.
func (self *SecurityAuthKeyChangedTemplate) AnyPreApprovedRevoked() bool {
	for _, change := range self.Changes {
		if change != nil && change.Action == model.SecurityAuthKeyRevoked && change.PreApproved {
			return true
		}
	}
	return false
}

// One network authority change as the notice shows it.
type SecurityNetworkAuthorityChangeRow struct {
	When   string
	Action string
	// how it was made, or ""
	Via string
}

// The network authority notice (model/security_notice_authority.go): who may
// admit devices to the network or sign its members in changed. It names the
// network, and no key, delegation, member or IdP.
type SecurityNetworkAuthorityChangedTemplate struct {
	model.SecurityNetworkAuthorityNotice
	BaseTemplate
	securityNoticeNetwork
}

func (self *SecurityNetworkAuthorityChangedTemplate) Name() string {
	return model.SecurityNetworkAuthorityTemplateName
}

// The words of a change.
func securityNetworkAuthorityAction(action string) string {
	switch action {
	case model.SecurityNetworkAuthorityDelegation:
		return "A delegation that admits devices was added"
	case model.SecurityNetworkAuthorityAdminSet:
		return "The network's admins changed"
	case model.SecurityNetworkAuthorityRoleRights:
		return "Who may manage the network through one of its own roles changed"
	case model.SecurityNetworkAuthorityMemberSuspended:
		return "The access of somebody who may manage the network was ended until they are brought back"
	case model.SecurityNetworkAuthorityMemberRestored:
		return "Somebody who may manage the network has their access back"
	case model.SecurityNetworkAuthorityRemovalWaits:
		return "The network's sign-in provider ended an admin's membership. Their access has ended. Their removal waits, since without them too few admins are left to sign it. It goes on by itself once the other admins signed the removals that wait, or somebody else became an admin. If you need this person's signature for that, bring them back first"
	case model.SecurityNetworkAuthorityOwnerRemovalWaits:
		return "The network's sign-in provider ended the membership of the network's last Owner. Their access has ended. Their removal waits until somebody else is an Owner. Only an Owner can make one, so bring this person back first"
	case model.SecurityNetworkAuthorityAdminEndOwed:
		return "An admin has left who still counts until the other admins sign their removal. Sign it now: if one more admin leaves before that, the network's admins can't be changed any more"
	case model.SecurityNetworkAuthorityAdminsShort:
		return "Too few admins are left to sign a change of the network's admins. The network, its data and its members go on. Its admins, the number of signatures and the removals that wait can't be changed any more. The way out is a new Team"
	case model.SecurityNetworkAuthorityIdp:
		return "A sign-in provider was added"
	case model.SecurityNetworkAuthorityIdpSecret:
		return "The sign-in provider got a new secret"
	case model.SecurityNetworkAuthorityIdpKeyMade:
		return "A new key that the network can sign in to its sign-in provider with was made"
	case model.SecurityNetworkAuthorityIdpKeyUsed:
		return "The network now signs in to its sign-in provider with its new key"
	case model.SecurityNetworkAuthorityIdpRemoved:
		return "A sign-in provider was removed. People who signed in through it now use the network's next provider, or their own account if there is none. " +
			"If that provider had ended somebody's access, remove them: the network's admin events name whose access stays open without it"
	case model.SecurityNetworkAuthorityMemberReadmit:
		return "Members whose access had ended were let in again"
	case model.SecurityNetworkAuthorityIdpRepair:
		return "An Owner signed in without the sign-in provider, to repair it. They can change the provider's settings, nothing else"
	case model.SecurityNetworkAuthorityDomain:
		return "A domain was added for verification"
	case model.SecurityNetworkAuthorityDomainVerified:
		return "A domain was verified, and its sign-ins now go to the network's sign-in provider"
	case model.SecurityNetworkAuthorityAuditWebhook:
		return "A webhook that receives the network's admin events was added"
	case model.SecurityNetworkAuthorityMemberInvite:
		return "A person was invited to join the network"
	case model.SecurityNetworkAuthorityOauthClient:
		return "An OAuth client that can mint auth keys was added"
	case model.SecurityNetworkAuthorityScimToken:
		return "A new SCIM token for the network's identity provider was issued, and any earlier one stopped working"
	case model.SecurityNetworkAuthoritySsoRequired:
		return "The network now takes only its sign-in provider's sign-ins"
	case model.SecurityNetworkAuthoritySsoNotRequired:
		return "The network no longer takes only its sign-in provider's sign-ins"
	case model.SecurityNetworkAuthoritySsoDomainFailing:
		return "The DNS record that verifies the network's domain is missing. Unless it is put back within days, the domain is dropped and the network no longer takes only its sign-in provider's sign-ins"
	case model.SecurityNetworkAuthorityOwnerReauth:
		return "Owners of the network can sign in without its sign-in provider again"
	default:
		return "The network's authority changed"
	}
}

// The changes, oldest first.
func (self *SecurityNetworkAuthorityChangedTemplate) Rows() []*SecurityNetworkAuthorityChangeRow {
	rows := []*SecurityNetworkAuthorityChangeRow{}
	for _, change := range self.Changes {
		if change == nil {
			continue
		}
		rows = append(rows, &SecurityNetworkAuthorityChangeRow{
			When:   securityNoticeTime(change.ChangeTime),
			Action: securityNetworkAuthorityAction(change.Action),
			Via:    securityNoticeVia(change.Via),
		})
	}
	return rows
}

// The subject: what happened, and in which network, without the details.
func (self *SecurityNetworkAuthorityChangedTemplate) Subject() string {
	return "Who can admit devices to " + self.Network() + " changed"
}

// The headline: what happened, in a few words.
func (self *SecurityNetworkAuthorityChangedTemplate) Headline() string {
	return "Network authority changed"
}

// The headline as the plain-text part sets it, in capitals.
func (self *SecurityNetworkAuthorityChangedTemplate) TextHeadline() string {
	return strings.ToUpper(self.Headline())
}

func (self *SecurityNetworkAuthorityChangedTemplate) MoreChangesText() string {
	return securityNoticeMoreChanges(self.MoreCount)
}

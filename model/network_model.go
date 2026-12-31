package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	// "github.com/urnetwork/glog"

	goaway "github.com/TwiN/go-away"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	bip39 "github.com/tyler-smith/go-bip39"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/lookalike"
	"github.com/urnetwork/server/session"

	// "github.com/urnetwork/server/ulid"

	"github.com/urnetwork/server/search"
)

func init() {
	server.OnWarmup(server.WarmupTargetNetworkNameSearch, func() {
		// starts the load; a service that checks names waits for it with
		// WaitForNetworkNames
		networkNameSearch()
	})
	server.OnReset(func() {
		networkNameSearch().Close()
		networkNameSearch = sync.OnceValue(createNetworkNameSearch)
	})
}

// The database index of the network name search.
func newNetworkNameSearchDb() *search.SearchDb {
	return search.NewSearchDb("network_name", search.SearchTypeFull)
}

// The network name search keeps each name's skeleton beside it in memory
// (lookalike.Skeleton), so the near-duplicate rule finds the names a name's
// skeleton is near (networkNameNearAnotherNetwork).
func createNetworkNameSearch() *search.SearchLocal {
	return search.NewSearchLocalWithFold(
		context.Background(),
		newNetworkNameSearchDb(),
		search.DefaultSearchLocalSettings(),
		lookalike.Skeleton,
	)
}

var networkNameSearch = sync.OnceValue(createNetworkNameSearch)

// Testing_InMemoryNetworkNameSearch replaces the network name search with one
// whose in-memory index changes only through the writes a test makes: its
// context is canceled before it starts, so its background load fails at once
// and it never loads or polls the database index, and it answers queries from
// memory. Its writes still reach the database index. Returns the search, and
// the func that restores the previous one.
func Testing_InMemoryNetworkNameSearch(ctx context.Context) (inMemorySearch *search.SearchLocal, restore func()) {
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	inMemorySearch = search.NewSearchLocalWithFold(canceledCtx, newNetworkNameSearchDb(), search.DefaultSearchLocalSettings(), lookalike.Skeleton)
	previousNetworkNameSearch := networkNameSearch
	networkNameSearch = func() *search.SearchLocal {
		return inMemorySearch
	}
	restore = func() {
		networkNameSearch = previousNetworkNameSearch
	}
	return
}

const MinPasswordLength = 6

type NetworkCheckArgs struct {
	NetworkName string `json:"network_name"`
}

type NetworkCheckResult struct {
	Available bool `json:"available"`
}

type NetworkCreateError = string

const (
	AgreeToTerms NetworkCreateError = "The terms of service and privacy policy must be accepted."
)

// Whether network create would take the name, for the sign-up form: network
// create's own check of the same text (checkNetworkNameAvailability), so the
// answer is not available exactly when network create refuses the name. The
// text is validated to the name network create stores (trimmed, lowercase,
// spaces as dashes; an invalid name is not available), and that name gets the
// near-duplicate rule, the exact name and its reclaim cooldown. The check used
// to search for the request's text itself, with the near-duplicate rule only,
// so a taken name sent with capitals or spaces, a name another process's
// network had just taken, or a name in its cooldown showed as available.
func NetworkCheck(check *NetworkCheckArgs, clientSession *session.ClientSession) (*NetworkCheckResult, error) {
	err := checkNetworkNameAvailability(check.NetworkName, clientSession)
	if err == nil {
		// a name §21.6's screen refuses is no more available than a taken one
		// (ABUSE-M5-08), behind the dns gate
		if validatedNetworkName, validationErr := ValidateNetworkName(check.NetworkName); validationErr != nil || ScreenNewNetworkName(validatedNetworkName) != nil {
			err = errors.New(networkNameNotAvailableMessage)
		}
	}
	result := &NetworkCheckResult{
		Available: err == nil,
	}
	return result, nil
}

type NetworkCreateArgs struct {
	UserName         string          `json:"user_name"`
	UserAuth         *string         `json:"user_auth,omitempty"`
	AuthJwt          *string         `json:"auth_jwt,omitempty"`
	AuthJwtType      *string         `json:"auth_jwt_type,omitempty"`
	Password         *string         `json:"password,omitempty"`
	NetworkName      string          `json:"network_name"`
	Terms            bool            `json:"terms"`
	VerifyUseNumeric bool            `json:"verify_use_numeric"`
	ReferralCode     *string         `json:"referral_code,omitempty"`
	BalanceCode      *string         `json:"balance_code,omitempty"`
	WalletAuth       *WalletAuthArgs `json:"wallet_auth,omitempty"`
	// the random secret of the sign-in that AuthJwt comes from, the same with
	// every request that carries the token (sign_in_token_use.go). Optional.
	// Not in the network-create audit.
	SignInSecret *string `json:"sign_in_secret,omitempty"`
	// ProductUpdates is the sign-up form's "Periodic product updates" line.
	// Absent = on (the line ships ticked); false turns the preference off from
	// the first moment, before any campaign mail can go out.
	ProductUpdates *bool `json:"product_updates,omitempty"`
	// answer a coded refusal (`NetworkCreateResultError.Code`) with the result
	// as the body of its HTTP status (401), instead of the plain text message
	// older clients expect; the status stays a refusal either way
	ResultErrors bool `json:"result_errors,omitempty"`
	// TimeZone is the device's or browser's IANA zone and Locales its
	// languages, most preferred first (BCP 47): the campaign emails are
	// placed in the reader's day and written in their language from them
	// (controller/mail_context.go). Optional; kept only as the network's
	// latest values, never with the request.
	TimeZone string   `json:"time_zone,omitempty"`
	Locales  []string `json:"locales,omitempty"`
	// where the sign-up came from, as the client saw it first: optional,
	// first-party and allowlisted (network_acquisition_model.go). Kept once
	// for the created network; a malformed value decodes as empty and never
	// refuses the sign-up. Not in the network-create audit.
	Acquisition *NetworkAcquisitionArgs `json:"acquisition,omitempty"`
	// An agent's own sign-up, with no person (sidecar DESIGN-MCP.md §51.5;
	// D-AG-2): by wallet_auth or a seedphrase, the network marked agent_only
	// until a person attaches (network_agent_model.go).
	Agent bool `json:"agent,omitempty"`
	// A paid agent sign-up (Q-AG-3): an x402 payment for a sku, bought in the
	// same flow. It is verified before the network is created, settles once
	// the network committed and is granted to it, and the sign-up is under the
	// paid sign-ups' own daily budget. A sku of at least the controller's
	// minimum skips the per-source limit; a cheaper one is under it too, as a
	// free sign-up is (controller/agent_signup.go).
	AgentPayment *NetworkCreateAgentPayment `json:"agent_payment,omitempty"`

	// the paid admission the controller sets for a paid agent sign-up
	// (networkCreateSourceAdmission). It verifies the payment and moves no
	// money.
	agentPaidAdmission func(ctx context.Context) error
	// the paid sign-up's sku costs at least the minimum to skip the
	// per-source limit (owner 2026-12-20: "Minimum $3 to skip limit")
	agentPaidSkipsSourceLimit bool
}

// A paid agent sign-up's x402 payment: the sku it buys, and the base64 x402
// PaymentPayload (as a PAYMENT-SIGNATURE or X-PAYMENT header carries it).
// Without the payment, the sign-up is answered 402 with the sku's terms.
type NetworkCreateAgentPayment struct {
	SkuId   string `json:"sku_id"`
	Payment string `json:"payment,omitempty"`
	// the x402 v1 name of the network the agent pays on, when its payment
	// does not name one ("base", "solana")
	Network string `json:"network,omitempty"`
}

// Sets the paid admission of a paid agent sign-up, which runs once the
// sign-up's credentials are proven. skipsSourceLimit is true when its sku
// costs at least the minimum to skip the per-source limit: the paid admission
// runs in place of the limit. Otherwise the sign-up is under the limit too,
// once its payment verified.
func (self *NetworkCreateArgs) SetAgentPaidAdmission(admit func(ctx context.Context) error, skipsSourceLimit bool) {
	self.agentPaidAdmission = admit
	self.agentPaidSkipsSourceLimit = skipsSourceLimit
}

// The source budget a seedphrase or wallet sign-up spends: the per-source
// limit; for a paid agent sign-up its paid admission, which skips the limit
// only for a sku of at least the minimum (Q-AG-3: "free under the limit, paid
// skips it"; owner 2026-12-20: "Minimum $3 to skip limit"). A cheaper paid
// sign-up is under its paid admission and then the limit, as a free sign-up
// is: the payment verified, so a payment mistake spends no source budget, and
// nothing settled, so a refusal by the limit takes no money.
func networkCreateSourceAdmission(
	networkCreate *NetworkCreateArgs,
	clientSession *session.ClientSession,
	checkSourceLimit func(ctx context.Context, clientSession *session.ClientSession) error,
) error {
	if networkCreate.Agent && networkCreate.agentPaidAdmission != nil {
		if err := networkCreate.agentPaidAdmission(clientSession.Ctx); err != nil {
			return err
		}
		if networkCreate.agentPaidSkipsSourceLimit {
			return nil
		}
	}
	return checkSourceLimit(clientSession.Ctx, clientSession)
}

// Records an agent's sign-up after its network commits: agent_only, and paid
// when its paid admission ran. A paid one counts on the paid sign-ups' budget
// from here, and is counted by the controller once its payment settled.
func (self *networkCreateCommitted) recordAgent(networkCreate *NetworkCreateArgs, networkId server.Id) {
	if !networkCreate.Agent {
		return
	}
	paid := networkCreate.agentPaidAdmission != nil
	self.run("the agent's sign-up", func(postSession *session.ClientSession) {
		AddNetworkAgent(postSession.Ctx, networkId, paid, server.NowUtc())
	})
	if !paid {
		CountAgentSignup(AgentSignupResultFree)
	}
}

type NetworkCreateResult struct {
	Network              *NetworkCreateResultNetwork      `json:"network,omitempty"`
	UserAuth             *string                          `json:"user_auth,omitempty"`
	Seedphrase           *string                          `json:"seedphrase,omitempty"`
	VerificationRequired *NetworkCreateResultVerification `json:"verification_required,omitempty"`
	Error                *NetworkCreateResultError        `json:"error,omitempty"`
	IsPro                bool                             `json:"is_pro,omitempty"`
	// SuppressAccountMessages is server-internal. Dedicated acceptance auth
	// identities can authenticate immediately without causing verification or
	// welcome-message sends from production infrastructure.
	SuppressAccountMessages bool `json:"-"`
	// GiftRedemption is server-internal: the Pro gift the create redeemed
	// (`balance_code`), which the caller finishes after linking the sign-up's
	// own referral code (FinishGiftRedemption).
	GiftRedemption *GiftRedemption `json:"-"`
	// a paid agent sign-up's purchase, by its settle transaction
	AgentPurchase *NetworkCreateAgentPurchase `json:"agent_purchase,omitempty"`
}

// What a paid agent sign-up bought. Granted is false when the grant failed
// after the payment settled, or the settlement is pending: the reconciler
// grants it to the network from its record.
type NetworkCreateAgentPurchase struct {
	SkuId       string `json:"sku_id"`
	Transaction string `json:"transaction"`
	Network     string `json:"network,omitempty"`
	Granted     bool   `json:"granted"`
	// the facilitator broadcast the transaction and could not confirm it: it
	// is granted to the network once its chain confirms it
	Pending bool `json:"pending,omitempty"`
}

type NetworkCreateResultNetwork struct {
	ByJwt       *string   `json:"by_jwt,omitempty"`
	NetworkId   server.Id `json:"network_id,omitempty"`
	NetworkName string    `json:"network_name,omitempty"`
	IsPro       bool      `json:"is_pro,omitempty"`
}

type NetworkCreateResultVerification struct {
	UserAuth string `json:"user_auth"`
	// set when no code was sent for this verification (rate limited or the
	// send failed). Clients that predate the field ignore it.
	SendError *AuthVerifySendError `json:"send_error,omitempty"`
	// the user whose password this sign-up set, for the code it sends
	// (AuthVerifyCreateCodeArgs.PasswordUserId). Never sent to the client.
	PasswordUserId *server.Id `json:"-"`
}

type NetworkCreateResultError struct {
	// `WalletAuthErrorCodeSignatureMismatch` for a wallet signature that does
	// not verify for its address, `SignInErrorCodeExpired` for a sign-in token
	// past its use, "" for every other refusal. Only a coded
	// refusal reaches a client that asked for `result_errors` as a result, in
	// the body of its refusal status.
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
	// Only an explicit input/duplicate refusal may become a client status.
	// Internal and ambiguous creation failures retain the existing 500 path.
	// This marker is server-internal; the model's JSON/message contract stays
	// unchanged, and client input cannot set the classification.
	refusalStatus int
}

// Preserve the existing numeric-prefix HTTP error transport without changing JSON.
func (self *NetworkCreateResultError) Error() string {
	switch self.refusalStatus {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusConflict:
		return fmt.Sprintf("%d %s", self.refusalStatus, self.Message)
	}
	return self.Message
}

func ValidateNetworkName(networkName string) (string, error) {
	trimmed := strings.TrimSpace(networkName)

	// to lowercase
	normalized := strings.ToLower(trimmed)

	// replace spaces with underscores
	normalized = strings.ReplaceAll(normalized, " ", "-")

	// ensure length is at least 5 characters
	if len(normalized) < 5 {
		return "", errors.New("Network name must have at least 5 characters")
	}

	// ensure length is less than 50 characters
	if len(normalized) > 50 {
		return "", errors.New("Network name must be less than 50 characters")
	}

	// ensure ASCII characters only
	for _, char := range normalized {
		if !((char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '-') {
			return "", errors.New("Network name must contain only lowercase letters, numbers, and dashes")
		}
	}

	return normalized, nil
}

// Reject only explicit request-shape errors here. A nonempty token for a
// supported provider still goes through ParseAuthJwt below the limiter; a
// verification, key-fetch, or provider failure is not classified by its text.
func networkCreateAuthShapeError(networkCreate NetworkCreateArgs) *NetworkCreateResultError {
	message := ""
	switch {
	case networkCreate.UserAuth != nil:
		// Keep the existing email/phone branch precedence and password policy.
		// A missing pointer would otherwise panic in networkCreateUserAuth.
		if networkCreate.Password == nil {
			message = "Password is required."
		}
	case networkCreate.AuthJwt != nil && (networkCreate.AuthJwtType != nil || networkCreate.WalletAuth == nil):
		// A complete SSO pair precedes wallet auth. Preserve the existing
		// wallet selection when only an incomplete, unused SSO field is set.
		switch {
		case networkCreate.AuthJwtType == nil:
			message = "Authentication type is required."
		case strings.TrimSpace(*networkCreate.AuthJwt) == "":
			message = "Authentication token is required."
		case !isSsoAuthType(*networkCreate.AuthJwtType):
			message = "Unsupported authentication type."
		}
	case networkCreate.WalletAuth != nil:
		// Unused fields on an explicitly selected wallet method do not change
		// its existing validation or challenge semantics.
	case networkCreate.Password != nil:
		message = "Email or phone number is required for password signup."
	case networkCreate.AuthJwtType != nil:
		message = "Authentication token is required."
	}
	if message == "" {
		return nil
	}
	return &NetworkCreateResultError{Message: message, refusalStatus: http.StatusBadRequest}
}

// How a seedphrase sign-up names its network.
type NetworkCreateSeedphraseSettings struct {
	// GenerateName draws the network's name: a random word-word-NN name the
	// new-network screen allows (generateScreenedRandomNetworkName).
	GenerateName func() (string, error)
	// NameAttempts is how many names one sign-up draws before it fails. A
	// draw collides with the share of the 2048 x 2048 x 100 word-word-NN
	// names other networks hold, so with 8 draws a sign-up that meets only
	// taken names is vanishingly rare, where one draw failed the sign-up on
	// every collision. Non-positive draws once.
	NameAttempts int
}

func DefaultNetworkCreateSeedphraseSettings() *NetworkCreateSeedphraseSettings {
	return &NetworkCreateSeedphraseSettings{
		GenerateName: generateScreenedRandomNetworkName,
		NameAttempts: 8,
	}
}

// A random word-word-NN name (generateRandomNetworkName) the new-network screen
// allows: a name the screen refuses is drawn again (ABUSE-M5-08), as a label
// draw is.
func generateScreenedRandomNetworkName() (string, error) {
	return drawScreenedNetworkName(generateRandomNetworkName, DefaultAbuseScreenSettings())
}

// A sign-up's work after its network committed: the audit, the name search,
// the auth attempt's success, a wallet sign-up's wallet and the session's
// token. It runs on a context the request's end does not cancel, bounded by
// server.TxPostCommitTimeout, so a client that left, such as one whose
// transport resent the sign-up on another route, does not cut it short. The
// network is committed whatever that work does, so a step that fails is
// logged and the sign-up is still answered with the network: failing it would
// give its idempotency key back, and a retry would make a second network, or
// be refused as one that exists. A failed mint leaves the answer without a
// token; the sign-in the body names, or a seedphrase sign-up's phrase in the
// answer, signs in to the network.
type networkCreateCommitted struct {
	networkId   server.Id
	postSession *session.ClientSession
}

// The committed network's work, and the end of its context.
func newNetworkCreateCommitted(clientSession *session.ClientSession, networkId server.Id) (*networkCreateCommitted, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(clientSession.Ctx), server.TxPostCommitTimeout)
	postSession := *clientSession
	postSession.Ctx = ctx
	postSession.Cancel = cancel
	return &networkCreateCommitted{
		networkId:   networkId,
		postSession: &postSession,
	}, cancel
}

// Runs one step of the work, and logs its failure.
func (self *networkCreateCommitted) run(step string, do func(postSession *session.ClientSession)) {
	server.HandleError(func() {
		do(self.postSession)
	}, func(err error) {
		glog.Errorf("[network]create %s: %s failed after the network committed: %s\n", self.networkId, step, err)
	})
}

// The network's session token, nil when its mint failed.
func (self *networkCreateCommitted) mint(byJwt *session.ByJwt) (byJwtSigned *string) {
	self.run("the session's mint", func(postSession *session.ClientSession) {
		signed, err := session.MintNetworkSession(postSession.Ctx, byJwt, "signup")
		server.Raise(err)
		byJwtSigned = &signed
		postSession.WithByJwt(byJwt).ObserveAuthenticatedUse()
	})
	return
}

func NetworkCreate(
	networkCreate NetworkCreateArgs,
	clientSession *session.ClientSession,
) (*NetworkCreateResult, error) {
	result, err := networkCreateWithSeedphraseSettings(networkCreate, clientSession, networkCreateSeedphraseSettingsOrDefault())
	noteNetworkSignup(&networkCreate, result, err)
	if err == nil && result != nil && result.Error == nil && result.Network != nil {
		noteExtenderSignupOf(clientSession, extenderSignupCreated)
	}
	return result, err
}

// The seedphrase networks' settings NetworkCreate and CreateX402AgentNetwork
// use, nil for the defaults. Set only by tests
// (Testing_SetNetworkCreateSeedphraseSettings).
var networkCreateSeedphraseSettings atomic.Pointer[NetworkCreateSeedphraseSettings]

func networkCreateSeedphraseSettingsOrDefault() *NetworkCreateSeedphraseSettings {
	if settings := networkCreateSeedphraseSettings.Load(); settings != nil {
		return settings
	}
	return DefaultNetworkCreateSeedphraseSettings()
}

// Sets the seedphrase networks' settings NetworkCreate and
// CreateX402AgentNetwork use, for a test that fails the create from its name
// draw; the returned function restores the previous ones.
func Testing_SetNetworkCreateSeedphraseSettings(settings *NetworkCreateSeedphraseSettings) func() {
	previous := networkCreateSeedphraseSettings.Swap(settings)
	return func() { networkCreateSeedphraseSettings.Store(previous) }
}

// NetworkCreate with the seedphrase path's settings.
func networkCreateWithSeedphraseSettings(
	networkCreate NetworkCreateArgs,
	clientSession *session.ClientSession,
	seedphraseSettings *NetworkCreateSeedphraseSettings,
) (*NetworkCreateResult, error) {
	userAuth, _ := NormalUserAuthV1(networkCreate.UserAuth)

	seedphraseSignup := networkCreate.UserAuth == nil && networkCreate.AuthJwt == nil && networkCreate.WalletAuth == nil

	// an agent signs up with its own wallet key or a seedphrase, never as a
	// person's sign-in (DESIGN-MCP.md §51.5)
	if networkCreate.Agent && !seedphraseSignup && networkCreate.WalletAuth == nil {
		return &NetworkCreateResult{
			Error: &NetworkCreateResultError{
				Message:       "An agent signs up with wallet_auth or a seedphrase.",
				refusalStatus: http.StatusBadRequest,
			},
		}, nil
	}
	if !networkCreate.Agent && networkCreate.AgentPayment != nil {
		return &NetworkCreateResult{
			Error: &NetworkCreateResultError{
				Message:       "agent_payment is for an agent's sign-up (agent: true).",
				refusalStatus: http.StatusBadRequest,
			},
		}, nil
	}
	// Orphan credential fields are not a request for a seedphrase account.
	// Keep terms refusal precedence and reject before selecting that path or
	// spending its independent daily budget.
	if seedphraseSignup && networkCreate.Terms {
		if shapeError := networkCreateAuthShapeError(networkCreate); shapeError != nil {
			return &NetworkCreateResult{Error: shapeError}, nil
		}
	}

	// seedphrase path: no auth method provided
	if seedphraseSignup {

		if !networkCreate.Terms {
			result := &NetworkCreateResult{
				Error: &NetworkCreateResultError{
					Message:       AgreeToTerms,
					refusalStatus: http.StatusBadRequest,
				},
			}
			return result, nil
		}

		// the source's budgets: 5 seedphrase accounts per address bucket per
		// day, and its /24 or /48 network's (network_create_source_limit.go);
		// a paid agent sign-up's paid admission, in place of them for a sku
		// of at least the minimum (networkCreateSourceAdmission)
		if err := networkCreateSourceAdmission(&networkCreate, clientSession, CheckNetworkCreateRateLimit); err != nil {
			return nil, err
		}

		// the name is drawn again while another network holds it
		resultNetworkCreate, err := networkCreateSeedphrase(
			clientSession.Ctx,
			&networkCreate,
			seedphraseSettings,
		)
		if err != nil {
			if errors.Is(err, errSeedphraseNetworkNamesTaken) {
				glog.Warningf("[network]seedphrase sign-up: %d drawn network names were all taken\n", max(1, seedphraseSettings.NameAttempts))
			}
			result := &NetworkCreateResult{
				Error: &NetworkCreateResultError{
					Message: "Failed to generate network name.",
				},
			}
			return result, nil
		}
		validatedNetworkName := resultNetworkCreate.NetworkName

		if resultNetworkCreate.Created {
			committed, endCommitted := newNetworkCreateCommitted(clientSession, resultNetworkCreate.NetworkId)
			defer endCommitted()
			committed.run("the audit", func(postSession *session.ClientSession) {
				auditNetworkCreate(networkCreate, resultNetworkCreate.NetworkId, postSession)
			})
			committed.recordAgent(&networkCreate, resultNetworkCreate.NetworkId)

			// Pro only with a gift code redeemed at sign-up
			isPro := resultNetworkCreate.IsPro
			byJwt := session.NewByJwt(
				resultNetworkCreate.NetworkId,
				resultNetworkCreate.UserId,
				validatedNetworkName,
				false,
				isPro,
			)
			result := &NetworkCreateResult{
				Seedphrase: &resultNetworkCreate.Seedphrase,
				Network: &NetworkCreateResultNetwork{
					ByJwt:       committed.mint(byJwt),
					NetworkName: validatedNetworkName,
					NetworkId:   resultNetworkCreate.NetworkId,
					IsPro:       resultNetworkCreate.IsPro,
				},
				GiftRedemption: resultNetworkCreate.giftRedemption,
			}
			return result, nil
		} else {
			result := &NetworkCreateResult{
				Error: &NetworkCreateResultError{
					Message: "Account might already exist. Please start over.",
				},
			}
			return result, nil
		}
	}

	// INPUT VALIDATION RUNS FIRST, BEFORE ANY LIMITER IS CHARGED.
	//
	// UserAuthAttempt used to be consumed here, above every check below. That
	// meant an unticked terms box, a network name that was too short, or a
	// network name someone else already has each burned one of five slots in a
	// five-minute window -- and for a signup with no user auth (SSO, wallet)
	// those slots are shared by everyone at the client address, so ordinary
	// form mistakes refused strangers. Four mistakes and the user's own
	// corrected submission was refused too. A form mistake must not spend a
	// shared budget.
	//
	// Nothing between here and the limiter WRITES. ValidateNetworkName and the
	// user-auth normalisation are pure; checkNetworkNameAvailability is two
	// reads. Everything that creates or mutates state -- networkCreateUserAuth,
	// ParseAuthJwt, networkCreateAuthJwt, UseWalletAuthChallenge,
	// networkCreateWalletAuth, the search index Add, auditNetworkCreate, JWT
	// minting -- stays below the limiter.
	//
	// Be precise about what the reorder does hand out unmetered, because this
	// comment is load-bearing for anyone moving code across the limiter later.
	// checkNetworkNameAvailability is the very check POST /auth/network-check
	// (NetworkCheck, api/api.go) answers, unauthenticated and unlimited: the
	// fuzzy networkNameSearch, then the exact name and its reclaim cooldown in
	// one read transaction. So the reorder hands out nothing that check does
	// not already, and costs one unmetered read transaction per request, as
	// that check does. That is acceptable because no new capability appears;
	// it is not acceptable as licence to move anything else up here.

	if !networkCreate.Terms {
		result := &NetworkCreateResult{
			Error: &NetworkCreateResultError{
				Message:       AgreeToTerms,
				refusalStatus: http.StatusBadRequest,
			},
		}
		return result, nil
	}

	// an X sign-up is named after its X handle when it asks for no name or
	// for the handle's own name, resolved to a free one now
	// (network_name_x.go): the name never fails such a sign-up. Like
	// checkNetworkNameAvailability below, it only reads, and only for a token
	// that verifies.
	if networkCreate.UserAuth == nil && networkCreate.AuthJwt != nil && networkCreate.AuthJwtType != nil && AuthType(*networkCreate.AuthJwtType) == AuthTypeX {
		networkCreate.NetworkName = xSignUpNetworkName(clientSession.Ctx, networkCreate.NetworkName, *networkCreate.AuthJwt, networkNameTaken, suggestXNetworkName)
	}

	validatedNetworkName, error := ValidateNetworkName(networkCreate.NetworkName)

	if error != nil {
		result := &NetworkCreateResult{
			Error: &NetworkCreateResultError{
				Message:       error.Error(),
				refusalStatus: http.StatusBadRequest,
			},
		}
		return result, nil
	}

	// §21.6's screen of a new name, behind sidecar.yml's dns gate (ABUSE-M5-08). A new network is on probation, so a
	// review is a plain refusal and opens no case, and the refusal reads as a taken name's, naming no brand.
	if ScreenNewNetworkName(validatedNetworkName) != nil {
		result := &NetworkCreateResult{
			Error: &NetworkCreateResultError{
				Message:       networkNameNotAvailableMessage,
				refusalStatus: http.StatusConflict,
			},
		}
		return result, nil
	}

	// check if the network name is already taken
	err := checkNetworkNameAvailability(validatedNetworkName, clientSession)
	if err != nil {
		result := &NetworkCreateResult{
			Error: &NetworkCreateResultError{
				Message:       err.Error(),
				refusalStatus: http.StatusConflict,
			},
		}
		return result, nil
	}

	// an unparseable email or phone number is a form mistake like any other,
	// so it is refused here rather than after the limiter below
	if networkCreate.UserAuth != nil && userAuth == nil {
		result := &NetworkCreateResult{
			Error: &NetworkCreateResultError{
				Message:       "Invalid email or phone number.",
				refusalStatus: http.StatusBadRequest,
			},
		}
		return result, nil
	}

	if shapeError := networkCreateAuthShapeError(networkCreate); shapeError != nil {
		return &NetworkCreateResult{Error: shapeError}, nil
	}

	// an email sign-up at a blocked domain is refused before any limiter
	// (email_domain_block.go); a Google, Apple or seed-phrase sign-up is not
	if networkCreate.UserAuth != nil && userAuth != nil && EmailDomainBlocked(*userAuth) {
		return &NetworkCreateResult{
			Error: &NetworkCreateResultError{
				Code:          NetworkCreateErrorCodeEmailDomainBlocked,
				Message:       emailDomainBlockedMessage(emailDomainBlockedSignUp, emailDomainBlockedLanguages(clientSession, networkCreate.Locales)),
				refusalStatus: http.StatusBadRequest,
			},
		}, nil
	}

	containsProfanity := goaway.IsProfane(validatedNetworkName)

	// email/SSO/wallet paths use the existing auth rate limit. The input is
	// valid by this point, so a slot is only ever spent on a submission that
	// would otherwise create an account.
	userAuthAttemptId, allow := userAuthCreateAttempt(userAuth, clientSession)
	if !allow {
		return nil, userAuthAttemptId.refusal(userAuth)
	}

	if networkCreate.UserAuth != nil {
		// user is creating a network via email/phone + pass
		// validate the user does not exist
		testAuthPolicy := testAuthPolicyForUserAuth(userAuth)

		// the source's budgets, shared with seed-phrase sign-ups: 5 accounts
		// per address bucket per day, and its /24 or /48 network's
		// (CheckPasswordNetworkCreateRateLimit). The fixed acceptance phone is
		// exercised repeatedly, as in UserAuthAttempt.
		if !testAuthPolicy.BypassRateLimits {
			if err := CheckPasswordNetworkCreateRateLimit(clientSession.Ctx, clientSession); err != nil {
				return nil, err
			}
		}

		resultNetworkCreate := networkCreateUserAuth(
			clientSession.Ctx,
			&networkCreate,
			userAuth,
			validatedNetworkName,
			containsProfanity,
			testAuthPolicy.BypassVerification,
		)

		if resultNetworkCreate.Created {
			committed, endCommitted := newNetworkCreateCommitted(clientSession, resultNetworkCreate.NetworkId)
			defer endCommitted()
			committed.run("the audit", func(postSession *session.ClientSession) {
				auditNetworkCreate(networkCreate, resultNetworkCreate.NetworkId, postSession)
			})
			committed.run("the name search", func(postSession *session.ClientSession) {
				networkNameSearch().Add(postSession.Ctx, validatedNetworkName, resultNetworkCreate.NetworkId, 0)
			})

			if testAuthPolicy.BypassVerification {
				committed.run("the auth attempt's success", func(postSession *session.ClientSession) {
					SetUserAuthAttemptSuccess(postSession.Ctx, userAuthAttemptId, true)
				})

				byJwt := session.NewByJwt(
					resultNetworkCreate.NetworkId,
					resultNetworkCreate.UserId,
					validatedNetworkName,
					false,
					resultNetworkCreate.IsPro,
				)
				return &NetworkCreateResult{
					Network: &NetworkCreateResultNetwork{
						ByJwt:       committed.mint(byJwt),
						NetworkName: validatedNetworkName,
						NetworkId:   resultNetworkCreate.NetworkId,
						IsPro:       resultNetworkCreate.IsPro,
					},
					UserAuth:                userAuth,
					SuppressAccountMessages: testAuthPolicy.SuppressAccountMessages,
					GiftRedemption:          resultNetworkCreate.giftRedemption,
				}, nil
			}

			createdUserId := resultNetworkCreate.UserId
			result := &NetworkCreateResult{
				VerificationRequired: &NetworkCreateResultVerification{
					UserAuth: *userAuth,
					// this sign-up set the password, for the code it sends
					PasswordUserId: &createdUserId,
				},
				Network: &NetworkCreateResultNetwork{
					NetworkName: networkCreate.NetworkName,
					NetworkId:   resultNetworkCreate.NetworkId,
					IsPro:       resultNetworkCreate.IsPro,
				},
				// the network and its gift are committed; only sign-in waits
				// on the verification
				GiftRedemption: resultNetworkCreate.giftRedemption,
			}
			return result, nil
		} else {
			message := "Account might already exist. Please start over."
			if resultNetworkCreate.refusalMessage != "" {
				message = resultNetworkCreate.refusalMessage
			}
			result := &NetworkCreateResult{
				Error: &NetworkCreateResultError{
					Message:       message,
					refusalStatus: resultNetworkCreate.refusalStatus,
				},
			}
			return result, nil
		}
	} else if networkCreate.AuthJwt != nil && networkCreate.AuthJwtType != nil {
		// user is creating a network via social login

		if message := ssoAuthOffMessage(AuthType(*networkCreate.AuthJwtType)); message != "" {
			return &NetworkCreateResult{Error: &NetworkCreateResultError{Message: message}}, nil
		}

		authJwt, expired := parseSsoAuthJwt("network create", *networkCreate.AuthJwt, AuthType(*networkCreate.AuthJwtType))

		if expired {
			return &NetworkCreateResult{
				Error: &NetworkCreateResultError{
					Code:          SignInErrorCodeExpired,
					Message:       appleSignInExpiredMessage,
					refusalStatus: http.StatusUnauthorized,
				},
			}, nil
		}
		if authJwt != nil {

			normalJwtUserAuth, _ := NormalUserAuth(authJwt.UserAuth)

			// An app can send back the name that login read from the provider's
			// token (AuthLoginResult.UserName). Neither the account's row nor
			// the audit keeps the provider's name; a name of the person's own
			// stays.
			if strings.TrimSpace(networkCreate.UserName) == strings.TrimSpace(authJwt.UserName) {
				networkCreate.UserName = ""
			}

			resultNetworkCreate := networkCreateAuthJwt(
				clientSession.Ctx,
				&networkCreate,
				containsProfanity,
				*authJwt,
				validatedNetworkName,
				normalJwtUserAuth,
			)

			if resultNetworkCreate.signInAgain {
				return &NetworkCreateResult{
					Error: &NetworkCreateResultError{
						Code:          SignInErrorCodeExpired,
						Message:       signInAgainMessage(authJwt.AuthType),
						refusalStatus: http.StatusUnauthorized,
					},
				}, nil
			}

			if resultNetworkCreate.Created {
				committed, endCommitted := newNetworkCreateCommitted(clientSession, resultNetworkCreate.NetworkId)
				defer endCommitted()
				committed.run("the audit", func(postSession *session.ClientSession) {
					auditNetworkCreate(networkCreate, resultNetworkCreate.NetworkId, postSession)
				})
				committed.run("the name search", func(postSession *session.ClientSession) {
					networkNameSearch().Add(postSession.Ctx, validatedNetworkName, resultNetworkCreate.NetworkId, 0)
				})
				committed.run("the auth attempt's success", func(postSession *session.ClientSession) {
					SetUserAuthAttemptSuccess(postSession.Ctx, userAuthAttemptId, true)
				})

				guestMode := false

				// successful login
				byJwt := session.NewByJwt(
					resultNetworkCreate.NetworkId,
					resultNetworkCreate.UserId,
					networkCreate.NetworkName,
					guestMode, // false
					resultNetworkCreate.IsPro,
				)
				result := &NetworkCreateResult{
					Network: &NetworkCreateResultNetwork{
						ByJwt:       committed.mint(byJwt),
						NetworkName: networkCreate.NetworkName,
						NetworkId:   resultNetworkCreate.NetworkId,
						IsPro:       resultNetworkCreate.IsPro,
					},
					UserAuth:       &authJwt.UserAuth,
					GiftRedemption: resultNetworkCreate.giftRedemption,
				}
				return result, nil
			} else {
				message := "Account might already exist. Please log in again."
				if resultNetworkCreate.refusalMessage != "" {
					message = resultNetworkCreate.refusalMessage
				}
				result := &NetworkCreateResult{
					Error: &NetworkCreateResultError{
						Message:       message,
						refusalStatus: resultNetworkCreate.refusalStatus,
					},
				}
				return result, nil
			}
		}
	} else if networkCreate.WalletAuth != nil {

		/**
		 * User is authenticating with a crypto wallet
		 */

		/**
		 * default empty blockchain to solana
		 */
		if networkCreate.WalletAuth.Blockchain == "" {
			networkCreate.WalletAuth.Blockchain = SOL.String()
		}

		parsedBlockchain, err := ParseBlockchain(networkCreate.WalletAuth.Blockchain)
		if err != nil {
			return &NetworkCreateResult{
				Error: &NetworkCreateResultError{
					Message: "400 unsupported blockchain for wallet authentication",
				},
			}, nil
		}
		// Wallet authentication supports Solana and Bittensor (TAO) for
		// network creation. Note this does NOT make Bittensor eligible for
		// a payout wallet below - payouts remain Solana/Polygon (USDC) only.
		if parsedBlockchain != SOL && parsedBlockchain != TAO {
			return &NetworkCreateResult{
				Error: &NetworkCreateResultError{
					Message: "400 unsupported blockchain for wallet authentication",
				},
			}, nil
		}
		networkCreate.WalletAuth.Blockchain = parsedBlockchain.String()

		/**
		 * validate the wallet challenge
		 */
		useResult, err := UseWalletAuthChallenge(&UseWalletAuthChallengeArgs{
			Blockchain: networkCreate.WalletAuth.Blockchain,
			PublicKey:  networkCreate.WalletAuth.PublicKey,
			Message:    networkCreate.WalletAuth.Message,
			Signature:  networkCreate.WalletAuth.Signature,
			// both signatures are checked before anything is created, and the
			// wallet's row keeps the double key (wallet_auth_double_key.go)
			DoublePublicKey: networkCreate.WalletAuth.DoublePublicKey,
			DoubleSignature: networkCreate.WalletAuth.DoubleSignature,
		}, clientSession.Ctx)
		if err != nil {
			return nil, err
		}
		if useResult.SignatureMismatch {
			// coded, so the apps can say the wallet signed with another
			// account; a client without `result_errors` gets the 401
			return &NetworkCreateResult{
				Error: &NetworkCreateResultError{
					Code:          WalletAuthErrorCodeSignatureMismatch,
					Message:       walletAuthSignatureMismatchMessage,
					refusalStatus: http.StatusUnauthorized,
				},
			}, nil
		}
		if !useResult.Valid {
			msg := "400 invalid wallet challenge"
			if useResult.Error != nil {
				msg = useResult.Error.Message
			}
			return &NetworkCreateResult{
				Error: &NetworkCreateResultError{
					Message: msg,
				},
			}, nil
		}

		// the source's budgets, shared with seed-phrase and password sign-ups:
		// 5 accounts per address bucket per day, and its /24 or /48 network's
		// (CheckWalletNetworkCreateRateLimit). The auth attempt limit above
		// does not hold a wallet sign-up: a created account clears its
		// history. Checked once the challenge is proven, so a signature
		// mistake spends no budget.
		if err := networkCreateSourceAdmission(&networkCreate, clientSession, CheckWalletNetworkCreateRateLimit); err != nil {
			return nil, err
		}

		networkCreateResult, err := networkCreateWalletAuth(
			clientSession.Ctx,
			&networkCreate,
			validatedNetworkName,
			containsProfanity,
		)
		if err != nil {
			return &NetworkCreateResult{
				Error: &NetworkCreateResultError{Message: err.Error()},
			}, nil
		}

		if networkCreateResult.Created {
			committed, endCommitted := newNetworkCreateCommitted(clientSession, networkCreateResult.NetworkId)
			defer endCommitted()
			committed.run("the audit", func(postSession *session.ClientSession) {
				auditNetworkCreate(networkCreate, networkCreateResult.NetworkId, postSession)
			})
			committed.run("the name search", func(postSession *session.ClientSession) {
				networkNameSearch().Add(postSession.Ctx, validatedNetworkName, networkCreateResult.NetworkId, 0)
			})
			committed.run("the auth attempt's success", func(postSession *session.ClientSession) {
				SetUserAuthAttemptSuccess(postSession.Ctx, userAuthAttemptId, true)
			})
			committed.recordAgent(&networkCreate, networkCreateResult.NetworkId)

			// the sign-in wallet of a Solana or Polygon sign-up is the
			// network's first wallet
			if networkCreate.WalletAuth.Blockchain == SOL.String() || networkCreate.WalletAuth.Blockchain == MATIC.String() {
				committed.run("the sign-in wallet", func(postSession *session.ClientSession) {
					walletId := CreateAccountWalletExternal(
						postSession,
						&CreateAccountWalletExternalArgs{
							NetworkId:        networkCreateResult.NetworkId,
							Blockchain:       networkCreate.WalletAuth.Blockchain,
							WalletAddress:    networkCreate.WalletAuth.PublicKey,
							DefaultTokenType: "USDC",
						},
					)
					// USDC provider payouts ended (owner decisions 2026-11-12 and
					// 2026-11-13), so the wallet is recorded and never becomes
					// the payout wallet
					if walletId == nil {
						glog.Errorf("[net]could not create the sign-in wallet for network %s\n", networkCreateResult.NetworkId)
					}
				})
			}

			isGuest := false

			// successful login
			byJwt := session.NewByJwt(
				networkCreateResult.NetworkId,
				networkCreateResult.UserId,
				networkCreate.NetworkName,
				isGuest,
				networkCreateResult.IsPro,
			)
			result := &NetworkCreateResult{
				Network: &NetworkCreateResultNetwork{
					ByJwt:       committed.mint(byJwt),
					NetworkName: networkCreate.NetworkName,
					NetworkId:   networkCreateResult.NetworkId,
					IsPro:       networkCreateResult.IsPro,
				},
				GiftRedemption: networkCreateResult.giftRedemption,
			}
			return result, nil
		} else {
			message := "Account might already exist. Please log in again."
			if networkCreateResult.refusalMessage != "" {
				message = networkCreateResult.refusalMessage
			}
			result := &NetworkCreateResult{
				Error: &NetworkCreateResultError{
					Message:       message,
					refusalStatus: networkCreateResult.refusalStatus,
				},
			}
			return result, nil
		}

	}

	// The token did not verify. That includes the provider's signing keys
	// failing to load, so this stays a 500; its fixed text is the answer.
	return nil, errors.New("500 invalid login")
}

type networkCreateResult struct {
	Created     bool
	NetworkId   server.Id
	NetworkName string
	UserId      server.Id
	Seedphrase  string
	IsPro       bool
	// a Pro gift the create redeemed (networkCreateRedeemBalanceCodeInTx)
	giftRedemption *GiftRedemption
	// Created=false alone also covers internal helper failures; only a
	// completed existing-account/name check establishes a client refusal.
	refusalStatus  int
	refusalMessage string
	// the provider's token came without the secret it belongs to: the person
	// signs in with the provider again
	signInAgain bool
}

/**
 * network create wallet auth
 */
func networkCreateWalletAuth(
	ctx context.Context,
	networkCreate *NetworkCreateArgs,
	validatedNetworkName string,
	containsProfanity bool,
) (networkCreateResult, error) {
	if err := validateWalletAuth(networkCreate.WalletAuth); err != nil {
		return networkCreateResult{}, err
	}

	created := false
	refusalStatus := 0
	refusalMessage := ""
	var createdNetworkId server.Id
	var createdUserId server.Id
	isPro := false
	var giftRedemption *GiftRedemption

	server.Tx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		created = false
		refusalStatus = 0
		refusalMessage = ""
		isPro = false
		giftRedemption = nil
		var userId *server.Id

		result, err := tx.Query(
			ctx,
			`
				SELECT user_id FROM network_user WHERE wallet_address = $1
			`,
			networkCreate.WalletAuth.PublicKey,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&userId))
			}
		})

		if userId != nil {
			glog.Infof("Network user already exists with this wallet address")
			refusalStatus = http.StatusConflict
			return
		}

		// The current writers mirror wallet ownership in network_user and
		// network_user_auth_wallet, but legacy or partially repaired rows may
		// exist only in the child table. Detect that shape before inserting a
		// new user so the transaction returns the same explicit client conflict
		// instead of raising an unclassified uniqueness error after the insert.
		var conflictUserId *server.Id
		result, err = tx.Query(
			ctx,
			`
				SELECT user_id FROM network_user_auth_wallet WHERE wallet_address = $1
			`,
			networkCreate.WalletAuth.PublicKey,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&conflictUserId))
			}
		})
		if conflictUserId != nil {
			refusalStatus = http.StatusConflict
			refusalMessage = "This wallet is already linked to another account."
			return
		}

		// NetworkCreate checked the name before this transaction (see
		// networkNameHeldInTx), and a name in its reclaim cooldown is refused
		// as a held one
		if networkNameUnavailableInTx(ctx, tx, validatedNetworkName) {
			refusalStatus = http.StatusConflict
			refusalMessage = networkNameNotAvailableMessage
			return
		}

		createdUserId = server.NewId()
		createdNetworkId = server.NewId()

		_, err = tx.Exec(
			ctx,
			`
				INSERT INTO network_user
				(user_id, auth_type, wallet_address, wallet_blockchain, user_name)
				VALUES ($1, $2, $3, $4, $5)
			`,
			createdUserId,
			walletAuthType(networkCreate.WalletAuth.Blockchain),
			networkCreate.WalletAuth.PublicKey,
			networkCreate.WalletAuth.Blockchain,
			networkCreate.UserName,
		)
		if err != nil {
			panic(err)
		}

		// insert into network_user_auth_wallet
		server.Raise(addWalletAuthInTx(
			tx,
			&AddWalletAuthArgs{
				WalletAuth: &WalletAuthArgs{
					PublicKey:  networkCreate.WalletAuth.PublicKey,
					Blockchain: networkCreate.WalletAuth.Blockchain,
					Message:    networkCreate.WalletAuth.Message,
					Signature:  networkCreate.WalletAuth.Signature,
					// verified above, by validateWalletAuth
					DoublePublicKey: networkCreate.WalletAuth.DoublePublicKey,
				},
				UserId: createdUserId,
			},
			ctx,
		))

		_, err = tx.Exec(
			ctx,
			`
				INSERT INTO network
				(network_id, network_name, admin_user_id, contains_profanity)
				VALUES ($1, $2, $3, $4)
			`,
			createdNetworkId,
			validatedNetworkName,
			createdUserId,
			containsProfanity,
		)
		if err != nil {
			panic(err)
		}

		CreateNetworkReferralCodeInTx(ctx, tx, createdNetworkId)

		isPro, giftRedemption = networkCreateRedeemBalanceCodeInTx(
			networkCreate,
			createdNetworkId,
			ctx,
			tx,
		)

		created = true
	})

	return networkCreateResult{
		Created:        created,
		NetworkId:      createdNetworkId,
		NetworkName:    networkCreate.NetworkName,
		UserId:         createdUserId,
		IsPro:          isPro,
		giftRedemption: giftRedemption,
		refusalStatus:  refusalStatus,
		refusalMessage: refusalMessage,
	}, nil

}

/**
 * network create authjwt (social login)
 */

func networkCreateAuthJwt(
	ctx context.Context,
	networkCreate *NetworkCreateArgs,
	containsProfanity bool,
	parsedAuthJwt AuthJwt,
	validatedNetworkName string,
	normalizedUserAuth string,
) networkCreateResult {

	created := false
	refusalStatus := 0
	refusalMessage := ""
	var createdNetworkId server.Id
	var createdUserId server.Id
	isPro := false
	var giftRedemption *GiftRedemption
	signInAgain := false
	tokenUse := newSignInTokenUse(signInTokenUseCreate, &parsedAuthJwt, networkCreate.SignInSecret, "")

	server.Tx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		created = false
		refusalStatus = 0
		refusalMessage = ""
		isPro = false
		giftRedemption = nil
		signInAgain = false

		createdUserId = server.NewId()
		createdNetworkId = server.NewId()

		// The token makes one account. One that was used up is answered as an
		// account that exists: the token signed in to one, was added to one or
		// made one, and a client that lost that answer looks for it.
		if err := tokenUse.takeInTx(ctx, tx); err != nil {
			signInAgain = tokenUse.result == signInTokenRefusedSecret
			refusalStatus = http.StatusConflict
			return
		}

		// Another user can hold the identity: as the email its account was
		// created with (network_user.user_auth), or in a child table only (a
		// sign-in or an email added to an existing account). The verified
		// token proves the email, so a hold that is only an unverified claim
		// yields to it and is released below; any other is refused here,
		// before anything is written (claimUserAuthInTx). An unverified claim
		// used to refuse the email's owner, or Google or Apple sign-in joined
		// the claimant's account instead.
		released, err := userAuthClaimInTx(ctx, tx, normalizedUserAuth, createdUserId, true)
		if err != nil {
			refusalStatus = http.StatusConflict
			return
		}

		// NetworkCreate checked the name before this transaction (see
		// networkNameHeldInTx), and a name in its reclaim cooldown is refused
		// as a held one
		if networkNameUnavailableInTx(ctx, tx, validatedNetworkName) {
			refusalStatus = http.StatusConflict
			refusalMessage = networkNameNotAvailableMessage
			return
		}

		releaseUserAuthHoldsInTx(ctx, tx, normalizedUserAuth, released)

		_, err = tx.Exec(
			ctx,
			`
				INSERT INTO network_user
				(user_id, user_name, auth_type, user_auth, auth_jwt)
				VALUES ($1, $2, $3, $4, $5)
			`,
			createdUserId,
			networkCreate.UserName,
			parsedAuthJwt.AuthType,
			normalizedUserAuth,
			storedSsoAuthJwt(*networkCreate.AuthJwt, parsedAuthJwt),
		)
		if err != nil {
			panic(err)
		}

		// insert into network_user_auth_sso. Its availability check passed
		// above in this snapshot, so a refusal here raises: returning it would
		// commit the user without its sign-in.
		server.Raise(addSsoAuthInTx(
			tx,
			ctx,
			&AddSsoAuthArgs{
				UserId:        createdUserId,
				AuthJwt:       *networkCreate.AuthJwt,
				ParsedAuthJwt: parsedAuthJwt,
				AuthJwtType:   SsoAuthType(*networkCreate.AuthJwtType),
				Proven:        true,
			},
		))

		_, err = tx.Exec(
			ctx,
			`
				INSERT INTO network
				(network_id, network_name, admin_user_id, contains_profanity)
				VALUES ($1, $2, $3, $4)
			`,
			createdNetworkId,
			validatedNetworkName,
			createdUserId,
			containsProfanity,
		)

		if err != nil {
			panic(err)
		}

		CreateNetworkReferralCodeInTx(ctx, tx, createdNetworkId)

		isPro, giftRedemption = networkCreateRedeemBalanceCodeInTx(
			networkCreate,
			createdNetworkId,
			ctx,
			tx,
		)

		tokenUse.useInTx(ctx, tx)

		created = true
	})
	if created || tokenUse.refused() {
		tokenUse.count()
	}

	return networkCreateResult{
		Created:        created,
		NetworkId:      createdNetworkId,
		NetworkName:    networkCreate.NetworkName,
		UserId:         createdUserId,
		IsPro:          isPro,
		giftRedemption: giftRedemption,
		refusalStatus:  refusalStatus,
		refusalMessage: refusalMessage,
		signInAgain:    signInAgain,
	}

}

/**
 * network create userauth
 */

func networkCreateUserAuth(
	ctx context.Context,
	networkCreate *NetworkCreateArgs,
	userAuth *string,
	validatedNetworkName string,
	containsProfanity bool,
	verified bool,
) networkCreateResult {

	created := false
	refusalStatus := 0
	refusalMessage := ""
	var createdNetworkId server.Id
	var createdUserId server.Id
	isPro := false
	var giftRedemption *GiftRedemption

	server.Tx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		created = false
		refusalStatus = 0
		refusalMessage = ""
		isPro = false
		giftRedemption = nil
		var err error

		createdUserId = server.NewId()
		createdNetworkId = server.NewId()

		// Another user can hold the user auth: as the identity its account was
		// created with (network_user.user_auth), or in a child table only (an
		// auth added to an existing account). A sign-up is a claim, not a
		// proof: only an unverified claim older than
		// UnverifiedUserAuthClaimTimeout yields to it, and is released below.
		// Any other hold is refused here, before anything is written
		// (claimUserAuthInTx). An unverified sign-up used to keep its address's
		// owner out for good.
		released, claimErr := userAuthClaimInTx(ctx, tx, *userAuth, createdUserId, false)
		if claimErr != nil {
			refusalStatus = http.StatusConflict
			return
		}

		// the name as it is stored. NetworkCreate checked it before this
		// transaction (see networkNameHeldInTx), and a name in its reclaim
		// cooldown is refused as a held one.
		if networkNameUnavailableInTx(ctx, tx, validatedNetworkName) {
			refusalStatus = http.StatusConflict
			refusalMessage = networkNameNotAvailableMessage
			return
		}

		releaseUserAuthHoldsInTx(ctx, tx, *userAuth, released)

		passwordSalt := createPasswordSalt()
		passwordHash := computePasswordHashV1([]byte(*networkCreate.Password), passwordSalt)

		// todo - cleanup network_user once UIs are updated
		_, err = tx.Exec(
			ctx,
			`
				INSERT INTO network_user
				(user_id, user_name, auth_type, user_auth, password_hash, password_salt)
				VALUES ($1, $2, $3, $4, $5, $6)
			`,
			createdUserId,
			networkCreate.UserName,
			AuthTypePassword,
			userAuth,
			passwordHash,
			passwordSalt,
		)
		server.Raise(err)

		// insert into network_user_auth_password. Its checks passed above in
		// this snapshot, so a refusal here raises: ignoring it created the
		// network without its password auth.
		server.Raise(addUserAuthInTx(
			tx,
			&AddUserAuthArgs{
				UserId:       createdUserId,
				UserAuth:     userAuth,
				PasswordHash: passwordHash,
				PasswordSalt: passwordSalt,
				Verified:     verified,
			},
			ctx,
		))

		_, err = tx.Exec(
			ctx,
			`
				INSERT INTO network
				(network_id, network_name, admin_user_id, contains_profanity)
				VALUES ($1, $2, $3, $4)
			`,
			createdNetworkId,
			validatedNetworkName,
			createdUserId,
			containsProfanity,
		)
		server.Raise(err)

		CreateNetworkReferralCodeInTx(ctx, tx, createdNetworkId)

		isPro, giftRedemption = networkCreateRedeemBalanceCodeInTx(
			networkCreate,
			createdNetworkId,
			ctx,
			tx,
		)

		created = true
	})

	return networkCreateResult{
		Created:        created,
		NetworkId:      createdNetworkId,
		NetworkName:    networkCreate.NetworkName,
		UserId:         createdUserId,
		IsPro:          isPro,
		giftRedemption: giftRedemption,
		refusalStatus:  refusalStatus,
		refusalMessage: refusalMessage,
	}

}

// Every name a seedphrase sign-up drew was held by another network or in its
// reclaim cooldown.
var errSeedphraseNetworkNamesTaken = errors.New("every drawn network name is taken")

/**
 * network create seedphrase
 */
// Creates the network under a drawn name, drawing again while another
// network holds it or it is in its reclaim cooldown: the name is written
// through RaiseNetworkNameWrite, so a collision rolls the attempt back whole
// (user, seedphrase, network, referral code and balance code) rather than
// failing the sign-up, and the next attempt draws a new name. Returns the name
// created, the draw's error, or errSeedphraseNetworkNamesTaken after
// settings.NameAttempts draws.
func networkCreateSeedphrase(
	ctx context.Context,
	networkCreate *NetworkCreateArgs,
	settings *NetworkCreateSeedphraseSettings,
) (networkCreateResult, error) {
	for attempt := 0; attempt < max(1, settings.NameAttempts); attempt += 1 {
		networkName, err := settings.GenerateName()
		if err != nil {
			return networkCreateResult{}, err
		}

		created := false
		// the drawn name is in its reclaim cooldown
		reclaimed := false
		var createdNetworkId server.Id
		var createdUserId server.Id
		var seedphrase string
		isPro := false
		var giftRedemption *GiftRedemption

		taken := NetworkNameTx(ctx, func(tx server.PgTx) {
			// a rerun starts over
			isPro = false
			giftRedemption = nil
			createdUserId = server.NewId()
			createdNetworkId = server.NewId()

			// a name another network just released is drawn again, as a
			// held one is
			reclaimed = networkNameInReclaimCooldown(ctx, tx, networkName)
			if reclaimed {
				return
			}

			// generate seedphrase
			entropy, err := bip39.NewEntropy(256)
			server.Raise(err)
			seedphrase, err = bip39.NewMnemonic(entropy)
			server.Raise(err)

			_, err = tx.Exec(
				ctx,
				`INSERT INTO network_user (user_id, user_name, auth_type)
				 VALUES ($1, $2, $3)`,
				createdUserId, networkName, AuthTypeSeedphrase,
			)
			server.Raise(err)

			err = CreateSeedphraseAuthInTx(tx, ctx, createdUserId, seedphrase)
			server.Raise(err)

			RaiseNetworkNameWrite(tx.Exec(
				ctx,
				`INSERT INTO network (network_id, network_name, admin_user_id)
				 VALUES ($1, $2, $3)`,
				createdNetworkId, networkName, createdUserId,
			))

			CreateNetworkReferralCodeInTx(ctx, tx, createdNetworkId)

			isPro, giftRedemption = networkCreateRedeemBalanceCodeInTx(
				networkCreate, createdNetworkId, ctx, tx,
			)

			created = true
		})
		if taken || reclaimed {
			continue
		}

		return networkCreateResult{
			Created:     created,
			NetworkId:   createdNetworkId,
			NetworkName: networkName,
			UserId:      createdUserId,
			Seedphrase:  seedphrase,
			IsPro:       isPro,
			// a gift redeemed at sign-up, for the caller once this commits
			giftRedemption: giftRedemption,
		}, nil
	}
	return networkCreateResult{}, errSeedphraseNetworkNamesTaken
}

/**
 * we use this in all flavors of network create to potentially redeem balance code
 */
// isPro is true only for a Pro gift code, whose year starts now on a new
// network: a data code adds data only, so it never makes the network Pro (nor
// its token's pro claim). An unusable code leaves the network created without
// it, as it always did. A redeemed gift is returned for the caller to finish
// after the create commits (FinishGiftRedemption).
func networkCreateRedeemBalanceCodeInTx(
	networkCreate *NetworkCreateArgs,
	createdNetworkId server.Id,
	ctx context.Context,
	tx server.PgTx,
) (isPro bool, giftRedemption *GiftRedemption) {
	if networkCreate.BalanceCode != nil {
		balanceCode := &RedeemBalanceCodeArgs{
			Secret:    *networkCreate.BalanceCode,
			NetworkId: createdNetworkId,
		}

		// a data code adds its data balance; a gift code adds its year of Pro
		redeemBalanceCode, err := RedeemBalanceCodeInTx(balanceCode, ctx, tx)

		if err == nil && redeemBalanceCode.Error == nil && redeemBalanceCode.gift != nil {
			giftRedemption = redeemBalanceCode.gift
			isPro = !giftRedemption.Queued
		}

	}
	return
}

// The sign-up request as the network-create audit stores it, under
// `network_create` in audit_network_event.event_details: an allowlist of the
// request fields that abuse correlation reads, copied one by one. A field added
// to NetworkCreateArgs is not stored until it is added here, so a new credential
// cannot reach the audit by default. The request's credentials are never
// stored: the password, the sign-in token (`auth_jwt`), the balance code, and
// the wallet's signature and signed message. The json names are the request's,
// so these records read like the rows written before the allowlist, which held
// the whole request until `bringyourctl db scrub-network-create-secrets`
// removed the credentials from them.
type auditNetworkCreateRequest struct {
	UserName string `json:"user_name"`
	// the email or phone number of a password sign-up, as the request sent it
	UserAuth *string `json:"user_auth,omitempty"`
	// the sign-in provider (apple or google) of a sign-in sign-up
	AuthJwtType      *string `json:"auth_jwt_type,omitempty"`
	NetworkName      string  `json:"network_name"`
	Terms            bool    `json:"terms"`
	VerifyUseNumeric bool    `json:"verify_use_numeric"`
	ReferralCode     *string `json:"referral_code,omitempty"`
	ProductUpdates   *bool   `json:"product_updates,omitempty"`
	// the wallet of a wallet sign-up: its address and chain only
	WalletAuth *auditNetworkCreateWallet `json:"wallet_auth,omitempty"`
}

// The wallet of a wallet sign-up as the audit stores it.
type auditNetworkCreateWallet struct {
	PublicKey  string `json:"wallet_address,omitempty"`
	Blockchain string `json:"blockchain,omitempty"`
}

// The event details of a created network: the sign-up request's allowlisted
// fields, and no part of the client's address (owner, 2026-12-10: the audit
// rows are cut to what the device lifecycle needs). The peppered hash of the
// address and its port, which rows written before kept, had no reader; those
// rows leave with AuditNetworkEventExpiration (RemoveOldAuditNetworkEvents).
// Rows written before the hash were rewritten by
// migration_20260807_ScrubTaskAndAuditClientAddresses.
func auditNetworkCreateDetails(
	networkCreate NetworkCreateArgs,
	clientSession *session.ClientSession,
) string {
	type Details struct {
		NetworkCreate auditNetworkCreateRequest `json:"network_create"`
	}

	details := Details{
		NetworkCreate: auditNetworkCreateRequest{
			UserName:         networkCreate.UserName,
			UserAuth:         networkCreate.UserAuth,
			AuthJwtType:      networkCreate.AuthJwtType,
			NetworkName:      networkCreate.NetworkName,
			Terms:            networkCreate.Terms,
			VerifyUseNumeric: networkCreate.VerifyUseNumeric,
			ReferralCode:     networkCreate.ReferralCode,
			ProductUpdates:   networkCreate.ProductUpdates,
		},
	}
	if networkCreate.WalletAuth != nil {
		details.NetworkCreate.WalletAuth = &auditNetworkCreateWallet{
			PublicKey:  networkCreate.WalletAuth.PublicKey,
			Blockchain: networkCreate.WalletAuth.Blockchain,
		}
	}
	detailsJson, err := json.Marshal(details)
	if err != nil {
		panic(err)
	}
	return string(detailsJson)
}

// Records the created network with its sign-up request's allowlisted fields.
func auditNetworkCreate(
	networkCreate NetworkCreateArgs,
	networkId server.Id,
	clientSession *session.ClientSession,
) {
	detailsJsonString := auditNetworkCreateDetails(networkCreate, clientSession)

	auditNetworkEvent := NewAuditNetworkEvent(AuditEventTypeNetworkCreated)
	auditNetworkEvent.NetworkId = networkId
	auditNetworkEvent.EventDetails = &detailsJsonString
	AddAuditEvent(clientSession.Ctx, auditNetworkEvent)
}

// The refusal of a name that is not available: another network holds it or a
// name near it, or the name is reserved (networkNameNearAnotherNetwork), or it
// is in its reclaim cooldown. Network create and every rename (NetworkUpdate)
// answer it.
const networkNameNotAvailableMessage = "Network name not available"

// The unique constraint on network.network_name (postgres's name for the
// table's UNIQUE (network_name)).
const networkNameUniqueConstraint = "network_network_name_key"

// Raised by RaiseNetworkNameWrite in place of a unique violation on
// network.network_name. It is not a database error, so server.Tx rolls the
// transaction back and raises it without a rerun, and NetworkNameTx answers it
// as the name being taken.
var errNetworkNameTaken = errors.New("network name taken")

// Runs a transaction whose callback writes network.network_name through
// RaiseNetworkNameWrite, and reports whether the write met another network
// holding the name. Such a network committed the name after the transaction's
// snapshot, so the callback's own availability check in the same transaction
// could not see it. The transaction is rolled back, so nothing the callback
// wrote remains; every other failure raises as usual.
func NetworkNameTx(ctx context.Context, callback func(server.PgTx)) (taken bool) {
	defer func() {
		if r := recover(); r != nil {
			if err, ok := r.(error); ok && errors.Is(err, errNetworkNameTaken) {
				taken = true
				return
			}
			panic(r)
		}
	}()
	server.Tx(ctx, callback)
	return
}

// Raises the error of a write to network.network_name. A unique violation on
// the name raises errNetworkNameTaken, which NetworkNameTx answers as the name
// being taken.
func RaiseNetworkNameWrite[T any](result T, err error) T {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgerrcode.UniqueViolation && pgErr.ConstraintName == networkNameUniqueConstraint {
		panic(errNetworkNameTaken)
	}
	server.Raise(err)
	return result
}

// Whether a network holds the name, as of the transaction's snapshot. A write
// of the name checks this in its own transaction: a check before it leaves a
// window in which another network takes the name, and the write then meets
// the unique index. A network that commits the name after the snapshot still
// meets the index. A create's insert raises that unique violation and
// server.Tx's rerun repeats this check, which then sees the name; a rename
// answers it at once through RaiseNetworkNameWrite.
func networkNameHeldInTx(ctx context.Context, tx server.PgTx, networkName string) bool {
	held := false
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM network WHERE network_name = $1)`,
		networkName,
	).Scan(&held))
	return held
}

// Replaces the network's entry in the network name search with the name, in
// the caller's transaction, so the database entry commits or rolls back with
// the rename. Network create adds the same entry (the network id, variant 0)
// after its commit. Returns the post that moves the network in this process's
// in-memory index, which the caller runs only once the transaction has
// committed (server.RunPosts); other processes load the committed entry from
// the search's update log.
func IndexNetworkNameInTx(ctx context.Context, tx server.PgTx, networkId server.Id, networkName string) server.PostFunction {
	return networkNameSearch().AddInTxPost(ctx, networkName, networkId, 0, tx)
}

// The near-duplicate name rule: whether the name could pass for another
// network's or for URnetwork's own. It does when the network name search holds
// a network's name within one edit of the name, the name itself included, or a
// name whose skeleton is within one edit of the name's skeleton
// (lookalike.Skeleton: digits drawn as letters, rn for m, vv for w), or when the
// name is reserved (reservedNetworkName). The rule compared raw edits only, so
// a lookalike two edits away (vv for w, rn for m) and names that read as
// URnetwork's own or its support passed. Every path that names a network
// applies the rule. Network create, /auth/network-check and an X sign-up's
// name apply it to every network (exceptNetworkId nil). Every rename
// (NetworkUpdate) applies it to every network but the one it renames
// (exceptNetworkId), so a network may keep its name or correct it by a
// character.
//
// The search keeps each name's skeleton in memory only (createNetworkNameSearch).
// Until this process's search has loaded, the rule waits for it, and raises when
// that takes too long (awaitNetworkNames): it is never answered from the
// database index, which has the names without their skeletons and reads about a
// million entries for each query.
func networkNameNearAnotherNetwork(ctx context.Context, networkName string, exceptNetworkId *server.Id) bool {
	if reservedNetworkName(networkName) {
		return true
	}
	awaitNetworkNames(ctx)
	queries := []string{networkName}
	if skeleton := lookalike.Skeleton(networkName); skeleton != networkName {
		queries = append(queries, skeleton)
	}
	for _, query := range queries {
		if exceptNetworkId == nil {
			if networkNameSearch().AnyAround(ctx, query, 1) {
				return true
			}
			continue
		}
		for networkId := range networkNameSearch().AroundIds(ctx, query, 1) {
			if networkId != *exceptNetworkId {
				return true
			}
		}
	}
	return false
}

// Whether network create may take the name: the text validated to the name
// network create stores (ValidateNetworkName), then for that name the
// near-duplicate rule (networkNameNearAnotherNetwork), then the exact name and
// its reclaim cooldown (networkNameUnavailableInTx), which each create repeats
// in its own transaction. /auth/network-check answers this check too
// (NetworkCheck).
func checkNetworkNameAvailability(
	networkName string,
	clientSession *session.ClientSession,
) (err error) {

	validatedNetworkName, validationErr := ValidateNetworkName(networkName)
	if validationErr != nil {
		err = validationErr
		return
	}

	taken := networkNameNearAnotherNetwork(clientSession.Ctx, validatedNetworkName, nil)

	if taken {
		err = errors.New(networkNameNotAvailableMessage)
		return
	}

	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		err = nil
		if networkNameUnavailableInTx(clientSession.Ctx, tx, validatedNetworkName) {
			err = errors.New(networkNameNotAvailableMessage)
		}
	})

	return err
}

type Network struct {
	NetworkId             *server.Id `json:"network_id"`
	NetworkName           string     `json:"network_name"`
	ContainsProfanity     bool       `json:"contains_profanity"`
	AdminUserId           *server.Id `json:"admin_user_id"`
	GuestUpgradeNetworkId *server.Id `json:"guest_upgrade_network_id"`
}

func GetNetwork(
	clientSession *session.ClientSession,
) *Network {
	var network *Network

	server.Tx(clientSession.Ctx, func(tx server.PgTx) {

		result, err := tx.Query(
			clientSession.Ctx,
			`
			SELECT
				network_id,
				network_name,
				admin_user_id,
				guest_upgrade_network_id,
				contains_profanity
			FROM network
			WHERE network_id = $1
		`,
			clientSession.ByJwt.NetworkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {

				network = &Network{}

				server.Raise(result.Scan(
					&network.NetworkId,
					&network.NetworkName,
					&network.AdminUserId,
					&network.GuestUpgradeNetworkId,
					&network.ContainsProfanity,
				))
			}
		})

	})

	return network
}

/**
 * todo - better password validation
 */
func passwordValid(password string) bool {
	if len(password) < MinPasswordLength {
		return false
	}
	return true
}

/**
 * ===
 * Testing util functions
 * ===
 */
func Testing_CreateNetwork(
	ctx context.Context,
	networkId server.Id,
	networkName string,
	adminUserId server.Id,
) (userAuth string) {
	userAuth = fmt.Sprintf("%s@bringyour.com", networkId)
	password := "password"

	passwordSalt := createPasswordSalt()
	passwordHash := computePasswordHashV1([]byte(password), passwordSalt)

	// FIXME this lib is not thread safe
	// containsProfanity := goaway.IsProfane(networkName)
	containsProfanity := false

	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network (network_id, network_name, admin_user_id, contains_profanity)
				VALUES ($1, $2, $3, $4)
			`,
			networkId,
			networkName,
			adminUserId,
			containsProfanity,
		))

		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_user (user_id, user_name, auth_type, user_auth, password_hash, password_salt)
				VALUES ($1, $2, $3, $4, $5, $6)
			`,
			adminUserId,
			"test",
			AuthTypePassword,
			userAuth,
			passwordHash,
			passwordSalt,
		))

		addUserAuthInTx(
			tx,
			&AddUserAuthArgs{
				UserId:       adminUserId,
				UserAuth:     &userAuth,
				PasswordHash: passwordHash,
				PasswordSalt: passwordSalt,
				Verified:     true,
			}, ctx,
		)
	})

	return
}

// Inserts a network_user/network pair shaped exactly like the pre-removal
// networkCreateGuest function used to create: auth_type='guest', no user_auth,
// no password, no rows in any auth table. Guest signup is retired, but rows
// shaped like this still exist in production and this fork's code must not
// mistreat them.
func Testing_CreateLegacyGuestNetwork(ctx context.Context, networkId server.Id, userId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_user (user_id, user_name, auth_type) VALUES ($1, $2, $3)`,
			userId, "guest", "guest",
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`,
			networkId, "g"+networkId.String(), userId,
		))
	})
}

func Testing_CreateNetworkByWallet(
	ctx context.Context,
	networkId server.Id,
	networkName string,
	adminUserId server.Id,
	publicKey string,
	signature string,
	message string,
) {
	walletArgs := &AddWalletAuthArgs{
		WalletAuth: &WalletAuthArgs{
			PublicKey:  publicKey,
			Signature:  signature,
			Message:    message,
			Blockchain: AuthTypeSolana,
		},
		UserId: adminUserId,
	}
	server.Raise(validateWalletAuth(walletArgs.WalletAuth))
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network (network_id, network_name, admin_user_id)
				VALUES ($1, $2, $3)
			`,
			networkId,
			networkName,
			adminUserId,
		))

		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_user (user_id, user_name, auth_type, wallet_address, wallet_blockchain)
				VALUES ($1, $2, $3, $4, $5)
			`,
			adminUserId,
			"test",
			AuthTypeSolana,
			publicKey,
			AuthTypeSolana,
		))

		server.Raise(addWalletAuthInTx(tx, walletArgs, ctx))
	})

}

func Testing_CreateGuestNetwork(
	ctx context.Context,
	networkId server.Id,
	networkName string,
	adminUserId server.Id,
) {

	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network (network_id, network_name, admin_user_id)
				VALUES ($1, $2, $3)
			`,
			networkId,
			networkName,
			adminUserId,
		))

		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_user (user_id, user_name, auth_type)
				VALUES ($1, $2, $3)
			`,
			adminUserId,
			"test",
			AuthTypeGuest,
		))

	})

}

func Testing_CreateNetworkSso(
	networkId server.Id,
	userId server.Id,
	authJwt AuthJwt,
	// authJwtType SsoAuthType,
	ctx context.Context,
) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network (network_id, network_name, admin_user_id)
				VALUES ($1, $2, $3)
			`,
			networkId,
			"network_name",
			userId,
		))

		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_user (user_id, user_name, auth_type)
				VALUES ($1, $2, $3)
			`,
			userId,
			"user_name",
			AuthTypeGoogle,
		))

		addSsoAuth(
			&AddSsoAuthArgs{
				ParsedAuthJwt: authJwt,
				AuthJwt:       "",
				AuthJwtType:   authJwt.AuthType,
				UserId:        userId,
			},
			ctx,
		)
	})

}

// FindNetworkByName resolves a network by the name the apps display. The name is
// normalized the same way network creation normalizes it (ValidateNetworkName:
// trimmed, lower-cased, spaces to dashes), so the match is case-insensitive and
// exact -- unlike NetworkCheck, which is a sign-up similarity check and reads a
// name within a few characters of an existing one as taken.
//
// Used by the unauthenticated buy-data checkout to apply purchased data to a
// named network. Unknown or malformed name: nil id, empty name, nil error.
func FindNetworkByName(ctx context.Context, networkName string) (networkId *server.Id, name string) {
	validated, err := ValidateNetworkName(networkName)
	if err != nil {
		return nil, ""
	}
	server.Tx(ctx, func(tx server.PgTx) {
		result, err := tx.Query(
			ctx,
			`SELECT network_id, network_name FROM network WHERE network_name = $1`,
			validated,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var id server.Id
				server.Raise(result.Scan(&id, &name))
				networkId = &id
			}
		})
	})
	return
}

// GetNetworkAdminUserAuth returns a network's name and its admin user's login
// (an email or a phone number, as stored), for a note to a network that was
// bought data for by name. ok = false when the network does not exist; userAuth
// is empty for an admin with no email or phone login (wallet, seed phrase).
func GetNetworkAdminUserAuth(ctx context.Context, networkId server.Id) (networkName string, userAuth string, ok bool) {
	server.Db(ctx, func(conn server.PgConn) {
		networkName, userAuth, ok = getNetworkAdminUserAuth(ctx, conn, networkId)
	})
	return
}

// The network's name and admin login read on the caller's transaction, for a
// note written in the transaction that owes it.
func GetNetworkAdminUserAuthInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (networkName string, userAuth string, ok bool) {
	return getNetworkAdminUserAuth(ctx, tx, networkId)
}

// The network's name and admin login, read with `query`.
func getNetworkAdminUserAuth(ctx context.Context, query server.PgCanQuery, networkId server.Id) (networkName string, userAuth string, ok bool) {
	result, err := query.Query(
		ctx,
		`
		SELECT network.network_name, network_user.user_auth
		FROM network
		LEFT JOIN network_user ON network_user.user_id = network.admin_user_id
		WHERE network.network_id = $1
		`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var adminUserAuth *string
			server.Raise(result.Scan(&networkName, &adminUserAuth))
			if adminUserAuth != nil {
				userAuth = *adminUserAuth
			}
			ok = true
		}
	})
	return
}

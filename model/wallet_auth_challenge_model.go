package model

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/solana-foundation/solana-go/v2"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
)

const (
	WalletAuthChallengeLifetime = 5 * time.Minute
	// The signed timestamp is the one the SERVER issued (UseWalletAuthChallenge
	// requires it to equal the stored create_time exactly), so there is no
	// client clock in this protocol and this skew cannot absorb one. It only
	// pads the wall-clock sanity check either side of the challenge lifetime,
	// which is the real gate.
	WalletAuthChallengeSkewPast = 1 * time.Minute
	// Same reasoning in the other direction: there is no client clock to drift,
	// so this only tolerates the server's own time moving backwards (an NTP
	// step between issuing a challenge and verifying it) rather than a
	// client-supplied timestamp.
	WalletAuthChallengeSkewFuture = 1 * time.Minute
	WalletAuthChallengeValueBytes = 32

	// joins a challenge token to the operator it binds to, in the challenge line
	walletAuthChallengeOperatorSeparator = " for "
	// the stored challenge value is at most 128 characters: the 44 of the
	// token, the separator and the domain
	walletAuthOperatorDomainMaxLength = 79
)

// A sign-in challenge names the operator that issued it, so a wallet (a
// miner's hotkey) that signs in to several operators can tell one operator's
// challenge from another's, and a signature over one operator's challenge
// cannot be passed on to sign in at another:
//
//	Sign in to URnetwork
//	Challenge: <token> for <operator domain>
//	Timestamp: <unix seconds>
//
// The domain is this server's WARP_DOMAIN (bringyour.com on main). A client
// asks for a bound challenge by naming the operator; one that names none gets
// the challenge without an operator until walletAuthUnboundChallengeEnd, which
// every client from before bound challenges reads. From then on every
// challenge is bound and a signed challenge that names no operator is refused.
// The apps, the web app and the sdk accept the bound form: they read the
// challenge line as any non-empty value.
var walletAuthUnboundChallengeEnd = time.Date(2027, time.January, 12, 0, 0, 0, 0, time.UTC)

// What a challenge is issued for. A sign-in challenge proves a wallet to sign
// in or to create a network. A subnet wallet challenge proves the coldkey a
// network sets as its subnet payout wallet (POST /sn/wallet), and an add
// challenge the wallet a network adds as a sign-in method (POST
// /auth/add-auth). Those two are issued only to an authenticated network, and
// only that network can use them, each only for its own purpose. No challenge
// is ever taken for another purpose, so a signature made for one cannot be
// used for another, and a challenge issued to one network, or a sign-in
// challenge anyone can ask for their own wallet, cannot change another
// network's wallets.
const (
	WalletAuthChallengePurposeSignIn = ""
	// the request's purpose for it, which the apps' wallet sessions, ur.io and
	// the miner send (sdk BittensorWalletPurposeConnect)
	WalletAuthChallengePurposeSnWallet = "connect"
	// the request's purpose for it, which the apps' wallet sessions and the
	// apps' and ur.io's other wallet adds send (sdk BittensorWalletPurposeAdd)
	WalletAuthChallengePurposeAddSignIn = "add"
	// a Seeker or Saga token holder verify (POST /account/wallets/verify-seeker)
	WalletAuthChallengePurposeSeeker = "seeker"
)

// The purpose a request names: a subnet wallet challenge for "connect", an
// add challenge for "add", a Seeker verify challenge for "seeker", and a
// sign-in challenge for every other value (the apps also name "login",
// "create" and "consent"), as before purposes were kept.
func walletAuthChallengePurpose(requested *string) string {
	if requested == nil {
		return WalletAuthChallengePurposeSignIn
	}
	switch purpose := strings.TrimSpace(*requested); purpose {
	case WalletAuthChallengePurposeSnWallet, WalletAuthChallengePurposeAddSignIn, WalletAuthChallengePurposeSeeker:
		return purpose
	default:
		return WalletAuthChallengePurposeSignIn
	}
}

// Whether a challenge request names a purpose that is issued only to the
// caller's network, so the request is authenticated.
func WalletAuthChallengeWantsCaller(requested *string) bool {
	return walletAuthChallengePurpose(requested) != WalletAuthChallengePurposeSignIn
}

type WalletAuthChallengeArgs struct {
	WalletAddress *string `json:"wallet_address,omitempty"`
	Blockchain    *string `json:"blockchain,omitempty"`
	// The operator the client means to sign in to: its domain, or the API
	// host it reached. A domain outside this operator's is refused. The
	// challenge names this operator's domain.
	Operator *string `json:"operator,omitempty"`
	// "connect" for a subnet wallet challenge, "add" for an add challenge,
	// else a sign-in challenge (walletAuthChallengePurpose)
	Purpose *string `json:"purpose,omitempty"`
	// The authenticated network a subnet wallet or add challenge is issued to,
	// from the caller's session, never from the request body. Without one such
	// a challenge is refused.
	NetworkId *server.Id `json:"-"`
}

// WalletAuthChallengeResult carries everything a wallet needs to sign in.
//
// MessageTemplate is the complete signable payload, not a template with holes:
// the challenge and the timestamp are already interpolated into it, and the
// client must hand those exact bytes to the wallet and submit them back
// unmodified as `wallet_message`. Challenge and Timestamp are the same two
// values broken out, for clients that want to display or check them; a client
// must never rebuild the message from them, because any difference in
// spacing, line endings or ordering fails `400 invalid message format`.
//
// There is no scannable payload here, and deliberately so. A WalletConnect
// pairing QR encodes a relay topic and a symmetric key -- it structurally
// cannot carry an application payload, so the challenge and the timestamp
// reach the wallet AFTER pairing, as the polkadot_signMessage (or Solana
// signMessage) request the client builds from MessageTemplate. Putting a live
// challenge value in a scannable URL would also publish it outside the TLS
// session it was issued in. If a login QR is ever wanted, it must encode a
// pairing or hand-off reference, never this payload.
type WalletAuthChallengeResult struct {
	// the challenge line's value: the token, and for a bound challenge
	// " for " and the operator's domain
	Challenge       string `json:"challenge"`
	Timestamp       int64  `json:"timestamp"`
	ExpiresIn       int64  `json:"expires_in"`
	MessageTemplate string `json:"message_template"`
	// the operator the challenge is bound to; empty for an unbound challenge
	Operator string `json:"operator,omitempty"`
	// this server registers a wallet's double key and asks for its signature
	// from then on (wallet_auth_double_key.go). ur signs no agent up without
	// it: a server that does not know the field would drop the key it is sent
	// and leave the network on the wallet's signature alone.
	DoubleKey bool                            `json:"double_key,omitempty"`
	Error     *WalletAuthChallengeResultError `json:"error,omitempty"`
}

type WalletAuthChallengeResultError struct {
	Message string `json:"message"`
}

// This operator's domain, as sign-in challenges name it, or "" when the
// server has none (a development host without WARP_DOMAIN), which issues and
// accepts only unbound challenges.
func walletAuthOperatorDomain() string {
	domain, err := server.Domain()
	if err != nil {
		return ""
	}
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	if !validWalletAuthOperatorDomain(domain) {
		glog.Errorf("[wallet auth]WARP_DOMAIN %q is not a DNS name of at most %d characters; sign-in challenges are not bound", domain, walletAuthOperatorDomainMaxLength)
		return ""
	}
	return domain
}

// Lowercase labels of letters, digits and inner hyphens; at least two labels,
// a top-level label that is not all digits, and short enough to store.
func validWalletAuthOperatorDomain(domain string) bool {
	if len(domain) == 0 || len(domain) > walletAuthOperatorDomainMaxLength {
		return false
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, character := range label {
			if !(character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || character == '-') {
				return false
			}
		}
	}
	return strings.Trim(labels[len(labels)-1], "0123456789") != ""
}

// The operator a new challenge binds to, or "" for an unbound one. A client
// that names an operator gets a challenge bound to this one, unless the name is
// a domain outside this operator's (an address or a loopback name says nothing
// about which operator it reached). A client that names none gets an unbound
// challenge until walletAuthUnboundChallengeEnd.
func walletAuthChallengeOperator(requested string, domain string, now time.Time) (string, error) {
	requested = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(requested)), ".")
	switch {
	case requested == "":
		if domain == "" || now.Before(walletAuthUnboundChallengeEnd) {
			return "", nil
		}
		return domain, nil
	case domain == "":
		return "", errors.New("400 this operator has no domain to bind a sign-in challenge to")
	case requested == "localhost" || net.ParseIP(requested) != nil:
		return domain, nil
	case requested != domain && !strings.HasSuffix(requested, "."+domain):
		return "", fmt.Errorf("400 this operator is %s, not %s", domain, requested)
	}
	return domain, nil
}

// Whether a signed challenge may sign in here: one bound to this operator, or
// one bound to none before walletAuthUnboundChallengeEnd (or on a server with
// no domain). Its message must still be the exact one issued, which the
// stored challenge value enforces.
func checkWalletAuthChallengeOperator(challengeValue string, domain string, now time.Time) error {
	token, operator, bound := strings.Cut(challengeValue, walletAuthChallengeOperatorSeparator)
	switch {
	case !bound && (domain == "" || now.Before(walletAuthUnboundChallengeEnd)):
		return nil
	case !bound:
		return fmt.Errorf("400 the challenge names no operator; sign-in challenges name their operator since %s", walletAuthUnboundChallengeEnd.Format("2006-01-02"))
	case token == "" || strings.Contains(operator, " "):
		return errors.New("400 invalid message format")
	case domain == "":
		return fmt.Errorf("400 the challenge is for the operator %s, and this operator has no domain", operator)
	case operator != domain:
		return fmt.Errorf("400 the challenge is for the operator %s, not this operator %s", operator, domain)
	}
	return nil
}

func CreateWalletAuthChallenge(
	args WalletAuthChallengeArgs,
	ctx context.Context,
) *WalletAuthChallengeResult {
	now := server.NowUtc()
	expire := now.Add(WalletAuthChallengeLifetime)

	requestedOperator := ""
	if args.Operator != nil {
		requestedOperator = *args.Operator
	}
	operator, err := walletAuthChallengeOperator(requestedOperator, walletAuthOperatorDomain(), now)
	if err != nil {
		return &WalletAuthChallengeResult{
			Error: &WalletAuthChallengeResultError{
				Message: err.Error(),
			},
		}
	}

	// a subnet wallet or add challenge is issued to the caller's network, so
	// only a signed-in caller gets one. Not a 401: a client reads that as its
	// own sign-in having ended.
	purpose := walletAuthChallengePurpose(args.Purpose)
	// NULL for a sign-in challenge
	var storedPurpose *string
	var networkId *server.Id
	if purpose != WalletAuthChallengePurposeSignIn {
		storedPurpose = &purpose
		if args.NetworkId == nil || *args.NetworkId == (server.Id{}) {
			return &WalletAuthChallengeResult{
				Error: &WalletAuthChallengeResultError{
					Message: "403 this wallet challenge is issued only to a signed-in network; sign in and ask again",
				},
			}
		}
		networkId = args.NetworkId
	}

	challengeBytes := make([]byte, WalletAuthChallengeValueBytes)
	if _, err := rand.Read(challengeBytes); err != nil {
		glog.Errorf("Failed to generate wallet auth challenge: %v", err)
		return &WalletAuthChallengeResult{
			Error: &WalletAuthChallengeResultError{
				Message: "failed to generate challenge",
			},
		}
	}
	challengeValue := base64.URLEncoding.EncodeToString(challengeBytes)
	if operator != "" {
		// the stored value is the whole challenge line, so a signed message
		// with the operator taken out or changed finds no challenge
		challengeValue += walletAuthChallengeOperatorSeparator + operator
	}

	blockchainStr := ""
	if args.Blockchain != nil {
		blockchainStr = strings.TrimSpace(*args.Blockchain)
	}
	if blockchainStr == "" {
		blockchainStr = SOL.String()
	}
	// Wallet authentication supports Solana and Bittensor (TAO); other
	// chains are not yet supported for wallet auth challenges.
	parsedBlockchain, err := ParseBlockchain(blockchainStr)
	if err != nil || (parsedBlockchain != SOL && parsedBlockchain != TAO) {
		return &WalletAuthChallengeResult{
			Error: &WalletAuthChallengeResultError{
				Message: "400 unsupported blockchain for wallet authentication",
			},
		}
	}
	blockchain := parsedBlockchain.String()

	var walletAddress *string
	if args.WalletAddress != nil {
		w := strings.TrimSpace(*args.WalletAddress)
		if w != "" {
			// Validate early for clear 400; duplicated inside VerifySignature chain verifiers.
			validAddress := false
			switch parsedBlockchain {
			case SOL:
				_, addrErr := solana.PublicKeyFromBase58(w)
				validAddress = addrErr == nil
			case TAO:
				validAddress = IsValidBittensorAddress(w)
			}
			if !validAddress {
				return &WalletAuthChallengeResult{
					Error: &WalletAuthChallengeResultError{
						Message: "400 invalid wallet address",
					},
				}
			}
			walletAddress = &w
		}
	}

	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO wallet_auth_challenge (
					challenge_id,
					challenge_value,
					wallet_address,
					blockchain,
					create_time,
					expire_time,
					used,
					purpose,
					network_id
				)
				VALUES ($1, $2, $3, $4, $5, $6, false, $7, $8)
			`,
			server.NewId(),
			challengeValue,
			walletAddress,
			blockchain,
			now,
			expire,
			storedPurpose,
			networkId,
		))
	})

	message := FormatWalletAuthChallengeMessage(challengeValue, now.Unix())

	return &WalletAuthChallengeResult{
		Challenge:       challengeValue,
		Timestamp:       now.Unix(),
		ExpiresIn:       int64(WalletAuthChallengeLifetime / time.Second),
		MessageTemplate: message,
		Operator:        operator,
		DoubleKey:       server.SidecarWalletDoubleKeyLinked(),
	}
}

// FormatWalletAuthChallengeMessage builds the exact text the wallet signs:
// three LF-separated lines carrying the challenge (for a bound challenge, the
// token and the operator) and the server timestamp.
// The server returns the finished string as WalletAuthChallengeResult
// .MessageTemplate, so a client never needs to build it -- but any client
// that does (the dashboard hook, the apps' wallet sheets, the SDK) must match
// this byte for byte, because parseWalletAuthChallengeMessage is its strict
// inverse and rejects anything else with `400 invalid message format`.
// Changing this format is a breaking wire change for every signer.
func FormatWalletAuthChallengeMessage(challenge string, timestamp int64) string {
	return fmt.Sprintf("Sign in to URnetwork\nChallenge: %s\nTimestamp: %d", challenge, timestamp)
}

// parseWalletAuthChallengeMessage is the inverse of FormatWalletAuthChallengeMessage.
// It returns the embedded challenge and timestamp so the server can look up the row.
func parseWalletAuthChallengeMessage(message string) (challenge string, timestamp int64, err error) {
	parts := strings.SplitN(message, "\n", 3)
	if len(parts) != 3 ||
		parts[0] != "Sign in to URnetwork" ||
		!strings.HasPrefix(parts[1], "Challenge: ") ||
		!strings.HasPrefix(parts[2], "Timestamp: ") {
		return "", 0, errors.New("invalid message format")
	}
	challenge = strings.TrimPrefix(parts[1], "Challenge: ")
	tsStr := strings.TrimPrefix(parts[2], "Timestamp: ")
	timestamp, err = strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return "", 0, errors.New("invalid timestamp in message")
	}
	return challenge, timestamp, nil
}

// The purpose a message's challenge was issued for, and whether the message
// is an issued challenge at all: a message that is not challenge text, or
// names no challenge this server issued, reads no database row beyond the
// lookup and reports false. Used or expired challenges still report their
// purpose, so a replay is recognized as one.
func WalletAuthChallengeIssuedPurpose(ctx context.Context, message string) (purpose string, issued bool) {
	challengeValue, _, err := parseWalletAuthChallengeMessage(message)
	if err != nil {
		return "", false
	}
	server.Db(ctx, func(conn server.PgConn) {
		var issuedPurpose *string
		err := conn.QueryRow(
			ctx,
			`SELECT purpose FROM wallet_auth_challenge WHERE challenge_value = $1`,
			challengeValue,
		).Scan(&issuedPurpose)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		server.Raise(err)
		issued = true
		if issuedPurpose != nil {
			purpose = *issuedPurpose
		}
	})
	return
}

type UseWalletAuthChallengeArgs struct {
	Blockchain string
	PublicKey  string
	Message    string
	Signature  string
	// what the challenge must have been issued for: WalletAuthChallengePurposeSignIn
	// (the zero value) for a sign-in and a network create;
	// WalletAuthChallengePurposeSnWallet for a subnet wallet set and
	// WalletAuthChallengePurposeAddSignIn for a sign-in method add, each with
	// NetworkId the caller's network
	Purpose   string
	NetworkId *server.Id
	// WalletAuthArgs' pair, empty for a request that sends none
	DoublePublicKey string
	DoubleSignature string
}

type UseWalletAuthChallengeResult struct {
	Valid bool
	// a signature that decoded cleanly but does not verify for PublicKey over
	// Message (`401 invalid signature`), as distinct from malformed input and a
	// wrong, used or expired challenge. An sr25519 signature cannot be
	// recovered to the key that made it, so this cannot say which key (or
	// which text) was signed, only that it was not this address over this
	// message.
	SignatureMismatch bool
	// a challenge issued for another purpose (a sign-in challenge for a payout
	// wallet or a wallet add, or any other pair), or a payout wallet or add
	// challenge issued to another network. It is left unused.
	NotIssuedForThisUse bool
	// the double key whose signature verified beside the wallet's, nil for a
	// request that sent none. Set only when Valid.
	DoublePublicKey []byte
	Error           *WalletAuthChallengeResultError
}

// The stable `error.code` of a wallet sign-in, network create or add-auth
// refusal for a signature that decoded cleanly but does not verify for the
// address over the challenge (`SignatureMismatch`). With manual entry
// (TAO.com) it means the wallet signed with another account than the address
// entered. Every other wallet refusal has no code.
const WalletAuthErrorCodeSignatureMismatch = "signature_mismatch"

// the refusal's message, which clients that do not know the code show
const walletAuthSignatureMismatchMessage = "The signature does not match this wallet address. Sign the challenge with this address."

// validateWalletAuth's answer to a signature that decoded but does not verify.
// The text is the one this refusal has always had; AddAuth tells it apart with
// errors.Is to answer with the code.
var errWalletSignatureMismatch = errors.New("401 invalid signature")

func UseWalletAuthChallenge(
	args *UseWalletAuthChallengeArgs,
	ctx context.Context,
) (*UseWalletAuthChallengeResult, error) {
	blockchainStr := strings.TrimSpace(args.Blockchain)
	if blockchainStr == "" {
		blockchainStr = SOL.String()
	}
	parsedBlockchain, err := ParseBlockchain(blockchainStr)
	if err != nil || (parsedBlockchain != SOL && parsedBlockchain != TAO) {
		return &UseWalletAuthChallengeResult{
			Valid: false,
			Error: &WalletAuthChallengeResultError{Message: "400 unsupported blockchain for wallet authentication"},
		}, nil
	}
	blockchain := parsedBlockchain.String()

	// Validate early for clear 400; duplicated inside VerifySignature chain verifiers.
	validAddress := false
	switch parsedBlockchain {
	case SOL:
		_, addrErr := solana.PublicKeyFromBase58(args.PublicKey)
		validAddress = addrErr == nil
	case TAO:
		validAddress = IsValidBittensorAddress(args.PublicKey)
	}
	if !validAddress {
		return &UseWalletAuthChallengeResult{
			Valid: false,
			Error: &WalletAuthChallengeResultError{Message: "400 invalid wallet address"},
		}, nil
	}

	challengeValue, timestamp, err := parseWalletAuthChallengeMessage(args.Message)
	if err != nil {
		return &UseWalletAuthChallengeResult{
			Valid: false,
			Error: &WalletAuthChallengeResultError{Message: "400 invalid message format"},
		}, nil
	}

	now := server.NowUtc()
	messageTime := time.Unix(timestamp, 0).UTC()

	// Bound this by the advertised lifetime, not by the skew alone. The signed
	// timestamp is always the issuance time (it must equal create_time exactly
	// below), so comparing it against now - skew silently turned the
	// 300 second challenge the api documents and returns as `expires_in` into
	// a ~60 second one, and rejected here -- before signature verification and
	// before the row is even read. A WalletConnect round trip to a phone
	// routinely takes longer than that, which made the failure look like a
	// signing problem. expire_time (checked once the row is loaded) is the
	// real deadline; this stays a cheap pre-database sanity bound.
	if messageTime.Before(now.Add(-(WalletAuthChallengeLifetime + WalletAuthChallengeSkewPast))) {
		return &UseWalletAuthChallengeResult{
			Valid: false,
			Error: &WalletAuthChallengeResultError{Message: "400 challenge timestamp too old"},
		}, nil
	}
	if messageTime.After(now.Add(WalletAuthChallengeSkewFuture)) {
		return &UseWalletAuthChallengeResult{
			Valid: false,
			Error: &WalletAuthChallengeResultError{Message: "400 challenge timestamp too far in the future"},
		}, nil
	}

	isValid, err := VerifySignature(blockchain, args.PublicKey, args.Message, args.Signature)
	if err != nil {
		// A verifier error means the client sent something undecodable, not
		// that the server failed. Returning it here reached the router as an
		// unprefixed error and became a 500 carrying the raw text, while the
		// same malformed input on the Solana path answered a clean 401 --
		// the asymmetry that makes a Bittensor client look server-broken.
		glog.Infof(
			"Wallet challenge signature verification failed: blockchain=%s err=%s",
			blockchain,
			err.Error(),
		)
		message := "401 invalid signature"
		if errors.Is(err, ErrWalletSignatureEncoding) {
			message = "400 invalid signature encoding"
		}
		return &UseWalletAuthChallengeResult{
			Valid: false,
			Error: &WalletAuthChallengeResultError{Message: message},
		}, nil
	}
	if !isValid {
		return &UseWalletAuthChallengeResult{
			Valid:             false,
			SignatureMismatch: true,
			Error:             &WalletAuthChallengeResultError{Message: "401 invalid signature"},
		}, nil
	}

	// asked only once the wallet's own signature verified, so nobody else
	// learns from the answer what the wallet's network holds
	doublePublicKey, err := verifyWalletDoubleSignature(args.PublicKey, args.Message, args.DoublePublicKey, args.DoubleSignature)
	if err != nil {
		return &UseWalletAuthChallengeResult{
			Valid: false,
			Error: &WalletAuthChallengeResultError{Message: err.Error()},
		}, nil
	}

	// a challenge another operator issued, or one naming none once those end,
	// never signs in here, even if this server holds a challenge of that value
	if err := checkWalletAuthChallengeOperator(challengeValue, walletAuthOperatorDomain(), now); err != nil {
		return &UseWalletAuthChallengeResult{
			Valid: false,
			Error: &WalletAuthChallengeResultError{Message: err.Error()},
		}, nil
	}

	var used bool
	var expireTime time.Time
	var createTime time.Time
	var issuedWalletAddress *string
	var issuedBlockchain string
	var issuedPurpose *string
	var issuedNetworkId *server.Id
	var doubleKeyErr error
	server.Tx(ctx, func(tx server.PgTx) {
		result, dbErr := tx.Query(
			ctx,
			`
				SELECT
					used,
					expire_time,
					create_time,
					wallet_address,
					blockchain,
					purpose,
					network_id
				FROM wallet_auth_challenge
				WHERE challenge_value = $1
				FOR UPDATE
			`,
			challengeValue,
		)
		if dbErr != nil {
			server.Raise(dbErr)
		}
		server.WithPgResult(result, dbErr, func() {
			if !result.Next() {
				err = errors.New("challenge not found")
				return
			}
			server.Raise(result.Scan(&used, &expireTime, &createTime, &issuedWalletAddress, &issuedBlockchain, &issuedPurpose, &issuedNetworkId))
		})

		if err != nil {
			return
		}
		// A challenge is used only for what it was issued for, and a subnet
		// wallet or add challenge only by the network it was issued to.
		// Refused before it is spent, so the challenge stays for its own use.
		issuedPurposeValue := WalletAuthChallengePurposeSignIn
		if issuedPurpose != nil {
			issuedPurposeValue = *issuedPurpose
		}
		if issuedPurposeValue != args.Purpose {
			err = errors.New("challenge purpose mismatch")
			return
		}
		if args.Purpose != WalletAuthChallengePurposeSignIn &&
			(issuedNetworkId == nil || args.NetworkId == nil || *issuedNetworkId != *args.NetworkId) {
			err = errors.New("challenge network mismatch")
			return
		}
		if issuedBlockchain != blockchain {
			err = errors.New("challenge blockchain mismatch")
			return
		}
		if issuedWalletAddress != nil && *issuedWalletAddress != args.PublicKey {
			err = errors.New("challenge wallet address mismatch")
			return
		}

		// The message must be the exact one issued for this challenge.
		if messageTime.Unix() != createTime.Unix() {
			err = errors.New("challenge timestamp mismatch")
			return
		}
		// Then allow small clock skew relative to challenge creation time.
		// Unreachable while the equality check above stands -- it already
		// forced a sub-second delta, and these bounds are a minute wide.
		// Kept as the backstop that would matter if that equality were ever
		// relaxed to a tolerance.
		if messageTime.Before(createTime.Add(-WalletAuthChallengeSkewPast)) ||
			messageTime.After(createTime.Add(WalletAuthChallengeSkewFuture)) {
			err = errors.New("challenge timestamp outside allowed skew")
			return
		}

		if used {
			err = errors.New("challenge already used")
			return
		}

		if server.NowUtc().After(expireTime) {
			err = errors.New("challenge expired")
			return
		}

		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE wallet_auth_challenge
				SET used = true,
					wallet_address = $2,
					blockchain = $3
				WHERE challenge_value = $1
			`,
			challengeValue,
			args.PublicKey,
			blockchain,
		))

		// the wallet's own signature is not enough where its network
		// registered a double key. The challenge is spent either way.
		doubleKeyErr = checkWalletDoubleKeyInTx(ctx, tx, args.PublicKey, doublePublicKey)
	})

	if err != nil {
		code := "401"
		notIssuedForThisUse := false
		switch err.Error() {
		case "challenge purpose mismatch", "challenge network mismatch":
			code = "403"
			notIssuedForThisUse = true
		case "challenge already used", "challenge expired":
			code = "403"
		case "challenge timestamp mismatch", "challenge timestamp outside allowed skew", "challenge blockchain mismatch", "challenge wallet address mismatch":
			code = "400"
		}
		return &UseWalletAuthChallengeResult{
			Valid:               false,
			NotIssuedForThisUse: notIssuedForThisUse,
			Error:               &WalletAuthChallengeResultError{Message: fmt.Sprintf("%s %s", code, err.Error())},
		}, nil
	}

	if doubleKeyErr != nil {
		return &UseWalletAuthChallengeResult{
			Valid: false,
			Error: &WalletAuthChallengeResultError{Message: doubleKeyErr.Error()},
		}, nil
	}

	return &UseWalletAuthChallengeResult{Valid: true, DoublePublicKey: doublePublicKey}, nil
}

// Removes the wallet challenge attempts made before minTime. An attempt is
// counted only within WalletAuthChallengeAttemptLookback, and is removed once
// past it (owner, 2026-12-10: a rate limit keeps an address hash no longer than
// its window needs): the sweep (taskworker RemoveExpiredWalletAuthChallenges)
// runs every lookback with minTime a lookback ago.
func RemoveExpiredWalletAuthChallengeAttempts(ctx context.Context, minTime time.Time) (removedCount int64) {
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM wallet_auth_challenge_attempt
				WHERE attempt_time < $1
			`,
			minTime.UTC(),
		))
		removedCount = tag.RowsAffected()
	})
	return
}

func RemoveExpiredWalletAuthChallenges(ctx context.Context, minTime time.Time) {
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM wallet_auth_challenge
				WHERE expire_time < $1
			`,
			minTime.UTC(),
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM wallet_auth_challenge_attempt
				WHERE attempt_time < $1
			`,
			minTime.UTC(),
		))
	})
}

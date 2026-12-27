package model

// A team's own keys at its IdP, for client authentication by a signed assertion
// (§7.6's private_key_jwt; RFC 7523 §2.2, OpenID Connect Core §9). api signs for
// the team, and the IdP reads the public keys at the team's address:
//
//	POST /network/idp-key               makes the team's first key, used at once,
//	                                    or with next the one that takes over
//	POST /network/idp-key-use           the next key takes over
//	GET  /auth/sso/keys/<network_id>    the public keys, as a JSON Web Key Set
//	                                    (controller/network_idp_key_controller.go)
//
// one key   a team's IdPs all know it by the same keys, and no other team's IdP
//           does: an assertion that one team's IdP receives is worth nothing at
//           another's
//
// rotation  a key is next, used or past. The next one is published beside the
//           used one before anything is signed with it, so an IdP that keeps a
//           copy of the address has it when it takes over. The one before stays
//           published for PastDuration, for the copies and the assertions on
//           their way. Reads leave it out from its end_time, and the hourly
//           account expiry deletes its row
//
// sealed    the private key is PKCS #8, sealed as a client secret is, under the
//           same vault key, bound to its network and key. It leaves this file
//           only as a signature
//
// The keys belong to the team, not to an IdP: they stay when an IdP goes, and go
// with the team.

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"net/http"
	"time"

	"github.com/go-jose/go-jose/v4"
	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

func init() {
	session.RegisterAdminCommandRouteWithBodyCheck(http.MethodPost, "/network/idp-key", func(body []byte) error {
		if !adminCommandBodyNames(body, &NetworkIdpKeyArgs{}, "next") {
			return errors.New("A new key's command names next alone, true or false.")
		}
		return nil
	})
	session.RegisterAdminCommandRouteWithBodyCheck(http.MethodPost, "/network/idp-key-use", func(body []byte) error {
		args := &NetworkIdpKeyUseArgs{}
		if !adminCommandBodyNames(body, args, "key_id") || args.KeyId == (server.Id{}) {
			return errors.New("This command names key_id alone.")
		}
		return nil
	})
}

type NetworkIdpKeySettings struct {
	// The modulus of a new key. Every IdP takes RS256 with 2048 bits, which
	// OpenID Connect Core makes each one support.
	RsaBits int
	// How long the used key stays published after the next one took over.
	PastDuration time.Duration
	// The keys a team publishes at once, past ones included: the next one waits
	// until one of them went.
	MaxCount int
}

func DefaultNetworkIdpKeySettings() *NetworkIdpKeySettings {
	return &NetworkIdpKeySettings{
		RsaBits:      2048,
		PastDuration: 24 * time.Hour,
		MaxCount:     8,
	}
}

// Where a team's public keys are read; its network_id follows.
const NetworkIdpKeysPath = "/auth/sso/keys/"

// How a key stands.
const (
	NetworkIdpKeyStateNext = "next"
	NetworkIdpKeyStateUsed = "used"
	NetworkIdpKeyStatePast = "past"
)

// The admin events of the keys, and their target.
const (
	AdminEventActionIdpKeyMake = "idp.key_make"
	AdminEventActionIdpKeyUse  = "idp.key_use"
	AdminEventTargetIdpKey     = "idp_key"
)

const (
	networkIdpKeyGoneMessage        = "The team has no such key that waits."
	networkIdpKeyWaitsMessage       = "A new key waits already. Use that one first."
	networkIdpKeyNoneMessage        = "Make the team's sign-in key first."
	networkIdpKeyLimitMessage       = "The team changed its key too often today. Try again tomorrow."
	networkIdpKeyUnavailableMessage = "This server makes no sign-in keys."
)

// Why a change of the keys was refused (NetworkIdpChangeError.Code).
const (
	NetworkIdpErrorKeyGone        = "key_gone"
	NetworkIdpErrorKeyWaits       = "key_waits"
	NetworkIdpErrorKeyNone        = "key_none"
	NetworkIdpErrorKeyLimit       = "key_limit"
	NetworkIdpErrorKeyUnavailable = "key_unavailable"
)

func init() {
	for message, code := range map[string]string{
		networkIdpKeyGoneMessage:        NetworkIdpErrorKeyGone,
		networkIdpKeyWaitsMessage:       NetworkIdpErrorKeyWaits,
		networkIdpKeyNoneMessage:        NetworkIdpErrorKeyNone,
		networkIdpKeyLimitMessage:       NetworkIdpErrorKeyLimit,
		networkIdpKeyUnavailableMessage: NetworkIdpErrorKeyUnavailable,
	} {
		networkIdpErrorCodes[message] = code
	}
}

type NetworkIdpKeyArgs struct {
	// the key that takes over from the used one; false makes the team's first,
	// and changes nothing where it has one
	Next bool `json:"next"`
}

type NetworkIdpKeyUseArgs struct {
	KeyId server.Id `json:"key_id"`
}

// One of the team's keys as its Owners and Admins see it.
type NetworkTeamIdpKey struct {
	KeyId server.Id `json:"key_id"`
	// one of NetworkIdpKeyState*
	State      string    `json:"state"`
	CreateTime time.Time `json:"create_time"`
	// a past key's: when it stops being published
	EndTime *time.Time `json:"end_time,omitempty"`
	// the public half, for an IdP that takes no address
	PublicKeyPem string `json:"public_key_pem"`
}

// A key as network_idp_key holds it, its private half still sealed.
type networkIdpKey struct {
	keyId     server.Id
	networkId server.Id
	// PKCS #8, sealed
	privateKeyCiphertext []byte
	// DER SubjectPublicKeyInfo
	publicKey  []byte
	createTime time.Time
	useTime    *time.Time
	endTime    *time.Time
}

func (self *networkIdpKey) state() string {
	switch {
	case self.endTime != nil:
		return NetworkIdpKeyStatePast
	case self.useTime != nil:
		return NetworkIdpKeyStateUsed
	default:
		return NetworkIdpKeyStateNext
	}
}

// What a key's private half is sealed to: its use, its network and itself, so
// one moved to another row, and a client secret put here, does not open.
func networkIdpKeyBoundTo(networkId server.Id, keyId server.Id) []byte {
	return append(append([]byte("network_idp_key"), networkId.Bytes()...), keyId.Bytes()...)
}

func newNetworkIdpKey(sealKey []byte, networkId server.Id, now time.Time, settings *NetworkIdpKeySettings) (*networkIdpKey, error) {
	privateKey, err := rsa.GenerateKey(rand.Reader, settings.RsaBits)
	if err != nil {
		return nil, err
	}
	privateKeyDer, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return nil, err
	}
	defer clear(privateKeyDer)
	publicKeyDer, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		return nil, err
	}
	self := &networkIdpKey{
		keyId:      server.NewId(),
		networkId:  networkId,
		publicKey:  publicKeyDer,
		createTime: now,
	}
	self.privateKeyCiphertext, err = sealNetworkIdpValue(sealKey, privateKeyDer, networkIdpKeyBoundTo(networkId, self.keyId))
	if err != nil {
		return nil, err
	}
	return self, nil
}

func (self *networkIdpKey) rsaPublicKey() (*rsa.PublicKey, error) {
	publicKey, err := x509.ParsePKIXPublicKey(self.publicKey)
	if err != nil {
		return nil, err
	}
	rsaPublicKey, ok := publicKey.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("the team's key is no RSA key")
	}
	return rsaPublicKey, nil
}

// Opens the private half under the vault key. It must be the one whose public
// half is published, or the IdP would refuse whatever it signs.
func (self *networkIdpKey) open() (*NetworkIdpSigningKey, error) {
	sealKey := networkIdpSecretKey()
	if sealKey == nil {
		return nil, errors.New("vault holds no IdP secret key")
	}
	privateKeyDer, err := openNetworkIdpValue(sealKey, self.privateKeyCiphertext, networkIdpKeyBoundTo(self.networkId, self.keyId))
	if err != nil {
		return nil, err
	}
	defer clear(privateKeyDer)
	parsed, err := x509.ParsePKCS8PrivateKey(privateKeyDer)
	if err != nil {
		return nil, errors.New("the team's key does not parse")
	}
	privateKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("the team's key is no RSA key")
	}
	publicKey, err := self.rsaPublicKey()
	if err != nil {
		return nil, err
	}
	if !privateKey.PublicKey.Equal(publicKey) {
		return nil, errors.New("the team's key is not the one it publishes")
	}
	kid, err := networkIdpKeyThumbprint(publicKey)
	if err != nil {
		return nil, err
	}
	return &NetworkIdpSigningKey{kid: kid, privateKey: privateKey}, nil
}

// The kid of a key, the same in the set and in an assertion's header: its
// RFC 7638 thumbprint, which names nothing of ours.
func networkIdpKeyThumbprint(publicKey *rsa.PublicKey) (string, error) {
	thumbprint, err := (&jose.JSONWebKey{Key: publicKey}).Thumbprint(crypto.SHA256)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(thumbprint), nil
}

// The key a team signs with, open. It prints as its kid alone.
type NetworkIdpSigningKey struct {
	kid        string
	privateKey *rsa.PrivateKey
}

func (self *NetworkIdpSigningKey) String() string {
	return "NetworkIdpSigningKey{" + self.kid + "}"
}

// As String, for %#v.
func (self *NetworkIdpSigningKey) GoString() string {
	return self.String()
}

// Signs the claims with RS256, the key's kid in the header.
func (self *NetworkIdpSigningKey) SignJwt(claims gojwt.Claims) (string, error) {
	token := gojwt.NewWithClaims(gojwt.SigningMethodRS256, claims)
	token.Header["kid"] = self.kid
	return token.SignedString(self.privateKey)
}

// The team's keys that are published at now: the used one, the next one, then
// the past ones, the newest first.
func networkIdpKeysWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time) (keys []*networkIdpKey) {
	result, err := query.Query(
		ctx,
		`
			SELECT key_id, network_id, private_key_ciphertext, public_key, create_time, use_time, end_time
			FROM network_idp_key
			WHERE network_id = $1 AND (end_time IS NULL OR $2 < end_time)
			ORDER BY end_time DESC NULLS FIRST, use_time NULLS LAST, key_id DESC
		`,
		networkId,
		now,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			key := &networkIdpKey{}
			server.Raise(result.Scan(
				&key.keyId,
				&key.networkId,
				&key.privateKeyCiphertext,
				&key.publicKey,
				&key.createTime,
				&key.useTime,
				&key.endTime,
			))
			keys = append(keys, key)
		}
	})
	return
}

func getNetworkIdpKeys(ctx context.Context, networkId server.Id, now time.Time) (keys []*networkIdpKey) {
	if !server.SidecarMg6Linked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		keys = networkIdpKeysWithQuery(ctx, conn, networkId, now)
	})
	return
}

func networkIdpKeyIn(keys []*networkIdpKey, state string) *networkIdpKey {
	for _, key := range keys {
		if key.state() == state {
			return key
		}
	}
	return nil
}

// The public keys the team publishes at now, as its address answers them; nil
// for a network that has none, or that there is not.
func GetNetworkIdpPublicKeySet(ctx context.Context, networkId server.Id, now time.Time) (*jose.JSONWebKeySet, error) {
	keys := getNetworkIdpKeys(ctx, networkId, now)
	if len(keys) == 0 {
		return nil, nil
	}
	keySet := &jose.JSONWebKeySet{}
	for _, key := range keys {
		publicKey, err := key.rsaPublicKey()
		if err != nil {
			return nil, err
		}
		kid, err := networkIdpKeyThumbprint(publicKey)
		if err != nil {
			return nil, err
		}
		keySet.Keys = append(keySet.Keys, jose.JSONWebKey{Key: publicKey, KeyID: kid, Algorithm: string(jose.RS256), Use: "sig"})
	}
	return keySet, nil
}

// The key the team signs with now.
func GetNetworkIdpSigningKey(ctx context.Context, networkId server.Id) (*NetworkIdpSigningKey, error) {
	key := networkIdpKeyIn(getNetworkIdpKeys(ctx, networkId, server.NowUtc()), NetworkIdpKeyStateUsed)
	if key == nil {
		return nil, errors.New("the team has no sign-in key")
	}
	return key.open()
}

// api's public origin, which the keys' address starts with. A test replaces it.
var networkIdpKeyOrigin = session.DpopApiOrigin

// Replaces the origin for a test, returning a restore function.
func Testing_SetNetworkIdpKeyOrigin(origin string) func() {
	previous := networkIdpKeyOrigin
	networkIdpKeyOrigin = func() (string, error) { return origin, nil }
	return func() {
		networkIdpKeyOrigin = previous
	}
}

// The address a team's IdP reads its public keys at.
func NetworkIdpKeyUrl(networkId server.Id) (string, error) {
	origin, err := networkIdpKeyOrigin()
	if err != nil {
		return "", err
	}
	return origin + NetworkIdpKeysPath + networkId.String(), nil
}

// Adds the team's keys and their address to what its Identity provider page
// shows. The address is known before the first key, once api can sign.
func (self *NetworkTeamIdpState) readKeysInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) {
	for _, key := range networkIdpKeysWithQuery(ctx, tx, networkId, now) {
		self.Keys = append(self.Keys, &NetworkTeamIdpKey{
			KeyId:        key.keyId,
			State:        key.state(),
			CreateTime:   key.createTime,
			EndTime:      key.endTime,
			PublicKeyPem: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: key.publicKey})),
		})
	}
	if 0 < len(self.Keys) || networkIdpPrivateKeyJwtAvailable() {
		if keyUrl, err := NetworkIdpKeyUrl(networkId); err == nil {
			self.KeyUrl = keyUrl
		}
	}
}

// Whether the team signs its assertions with a key, which an IdP that takes them
// needs before it is added. A used key goes only with the team.
func networkIdpSignsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	return networkIdpKeyIn(networkIdpKeysWithQuery(ctx, tx, networkId, server.NowUtc()), NetworkIdpKeyStateUsed) != nil
}

func (self *networkIdpChange) recordKey(tx server.PgTx, action string, keyId server.Id, notice string) {
	AddAdminEventInTx(self.ctx, tx, self.event(action, AdminEventTargetIdpKey, &keyId))
	oweSecurityNetworkAuthorityNoticeInTx(self.ctx, tx, self.networkId, &SecurityNetworkAuthorityChange{
		ChangeTime: self.now,
		Action:     notice,
		Via:        securityNoticeVia(self.ctx),
	})
}

// Makes the team's first key, or the next one. The key is made under the team's
// lock, and only where it is taken.
func (self *networkIdpChange) makeKeyInTx(tx server.PgTx, next bool, settings *NetworkIdpKeySettings) (refusal string, err error) {
	keys := networkIdpKeysWithQuery(self.ctx, tx, self.networkId, self.now)
	used := networkIdpKeyIn(keys, NetworkIdpKeyStateUsed)
	switch {
	case !next && used != nil:
		return "", nil
	case next && used == nil:
		return networkIdpKeyNoneMessage, nil
	case next && networkIdpKeyIn(keys, NetworkIdpKeyStateNext) != nil:
		return networkIdpKeyWaitsMessage, nil
	case settings.MaxCount <= len(keys):
		return networkIdpKeyLimitMessage, nil
	}
	sealKey := networkIdpSecretKey()
	if sealKey == nil || !networkIdpPrivateKeyJwtAvailable() {
		return networkIdpKeyUnavailableMessage, nil
	}
	key, err := newNetworkIdpKey(sealKey, self.networkId, self.now, settings)
	if err != nil {
		return "", err
	}
	if !next {
		key.useTime = &self.now
	}
	server.RaisePgResult(tx.Exec(
		self.ctx,
		`
			INSERT INTO network_idp_key (key_id, network_id, private_key_ciphertext, public_key, create_time, use_time)
			VALUES ($1, $2, $3, $4, $5, $6)
		`,
		key.keyId,
		key.networkId,
		key.privateKeyCiphertext,
		key.publicKey,
		key.createTime,
		key.useTime,
	))
	self.recordKey(tx, AdminEventActionIdpKeyMake, key.keyId, SecurityNetworkAuthorityIdpKeyMade)
	return "", nil
}

// The next key takes over, and the used one is past for PastDuration. A key that
// does not open takes nothing over. Asked again for the key that took over,
// nothing changes.
func (self *networkIdpChange) useKeyInTx(tx server.PgTx, keyId server.Id, settings *NetworkIdpKeySettings) (refusal string, err error) {
	keys := networkIdpKeysWithQuery(self.ctx, tx, self.networkId, self.now)
	if used := networkIdpKeyIn(keys, NetworkIdpKeyStateUsed); used != nil && used.keyId == keyId {
		return "", nil
	}
	next := networkIdpKeyIn(keys, NetworkIdpKeyStateNext)
	if next == nil || next.keyId != keyId {
		return networkIdpKeyGoneMessage, nil
	}
	if _, err := next.open(); err != nil {
		return "", err
	}
	// the used one first: a team has one at a time
	server.RaisePgResult(tx.Exec(
		self.ctx,
		`UPDATE network_idp_key SET end_time = $2 WHERE network_id = $1 AND use_time IS NOT NULL AND end_time IS NULL`,
		self.networkId,
		self.now.Add(settings.PastDuration),
	))
	server.RaisePgResult(tx.Exec(
		self.ctx,
		`UPDATE network_idp_key SET use_time = $3 WHERE network_id = $1 AND key_id = $2`,
		self.networkId,
		keyId,
		self.now,
	))
	self.recordKey(tx, AdminEventActionIdpKeyUse, keyId, SecurityNetworkAuthorityIdpKeyUsed)
	return "", nil
}

// POST /network/idp-key (the file header).
func MakeNetworkIdpKey(args *NetworkIdpKeyArgs, clientSession *session.ClientSession) (*NetworkIdpChangeResult, error) {
	return changeNetworkIdp(clientSession, false, func(self *networkIdpChange, tx server.PgTx, ssoRequired bool, result *NetworkIdpChangeResult) string {
		refusal, err := self.makeKeyInTx(tx, args.Next, DefaultNetworkIdpKeySettings())
		server.Raise(err)
		return refusal
	})
}

// POST /network/idp-key-use (the file header).
func UseNetworkIdpKey(args *NetworkIdpKeyUseArgs, clientSession *session.ClientSession) (*NetworkIdpChangeResult, error) {
	return changeNetworkIdp(clientSession, false, func(self *networkIdpChange, tx server.PgTx, ssoRequired bool, result *NetworkIdpChangeResult) string {
		refusal, err := self.useKeyInTx(tx, args.KeyId, DefaultNetworkIdpKeySettings())
		server.Raise(err)
		return refusal
	})
}

// Deletes the past keys that ended by now, everywhere. A no-op without MG6.
func RemoveExpiredNetworkIdpKeys(ctx context.Context, now time.Time) (removedCount int64) {
	if !server.SidecarMg6Linked() {
		return 0
	}
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM network_idp_key WHERE end_time <= $1`,
			now.UTC(),
		))
		removedCount = tag.RowsAffected()
	})
	return
}

package model

// What a callback of §7.6 verified, between the browser and the app that began
// the flow. The callback runs in whatever browser followed the IdP's page, so
// it signs nobody in and links nothing: it keeps the identity here and sends the
// browser back to the app with a sign-in code, which only the app holding the
// flow's verifier redeems (POST /auth/sso-sign-in).
//
// It waits in Redis under {ssocode_<sha256 of the code>} until its end, written
// once and taken with GETDEL, so a code is redeemed once and a reader of Redis
// holds no code. It is soft state, as a flow is.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/urnetwork/server"
)

// One verified sign-in at an IdP, waiting for its app.
type NetworkSsoSignIn struct {
	IdpId     server.Id `json:"idp_id"`
	NetworkId server.Id `json:"network_id"`
	// what the ID token asserted
	Sub           string `json:"sub"`
	Email         string `json:"email,omitempty"`
	EmailVerified bool   `json:"email_verified,omitempty"`
	// null where it didn't tell the groups, which isn't none
	Groups []string `json:"groups"`
	// the S256 challenge of the verifier the app holds
	AppChallenge string `json:"app_challenge"`
	// the sign-in's end. A new code for it keeps the same one
	ExpireTime time.Time `json:"expire_time"`
}

func (self *NetworkSsoSignIn) Identity() *NetworkOidcIdentity {
	return &NetworkOidcIdentity{Sub: self.Sub, Email: self.Email, EmailVerified: self.EmailVerified, Groups: self.Groups}
}

func networkSsoSignInKey(code string) string {
	digest := sha256.Sum256([]byte(code))
	return "{ssocode_" + hex.EncodeToString(digest[:]) + "}"
}

func (self *RedisNetworkSsoFlowStore) PutSignIn(ctx context.Context, code string, signIn *NetworkSsoSignIn) error {
	if signIn == nil || !validNetworkSsoFlowState(code, self.settings.FlowStateMaxLength) {
		return errors.New("a team's sign-in needs a code")
	}
	ttl := signIn.ExpireTime.Sub(self.nowUtc())
	if ttl <= 0 {
		return errors.New("a team's sign-in needs an end that is ahead")
	}
	signInJson, err := json.Marshal(signIn)
	if err != nil {
		return err
	}
	stored := false
	err = networkSsoFlowRedis(ctx, func(r server.RedisClient) error {
		var err error
		stored, err = r.SetNX(ctx, networkSsoSignInKey(code), signInJson, ttl).Result()
		return err
	})
	if err != nil {
		return err
	}
	if !stored {
		return errors.New("a team's sign-in code is already in use")
	}
	return nil
}

func (self *RedisNetworkSsoFlowStore) TakeSignIn(ctx context.Context, code string) (*NetworkSsoSignIn, error) {
	if !validNetworkSsoFlowState(code, self.settings.FlowStateMaxLength) {
		return nil, nil
	}
	var signInJson []byte
	err := networkSsoFlowRedis(ctx, func(r server.RedisClient) error {
		var err error
		signInJson, err = r.GetDel(ctx, networkSsoSignInKey(code)).Bytes()
		if errors.Is(err, server.RedisNil) {
			signInJson = nil
			return nil
		}
		return err
	})
	if err != nil || signInJson == nil {
		return nil, err
	}
	signIn := &NetworkSsoSignIn{}
	if err := json.Unmarshal(signInJson, signIn); err != nil {
		// never the parse error, which can quote the value
		return nil, errors.New("a team's sign-in that does not parse")
	}
	if !self.nowUtc().Before(signIn.ExpireTime) {
		return nil, nil
	}
	return signIn, nil
}

// The network's name, "" for none: the team a person signs in to, told to who
// verified an identity of its IdP.
func GetNetworkNameOf(ctx context.Context, networkId server.Id) (networkName string) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT network_name FROM network WHERE network_id = $1`, networkId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkName))
			}
		})
	})
	return
}

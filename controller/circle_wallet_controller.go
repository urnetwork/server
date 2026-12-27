package controller

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"

	// "io"
	"time"

	// "strings"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

var circleConfig = sync.OnceValue(func() map[string]any {
	c := server.Vault.RequireSimpleResource("circle.yml").Parse()
	return c["circle"].(map[string]any)
})

type WalletCircleInitResult struct {
	UserToken   *CircleUserToken       `json:"user_token,omitempty"`
	ChallengeId string                 `json:"challenge_id,omitempty"`
	Error       *WalletCircleInitError `json:"error,omitempty"`
}

type WalletCircleInitError struct {
	Message string `json:"message"`
}

func WalletCircleInit(
	clientSession *session.ClientSession,
) (*WalletCircleInitResult, error) {
	_, err := createCircleUser(clientSession)
	if err != nil {
		return nil, err
	}

	circleUserToken, err := createCircleUserToken(clientSession)
	if err != nil {
		return nil, err
	}

	client := circleUserClientOf(clientSession.Ctx)
	blockchain := client.defaultChain
	if blockchain == "" {
		blockchain = circleConfig()["blockchain"].(string)
	}
	// a keyed request's initialization carries a key derived from the
	// request's, so Circle answers a run of it again (its record lost) with
	// the first challenge (provider_idempotency.go). Without a key, a new one
	// per call, as before: it deduplicates nothing.
	idempotencyKey := providerIdempotencyUuid(clientSession.Ctx, "initialize")
	if idempotencyKey == "" {
		idempotencyKey = server.NewId().String()
	}
	return circleUserPost(
		clientSession.Ctx,
		&client.core,
		"https://api.circle.com/v1/w3s/user/initialize",
		map[string]any{
			"idempotencyKey": idempotencyKey,
			"accountType":    "SCA",
			"blockchains": []string{
				blockchain,
			},
		},
		circleUserToken.UserToken,
		server.HttpResponseRequireStatusOk(func(response *http.Response, responseBodyBytes []byte) (*WalletCircleInitResult, error) {
			challengeId, err := parseCircleChallengeId(responseBodyBytes)

			if err == nil {
				return &WalletCircleInitResult{
					UserToken:   circleUserToken,
					ChallengeId: challengeId,
				}, nil
			} else {
				return &WalletCircleInitResult{
					Error: &WalletCircleInitError{
						Message: "Bad challenge response.",
					},
				}, nil
			}
		}),
	)
}

type WalletValidateAddressResult struct {
	Valid bool `json:"valid,omitempty"`
}

type WalletValidateAddressArgs struct {
	Address string `json:"address,omitempty"`
	Chain   string `json:"chain,omitempty"` // https://developers.circle.com/w3s/reference/createvalidateaddress for valid blockchain params
}

func WalletValidateAddress(
	walletValidateAddress *WalletValidateAddressArgs,
	clientSession *session.ClientSession,
) (*WalletValidateAddressResult, error) {
	blockchain, err := model.ParseBlockchain(walletValidateAddress.Chain)
	if err != nil {
		return &WalletValidateAddressResult{Valid: false}, nil
	}

	// the rule POST /account/wallet applies, so the check answers what adding
	// the wallet will. Circle expects an EVM destination with its 0x prefix: a
	// Solana key, which can also be 40-44 characters long, saved as a MATIC
	// wallet failed every payout as "Invalid destination address."
	valid := model.ValidateWalletAddress(blockchain, walletValidateAddress.Address) == nil

	return &WalletValidateAddressResult{Valid: valid}, nil
}

type WalletBalanceResult struct {
	WalletInfo *CircleWalletInfo `json:"wallet_info,omitempty"`
}

func WalletBalance(clientSession *session.ClientSession) (*WalletBalanceResult, error) {
	walletInfo, err := findMostRecentCircleWallet(clientSession)
	if err != nil {
		return nil, err
	}

	return &WalletBalanceResult{
		WalletInfo: walletInfo,
	}, nil
}

type WalletCircleTransferOutArgs struct {
	// Created once by the caller for a user intent and retained for every retry.
	RequestId           *server.Id      `json:"request_id"`
	ToAddress           string          `json:"to_address"`
	AmountUsdcNanoCents model.NanoCents `json:"amount_usdc_nano_cents"`
	Terms               bool            `json:"terms"`
}

type WalletCircleTransferOutResult struct {
	RequestId       *server.Id                    `json:"request_id,omitempty"`
	ChallengeStatus string                        `json:"challenge_status,omitempty"`
	UserToken       *CircleUserToken              `json:"user_token,omitempty"`
	ChallengeId     string                        `json:"challenge_id,omitempty"`
	Error           *WalletCircleTransferOutError `json:"error,omitempty"`
}

type WalletCircleTransferOutError struct {
	Message string `json:"message"`
}

func WalletCircleTransferOut(
	walletCircleTransferOut *WalletCircleTransferOutArgs,
	clientSession *session.ClientSession,
) (result *WalletCircleTransferOutResult, returnErr error) {
	if clientSession == nil || clientSession.Ctx == nil {
		return nil, fmt.Errorf("customer transfer requires a caller context")
	}
	return circleUserClientOf(clientSession.Ctx).transfer(walletCircleTransferOut, clientSession)
}

type GetPublicKeyResult struct {
	PublicKey string `json:"publicKey"`
}

func createCircleUser(clientSession *session.ClientSession) (
	circleUserId server.Id,
	resultErr error,
) {
	circleUserId = model.GetOrCreateCircleUserId(
		clientSession.Ctx,
		clientSession.ByJwt.NetworkId,
		clientSession.ByJwt.UserId,
	)

	_, resultErr = circleUserPost(
		clientSession.Ctx,
		&circleUserClientOf(clientSession.Ctx).core,
		"https://api.circle.com/v1/w3s/users",
		map[string]any{
			"userId": circleUserId,
		},
		"",
		func(response *http.Response, responseBodyBytes []byte) (any, error) {
			if 200 <= response.StatusCode && response.StatusCode < 300 {
				// all ok
				return nil, nil
			}

			// attempt to parse the response and find the `code`
			responseBody := map[string]any{}
			err := json.Unmarshal(responseBodyBytes, &responseBody)
			if err != nil {
				return nil, err
			}

			if codeAny, ok := responseBody["code"]; ok {
				if code, ok := codeAny.(float64); ok {
					// "Existing user already created with the provided userId."
					if code == 155101 {
						// already have a user, all ok
						return nil, nil
					}
				}
			}

			return nil, &server.HttpStatusError{
				StatusCode: response.StatusCode, Status: response.Status, ResponseBody: string(responseBodyBytes), RequestId: server.PaymentRequestId(response.Header),
			}
		},
	)
	return
}

type CircleUserToken struct {
	// this field is not exported
	circleUserId  server.Id
	UserToken     string `json:"user_token"`
	EncryptionKey string `json:"encryption_key"`
}

func createCircleUserToken(
	clientSession *session.ClientSession,
) (*CircleUserToken, error) {
	circleUserId := model.GetOrCreateCircleUserId(
		clientSession.Ctx,
		clientSession.ByJwt.NetworkId,
		clientSession.ByJwt.UserId,
	)

	return circleUserPost(
		clientSession.Ctx,
		&circleUserClientOf(clientSession.Ctx).core,
		"https://api.circle.com/v1/w3s/users/token",
		map[string]any{
			"userId": circleUserId,
		},
		"",
		server.HttpResponseRequireStatusOk(func(response *http.Response, responseBodyBytes []byte) (*CircleUserToken, error) {
			_, data, err := parseCircleResponseData(responseBodyBytes)
			if err != nil {
				return nil, err
			}

			circleUserToken := &CircleUserToken{
				circleUserId: circleUserId,
			}
			hasUserToken := false
			hasEncryptionKey := false

			if userTokenAny := data["userToken"]; userTokenAny != nil {
				if v, ok := userTokenAny.(string); ok {
					circleUserToken.UserToken = v
					hasUserToken = true
				}
			}

			if encryptionKeyAny := data["encryptionKey"]; encryptionKeyAny != nil {
				if v, ok := encryptionKeyAny.(string); ok {
					circleUserToken.EncryptionKey = v
					hasEncryptionKey = true
				}
			}

			if hasUserToken && hasEncryptionKey {
				return circleUserToken, nil
			}
			return nil, fmt.Errorf("Bad user token.")
		}),
	)
}

// User-wallet POSTs use the session client's transport and API token, as its
// GETs do. Production sends with the default HTTP client, as server.HttpPost.
func circleUserPost[R any](
	ctx context.Context,
	client *CoreCircleApiClient,
	uri string,
	body map[string]any,
	userToken string,
	decode server.ResponseCallback[R],
) (R, error) {
	var empty R
	requestBodyBytes, err := json.Marshal(body)
	if err != nil {
		return empty, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, uri, bytes.NewReader(requestBodyBytes))
	if err != nil {
		return empty, err
	}
	request.Header.Set("Content-Type", "application/json")
	client.readHeaders(userToken)(request.Header)
	do := client.readHooks.do
	if do == nil {
		do = server.DefaultHttpClient().Do
	}
	response, err := do(request)
	if err != nil {
		return empty, err
	}
	defer response.Body.Close()
	responseBodyBytes, err := io.ReadAll(response.Body)
	if err != nil {
		return empty, err
	}
	return decode(response, responseBodyBytes)
}

func parseCircleResponseData(responseBodyBytes []byte) (
	responseBody map[string]any,
	resultData map[string]any,
	resultErr error,
) {
	responseBody = map[string]any{}
	err := json.Unmarshal(responseBodyBytes, &responseBody)
	if err != nil {
		resultErr = err
		return
	}

	if data, ok := responseBody["data"]; ok {
		switch v := data.(type) {
		case map[string]any:
			resultData = v
			return
		}
	}
	err = fmt.Errorf("Response is missing data.")
	return
}

func parseCircleChallengeId(responseBodyBytes []byte) (string, error) {
	_, data, err := parseCircleResponseData(responseBodyBytes)
	if err != nil {
		return "", err
	}

	if challengeIdAny := data["challengeId"]; challengeIdAny != nil {
		if v, ok := challengeIdAny.(string); ok {
			return v, nil
		}
	}

	return "", fmt.Errorf("Bad challenge response.")
}

type CircleWalletInfo struct {
	WalletId             string          `json:"wallet_id"`
	TokenId              string          `json:"token_id"`
	Blockchain           string          `json:"blockchain"`
	BlockchainSymbol     string          `json:"blockchain_symbol"`
	CreateDate           time.Time       `json:"create_date"`
	BalanceUsdcNanoCents model.NanoCents `json:"balance_usdc_nano_cents"`
	Address              string          `json:"address"`
}

func findMostRecentCircleWallet(clientSession *session.ClientSession) (*CircleWalletInfo, error) {
	circleWallets, err := findCircleWallets(clientSession)

	if err != nil {
		return nil, err
	}

	if len(circleWallets) == 0 {
		return nil, nil
	}

	mostRecentWalletInfo := circleWallets[0]
	for _, walletInfo := range circleWallets[1:len(circleWallets)] {
		if mostRecentWalletInfo.CreateDate.Before(walletInfo.CreateDate) {
			mostRecentWalletInfo = walletInfo
		}
	}
	return mostRecentWalletInfo, nil
}

func VerifyCircleBody(clientSession *session.ClientSession, req *http.Request) (io.Reader, error) {

	// server.Logger().Println("VerifyCircleBody")

	bodyBytes, err := io.ReadAll(req.Body)
	if err != nil {
		glog.Infof("[wallet]VerifyCircleBody: reading body err: %s\n", err.Error())
		return nil, err
	}

	err = verifyCircleAuth(
		req.Context(),
		req.Header.Get("X-Circle-Key-Id"),
		req.Header.Get("X-Circle-Signature"),
		bodyBytes,
	)
	if err != nil {
		// server.Logger().Printf("VerifyCircleBody: verifyCircleAuth: %s\n", err.Error())
		return nil, err
	}

	// server.Logger().Println("VerifyCircleBody: continuing")

	return bytes.NewReader(bodyBytes), nil
}

func verifyCircleAuth(ctx context.Context, keyId string, signature string, responseBodyBytes []byte) error {
	return (&CoreCircleApiClient{}).verifyCircleAuth(ctx, keyId, signature, responseBodyBytes)
}

type ECDSASignature struct {
	R, S *big.Int
}

func verifySignature(publicKeyBase64 string, signatureBase64 string, responseBodyBytes []byte) error {
	// server.Logger().Printf("verifySignature: publicKeyBase64: %s\n", publicKeyBase64)
	// server.Logger().Printf("verifySignature: signatureBase64: %s\n", signatureBase64)
	// server.Logger().Printf("verifySignature: responseBodyBytes: %s\n", string(responseBodyBytes))

	// Decode the public key from base64
	publicKeyDer, err := base64.StdEncoding.DecodeString(publicKeyBase64)
	if err != nil {
		return fmt.Errorf("failed to decode public key: %w", err)
	}

	// Parse the public key
	publicKey, err := x509.ParsePKIXPublicKey(publicKeyDer)
	if err != nil {
		return fmt.Errorf("failed to parse public key: %w", err)
	}

	ecdsaPublicKey, ok := publicKey.(*ecdsa.PublicKey)
	if !ok {
		return errors.New("failed to cast public key to ECDSA")
	}

	// Decode the signature from base64
	signatureBytes, err := base64.StdEncoding.DecodeString(signatureBase64)
	if err != nil {
		return fmt.Errorf("failed to decode signature: %w", err)
	}

	// Parse the ASN.1 DER-encoded signature
	var ecdsaSig ECDSASignature
	_, err = asn1.Unmarshal(signatureBytes, &ecdsaSig)
	if err != nil {
		return fmt.Errorf("failed to unmarshal DER signature: %w", err)
	}

	// compact the JSON before hashing
	var compactJSON bytes.Buffer
	if err := json.Compact(&compactJSON, responseBodyBytes); err != nil {
		return fmt.Errorf("failed to compact JSON: %w", err)
	}
	formattedJSONBytes := compactJSON.Bytes()

	// Hash the compacted JSON response body
	hash := sha256.Sum256(formattedJSONBytes)

	// Verify the signature using the parsed r and s values
	if ecdsa.Verify(ecdsaPublicKey, hash[:], ecdsaSig.R, ecdsaSig.S) {
		return nil
	} else {
		return fmt.Errorf("signature verification failed")
	}
}

type CircleNotification[T any] struct {
	SubscriptionId   string    `json:"subscriptionId"`
	NotificationId   string    `json:"notificationId"`
	NotificationType string    `json:"notificationType"`
	Notification     T         `json:"notification"`
	Timestamp        time.Time `json:"timestamp"`
	Version          int       `json:"version"`
}

type CircleWallet struct {
	ID           string    `json:"id"`
	State        string    `json:"state"`
	WalletSetId  string    `json:"walletSetId"`
	CustodyType  string    `json:"custodyType"`
	UserId       string    `json:"userId"`
	Address      string    `json:"address"`
	AddressIndex int       `json:"addressIndex"`
	Blockchain   string    `json:"blockchain"`
	UpdateDate   time.Time `json:"updateDate"`
	CreateDate   time.Time `json:"createDate"`
}

type CircleChallengeEvent struct {
	ID             string   `json:"id"`
	UserId         string   `json:"userId"`
	Status         string   `json:"status"`
	CorrelationIds []string `json:"correlationIds"`
	ErrorCode      int      `json:"errorCode"`
	Type           string   `json:"type"`
}

type CircleWalletWebhookResult struct{}

func CircleWalletWebhook(
	circleWalletWebhook *CircleNotification[CircleChallengeEvent],
	clientSession *session.ClientSession,
) (*CircleWalletWebhookResult, error) {

	// server.Logger().Println("CircleWalletWebhook:")

	if circleWalletWebhook.NotificationType == "challenges.initialize" {

		event := circleWalletWebhook.Notification
		status := strings.ToUpper(event.Status)
		eventType := strings.ToUpper(event.Type)

		if eventType == "INITIALIZE" && status == "COMPLETE" {

			if len(event.CorrelationIds) <= 0 {
				return nil, fmt.Errorf("no correlation ids")
			}

			circleWalletId := event.CorrelationIds[0]

			circleWallet, err := getCircleWallet(clientSession.Ctx, circleWalletId)
			if err != nil {
				// server.Logger().Printf("CircleWalletWebhook: getCircleWalletErr: %s\n", err.Error())

				return nil, err
			}

			userId, err := server.ParseId(event.UserId)
			if err != nil {
				// server.Logger().Printf("CircleWalletWebhook: ParseId: %s\n", err.Error())
				return nil, err
			}

			userUC := model.GetCircleUCByCircleUCUserId(clientSession.Ctx, userId)
			if userUC == nil {
				// server.Logger().Printf("CircleWalletWebhook: GetCircleUCByCircleUCUserId no user found: %s\n", userId)
				return nil, fmt.Errorf("no circle user control found")
			}

			// the wallet must belong to the same circle user as the event,
			// so that the wallet is never associated to another user's network
			if circleWallet.UserId != event.UserId {
				return nil, fmt.Errorf("wallet user does not match event user")
			}

			blockchain := strings.ToUpper(circleWallet.Blockchain)

			// check for an existing wallet
			existingAccountWallet := model.GetAccountWalletByCircleId(clientSession.Ctx, circleWalletId)
			if existingAccountWallet != nil {
				return nil, fmt.Errorf("account wallet already exists")
			}

			wallet := &model.CreateAccountWalletCircleArgs{
				CircleWalletId:   circleWallet.ID,
				NetworkId:        userUC.NetworkId,
				Blockchain:       blockchain,
				WalletAddress:    circleWallet.Address,
				DefaultTokenType: "USDC",
			}

			// server.Logger().Println("CircleWalletWebhook: about to CreateAccountWalletCircle")

			// no account_wallet exists, create a new one
			walletId := model.CreateAccountWalletCircle(
				clientSession.Ctx,
				wallet,
			)

			if walletId == nil {
				// server.Logger().Println("CircleWalletWebhook: no wallet id found")
				return nil, fmt.Errorf("error creating account wallet")
			}
			// USDC provider payouts ended (owner decisions 2026-11-12 and
			// 2026-11-13), so the wallet never becomes the payout wallet
		}

	}

	return &CircleWalletWebhookResult{}, nil

}

type CircleResult[T any] struct {
	Data T `json:"data"`
}

type CircleWalletResult struct {
	Wallet CircleWallet `json:"wallet"`
}

func getCircleWallet(ctx context.Context, circleWalletId string) (*CircleWallet, error) {
	return (&CoreCircleApiClient{}).getCircleWallet(ctx, circleWalletId)
}

// The wallets of the session's user. A user whose wallet was never
// initialized has no Circle user (WalletCircleInit creates it), which Circle
// answers 404 to the user token request: that user has no wallet, the census
// of a Circle user without one, and no failure of Circle's.
func findCircleWallets(clientSession *session.ClientSession) ([]*CircleWalletInfo, error) {
	if clientSession == nil || clientSession.Ctx == nil {
		return nil, fmt.Errorf("Circle wallet observation requires a context")
	}
	if err := clientSession.Ctx.Err(); err != nil {
		return nil, err
	}
	client := circleUserClientOf(clientSession.Ctx)
	name, chain := client.blockchain()
	wallets, err := client.core.findCircleWallets(clientSession, createCircleUserToken, name, chain)
	if circleUserNotFound(err) {
		return []*CircleWalletInfo{}, nil
	}
	return wallets, err
}

// The code of Circle's answer to a user-scoped request for a user it does not
// hold: 404, "Cannot find the userId in the system."
const circleUserNotFoundCode = 155102

// Whether err is Circle's answer that it holds no such user. Any other status
// or code, and a body that does not read, is a failure as it was.
func circleUserNotFound(err error) bool {
	var statusErr *server.HttpStatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusNotFound {
		return false
	}
	var response struct {
		Code *int64 `json:"code"`
	}
	if json.Unmarshal([]byte(statusErr.ResponseBody), &response) != nil || response.Code == nil {
		return false
	}
	return *response.Code == circleUserNotFoundCode
}

type PopulateAccountWalletsArgs struct {
}

type PopulateAccountWalletsResult struct {
}

// Empty work succeeds. Partial failures remain retryable after healthy users
// finish; wallet creation is idempotent when the task is replayed.
func PopulateAccountWallets(
	populateAccountWallet *PopulateAccountWalletsArgs,
	clientSession *session.ClientSession,
) (*PopulateAccountWalletsResult, error) {

	circleUCUsers := model.GetCircleUCUsers(clientSession.Ctx)

	glog.V(2).Infof("[walletc]%d circle users found \n", len(circleUCUsers))
	if err := populateAccountWalletUsers(circleUCUsers, clientSession, 500*time.Millisecond, handleUser); err != nil {
		return nil, err
	}
	glog.V(2).Infof("[walletc]PopulateAccountWallets done")
	return &PopulateAccountWalletsResult{}, nil
}

// Throttle external requests with the task's cancellation, and retain every
// failed user in the returned error instead of acknowledging a partial batch.
func populateAccountWalletUsers(users []model.CircleUC, clientSession *session.ClientSession, interval time.Duration,
	handle func(model.CircleUC, *session.ClientSession) error,
) error {
	var result error
	for _, user := range users {
		if err := clientSession.Ctx.Err(); err != nil {
			return errors.Join(result, err)
		}
		if interval > 0 {
			timer := time.NewTimer(interval)
			select {
			case <-clientSession.Ctx.Done():
				timer.Stop()
				return errors.Join(result, clientSession.Ctx.Err())
			case <-timer.C:
			}
		}
		if err := handle(user, clientSession); err != nil {
			result = errors.Join(result, fmt.Errorf("populate wallet for user %s: %w", user.UserId, err))
		}
	}
	return errors.Join(result, clientSession.Ctx.Err())
}

// Each temporary authenticated session belongs to this one user's attempt.
func handleUser(user model.CircleUC, clientSession *session.ClientSession) error {
	userSession := session.NewLocalClientSession(clientSession.Ctx, "0.0.0.0:0", &session.ByJwt{
		NetworkId: user.NetworkId,
		UserId:    user.UserId,
	})
	defer userSession.Cancel()

	walletInfo, err := findCircleWallets(userSession)
	if err != nil {
		return err
	}

	for _, circleWallet := range walletInfo {

		// check if account wallet exists
		accountWallet := model.GetAccountWalletByCircleId(clientSession.Ctx, circleWallet.WalletId)
		if accountWallet != nil {
			glog.V(2).Infof("[walletc]Account wallet already exists for wallet id %s \n", circleWallet.WalletId)
			continue
		}

		createAccountWallet := &model.CreateAccountWalletCircleArgs{
			CircleWalletId:   circleWallet.WalletId,
			NetworkId:        user.NetworkId,
			Blockchain:       circleWallet.Blockchain,
			WalletAddress:    circleWallet.Address,
			DefaultTokenType: "USDC",
		}
		walletId := model.CreateAccountWalletCircle(clientSession.Ctx, createAccountWallet)

		if walletId == nil {
			return fmt.Errorf("Error creating Circle account wallet")
		}
		// USDC provider payouts ended, so the wallet never becomes the payout
		// wallet
	}

	return nil
}

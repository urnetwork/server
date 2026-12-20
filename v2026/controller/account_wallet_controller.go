package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

type AccountErrorMessage string

// 400s: the router answers the status and logs nothing for client input
var (
	ErrInvalidBlockchain = errors.New("400 invalid blockchain, use SOL, MATIC, or TAO")
	// every address refusal wraps it, with what the address is instead
	ErrInvalidWalletAddress    = model.ErrInvalidWalletAddress
	ErrInvalidDefaultTokenType = errors.New("400 invalid default token type")
	// a network has one wallet per address, and one stored on another chain
	// before addresses were validated is left as it is (support inbox 8045)
	ErrWalletAddressOnAnotherChain = errors.New("400 the address is already a wallet of the network on another blockchain")
)

// used for creating external wallets
func CreateAccountWalletExternal(
	wallet *model.CreateAccountWalletExternalArgs,
	session *session.ClientSession,
) (*model.CreateAccountWalletResult, error) {

	blockchain, err := model.ParseBlockchain(strings.ToUpper(wallet.Blockchain))
	if err != nil {
		return nil, ErrInvalidBlockchain
	}
	// The wallets of the network: Solana and Polygon wallets, which USDC
	// payouts paid until they ended (owner decisions 2026-11-12 and
	// 2026-11-13), and TAO as a non-payout identity. ParseBlockchain also knows
	// Ethereum for authentication elsewhere.
	if blockchain != model.SOL && blockchain != model.MATIC && blockchain != model.TAO {
		return nil, ErrInvalidBlockchain
	}

	wallet.Blockchain = blockchain.String()
	wallet.WalletAddress = strings.TrimSpace(wallet.WalletAddress)

	// the token type is client input: a value the column cannot store (over
	// its length, or with a NUL character, which postgres text cannot hold) is
	// refused here. It used to fail the insert, after which the transaction
	// went on to a commit that server.Tx retried for a minute.
	if model.MaxWalletDefaultTokenTypeLength < utf8.RuneCountInString(wallet.DefaultTokenType) ||
		strings.ContainsRune(wallet.DefaultTokenType, 0) {
		return nil, ErrInvalidDefaultTokenType
	}

	// the address must be an address on the chain; the refusal says what it
	// is instead (a Solana key offered as a Polygon wallet, support inbox 8045)
	if err := model.ValidateWalletAddress(blockchain, wallet.WalletAddress); err != nil {
		return nil, err
	}

	wallet.NetworkId = session.ByJwt.NetworkId

	walletId := model.CreateAccountWalletExternal(session, wallet)

	if walletId == nil {
		// the network has the address on another chain
		return nil, ErrWalletAddressOnAnotherChain
	}
	// USDC provider payouts ended, so the wallet never becomes the payout
	// wallet: an app built before then can no longer select one by adding it

	return &model.CreateAccountWalletResult{WalletId: *walletId}, nil
}

func GetAccountWallets(session *session.ClientSession) (*model.GetAccountWalletsResult, error) {
	walletsResult := model.GetActiveAccountWallets(session)
	return walletsResult, nil
}

func RemoveWallet(args *model.RemoveWalletArgs, session *session.ClientSession) (*model.RemoveWalletResult, error) {

	id, err := server.ParseId(args.WalletId)
	if err != nil {
		return &model.RemoveWalletResult{
			Success: false,
			Error: &model.RemoveWalletError{
				Message: fmt.Sprintf("Error parsing id %s", args.WalletId),
			},
		}, nil
	}

	return model.RemoveWallet(id, session), nil
}

/**
 * Seeker NFT Holder verification
 */

type HeliusAssetItemGrouping struct {
	GroupKey   string `json:"group_key"`
	GroupValue string `json:"group_value"`
}

type HeliusAsset struct {
	Id             string                    `json:"id"`
	Grouping       []HeliusAssetItemGrouping `json:"grouping"`
	MintExtensions *struct {
		MetadataPointer *struct {
			Authority       string `json:"authority"`
			MetadataAddress string `json:"metadata_address"`
		} `json:"metadata_pointer,omitempty"`
	} `json:"mint_extensions,omitempty"`
}

type HeliusSearchAssetsResult struct {
	Result struct {
		Items []HeliusAsset `json:"items"`
	} `json:"result"`
}

// Stable machine codes for a Seeker verification that did not succeed. Apps
// pick a localized message from the code and fall back to `Message`.
const (
	// the wallet signature did not verify
	VerifySeekerNftHolderErrorCodeInvalidSignature = "seeker_invalid_signature"
	// the wallet's tokens could not be looked up
	VerifySeekerNftHolderErrorCodeLookupFailed = "seeker_lookup_failed"
	// the wallet holds no Seeker or Saga Genesis token
	VerifySeekerNftHolderErrorCodeTokenNotFound = "seeker_token_not_found"
)

type VerifySeekerNftHolderError struct {
	// one of the `VerifySeekerNftHolderErrorCode*` values. Added after
	// `Message`; older clients ignore it.
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

type VerifySeekerNftHolderResult struct {
	Success bool                        `json:"success"`
	Error   *VerifySeekerNftHolderError `json:"error,omitempty"`
}

type VerifySeekerNftHolderArgs struct {
	PublicKey string `json:"wallet_address,omitempty"`
	Signature string `json:"wallet_signature,omitempty"`
	Message   string `json:"wallet_message,omitempty"`
}

func VerifySeekerNftHolder(
	verify *VerifySeekerNftHolderArgs,
	session *session.ClientSession,
) (*VerifySeekerNftHolderResult, error) {
	return verifySeekerNftHolder(verify, session, seekerHolderLookup{
		searchAssets: heliusSearchAssets,
		searchSagaAssets: func(ctx context.Context, publicKey string) ([]HeliusAsset, error) {
			sagaResult, err := heliusSearchAssetsSaga(ctx, publicKey)
			if err != nil {
				return nil, err
			}
			return sagaResult.Result.Items, nil
		},
		markHolder: model.MarkWalletSeekerHolder,
	})
}

// The token lookups and the holder mark, injected so verification is testable
// without Helius or a database.
type seekerHolderLookup struct {
	searchAssets     func(ctx context.Context, publicKey string) ([]HeliusAsset, error)
	searchSagaAssets func(ctx context.Context, publicKey string) ([]HeliusAsset, error)
	markHolder       func(walletAddress string, clientSession *session.ClientSession) error
}

func verifySeekerNftHolder(
	verify *VerifySeekerNftHolderArgs,
	session *session.ClientSession,
	lookup seekerHolderLookup,
) (*VerifySeekerNftHolderResult, error) {

	// a Seeker challenge issued to this network is used once, and proves the
	// wallet by its own signature check (seeker_verify_challenge.go)
	bound, refusal, err := useSeekerVerifyChallenge(verify, session)
	if err != nil {
		return nil, err
	}
	if refusal != nil {
		return refusal, nil
	}
	if !bound {
		if result, err := verifySeekerUnboundSignature(verify, session); result != nil || err != nil {
			return result, err
		}
	}

	// A failed lookup is answered with its code in the body, as the apps
	// expect. Returning the transport error as well made the router drop this
	// result and send the error's text, whose url carries the Helius key.
	searchAssets, err := lookup.searchAssets(
		session.Ctx,
		verify.PublicKey,
	)

	if err != nil {
		glog.Infof("[wallet]seeker asset lookup failed: %s\n", err)
		return &VerifySeekerNftHolderResult{
			Success: false,
			Error: &VerifySeekerNftHolderError{
				Code:    VerifySeekerNftHolderErrorCodeLookupFailed,
				Message: "Error fetching fungible assets by owner",
			},
		}, nil
	}

	sagaAssets, err := lookup.searchSagaAssets(session.Ctx, verify.PublicKey)

	if err != nil {
		glog.Infof("[wallet]seeker saga lookup failed: %s\n", err)
		return &VerifySeekerNftHolderResult{
			Success: false,
			Error: &VerifySeekerNftHolderError{
				Code:    VerifySeekerNftHolderErrorCodeLookupFailed,
				Message: "Error fetching saga assets by owner",
			},
		}, nil
	}

	isSeekerHolder := isSeekerNftHolder(searchAssets)
	isSagaHolder := isSagaNftHolder(sagaAssets)

	if !isSeekerHolder && !isSagaHolder {
		return &VerifySeekerNftHolderResult{
			Success: false,
			Error: &VerifySeekerNftHolderError{
				Code:    VerifySeekerNftHolderErrorCodeTokenNotFound,
				Message: "Wallet is not a holder of the Seeker or Saga Genesis tokens",
			},
		}, nil
	}

	lookup.markHolder(verify.PublicKey, session)

	return &VerifySeekerNftHolderResult{
		Success: true,
	}, nil
}

func isSeekerNftHolder(
	items []HeliusAsset,
) bool {
	// check for seeker preorder NFT address
	seekerPreorderNftAddress := "2DMMamkkxQ6zDMBtkFp8KH7FoWzBMBA1CGTYwom4QH6Z"

	// check for genesis token
	sgtMetadataAuthority := "GT2zuHVaZQYZSyQMgJPLzvkmyztfyXg2NJunqFp4p3A4"
	sgtMetadataAddress := "GT22s89nU4iWFkNXj1Bw6uYhJJWDRPpShHt4Bk8f99Te"

	isHolder := false

	for _, item := range items {
		if item.Id == seekerPreorderNftAddress {
			isHolder = true
			break
		}

		/**
		 * Check for Seeker Genesis Token
		 * for reference https://docs.solanamobile.com/marketing/engaging-seeker-users#verifying-seeker-genesis-token-ownership
		 */
		if item.MintExtensions != nil && item.MintExtensions.MetadataPointer != nil {

			if item.MintExtensions.MetadataPointer.Authority == sgtMetadataAuthority &&
				item.MintExtensions.MetadataPointer.MetadataAddress == sgtMetadataAddress {
				isHolder = true
				break
			}

		}
	}

	return isHolder
}

func isSagaNftHolder(
	items []HeliusAsset,
) bool {
	sagaNftAddress := "46pcSL5gmjBrPqGKFaLbbCmR6iVuLJbnQy13hAe7s6CC"

	isHolder := false
	for _, item := range items {

		for _, grouping := range item.Grouping {

			if grouping.GroupKey == "collection" && grouping.GroupValue == sagaNftAddress {
				isHolder = true
				break
			}
		}

		if isHolder {
			break
		}

	}

	return isHolder

}

// A Helius request url carries the api key, and a transport error quotes its
// url. The error that leaves a lookup names the key only as redacted.
func heliusError(apiKey string, err error) error {
	if err == nil || apiKey == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), apiKey, "[redacted]"))
}

var heliusConfig = sync.OnceValue(func() map[string]any {
	c := server.Vault.RequireSimpleResource("helius.yml").Parse()
	return c["helius"].(map[string]any)
})

func heliusSearchAssets(
	ctx context.Context,
	publicKey string,
	// page int,
	// limit int,
) ([]HeliusAsset, error) {

	var assets []HeliusAsset
	var heliusErr error
	id := server.NewId()

	apiKey := heliusConfig()["api_key"].(string)

	url := fmt.Sprintf(
		"https://mainnet.helius-rpc.com/?api-key=%s",
		apiKey,
	)

	page := 1
	limit := 1000

	for {
		result, err := server.HttpPostRequireStatusOk(
			ctx,
			url,
			map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"method":  "searchAssets",
				"params": map[string]any{
					"ownerAddress": publicKey,
					"tokenType":    "all",
					"page":         page,
					"limit":        limit,
				},
			},
			func(header http.Header) {
				header.Add("Accept", "application/json")
			},
			func(response *http.Response, responseBodyBytes []byte) (*HeliusSearchAssetsResult, error) {

				var heliusResp HeliusSearchAssetsResult
				if err := json.Unmarshal(responseBodyBytes, &heliusResp); err != nil {
					glog.Infof("error unmarshalling response: %s", err.Error())

					return nil, err
				}

				return &heliusResp, nil
			},
		)

		if err != nil {
			heliusErr = err
			break
		}

		if result == nil || len(result.Result.Items) == 0 {
			// no more items, break the loop
			break
		}

		assets = append(assets, result.Result.Items...)

		if len(result.Result.Items) < limit {
			// if the number of items is less than the limit, we have reached the last page
			break
		}

		page++

	}

	return assets, heliusError(apiKey, heliusErr)

}

func heliusSearchAssetsSaga(
	ctx context.Context,
	publicKey string,
) (*HeliusSearchAssetsResult, error) {

	id := server.NewId()

	apiKey := heliusConfig()["api_key"].(string)

	url := fmt.Sprintf(
		"https://mainnet.helius-rpc.com/?api-key=%s",
		apiKey,
	)

	result, err := server.HttpPostRequireStatusOk(
		ctx,
		url,
		map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "searchAssets",
			"params": map[string]any{
				"ownerAddress": publicKey,
				"grouping": []string{
					"collection",
					"46pcSL5gmjBrPqGKFaLbbCmR6iVuLJbnQy13hAe7s6CC", // Genesis Token Collection NFT Address
				},
				"page":  1,
				"limit": 1000,
			},
		},
		func(header http.Header) {
			header.Add("Accept", "application/json")
		},
		func(response *http.Response, responseBodyBytes []byte) (*HeliusSearchAssetsResult, error) {

			var heliusResp HeliusSearchAssetsResult
			if err := json.Unmarshal(responseBodyBytes, &heliusResp); err != nil {
				glog.Infof("error unmarshalling response: %s", err.Error())

				return nil, err
			}

			return &heliusResp, nil
		},
	)
	return result, heliusError(apiKey, err)
}

// The form from before challenges: a signature over text the app wrote, still
// accepted (useSeekerVerifyChallenge) and counted. Answers a refusal, or nil to
// go on.
func verifySeekerUnboundSignature(
	verify *VerifySeekerNftHolderArgs,
	session *session.ClientSession,
) (*VerifySeekerNftHolderResult, error) {
	isValid, err := model.VerifySolanaSignature(
		verify.PublicKey,
		verify.Message,
		verify.Signature,
	)

	if err != nil {
		// A verifier error is client input -- a signature that is not base64,
		// or not 64 bytes -- so answer it in the structured body like the
		// !isValid case below. Returning it as a transport error made the
		// router emit a 500 carrying the raw text instead.
		glog.Infof("[wallet]seeker signature verification failed: %s\n", err.Error())
		return &VerifySeekerNftHolderResult{
			Success: false,
			Error: &VerifySeekerNftHolderError{
				Code:    VerifySeekerNftHolderErrorCodeInvalidSignature,
				Message: "Invalid signature",
			},
		}, nil
	}
	if !isValid {
		return &VerifySeekerNftHolderResult{
			Success: false,
			Error: &VerifySeekerNftHolderError{
				Code:    VerifySeekerNftHolderErrorCodeInvalidSignature,
				Message: "Invalid signature",
			},
		}, nil
	}

	countSeekerVerifyUnbound(session.ClientInfo, server.NowUtc())
	return nil, nil
}

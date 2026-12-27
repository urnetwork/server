package controller

// The exchange the pay-in sweep sells on (payin_sweep.go): Coinbase, with the
// pay-ins CDP key of vault coinbase_payins.yml for its account and orders, and
// no key for its public products and books. Each signed request carries a
// fresh CDP JWT for exactly its method, host and path, as the rail's
// (crypto_pay_coinbase.go). Errors name the request and Coinbase's reason,
// never a credential or a body we sent.
//
//	GET  /api/v3/brokerage/market/products/<id>              public: increments and minimum
//	GET  /api/v3/brokerage/market/product_book?product_id=   public: best bid and ask
//	GET  /api/v3/brokerage/key_permissions                   what the key may do
//	GET  /api/v3/brokerage/accounts                          available balances
//	GET  /api/v3/brokerage/orders/historical/<order_id>      one order
//	GET  /api/v3/brokerage/orders/historical/batch           orders since a time, to find a client order id
//	POST /api/v3/brokerage/orders                            limit_limit_gtc (post-only) or sor_limit_ioc sells
//	POST /api/v3/brokerage/orders/edit                       a resting order's new price
//	POST /api/v3/brokerage/orders/batch_cancel               cancel
//	GET  /v2/accounts/<CURRENCY>                             the currency's wallet
//	GET  /v2/accounts/<id>/addresses                         one of our deposit addresses, by its address
//	GET  /v2/accounts/<id>/addresses/<address_id>/transactions   the deposits to it
//	POST /v2/accounts/<id>/transactions                      the week's USDC send, with its idem
//	GET  /v2/accounts/<id>/transactions                      a send found by its idem
//	GET  /v2/accounts/<id>/transactions/<transaction_id>     a made send's status

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coinbase/cdp-sdk/go/auth"

	"github.com/urnetwork/server/v2026"
)

const payinCoinbaseTimeout = 20 * time.Second

const payinCoinbaseMaxResponseBytes = 4 << 20

const payinCoinbasePublicHost = "api.coinbase.com"

// The exchange's base url. Replaceable only by tests.
var payinCoinbaseBaseUrl = func(host string) string {
	return "https://" + host
}

type payinCoinbaseClient struct {
	// nil: the public reads only
	settings   *cryptoCoinbaseSettings
	httpClient *http.Client
}

func newPayinCoinbaseClient(settings *cryptoCoinbaseSettings) *payinCoinbaseClient {
	return &payinCoinbaseClient{settings: settings, httpClient: server.NewHttpClient(payinCoinbaseTimeout)}
}

var _ payinSweepExchange = (*payinCoinbaseClient)(nil)

// errPayinCoinbaseNoKey: a call that needs the pay-ins key, without it.
var errPayinCoinbaseNoKey = errors.New("coinbase: this read needs the pay-ins key")

// payinCoinbaseHttpError is a refused request: its status and Coinbase's
// reason, never what we sent.
type payinCoinbaseHttpError struct {
	Kind   string
	Status int
	Reason string
}

func (self *payinCoinbaseHttpError) Error() string {
	return fmt.Sprintf("coinbase %s: http %d %s", self.Kind, self.Status, self.Reason)
}

// do makes one request. kind names it in errors; signed requests carry a JWT.
func (self *payinCoinbaseClient) do(ctx context.Context, kind string, method string, path string, query url.Values, body any, signed bool, out any) error {
	host := payinCoinbasePublicHost
	header := http.Header{}
	if signed {
		if self.settings == nil {
			return errPayinCoinbaseNoKey
		}
		host = self.settings.Host
		token, err := auth.GenerateJWT(auth.JwtOptions{
			KeyID:         self.settings.KeyName,
			KeySecret:     self.settings.PrivateKey,
			RequestMethod: method,
			RequestHost:   host,
			RequestPath:   path,
		})
		if err != nil {
			return fmt.Errorf("%s: the key could not sign a request: %w", payinSweepCoinbaseVaultResource, err)
		}
		header.Set("Authorization", "Bearer "+token)
	}
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
		header.Set("Content-Type", "application/json")
	}
	target := payinCoinbaseBaseUrl(host) + path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	requestCtx, cancel := context.WithTimeout(ctx, payinCoinbaseTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, method, target, reader)
	if err != nil {
		return fmt.Errorf("coinbase %s: invalid request", kind)
	}
	header.Set("Accept", "application/json")
	request.Header = header
	response, err := self.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("coinbase %s: transport failed", kind)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, payinCoinbaseMaxResponseBytes+1))
	if err != nil || payinCoinbaseMaxResponseBytes < len(raw) {
		return fmt.Errorf("coinbase %s: unreadable answer", kind)
	}
	if response.StatusCode < 200 || 300 <= response.StatusCode {
		return &payinCoinbaseHttpError{Kind: kind, Status: response.StatusCode, Reason: payinCoinbaseReason(raw)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("coinbase %s: undecodable answer", kind)
	}
	return nil
}

// payinCoinbaseReason is the error id and message of a refusal, in either of
// the APIs' shapes.
func payinCoinbaseReason(raw []byte) string {
	var answer struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		Errors  []struct {
			Id      string `json:"id"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(raw, &answer) != nil {
		return ""
	}
	parts := []string{}
	if answer.Error != "" || answer.Message != "" {
		parts = append(parts, strings.TrimSpace(answer.Error+": "+answer.Message))
	}
	for _, entry := range answer.Errors {
		parts = append(parts, strings.TrimSpace(entry.Id+": "+entry.Message))
	}
	return strings.Join(parts, "; ")
}

func (self *payinCoinbaseClient) Product(ctx context.Context, productId string) (*payinSweepProduct, error) {
	var answer struct {
		PriceIncrement string `json:"price_increment"`
		BaseIncrement  string `json:"base_increment"`
		BaseMinSize    string `json:"base_min_size"`
	}
	if err := self.do(ctx, "product", http.MethodGet, "/api/v3/brokerage/market/products/"+url.PathEscape(productId), nil, nil, false, &answer); err != nil {
		return nil, err
	}
	return &payinSweepProduct{BaseIncrement: answer.BaseIncrement, BaseMinSize: answer.BaseMinSize, PriceIncrement: answer.PriceIncrement}, nil
}

func (self *payinCoinbaseClient) Book(ctx context.Context, productId string) (*payinSweepBook, error) {
	var answer struct {
		Pricebook struct {
			Bids []struct {
				Price string `json:"price"`
			} `json:"bids"`
			Asks []struct {
				Price string `json:"price"`
			} `json:"asks"`
		} `json:"pricebook"`
	}
	query := url.Values{"product_id": {productId}, "limit": {"1"}}
	if err := self.do(ctx, "book", http.MethodGet, "/api/v3/brokerage/market/product_book", query, nil, false, &answer); err != nil {
		return nil, err
	}
	if len(answer.Pricebook.Bids) == 0 || len(answer.Pricebook.Asks) == 0 {
		return nil, fmt.Errorf("coinbase book: %s has an empty side", productId)
	}
	return &payinSweepBook{Bid: answer.Pricebook.Bids[0].Price, Ask: answer.Pricebook.Asks[0].Price}, nil
}

func (self *payinCoinbaseClient) KeyPermissions(ctx context.Context) (*payinSweepKeyPermissions, error) {
	var answer struct {
		CanView     bool `json:"can_view"`
		CanTrade    bool `json:"can_trade"`
		CanTransfer bool `json:"can_transfer"`
	}
	if err := self.do(ctx, "key permissions", http.MethodGet, "/api/v3/brokerage/key_permissions", nil, nil, true, &answer); err != nil {
		return nil, err
	}
	return &payinSweepKeyPermissions{View: answer.CanView, Trade: answer.CanTrade, Transfer: answer.CanTransfer}, nil
}

func (self *payinCoinbaseClient) Available(ctx context.Context, currency string) (string, error) {
	cursor := ""
	for page := 0; page < 20; page += 1 {
		var answer struct {
			Accounts []struct {
				Currency         string `json:"currency"`
				AvailableBalance struct {
					Value string `json:"value"`
				} `json:"available_balance"`
			} `json:"accounts"`
			HasNext bool   `json:"has_next"`
			Cursor  string `json:"cursor"`
		}
		query := url.Values{"limit": {"250"}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		if err := self.do(ctx, "accounts", http.MethodGet, "/api/v3/brokerage/accounts", query, nil, true, &answer); err != nil {
			return "", err
		}
		for _, account := range answer.Accounts {
			if account.Currency == currency {
				return account.AvailableBalance.Value, nil
			}
		}
		if !answer.HasNext || answer.Cursor == "" {
			break
		}
		cursor = answer.Cursor
	}
	return "0", nil
}

// v2AccountId is the currency's wallet id.
func (self *payinCoinbaseClient) v2AccountId(ctx context.Context, currency string) (string, error) {
	var answer struct {
		Data struct {
			Id string `json:"id"`
		} `json:"data"`
	}
	if err := self.do(ctx, "account", http.MethodGet, "/v2/accounts/"+url.PathEscape(currency), nil, nil, true, &answer); err != nil {
		return "", err
	}
	if answer.Data.Id == "" {
		return "", fmt.Errorf("coinbase account: no %s wallet", currency)
	}
	return answer.Data.Id, nil
}

type payinCoinbaseTransaction struct {
	CreatedAt time.Time `json:"created_at"`
	Id        string    `json:"id"`
	Type      string    `json:"type"`
	Status    string    `json:"status"`
	Amount    struct {
		Amount   string `json:"amount"`
		Currency string `json:"currency"`
	} `json:"amount"`
	Network struct {
		Hash           string `json:"hash"`
		TransactionFee struct {
			Amount   string `json:"amount"`
			Currency string `json:"currency"`
		} `json:"transaction_fee"`
	} `json:"network"`
	Idem string `json:"idem"`
}

// sendResult is a send's entry as the sweep reads it. A fee in another
// currency, or one that does not read, is not booked.
func (self *payinCoinbaseTransaction) sendResult() *payinSweepSendResult {
	result := &payinSweepSendResult{Id: self.Id, Status: self.Status, NetworkHash: self.Network.Hash}
	if fee := self.Network.TransactionFee; fee.Currency == "USDC" {
		if micro, err := payinSweepMicro(strings.TrimPrefix(strings.TrimSpace(fee.Amount), "-")); err == nil {
			result.FeeMicro = micro
		}
	}
	return result
}

// The most a v2 list returns in a page.
const payinCoinbaseV2PageLimit = 100

// v2List reads a v2 list's pages, newest first, handing each page's data to
// page until it says it is done, the list ends, or maxPages were read. It
// reports whether the list ended.
func (self *payinCoinbaseClient) v2List(ctx context.Context, kind string, path string, maxPages int, page func(raw json.RawMessage) (bool, error)) (bool, error) {
	query := url.Values{"limit": {fmt.Sprint(payinCoinbaseV2PageLimit)}}
	for i := 0; i < maxPages; i += 1 {
		var answer struct {
			Data       json.RawMessage `json:"data"`
			Pagination struct {
				NextUri string `json:"next_uri"`
			} `json:"pagination"`
		}
		if err := self.do(ctx, kind, http.MethodGet, path, query, nil, true, &answer); err != nil {
			return false, err
		}
		done, err := page(answer.Data)
		if err != nil || done {
			return false, err
		}
		if answer.Pagination.NextUri == "" {
			return true, nil
		}
		next, err := url.Parse(answer.Pagination.NextUri)
		if err != nil || next.Path != path {
			return false, fmt.Errorf("coinbase %s: unusable next page", kind)
		}
		query = next.Query()
	}
	return false, nil
}

// Our deposit addresses' ids, which never change, by key, currency and
// address: the pinned addresses are old, and the newest-first list reaches
// them last.
var payinCoinbaseAddressIds sync.Map

// addressId is the id of one of the account's deposit addresses; "" when the
// account has no such address.
func (self *payinCoinbaseClient) addressId(ctx context.Context, currency string, accountId string, address string) (string, error) {
	cacheKey := self.settings.KeyName + "/" + currency + "/" + address
	if id, ok := payinCoinbaseAddressIds.Load(cacheKey); ok {
		return id.(string), nil
	}
	found := ""
	ended, err := self.v2List(ctx, "addresses", "/v2/accounts/"+url.PathEscape(accountId)+"/addresses", 400, func(raw json.RawMessage) (bool, error) {
		var entries []struct {
			Id      string `json:"id"`
			Address string `json:"address"`
		}
		if err := json.Unmarshal(raw, &entries); err != nil {
			return false, errors.New("coinbase addresses: undecodable answer")
		}
		for _, entry := range entries {
			if entry.Address == address {
				found = entry.Id
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return "", err
	}
	if found == "" && !ended {
		return "", fmt.Errorf("coinbase addresses: the %s account has more addresses than the lookup reads", currency)
	}
	if found != "" {
		payinCoinbaseAddressIds.Store(cacheKey, found)
	}
	return found, nil
}

func (self *payinCoinbaseClient) OwnsAddress(ctx context.Context, currency string, address string) (bool, error) {
	accountId, err := self.v2AccountId(ctx, currency)
	if err != nil {
		return false, err
	}
	id, err := self.addressId(ctx, currency, accountId, address)
	return id != "", err
}

// transactions reads a v2 transaction list, newest first, until match says
// it is done or maxPages were read.
func (self *payinCoinbaseClient) transactions(ctx context.Context, path string, maxPages int, match func(*payinCoinbaseTransaction) bool) error {
	_, err := self.v2List(ctx, "transactions", path, maxPages, func(raw json.RawMessage) (bool, error) {
		var transactions []*payinCoinbaseTransaction
		if err := json.Unmarshal(raw, &transactions); err != nil {
			return false, errors.New("coinbase transactions: undecodable answer")
		}
		for _, transaction := range transactions {
			if match(transaction) {
				return true, nil
			}
		}
		return false, nil
	})
	return err
}

func (self *payinCoinbaseClient) Deposits(ctx context.Context, currency string, address string) ([]*payinSweepDeposit, error) {
	accountId, err := self.v2AccountId(ctx, currency)
	if err != nil {
		return nil, err
	}
	addressId, err := self.addressId(ctx, currency, accountId, address)
	if err != nil {
		return nil, err
	}
	if addressId == "" {
		return nil, fmt.Errorf("coinbase addresses: the pinned %s deposit address is not one of the account's", currency)
	}
	deposits := []*payinSweepDeposit{}
	err = self.transactions(ctx, "/v2/accounts/"+url.PathEscape(accountId)+"/addresses/"+url.PathEscape(addressId)+"/transactions", 10, func(transaction *payinCoinbaseTransaction) bool {
		amount := strings.TrimSpace(transaction.Amount.Amount)
		if transaction.Amount.Currency == currency && !strings.HasPrefix(amount, "-") {
			deposits = append(deposits, &payinSweepDeposit{
				Id: transaction.Id, NetworkHash: transaction.Network.Hash, Amount: strings.TrimPrefix(amount, "+"),
				Completed: transaction.Status == "completed", CreatedAt: transaction.CreatedAt,
			})
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	return deposits, nil
}

type payinCoinbaseOrder struct {
	OrderId       string `json:"order_id"`
	ClientOrderId string `json:"client_order_id"`
	Status        string `json:"status"`
	FilledSize    string `json:"filled_size"`
	FilledValue   string `json:"filled_value"`
	TotalFees     string `json:"total_fees"`
}

func (self payinCoinbaseOrder) order() *payinSweepOrder {
	return &payinSweepOrder{OrderId: self.OrderId, ClientOrderId: self.ClientOrderId, Status: self.Status,
		FilledSize: payinCoinbaseZero(self.FilledSize), FilledValue: payinCoinbaseZero(self.FilledValue), TotalFees: payinCoinbaseZero(self.TotalFees)}
}

func payinCoinbaseZero(s string) string {
	if strings.TrimSpace(s) == "" {
		return "0"
	}
	return s
}

func (self *payinCoinbaseClient) GetOrder(ctx context.Context, orderId string) (*payinSweepOrder, error) {
	var answer struct {
		Order payinCoinbaseOrder `json:"order"`
	}
	if err := self.do(ctx, "order", http.MethodGet, "/api/v3/brokerage/orders/historical/"+url.PathEscape(orderId), nil, nil, true, &answer); err != nil {
		return nil, err
	}
	return answer.Order.order(), nil
}

func (self *payinCoinbaseClient) FindOrder(ctx context.Context, productId string, clientOrderId string, since time.Time) (*payinSweepOrder, error) {
	var answer struct {
		Orders []payinCoinbaseOrder `json:"orders"`
	}
	query := url.Values{"product_ids": {productId}, "start_date": {since.UTC().Format(time.RFC3339)}, "limit": {"250"}}
	if err := self.do(ctx, "orders", http.MethodGet, "/api/v3/brokerage/orders/historical/batch", query, nil, true, &answer); err != nil {
		return nil, err
	}
	for _, order := range answer.Orders {
		if order.ClientOrderId == clientOrderId {
			return order.order(), nil
		}
	}
	return nil, nil
}

// The reason Coinbase gives when an order's client order id is taken.
const payinCoinbaseDuplicateOrder = "DUPLICATE_CLIENT_ORDER_ID"

// createOrder places a sell. A refusal Coinbase answers (success false, or a
// status payinCoinbaseRefusal tells) is definite: nothing rests. Anything else
// is unknown, and so is a taken client order id: an earlier request with it was
// accepted, and its order may rest or have sold.
func (self *payinCoinbaseClient) createOrder(ctx context.Context, clientOrderId string, productId string, configuration map[string]any) (string, error) {
	body := map[string]any{"client_order_id": clientOrderId, "product_id": productId, "side": "SELL", "order_configuration": configuration}
	var answer struct {
		Success         bool   `json:"success"`
		FailureReason   string `json:"failure_reason"`
		SuccessResponse struct {
			OrderId string `json:"order_id"`
		} `json:"success_response"`
		ErrorResponse *struct {
			Error                 string `json:"error"`
			Message               string `json:"message"`
			PreviewFailureReason  string `json:"preview_failure_reason"`
			NewOrderFailureReason string `json:"new_order_failure_reason"`
		} `json:"error_response"`
	}
	err := self.do(ctx, "create order", http.MethodPost, "/api/v3/brokerage/orders", nil, body, true, &answer)
	var refused *payinCoinbaseHttpError
	if errors.As(err, &refused) && payinCoinbaseRefusal(refused.Status) && !strings.Contains(refused.Reason, payinCoinbaseDuplicateOrder) {
		return "", &errPayinSweepOrderRefused{Reason: refused.Reason}
	}
	if err != nil {
		return "", err
	}
	if !answer.Success {
		reason := answer.FailureReason
		if answer.ErrorResponse != nil {
			reason = strings.Join([]string{answer.ErrorResponse.Error, answer.ErrorResponse.NewOrderFailureReason, answer.ErrorResponse.PreviewFailureReason, answer.ErrorResponse.Message}, " ")
		}
		if strings.Contains(reason, payinCoinbaseDuplicateOrder) {
			return "", errors.New("coinbase create order: the client order id is taken")
		}
		return "", &errPayinSweepOrderRefused{Reason: strings.TrimSpace(reason)}
	}
	if answer.SuccessResponse.OrderId == "" {
		return "", errors.New("coinbase create order: no order id")
	}
	return answer.SuccessResponse.OrderId, nil
}

func (self *payinCoinbaseClient) CreateLimitGtc(ctx context.Context, clientOrderId string, productId string, baseSize string, limitPrice string) (string, error) {
	return self.createOrder(ctx, clientOrderId, productId, map[string]any{
		"limit_limit_gtc": map[string]any{"base_size": baseSize, "limit_price": limitPrice, "post_only": true},
	})
}

func (self *payinCoinbaseClient) CreateLimitIoc(ctx context.Context, clientOrderId string, productId string, baseSize string, limitPrice string) (string, error) {
	return self.createOrder(ctx, clientOrderId, productId, map[string]any{
		"sor_limit_ioc": map[string]any{"base_size": baseSize, "limit_price": limitPrice},
	})
}

func (self *payinCoinbaseClient) EditOrder(ctx context.Context, orderId string, price string, size string) error {
	var answer struct {
		Success bool `json:"success"`
		Errors  []struct {
			EditFailureReason string `json:"edit_failure_reason"`
		} `json:"errors"`
	}
	if err := self.do(ctx, "edit order", http.MethodPost, "/api/v3/brokerage/orders/edit", nil, map[string]any{"order_id": orderId, "price": price, "size": size}, true, &answer); err != nil {
		return err
	}
	if !answer.Success {
		reasons := []string{}
		for _, entry := range answer.Errors {
			reasons = append(reasons, entry.EditFailureReason)
		}
		return fmt.Errorf("coinbase edit order: %s", strings.Join(reasons, ", "))
	}
	return nil
}

func (self *payinCoinbaseClient) CancelOrder(ctx context.Context, orderId string) error {
	var answer struct {
		Results []struct {
			Success       bool   `json:"success"`
			FailureReason string `json:"failure_reason"`
		} `json:"results"`
	}
	if err := self.do(ctx, "cancel order", http.MethodPost, "/api/v3/brokerage/orders/batch_cancel", nil, map[string]any{"order_ids": []string{orderId}}, true, &answer); err != nil {
		return err
	}
	if len(answer.Results) == 1 && !answer.Results[0].Success {
		return fmt.Errorf("coinbase cancel order: %s", answer.Results[0].FailureReason)
	}
	return nil
}

func (self *payinCoinbaseClient) SendUsdc(ctx context.Context, to string, amount string, idem string) (*payinSweepSendResult, error) {
	accountId, err := self.v2AccountId(ctx, "USDC")
	if err != nil {
		return nil, err
	}
	body := map[string]any{"type": "send", "to": to, "amount": amount, "currency": "USDC", "network": "solana", "idem": idem}
	var answer struct {
		Data payinCoinbaseTransaction `json:"data"`
	}
	err = self.do(ctx, "send", http.MethodPost, "/v2/accounts/"+url.PathEscape(accountId)+"/transactions", nil, body, true, &answer)
	var answered *payinCoinbaseHttpError
	if errors.As(err, &answered) && payinCoinbaseRefusal(answered.Status) {
		return nil, &errPayinSweepSendRefused{Reason: strings.TrimSpace(fmt.Sprintf("http %d %s", answered.Status, answered.Reason))}
	}
	if err != nil {
		return nil, err
	}
	return answer.Data.sendResult(), nil
}

// payinCoinbaseRefusal is whether an answer to an order or a send is its
// refusal. A timeout, a conflict and a rate limit say nothing about it.
func payinCoinbaseRefusal(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly, http.StatusTooManyRequests:
		return false
	}
	return 400 <= status && status < 500
}

func (self *payinCoinbaseClient) SendStatus(ctx context.Context, sendId string) (*payinSweepSendResult, error) {
	accountId, err := self.v2AccountId(ctx, "USDC")
	if err != nil {
		return nil, err
	}
	var answer struct {
		Data payinCoinbaseTransaction `json:"data"`
	}
	if err := self.do(ctx, "send status", http.MethodGet, "/v2/accounts/"+url.PathEscape(accountId)+"/transactions/"+url.PathEscape(sendId), nil, nil, true, &answer); err != nil {
		return nil, err
	}
	return answer.Data.sendResult(), nil
}

func (self *payinCoinbaseClient) FindSend(ctx context.Context, idem string) (*payinSweepSendResult, error) {
	accountId, err := self.v2AccountId(ctx, "USDC")
	if err != nil {
		return nil, err
	}
	var found *payinSweepSendResult
	// a send is looked up within hours of being made: the newest pages hold it
	err = self.transactions(ctx, "/v2/accounts/"+url.PathEscape(accountId)+"/transactions", 5, func(transaction *payinCoinbaseTransaction) bool {
		if transaction.Type == "send" && transaction.Idem == idem {
			found = transaction.sendResult()
			return true
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	return found, nil
}

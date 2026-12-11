package controller

// The Google Play Developer API's authorization and the purchase read every
// Play path shares.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/urnetwork/server"
)

// Google's OAuth token endpoint, which trades the refresh token for an access
// token. Replaceable only by tests, which stand up a fake.
var playOAuthTokenUrl = "https://accounts.google.com/o/oauth2/token"

// https://developers.google.com/android-publisher/authorization
func playAuth(ctx context.Context) (string, error) {
	form := url.Values{}
	form.Add("grant_type", "refresh_token")
	form.Add("client_id", playClientId())
	form.Add("client_secret", playClientSecret())
	form.Add("refresh_token", playRefreshToken())

	result, err := server.HttpPostForm(
		ctx,
		playOAuthTokenUrl,
		form,
		server.NoCustomHeaders,
		server.ResponseJsonObject[map[string]any],
	)
	if err != nil {
		return "", err
	}

	tokenType := result["token_type"]
	accessToken := result["access_token"]

	if tokenType == "Bearer" {
		return fmt.Sprintf("Bearer %s", accessToken), nil
	}
	return "", errors.New("Could not auth.")
}

func playAuthHeader(ctx context.Context, header http.Header) {
	if auth, err := playAuth(ctx); err == nil {
		header.Add("Authorization", auth)
	}
}

// The URL of one subscription purchase (purchases.subscriptionsv2) of
// packageName. The package name and the token are escaped into the path.
func playSubscriptionUrl(packageName string, purchaseToken string) string {
	return fmt.Sprintf(
		"%s/androidpublisher/v3/applications/%s/purchases/subscriptionsv2/tokens/%s",
		playPublisherApiBaseUrl,
		url.PathEscape(packageName),
		url.PathEscape(purchaseToken),
	)
}

// Reads one subscription purchase (purchases.subscriptionsv2.get) of
// packageName.
func playGetSubscription(ctx context.Context, packageName string, purchaseToken string) (*PlaySubscription, error) {
	return server.HttpGetRequireStatusOk[*PlaySubscription](
		ctx,
		playSubscriptionUrl(packageName, purchaseToken),
		func(header http.Header) {
			playAuthHeaderFunc(ctx, header)
		},
		server.ResponseJsonObject[*PlaySubscription],
	)
}

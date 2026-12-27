package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

func AuthLogin(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.AuthLogin, w, r)
}

func AuthWalletNonce(w http.ResponseWriter, r *http.Request) {
	router.WrapNoAuth(model.AuthWalletNonceCreate, w, r)
}

func AuthLoginWithPassword(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.AuthLoginWithPassword, w, r)
}

func AuthVerify(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.AuthVerify, w, r)
}

func AuthVerifySend(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.AuthVerifySend, w, r)
}

func AuthPasswordReset(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.AuthPasswordReset, w, r)
}

func AuthPasswordSet(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.AuthPasswordSet, w, r)
}

func AuthNetworkCheck(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(model.NetworkCheck, w, r)
}

func AuthNetworkCreate(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.NetworkCreate, w, r)
}

func AuthCodeCreate(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.AuthCodeCreate, w, r)
}

func AuthCodeLogin(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(model.AuthCodeLogin, w, r)
}

// AuthAppleOAuthCallback receives Apple's form_post for the apps that sign in
// with Apple through the system browser (android, windows, linux) and hands the
// result back to the app through its own scheme. No auth, no body wrapper: the
// request is a browser form, not an api call.
func AuthAppleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	controller.AppleOAuthCallback(w, r)
}

// AuthGoogleOAuthCallback receives Google's redirect (authorization code) for
// the apps that sign in with Google through the system browser (windows,
// linux), exchanges the code for the identity token and hands it back to the
// app through its own scheme. No auth, no body wrapper: the request is a
// browser redirect, not an api call.
func AuthGoogleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	controller.GoogleOAuthCallback(w, r)
}

// AuthMicrosoftOAuthStart sends the browser of an app or ur.io on to
// Microsoft's authorize page with the server's own client. No auth, no body
// wrapper: the request is a browser navigation, not an api call.
func AuthMicrosoftOAuthStart(w http.ResponseWriter, r *http.Request) {
	controller.MicrosoftOAuthStart(w, r)
}

// AuthMicrosoftOAuthCallback receives Microsoft's redirect (authorization
// code), exchanges the code for the identity token and hands it back to the
// app's scheme or ur.io's callback page. No auth, no body wrapper.
func AuthMicrosoftOAuthCallback(w http.ResponseWriter, r *http.Request) {
	controller.MicrosoftOAuthCallback(w, r)
}

// AuthXOAuthStart sends the browser of an app or ur.io on to X's authorize
// page with the server's own client and PKCE. No auth, no body wrapper: the
// request is a browser navigation, not an api call.
func AuthXOAuthStart(w http.ResponseWriter, r *http.Request) {
	controller.XOAuthStart(w, r)
}

// AuthXOAuthCallback receives X's redirect (authorization code), redeems it,
// reads the X account and hands the api's identity token back to the app's
// scheme or ur.io's callback page. No auth, no body wrapper.
func AuthXOAuthCallback(w http.ResponseWriter, r *http.Request) {
	controller.XOAuthCallback(w, r)
}

// AuthSignInMethods lists the sign-in providers this api completes, in the
// apps' stack order. No auth: the sign-in screen asks before any sign-in.
func AuthSignInMethods(w http.ResponseWriter, r *http.Request) {
	router.WrapNoAuth(controller.SignInMethods, w, r)
}

func AuthConnect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, controller.SsoRedirectUrl(), http.StatusSeeOther)
}

/**
 * Apple webhook handling
 */

// The handler records notification outcomes (controller/store_notification_flow.go):
// refused_malformed for an envelope that is not one, refused_unavailable when
// apple.yml cannot build the verifier (503, logged as a fail-closed
// refusal), refused_signature for a JWS that does not verify against the
// pinned roots, refused_claims for rejected decoded claims or missing required
// data after the outer signature passed, error for a returned processing
// failure after verification, and accepted.
func AppleNotification(w http.ResponseWriter, r *http.Request) {
	const maxAppleNotificationBytes int64 = 1024 * 1024
	outcome := func(outcome string) {
		controller.RecordStoreNotificationOutcome(r.Context(), model.SubscriptionMarketApple, outcome)
	}
	if r.ContentLength > maxAppleNotificationBytes {
		outcome(controller.StoreNotificationRefusedMalformed)
		http.Error(w, "Notification is too large", http.StatusRequestEntityTooLarge)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAppleNotificationBytes)
	defer r.Body.Close()

	var payload controller.AppleNotificationPayload
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil || payload.SignedPayload == "" {
		glog.Infof("[apple] Rejected malformed notification envelope")
		outcome(controller.StoreNotificationRefusedMalformed)
		http.Error(w, "Could not parse notification payload", http.StatusBadRequest)
		return
	}

	// the verifier apple.yml builds, or why it cannot be built: answered as
	// unavailable instead of a panic
	verifier, err := func() (verifier *appleNotificationVerifier, returnErr error) {
		defer func() {
			if r := recover(); r != nil {
				verifier = nil
				if err, ok := r.(error); ok {
					returnErr = err
				} else {
					returnErr = fmt.Errorf("%v", r)
				}
			}
		}()
		return appleNotificationVerifierSource(), nil
	}()
	if err != nil {
		glog.Warningf("[apple]webhook refused, verification config unavailable: %s\n", err)
		outcome(controller.StoreNotificationRefusedUnavailable)
		http.Error(w, "Service temporarily unavailable.", http.StatusServiceUnavailable)
		return
	}
	notification, err := verifier.verifyNotification(payload.SignedPayload)
	if err != nil {
		glog.Infof("[apple] Rejected notification: %v", err)
		// An outer or nested signature failure has its own outcome.
		var signatureErr *appleSignatureError
		if errors.As(err, &signatureErr) {
			outcome(controller.StoreNotificationRefusedSignature)
		} else {
			outcome(controller.StoreNotificationRefusedClaims)
		}
		http.Error(w, "Invalid signed notification", http.StatusBadRequest)
		return
	}
	processed, err := controller.ProcessAppleNotification(r.Context(), *notification, verifier.config.ProductIds)
	if err != nil {
		glog.Infof("[apple] Rejected verified notification type=%s uuid=%s: %v", notification.NotificationType, notification.NotificationUUID, err)
		outcome(controller.StoreNotificationError)
		http.Error(w, "Invalid notification claims", http.StatusBadRequest)
		return
	}
	outcome(controller.StoreNotificationAccepted)
	glog.Infof(
		"[apple] Notification type=%s uuid=%s processed=%t",
		notification.NotificationType,
		notification.NotificationUUID,
		processed,
	)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("{}"))
}

func AuthRefreshToken(w http.ResponseWriter, r *http.Request) {
	// router.WrapWithInputNoAuth(controller.AuthRefreshToken, w, r)
	router.WrapRequireAuth(controller.RefreshToken, w, r)
}

// POST /auth/network-refresh. The body is optional: a caller that sends none, or
// null, asks for a plain renewal.
func AuthNetworkRefreshToken(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputBodyFormatterRequireAuth(optionalJsonBody, controller.NetworkRefreshTokenAs, w, r)
}

func optionalJsonBody(_ *session.ClientSession, r *http.Request) (io.Reader, error) {
	if r.Body == nil {
		return strings.NewReader("{}"), nil
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if trimmed := bytes.TrimSpace(body); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return strings.NewReader("{}"), nil
	}
	return bytes.NewReader(body), nil
}

func AuthAdd(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.AddAuth, w, r)
}

func AuthRemove(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.RemoveAuth, w, r)
}

// AuthEmailChange backs `POST /auth/email-change`: starts a verified email
// change. Network credential only (route_authz.go); the controller refuses an
// API key.
func AuthEmailChange(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.AuthEmailChange, w, r)
}

// AuthEmailChangeStatus backs `GET /auth/email-change`.
func AuthEmailChangeStatus(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.AuthEmailChangeStatus, w, r)
}

// AuthEmailChangeConfirm backs `POST /auth/email-change/confirm`.
func AuthEmailChangeConfirm(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.AuthEmailChangeConfirm, w, r)
}

// AuthEmailChangeCancel backs `POST /auth/email-change/cancel`.
func AuthEmailChangeCancel(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.AuthEmailChangeCancel, w, r)
}

package controller

// A Seeker verify proves the wallet with a challenge issued to the network for
// that purpose (POST /auth/wallet-challenge with purpose "seeker" and the
// network's bearer), used once. A signature over text the app wrote, the form
// from before challenges, is still accepted and counted by app version and
// platform, so the date from which only the challenge form is taken can be
// judged (owner 2026-12-18: "Clients first, bind later").

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// the refusal of a challenge-form verify whose challenge was used, expired, or
// issued to another network or for another purpose
const VerifySeekerNftHolderErrorCodeChallengeRefused = "seeker_challenge_refused"

const verifySeekerChallengeRefusedMessage = "This verification challenge was already used, has expired, or was not issued to this account. Verify again."

// Verifies in the form from before challenges, by app version and platform.
var seekerVerifyUnboundCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "seeker_verify",
		Name:      "unbound_total",
		Help:      "Seeker holder verifies whose signature is over app-written text rather than a challenge issued to the network, by app version and platform",
	},
	[]string{"app_version", "platform"},
)

func init() {
	prometheus.MustRegister(seekerVerifyUnboundCounter)
}

func countSeekerVerifyUnbound(clientInfo session.ClientInfo, now time.Time) {
	platform := clientInfo.DeviceType
	switch platform {
	case "android", "ios", "macos", "windows", "linux", "web":
	default:
		platform = "other"
	}
	seekerVerifyUnboundCounter.WithLabelValues(server.AppVersionLabel(clientInfo.AppVersion, now), platform).Inc()
}

// Uses the verify's challenge when its message is a Seeker challenge this
// server issued: bound reports whether it was, and refusal is the answer for
// a challenge that cannot be used here. A message that is not one is the
// form from before challenges (bound false, no refusal).
func useSeekerVerifyChallenge(
	verify *VerifySeekerNftHolderArgs,
	clientSession *session.ClientSession,
) (bound bool, refusal *VerifySeekerNftHolderResult, returnErr error) {
	purpose, issued := model.WalletAuthChallengeIssuedPurpose(clientSession.Ctx, verify.Message)
	if !issued || purpose != model.WalletAuthChallengePurposeSeeker {
		return false, nil, nil
	}
	refuse := func(code string, message string) *VerifySeekerNftHolderResult {
		return &VerifySeekerNftHolderResult{
			Success: false,
			Error:   &VerifySeekerNftHolderError{Code: code, Message: message},
		}
	}
	if clientSession.ByJwt == nil {
		return true, refuse(VerifySeekerNftHolderErrorCodeChallengeRefused, verifySeekerChallengeRefusedMessage), nil
	}
	use, err := model.UseWalletAuthChallenge(&model.UseWalletAuthChallengeArgs{
		Blockchain: model.SOL.String(),
		PublicKey:  verify.PublicKey,
		Message:    verify.Message,
		Signature:  verify.Signature,
		Purpose:    model.WalletAuthChallengePurposeSeeker,
		NetworkId:  &clientSession.ByJwt.NetworkId,
	}, clientSession.Ctx)
	if err != nil {
		return true, nil, err
	}
	switch {
	case use.Valid:
		return true, nil, nil
	case use.SignatureMismatch:
		return true, refuse(VerifySeekerNftHolderErrorCodeInvalidSignature, "Invalid signature"), nil
	default:
		return true, refuse(VerifySeekerNftHolderErrorCodeChallengeRefused, verifySeekerChallengeRefusedMessage), nil
	}
}

// Package onboarding holds the pieces of the onboarding program that more than
// one stream builds against: the signed landing/feedback token and the step ->
// in-app destination map. The campaign engine mints tokens for its email links;
// the api verifies them on POST /onboarding/click and
// GET /onboarding/feedback/{token}.
package onboarding

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// TokenKeyPurpose labels the HMAC key derived from the jwt signing key.
const TokenKeyPurpose = "urnetwork-onboarding-token-v1"

// MaxTokenLength bounds what the endpoints will even try to parse.
const MaxTokenLength = 512

var (
	ErrTokenInvalid = errors.New("invalid onboarding token")
	ErrTokenExpired = errors.New("expired onboarding token")
)

// TokenClaims is what a landing/feedback token carries: the network and step it
// was minted for, an expiry, and for feedback links the rating or reason the
// one-tap button stands for.
type TokenClaims struct {
	NetworkId server.Id `json:"n"`
	// Step is the template family used to choose the landing destination.
	// FlowStep is the actual E1-E5 campaign position. They are deliberately
	// separate: E3 and E5 can use the same template.
	Step     string `json:"s"`
	FlowStep string `json:"f,omitempty"`
	// unix seconds
	ExpiresAt int64  `json:"e"`
	Rating    int    `json:"r,omitempty"`
	Reason    string `json:"w,omitempty"`
	// Only the Team launch carries the answer contract (QD-2012).
	AnswerVersion string `json:"v,omitempty"`
	AnswerLocale  string `json:"l,omitempty"`
	TeamEpisode   int    `json:"p,omitempty"`
}

// The seven choices in team_1_launch. Earlier links omit the whole contract.
const TeamAnswerVersion = "team-2"

// A partial contract cannot be treated as the earlier six-choice launch.
func (self *TokenClaims) validTeamLaunch() bool {
	if self.AnswerVersion == "" {
		return self.AnswerLocale == "" && self.TeamEpisode == 0
	}
	if self.AnswerVersion != TeamAnswerVersion || self.Step != SlugFeedback || self.FlowStep != StepTm1 || self.TeamEpisode <= 0 {
		return false
	}
	// The page has a complete translation for each of these mail locales.
	switch self.AnswerLocale {
	case "en", "ar", "cs", "de", "el", "es", "es-419", "es-MX", "fa", "fr", "he", "hi", "id", "it", "ja",
		"ko", "nl", "pl", "pt", "pt-BR", "pt-PT", "ru", "sv", "sw", "th", "tr", "uk", "vi", "zh", "zh-HK":
		return true
	}
	return false
}

// Expiry is the claims' expiry as a time.
func (c *TokenClaims) Expiry() time.Time {
	return time.Unix(c.ExpiresAt, 0).UTC()
}

// SignToken encodes and signs claims with one key: base64url(json) "." base64url(hmac-sha256).
func SignToken(key []byte, claims *TokenClaims) (string, error) {
	if claims == nil || claims.NetworkId == (server.Id{}) || strings.TrimSpace(claims.Step) == "" ||
		(claims.FlowStep != "" && !IsTokenFlowStep(claims.FlowStep)) || !claims.validTeamLaunch() {
		return "", ErrTokenInvalid
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(payload)
	return body + "." + base64.RawURLEncoding.EncodeToString(sign(key, body)), nil
}

func sign(key []byte, body string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(body))
	return mac.Sum(nil)
}

// Verifies a canonical base64url token against each key and checks its expiry.
// ErrTokenExpired carries the parsed claims alongside, so a landing page can
// still route an expired link without attributing it.
func ParseToken(keys [][]byte, token string, now time.Time) (*TokenClaims, error) {
	token = strings.TrimSpace(token)
	// Strict decoding rejects unused bits, but still ignores embedded newlines.
	if token == "" || MaxTokenLength < len(token) || strings.ContainsAny(token, "\r\n") {
		return nil, ErrTokenInvalid
	}
	body, signature, ok := strings.Cut(token, ".")
	if !ok || body == "" || signature == "" {
		return nil, ErrTokenInvalid
	}
	signatureBytes, err := base64.RawURLEncoding.Strict().DecodeString(signature)
	if err != nil {
		return nil, ErrTokenInvalid
	}
	verified := false
	for _, key := range keys {
		if hmac.Equal(sign(key, body), signatureBytes) {
			verified = true
			break
		}
	}
	if !verified {
		return nil, ErrTokenInvalid
	}
	payload, err := base64.RawURLEncoding.Strict().DecodeString(body)
	if err != nil {
		return nil, ErrTokenInvalid
	}
	var claims TokenClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, ErrTokenInvalid
	}
	if claims.NetworkId == (server.Id{}) || strings.TrimSpace(claims.Step) == "" ||
		(claims.FlowStep != "" && !IsTokenFlowStep(claims.FlowStep)) || !claims.validTeamLaunch() {
		return nil, ErrTokenInvalid
	}
	if claims.ExpiresAt <= 0 || !now.Before(claims.Expiry()) {
		return &claims, ErrTokenExpired
	}
	return &claims, nil
}

// IsFlowStep reports whether step is one of the five durable campaign
// positions. Keep this closed so analytics labels cannot grow without bound.
func IsFlowStep(step string) bool {
	switch step {
	case StepE1, StepE2, StepE3, StepE4, StepE5:
		return true
	default:
		return false
	}
}

// FlowSteps returns the ordered, bounded flow-step vocabulary.
func FlowSteps() []string {
	return []string{StepE1, StepE2, StepE3, StepE4, StepE5}
}

// The re-engagement program's flow steps (mmm/reengagement/PLAN.md "THE
// SEQUENCES"). Its tokens share this signing and these endpoints; its events
// carry their own names (reengage.*), so these steps never enter the
// onboarding tracker or rollup.
const (
	StepR1 = "r1"
	StepR2 = "r2"
	StepR3 = "r3"
	StepN1 = "n1"
	StepF1 = "f1"
	StepW1 = "w1"
	// stream T's trial email (reengagement/trial.go)
	StepT1 = "t1"
	// the outbound stream's steps (reengagement/outbound.go; QD-1482,
	// mmm/outbound/PLAN.md §3 and §4): the Team and CLI launch's
	// team_1_launch, team_2_follow and team_3_reply, and the Burner and Bot
	// relaunch's relaunch_1_burner and relaunch_2_bot
	StepTm1 = "tm1"
	StepTm2 = "tm2"
	StepTm3 = "tm3"
	StepRl1 = "rl1"
	StepRl2 = "rl2"
)

// IsReengagementFlowStep reports whether step is a re-engagement position.
func IsReengagementFlowStep(step string) bool {
	switch step {
	case StepR1, StepR2, StepR3, StepN1, StepF1, StepW1, StepT1:
		return true
	default:
		return IsOutboundFlowStep(step)
	}
}

// ReengagementFlowSteps returns the re-engagement vocabulary, in order.
func ReengagementFlowSteps() []string {
	return append([]string{StepR1, StepR2, StepR3, StepN1, StepF1, StepW1, StepT1}, OutboundFlowSteps()...)
}

// IsOutboundFlowStep reports whether step is one of the outbound stream's
// positions, which the re-engagement engine runs as its outbound stream. Its
// tokens carry team_1_launch's one-tap answers, which only a button press
// saves (outbound-answer-links), never the R2 answers' routing.
func IsOutboundFlowStep(step string) bool {
	switch step {
	case StepTm1, StepTm2, StepTm3, StepRl1, StepRl2:
		return true
	default:
		return false
	}
}

// OutboundFlowSteps returns the outbound stream's positions, in order.
func OutboundFlowSteps() []string {
	return []string{StepTm1, StepTm2, StepTm3, StepRl1, StepRl2}
}

// IsTokenFlowStep reports whether a token may carry step: an onboarding or a
// re-engagement position.
func IsTokenFlowStep(step string) bool {
	return IsFlowStep(step) || IsReengagementFlowStep(step)
}

// NewToken signs claims with the deployment's current key.
func NewToken(claims *TokenClaims) (string, error) {
	keys := session.DerivedKeys(TokenKeyPurpose)
	if len(keys) == 0 {
		return "", errors.New("no signing key")
	}
	return SignToken(keys[0], claims)
}

// Parse verifies a token against every key the deployment has. A token no held
// key verifies is checked again after the keys are reread: it may be signed
// with a key version the vault gained after this process read its keys (see
// session.RereadKeys).
func Parse(token string, now time.Time) (*TokenClaims, error) {
	claims, err := ParseToken(session.DerivedKeys(TokenKeyPurpose), token, now)
	if errors.Is(err, ErrTokenInvalid) {
		session.RereadKeys()
		claims, err = ParseToken(session.DerivedKeys(TokenKeyPurpose), token, now)
	}
	return claims, err
}

// In-app destinations a landing page routes to (mmm/onboarding/PLAN.md
// "Landing pages"): the apps register these as deep-link targets.
const (
	DestinationConnect  = "onboarding/connect"
	DestinationWidgets  = "onboarding/widgets"
	DestinationOffer    = "onboarding/offer"
	DestinationFeedback = "onboarding/feedback"
)

// Destination maps a campaign step to its in-app destination by the step's
// family keyword (e1_connect -> connect, e2_widget -> widgets, e3_last_chance and
// e4b_offer -> offer, e4_feedback -> feedback). Unknown steps land on the
// Connect tab, which is always a safe place to arrive.
func Destination(step string) string {
	s := strings.ToLower(step)
	switch {
	case strings.Contains(s, "feedback"), strings.Contains(s, "rating"):
		return DestinationFeedback
	case strings.Contains(s, "widget"):
		return DestinationWidgets
	case strings.Contains(s, "offer"), strings.Contains(s, "last_chance"), strings.Contains(s, "lastchance"), strings.Contains(s, "pro"), strings.Contains(s, "winback"):
		return DestinationOffer
	default:
		return DestinationConnect
	}
}

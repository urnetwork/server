package nginx

// The operator status token, the second check on the lb's hidden routes.
//
// The hidden lb prefix is one shared value that sits in configurations,
// generated files and request lines, so knowing it must not be enough to
// reach a service through the lb names. A route file that lists the sha256 of
// one or more tokens (RouteLb.StatusTokenSha256, warpctl's rendering of
// services.yml lb_status_tokens) makes every `/by/` route an operator route:
// its location exists only for a request that carries one of the tokens in
// lbStatusTokenHeader. To any other request the path is an unknown path of
// the lb server, with the same answer and the same limits.
//
//   - The token is read only over TLS. On TCP 80 a sender would have shown it
//     to the network, so there no request is an operator's; warpctl and the
//     monitor read the blocks on 443.
//   - The lb status, p/status, stays open: Route53's health check sends no
//     header and counts the 200. Without a token its body leaves out the
//     version.
//   - The header is taken off every request, on every name, so no service
//     and no connect handler ever sees a token.
//   - Two tokens are listed while one replaces the other, so neither the
//     fronts nor the senders have to change at the same moment.
//
// The route file holds hashes and not the tokens, since it lives in a
// world-readable file in the container. A route file without the field, from
// a services.yml that sets no token, leaves the routes as open as they were
// before it.

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
)

// The request header an operator's status token arrives in. warpctl
// (lbStatusTokenHeader) and the monitor (lbAltStatusTokenHeader) send it.
const lbStatusTokenHeader = "X-UR-Status-Token"

// The route file's token hashes as bytes. The table's parser has checked
// them; an error here carries no value.
func parseLbStatusTokenHashes(tokenSha256s []string) ([][sha256.Size]byte, error) {
	tokenHashes := make([][sha256.Size]byte, 0, len(tokenSha256s))
	for _, tokenSha256 := range tokenSha256s {
		var tokenHash [sha256.Size]byte
		if hex.DecodedLen(len(tokenSha256)) != len(tokenHash) {
			return nil, errors.New("lbalt front: an lb status token hash is not a sha256")
		}
		if _, err := hex.Decode(tokenHash[:], []byte(tokenSha256)); err != nil {
			return nil, errors.New("lbalt front: an lb status token hash is not a sha256")
		}
		tokenHashes = append(tokenHashes, tokenHash)
	}
	return tokenHashes, nil
}

// Takes the operator status token off a request, and returns whether the
// request may use the hidden lb routes: always when the route file lists no
// token, else only over TLS with exactly one token whose hash it lists. Every
// listed hash is compared, in constant time.
func (self *routeHttpTable) takeLbStatusToken(r *http.Request, overTls bool) bool {
	tokens := r.Header.Values(lbStatusTokenHeader)
	r.Header.Del(lbStatusTokenHeader)
	if len(self.lbStatusTokenHashes) == 0 {
		return true
	}
	if !overTls || len(tokens) != 1 {
		return false
	}
	tokenHash := sha256.Sum256([]byte(tokens[0]))
	matched := 0
	for _, lbStatusTokenHash := range self.lbStatusTokenHashes {
		matched |= subtle.ConstantTimeCompare(tokenHash[:], lbStatusTokenHash[:])
	}
	return matched == 1
}

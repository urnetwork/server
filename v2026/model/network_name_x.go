package model

// A new account signing in with X is named after its X handle (owner,
// 2026-12-06: "if sign in with x, use the x handle as the network name"): the
// login result of a new X account carries the suggestion
// (AuthLoginResult.NetworkName), which the sign-up's network name field starts
// with, and a network create with X resolves the handle's name again, so a
// name taken in between never fails the sign-up.
//
// The name follows the network name rules (ValidateNetworkName: lowercase
// letters, digits and dashes, at most 50 characters) with the apps' minimum of
// 6 characters (their sign-up field refuses fewer, "Network names must be 6
// characters or more"), and must be free (the fuzzy network name search, as
// for /auth/network-check, the exact name, and the name's reclaim cooldown, as
// network create checks it): the handle normalized (lowercase, "_" as "-",
// other characters dropped), as is when that is valid and free, else with the
// smallest numeric suffix that is ("alice-b" taken: "alice-b-1"; "bob", too
// short: "bob-10"). An existing account keeps its name: only a new network is
// named, and adding X as a sign-in method renames nothing.

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/urnetwork/server/v2026"
)

// The handle's base when nothing of it is usable.
const xHandleNetworkNameFallbackBase = "x-user"

// Room for a suffix within the 50 characters of a network name.
const xHandleNetworkNameMaxBaseLength = 40

// The apps' sign-up field takes 6 characters or more (network_name_length_error),
// one more than the server's own minimum, so a suggestion is never shorter.
const xHandleNetworkNameMinLength = 6

// The suffixes tried against the name search, and the ones of those also
// checked against the database, before a random name is used instead.
const (
	xHandleNetworkNameMaxCandidates = 1000
	xHandleNetworkNameMaxHeldChecks = 8
)

var xHandleDashRunPattern = regexp.MustCompile(`-+`)

// The handle as a network name base: lowercase, "_" and spaces as "-", other
// characters dropped, dashes collapsed and trimmed, at most
// xHandleNetworkNameMaxBaseLength characters.
func xHandleNetworkNameBase(handle string) string {
	handle = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(handle), "@"))
	var b strings.Builder
	for _, char := range handle {
		switch {
		case 'a' <= char && char <= 'z', '0' <= char && char <= '9':
			b.WriteRune(char)
		case char == '_', char == '-', char == ' ', char == '.':
			b.WriteRune('-')
		}
	}
	base := xHandleDashRunPattern.ReplaceAllString(b.String(), "-")
	base = strings.Trim(base, "-")
	if xHandleNetworkNameMaxBaseLength < len(base) {
		base = strings.TrimRight(base[:xHandleNetworkNameMaxBaseLength], "-")
	}
	if base == "" {
		base = xHandleNetworkNameFallbackBase
	}
	return base
}

// The candidate names of a handle, in order: its base, then the base with
// the suffixes 1, 2, ... Only valid network names of at least
// xHandleNetworkNameMinLength characters are yielded.
func xHandleNetworkNameCandidates(handle string, yield func(networkName string) bool) {
	valid := func(candidate string) bool {
		_, err := ValidateNetworkName(candidate)
		return err == nil && xHandleNetworkNameMinLength <= len(candidate)
	}
	base := xHandleNetworkNameBase(handle)
	if valid(base) {
		if !yield(base) {
			return
		}
	}
	for suffix := 1; suffix <= xHandleNetworkNameMaxCandidates; suffix += 1 {
		candidate := fmt.Sprintf("%s-%d", base, suffix)
		if !valid(candidate) {
			continue
		}
		if !yield(candidate) {
			return
		}
	}
}

// The first candidate name of the handle that is free, by taken; "" when none
// of the candidates is.
func xHandleNetworkName(handle string, taken func(networkName string) bool) string {
	networkName := ""
	xHandleNetworkNameCandidates(handle, func(candidate string) bool {
		if taken(candidate) {
			return true
		}
		networkName = candidate
		return false
	})
	return networkName
}

// Whether the name is one of the handle's candidates: its base, or the base
// with a numeric suffix.
func isXHandleNetworkName(handle string, networkName string) bool {
	normalized, err := ValidateNetworkName(networkName)
	if err != nil {
		return false
	}
	base := xHandleNetworkNameBase(handle)
	if normalized == base {
		return true
	}
	suffix, found := strings.CutPrefix(normalized, base+"-")
	if !found || suffix == "" || suffix[0] == '0' {
		return false
	}
	for _, char := range suffix {
		if char < '0' || '9' < char {
			return false
		}
	}
	return true
}

// The handle's free network name: the fuzzy name search decides first, and
// the database confirms a candidate the search passes (a few at most, so a
// request cannot spend unbounded reads). Never "": past the candidates, a
// random name as for an instant account.
func suggestXNetworkName(ctx context.Context, handle string) string {
	heldChecks := 0
	networkName := xHandleNetworkName(handle, func(candidate string) bool {
		if networkNameNearAnotherNetwork(ctx, candidate, nil) {
			return true
		}
		if xHandleNetworkNameMaxHeldChecks <= heldChecks {
			return true
		}
		heldChecks += 1
		held := false
		server.Tx(ctx, func(tx server.PgTx) {
			// network create refuses a name in its reclaim cooldown
			held = networkNameUnavailableInTx(ctx, tx, candidate)
		})
		return held
	})
	if networkName != "" {
		return networkName
	}
	if randomName, err := generateRandomNetworkName(); err == nil {
		return randomName
	}
	return xHandleNetworkNameBase(handle)
}

// The network name an X sign-up is created with: the name asked for, unless
// it is empty or one of the handle's own names, which is resolved to the
// handle's free name now. It runs before network create's limiter, so it
// reads names only for a token that verifies (an hmac under the api's key,
// no request to X) and then a bounded few (suggestXNetworkName); a forged
// token reads nothing.
func xSignUpNetworkName(
	ctx context.Context,
	requestedNetworkName string,
	authJwt string,
	taken func(ctx context.Context, networkName string) bool,
	suggest func(ctx context.Context, handle string) string,
) string {
	parsed, err := ParseAuthJwt(authJwt, AuthTypeX)
	if err != nil || parsed.XUsername == "" {
		return requestedNetworkName
	}
	if strings.TrimSpace(requestedNetworkName) != "" && !isXHandleNetworkName(parsed.XUsername, requestedNetworkName) {
		return requestedNetworkName
	}
	if strings.TrimSpace(requestedNetworkName) != "" {
		// the handle's name the field was filled with, still free
		if normalized, err := ValidateNetworkName(requestedNetworkName); err == nil && !taken(ctx, normalized) {
			return normalized
		}
	}
	return suggest(ctx, parsed.XUsername)
}

// Whether a valid network name is taken: the fuzzy name search, then the
// exact name and its reclaim cooldown, as network create checks it.
func networkNameTaken(ctx context.Context, networkName string) bool {
	if networkNameNearAnotherNetwork(ctx, networkName, nil) {
		return true
	}
	held := false
	server.Tx(ctx, func(tx server.PgTx) {
		held = networkNameUnavailableInTx(ctx, tx, networkName)
	})
	return held
}

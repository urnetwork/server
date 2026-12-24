package model

import (
	"crypto/sha256"
	"encoding/hex"
)

// The Embed terms a network accepts to start its starter pack (owner
// decision 2026-12-08: "accepting the embed terms is just visit ur.io/embed
// and accept the terms, which are stored in the db"). Each version's text is
// a constant: a change of the terms is a new version, never an edit, so the
// SHA-256 an acceptance records names the exact markdown it was served. Data
// amounts are decimal (1 TB = 10^12 bytes), as the owner states them.

// The version an approval offers.
const EmbedTermsVersion = "v1"

const embedTermsV1Markdown = `# URnetwork Embed starter terms (v1)

- The Embed starter pack is free while we work out the Embed agreement with you.
- It covers up to 100,000 monthly active users.
- The pack is 1 TB of data a month. Until an agreement is in place there is no billing and no cutoff up to 10 TB a month, plus the daily 30 GiB every network gets.
- It runs for 3 months from activation, then continues under the agreement or an extension.
- There is no uptime or support guarantee during the starter period.
- The URnetwork terms of service at https://ur.io/terms apply.
`

// Every version a network may have accepted, by version.
var embedTermsMarkdown = map[string]string{
	"v1": embedTermsV1Markdown,
}

// EmbedTermsMarkdown is the exact markdown of a version of the terms, and
// whether the version exists.
func EmbedTermsMarkdown(version string) (markdown string, ok bool) {
	markdown, ok = embedTermsMarkdown[version]
	return
}

// EmbedTermsSha256 is the SHA-256, in hex, of the exact markdown of a version
// of the terms, as an acceptance records it.
func EmbedTermsSha256(markdown string) string {
	sum := sha256.Sum256([]byte(markdown))
	return hex.EncodeToString(sum[:])
}

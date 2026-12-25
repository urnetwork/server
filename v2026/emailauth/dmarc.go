package emailauth

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// The DMARC policies (RFC 7489 §6.3).
const (
	DmarcPolicyNone       = "none"
	DmarcPolicyQuarantine = "quarantine"
	DmarcPolicyReject     = "reject"
)

// The version tag a DMARC record starts with. RFC 7489 §6.3: it must match
// precisely, and a TXT value that does not start with it is not a DMARC
// record.
const dmarcVersion = "v=DMARC1"

// A parsed DMARC record: the policies a receiver applies.
type Dmarc struct {
	// p, lower case
	Policy string
	// sp, lower case; "" when the record has none, and the domain's policy
	// then applies to its subdomains
	SubdomainPolicy string
}

// The DMARC records among a name's TXT values: those that start with the
// version tag, followed by the end, a separator or white space.
func dmarcRecords(txts []string) []string {
	records := []string{}
	for _, txt := range txts {
		trimmed := strings.TrimSpace(txt)
		rest, ok := strings.CutPrefix(trimmed, dmarcVersion)
		if !ok {
			continue
		}
		if rest == "" || rest[0] == ';' || rest[0] == ' ' || rest[0] == '\t' {
			records = append(records, trimmed)
		}
	}
	return records
}

// ParseDmarc parses one DMARC record: a tag list whose first tag is the
// version, with a valid p and, when present, a valid sp. Tags this package
// does not judge are kept out of the result; a tag without a value, or one
// given twice, makes the record unparseable.
func ParseDmarc(record string) (*Dmarc, error) {
	tags, err := parseTagList(record)
	if err != nil {
		return nil, err
	}
	if len(tags) == 0 || tags[0].name != "v" || tags[0].value != "DMARC1" {
		return nil, errors.New("the record does not start with v=DMARC1")
	}
	values := map[string]string{}
	for _, tag := range tags {
		values[tag.name] = tag.value
	}
	validPolicy := func(policy string) bool {
		switch policy {
		case DmarcPolicyNone, DmarcPolicyQuarantine, DmarcPolicyReject:
			return true
		}
		return false
	}
	dmarc := &Dmarc{}
	policy, ok := values["p"]
	if !ok {
		return nil, errors.New("the record has no p")
	}
	dmarc.Policy = strings.ToLower(policy)
	if !validPolicy(dmarc.Policy) {
		return nil, fmt.Errorf("p=%s is not a policy", truncatedDetail(policy))
	}
	if subdomainPolicy, ok := values["sp"]; ok {
		dmarc.SubdomainPolicy = strings.ToLower(subdomainPolicy)
		if !validPolicy(dmarc.SubdomainPolicy) {
			return nil, fmt.Errorf("sp=%s is not a policy", truncatedDetail(subdomainPolicy))
		}
	}
	return dmarc, nil
}

// CheckDmarc judges the DMARC record of domain as resolver serves it.
func CheckDmarc(ctx context.Context, resolver Resolver, domain *Domain) ([]Finding, error) {
	txts, err := resolver.LookupTXT(ctx, dmarcName(domain.Name))
	if err != nil {
		return nil, err
	}
	found := func(code string, detail string) []Finding {
		return []Finding{{Domain: domain.Name, Kind: KindDmarc, Code: code, Detail: detail}}
	}
	records := dmarcRecords(txts)
	switch len(records) {
	case 0:
		return found(DmarcMissing, ""), nil
	case 1:
	default:
		// a receiver applies no policy at all (RFC 7489 §6.6.3)
		return found(DmarcMultiple, fmt.Sprintf("records=%d", len(records))), nil
	}
	dmarc, err := ParseDmarc(records[0])
	if err != nil {
		return found(DmarcUnparseable, err.Error()), nil
	}
	findings := []Finding{}
	if dmarc.Policy != DmarcPolicyReject {
		findings = append(findings, found(DmarcPolicyNotReject, "p="+dmarc.Policy)...)
	}
	if dmarc.SubdomainPolicy != "" && dmarc.SubdomainPolicy != DmarcPolicyReject {
		findings = append(findings, found(DmarcSubdomainPolicyNotReject, "sp="+dmarc.SubdomainPolicy)...)
	}
	return findings, nil
}

// One tag of a DMARC or DKIM tag list: its name, lower case, and its value,
// trimmed.
type tag struct {
	name  string
	value string
}

// Parses a tag list (RFC 7489 §6.4, RFC 6376 §3.2): tags separated by
// semicolons, white space around each, an empty last tag allowed. A tag
// without "=", with an empty name, or given twice is an error.
func parseTagList(record string) ([]tag, error) {
	tags := []tag{}
	seen := map[string]bool{}
	for _, part := range strings.Split(record, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("the tag %s has no value", truncatedDetail(part))
		}
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			return nil, errors.New("a tag has no name")
		}
		if seen[name] {
			return nil, fmt.Errorf("the tag %s is given twice", name)
		}
		seen[name] = true
		tags = append(tags, tag{name: name, value: strings.TrimSpace(value)})
	}
	return tags, nil
}

// The most of a record's value a detail shows: a policy or a tag name fits,
// a key does not.
const detailValueMaxLength = 24

// A value shown in a detail, bounded: a record's text never reaches an alert
// whole.
func truncatedDetail(value string) string {
	if len(value) <= detailValueMaxLength {
		return value
	}
	return value[:detailValueMaxLength] + "..."
}

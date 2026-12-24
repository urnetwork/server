package emailauth

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// RFC 7208 §4.6.4: one SPF evaluation makes at most 10 DNS-querying terms
// (include, a, mx, ptr, exists and the redirect modifier), across every record
// it includes or redirects to; one more is a permerror, and a receiver treats
// the domain as having no usable SPF. A protocol limit, not a tunable.
const spfMaxLookups = 10

// The version token an SPF record starts with (RFC 7208 §4.5), compared
// without regard to case.
const spfVersion = "v=spf1"

// The qualifiers (RFC 7208 §4.6.2).
const (
	SpfPass     = '+'
	SpfFail     = '-'
	SpfSoftFail = '~'
	SpfNeutral  = '?'
)

// One mechanism of an SPF record.
type SpfTerm struct {
	// SpfPass, SpfFail, SpfSoftFail or SpfNeutral; SpfPass when the term has
	// none
	Qualifier byte
	// all, include, a, mx, ptr, ip4, ip6 or exists, lower case
	Mechanism string
	// the domain-spec or address after ':', without a /cidr; "" when none
	Value string
}

// A parsed SPF record.
type Spf struct {
	Terms []SpfTerm
	// the redirect modifier's domain-spec; "" when none
	Redirect string
}

// The SPF records among a name's TXT values: those whose first token is the
// version.
func spfRecords(txts []string) []string {
	records := []string{}
	for _, txt := range txts {
		fields := strings.Fields(txt)
		if 0 < len(fields) && strings.EqualFold(fields[0], spfVersion) {
			records = append(records, txt)
		}
	}
	return records
}

// ParseSpf parses one SPF record: the version, then mechanisms and
// modifiers. An unknown mechanism, a mechanism without the value it needs, an
// address that does not parse, or redirect given twice makes the record
// unparseable (a permerror). Modifiers other than redirect are kept out.
func ParseSpf(record string) (*Spf, error) {
	fields := strings.Fields(record)
	if len(fields) == 0 || !strings.EqualFold(fields[0], spfVersion) {
		return nil, errors.New("the record does not start with v=spf1")
	}
	spf := &Spf{Terms: []SpfTerm{}}
	redirects := 0
	for _, field := range fields[1:] {
		if name, value, ok := spfModifier(field); ok {
			if strings.EqualFold(name, "redirect") {
				redirects += 1
				if 1 < redirects {
					return nil, errors.New("redirect is given twice")
				}
				if value == "" {
					return nil, errors.New("redirect has no domain")
				}
				spf.Redirect = strings.ToLower(value)
			}
			continue
		}
		term, err := parseSpfTerm(field)
		if err != nil {
			return nil, err
		}
		spf.Terms = append(spf.Terms, term)
	}
	return spf, nil
}

// A modifier is name=value, where the name starts with a letter and holds
// letters, digits, "-", "_" and "." (RFC 7208 §12).
func spfModifier(field string) (name string, value string, ok bool) {
	name, value, ok = strings.Cut(field, "=")
	if !ok || name == "" {
		return "", "", false
	}
	for i, c := range name {
		letter := 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
		if i == 0 && !letter {
			return "", "", false
		}
		if !letter && !('0' <= c && c <= '9') && c != '-' && c != '_' && c != '.' {
			return "", "", false
		}
	}
	return name, value, true
}

func parseSpfTerm(field string) (SpfTerm, error) {
	term := SpfTerm{Qualifier: SpfPass}
	switch field[0] {
	case SpfPass, SpfFail, SpfSoftFail, SpfNeutral:
		term.Qualifier = field[0]
		field = field[1:]
	}
	name, value, hasValue := strings.Cut(field, ":")
	cidr := ""
	if !hasValue {
		// a and mx may carry a /cidr without a domain
		name, cidr, _ = strings.Cut(name, "/")
	}
	term.Mechanism = strings.ToLower(name)
	switch term.Mechanism {
	case "all":
		if hasValue || cidr != "" {
			return SpfTerm{}, errors.New("all takes no value")
		}
	case "include", "exists":
		if !hasValue || value == "" {
			return SpfTerm{}, fmt.Errorf("%s has no domain", term.Mechanism)
		}
		term.Value = strings.ToLower(value)
	case "a", "mx":
		if hasValue {
			domainSpec, _, _ := strings.Cut(value, "/")
			if domainSpec == "" {
				return SpfTerm{}, fmt.Errorf("%s has an empty domain", term.Mechanism)
			}
			term.Value = strings.ToLower(domainSpec)
		}
	case "ptr":
		if hasValue {
			if value == "" {
				return SpfTerm{}, errors.New("ptr has an empty domain")
			}
			term.Value = strings.ToLower(value)
		}
	case "ip4", "ip6":
		if !hasValue || value == "" {
			return SpfTerm{}, fmt.Errorf("%s has no address", term.Mechanism)
		}
		address, _, _ := strings.Cut(value, "/")
		parsed, err := netip.ParseAddr(address)
		if err != nil || (term.Mechanism == "ip4") != parsed.Is4() {
			return SpfTerm{}, fmt.Errorf("%s has an invalid address", term.Mechanism)
		}
		if _, err := netip.ParsePrefix(value); err != nil && strings.Contains(value, "/") {
			return SpfTerm{}, fmt.Errorf("%s has an invalid prefix", term.Mechanism)
		}
		term.Value = value
	default:
		return SpfTerm{}, fmt.Errorf("%s is not a mechanism", truncatedDetail(term.Mechanism))
	}
	return term, nil
}

// The qualifier of the record's first all, where evaluation of a sender that
// matched nothing earlier ends.
func (self *Spf) allQualifier() (byte, bool) {
	for _, term := range self.Terms {
		if term.Mechanism == "all" {
			return term.Qualifier, true
		}
	}
	return 0, false
}

// Whether a domain-spec holds a macro (RFC 7208 §7), which only a receiver
// evaluating one sender can expand.
func spfMacro(domainSpec string) bool {
	return strings.Contains(domainSpec, "%")
}

// A walk of the records an evaluation reads: the domain's own, and every
// record it includes or redirects to, each read once, counting the
// DNS-querying terms as RFC 7208 §4.6.4 counts them.
type spfWalk struct {
	ctx      context.Context
	resolver Resolver
	// the terms that query DNS so far; the walk stops past spfMaxLookups
	lookups int
	// each target read, nil when it has no single valid record
	records map[string]*Spf
	// why the first invalid target is invalid, "" while every target read
	// holds exactly one valid record
	targetInvalid string
}

func newSpfWalk(ctx context.Context, resolver Resolver) *spfWalk {
	return &spfWalk{
		ctx:      ctx,
		resolver: resolver,
		records:  map[string]*Spf{},
	}
}

// The record of an include or redirect target, read once; nil, with the
// reason kept, when it has none, more than one, or one that does not parse.
// An error is a lookup that did not answer.
func (self *spfWalk) target(domain string) (*Spf, error) {
	if record, ok := self.records[domain]; ok {
		return record, nil
	}
	txts, err := self.resolver.LookupTXT(self.ctx, domain)
	if err != nil {
		return nil, err
	}
	invalid := func(reason string) {
		self.records[domain] = nil
		if self.targetInvalid == "" {
			self.targetInvalid = domain + ": " + reason
		}
	}
	records := spfRecords(txts)
	switch len(records) {
	case 0:
		invalid("no SPF record")
		return nil, nil
	case 1:
	default:
		invalid(fmt.Sprintf("%d SPF records", len(records)))
		return nil, nil
	}
	record, err := ParseSpf(records[0])
	if err != nil {
		invalid(err.Error())
		return nil, nil
	}
	self.records[domain] = record
	return record, nil
}

// Counts the record's DNS-querying terms, and walks into each include, and
// the redirect when the record has no all, until the count passes the limit.
// A target behind a macro counts its one lookup and is not followed. A cycle
// of includes counts until it passes the limit, as an evaluation would.
func (self *spfWalk) walk(record *Spf) error {
	follow := func(domainSpec string) error {
		self.lookups += 1
		if spfMaxLookups < self.lookups || spfMacro(domainSpec) {
			return nil
		}
		target, err := self.target(domainSpec)
		if err != nil || target == nil {
			return err
		}
		return self.walk(target)
	}
	for _, term := range record.Terms {
		if spfMaxLookups < self.lookups {
			return nil
		}
		switch term.Mechanism {
		case "include":
			if err := follow(term.Value); err != nil {
				return err
			}
		case "a", "mx", "ptr", "exists":
			self.lookups += 1
		}
	}
	if _, ok := record.allQualifier(); !ok && record.Redirect != "" && self.lookups <= spfMaxLookups {
		return follow(record.Redirect)
	}
	return nil
}

// What a sender that matches no mechanism gets: the record's all, else its
// redirect target's, else neutral. 0 when the walk could not read the
// redirect target.
func (self *spfWalk) effectiveAll(record *Spf, depth int) byte {
	if qualifier, ok := record.allQualifier(); ok {
		return qualifier
	}
	if record.Redirect == "" {
		return SpfNeutral
	}
	target := self.records[record.Redirect]
	if target == nil || spfMaxLookups < depth {
		return 0
	}
	return self.effectiveAll(target, depth+1)
}

// CheckSpf judges the SPF record of domain as resolver serves it, with every
// record it includes or redirects to.
func CheckSpf(ctx context.Context, resolver Resolver, domain *Domain) ([]Finding, error) {
	txts, err := resolver.LookupTXT(ctx, domain.Name)
	if err != nil {
		return nil, err
	}
	findings := []Finding{}
	found := func(code string, detail string) {
		findings = append(findings, Finding{Domain: domain.Name, Kind: KindSpf, Code: code, Detail: detail})
	}
	records := spfRecords(txts)
	switch len(records) {
	case 0:
		found(SpfMissing, "")
		return findings, nil
	case 1:
	default:
		// a permerror: a receiver uses neither (RFC 7208 §4.5)
		found(SpfMultiple, fmt.Sprintf("records=%d", len(records)))
		return findings, nil
	}
	if domain.ExactSpf != "" && strings.TrimSpace(records[0]) != domain.ExactSpf {
		found(SpfNotExact, "not "+domain.ExactSpf)
	}
	spf, err := ParseSpf(records[0])
	if err != nil {
		found(SpfUnparseable, err.Error())
		return findings, nil
	}
	walk := newSpfWalk(ctx, resolver)
	if err := walk.walk(spf); err != nil {
		return nil, err
	}
	switch walk.effectiveAll(spf, 0) {
	case SpfPass:
		found(SpfPermissiveAll, "+all")
	case SpfNeutral:
		if _, ok := spf.allQualifier(); ok || spf.Redirect != "" {
			found(SpfPermissiveAll, "?all")
		} else {
			found(SpfPermissiveAll, "no all")
		}
	}
	// an include whose record passes every sender passes them here too
	for _, term := range spf.Terms {
		if term.Mechanism != "include" || term.Qualifier != SpfPass {
			continue
		}
		if target := walk.records[term.Value]; target != nil && walk.effectiveAll(target, 1) == SpfPass {
			found(SpfPermissiveAll, "include:"+term.Value+" passes every sender")
		}
	}
	if spfMaxLookups < walk.lookups {
		found(SpfTooManyLookups, fmt.Sprintf("lookups>%d", spfMaxLookups))
	}
	if walk.targetInvalid != "" {
		found(SpfTargetInvalid, walk.targetInvalid)
	}
	return findings, nil
}

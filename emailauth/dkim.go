package emailauth

import (
	"context"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// The DKIM key types (RFC 6376 §3.6.1, RFC 8463).
const (
	DkimKeyTypeRsa     = "rsa"
	DkimKeyTypeEd25519 = "ed25519"
)

// A DKIM selector's published key.
type DkimKey struct {
	// DkimKeyTypeRsa or DkimKeyTypeEd25519
	KeyType string
	// the RSA modulus length, or 256 for an Ed25519 key
	Bits int
	// p is empty: the key is revoked (RFC 6376 §3.6.1)
	Revoked bool
}

// The key records among a selector's TXT values: those whose tag list has a
// p tag. A value that is not a tag list, or has no p, is something else
// published at the name.
func dkimRecords(txts []string) []string {
	records := []string{}
	for _, txt := range txts {
		tags, err := parseTagList(txt)
		if err != nil {
			// a key record that does not parse is still a key record when it
			// names p; ParseDkimKey says what is wrong with it
			if strings.Contains(strings.ToLower(txt), "p=") {
				records = append(records, txt)
			}
			continue
		}
		for _, tag := range tags {
			if tag.name == "p" {
				records = append(records, txt)
				break
			}
		}
	}
	return records
}

// ParseDkimKey parses a selector's key record: v, when present, first and
// DKIM1; k, when present, rsa or ed25519; and p, the base64 key, empty for a
// revoked key. An RSA key is a SubjectPublicKeyInfo, or a bare PKCS #1 key as
// some publishers write it; an Ed25519 key is its 32 bytes.
func ParseDkimKey(record string) (*DkimKey, error) {
	tags, err := parseTagList(record)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for i, tag := range tags {
		if tag.name == "v" && (i != 0 || tag.value != "DKIM1") {
			return nil, errors.New("v is not DKIM1 first")
		}
		values[tag.name] = tag.value
	}
	key := &DkimKey{KeyType: DkimKeyTypeRsa}
	if keyType, ok := values["k"]; ok {
		key.KeyType = strings.ToLower(keyType)
	}
	encoded, ok := values["p"]
	if !ok {
		return nil, errors.New("the record has no p")
	}
	// the key may be folded with white space
	encoded = strings.Join(strings.Fields(encoded), "")
	if encoded == "" {
		key.Revoked = true
		return key, nil
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errors.New("p is not base64")
	}
	switch key.KeyType {
	case DkimKeyTypeRsa:
		var publicKey *rsa.PublicKey
		if parsed, err := x509.ParsePKIXPublicKey(raw); err == nil {
			rsaKey, ok := parsed.(*rsa.PublicKey)
			if !ok {
				return nil, errors.New("p is not an RSA key")
			}
			publicKey = rsaKey
		} else if pkcs1Key, err := x509.ParsePKCS1PublicKey(raw); err == nil {
			publicKey = pkcs1Key
		} else {
			return nil, errors.New("p is not an RSA public key")
		}
		key.Bits = publicKey.N.BitLen()
	case DkimKeyTypeEd25519:
		if len(raw) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("p is not %d bytes", ed25519.PublicKeySize)
		}
		key.Bits = 8 * ed25519.PublicKeySize
	default:
		return nil, fmt.Errorf("k=%s is not a key type", truncatedDetail(key.KeyType))
	}
	return key, nil
}

// CheckDkim judges the key of each selector domain signs with, as resolver
// serves them, with any CNAME followed: a missing, duplicated, revoked or
// unparseable key is a regression, and an RSA key shorter than
// settings.MinRsaKeyBits a Warning.
func CheckDkim(ctx context.Context, resolver Resolver, domain *Domain, settings *Settings) ([]Finding, error) {
	findings := []Finding{}
	for _, selector := range domain.DkimSelectors {
		txts, err := resolver.LookupTXT(ctx, dkimName(selector, domain.Name))
		if err != nil {
			return nil, err
		}
		found := func(code string, detail string, warning bool) {
			findings = append(findings, Finding{
				Domain:   domain.Name,
				Selector: selector,
				Kind:     KindDkim,
				Code:     code,
				Detail:   detail,
				Warning:  warning,
			})
		}
		records := dkimRecords(txts)
		switch len(records) {
		case 0:
			found(DkimMissing, "", false)
			continue
		case 1:
		default:
			found(DkimMultiple, fmt.Sprintf("records=%d", len(records)), false)
			continue
		}
		key, err := ParseDkimKey(records[0])
		switch {
		case err != nil:
			found(DkimInvalidKey, err.Error(), false)
		case key.Revoked:
			found(DkimEmptyKey, "", false)
		case key.KeyType == DkimKeyTypeRsa && key.Bits < settings.MinRsaKeyBits:
			found(DkimWeakKey, fmt.Sprintf("bits=%d", key.Bits), true)
		}
	}
	return findings, nil
}

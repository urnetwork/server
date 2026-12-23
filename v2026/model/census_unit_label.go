package model

// The unit labels of the published censuses (owner decision, 2026-12-12:
// "Fresh key per build"). The extender pool's census and capture the flag's
// census publish a unit for every row: the /29 of an IPv4 address or the /48
// of an IPv6 address. They published it keyed with verify.yml's egress hash
// key, the key every signed trail hop and every pin keys the same prefixes
// with, so a unit joined a census row to every other census and to the verify
// evidence of the same prefix. Each build now labels its units with a key of
// its own, drawn from crypto/rand for the build and never stored: a label
// names one unit within its build, and no label joins two builds, or a build
// to the verify index.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"net/netip"
)

// The size of a build's label key.
const CensusUnitLabelKeySize = 32

const (
	censusUnitLabelDomain       = "urnetwork/census-unit-label/v1"
	censusUnitLabelOfUnitDomain = "urnetwork/census-unit-label-of-unit/v1"
)

// A fresh label key for one build. The caller keeps it only for the build.
func NewCensusUnitLabelKey() []byte {
	key := make([]byte, CensusUnitLabelKeySize)
	// crypto/rand.Read never fails: it crashes the program rather than
	// return an error
	rand.Read(key)
	return key
}

// The label of an address's unit under a build's key: its /29 (IPv4) or /48
// (IPv6) at the granularity of the verify settings, which the head's units
// use too.
func CensusUnitLabel(ip netip.Addr, key []byte, settings *VerifySettings) [32]byte {
	ip = ip.Unmap()
	if ip.Is4() {
		ip = netip.PrefixFrom(ip, settings.EgressHashV4Prefix).Masked().Addr()
	} else if ip.Is6() {
		ip = netip.PrefixFrom(ip, settings.EgressHashV6Prefix).Masked().Addr()
	}
	h := hmac.New(sha256.New, key)
	h.Write([]byte(censusUnitLabelDomain))
	h.Write(ip.AsSlice())
	return [32]byte(h.Sum(nil))
}

// The label under a build's key of a unit the verify index keyed: a prefix
// hash that the verify head model pinned or a presence sample recorded
// (VerifyEgressIpHashWithSettings). One unit has one label in a build.
func CensusUnitLabelOfUnit(unit [32]byte, key []byte) [32]byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(censusUnitLabelOfUnitDomain))
	h.Write(unit[:])
	return [32]byte(h.Sum(nil))
}

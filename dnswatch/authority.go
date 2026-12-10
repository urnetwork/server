package dnswatch

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
)

// AuthorityResolver asks domain's authoritative servers: the IPv4 addresses
// recursive answers for each of the domain's expected nameservers, in the
// order of Domain.Ns, until one answers. The expected nameservers are asked,
// not the ones the delegation names now, so a changed delegation is seen by
// the public resolvers' NS answers while the authority keeps answering for the
// zone we expect. An error is a domain none of whose nameservers resolved.
func AuthorityResolver(ctx context.Context, recursive Resolver, domain *Domain, settings *ResolverSettings) (Resolver, error) {
	resolvers := []Resolver{}
	var lastErr error
	for _, nameserver := range domain.Ns {
		records, err := recursive.Lookup(ctx, nameserver, TypeA)
		if err != nil {
			lastErr = err
			continue
		}
		for _, value := range typedData(records, TypeA) {
			address, err := netip.ParseAddr(value)
			if err != nil {
				continue
			}
			resolvers = append(resolvers, NewAuthoritativeResolver(net.JoinHostPort(address.String(), "53"), settings))
		}
	}
	if len(resolvers) == 0 {
		if lastErr == nil {
			lastErr = errors.New("no nameserver of the domain has an address")
		}
		return nil, lastErr
	}
	return NewFailoverResolver(resolvers...), nil
}

// A Resolver that asks each of its resolvers in order until one answers.
type failoverResolver struct {
	resolvers []Resolver
}

// NewFailoverResolver asks resolvers in order and returns the first answer;
// the error of the last one when none answers.
func NewFailoverResolver(resolvers ...Resolver) Resolver {
	return &failoverResolver{resolvers: slices.Clone(resolvers)}
}

func (self *failoverResolver) Lookup(ctx context.Context, name string, recordType RecordType) ([]Record, error) {
	lastErr := errors.New("no resolver")
	for _, resolver := range self.resolvers {
		records, err := resolver.Lookup(ctx, name, recordType)
		if err == nil {
			return records, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

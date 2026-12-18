package utils

import (
	"fmt"
	"io"
	"net/netip"
)

// ParseIPs parses each value as an IPv4 or IPv6 address, keeping order and
// duplicates.
func ParseIPs(values []string) ([]netip.Addr, error) {
	addrs := make([]netip.Addr, 0, len(values))
	for _, value := range values {
		addr, err := parseIP(value)
		if err != nil {
			return nil, err
		}
		addrs = append(addrs, addr)
	}
	return addrs, nil
}

// DedupeIPs returns addrs without duplicates, in first-seen order. An
// IPv4-mapped IPv6 address (::ffff:a.b.c.d) is treated as the IPv4 address it
// maps, which is how the API canonicalizes it; the first spelling seen is kept.
// addrs is not modified.
func DedupeIPs(addrs []netip.Addr) []netip.Addr {
	set := newIPSet(len(addrs))
	for _, addr := range addrs {
		set.add(addr)
	}
	return set.addrs
}

// ParseUniqueIPs parses values and then every whitespace-separated word read
// from r, and returns the distinct addresses in first-seen order, as
// DedupeIPs would. r may be nil. Input from r is streamed, so it is never held
// in memory as a whole, and a word seen before is neither copied nor parsed
// again.
func ParseUniqueIPs(values []string, r io.Reader) ([]netip.Addr, error) {
	set := newIPSet(len(values))
	for _, value := range values {
		addr, err := parseIP(value)
		if err != nil {
			return nil, err
		}
		set.add(addr)
	}
	if r == nil {
		return set.addrs, nil
	}
	// words holds each distinct spelling read so far. Looking up
	// words[string(word)] does not allocate, so repeated lines cost no
	// allocation or parse.
	words := make(map[string]struct{})
	err := scanWords(r, func(word []byte) error {
		if _, ok := words[string(word)]; ok {
			return nil
		}
		value := string(word)
		addr, err := parseIP(value)
		if err != nil {
			return err
		}
		words[value] = struct{}{}
		set.add(addr)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return set.addrs, nil
}

func parseIP(value string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(value)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("invalid IP address %q", value)
	}
	return addr, nil
}

// ipSet collects distinct addresses in first-seen order. netip.Addr is a
// comparable value type, so keys cost no allocation of their own.
type ipSet struct {
	seen  map[netip.Addr]struct{}
	addrs []netip.Addr
}

func newIPSet(size int) *ipSet {
	return &ipSet{
		seen:  make(map[netip.Addr]struct{}, size),
		addrs: make([]netip.Addr, 0, size),
	}
}

func (s *ipSet) add(addr netip.Addr) {
	key := addr.Unmap()
	if _, ok := s.seen[key]; ok {
		return
	}
	s.seen[key] = struct{}{}
	s.addrs = append(s.addrs, addr)
}

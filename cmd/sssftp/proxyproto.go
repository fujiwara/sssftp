package main

import (
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/pires/go-proxyproto"
)

// proxyHeaderTimeout is how long a connection from a trusted network may
// take to send its PROXY protocol header.
const proxyHeaderTimeout = 10 * time.Second

// parseTrustedNetworks parses a comma-separated list of networks in CIDR
// notation, or single addresses.
func parseTrustedNetworks(list string) ([]string, error) {
	var networks []string
	for item := range strings.SplitSeq(list, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, _, err := net.ParseCIDR(item); err != nil && net.ParseIP(item) == nil {
			return nil, fmt.Errorf("%q is neither a network in CIDR notation nor an address", item)
		}
		networks = append(networks, item)
	}
	return networks, nil
}

// withProxyProtocol wraps l so that a connection from one of the trusted
// networks must begin with a PROXY protocol header (version 1 or 2), and
// reports the client address the header names as its remote address.
//
// A connection from anywhere else is served as it is, with its own
// address: nothing it sends is taken for a header, so a client cannot
// claim an address by sending one.
func withProxyProtocol(l net.Listener, trusted []string) (net.Listener, error) {
	if len(trusted) == 0 {
		return nil, fmt.Errorf("the PROXY protocol needs the networks to trust it from")
	}
	policy, err := proxyproto.PolicyFromRanges(trusted, proxyproto.REQUIRE, proxyproto.SKIP)
	if err != nil {
		return nil, err
	}
	return &proxyproto.Listener{
		Listener:          l,
		ConnPolicy:        policy,
		ReadHeaderTimeout: proxyHeaderTimeout,
	}, nil
}

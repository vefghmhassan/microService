package controllers

import (
	"net/netip"
	"testing"
)

func TestConnectionProbePeerTrustsImmediateProxyOnly(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/28")}
	for _, tc := range []struct {
		name, peer, forwarded, proto, want string
		tls, secure                        bool
	}{
		{"direct TLS ignores forged ASN", "198.51.100.8", "203.0.113.4", "https", "198.51.100.8", true, true},
		{"direct HTTP cannot claim TLS", "198.51.100.8", "203.0.113.4", "https", "198.51.100.8", false, false},
		{"trusted proxy ignores forged leftmost IP", "192.0.2.1", "203.0.113.4, 198.51.100.8, 192.0.2.2", "https", "198.51.100.8", false, true},
		{"missing forward chain", "192.0.2.1", "", "https", "invalid IP", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, secure := connectionProbePeer(netip.MustParseAddr(tc.peer), tc.tls, tc.forwarded, tc.proto, trusted)
			if addr.String() != tc.want || secure != tc.secure {
				t.Fatalf("peer %v, secure %v", addr, secure)
			}
		})
	}
}

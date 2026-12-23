package catalog

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"
)

// metadataAddrs are cloud metadata endpoints. 169.254.169.254 is link local
// anyway; AWS also answers on fd00:ec2::254, Google Cloud on fd20:ce::254,
// Oracle Cloud on fd00:c1::a9fe:a9fe and Alibaba on 100.100.100.200. The
// IPv6 ones sit in fc00::/7, which stays allowed otherwise.
var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("169.254.169.254"),
	netip.MustParseAddr("fd00:ec2::254"),
	netip.MustParseAddr("fd20:ce::254"),
	netip.MustParseAddr("fd00:c1::a9fe:a9fe"),
	netip.MustParseAddr("100.100.100.200"),
}

// metadataLow32 is 169.254.169.254 as the low 32 bits of an IPv6 address,
// the way IPv4-compatible (::/96), NAT64 local use (64:ff9b:1::/48) and
// cloud forms such as Oracle's embed it.
var metadataLow32 = [4]byte{169, 254, 169, 254}

// MetadataIP reports whether ip is an address no upstream may ever be: link
// local (169.254.0.0/16, fe80::/10), a cloud metadata endpoint, unspecified
// or invalid. The zone is dropped first, since a zoned address never equals
// or falls in a plain one. IPv4 embedded in IPv6 (mapped, compatible, NAT64,
// 6to4 or Teredo) is checked as the IPv4 address, and any IPv6 address
// ending in 169.254.169.254 is refused. Loopback and private ranges are not refused: self
// hosters proxy to model servers on their own machine or network.
func MetadataIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.WithZone("").Unmap()
	if ip.Is6() {
		b := ip.As16()
		low := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		switch {
		case [4]byte{b[12], b[13], b[14], b[15]} == metadataLow32:
			return true
		case nat64Prefix.Contains(ip), nat64Local.Contains(ip):
			return MetadataIP(low)
		case sixToFour.Contains(ip):
			return MetadataIP(netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}))
		case teredoPrefix.Contains(ip):
			return MetadataIP(netip.AddrFrom4([4]byte{^b[12], ^b[13], ^b[14], ^b[15]}))
		case v4Compatible.Contains(ip) && ip != netip.IPv6Unspecified() && ip != netip.IPv6Loopback():
			return MetadataIP(low)
		}
	}
	if ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	for _, m := range metadataAddrs {
		if ip == m {
			return true
		}
	}
	return false
}

// ErrMetadataAddr is the message a refused connection carries.
const ErrMetadataAddr = "refusing to connect to a link-local or metadata address"

// NoMetadata is a net.Dialer Control hook that refuses MetadataIP addresses.
// It runs on the resolved address of every connection, so a host name that
// resolves there (or is rebound there later) is refused too.
func NoMetadata(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || MetadataIP(ip) {
		return fmt.Errorf("%s %s", ErrMetadataAddr, host)
	}
	return nil
}

// UpstreamDialer is the dialer for connections to a service's upstream (or
// its egress proxy): any address but link local and metadata ones.
func UpstreamDialer() *net.Dialer {
	return &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: NoMetadata}
}

// GuardProxy wraps a transport's Proxy func. Behind a proxy the dialer sees
// only the proxy's address, so a request whose URL names a link local or
// metadata address literally is refused here. A host name the proxy resolves
// is out of reach: a proxy connects wherever it can.
func GuardProxy(next func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if ip, err := netip.ParseAddr(req.URL.Hostname()); err == nil && MetadataIP(ip) {
			return nil, fmt.Errorf("%s %s", ErrMetadataAddr, ip)
		}
		if next == nil {
			return nil, nil
		}
		return next(req)
	}
}

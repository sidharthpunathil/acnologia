package catalog

import (
	"net"
	"net/netip"
	"testing"

	"pgregory.net/rapid"
)

// randomIn draws an address inside p.
func randomIn(t *rapid.T, p netip.Prefix, label string) netip.Addr {
	b := p.Addr().AsSlice()
	for i := range b {
		bits := p.Bits() - i*8
		var mask byte
		switch {
		case bits >= 8:
			mask = 0xff
		case bits > 0:
			mask = byte(0xff << (8 - bits))
		}
		b[i] = b[i]&mask | rapid.Byte().Draw(t, label)&^mask
	}
	a, _ := netip.AddrFromSlice(b)
	return a
}

// embeddings are the IPv6 forms that carry an IPv4 address.
func embed(t *rapid.T, v4 netip.Addr) netip.Addr {
	b := v4.As4()
	var o [16]byte
	switch rapid.IntRange(0, 6).Draw(t, "form") {
	case 0:
		return v4
	case 1: // mapped
		return netip.AddrFrom16(v4.As16())
	case 2: // NAT64
		o = [16]byte{0, 0x64, 0xff, 0x9b}
		copy(o[12:], b[:])
	case 3: // NAT64 local use
		o = [16]byte{0, 0x64, 0xff, 0x9b, 0, 1}
		copy(o[12:], b[:])
	case 4: // 6to4
		o = [16]byte{0x20, 0x02}
		copy(o[2:6], b[:])
	case 5: // IPv4-compatible
		copy(o[12:], b[:])
	case 6: // Teredo client, stored inverted
		o = [16]byte{0x20, 0x01, 0, 0, 8, 8, 8, 8}
		for i := range 4 {
			o[12+i] = ^b[i]
		}
	}
	return netip.AddrFrom16(o)
}

func withZone(t *rapid.T, a netip.Addr) netip.Addr {
	if !a.Is6() || a.Is4In6() && !rapid.Bool().Draw(t, "zoneMapped") {
		return a
	}
	if z := rapid.SampledFrom([]string{"", "lo0", "lo", "eth0", "en0", "1"}).Draw(t, "zone"); z != "" {
		return a.WithZone(z)
	}
	return a
}

// TestPropNetguardBlocksEveryForm: an address in a blocked range is refused
// in every spelling, with any zone and any IPv4 embedding, and a metadata
// endpoint is refused by MetadataIP too. The dial hooks agree.
func TestPropNetguardBlocksEveryForm(t *testing.T) {
	var v4, v6 []netip.Prefix
	for _, p := range blockedPrefixes {
		if p.Addr().Is4() {
			v4 = append(v4, p)
		} else {
			v6 = append(v6, p)
		}
	}
	rapid.Check(t, func(t *rapid.T) {
		var a netip.Addr
		meta := false
		switch rapid.IntRange(0, 3).Draw(t, "kind") {
		case 0:
			a = embed(t, randomIn(t, rapid.SampledFrom(v4).Draw(t, "v4"), "b"))
		case 1:
			a = randomIn(t, rapid.SampledFrom(v6).Draw(t, "v6"), "b")
		case 2:
			m := rapid.SampledFrom(metadataAddrs).Draw(t, "meta")
			if m.Is4() {
				a = embed(t, m)
			} else {
				a = m
			}
			meta = true
		case 3:
			a = embed(t, randomIn(t, netip.MustParsePrefix("169.254.0.0/16"), "b"))
			meta = true
		}
		a = withZone(t, a)
		if !BlockedIP(a) {
			t.Fatalf("BlockedIP(%s) = false", a)
		}
		addr := net.JoinHostPort(a.String(), "443")
		if PublicOnly("tcp", addr, nil) == nil {
			t.Fatalf("PublicOnly allowed %s", addr)
		}
		if meta {
			if !MetadataIP(a) {
				t.Fatalf("MetadataIP(%s) = false", a)
			}
			if NoMetadata("tcp", addr, nil) == nil {
				t.Fatalf("NoMetadata allowed %s", addr)
			}
		}
	})
}

// TestPropNetguardPublicStaysOpen: a zone never changes the verdict on a
// public address.
func TestPropNetguardPublicStaysOpen(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a := randomIn(t, netip.MustParsePrefix("2606:4700::/32"), "b")
		z := withZone(t, a)
		if BlockedIP(z) != BlockedIP(a) || MetadataIP(z) != MetadataIP(a) || BlockedIP(a) {
			t.Fatalf("%s and %s disagree", a, z)
		}
	})
}

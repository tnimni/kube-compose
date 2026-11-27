// Package netsetup prepares kc-ctrl's network namespace so Service
// virtual IPs are local addresses kc-ctrl can bind without privileges.
//
// It runs once, as a short-lived initContainer of the kc-ctrl Pod with
// only CAP_NET_ADMIN (scoped to the Pod's network namespace). The
// long-running kc-ctrl container itself keeps CAP_DROP=ALL.
//
// Two modes exist:
//   - Route mode (Netavark static routes): every Pod routes the Service
//     CIDR via kc-ctrl's bridge IP, and kc-ctrl gets a "local" route for
//     the whole CIDR on lo (AnyIP), so any VIP is accepted and bindable.
//   - Secondary-IP mode (fallback when route injection is unavailable):
//     Service IPs come from a reserved range of the bridge subnet and are
//     added as /32 secondary addresses on kc-ctrl's interface, so Pods
//     reach them on-link via ARP.
package netsetup

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
)

// Linux netlink constants (from <linux/rtnetlink.h>), defined here so the
// message encoding is portable and testable on any OS.
const (
	nlmsgHdrLen = 16

	rtmNewAddr  = 20
	rtmNewRoute = 24

	nlmFRequest = 0x1
	nlmFAck     = 0x4
	nlmFExcl    = 0x200
	nlmFCreate  = 0x400

	afInet = 2

	rtTableLocal   = 255
	rtprotBoot     = 3
	rtScopeHost    = 254
	rtScopeUniv    = 0
	rtnLocal       = 2
	rtaDst         = 1
	rtaOif         = 4
	rtaTable       = 15
	ifaAddress     = 1
	ifaLocal       = 2
	rtmsgLen       = 12
	ifaddrmsgLen   = 8
	maxSecondaryIP = 4096
)

// Plan is the netns configuration to apply.
type Plan struct {
	// LocalCIDRs get an RTN_LOCAL route on the loopback interface.
	LocalCIDRs []netip.Prefix
	// SecondaryIPs are added as /32 addresses on Interface.
	SecondaryIPs []netip.Addr
	Interface    string
}

// ExpandRange lists the usable host addresses of p for secondary-IP
// mode, skipping the network and broadcast addresses of p.
func ExpandRange(p netip.Prefix) ([]netip.Addr, error) {
	if !p.Addr().Is4() {
		return nil, errors.New("secondary IP ranges must be IPv4")
	}
	p = p.Masked()
	size := 1 << (32 - p.Bits())
	if size > maxSecondaryIP {
		return nil, fmt.Errorf("secondary IP range %s is larger than %d addresses", p, maxSecondaryIP)
	}
	var out []netip.Addr
	a := p.Addr()
	for i := 0; i < size; i++ {
		if size >= 4 && (i == 0 || i == size-1) {
			a = a.Next()
			continue
		}
		out = append(out, a)
		a = a.Next()
	}
	return out, nil
}

func align4(n int) int { return (n + 3) &^ 3 }

func appendAttr(b []byte, typ uint16, data []byte) []byte {
	l := 4 + len(data)
	var h [4]byte
	binary.LittleEndian.PutUint16(h[0:], uint16(l)) //nolint:gosec // attribute payloads are tiny
	binary.LittleEndian.PutUint16(h[2:], typ)
	b = append(b, h[:]...)
	b = append(b, data...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

func header(msgType uint16, seq uint32, payload []byte) []byte {
	b := make([]byte, nlmsgHdrLen, nlmsgHdrLen+align4(len(payload)))
	binary.LittleEndian.PutUint32(b[0:], uint32(nlmsgHdrLen+len(payload))) //nolint:gosec // bounded message size
	binary.LittleEndian.PutUint16(b[4:], msgType)
	binary.LittleEndian.PutUint16(b[6:], nlmFRequest|nlmFAck|nlmFCreate|nlmFExcl)
	binary.LittleEndian.PutUint32(b[8:], seq)
	return append(b, payload...)
}

func u32(v uint32) []byte {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	return b[:]
}

// localRouteMsg encodes RTM_NEWROUTE "local <cidr> dev <ifindex> table local".
func localRouteMsg(seq uint32, p netip.Prefix, ifindex uint32) []byte {
	p = p.Masked()
	rt := make([]byte, rtmsgLen)
	rt[0] = afInet
	rt[1] = byte(p.Bits()) //nolint:gosec // IPv4 prefix length <= 32
	rt[4] = rtTableLocal
	rt[5] = rtprotBoot
	rt[6] = rtScopeHost
	rt[7] = rtnLocal
	a := p.Addr().As4()
	rt = appendAttr(rt, rtaDst, a[:])
	rt = appendAttr(rt, rtaOif, u32(ifindex))
	rt = appendAttr(rt, rtaTable, u32(rtTableLocal))
	return header(rtmNewRoute, seq, rt)
}

// addrMsg encodes RTM_NEWADDR "<ip>/32 dev <ifindex>".
func addrMsg(seq uint32, ip netip.Addr, ifindex uint32) []byte {
	m := make([]byte, ifaddrmsgLen)
	m[0] = afInet
	m[1] = 32
	m[3] = rtScopeUniv
	binary.LittleEndian.PutUint32(m[4:], ifindex)
	a := ip.As4()
	m = appendAttr(m, ifaLocal, a[:])
	m = appendAttr(m, ifaAddress, a[:])
	return header(rtmNewAddr, seq, m)
}

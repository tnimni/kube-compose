package reconcile

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net/netip"

	"github.com/kube-compose/kube-compose/internal/runtime"
	"github.com/kube-compose/kube-compose/internal/state"
)

// VIPMode selects how Pods reach Service virtual IPs on kc-ctrl.
type VIPMode string

const (
	// VIPModeAuto picks VIPModeRoute when the runtime supports Netavark
	// static routes and VIPModeSecondary otherwise.
	VIPModeAuto VIPMode = "auto"
	// VIPModeRoute routes the Service CIDR (default 10.96.0.0/16) via
	// kc-ctrl's bridge IP with a Netavark static route.
	VIPModeRoute VIPMode = "route"
	// VIPModeSecondary allocates Service IPs from the upper half of the
	// bridge subnet and adds them as secondary addresses on kc-ctrl.
	VIPModeSecondary VIPMode = "secondary"
)

// LabelVIPMode records the VIP mode on the project network.
const LabelVIPMode = "io.kube-compose.vip-mode"

// DefaultSubnetPool is where project /24 bridge subnets are chosen from.
var DefaultSubnetPool = netip.MustParsePrefix("10.90.0.0/16")

// Layout is the address plan of a release's project network:
//
//	.1        gateway
//	.2        kc-ctrl (static)
//	.3-.127   Pods (dynamic lease range)
//	.128/25   Service IPs in secondary-IP mode
type Layout struct {
	Network     string
	Subnet      netip.Prefix
	Gateway     netip.Addr
	CtrlIP      netip.Addr
	LeaseStart  netip.Addr
	LeaseEnd    netip.Addr
	Mode        VIPMode
	ServiceCIDR netip.Prefix
}

// NewLayout returns the layout for a /24 subnet. serviceCIDR is used in
// route mode; secondary mode uses the subnet's upper /25.
func NewLayout(network string, subnet netip.Prefix, mode VIPMode, serviceCIDR netip.Prefix) (*Layout, error) {
	subnet = subnet.Masked()
	if !subnet.Addr().Is4() || subnet.Bits() != 24 {
		return nil, fmt.Errorf("project subnet %s must be an IPv4 /24", subnet)
	}
	base := subnet.Addr().As4()
	at := func(last byte) netip.Addr { b := base; b[3] = last; return netip.AddrFrom4(b) }
	l := &Layout{
		Network: network, Subnet: subnet, Gateway: at(1), CtrlIP: at(2),
		LeaseStart: at(3), LeaseEnd: at(127), Mode: mode, ServiceCIDR: serviceCIDR,
	}
	switch mode {
	case VIPModeRoute:
		if serviceCIDR.Overlaps(subnet) {
			return nil, fmt.Errorf("service CIDR %s overlaps project subnet %s", serviceCIDR, subnet)
		}
	case VIPModeSecondary:
		l.ServiceCIDR = netip.PrefixFrom(at(128), 25)
	default:
		return nil, fmt.Errorf("unknown VIP mode %q", mode)
	}
	return l, nil
}

// NetworkSpec returns the runtime network for the layout.
func (l *Layout) NetworkSpec(labels map[string]string) runtime.NetworkSpec {
	spec := runtime.NetworkSpec{
		Name:    l.Network,
		Subnet:  l.Subnet.String(),
		Gateway: l.Gateway.String(),
		IPRange: l.LeaseStart.String() + "-" + l.LeaseEnd.String(),
		Labels:  runtime.MergeLabels(labels, map[string]string{LabelVIPMode: string(l.Mode)}),
	}
	if l.Mode == VIPModeRoute {
		spec.Routes = []runtime.Route{{Destination: l.ServiceCIDR.String(), Gateway: l.CtrlIP.String()}}
	}
	return spec
}

// NetSetupArgs returns the kc-ctrl -net-setup arguments for the layout.
func (l *Layout) NetSetupArgs() []string {
	if l.Mode == VIPModeRoute {
		return []string{"-net-setup", "-local-cidr", l.ServiceCIDR.String()}
	}
	return []string{"-net-setup", "-secondary-cidr", l.ServiceCIDR.String(), "-iface", "eth0"}
}

// PickSubnet chooses a free /24 in pool for release, preferring a
// hash-derived slot and probing linearly past used subnets.
func PickSubnet(pool netip.Prefix, release string, used []netip.Prefix) (netip.Prefix, error) {
	pool = pool.Masked()
	if !pool.Addr().Is4() || pool.Bits() > 24 {
		return netip.Prefix{}, fmt.Errorf("subnet pool %s must be an IPv4 prefix of /24 or larger", pool)
	}
	slots := uint32(1) << (24 - pool.Bits())
	sum := sha256.Sum256([]byte(release))
	start := binary.BigEndian.Uint32(sum[:4]) % slots
	base := binary.BigEndian.Uint32(pool.Addr().AsSlice())
	for i := uint32(0); i < slots; i++ {
		slot := (start + i) % slots
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], base+slot<<8)
		cand := netip.PrefixFrom(netip.AddrFrom4(b), 24)
		free := true
		for _, u := range used {
			if u.Overlaps(cand) {
				free = false
				break
			}
		}
		if free {
			return cand, nil
		}
	}
	return netip.Prefix{}, fmt.Errorf("no free /24 left in subnet pool %s", pool)
}

// ResolveMode applies VIPModeAuto.
func ResolveMode(m VIPMode, caps runtime.Capabilities) VIPMode {
	if m == "" || m == VIPModeAuto {
		if caps.SupportsNetavarkRoutes {
			return VIPModeRoute
		}
		return VIPModeSecondary
	}
	return m
}

// DefaultServiceCIDR is the route-mode Service CIDR.
var DefaultServiceCIDR = netip.MustParsePrefix(state.DefaultServiceCIDR)

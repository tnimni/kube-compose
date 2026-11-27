//go:build linux

package netsetup

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// Apply configures the current network namespace. Existing routes and
// addresses are left in place (EEXIST is success), so it is idempotent.
func Apply(p Plan) error {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return fmt.Errorf("netlink socket: %w", err)
	}
	defer unix.Close(fd)
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return fmt.Errorf("netlink bind: %w", err)
	}
	var seq uint32
	if len(p.LocalCIDRs) > 0 {
		lo, err := net.InterfaceByName("lo")
		if err != nil {
			return err
		}
		for _, c := range p.LocalCIDRs {
			seq++
			if err := request(fd, seq, localRouteMsg(seq, c, uint32(lo.Index))); err != nil { //nolint:gosec // interface index
				return fmt.Errorf("add local route %s: %w", c, err)
			}
		}
	}
	if len(p.SecondaryIPs) > 0 {
		ifc, err := net.InterfaceByName(p.Interface)
		if err != nil {
			return err
		}
		for _, ip := range p.SecondaryIPs {
			seq++
			if err := request(fd, seq, addrMsg(seq, ip, uint32(ifc.Index))); err != nil { //nolint:gosec // interface index
				return fmt.Errorf("add address %s/32 dev %s: %w", ip, p.Interface, err)
			}
		}
	}
	return nil
}

func request(fd int, seq uint32, msg []byte) error {
	if err := unix.Sendto(fd, msg, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return err
	}
	buf := make([]byte, 8192)
	for {
		n, _, err := unix.Recvfrom(fd, buf, 0)
		if err != nil {
			return err
		}
		msgs, err := syscall.ParseNetlinkMessage(buf[:n])
		if err != nil {
			return err
		}
		for _, m := range msgs {
			if m.Header.Seq != seq || m.Header.Type != unix.NLMSG_ERROR {
				continue
			}
			if len(m.Data) < 4 {
				return errors.New("short netlink error message")
			}
			// The kernel stores -errno as a signed int32.
			code := -int32(binary.LittleEndian.Uint32(m.Data[:4])) //nolint:gosec // see above
			if code <= 0 {
				return nil
			}
			errno := syscall.Errno(uint32(code))
			if errno == syscall.EEXIST {
				return nil
			}
			return errno
		}
	}
}

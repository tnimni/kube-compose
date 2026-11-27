package state

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"net/netip"
	"sort"

	bolt "go.etcd.io/bbolt"
)

// DefaultServiceCIDR is the default per-release Service virtual IP range.
const DefaultServiceCIDR = "10.96.0.0/16"

var (
	keyCIDR       = []byte("cidr")
	bucketVIPSvcs = []byte("svc")
)

// ErrCIDRChanged is returned when a release already holds allocations in
// a different Service CIDR.
var ErrCIDRChanged = errors.New("service CIDR changed")

// ErrCIDRExhausted is returned when no free address is left.
var ErrCIDRExhausted = errors.New("service CIDR exhausted")

// reservedLow is the number of leading addresses never handed out: the
// network address and the first host address (reserved for kc-ctrl).
const reservedLow = 2

// maxHostBits caps the addressable space of very large (IPv6) ranges.
const maxHostBits = 32

type vipRange struct {
	prefix netip.Prefix
	first  uint64 // first allocatable offset
	count  uint64 // number of allocatable offsets
}

func parseRange(cidr string) (vipRange, error) {
	p, err := netip.ParsePrefix(cidr)
	if err != nil {
		return vipRange{}, fmt.Errorf("invalid service CIDR %q: %w", cidr, err)
	}
	p = p.Masked()
	hostBits := p.Addr().BitLen() - p.Bits()
	if hostBits > maxHostBits {
		hostBits = maxHostBits
	}
	size := uint64(1) << hostBits
	reservedHigh := uint64(0)
	if p.Addr().Is4() {
		reservedHigh = 1 // broadcast
	}
	if size <= reservedLow+reservedHigh {
		return vipRange{}, fmt.Errorf("service CIDR %q is too small", cidr)
	}
	return vipRange{prefix: p, first: reservedLow, count: size - reservedLow - reservedHigh}, nil
}

func (r vipRange) addr(off uint64) netip.Addr {
	base := new(big.Int).SetBytes(r.prefix.Addr().AsSlice())
	base.Add(base, new(big.Int).SetUint64(off))
	b := base.FillBytes(make([]byte, r.prefix.Addr().BitLen()/8))
	a, _ := netip.AddrFromSlice(b)
	return a
}

// preferred is the deterministic first-choice offset of key in release.
func (r vipRange) preferred(release, key string) uint64 {
	h := sha256.Sum256([]byte("kube-compose/vip/v1\x00" + release + "\x00" + key))
	return r.first + binary.BigEndian.Uint64(h[:8])%r.count
}

// AllocateVIPs returns a virtual IP for each Service key ("namespace/name")
// of release, allocating new ones in cidr as needed. Existing allocations
// are never moved, so VIPs stay stable across upgrades; new keys get a
// hash-derived address (linear probing on collision), processed in sorted
// order so the result does not depend on input order.
func (s *Store) AllocateVIPs(release, cidr string, services []string) (map[string]netip.Addr, error) {
	rng, err := parseRange(cidr)
	if err != nil {
		return nil, err
	}
	want := append([]string(nil), services...)
	sort.Strings(want)
	out := make(map[string]netip.Addr, len(want))
	err = s.update(func(tx *bolt.Tx) error {
		rb, err := ensureReleaseBucket(tx, release)
		if err != nil {
			return err
		}
		vb, err := rb.CreateBucketIfNotExists(bucketVIPs)
		if err != nil {
			return err
		}
		svcs, err := vb.CreateBucketIfNotExists(bucketVIPSvcs)
		if err != nil {
			return err
		}
		if cur := vb.Get(keyCIDR); cur != nil && string(cur) != rng.prefix.String() {
			if k, _ := svcs.Cursor().First(); k != nil {
				return fmt.Errorf("release %q: allocations exist in %s, requested %s: %w", release, cur, rng.prefix, ErrCIDRChanged)
			}
		}
		if err := vb.Put(keyCIDR, []byte(rng.prefix.String())); err != nil {
			return err
		}
		used := map[netip.Addr]string{}
		err = svcs.ForEach(func(k, v []byte) error {
			a, err := netip.ParseAddr(string(v))
			if err != nil {
				return fmt.Errorf("corrupt VIP record %s: %w", k, err)
			}
			used[a] = string(k)
			return nil
		})
		if err != nil {
			return err
		}
		for _, key := range want {
			if key == "" {
				return errors.New("empty service key")
			}
			if v := svcs.Get([]byte(key)); v != nil {
				out[key], _ = netip.ParseAddr(string(v))
				continue
			}
			if uint64(len(used)) >= rng.count {
				return fmt.Errorf("release %q: %s: %w", release, rng.prefix, ErrCIDRExhausted)
			}
			off := rng.preferred(release, key)
			var a netip.Addr
			for i := uint64(0); i < rng.count; i++ {
				a = rng.addr(rng.first + (off-rng.first+i)%rng.count)
				if _, taken := used[a]; !taken {
					break
				}
			}
			used[a] = key
			out[key] = a
			if err := svcs.Put([]byte(key), []byte(a.String())); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// VIPs returns the CIDR and all VIP allocations of release.
func (s *Store) VIPs(release string) (string, map[string]netip.Addr, error) {
	var cidr string
	out := map[string]netip.Addr{}
	err := s.view(func(tx *bolt.Tx) error {
		rb := releaseBucket(tx, release)
		if rb == nil {
			return nil
		}
		vb := rb.Bucket(bucketVIPs)
		if vb == nil {
			return nil
		}
		cidr = string(vb.Get(keyCIDR))
		svcs := vb.Bucket(bucketVIPSvcs)
		if svcs == nil {
			return nil
		}
		return svcs.ForEach(func(k, v []byte) error {
			a, err := netip.ParseAddr(string(v))
			if err != nil {
				return fmt.Errorf("corrupt VIP record %s: %w", k, err)
			}
			out[string(k)] = a
			return nil
		})
	})
	return cidr, out, err
}

// PruneVIPs frees every allocation of release whose key is not in keep
// and returns the freed keys, sorted.
func (s *Store) PruneVIPs(release string, keep []string) ([]string, error) {
	keepSet := make(map[string]bool, len(keep))
	for _, k := range keep {
		keepSet[k] = true
	}
	var freed []string
	err := s.update(func(tx *bolt.Tx) error {
		rb := releaseBucket(tx, release)
		if rb == nil {
			return nil
		}
		vb := rb.Bucket(bucketVIPs)
		if vb == nil {
			return nil
		}
		svcs := vb.Bucket(bucketVIPSvcs)
		if svcs == nil {
			return nil
		}
		err := svcs.ForEach(func(k, _ []byte) error {
			if !keepSet[string(k)] {
				freed = append(freed, string(k))
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, k := range freed {
			if err := svcs.Delete([]byte(k)); err != nil {
				return err
			}
		}
		return nil
	})
	return freed, err
}

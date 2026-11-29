package state

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "kc", DBFileName), Options{OpenTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s
}

func TestDefaultPath(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	home := func() (string, error) { return "/home/u", nil }
	cases := []struct {
		euid int
		env  map[string]string
		want string
	}{
		{0, map[string]string{"XDG_DATA_HOME": "/x"}, "/var/lib/kube-compose/state.db"},
		{1000, map[string]string{"XDG_DATA_HOME": "/x"}, "/x/kube-compose/state.db"},
		{1000, map[string]string{"XDG_DATA_HOME": "relative"}, "/home/u/.local/share/kube-compose/state.db"},
		{1000, nil, "/home/u/.local/share/kube-compose/state.db"},
	}
	for _, c := range cases {
		got, err := defaultPath(c.euid, env(c.env), home)
		if err != nil || got != c.want {
			t.Errorf("defaultPath(%d, %v) = %q, %v; want %q", c.euid, c.env, got, err, c.want)
		}
	}
	if _, err := defaultPath(1000, env(nil), func() (string, error) { return "", errors.New("no home") }); err == nil {
		t.Error("expected error without home")
	}
}

func TestRevisionHistory(t *testing.T) {
	s := newStore(t)
	if _, err := s.LatestRevision("app"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LatestRevision on empty store: %v", err)
	}
	for i := 1; i <= 3; i++ {
		rev, err := s.CreateRevision(Revision{Release: "app", Namespace: "default", Status: StatusPendingInstall,
			Chart: "minimal-web", Manifest: fmt.Sprintf("m%d", i), SpecHashes: map[string]string{"Deployment/default/web": fmt.Sprint(i)}})
		if err != nil {
			t.Fatal(err)
		}
		if rev.Number != i || rev.CreatedAt.IsZero() {
			t.Fatalf("revision %d: got number %d created %v", i, rev.Number, rev.CreatedAt)
		}
		if i == 3 {
			break // revision 3 fails its rollout
		}
		if err := s.SetStatus("app", i, StatusDeployed, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetStatus("app", 3, StatusFailed, "probe timeout"); err != nil {
		t.Fatal(err)
	}
	hist, err := s.History("app")
	if err != nil {
		t.Fatal(err)
	}
	want := []RevisionStatus{StatusSuperseded, StatusDeployed, StatusFailed}
	for i, r := range hist {
		if r.Number != i+1 || r.Status != want[i] || r.Manifest != fmt.Sprintf("m%d", i+1) {
			t.Errorf("history[%d] = #%d %s %q", i, r.Number, r.Status, r.Manifest)
		}
	}
	dep, err := s.DeployedRevision("app")
	if err != nil || dep.Number != 2 {
		t.Fatalf("DeployedRevision = %d, %v; want 2", dep.Number, err)
	}
	latest, err := s.LatestRevision("app")
	if err != nil || latest.Number != 3 || latest.Description != "probe timeout" {
		t.Fatalf("LatestRevision = %+v, %v", latest, err)
	}
	if _, err := s.GetRevision("app", 9); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetRevision missing: %v", err)
	}
	if err := s.SetStatus("app", 9, StatusDeployed, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetStatus missing: %v", err)
	}
	if _, err := s.CreateRevision(Revision{}); err == nil {
		t.Error("CreateRevision without release should fail")
	}

	// Revisions survive reopening.
	s2, err := Open(s.Path(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := s2.GetRevision("app", 2)
	if err != nil || r2.SpecHashes["Deployment/default/web"] != "2" {
		t.Fatalf("after reopen: %+v, %v", r2, err)
	}
	rels, err := s2.ListReleases()
	if err != nil || len(rels) != 1 || rels[0] != "app" {
		t.Fatalf("ListReleases = %v, %v", rels, err)
	}
	if err := s2.DeleteRelease("app"); err != nil {
		t.Fatal(err)
	}
	if err := s2.DeleteRelease("app"); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if _, err := s2.History("app"); !errors.Is(err, ErrNotFound) {
		t.Errorf("history after delete: %v", err)
	}
}

// Like Helm's LAST DEPLOYED, a superseded revision keeps the time it was
// deployed, so history stays in order.
func TestSupersededRevisionKeepsItsTime(t *testing.T) {
	clock := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s, err := Open(filepath.Join(t.TempDir(), "state.db"), Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	var deployed []time.Time
	for i := 1; i <= 2; i++ {
		clock = clock.Add(time.Hour)
		if _, err := s.CreateRevision(Revision{Release: "app", Status: StatusPendingInstall}); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(time.Minute)
		if err := s.SetStatus("app", i, StatusDeployed, ""); err != nil {
			t.Fatal(err)
		}
		deployed = append(deployed, clock)
	}
	hist, err := s.History("app")
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range hist {
		if !r.UpdatedAt.Equal(deployed[i]) {
			t.Errorf("revision %d (%s) updated at %v, want %v", r.Number, r.Status, r.UpdatedAt, deployed[i])
		}
	}
}

func TestConcurrentRevisionsAcrossHandles(t *testing.T) {
	path := filepath.Join(t.TempDir(), DBFileName)
	const writers, each = 4, 10
	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := Open(path, Options{})
			if err != nil {
				errs <- err
				return
			}
			for i := 0; i < each; i++ {
				if _, err := s.CreateRevision(Revision{Release: "r", Status: StatusDeployed}); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	hist, err := s.History("r")
	if err != nil || len(hist) != writers*each {
		t.Fatalf("history len %d, %v", len(hist), err)
	}
	for i, r := range hist {
		if r.Number != i+1 {
			t.Fatalf("revision numbers not contiguous: %d at %d", r.Number, i)
		}
	}
}

func TestLockContention(t *testing.T) {
	s := newStore(t)
	l1, err := s.TryLock("app", LockOptions{Owner: "up"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.TryLock("app", LockOptions{Owner: "down"})
	var le *LockedError
	if !errors.As(err, &le) || !errors.Is(err, ErrLocked) || le.Holder.Owner != "up" {
		t.Fatalf("second TryLock = %v; want LockedError held by up", err)
	}
	// Other releases are independent.
	l3, err := s.TryLock("other", LockOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l3.Unlock() }()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := s.Lock(ctx, "app", LockOptions{RetryInterval: 10 * time.Millisecond}); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrLocked) {
		t.Fatalf("Lock with deadline = %v", err)
	}

	got := make(chan error, 1)
	go func() {
		l, err := s.Lock(context.Background(), "app", LockOptions{Owner: "waiter", RetryInterval: 10 * time.Millisecond})
		if err == nil {
			err = l.Unlock()
		}
		got <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if err := l1.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := l1.Unlock(); err != nil {
		t.Fatalf("idempotent unlock: %v", err)
	}
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter never acquired the lock")
	}
	if _, ok, err := s.CurrentLock("app"); err != nil || ok {
		t.Fatalf("lock record after unlock: ok=%v err=%v", ok, err)
	}
}

func TestLockStaleTakeover(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	s, err := Open(filepath.Join(t.TempDir(), DBFileName), Options{Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.TryLock("app", LockOptions{TTL: time.Minute, NoRefresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Refresh(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	nl, err := s.TryLock("app", LockOptions{Owner: "new", NoRefresh: true})
	if err != nil {
		t.Fatalf("expired lock not taken over: %v", err)
	}
	if err := old.Refresh(); !errors.Is(err, ErrLocked) {
		t.Fatalf("old holder refresh = %v; want ErrLocked", err)
	}
	// The old holder's unlock must not release the new holder's lock.
	if err := old.Unlock(); err != nil {
		t.Fatal(err)
	}
	info, ok, err := s.CurrentLock("app")
	if err != nil || !ok || info.Token != nl.Info().Token {
		t.Fatalf("lock after stale unlock: %+v ok=%v err=%v", info, ok, err)
	}
	if err := nl.Unlock(); err != nil {
		t.Fatal(err)
	}
}

func TestLockDeadPIDIsStale(t *testing.T) {
	now := time.Now()
	dead := LockInfo{PID: 1 << 30, Hostname: hostname, ExpiresAt: now.Add(time.Hour)}
	if !stale(dead, now) {
		t.Error("lock held by nonexistent local pid should be stale")
	}
	remote := LockInfo{PID: 1 << 30, Hostname: hostname + "-elsewhere", ExpiresAt: now.Add(time.Hour)}
	if stale(remote, now) {
		t.Error("unexpired lock from another host must not be stale")
	}
	self := LockInfo{PID: 0, Hostname: hostname, ExpiresAt: now.Add(time.Hour)}
	if !stale(self, now) {
		t.Error("pid 0 should be stale")
	}
}

func TestLockBackgroundRefresh(t *testing.T) {
	s := newStore(t)
	l, err := s.TryLock("app", LockOptions{TTL: 150 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	first := l.Info().ExpiresAt
	time.Sleep(300 * time.Millisecond)
	info, ok, err := s.CurrentLock("app")
	if err != nil || !ok || !info.ExpiresAt.After(first) {
		t.Fatalf("lease not refreshed: %+v ok=%v err=%v", info, ok, err)
	}
	if _, err := s.TryLock("app", LockOptions{}); !errors.Is(err, ErrLocked) {
		t.Fatalf("refreshed lock should still be held: %v", err)
	}
	if l.Lost() != nil {
		t.Fatalf("lost: %v", l.Lost())
	}
	if err := l.Unlock(); err != nil {
		t.Fatal(err)
	}
}

func TestVIPsStableAcrossUpgrades(t *testing.T) {
	s := newStore(t)
	rev1 := []string{"default/web", "default/db", "default/api"}
	v1, err := s.AllocateVIPs("app", DefaultServiceCIDR, rev1)
	if err != nil {
		t.Fatal(err)
	}
	prefix := netip.MustParsePrefix(DefaultServiceCIDR)
	seen := map[netip.Addr]bool{}
	for k, a := range v1 {
		if !prefix.Contains(a) || a == prefix.Addr() || a == prefix.Addr().Next() {
			t.Errorf("%s got reserved or out-of-range VIP %s", k, a)
		}
		if seen[a] {
			t.Errorf("duplicate VIP %s", a)
		}
		seen[a] = true
	}

	// Upgrade: a Service is added and one is dropped from the request.
	// Reopen to prove persistence.
	s2, err := Open(s.Path(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	v2, err := s2.AllocateVIPs("app", DefaultServiceCIDR, []string{"default/api", "default/cache", "default/web"})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"default/web", "default/api"} {
		if v2[k] != v1[k] {
			t.Errorf("%s moved from %s to %s across upgrade", k, v1[k], v2[k])
		}
	}
	if seen[v2["default/cache"]] {
		t.Errorf("new service reused an allocated VIP %s", v2["default/cache"])
	}

	// Determinism: an independent store with the same history agrees,
	// regardless of input order.
	s3 := newStore(t)
	v3, err := s3.AllocateVIPs("app", DefaultServiceCIDR, []string{"default/api", "default/db", "default/web"})
	if err != nil {
		t.Fatal(err)
	}
	for k := range v1 {
		if v3[k] != v1[k] {
			t.Errorf("non-deterministic VIP for %s: %s vs %s", k, v1[k], v3[k])
		}
	}
	// Different releases get independent (hash-differing) assignments.
	other, err := s3.AllocateVIPs("other", DefaultServiceCIDR, []string{"default/web"})
	if err != nil {
		t.Fatal(err)
	}
	if other["default/web"] == v1["default/web"] {
		t.Logf("note: release hash collision for default/web (%s)", other["default/web"])
	}

	// Prune and re-add gives the same address back (hash-preferred).
	freed, err := s2.PruneVIPs("app", []string{"default/web", "default/api", "default/cache"})
	if err != nil || len(freed) != 1 || freed[0] != "default/db" {
		t.Fatalf("PruneVIPs = %v, %v", freed, err)
	}
	v4, err := s2.AllocateVIPs("app", DefaultServiceCIDR, []string{"default/db"})
	if err != nil || v4["default/db"] != v1["default/db"] {
		t.Fatalf("re-added db got %s, want %s (%v)", v4["default/db"], v1["default/db"], err)
	}
	cidr, all, err := s2.VIPs("app")
	if err != nil || cidr != DefaultServiceCIDR || len(all) != 4 {
		t.Fatalf("VIPs = %s %v %v", cidr, all, err)
	}
	if _, err := s2.AllocateVIPs("app", "10.97.0.0/16", []string{"default/web"}); !errors.Is(err, ErrCIDRChanged) {
		t.Fatalf("CIDR change = %v; want ErrCIDRChanged", err)
	}
}

func TestVIPCollisionsAndExhaustion(t *testing.T) {
	s := newStore(t)
	// /29 has 8 addresses: network, kc-ctrl, 5 usable, broadcast.
	keys := []string{"ns/a", "ns/b", "ns/c", "ns/d", "ns/e"}
	got, err := s.AllocateVIPs("app", "10.0.0.0/29", keys)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[netip.Addr]bool{}
	for _, k := range keys {
		a := got[k]
		if seen[a] {
			t.Fatalf("duplicate %s", a)
		}
		seen[a] = true
		if b := a.As4(); b[3] < 2 || b[3] > 6 {
			t.Fatalf("%s outside usable range: %s", k, a)
		}
	}
	if _, err := s.AllocateVIPs("app", "10.0.0.0/29", []string{"ns/f"}); !errors.Is(err, ErrCIDRExhausted) {
		t.Fatalf("exhaustion = %v", err)
	}
	if _, err := s.AllocateVIPs("app", "10.0.0.0/31", nil); err == nil {
		t.Error("tiny CIDR accepted")
	}
	if _, err := s.AllocateVIPs("app", "nonsense", nil); err == nil {
		t.Error("invalid CIDR accepted")
	}
}

func TestVIPIPv6(t *testing.T) {
	s := newStore(t)
	got, err := s.AllocateVIPs("app", "fd00:10:96::/112", []string{"default/web"})
	if err != nil {
		t.Fatal(err)
	}
	if !netip.MustParsePrefix("fd00:10:96::/112").Contains(got["default/web"]) {
		t.Fatalf("v6 VIP %s out of range", got["default/web"])
	}
}

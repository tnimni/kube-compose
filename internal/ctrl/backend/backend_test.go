package backend

import (
	"testing"

	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

func testServices() []ctrlv1.ServiceConfig {
	return []ctrlv1.ServiceConfig{
		{
			Name: "web", ClusterIP: "10.96.0.10",
			Ports: []ctrlv1.ServicePort{{Protocol: "TCP", Port: 80, TargetPort: 8080}, {Protocol: "UDP", Port: 53, TargetPort: 5353}},
			Endpoints: []ctrlv1.Endpoint{
				{PodID: "a", PodIP: "10.89.0.2"}, {PodID: "b", PodIP: "10.89.0.3"}, {PodID: "c", PodIP: "10.89.0.4"},
				{PodID: "bad", PodIP: "not-an-ip"},
			},
		},
		{Name: "db", Namespace: "data", ClusterIP: "None"},
		{Name: "weird", ClusterIP: "garbage"},
	}
}

func TestIndex(t *testing.T) {
	idx := NewIndex(testServices(), "default")
	web, ok := idx.Lookup(Key{"default", "web"})
	if !ok || web.Headless || web.ClusterIP.String() != "10.96.0.10" {
		t.Fatalf("web = %+v, %v", web, ok)
	}
	if db, ok := idx.Lookup(Key{"data", "db"}); !ok || !db.Headless {
		t.Fatalf("db = %+v, %v", db, ok)
	}
	if w, ok := idx.Lookup(Key{"default", "weird"}); !ok || !w.Headless {
		t.Fatalf("unparseable ClusterIP must be headless: %+v", w)
	}
	if !idx.HasNamespace("data") || idx.HasNamespace("nope") {
		t.Fatal("HasNamespace mismatch")
	}
	if p, ok := web.Port(80, ""); !ok || p.TargetPort != 8080 {
		t.Fatalf("Port(80,TCP) = %+v %v", p, ok)
	}
	if p, ok := web.Port(53, "udp"); !ok || p.TargetPort != 5353 {
		t.Fatalf("Port(53,UDP) = %+v %v", p, ok)
	}
	if _, ok := web.Port(53, "TCP"); ok {
		t.Fatal("protocol must be part of the port match")
	}
	var nilIdx *Index
	if _, ok := nilIdx.Lookup(Key{}); ok || nilIdx.HasNamespace("x") || nilIdx.Services() != nil {
		t.Fatal("nil index must be empty")
	}
}

func TestRoundRobinSkipsUnready(t *testing.T) {
	idx := NewIndex(testServices(), "default")
	web, _ := idx.Lookup(Key{"default", "web"})
	ready := func(id string) bool { return id != "b" }
	var rr RoundRobin
	counts := map[string]int{}
	for range 10 {
		ts := rr.Order(web, 8080, ready)
		if len(ts) != 2 {
			t.Fatalf("got %d targets, want 2 (b not ready, bad IP skipped): %+v", len(ts), ts)
		}
		counts[ts[0].Addr]++
	}
	if counts["10.89.0.2:8080"] != 5 || counts["10.89.0.4:8080"] != 5 {
		t.Fatalf("round robin not balanced: %v", counts)
	}
	if ts := rr.Order(web, 8080, func(string) bool { return false }); ts != nil {
		t.Fatalf("no ready endpoints must yield nil, got %v", ts)
	}
}

func TestNetwork(t *testing.T) {
	if Network("udp") != "udp" || Network("") != "tcp" || Network("SCTP") != "tcp" {
		t.Fatal("Network mapping wrong")
	}
}

package v1

import (
	"encoding/json"
	"reflect"
	"testing"
)

// TestJSONFieldNamesFrozen guards the wire contract with kc-ctrl: renaming a
// JSON tag is a breaking change that must update both sides together.
func TestJSONFieldNamesFrozen(t *testing.T) {
	want := map[reflect.Type][]string{
		reflect.TypeFor[Config]():        {"generation", "release", "namespace", "upstreamDNS", "adminAddr", "services", "ingresses", "probes"},
		reflect.TypeFor[ServiceConfig](): {"name", "namespace", "clusterIP", "ports", "endpoints"},
		reflect.TypeFor[ServicePort]():   {"name,omitempty", "protocol", "port", "targetPort", "nodePort,omitempty"},
		reflect.TypeFor[Endpoint]():      {"podID", "podIP", "podName"},
		reflect.TypeFor[IngressConfig](): {"name", "namespace", "tlsEnabled", "tlsMode", "tlsCertPath,omitempty", "tlsKeyPath,omitempty", "rules"},
		reflect.TypeFor[IngressRule]():   {"host", "path", "pathType", "serviceName", "servicePort"},
		reflect.TypeFor[ProbeTarget]():   {"podID", "podIP", "containerName", "startup,omitempty", "readiness,omitempty"},
		reflect.TypeFor[ProbeSpec](): {"type", "host,omitempty", "port", "path,omitempty", "scheme,omitempty", "httpHeaders,omitempty",
			"grpcService,omitempty", "initialDelaySeconds", "periodSeconds", "timeoutSeconds", "successThreshold", "failureThreshold"},
	}
	for typ, tags := range want {
		if typ.NumField() != len(tags) {
			t.Fatalf("%s: got %d fields, want %d", typ.Name(), typ.NumField(), len(tags))
		}
		for i, tag := range tags {
			if got := typ.Field(i).Tag.Get("json"); got != tag {
				t.Errorf("%s.%s: json tag %q, want %q", typ.Name(), typ.Field(i).Name, got, tag)
			}
		}
	}
}

func TestRoundTrip(t *testing.T) {
	in := Config{
		Generation: 3, Release: "demo", Namespace: "default", UpstreamDNS: []string{"1.1.1.1"}, AdminAddr: ":19090",
		Services: []ServiceConfig{{Name: "web", Namespace: "default", ClusterIP: "10.96.0.10",
			Ports:     []ServicePort{{Protocol: "TCP", Port: 80, TargetPort: 8080}},
			Endpoints: []Endpoint{{PodID: "abc", PodIP: "10.89.0.5", PodName: "web-0"}}}},
		Ingresses: []IngressConfig{{Name: "web", Namespace: "default", TLSMode: "selfsigned",
			Rules: []IngressRule{{Host: "web.localtest.me", Path: "/", PathType: "Prefix", ServiceName: "web", ServicePort: 80}}}},
		Probes: []ProbeTarget{{PodID: "abc", PodIP: "10.89.0.5", ContainerName: "web",
			Readiness: &ProbeSpec{Type: "httpGet", Port: 8080, Path: "/readyz", PeriodSeconds: 1, FailureThreshold: 3}}},
	}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out Config
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip mismatch:\n in=%+v\nout=%+v", in, out)
	}
}

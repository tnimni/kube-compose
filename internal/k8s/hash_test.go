package k8s

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/kube-compose/kube-compose/internal/helm"
)

func webHash(t *testing.T, sets ...string) string {
	t.Helper()
	rel := load(t, "minimal-web", helm.RenderOptions{Values: helm.ValueOptions{Values: sets}})
	h, err := SpecHash(rel, find(t, rel, "Deployment/default/web"))
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 64 {
		t.Fatalf("hash %q is not hex sha256", h)
	}
	return h
}

func TestSpecHashSecretMutation(t *testing.T) {
	base := webHash(t)
	if again := webHash(t); again != base {
		t.Fatalf("hash not deterministic: %s vs %s", base, again)
	}
	if got := webHash(t, "apiToken=rotated"); got == base {
		t.Error("Secret mutation did not change the spec hash")
	}
	if got := webHash(t, "greeting=changed"); got == base {
		t.Error("ConfigMap mutation did not change the spec hash")
	}
	if got := webHash(t, "replicas=5"); got != base {
		t.Error("replica count must not change the pod spec hash")
	}
	if got := webHash(t, "image=docker.io/library/busybox:1.37.0"); got == base {
		t.Error("image change did not change the spec hash")
	}
}

func TestSpecHashesAllFixtures(t *testing.T) {
	for _, name := range []string{"minimal-web", "init-and-sidecar", "stateful-headless", "ingress-probes", "bad-rollout"} {
		rel := load(t, name, helm.RenderOptions{})
		hs, err := SpecHashes(rel)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(hs) == 0 {
			t.Fatalf("%s: no workload hashes", name)
		}
		for k, h := range hs {
			if len(ShortHash(h)) != SpecHashLen || strings.Trim(h, "0123456789abcdef") != "" {
				t.Errorf("%s %s: bad hash %q", name, k, h)
			}
		}
	}
}

func secretObj(name string, s *corev1.Secret) *Object {
	o := &Object{Name: name, Namespace: "default", Obj: s}
	o.GVK.Kind = "Secret"
	return o
}

func configMapObj(name string, cm *corev1.ConfigMap) *Object {
	o := &Object{Name: name, Namespace: "default", Obj: cm}
	o.GVK.Kind = "ConfigMap"
	return o
}

func TestDataHashSemantics(t *testing.T) {
	viaData := secretObj("s", &corev1.Secret{Data: map[string][]byte{"k": []byte("v")}})
	viaString := secretObj("s", &corev1.Secret{StringData: map[string]string{"k": "v"}})
	opaque := secretObj("s", &corev1.Secret{Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"k": []byte("v")}})
	overridden := secretObj("s", &corev1.Secret{Data: map[string][]byte{"k": []byte("old")}, StringData: map[string]string{"k": "v"}})
	tls := secretObj("s", &corev1.Secret{Type: corev1.SecretTypeTLS, Data: map[string][]byte{"k": []byte("v")}})
	h := func(o *Object) string {
		t.Helper()
		s, err := DataHash(o)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ref := h(viaData)
	for name, o := range map[string]*Object{"stringData": viaString, "explicit Opaque": opaque, "stringData override": overridden} {
		if h(o) != ref {
			t.Errorf("%s should hash like equivalent data", name)
		}
	}
	if h(tls) == ref {
		t.Error("Secret type must affect the hash")
	}
	// Length-prefixing prevents key/value boundary ambiguity.
	a := configMapObj("c", &corev1.ConfigMap{Data: map[string]string{"ab": "c"}})
	b := configMapObj("c", &corev1.ConfigMap{Data: map[string]string{"a": "bc"}})
	if h(a) == h(b) {
		t.Error("ambiguous ConfigMap encoding")
	}
	bin := configMapObj("c", &corev1.ConfigMap{BinaryData: map[string][]byte{"ab": []byte("c")}})
	if h(bin) == h(a) {
		t.Error("data and binaryData must hash differently")
	}
	cmAsSecret := secretObj("c", &corev1.Secret{Data: map[string][]byte{"ab": []byte("c")}})
	if h(cmAsSecret) == h(a) {
		t.Error("ConfigMap and Secret with equal data must hash differently")
	}
	if _, err := DataHash(&Object{Name: "x", Obj: &corev1.Service{}}); err == nil {
		t.Error("DataHash accepted a Service")
	}
}

func TestHashPodTemplateReferences(t *testing.T) {
	f := false
	tr := true
	tpl := &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "app", Image: "busybox",
			EnvFrom: []corev1.EnvFromSource{
				{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}}},
				{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "maybe"}, Optional: &tr}},
			},
		}},
		Volumes: []corev1.Volume{{Name: "s", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "creds", Optional: &f}}}},
	}}
	objs := map[string]*Object{
		"ConfigMap/cfg": configMapObj("cfg", &corev1.ConfigMap{Data: map[string]string{"a": "1"}}),
		"Secret/creds":  secretObj("creds", &corev1.Secret{Data: map[string][]byte{"p": []byte("x")}}),
	}
	lookup := func(kind, ns, name string) *Object {
		if ns != "default" {
			t.Fatalf("lookup in namespace %q", ns)
		}
		return objs[kind+"/"+name]
	}
	base, err := HashPodTemplate(tpl, "default", lookup)
	if err != nil {
		t.Fatal(err)
	}
	// Optional Secret appearing changes the hash.
	objs["Secret/maybe"] = secretObj("maybe", &corev1.Secret{Data: map[string][]byte{"z": nil}})
	withOpt, err := HashPodTemplate(tpl, "default", lookup)
	if err != nil {
		t.Fatal(err)
	}
	if withOpt == base {
		t.Error("optional Secret appearing did not change the hash")
	}
	// Unrelated objects do not affect the hash.
	objs["Secret/unrelated"] = secretObj("unrelated", &corev1.Secret{})
	again, err := HashPodTemplate(tpl, "default", lookup)
	if err != nil || again != withOpt {
		t.Fatalf("unrelated object changed hash: %v", err)
	}
	// Mutating a referenced Secret changes the hash.
	objs["Secret/creds"] = secretObj("creds", &corev1.Secret{Data: map[string][]byte{"p": []byte("y")}})
	mut, err := HashPodTemplate(tpl, "default", lookup)
	if err != nil || mut == withOpt {
		t.Fatalf("Secret mutation did not change hash (%v)", err)
	}
	// Missing required reference fails.
	delete(objs, "Secret/creds")
	if _, err := HashPodTemplate(tpl, "default", lookup); err == nil || !strings.Contains(err.Error(), "Secret/default/creds") {
		t.Fatalf("missing required Secret: %v", err)
	}
	// Annotations on the template are part of the hash.
	objs["Secret/creds"] = secretObj("creds", &corev1.Secret{Data: map[string][]byte{"p": []byte("y")}})
	tpl.Annotations = map[string]string{"rollme": "1"}
	ann, err := HashPodTemplate(tpl, "default", lookup)
	if err != nil || ann == mut {
		t.Fatalf("annotation did not change hash (%v)", err)
	}
	if ShortHash(ann) != ann[:SpecHashLen] || ShortHash("abc") != "abc" {
		t.Error("ShortHash")
	}
}

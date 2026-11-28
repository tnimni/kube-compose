package k8s

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/kube-compose/kube-compose/internal/helm"
)

func chartPath(name string) string {
	if name == "lookup" || name == "all-stages" {
		return filepath.Join("testdata", name)
	}
	return filepath.Join("..", "..", "test", "charts", name)
}

func load(t *testing.T, name string, opts helm.RenderOptions) *Release {
	t.Helper()
	ch, src, err := helm.LoadChart(chartPath(name), helm.LoadOptions{})
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	r, err := helm.Render(context.Background(), ch, src, opts)
	if err != nil {
		t.Fatalf("render %s: %v", name, err)
	}
	rel, err := DecodeRendered(r)
	if err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return rel
}

func find(t *testing.T, rel *Release, key string) *Object {
	t.Helper()
	for _, o := range rel.All() {
		if o.Key() == key {
			return o
		}
	}
	t.Fatalf("object %s not found", key)
	return nil
}

func plan(t *testing.T, rel *Release, upgrade bool) *Plan {
	t.Helper()
	p, err := BuildPlan(rel, PlanOptions{Upgrade: upgrade})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return p
}

func layerIDs(p *Plan) [][]string {
	var out [][]string
	for _, l := range p.Layers {
		var ids []string
		for _, n := range l {
			ids = append(ids, n.ID)
		}
		out = append(out, ids)
	}
	return out
}

func nodeByID(t *testing.T, p *Plan, id string) *Node {
	t.Helper()
	for _, n := range p.Order() {
		if n.ID == id {
			return n
		}
	}
	t.Fatalf("node %s not in plan", id)
	return nil
}

func TestDecodeAllFixtures(t *testing.T) {
	t.Run("minimal-web", func(t *testing.T) {
		rel := load(t, "minimal-web", helm.RenderOptions{})
		if len(rel.Objects) != 4 || len(rel.Hooks) != 0 {
			t.Fatalf("objects=%d hooks=%d", len(rel.Objects), len(rel.Hooks))
		}
		d := find(t, rel, "Deployment/default/web").Obj.(*appsv1.Deployment)
		if *d.Spec.Replicas != 2 || d.Spec.Template.Spec.Containers[0].Ports[0].ContainerPort != 8080 {
			t.Errorf("deployment spec = %+v", d.Spec)
		}
		if m := *d.Spec.Template.Spec.Volumes[1].Secret.DefaultMode; m != 0o400 {
			t.Errorf("secret defaultMode = %o", m)
		}
		s := find(t, rel, "Secret/default/web-credentials").Obj.(*corev1.Secret)
		if s.StringData["API_TOKEN"] != "s3cr3t-token" {
			t.Errorf("secret stringData = %v", s.StringData)
		}
		cm := find(t, rel, "ConfigMap/default/web-content").Obj.(*corev1.ConfigMap)
		if cm.Data["healthz"] != "ok" {
			t.Errorf("configmap data = %v", cm.Data)
		}
		svc := find(t, rel, "Service/default/web").Obj.(*corev1.Service)
		if svc.Spec.Type != corev1.ServiceTypeClusterIP || svc.Spec.Ports[0].TargetPort.StrVal != "http" {
			t.Errorf("service = %+v", svc.Spec)
		}
	})
	t.Run("init-and-sidecar", func(t *testing.T) {
		rel := load(t, "init-and-sidecar", helm.RenderOptions{})
		d := find(t, rel, "Deployment/default/app").Obj.(*appsv1.Deployment)
		spec := d.Spec.Template.Spec
		var inits, mains []string
		for _, c := range spec.InitContainers {
			inits = append(inits, c.Name)
		}
		for _, c := range spec.Containers {
			mains = append(mains, c.Name)
		}
		if !reflect.DeepEqual(inits, []string{"init-1", "init-2"}) || !reflect.DeepEqual(mains, []string{"server", "sidecar"}) {
			t.Errorf("containers init=%v main=%v", inits, mains)
		}
		if spec.Volumes[0].EmptyDir == nil {
			t.Error("work volume is not an emptyDir")
		}
	})
	t.Run("stateful-headless", func(t *testing.T) {
		rel := load(t, "stateful-headless", helm.RenderOptions{})
		ss := find(t, rel, "StatefulSet/default/db").Obj.(*appsv1.StatefulSet)
		if *ss.Spec.Replicas != 2 || ss.Spec.ServiceName != "db" || ss.Spec.PodManagementPolicy != appsv1.OrderedReadyPodManagement {
			t.Errorf("statefulset spec = %+v", ss.Spec)
		}
		vct := ss.Spec.VolumeClaimTemplates
		if len(vct) != 1 || vct[0].Name != "data" || vct[0].Spec.Resources.Requests.Storage().String() != "64Mi" {
			t.Errorf("volumeClaimTemplates = %+v", vct)
		}
		svc := find(t, rel, "Service/default/db").Obj.(*corev1.Service)
		if svc.Spec.ClusterIP != corev1.ClusterIPNone {
			t.Errorf("service clusterIP = %q, want None", svc.Spec.ClusterIP)
		}
	})
	t.Run("ingress-probes", func(t *testing.T) {
		rel := load(t, "ingress-probes", helm.RenderOptions{})
		if len(rel.Objects) != 3 || len(rel.Hooks) != 2 {
			t.Fatalf("objects=%d hooks=%d", len(rel.Objects), len(rel.Hooks))
		}
		c := find(t, rel, "Deployment/default/api").Obj.(*appsv1.Deployment).Spec.Template.Spec.Containers[0]
		if c.StartupProbe == nil || c.ReadinessProbe == nil || c.LivenessProbe == nil {
			t.Fatal("probes not decoded")
		}
		if c.ReadinessProbe.HTTPGet.Path != "/readyz" || c.StartupProbe.FailureThreshold != 30 {
			t.Errorf("probes = %+v / %+v", c.ReadinessProbe, c.StartupProbe)
		}
		if c.Resources.Limits.Memory().String() != "32Mi" || !*c.SecurityContext.ReadOnlyRootFilesystem {
			t.Errorf("resources/securityContext = %+v / %+v", c.Resources, c.SecurityContext)
		}
		ing := find(t, rel, "Ingress/default/api").Obj.(*networkingv1.Ingress)
		if ing.Spec.Rules[0].Host != "api.localtest.me" {
			t.Errorf("ingress host = %q", ing.Spec.Rules[0].Host)
		}
		for _, h := range rel.Hooks {
			if _, ok := h.Obj.(*batchv1.Job); !ok || h.Hook == nil {
				t.Errorf("hook %s decoded as %T", h.Key(), h.Obj)
			}
		}
		if rel.Hooks[0].Name != "api-migrate" {
			t.Errorf("hooks not sorted by weight: first = %s", rel.Hooks[0].Name)
		}
	})
	t.Run("bad-rollout", func(t *testing.T) {
		rel := load(t, "bad-rollout", helm.RenderOptions{Values: helm.ValueOptions{Values: []string{"failReadiness=true"}}})
		d := find(t, rel, "Deployment/default/bad").Obj.(*appsv1.Deployment)
		if p := d.Spec.Template.Spec.Containers[0].ReadinessProbe.HTTPGet.Path; p != "/never-ready" {
			t.Errorf("readiness path = %q", p)
		}
		if d.Spec.Strategy.RollingUpdate.MaxSurge.IntValue() != 1 {
			t.Errorf("maxSurge = %v", d.Spec.Strategy.RollingUpdate.MaxSurge)
		}
	})
}

func TestNamespaceDefaulting(t *testing.T) {
	rel := load(t, "all-stages", helm.RenderOptions{Namespace: "team-a"})
	if o := find(t, rel, "Deployment/team-a/front"); o.Namespace != "team-a" {
		t.Errorf("namespace = %q", o.Namespace)
	}
	if o := find(t, rel, "Namespace/extra"); o.Namespace != "" {
		t.Errorf("cluster-scoped object got namespace %q", o.Namespace)
	}
}

func TestFixturePlans(t *testing.T) {
	cases := map[string][][]string{
		"minimal-web": {
			{"Secret/default/web-credentials", "ConfigMap/default/web-content"},
			{"Deployment/default/web"},
			{"Service/default/web"},
		},
		"init-and-sidecar": {
			{"Deployment/default/app"},
			{"Service/default/app"},
		},
		"stateful-headless": {
			{"StatefulSet/default/db"},
			{"Service/default/db"},
		},
		"ingress-probes": {
			{"pre-install:Job/default/api-migrate"},
			{"pre-install:Job/default/api-seed"},
			{"Deployment/default/api"},
			{"Service/default/api"},
			{"Ingress/default/api"},
		},
		"bad-rollout": {
			{"Deployment/default/bad"},
			{"Service/default/bad"},
			{"Ingress/default/bad"},
		},
	}
	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			p := plan(t, load(t, name, helm.RenderOptions{}), false)
			if got := layerIDs(p); !reflect.DeepEqual(got, want) {
				t.Fatalf("layers:\n got %v\nwant %v", got, want)
			}
			if len(p.Missing) != 0 || len(p.Ignored) != 0 {
				t.Errorf("missing=%v ignored=%d", p.Missing, len(p.Ignored))
			}
		})
	}
}

func TestFixtureRefs(t *testing.T) {
	p := plan(t, load(t, "minimal-web", helm.RenderOptions{}), false)
	if got := nodeByID(t, p, "Deployment/default/web").Refs; !reflect.DeepEqual(got, []string{"ConfigMap/default/web-content", "Secret/default/web-credentials"}) {
		t.Errorf("deployment refs = %v", got)
	}
	if got := nodeByID(t, p, "Service/default/web").Refs; !reflect.DeepEqual(got, []string{"Deployment/default/web"}) {
		t.Errorf("service refs = %v", got)
	}
	p = plan(t, load(t, "ingress-probes", helm.RenderOptions{}), false)
	if got := nodeByID(t, p, "Ingress/default/api").Refs; !reflect.DeepEqual(got, []string{"Service/default/api"}) {
		t.Errorf("ingress refs = %v", got)
	}
	if got := nodeByID(t, p, "pre-install:Job/default/api-seed").Deps; !reflect.DeepEqual(got, []string{"pre-install:Job/default/api-migrate"}) {
		t.Errorf("seed deps = %v", got)
	}
}

func TestHookWeightOrderInPlan(t *testing.T) {
	// ingress-probes declares seed (5) before migrate (-5).
	for _, upgrade := range []bool{false, true} {
		p := plan(t, load(t, "ingress-probes", helm.RenderOptions{IsUpgrade: upgrade}), upgrade)
		ev := helm.HookPreInstall
		if upgrade {
			ev = helm.HookPreUpgrade
		}
		var hooks []string
		for _, n := range p.Order() {
			if n.Event != "" {
				if n.Event != ev || n.Stage != StagePreHooks {
					t.Errorf("hook %s has event %s stage %s", n.ID, n.Event, n.Stage)
				}
				hooks = append(hooks, n.Object.Name)
			}
		}
		if !reflect.DeepEqual(hooks, []string{"api-migrate", "api-seed"}) {
			t.Errorf("upgrade=%v hook order = %v", upgrade, hooks)
		}
	}
}

func TestAllStagesPlanOrder(t *testing.T) {
	rel := load(t, "all-stages", helm.RenderOptions{})

	install := plan(t, rel, false)
	wantInstall := [][]string{
		{"Namespace/extra"},
		{"Secret/default/token", "ConfigMap/default/settings", "PersistentVolumeClaim/default/shared"},
		{"pre-install:Pod/default/pre-a"},
		{"pre-install:Job/default/pre-b"},
		{"pre-install:Job/default/pre-c"},
		{"StatefulSet/default/store", "Deployment/default/front", "DaemonSet/default/agent"},
		{"Service/default/front", "Service/default/store"},
		{"Ingress/default/front"},
		{"post-install:Job/default/post-notify"},
	}
	if got := layerIDs(install); !reflect.DeepEqual(got, wantInstall) {
		t.Fatalf("install layers:\n got %v\nwant %v", got, wantInstall)
	}
	var ignored []string
	for _, o := range install.Ignored {
		ignored = append(ignored, o.Key())
	}
	if !reflect.DeepEqual(ignored, []string{"PodDisruptionBudget/default/front", "Job/default/smoke"}) {
		t.Errorf("install ignored = %v", ignored)
	}
	// optional configMapKeyRef to an absent ConfigMap is not missing.
	if len(install.Missing) != 0 {
		t.Errorf("missing = %v", install.Missing)
	}
	front := nodeByID(t, install, "Deployment/default/front")
	if !reflect.DeepEqual(front.Refs, []string{"ConfigMap/default/settings", "Secret/default/token"}) {
		t.Errorf("front refs = %v", front.Refs)
	}
	if got := nodeByID(t, install, "Service/default/store").Refs; !reflect.DeepEqual(got, []string{"StatefulSet/default/store"}) {
		t.Errorf("store service refs = %v", got)
	}
	if got := nodeByID(t, install, "StatefulSet/default/store").Refs; !reflect.DeepEqual(got, []string{"PersistentVolumeClaim/default/shared"}) {
		t.Errorf("store refs = %v", got)
	}

	upgrade := plan(t, rel, true)
	wantUpgrade := [][]string{
		{"Namespace/extra"},
		{"Secret/default/token", "ConfigMap/default/settings", "PersistentVolumeClaim/default/shared"},
		{"pre-upgrade:Pod/default/pre-a"},
		{"StatefulSet/default/store", "Deployment/default/front", "DaemonSet/default/agent"},
		{"Service/default/front", "Service/default/store"},
		{"Ingress/default/front"},
		{"post-upgrade:Job/default/post-notify"},
	}
	if got := layerIDs(upgrade); !reflect.DeepEqual(got, wantUpgrade) {
		t.Fatalf("upgrade layers:\n got %v\nwant %v", got, wantUpgrade)
	}

	// Every dependency precedes its dependent in the flattened order.
	pos := map[string]int{}
	for i, id := range install.IDs() {
		pos[id] = i
	}
	for _, n := range install.Order() {
		for _, d := range n.Deps {
			if pos[d] >= pos[n.ID] {
				t.Errorf("%s ordered before its dependency %s", n.ID, d)
			}
		}
	}
}

func TestPlanMissingReference(t *testing.T) {
	objs, err := Decode("t.yaml", []byte(`apiVersion: apps/v1
kind: Deployment
metadata: {name: w}
spec:
  selector: {matchLabels: {app: w}}
  template:
    metadata: {labels: {app: w}}
    spec:
      containers: [{name: c, image: busybox}]
      volumes:
        - name: cfg
          configMap: {name: absent}
`), "default")
	if err != nil {
		t.Fatal(err)
	}
	rel := &Release{Name: "r", Namespace: "default", Objects: objs}
	p := plan(t, rel, false)
	if len(p.Missing) != 1 || p.Missing[0].Ref.Name != "absent" {
		t.Fatalf("missing = %v", p.Missing)
	}
	rep := Lint(rel, p)
	if err := rep.Err(false); err == nil {
		t.Fatal("missing required reference must be a lint error")
	}
}

func TestTopoCycle(t *testing.T) {
	a := &Node{ID: "a", Deps: []string{"b"}, Object: &Object{}}
	b := &Node{ID: "b", Deps: []string{"a"}, Object: &Object{}}
	c := &Node{ID: "c", Object: &Object{}}
	_, err := topoLayers([]*Node{a, b, c})
	if err == nil || !strings.Contains(err.Error(), "cycle among: a, b") {
		t.Fatalf("err = %v", err)
	}
}

func TestSplitDocuments(t *testing.T) {
	docs, err := SplitDocuments([]byte(`# leading comment
---
apiVersion: v1
kind: ConfigMap
metadata: {name: a}
---
# only a comment
---

---
apiVersion: v1
kind: ConfigMap
metadata: {name: b}
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 2 {
		t.Fatalf("docs = %d: %q", len(docs), docs)
	}
}

func TestDecodeListUnknownAndStrict(t *testing.T) {
	objs, err := Decode("t.yaml", []byte(`apiVersion: v1
kind: List
items:
  - apiVersion: v1
    kind: ConfigMap
    metadata: {name: one}
  - apiVersion: v1
    kind: ConfigMap
    metadata: {name: two}
---
apiVersion: example.com/v1
kind: Widget
metadata: {name: w}
spec: {size: 3}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: typo}
dta: {x: y}
`), "ns")
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 4 {
		t.Fatalf("objects = %d", len(objs))
	}
	if objs[0].Key() != "ConfigMap/ns/one" || objs[1].Key() != "ConfigMap/ns/two" {
		t.Errorf("list items = %s, %s", objs[0].Key(), objs[1].Key())
	}
	if _, ok := objs[2].Obj.(*unstructured.Unstructured); !ok || objs[2].Typed() || objs[2].GVK.Group != "example.com" {
		t.Errorf("CRD decoded as %T typed=%v", objs[2].Obj, objs[2].Typed())
	}
	if objs[3].StrictErr == nil || !objs[3].Typed() {
		t.Error("unknown field not recorded as strict error")
	}

	rel := &Release{Name: "r", Namespace: "ns", Objects: objs}
	rep := Lint(rel, plan(t, rel, false))
	var widget, typo bool
	for _, d := range rep.Diagnostics {
		if d.Object == "Widget/ns/w" && d.Status == Unsupported {
			widget = true
		}
		if d.Object == "ConfigMap/ns/typo" && d.Status == Degraded && strings.Contains(d.Message, "dta") {
			typo = true
		}
	}
	if !widget || !typo {
		t.Errorf("diagnostics = %v", rep.Diagnostics)
	}
}

func TestDecodeErrors(t *testing.T) {
	for name, doc := range map[string]string{
		"no-name":    "apiVersion: v1\nkind: ConfigMap\nmetadata: {}\n",
		"bad-yaml":   "apiVersion: v1\nkind: [\n",
		"no-kind":    "apiVersion: v1\nmetadata: {name: x}\n",
		"wrong-type": "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: x}\nspec: {replicas: many}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Decode("t.yaml", []byte(doc), "default"); err == nil {
				t.Fatal("expected decode error")
			}
		})
	}
}

func TestDecodeRenderedDuplicate(t *testing.T) {
	r := &helm.Rendered{ReleaseName: "r", Namespace: "default", Manifests: []helm.Manifest{
		{Path: "a.yaml", Content: "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: x}\n"},
		{Path: "b.yaml", Content: "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: x}\n"},
	}}
	if _, err := DecodeRendered(r); err == nil || !strings.Contains(err.Error(), "duplicate object ConfigMap/default/x") {
		t.Fatalf("err = %v", err)
	}
}

func TestLintLookupWarns(t *testing.T) {
	rel := load(t, "lookup", helm.RenderOptions{})
	rep := Lint(rel, plan(t, rel, false))
	var warns []Diagnostic
	for _, d := range rep.Diagnostics {
		if d.Message == LookupWarning {
			warns = append(warns, d)
		}
	}
	if len(warns) != 2 {
		t.Fatalf("lookup warnings = %d: %v", len(warns), rep.Diagnostics)
	}
	wantPaths := []string{"lookup/templates/_helpers.tpl:2:11", "lookup/templates/configmap.yaml:8:13"}
	for i, w := range warns {
		if w.Severity != SeverityWarn || w.Status != Degraded || w.Path != wantPaths[i] {
			t.Errorf("warning %d = %+v", i, w)
		}
		if !strings.HasPrefix(w.String(), "WARN ") || !strings.Contains(w.String(), "empty map") {
			t.Errorf("warning text = %q", w.String())
		}
	}
	var out strings.Builder
	if err := rep.Write(&out, false); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "WARN") != 2 {
		t.Errorf("printed report:\n%s", out.String())
	}
	// A lookup warning alone does not fail lint, even under --strict.
	if err := rep.Err(true); err != nil {
		t.Errorf("strict err = %v", err)
	}

	// Fixtures that do not call lookup get no warning.
	for _, name := range []string{"minimal-web", "init-and-sidecar", "stateful-headless", "ingress-probes", "bad-rollout"} {
		r := load(t, name, helm.RenderOptions{})
		for _, d := range Lint(r, nil).Diagnostics {
			if d.Message == LookupWarning {
				t.Errorf("%s: unexpected lookup warning %v", name, d)
			}
		}
	}
}

func TestDetectLookupEdgeCases(t *testing.T) {
	got := DetectLookup(map[string]string{
		"c/templates/a.yaml":    `{{/* lookup in a comment */}}{{ $x := "lookup" }}lookup`,
		"c/templates/b.yaml":    "{{ if true }}\n{{ range (lookup \"v1\" \"Pod\" \"\" \"\").items }}{{ end }}{{ end }}",
		"c/templates/c.yaml":    `{{ template "x" (lookup "v1" "Pod" "" "") }}`,
		"c/templates/bad.yaml":  `{{ lookup "v1" "Pod" "" "" `,
		"c/templates/none.yaml": `{{ .Values.lookupEnabled }}`,
	})
	var paths []string
	for _, d := range got {
		paths = append(paths, d.Path)
	}
	want := []string{"c/templates/b.yaml:2:11", "c/templates/bad.yaml", "c/templates/c.yaml:1:18"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
}

func TestLintFixturesStrict(t *testing.T) {
	for _, name := range []string{"minimal-web", "init-and-sidecar", "stateful-headless", "ingress-probes", "bad-rollout"} {
		t.Run(name, func(t *testing.T) {
			rel := load(t, name, helm.RenderOptions{})
			rep := Lint(rel, plan(t, rel, false))
			if err := rep.Err(true); err != nil {
				t.Fatalf("strict lint: %v\n%v", err, rep.Diagnostics)
			}
			if rep.Count(Supported) != len(rel.All()) {
				t.Errorf("supported = %d, objects = %d", rep.Count(Supported), len(rel.All()))
			}
		})
	}
}

func TestLintUnsupported(t *testing.T) {
	rel := load(t, "ingress-probes", helm.RenderOptions{Values: helm.ValueOptions{Values: []string{"autoscaling.enabled=true"}}})
	p := plan(t, rel, false)
	if len(p.Ignored) != 1 || p.Ignored[0].Kind() != "HorizontalPodAutoscaler" {
		t.Fatalf("ignored = %v", p.Ignored)
	}
	rep := Lint(rel, p)
	if rep.Count(Unsupported) != 1 || len(rep.Ignored()) != 1 {
		t.Fatalf("diagnostics = %v", rep.Diagnostics)
	}
	if err := rep.Err(false); err != nil {
		t.Errorf("non-strict err = %v", err)
	}
	if err := rep.Err(true); !errors.Is(err, ErrStrict) {
		t.Errorf("strict err = %v", err)
	}

	objs, err := Decode("t.yaml", []byte(`apiVersion: apps/v1
kind: Deployment
metadata: {name: w}
spec:
  selector: {matchLabels: {app: w}}
  template:
    metadata: {labels: {app: w}}
    spec:
      nodeSelector: {disk: ssd}
      priorityClassName: high
      affinity:
        nodeAffinity: {}
      hostNetwork: true
      containers: [{name: c, image: busybox}]
      volumes:
        - {name: host, hostPath: {path: /tmp}}
        - {name: share, nfs: {server: s, path: /}}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: r}
---
apiVersion: v1
kind: Service
metadata: {name: lb}
spec:
  type: LoadBalancer
  ports: [{port: 80}]
---
apiVersion: v1
kind: Service
metadata: {name: np}
spec:
  type: NodePort
  ports: [{port: 80}]
---
apiVersion: v1
kind: Service
metadata: {name: ext}
spec: {type: ExternalName, externalName: example.com}
---
apiVersion: batch/v1
kind: CronJob
metadata: {name: tick}
spec:
  schedule: "* * * * *"
  jobTemplate:
    spec:
      template:
        spec: {restartPolicy: Never, containers: [{name: c, image: busybox}]}
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata: {name: tls}
spec:
  tls: [{secretName: cert}]
  defaultBackend: {service: {name: np, port: {number: 80}}}
`), "default")
	if err != nil {
		t.Fatal(err)
	}
	rel = &Release{Name: "r", Namespace: "default", Objects: objs}
	rep = Lint(rel, plan(t, rel, false))
	var msgs []string
	for _, d := range rep.Diagnostics {
		if d.Status != Supported {
			msgs = append(msgs, string(d.Status)+": "+d.Message)
		}
	}
	joined := strings.Join(msgs, "\n")
	for _, want := range []string{
		"Unsupported: spec.template.spec.affinity ignored",
		"Unsupported: spec.template.spec.nodeSelector ignored",
		"Unsupported: spec.template.spec.priorityClassName ignored",
		"Degraded: hostNetwork is not supported",
		`Degraded: volume "host": hostPath`,
		`Unsupported: volume "share": volume type is not supported`,
		"Unsupported: ignored: RBAC is not enforced",
		"Unsupported: type LoadBalancer: node ports are not published",
		"Unsupported: type NodePort: node ports are not published",
		"Unsupported: type ExternalName is not resolved",
		"Unsupported: ignored: CronJobs are not scheduled",
		"Degraded: tls.secretName is ignored",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing diagnostic %q in:\n%s", want, joined)
		}
	}
}

package k8s

import (
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/kube-compose/kube-compose/internal/helm"
)

// Stage is a coarse apply phase. Every node in a stage depends on every
// node of the closest earlier non-empty stage.
type Stage int

// Apply stages in order.
const (
	StageNamespace Stage = iota
	StageConfig
	StagePreHooks
	StageWorkloads
	StageServices
	StageIngress
	StagePostHooks
)

var stageNames = [...]string{"Namespace", "Config", "PreHooks", "Workloads", "Services", "Ingress", "PostHooks"}

func (s Stage) String() string {
	if s < 0 || int(s) >= len(stageNames) {
		return fmt.Sprintf("Stage(%d)", int(s))
	}
	return stageNames[s]
}

// kindStage maps supported non-hook kinds to their stage. Kinds absent
// from this map are not applied (see Lint for their diagnostics).
var kindStage = map[string]Stage{
	"Namespace":             StageNamespace,
	"ConfigMap":             StageConfig,
	"Secret":                StageConfig,
	"PersistentVolumeClaim": StageConfig,
	"ServiceAccount":        StageConfig,
	"StatefulSet":           StageWorkloads,
	"Deployment":            StageWorkloads,
	"DaemonSet":             StageWorkloads,
	"ReplicaSet":            StageWorkloads,
	"Pod":                   StageWorkloads,
	"Job":                   StageWorkloads,
	"CronJob":               StageWorkloads,
	"Service":               StageServices,
	"Ingress":               StageIngress,
}

// kindRank orders kinds inside a stage; StatefulSets come first so that
// stable-identity backends start before stateless consumers.
var kindRank = map[string]int{
	"Namespace": 0,
	"Secret":    0, "ConfigMap": 1, "PersistentVolumeClaim": 2, "ServiceAccount": 3,
	"StatefulSet": 0, "Deployment": 1, "DaemonSet": 2, "ReplicaSet": 3, "Pod": 4, "Job": 5, "CronJob": 6,
	"Service": 0,
	"Ingress": 0,
}

// Node is one step of a Plan.
type Node struct {
	// ID is unique within a plan: Object.Key() for resources and
	// "<event>:<Object.Key()>" for hooks.
	ID     string
	Object *Object
	Stage  Stage
	// Event is the hook event for hook nodes, otherwise "".
	Event string
	// Deps are the IDs of nodes this node must wait for, explicit
	// references first, sorted.
	Deps []string
	// Refs are the explicit references (ConfigMap/Secret/PVC use,
	// Service selection, Ingress backends) that resolved to plan nodes.
	Refs []string
}

// Plan is a dependency-ordered apply plan.
type Plan struct {
	// Layers group nodes whose dependencies are satisfied by earlier
	// layers; nodes within a layer may be applied concurrently.
	Layers [][]*Node
	// Ignored are objects excluded from the plan (unsupported kinds and
	// hooks for other events).
	Ignored []*Object
	// Missing are required references that resolve to no object.
	Missing []MissingRef
}

// MissingRef is a required reference to an object absent from the release.
type MissingRef struct {
	From *Object
	Ref  Ref
}

func (m MissingRef) String() string {
	return fmt.Sprintf("%s references missing %s %q (%s)", m.From.Key(), m.Ref.Kind, m.Ref.Name, m.Ref.Via)
}

// Order flattens the plan into a single valid apply order.
func (p *Plan) Order() []*Node {
	var out []*Node
	for _, l := range p.Layers {
		out = append(out, l...)
	}
	return out
}

// IDs returns Order() as node IDs.
func (p *Plan) IDs() []string {
	var out []string
	for _, n := range p.Order() {
		out = append(out, n.ID)
	}
	return out
}

// PlanOptions selects which hooks run.
type PlanOptions struct {
	// Upgrade selects pre-/post-upgrade hooks instead of pre-/post-install.
	Upgrade bool
	// Rollback selects pre-/post-rollback hooks (takes precedence over
	// Upgrade).
	Rollback bool
}

// BuildPlan computes the DAG for rel and orders it topologically:
// Namespace -> ConfigMap/Secret/PVC -> pre-hooks (by weight) ->
// StatefulSet/Deployment/DaemonSet -> Service -> Ingress -> post-hooks.
func BuildPlan(rel *Release, opts PlanOptions) (*Plan, error) {
	preEvent, postEvent := helm.HookPreInstall, helm.HookPostInstall
	if opts.Upgrade {
		preEvent, postEvent = helm.HookPreUpgrade, helm.HookPostUpgrade
	}
	if opts.Rollback {
		preEvent, postEvent = helm.HookPreRollback, helm.HookPostRollback
	}

	p := &Plan{}
	var nodes []*Node
	byKey := map[string]*Node{}
	for _, o := range rel.Objects {
		st, ok := kindStage[o.Kind()]
		if !ok || !o.Typed() {
			p.Ignored = append(p.Ignored, o)
			continue
		}
		n := &Node{ID: o.Key(), Object: o, Stage: st}
		nodes = append(nodes, n)
		byKey[o.Key()] = n
	}

	// Hooks: one node per (hook, selected event), chained by weight.
	var hookChains [2][]*Node
	for _, h := range sortedHooks(rel.Hooks) {
		matched := false
		for i, ev := range []string{preEvent, postEvent} {
			if !h.Hook.HasEvent(ev) {
				continue
			}
			matched = true
			st := StagePreHooks
			if i == 1 {
				st = StagePostHooks
			}
			n := &Node{ID: ev + ":" + h.Key(), Object: h, Stage: st, Event: ev}
			hookChains[i] = append(hookChains[i], n)
			nodes = append(nodes, n)
		}
		if !matched {
			p.Ignored = append(p.Ignored, h)
		}
	}

	deps := map[*Node]map[string]bool{}
	addDep := func(n *Node, id string) {
		if deps[n] == nil {
			deps[n] = map[string]bool{}
		}
		deps[n][id] = true
	}

	// Explicit references.
	for _, n := range nodes {
		for _, r := range References(n.Object) {
			key := r.Kind + "/" + n.Object.Namespace + "/" + r.Name
			if target, ok := byKey[key]; ok {
				if !deps[n][target.ID] {
					n.Refs = append(n.Refs, target.ID)
				}
				addDep(n, target.ID)
			} else if !r.Optional {
				p.Missing = append(p.Missing, MissingRef{From: n.Object, Ref: r})
			}
		}
		if svc, ok := n.Object.Obj.(*corev1.Service); ok && n.Event == "" {
			for _, w := range nodes {
				if w.Stage == StageWorkloads && SelectsWorkload(svc, n.Object.Namespace, w.Object) {
					addDep(n, w.ID)
					n.Refs = append(n.Refs, w.ID)
				}
			}
		}
		sort.Strings(n.Refs)
	}

	// Hooks run sequentially in weight order.
	for _, chain := range hookChains {
		for i := 1; i < len(chain); i++ {
			addDep(chain[i], chain[i-1].ID)
		}
	}

	// Stage barriers.
	byStage := map[Stage][]*Node{}
	for _, n := range nodes {
		byStage[n.Stage] = append(byStage[n.Stage], n)
	}
	var prev []*Node
	for st := StageNamespace; st <= StagePostHooks; st++ {
		cur := byStage[st]
		if len(cur) == 0 {
			continue
		}
		for _, n := range cur {
			for _, d := range prev {
				addDep(n, d.ID)
			}
		}
		prev = cur
	}

	for _, n := range nodes {
		for id := range deps[n] {
			n.Deps = append(n.Deps, id)
		}
		sort.Strings(n.Deps)
	}

	layers, err := topoLayers(nodes)
	if err != nil {
		return nil, err
	}
	p.Layers = layers
	return p, nil
}

func sortedHooks(hooks []*Object) []*Object {
	out := append([]*Object(nil), hooks...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].Hook, out[j].Hook
		if a.Weight != b.Weight {
			return a.Weight < b.Weight
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Kind() < out[j].Kind()
	})
	return out
}

// nodeLess is the deterministic order of nodes within a layer.
func nodeLess(a, b *Node) bool {
	if a.Stage != b.Stage {
		return a.Stage < b.Stage
	}
	if a.Event != "" || b.Event != "" {
		ha, hb := a.Object.Hook, b.Object.Hook
		if ha.Weight != hb.Weight {
			return ha.Weight < hb.Weight
		}
	}
	ra, rb := kindRank[a.Object.Kind()], kindRank[b.Object.Kind()]
	if ra != rb {
		return ra < rb
	}
	return a.ID < b.ID
}

// topoLayers runs Kahn's algorithm, emitting deterministic layers.
func topoLayers(nodes []*Node) ([][]*Node, error) {
	byID := make(map[string]*Node, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	indeg := map[string]int{}
	dependents := map[string][]*Node{}
	for _, n := range nodes {
		indeg[n.ID] += 0
		for _, d := range n.Deps {
			if _, ok := byID[d]; !ok {
				return nil, fmt.Errorf("node %s depends on unknown node %s", n.ID, d)
			}
			indeg[n.ID]++
			dependents[d] = append(dependents[d], n)
		}
	}
	var ready []*Node
	for _, n := range nodes {
		if indeg[n.ID] == 0 {
			ready = append(ready, n)
		}
	}
	var layers [][]*Node
	done := 0
	for len(ready) > 0 {
		sort.Slice(ready, func(i, j int) bool { return nodeLess(ready[i], ready[j]) })
		layers = append(layers, ready)
		done += len(ready)
		var next []*Node
		for _, n := range ready {
			for _, m := range dependents[n.ID] {
				indeg[m.ID]--
				if indeg[m.ID] == 0 {
					next = append(next, m)
				}
			}
		}
		ready = next
	}
	if done != len(nodes) {
		var stuck []string
		for _, n := range nodes {
			if indeg[n.ID] > 0 {
				stuck = append(stuck, n.ID)
			}
		}
		sort.Strings(stuck)
		return nil, fmt.Errorf("dependency cycle among: %s", strings.Join(stuck, ", "))
	}
	return layers, nil
}

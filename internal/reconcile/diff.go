package reconcile

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/kube-compose/kube-compose/internal/k8s"
	"github.com/kube-compose/kube-compose/internal/runtime"
)

// Action is what applying a release does to one runtime object.
type Action string

// Diff actions.
const (
	ActionCreate    Action = "Create"
	ActionUpdate    Action = "Update"
	ActionDelete    Action = "Delete"
	ActionUnchanged Action = "Unchanged"
	// ActionRun marks a hook or Job that will run.
	ActionRun Action = "Run"
)

// Change is one entry of a DiffResult.
type Change struct {
	Action Action `json:"action"`
	// Kind is "pod", "job", "hook" or "ctrl".
	Kind     string `json:"kind"`
	Workload string `json:"workload,omitempty"`
	// Pod is the (new) Kubernetes Pod name; OldPod the replaced one.
	Pod     string `json:"pod,omitempty"`
	OldPod  string `json:"oldPod,omitempty"`
	Hash    string `json:"specHash,omitempty"`
	OldHash string `json:"oldSpecHash,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// DiffResult compares live labeled Pods with a release's desired state.
type DiffResult struct {
	Release string   `json:"release"`
	Changes []Change `json:"changes"`
}

// Count returns how many changes have action a.
func (r *DiffResult) Count(a Action) int {
	n := 0
	for _, c := range r.Changes {
		if c.Action == a {
			n++
		}
	}
	return n
}

// HasChanges reports whether applying the release changes anything.
func (r *DiffResult) HasChanges() bool { return len(r.Changes) != r.Count(ActionUnchanged) }

// Summary is a one-line count of the changes.
func (r *DiffResult) Summary() string {
	return fmt.Sprintf("%d to create, %d to update, %d to delete, %d unchanged, %d hooks/jobs to run",
		r.Count(ActionCreate), r.Count(ActionUpdate), r.Count(ActionDelete), r.Count(ActionUnchanged), r.Count(ActionRun))
}

var actionSymbol = map[Action]string{
	ActionCreate: "+", ActionUpdate: "~", ActionDelete: "-", ActionUnchanged: "=", ActionRun: ">",
}

// Write prints the diff, one change per line, then the summary.
func (r *DiffResult) Write(w io.Writer, showUnchanged bool) error {
	var b strings.Builder
	for _, c := range r.Changes {
		if c.Action == ActionUnchanged && !showUnchanged {
			continue
		}
		fmt.Fprintf(&b, "%s %-6s", actionSymbol[c.Action], c.Kind)
		if c.Workload != "" {
			fmt.Fprintf(&b, " %s", c.Workload)
		}
		switch {
		case c.Action == ActionUpdate:
			fmt.Fprintf(&b, " %s -> %s (spec %s -> %s)", c.OldPod, c.Pod, c.OldHash, c.Hash)
		case c.Pod != "":
			fmt.Fprintf(&b, " %s", c.Pod)
		}
		if c.Detail != "" {
			fmt.Fprintf(&b, " (%s)", c.Detail)
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "%s: %s\n", r.Release, r.Summary())
	_, err := io.WriteString(w, b.String())
	return err
}

// ComputeDiff classifies every Pod a release would run against the live
// labeled Pods: unchanged (same name and spec hash), update (an old Pod
// of the workload replaced by a new one), create and delete. Hooks of the
// plan and Jobs that would run are listed as Run.
func ComputeDiff(rel *k8s.Release, plan *k8s.Plan, live []runtime.PodStatus, devMounts []DevMount) (*DiffResult, error) {
	res := &DiffResult{Release: rel.Name, Changes: []Change{}}
	byWorkload := map[string][]runtime.PodStatus{}
	jobs := map[string]runtime.PodStatus{}
	ctrl := false
	for _, p := range live {
		switch p.Labels[runtime.LabelRole] {
		case "workload":
			k := p.Labels[runtime.LabelNamespace] + "/" + p.Labels[runtime.LabelWorkload]
			byWorkload[k] = append(byWorkload[k], p)
		case roleJob:
			jobs[p.Name] = p
		case "ctrl":
			ctrl = true
		}
	}
	if !ctrl {
		res.Changes = append(res.Changes, Change{Action: ActionCreate, Kind: "ctrl", Pod: CtrlPodName})
	}
	seen := map[string]bool{}
	var order []*k8s.Node
	if plan != nil {
		order = plan.Order()
	}
	for _, n := range order {
		o := n.Object
		if o.Hook != nil {
			res.Changes = append(res.Changes, Change{
				Action: ActionRun, Kind: "hook", Workload: strings.ToLower(o.Kind()) + "/" + o.Name,
				Detail: fmt.Sprintf("%s, weight %d", n.Event, o.Hook.Weight),
			})
			continue
		}
		if o.Kind() == "Job" {
			hash, err := PodSpecHash(rel, o, nil)
			if err != nil {
				return nil, err
			}
			c := Change{Action: ActionRun, Kind: "job", Workload: WorkloadRef(o), Pod: o.Name, Hash: hash}
			if p, ok := jobs[RuntimeName(rel.Name, o.Namespace, o.Name)]; ok && p.Labels[runtime.LabelSpecHash] == hash {
				c.Action, c.Detail = ActionUnchanged, "completed"
			}
			res.Changes = append(res.Changes, c)
			continue
		}
		if !IsPodWorkload(o) {
			continue
		}
		ref := WorkloadRef(o)
		key := o.Namespace + "/" + ref
		seen[key] = true
		hash, err := PodSpecHash(rel, o, devMounts)
		if err != nil {
			return nil, err
		}
		cur := map[string]runtime.PodStatus{}
		for _, p := range byWorkload[key] {
			cur[p.Labels[runtime.LabelPod]] = p
		}
		var fresh []string
		kept := map[string]bool{}
		for _, name := range PodNames(o, hash) {
			if p, ok := cur[name]; ok && p.Labels[runtime.LabelSpecHash] == hash {
				res.Changes = append(res.Changes, Change{Action: ActionUnchanged, Kind: "pod", Workload: ref, Pod: name, Hash: hash})
				kept[name] = true
				continue
			}
			fresh = append(fresh, name)
		}
		var old []runtime.PodStatus
		for name, p := range cur {
			if !kept[name] {
				old = append(old, p)
			}
		}
		sort.Slice(old, func(i, j int) bool { return old[i].Labels[runtime.LabelPod] < old[j].Labels[runtime.LabelPod] })
		for i, name := range fresh {
			if i < len(old) {
				res.Changes = append(res.Changes, Change{
					Action: ActionUpdate, Kind: "pod", Workload: ref, Pod: name, Hash: hash,
					OldPod: old[i].Labels[runtime.LabelPod], OldHash: old[i].Labels[runtime.LabelSpecHash],
				})
				continue
			}
			res.Changes = append(res.Changes, Change{Action: ActionCreate, Kind: "pod", Workload: ref, Pod: name, Hash: hash})
		}
		for i := len(fresh); i < len(old); i++ {
			res.Changes = append(res.Changes, Change{
				Action: ActionDelete, Kind: "pod", Workload: ref, Pod: old[i].Labels[runtime.LabelPod],
				Hash: old[i].Labels[runtime.LabelSpecHash], Detail: "scaled down",
			})
		}
	}
	var gone []string
	for k := range byWorkload {
		if !seen[k] {
			gone = append(gone, k)
		}
	}
	sort.Strings(gone)
	for _, k := range gone {
		for _, p := range byWorkload[k] {
			res.Changes = append(res.Changes, Change{
				Action: ActionDelete, Kind: "pod", Workload: p.Labels[runtime.LabelWorkload], Pod: p.Labels[runtime.LabelPod],
				Hash: p.Labels[runtime.LabelSpecHash], Detail: "no longer in the chart",
			})
		}
	}
	return res, nil
}

// Diff compares a release with what is running.
func (d *Deployer) Diff(ctx context.Context, in *Input) (*DiffResult, error) {
	live, err := d.opts.Runtime.ListPods(ctx, in.Release.Name)
	if err != nil {
		return nil, err
	}
	return ComputeDiff(in.Release, in.Plan, live, d.opts.DevMounts)
}

package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kube-compose/kube-compose/internal/helm"
	"github.com/kube-compose/kube-compose/internal/k8s"
	"github.com/kube-compose/kube-compose/internal/runtime"
	"github.com/kube-compose/kube-compose/internal/state"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// storedRender is the Revision.Rendered encoding: enough of a rendered
// release to decode, plan and apply it again without the chart.
type storedRender struct {
	ReleaseName string          `json:"releaseName"`
	Namespace   string          `json:"namespace"`
	Manifests   []helm.Manifest `json:"manifests"`
	Hooks       []helm.Hook     `json:"hooks,omitempty"`
}

func encodeRendered(r *helm.Rendered) ([]byte, error) {
	return json.Marshal(storedRender{ReleaseName: r.ReleaseName, Namespace: r.Namespace, Manifests: r.Manifests, Hooks: r.Hooks})
}

// ErrNoRenderedState is returned for revisions recorded without the
// structured render (before rollback support existed).
var ErrNoRenderedState = errors.New("revision has no stored render; it cannot be restored")

// DecodeRevision rebuilds the rendered and decoded release of a revision.
func DecodeRevision(rev state.Revision) (*helm.Rendered, *k8s.Release, error) {
	if len(rev.Rendered) == 0 {
		return nil, nil, fmt.Errorf("release %s revision %d: %w", rev.Release, rev.Number, ErrNoRenderedState)
	}
	var sr storedRender
	if err := json.Unmarshal(rev.Rendered, &sr); err != nil {
		return nil, nil, fmt.Errorf("release %s revision %d: decode stored render: %w", rev.Release, rev.Number, err)
	}
	r := &helm.Rendered{ReleaseName: sr.ReleaseName, Namespace: sr.Namespace, Manifests: sr.Manifests, Hooks: sr.Hooks}
	if len(rev.Values) > 0 {
		_ = json.Unmarshal(rev.Values, &r.Values)
	}
	rel, err := k8s.DecodeRendered(r)
	if err != nil {
		return nil, nil, fmt.Errorf("release %s revision %d: %w", rev.Release, rev.Number, err)
	}
	return r, rel, nil
}

// seedRunning registers the running Pods of the current and recent
// revisions as serving endpoints, so the first config generation of an
// upgrade keeps routing to the old Pods until they are replaced.
func (s *session) seedRunning(existing []runtime.PodStatus) error {
	add := func(rel *k8s.Release) error {
		for _, o := range rel.Objects {
			if !IsPodWorkload(o) {
				continue
			}
			insts, err := instancesFor(s.env, rel, o, s.d.opts.DevMounts)
			if err != nil {
				return err
			}
			for _, inst := range insts {
				key := inst.Spec.Name + "@" + inst.SpecHash
				if _, ok := s.known[key]; !ok {
					s.known[key] = inst
				}
			}
		}
		return nil
	}
	if err := add(s.in.Release); err != nil {
		return err
	}
	if hist, err := s.d.opts.Store.History(s.in.Release.Name); err == nil {
		seen := 0
		for i := len(hist) - 1; i >= 0 && seen < 4; i-- {
			if len(hist[i].Rendered) == 0 {
				continue
			}
			seen++
			_, rel, err := DecodeRevision(hist[i])
			if err != nil {
				s.d.log.Debug("skipping revision for endpoint seeding", "revision", hist[i].Number, "err", err)
				continue
			}
			if err := add(rel); err != nil {
				s.d.log.Debug("skipping revision for endpoint seeding", "revision", hist[i].Number, "err", err)
			}
		}
	}
	// Only Pods that the last published config routes to stay endpoints;
	// other running Pods (e.g. surge Pods of a failed rollout) are probed
	// but get no traffic until they are kept or replaced.
	serving, haveCfg := servingPods(filepath.Join(s.cfgDir, ctrlv1.ConfigFileName))
	for _, p := range existing {
		if p.Labels[runtime.LabelRole] != "workload" || p.IP == "" || !strings.EqualFold(p.State, "running") {
			continue
		}
		if inst, ok := s.known[p.Name+"@"+p.Labels[runtime.LabelSpecHash]]; ok {
			pending := haveCfg && !serving[p.ID]
			s.pods[p.Name] = RunningPod{Instance: inst, ID: p.ID, IP: p.IP, Pending: pending}
		}
	}
	return nil
}

// servingPods returns the Pod IDs that are Service endpoints in a
// published ctrl-config.json, and whether the file could be read.
func servingPods(path string) (map[string]bool, bool) {
	b, err := os.ReadFile(path) //nolint:gosec // path is under the kube-compose state directory
	if err != nil {
		return nil, false
	}
	var cfg ctrlv1.Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, false
	}
	out := map[string]bool{}
	for _, svc := range cfg.Services {
		for _, ep := range svc.Endpoints {
			out[ep.PodID] = true
		}
	}
	return out, true
}

// Rollback re-applies revision `to` of release as a new revision
// (Helm semantics: "Rollback to <to>"), running pre-/post-rollback hooks
// and waiting for every Pod to be Ready. to <= 0 selects the revision
// before the currently deployed one.
func (d *Deployer) Rollback(ctx context.Context, release string, to int) (*Result, error) {
	lock, err := d.lock(ctx, release, "kube-compose rollback")
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Unlock() }()
	if err := CheckRuntimeTarget(d.opts.Store, release); err != nil {
		return nil, err
	}
	if err := d.checkRuntime(release); err != nil {
		return nil, err
	}
	if to <= 0 {
		if to, err = d.previousRevision(release); err != nil {
			return nil, err
		}
	}
	return d.rollbackLocked(ctx, release, to)
}

func (d *Deployer) previousRevision(release string) (int, error) {
	hist, err := d.opts.Store.History(release)
	if err != nil {
		return 0, err
	}
	cur := 0
	for _, h := range hist {
		if h.Status == state.StatusDeployed {
			cur = h.Number
		}
	}
	for i := len(hist) - 1; i >= 0; i-- {
		h := hist[i]
		if h.Number < cur && (h.Status == state.StatusSuperseded || h.Status == state.StatusDeployed) {
			return h.Number, nil
		}
	}
	return 0, fmt.Errorf("release %s has no earlier revision to roll back to", release)
}

func (d *Deployer) rollbackLocked(ctx context.Context, release string, to int) (*Result, error) {
	target, err := d.opts.Store.GetRevision(release, to)
	if err != nil {
		return nil, err
	}
	rendered, rel, err := DecodeRevision(target)
	if err != nil {
		return nil, err
	}
	plan, err := k8s.BuildPlan(rel, k8s.PlanOptions{Rollback: true})
	if err != nil {
		return nil, err
	}
	desc := fmt.Sprintf("Rollback to %d", to)
	rev, err := d.opts.Store.CreateRevision(state.Revision{
		Release: release, Namespace: target.Namespace, Status: state.StatusPendingRollback,
		Chart: target.Chart, ChartVersion: target.ChartVersion, AppVersion: target.AppVersion,
		Values: target.Values, ExplicitValues: target.ExplicitValues, ComputedValues: target.ComputedValues,
		Notes: target.Notes, Manifest: target.Manifest, Hooks: target.Hooks, Rendered: target.Rendered,
		SpecHashes: target.SpecHashes, Description: desc, Runtime: d.opts.Runtime.Name(),
	})
	if err != nil {
		return nil, err
	}
	d.progress("rolling back %s to revision %d as revision %d", release, to, rev.Number)
	in := &Input{Rendered: rendered, Release: rel, Plan: plan, Upgrade: true, Wait: true}
	res, err := d.up(ctx, in)
	if err != nil {
		_ = d.opts.Store.SetStatus(release, rev.Number, state.StatusFailed, fmt.Sprintf("Rollback to %d failed: %v", to, err))
		return nil, err
	}
	res.Revision = rev.Number
	if err := d.recordDeployed(release, rev.Number, res, desc); err != nil {
		return nil, err
	}
	return res, nil
}

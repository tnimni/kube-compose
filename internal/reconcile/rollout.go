package reconcile

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/kube-compose/kube-compose/internal/k8s"
	"github.com/kube-compose/kube-compose/internal/materializer"
	"github.com/kube-compose/kube-compose/internal/runtime"
)

func gracePeriod(tpl *corev1.PodTemplateSpec) int {
	if tpl != nil && tpl.Spec.TerminationGracePeriodSeconds != nil {
		return int(*tpl.Spec.TerminationGracePeriodSeconds)
	}
	return 30
}

func orderedReady(o *k8s.Object) bool {
	sts, ok := o.Obj.(*appsv1.StatefulSet)
	return ok && sts.Spec.PodManagementPolicy != appsv1.ParallelPodManagement
}

// RolloutParams are the resolved rolling update settings of a workload.
type RolloutParams struct {
	// Recreate removes every old Pod before creating new ones.
	Recreate       bool
	MaxSurge       int
	MaxUnavailable int
	// Deadline bounds how long one batch may take to become Ready
	// (progressDeadlineSeconds); 0 uses the Deployer timeout.
	Deadline time.Duration
}

// Rollout resolves the update strategy of a replicated workload with
// Kubernetes defaults (25% surge rounded up, 25% unavailable rounded
// down; DaemonSets 0 surge and 1 unavailable). A bare Pod is recreated.
func Rollout(o *k8s.Object) RolloutParams {
	replicas := Replicas(o)
	p := RolloutParams{}
	surge, unavail := intstr.FromString("25%"), intstr.FromString("25%")
	switch w := o.Obj.(type) {
	case *appsv1.Deployment:
		if w.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType {
			p.Recreate = true
		}
		if ru := w.Spec.Strategy.RollingUpdate; ru != nil {
			if ru.MaxSurge != nil {
				surge = *ru.MaxSurge
			}
			if ru.MaxUnavailable != nil {
				unavail = *ru.MaxUnavailable
			}
		}
		if w.Spec.ProgressDeadlineSeconds != nil && *w.Spec.ProgressDeadlineSeconds > 0 {
			p.Deadline = time.Duration(*w.Spec.ProgressDeadlineSeconds) * time.Second
		}
	case *appsv1.DaemonSet:
		surge, unavail = intstr.FromInt32(0), intstr.FromInt32(1)
		if w.Spec.UpdateStrategy.Type == appsv1.OnDeleteDaemonSetStrategyType {
			p.Recreate = true
		}
		if ru := w.Spec.UpdateStrategy.RollingUpdate; ru != nil {
			if ru.MaxSurge != nil {
				surge = *ru.MaxSurge
			}
			if ru.MaxUnavailable != nil {
				unavail = *ru.MaxUnavailable
			}
		}
	case *corev1.Pod:
		p.Recreate = true
	}
	p.MaxSurge = scaled(surge, replicas, true)
	p.MaxUnavailable = scaled(unavail, replicas, false)
	if p.MaxSurge == 0 && p.MaxUnavailable == 0 {
		// Kubernetes rejects this combination; never stall.
		p.MaxSurge = 1
	}
	return p
}

func scaled(v intstr.IntOrString, total int, roundUp bool) int {
	if v.Type == intstr.Int {
		return max(int(v.IntVal), 0)
	}
	s := strings.TrimSuffix(v.StrVal, "%")
	var pct float64
	if _, err := fmt.Sscanf(s, "%g", &pct); err != nil || pct < 0 {
		return 0
	}
	f := pct * float64(total) / 100
	if roundUp {
		return int(math.Ceil(f))
	}
	return int(math.Floor(f))
}

func (s *session) applyWorkload(ctx context.Context, o *k8s.Object, existing []runtime.PodStatus) error {
	insts, err := s.instances(o)
	if err != nil {
		return err
	}
	ref := WorkloadRef(o)
	live := map[string]runtime.PodStatus{}
	for _, p := range existing {
		if p.Labels[runtime.LabelRole] == "workload" && p.Labels[runtime.LabelWorkload] == ref &&
			p.Labels[runtime.LabelNamespace] == o.Namespace && !s.removed[p.Name] {
			live[p.Name] = p
		}
	}
	for _, inst := range insts {
		s.desired[inst.Spec.Name] = true
	}
	if o.Kind() == "StatefulSet" {
		return s.rollStatefulSet(ctx, o, insts, live)
	}
	return s.rollReplicas(ctx, o, insts, live)
}

// keep (re)starts an unchanged Pod and keeps it serving.
func (s *session) keep(ctx context.Context, inst *PodInstance, cur runtime.PodStatus) error {
	if err := s.d.opts.Runtime.StartPod(ctx, cur.ID); err != nil {
		return err
	}
	return s.track(ctx, inst, cur.ID, false)
}

// rollReplicas updates a Deployment, ReplicaSet, DaemonSet or bare Pod.
// With RollingUpdate it repeats: create up to maxSurge new Pods as
// probe-only targets, wait until kc-ctrl reports them Ready, then move
// Service endpoints to them and drain an equal number of old Pods.
func (s *session) rollReplicas(ctx context.Context, o *k8s.Object, insts []*PodInstance, live map[string]runtime.PodStatus) error {
	var fresh []*PodInstance
	var old []runtime.PodStatus
	sameName := false
	for _, inst := range insts {
		cur, ok := live[inst.Spec.Name]
		switch {
		case ok && cur.Labels[runtime.LabelSpecHash] == inst.SpecHash:
			if err := s.keep(ctx, inst, cur); err != nil {
				return err
			}
			continue
		case ok:
			// Same name, new spec (bare Pod): the old one must go first.
			sameName = true
			old = append(old, cur)
		}
		fresh = append(fresh, inst)
	}
	for name, p := range live {
		if !s.desired[name] {
			old = append(old, p)
		}
	}
	sort.Slice(old, func(i, j int) bool { return old[i].Name < old[j].Name })
	ref := WorkloadRef(o)
	rp := Rollout(o)
	if rp.Deadline <= 0 || rp.Deadline > s.d.opts.Timeout {
		// --timeout bounds every wait, progressDeadlineSeconds included.
		rp.Deadline = s.d.opts.Timeout
	}

	if len(old) == 0 {
		var ids []string
		for _, inst := range fresh {
			if err := s.createAndStart(ctx, inst, false); err != nil {
				return err
			}
			ids = append(ids, s.podID(inst))
		}
		if s.in.Wait && len(ids) > 0 {
			return s.waitReady(ctx, rp.Deadline, ref+" Pods to become Ready", ids)
		}
		return nil
	}
	if len(fresh) == 0 {
		return s.retire(ctx, old...)
	}
	if rp.Recreate || sameName {
		s.d.progress("recreating %s: %d old, %d new pods", ref, len(old), len(fresh))
		if err := s.retire(ctx, old...); err != nil {
			return err
		}
		var ids []string
		for _, inst := range fresh {
			if err := s.createAndStart(ctx, inst, false); err != nil {
				return err
			}
			ids = append(ids, s.podID(inst))
		}
		return s.waitReady(ctx, rp.Deadline, ref+" Pods to become Ready", ids)
	}

	s.d.progress("rolling update %s: %d old -> %d new pods (maxSurge %d, maxUnavailable %d)",
		ref, len(old), len(fresh), rp.MaxSurge, rp.MaxUnavailable)
	for len(fresh) > 0 {
		n := min(rp.MaxSurge, len(fresh))
		if n == 0 {
			// No surge: take old Pods down first, within maxUnavailable.
			k := min(rp.MaxUnavailable, len(old), len(fresh))
			k = max(k, 1)
			if err := s.retire(ctx, old[:min(k, len(old))]...); err != nil {
				return err
			}
			old = old[min(k, len(old)):]
			n = min(k, len(fresh))
		}
		batch := fresh[:n]
		fresh = fresh[n:]
		var ids, names []string
		for _, inst := range batch {
			if err := s.createAndStart(ctx, inst, true); err != nil {
				return err
			}
			ids = append(ids, s.podID(inst))
			names = append(names, inst.PodName)
		}
		what := "pod " + strings.Join(names, ", ") + " to pass startup and readiness probes"
		if err := s.waitReady(ctx, rp.Deadline, what, ids); err != nil {
			return fmt.Errorf("rollout of %s: %w", ref, err)
		}
		// Shift: the new Pods become endpoints and as many old Pods
		// leave in the same config generation.
		s.mu.Lock()
		for _, inst := range batch {
			p := s.pods[inst.Spec.Name]
			p.Pending = false
			s.pods[inst.Spec.Name] = p
		}
		s.mu.Unlock()
		k := min(len(batch), len(old))
		if len(fresh) == 0 {
			k = len(old)
		}
		s.d.progress("pod %s Ready; shifting endpoints", strings.Join(names, ", "))
		if k == 0 {
			if err := s.publish(ctx); err != nil {
				return err
			}
			continue
		}
		if err := s.retire(ctx, old[:k]...); err != nil {
			return err
		}
		old = old[k:]
	}
	return s.retire(ctx, old...)
}

// rollStatefulSet creates missing ordinals in order (waiting for each to
// be Ready under OrderedReady), then replaces changed ordinals from the
// highest down, each one Ready before the next, and finally removes
// ordinals beyond the replica count from the highest down.
func (s *session) rollStatefulSet(ctx context.Context, o *k8s.Object, insts []*PodInstance, live map[string]runtime.PodStatus) error {
	var changed []*PodInstance
	for _, inst := range insts {
		cur, ok := live[inst.Spec.Name]
		switch {
		case ok && cur.Labels[runtime.LabelSpecHash] == inst.SpecHash:
			if err := s.keep(ctx, inst, cur); err != nil {
				return err
			}
		case ok:
			changed = append(changed, inst)
			continue
		default:
			if err := s.createAndStart(ctx, inst, false); err != nil {
				return err
			}
		}
		if orderedReady(o) || s.in.Wait {
			if err := s.waitReady(ctx, 0, "pod "+inst.PodName+" to become Ready", []string{s.podID(inst)}); err != nil {
				return err
			}
		}
	}
	for i := len(changed) - 1; i >= 0; i-- {
		inst := changed[i]
		s.d.progress("updating pod %s", inst.PodName)
		if err := s.retire(ctx, live[inst.Spec.Name]); err != nil {
			return err
		}
		if err := s.createAndStart(ctx, inst, false); err != nil {
			return err
		}
		if err := s.waitReady(ctx, 0, "pod "+inst.PodName+" to become Ready", []string{s.podID(inst)}); err != nil {
			return fmt.Errorf("rollout of %s: %w", WorkloadRef(o), err)
		}
	}
	var extra []runtime.PodStatus
	for name, p := range live {
		if !s.desired[name] {
			extra = append(extra, p)
		}
	}
	sort.Slice(extra, func(i, j int) bool { return ordinalOf(extra[i]) > ordinalOf(extra[j]) })
	for _, p := range extra {
		if err := s.retire(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

func ordinalOf(p runtime.PodStatus) int {
	n := -1
	_, _ = fmt.Sscanf(p.Labels[runtime.LabelOrdinal], "%d", &n)
	return n
}

func (s *session) podID(inst *PodInstance) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pods[inst.Spec.Name].ID
}

func (s *session) createAndStart(ctx context.Context, inst *PodInstance, pending bool) error {
	rt := s.d.opts.Runtime
	for _, v := range inst.Volumes {
		if err := rt.EnsureVolume(ctx, v); err != nil {
			return err
		}
	}
	res := materializer.ReleaseResolver{Release: s.in.Release, Namespace: inst.Workload.Namespace}
	for _, mv := range inst.Materialized {
		if _, err := s.d.opts.Materializer.Materialize(mv.Ref, mv.Volume, res); err != nil {
			return err
		}
	}
	st, err := rt.CreatePod(ctx, inst.Spec)
	if err != nil {
		return err
	}
	if err := rt.StartPod(ctx, st.ID); err != nil {
		return err
	}
	s.d.progress("pod %s started (%s)", inst.PodName, WorkloadRef(inst.Workload))
	return s.track(ctx, inst, st.ID, pending)
}

// track records a started Pod's IP and publishes it to kc-ctrl.
func (s *session) track(ctx context.Context, inst *PodInstance, id string, pending bool) error {
	st, err := s.d.opts.Runtime.InspectPod(ctx, id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.pods[inst.Spec.Name] = RunningPod{Instance: inst, ID: st.ID, IP: st.IP, Pending: pending}
	s.mu.Unlock()
	return s.writeConfig()
}

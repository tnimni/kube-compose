package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/kube-compose/kube-compose/internal/helm"
	"github.com/kube-compose/kube-compose/internal/k8s"
	"github.com/kube-compose/kube-compose/internal/materializer"
	"github.com/kube-compose/kube-compose/internal/runtime"
)

// Pod roles of one-shot Pods.
const (
	roleJob  = "job"
	roleHook = "hook"
)

func (s *session) instances(o *k8s.Object) ([]*PodInstance, error) {
	return instancesFor(s.env, s.in.Release, o, s.d.opts.DevMounts)
}

func instancesFor(env *Env, rel *k8s.Release, o *k8s.Object, devMounts []DevMount) ([]*PodInstance, error) {
	hash, err := PodSpecHash(rel, o, devMounts)
	if err != nil {
		return nil, err
	}
	var out []*PodInstance
	for i, name := range PodNames(o, hash) {
		ord := -1
		if o.Kind() == "StatefulSet" {
			ord = i
		}
		inst, err := TranslatePod(env, rel, o, name, ord, hash)
		if err != nil {
			return nil, err
		}
		out = append(out, inst)
	}
	return out, nil
}

func (s *session) applyNode(ctx context.Context, n *k8s.Node, existing []runtime.PodStatus) error {
	o := n.Object
	if o.Hook != nil {
		return s.runHook(ctx, n)
	}
	switch o.Kind() {
	case "PersistentVolumeClaim":
		pvc, ok := o.Obj.(*corev1.PersistentVolumeClaim)
		if !ok {
			return nil
		}
		name := RuntimeName(s.in.Release.Name, o.Namespace, o.Name)
		labels := runtime.MergeLabels(
			runtime.OwnerLabels(s.in.Release.Name, o.Namespace, "persistentvolumeclaim/"+o.Name, k8s.ShortHash(hashJSON(pvc.Spec))),
			map[string]string{runtime.LabelRole: "pvc"},
		)
		return s.d.opts.Runtime.EnsureVolume(ctx, runtime.VolumeSpec{Name: name, Labels: labels})
	case "Job":
		return s.runJob(ctx, o)
	case "CronJob":
		s.d.log.Warn("CronJob scheduling is not implemented yet; skipped", "cronjob", o.Key())
		return nil
	}
	if IsPodWorkload(o) {
		return s.applyWorkload(ctx, o, existing)
	}
	return nil
}

// oneShot translates a Job or hook into a Pod whose containers run to
// completion.
func (s *session) oneShot(o *k8s.Object, role string) (*PodInstance, error) {
	hash, err := PodSpecHash(s.in.Release, o, nil)
	if err != nil {
		return nil, err
	}
	inst, err := TranslatePod(s.env, s.in.Release, o, o.Name, -1, hash)
	if err != nil {
		return nil, err
	}
	inst.Spec.Labels[runtime.LabelRole] = role
	return inst, nil
}

// runHook runs a Helm hook synchronously (the plan chains hooks by
// weight) and applies its hook-delete-policy. The hook's Pod stands for
// the hook resource: it is kept (stopped) after the run unless the
// policy deletes it, and a kept Pod blocks the next run unless the hook
// has before-hook-creation, as Helm refuses to recreate existing hooks.
func (s *session) runHook(ctx context.Context, n *k8s.Node) error {
	o, h := n.Object, n.Object.Hook
	switch o.Kind() {
	case "Job", "Pod":
	default:
		s.d.log.Warn("hook kind is not executed; skipped", "hook", o.Key(), "event", n.Event)
		return nil
	}
	inst, err := s.oneShot(o, roleHook)
	if err != nil {
		return err
	}
	rt := s.d.opts.Runtime
	if cur, err := rt.InspectPod(ctx, inst.Spec.Name); err == nil {
		if !h.HasDeletePolicy(helm.DeleteBeforeHookCreation) {
			return fmt.Errorf("%s hook %s: %s from an earlier run still exists and its %s has no %s",
				n.Event, o.Name, o.Key(), "helm.sh/hook-delete-policy", helm.DeleteBeforeHookCreation)
		}
		if err := s.destroy(ctx, cur, 0); err != nil {
			return err
		}
	} else if !errors.Is(err, runtime.ErrNotFound) {
		return err
	}
	s.d.progress("running %s hook %s (weight %d)", n.Event, o.Name, h.Weight)
	runErr := s.runToCompletion(ctx, o, inst)
	del := (runErr == nil && h.HasDeletePolicy(helm.DeleteHookSucceeded)) ||
		(runErr != nil && h.HasDeletePolicy(helm.DeleteHookFailed))
	if err := s.finishOneShot(ctx, inst, del); err != nil && runErr == nil {
		return err
	}
	if runErr != nil {
		return fmt.Errorf("%s hook %s failed: %w", n.Event, o.Name, runErr)
	}
	s.d.progress("hook %s completed", o.Name)
	return nil
}

// runJob runs a regular Job to completion. Like Kubernetes, a completed
// Job whose spec is unchanged is not run again; its stopped Pod records
// the completion. A failed Job's Pod is removed (the runtime driver logs
// the failing container's output).
func (s *session) runJob(ctx context.Context, o *k8s.Object) error {
	inst, err := s.oneShot(o, roleJob)
	if err != nil {
		return err
	}
	s.desired[inst.Spec.Name] = true
	rt := s.d.opts.Runtime
	if cur, err := rt.InspectPod(ctx, inst.Spec.Name); err == nil {
		if cur.Labels[runtime.LabelSpecHash] == inst.SpecHash {
			s.d.progress("job %s unchanged (completed)", o.Name)
			return nil
		}
		if err := s.destroy(ctx, cur, 0); err != nil {
			return err
		}
	} else if !errors.Is(err, runtime.ErrNotFound) {
		return err
	}
	runErr := s.runToCompletion(ctx, o, inst)
	if err := s.finishOneShot(ctx, inst, runErr != nil); err != nil && runErr == nil {
		return err
	}
	if runErr != nil {
		return fmt.Errorf("job %s failed: %w", o.Name, runErr)
	}
	s.d.progress("job %s completed", o.Name)
	return nil
}

// finishOneShot stops a one-shot Pod (keeping it as a record) or removes it.
func (s *session) finishOneShot(ctx context.Context, inst *PodInstance, remove bool) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	rt := s.d.opts.Runtime
	p, err := rt.InspectPod(rctx, inst.Spec.Name)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if remove {
		return s.destroy(rctx, p, 0)
	}
	if err := rt.StopPod(rctx, p.ID, 0); err != nil && !errors.Is(err, runtime.ErrNotFound) {
		return err
	}
	return nil
}

// runToCompletion runs a one-shot Pod, retrying a Job up to its
// backoffLimit (Kubernetes default 6).
func (s *session) runToCompletion(ctx context.Context, o *k8s.Object, inst *PodInstance) error {
	inits, mains := inst.Spec.InitContainers, inst.Spec.Containers
	spec := *inst
	spec.Spec.InitContainers, spec.Spec.Containers = nil, nil
	attempts := 1
	if job, ok := o.Obj.(*batchv1.Job); ok {
		attempts = 7
		if job.Spec.BackoffLimit != nil {
			attempts = int(*job.Spec.BackoffLimit) + 1
		}
	}
	var runErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		runErr = s.runOnce(ctx, &spec, inits, mains)
		if runErr == nil || ctx.Err() != nil {
			break
		}
		s.d.log.Warn("one-shot attempt failed", "object", o.Key(), "attempt", attempt, "err", runErr)
	}
	return runErr
}

func (s *session) runOnce(ctx context.Context, inst *PodInstance, inits, mains []runtime.ContainerSpec) error {
	rt := s.d.opts.Runtime
	if p, err := rt.InspectPod(ctx, inst.Spec.Name); err == nil {
		if err := s.destroy(ctx, p, 0); err != nil {
			return err
		}
	}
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
	for i, c := range inits {
		// The container stays in the Pod; mark it so it is not taken
		// for a main container.
		c.Labels = runtime.MergeLabels(c.Labels, map[string]string{runtime.LabelInit: strconv.Itoa(i)})
		code, err := rt.RunOneShot(ctx, st.ID, c)
		if err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("initContainer %s exited with code %d", c.Name, code)
		}
	}
	errs := make([]error, len(mains))
	var wg sync.WaitGroup
	for i, c := range mains {
		wg.Go(func() {
			code, err := rt.RunOneShot(ctx, st.ID, c)
			if err == nil && code != 0 {
				err = fmt.Errorf("container %s exited with code %d", c.Name, code)
			}
			errs[i] = err
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

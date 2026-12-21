package view

import (
	"context"
	"io"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

// PvcUnused lists PVCs no pod mounts - provisioned disks nobody is reading or
// writing, billed all the same. It is the counterpart to pvc, which shows the
// claims that are in use.
//
// A cloud-side audit (grafana/unused and friends) cannot find these: the disk is
// attached to a live PV that a live PVC references, so from the provider's side
// it is in use. Only the pod side of the join shows that nothing mounts it.
// Rows default to VERDICT (risk) order, riskiest at the bottom.
func PvcUnused(ctx context.Context, c kube.Clients, f kube.Flags, args []string, out io.Writer) error {
	scope := f.Scope()
	pvcs, err := kube.ListPersistentVolumeClaims(ctx, c, scope, metav1.ListOptions{})
	if err != nil {
		return err
	}
	unmounted, err := unmountedClaims(ctx, c, scope, pvcs)
	if err != nil {
		return err
	}
	owners, err := listClaimOwners(ctx, c, scope, unmounted)
	if err != nil {
		return err
	}
	paint := kube.NewPainter(f)

	type entry struct {
		pvc          *corev1.PersistentVolumeClaim
		verdict, sev string
	}
	list := make([]entry, 0, len(unmounted))
	for _, p := range unmounted {
		v, sev := pvcVerdict(p, owners)
		list = append(list, entry{p, v, sev})
	}
	slices.SortStableFunc(list, func(a, b entry) int { return byNsName(&a.pvc.ObjectMeta, &b.pvc.ObjectMeta) })

	t := kube.NewTable(out, paint, "NS", "PVC", "STATUS", "CAPACITY", "CLASS", "VOLUME", "VERDICT")
	for i := range list {
		e := &list[i]
		t.Row(
			e.pvc.Namespace,
			e.pvc.Name,
			paint.Status(string(e.pvc.Status.Phase)),
			pvcCapacity(e.pvc),
			storageClassCell(paint, e.pvc),
			orMutedDash(paint, e.pvc.Spec.VolumeName),
			sevPaint(paint, e.sev)(e.verdict),
		)
	}
	t.SortQuantity("CAPACITY")
	t.FilterBy(f.NameColumns, f.Names)
	return flushVerdicts(t, f.Sort, "LOST", "ORPHAN", "SCALED-DOWN", "IDLE", "STS-RESERVED", "UNBOUND")
}

// unmountedClaims returns the claims no pod mounts, listing pods only in the
// namespaces that hold claims: the pod list is the bulk of the bytes.
func unmountedClaims(ctx context.Context, c kube.Clients, scope kube.Scope, pvcs []corev1.PersistentVolumeClaim) ([]*corev1.PersistentVolumeClaim, error) {
	if len(pvcs) == 0 {
		return nil, nil
	}
	namespaces := map[string]bool{}
	for i := range pvcs {
		namespaces[pvcs[i].Namespace] = true
	}
	pods, err := kube.ListPods(ctx, c, narrowScope(scope, namespaces), metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	mounted := mountedClaims(pods)
	var out []*corev1.PersistentVolumeClaim
	for i := range pvcs {
		if !mounted[objKey(&pvcs[i].ObjectMeta)] {
			out = append(out, &pvcs[i])
		}
	}
	return out, nil
}

// claimOwners is what could mount an unmounted claim again: a StatefulSet slot,
// or a workload with no pod right now (scaled to zero, a CronJob between runs).
type claimOwners struct {
	slots map[string]stsClaim
	idle  map[types.NamespacedName]bool
}

// listClaimOwners reads the workload templates, only where a bound claim is
// unmounted. A refused list is an error: guessing would call the claim ORPHAN.
func listClaimOwners(ctx context.Context, c kube.Clients, scope kube.Scope, claims []*corev1.PersistentVolumeClaim) (claimOwners, error) {
	namespaces := map[string]bool{}
	for _, p := range claims {
		if p.Status.Phase == corev1.ClaimBound {
			namespaces[p.Namespace] = true
		}
	}
	if len(namespaces) == 0 {
		return claimOwners{}, nil
	}
	var w workloadTemplates
	if err := kube.Concurrent(ctx, w.listers(c, narrowScope(scope, namespaces))...); err != nil {
		return claimOwners{}, err
	}
	owners := claimOwners{slots: statefulSetClaims(w.stateful), idle: map[types.NamespacedName]bool{}}
	for ns, spec := range w.specs() {
		for i := range spec.Volumes {
			if pvc := spec.Volumes[i].PersistentVolumeClaim; pvc != nil {
				owners.idle[types.NamespacedName{Namespace: ns, Name: pvc.ClaimName}] = true
			}
		}
	}
	return owners, nil
}

// pvcVerdict grades an unmounted claim. A claim a workload can still mount again
// is not waste in the same way an ownerless one is.
func pvcVerdict(p *corev1.PersistentVolumeClaim, owners claimOwners) (verdict, sev string) {
	switch p.Status.Phase {
	case corev1.ClaimLost:
		return "LOST", "bad" // the bound volume is gone: the data is not coming back
	case corev1.ClaimPending:
		return "UNBOUND", "muted" // nothing provisioned yet, so nothing billed yet
	}
	slot, ok := matchStatefulSetClaim(p.Namespace+"/"+p.Name, owners.slots)
	switch {
	case ok && slot.beyondScale:
		return "SCALED-DOWN", "warn" // left behind by a scale-down; reused only if the set grows back
	case ok:
		return "STS-RESERVED", "warn" // within the set's replica count: its pod is expected back
	case owners.idle[objKey(&p.ObjectMeta)]:
		return "IDLE", "warn" // a workload names it but runs no pod right now
	default:
		return "ORPHAN", "bad" // no pod, no owner that could ever mount it again
	}
}

// mountedClaims is the set of claims some pod references.
func mountedClaims(pods []corev1.Pod) map[types.NamespacedName]bool {
	mounted := map[types.NamespacedName]bool{}
	for claim := range claimRefs(pods) {
		mounted[claim] = true
	}
	return mounted
}

// stsClaim describes the StatefulSet slot a claim belongs to.
type stsClaim struct {
	start, replicas int
	beyondScale     bool
}

// statefulSetClaims indexes the claim-name prefixes a StatefulSet's
// volumeClaimTemplates generate, keyed "ns/<template>-<set>-" so a claim is
// matched by stripping its ordinal. This is the naming contract the StatefulSet
// controller itself uses to find a pod's volumes again after a restart.
func statefulSetClaims(sets []appsv1.StatefulSet) map[string]stsClaim {
	out := map[string]stsClaim{}
	for i := range sets {
		s := &sets[i]
		for j := range s.Spec.VolumeClaimTemplates {
			tmpl := &s.Spec.VolumeClaimTemplates[j]
			out[s.Namespace+"/"+tmpl.Name+"-"+s.Name+"-"] = stsClaim{start: startOrdinal(s), replicas: replicasOrOne(s.Spec.Replicas)}
		}
	}
	return out
}

// startOrdinal is the ordinal of a StatefulSet's first pod, 0 unless
// spec.ordinals.start moves it.
func startOrdinal(s *appsv1.StatefulSet) int {
	if s.Spec.Ordinals == nil {
		return 0
	}
	return int(s.Spec.Ordinals.Start)
}

// matchStatefulSetClaim resolves a namespaced claim ("ns/name") to the
// StatefulSet slot that owns it, reporting whether the slot sits beyond the
// set's current replica count.
//
// A claim is "<template>-<set>-<ordinal>" and the ordinal holds no "-", so the
// owner is a direct lookup on everything up to the last one.
func matchStatefulSetClaim(key string, owners map[string]stsClaim) (stsClaim, bool) {
	prefix, rest, ok := strings.CutLast(key, "-")
	if !ok {
		return stsClaim{}, false
	}
	owner, ok := owners[prefix+"-"]
	if !ok {
		return stsClaim{}, false
	}
	ordinal, err := strconv.Atoi(rest)
	if err != nil {
		return stsClaim{}, false
	}
	owner.beyondScale = ordinal < owner.start || ordinal >= owner.start+owner.replicas
	return owner, true
}

// pvcCapacity prefers the bound size over the requested one: what is billed is
// what the provisioner actually created, which can be rounded up.
func pvcCapacity(p *corev1.PersistentVolumeClaim) string {
	if q, ok := p.Status.Capacity[corev1.ResourceStorage]; ok {
		return q.String()
	}
	if q, ok := p.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
		return q.String()
	}
	return "-"
}

func storageClassCell(paint kube.Painter, p *corev1.PersistentVolumeClaim) string {
	if name := className(p); name != "" {
		return name
	}
	return paint.Muted("<default>")
}

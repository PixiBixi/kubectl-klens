package view

import (
	"context"
	"io"
	"iter"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/duration"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

// nodeStatus returns Ready / NotReady / Unknown from a node's Ready condition.
// Ready=Unknown is reported as "Unknown", not "NotReady": it means the kubelet
// stopped reporting altogether (the state that triggers pod eviction once the
// unreachable toleration expires), which is a different failure from a node
// whose kubelet is alive and answering NotReady. A node with no Ready condition
// at all is also Unknown.
func nodeStatus(n *corev1.Node) string {
	switch conditionStatus(n, corev1.NodeReady) {
	case string(corev1.ConditionTrue):
		return "Ready"
	case string(corev1.ConditionFalse):
		return "NotReady"
	}
	return "Unknown"
}

// nodeTable renders one row per node, the shape every node inventory view
// shares.
func nodeTable(ctx context.Context, c kube.Clients, f kube.Flags, out io.Writer, headers []string, row func(kube.Painter, *corev1.Node) []string) error {
	nodes, err := kube.ListNodes(ctx, c, metav1.ListOptions{})
	if err != nil {
		return err
	}
	return renderNodes(out, f, nodes, headers, row)
}

// renderNodes is nodeTable for a caller that lists the nodes itself.
func renderNodes(out io.Writer, f kube.Flags, nodes []corev1.Node, headers []string, row func(kube.Painter, *corev1.Node) []string) error {
	paint := kube.NewPainter(f)
	t := kube.NewTable(out, paint, headers...)
	for i := range nodes {
		t.Row(row(paint, &nodes[i])...)
	}
	t.FilterBy(f.NameColumns, f.Names)
	t.SortQuantity("CPU_CAP", "CPU_ALLOC", "MEM_CAP", "MEM_ALLOC")
	t.SortBy(f.Sort)
	return t.Flush()
}

// Container roles reported in the KIND column. Init and ephemeral containers are
// inspected alongside app containers because they are a routine blind spot: an
// init container carries the same security context, images and resource
// requests as any other (a privileged one escalates just as far, and its
// requests count toward scheduling), and an init container stuck in
// CrashLoopBackOff is a common cause of a wedged pod.
const (
	kindApp  = "app"
	kindInit = "init"
	kindEph  = "eph"
	kindPod  = "pod" // resources set on the pod itself, shared by its containers
)

// podContainer pairs a container spec with its role in the pod.
type podContainer struct {
	Spec *corev1.Container
	Kind string
}

// podContainers enumerates a pod's containers in startup order - init, then
// app, then ephemeral (debug) - tagged with their kind. The returned pointers
// alias p, so they stay valid only as long as p does.
//
// A synthetic pod standing in for a workload template (see podsForView) has no
// ephemeral containers - those are attached to a running pod, never declared in
// a workload's spec - so this reads the same for a real pod and a template
// without needing a second version.
func podContainers(p *corev1.Pod) []podContainer { return specContainers(&p.Spec) }

// specContainers is podContainers for a bare spec, e.g. a workload template.
func specContainers(spec *corev1.PodSpec) []podContainer {
	out := make([]podContainer, 0, len(spec.InitContainers)+len(spec.Containers)+len(spec.EphemeralContainers))
	for i := range spec.InitContainers {
		out = append(out, podContainer{&spec.InitContainers[i], kindInit})
	}
	for i := range spec.Containers {
		out = append(out, podContainer{&spec.Containers[i], kindApp})
	}
	for i := range spec.EphemeralContainers {
		// EphemeralContainerCommon is field-for-field identical to Container by
		// API contract, precisely so it can be treated as one.
		out = append(out, podContainer{(*corev1.Container)(&spec.EphemeralContainers[i].EphemeralContainerCommon), kindEph})
	}
	return out
}

// podContainerStatus pairs a container status with its role in the pod.
type podContainerStatus struct {
	Status *corev1.ContainerStatus
	Kind   string
}

// podContainerStatuses enumerates a pod's container statuses in startup order,
// tagged with their kind, so runtime state (restarts, crash reasons) is reported
// for init and ephemeral containers too. The returned pointers alias p.
func podContainerStatuses(p *corev1.Pod) []podContainerStatus {
	st := &p.Status
	out := make([]podContainerStatus, 0, len(st.InitContainerStatuses)+len(st.ContainerStatuses)+len(st.EphemeralContainerStatuses))
	for i := range st.InitContainerStatuses {
		out = append(out, podContainerStatus{&st.InitContainerStatuses[i], kindInit})
	}
	for i := range st.ContainerStatuses {
		out = append(out, podContainerStatus{&st.ContainerStatuses[i], kindApp})
	}
	for i := range st.EphemeralContainerStatuses {
		out = append(out, podContainerStatus{&st.EphemeralContainerStatuses[i], kindEph})
	}
	return out
}

// bothLists runs two independent list calls through kube.Concurrent.
func bothLists[A, B any](ctx context.Context, listA func(context.Context) (A, error), listB func(context.Context) (B, error)) (a A, b B, err error) {
	err = kube.Concurrent(ctx,
		func(ctx context.Context) (err error) { a, err = listA(ctx); return err },
		func(ctx context.Context) (err error) { b, err = listB(ctx); return err },
	)
	return a, b, err
}

// tolerateForbidden turns a list RBAC refuses into an empty one, for a
// cluster-scoped lookup that only refines the rows: a namespaced role must still
// get the rest of the table.
func tolerateForbidden[T any](list []T, err error) ([]T, error) {
	if apierrors.IsForbidden(err) {
		return nil, nil
	}
	return list, err
}

// activePodsSelector drops finished pods server side; finished is the client
// side check for stores that ignore it.
const activePodsSelector = "status.phase!=Failed,status.phase!=Succeeded"

func finished(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

// isSidecar reports a native sidecar: an init container that keeps running.
func isSidecar(init *corev1.Container) bool {
	return init.RestartPolicy != nil && *init.RestartPolicy == corev1.ContainerRestartPolicyAlways
}

// hideSystem drops system-namespace rows from a cluster-wide listing so platform
// noise doesn't bury workload rows - but only there: `-n kube-system` asked for
// it explicitly. The table prints how many rows it hid.
func hideSystem(t *kube.Table, f kube.Flags) {
	if f.ScopeIsAll() && !f.IncludeSystem {
		t.HideRows("NS", isSystemNamespace, "in system namespaces (--include-system to show)")
	}
}

// systemPrefixes are the namespaces cloud providers manage (GKE, GMP, EKS, AKS).
// No "*-system" suffix: it would catch product namespaces like payment-system.
var systemPrefixes = []string{"kube-", "gke-", "gmp-", "amazon-", "aws-", "azure-"}

func isSystemNamespace(ns string) bool {
	for _, p := range systemPrefixes {
		if strings.HasPrefix(ns, p) {
			return true
		}
	}
	return false
}

// orMutedDash returns s, or a muted "-" placeholder when it is empty.
func orMutedDash[S ~string](paint kube.Painter, s S) string {
	if s == "" {
		return paint.Muted("-")
	}
	return string(s)
}

// appendCPUMem appends the cpu then memory quantities of a and b as four
// cells: a cpu, b cpu, a memory, b memory (requests/limits, capacity/
// allocatable).
func appendCPUMem(row []string, paint kube.Painter, a, b corev1.ResourceList) []string {
	return append(row,
		qtyOrNone(paint, a, corev1.ResourceCPU),
		qtyOrNone(paint, b, corev1.ResourceCPU),
		qtyOrNone(paint, a, corev1.ResourceMemory),
		qtyOrNone(paint, b, corev1.ResourceMemory),
	)
}

// sortCPUMem orders the four columns appendCPUMem fills by quantity.
func sortCPUMem(t *kube.Table) { t.SortQuantity("REQ_CPU", "LIM_CPU", "REQ_MEM", "LIM_MEM") }

// objKey is an object's namespaced name, for map keys: a struct key costs no
// allocation where "ns/name" concatenates one per lookup.
func objKey(m *metav1.ObjectMeta) types.NamespacedName {
	return types.NamespacedName{Namespace: m.Namespace, Name: m.Name}
}

// claimRefs yields every PVC a pod mounts, as its namespaced claim name, along
// with the pod. Pods being deleted count: their volumes stay attached until
// they are gone. A generic ephemeral volume is a claim named "<pod>-<volume>".
func claimRefs(pods []corev1.Pod) iter.Seq2[types.NamespacedName, *corev1.Pod] {
	return func(yield func(types.NamespacedName, *corev1.Pod) bool) {
		for i := range pods {
			p := &pods[i]
			for j := range p.Spec.Volumes {
				v := &p.Spec.Volumes[j]
				var claim string
				switch {
				case v.PersistentVolumeClaim != nil:
					claim = v.PersistentVolumeClaim.ClaimName
				case v.Ephemeral != nil:
					claim = p.Name + "-" + v.Name
				default:
					continue
				}
				if !yield(types.NamespacedName{Namespace: p.Namespace, Name: claim}, p) {
					return
				}
			}
		}
	}
}

// age renders a kubectl-style short duration since t, or "-" when unset.
func age(t metav1.Time) string {
	if t.IsZero() {
		return "-"
	}
	return duration.ShortHumanDuration(time.Since(t.Time))
}

// qtyOrNone returns the string form of a resource quantity, or a muted "none"
// if unset.
func qtyOrNone(paint kube.Painter, rl corev1.ResourceList, name corev1.ResourceName) string {
	return qtyOr(paint, rl, name, "none")
}

// qtyOr returns the string form of a resource quantity, or placeholder muted.
func qtyOr(paint kube.Painter, rl corev1.ResourceList, name corev1.ResourceName, placeholder string) string {
	if q, ok := rl[name]; ok {
		return q.String()
	}
	return paint.Muted(placeholder)
}

// ownerHeader is the column name that replaces a view's pod-identity column
// under --by-owner: the rows are then workloads, read straight from their
// controllers, not pods.
const ownerHeader = "WORKLOAD"

// podColumn returns the header for a view's pod-identity column: its own name,
// or WORKLOAD when --by-owner is reading workloads instead of pods.
func podColumn(f kube.Flags, header string) string {
	if f.ByOwner {
		return ownerHeader
	}
	return header
}

// podSort maps a --sort value naming the pod-identity column onto whichever
// header the table actually carries, so `--sort pod` keeps working under
// --by-owner and `--sort workload` without it. Both names are accepted in both
// modes: which one is live depends on a flag, and rejecting the other would
// make --sort fail for a reason that has nothing to do with the sort.
func podSort(f kube.Flags, sort, header string) string {
	switch sort {
	case "pod", "podname", "workload":
		return podColumn(f, header)
	}
	return sort
}

// ownerHeaders and appendOwnerCells insert a REPLICAS column right after the
// identity column when --by-owner is active - free at that point, since
// podsForView already listed the controller to get there - and contribute
// nothing when it is off, so the table renders byte-identical to before the
// flag existed.
//
// appendOwnerCells appends into the caller's reusable row buffer rather than
// returning a slice: it runs once per row, where a fresh slice (or the
// slices.Concat this replaced) is a heap allocation per line. ownerHeaders runs
// once per table, so it can allocate.
func ownerHeaders(f kube.Flags) []string {
	if !f.ByOwner {
		return nil
	}
	return []string{"REPLICAS"}
}

// It takes byOwner, not kube.Flags: it is not inlined, so the ~120-byte struct
// would be copied once per row.
func appendOwnerCells(row []string, paint kube.Painter, byOwner bool, p *corev1.Pod) []string {
	if !byOwner {
		return row
	}
	return append(row, replicaCell(paint, replicasOf(p)))
}

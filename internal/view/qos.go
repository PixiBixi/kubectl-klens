package view

import (
	"context"
	"io"
	"iter"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

// Qos reports each pod's QoS class with its effective requests and limits and an
// eviction-risk verdict. The class alone is on every pod's status; what it does
// not say is that a Burstable pod with no memory request is ranked with the
// BestEffort crowd when the kubelet starts evicting, which is the finding this
// view exists for. Rows default to VERDICT (risk) order, riskiest at the bottom.
//
// --by-owner computes the class from the workload spec instead of a running
// pod's status: qosClass falls back to exactly that computation whenever
// status.qosClass is unset, which is what a synthetic pod (see podsForView)
// always looks like.
func Qos(ctx context.Context, c kube.Clients, f kube.Flags, args []string, out io.Writer) error {
	pods, err := podsForView(ctx, c, f)
	if err != nil {
		return err
	}
	paint := kube.NewPainter(f)

	type entry struct {
		pod          *corev1.Pod
		class        corev1.PodQOSClass
		req, lim     corev1.ResourceList
		verdict, sev string
	}
	list := make([]entry, 0, len(pods))
	for i := range pods {
		p := &pods[i]
		class := qosClass(p)
		req, lim := podResources(p)
		v, sev := qosVerdict(class, req[corev1.ResourceMemory])
		list = append(list, entry{p, class, req, lim, v, sev})
	}
	slices.SortStableFunc(list, func(a, b entry) int { return byNsName(&a.pod.ObjectMeta, &b.pod.ObjectMeta) })

	t := kube.NewTable(out, paint, slices.Concat(
		[]string{"NS", podColumn(f, "POD")}, ownerHeaders(f),
		[]string{"QOS", "REQ_CPU", "LIM_CPU", "REQ_MEM", "LIM_MEM", "VERDICT"},
	)...)
	// Reused row buffer; see Reqlim for why this is not a slices.Concat.
	row := make([]string, 0, 9)
	for i := range list {
		e := &list[i]
		row = append(row[:0], e.pod.Namespace, e.pod.Name)
		row = appendOwnerCells(row, paint, f.ByOwner, e.pod)
		row = append(row, string(e.class))
		row = appendCPUMem(row, paint, e.req, e.lim)
		row = append(row, sevPaint(paint, e.sev)(e.verdict))
		t.Row(row...)
	}
	t.FilterBy(f.NameColumns, f.Names)
	hideSystem(t, f)
	sortCPUMem(t)
	return flushVerdicts(t, podSort(f, f.Sort, "POD"), "EVICT-FIRST", "NO-MEM-FLOOR", "BURSTABLE", "GUARANTEED")
}

// qosVerdict classifies eviction risk. NO-MEM-FLOOR is the one that is not
// visible in the class: the kubelet ranks pods by memory usage over request, so
// a Burstable pod that requested no memory is evicted alongside BestEffort ones
// however modest its actual footprint.
func qosVerdict(class corev1.PodQOSClass, memReq resource.Quantity) (verdict, sev string) {
	switch class {
	case corev1.PodQOSGuaranteed:
		return "GUARANTEED", "ok"
	case corev1.PodQOSBestEffort:
		return "EVICT-FIRST", "bad"
	default:
		if memReq.IsZero() {
			return "NO-MEM-FLOOR", "bad"
		}
		return "BURSTABLE", "warn"
	}
}

// qosClass returns the class the apiserver assigned, falling back to deriving it
// so the column is never blank on an object that never went through admission
// (a static manifest, a fake in tests).
func qosClass(p *corev1.Pod) corev1.PodQOSClass {
	if p.Status.QOSClass != "" {
		return p.Status.QOSClass
	}
	guaranteed, anySet := true, false
	add := func(r *corev1.ResourceRequirements) {
		for _, name := range cpuMem {
			rq, hasReq := r.Requests[name]
			lq, hasLim := r.Limits[name]
			anySet = anySet || hasReq || hasLim
			if !hasReq || !hasLim || rq.Cmp(lq) != 0 {
				guaranteed = false
			}
		}
	}
	if r := p.Spec.Resources; r != nil && len(r.Requests)+len(r.Limits) > 0 {
		add(r) // pod-level resources alone decide the class
	} else {
		for _, containers := range [][]corev1.Container{p.Spec.InitContainers, p.Spec.Containers} {
			for i := range containers {
				add(&containers[i].Resources)
			}
		}
	}
	switch {
	case !anySet:
		return corev1.PodQOSBestEffort
	case guaranteed:
		return corev1.PodQOSGuaranteed
	default:
		return corev1.PodQOSBurstable
	}
}

// steadyContainers yields the containers running once the pod is up: the app
// containers and native sidecars. A plain init container is done by then.
func steadyContainers(spec *corev1.PodSpec) iter.Seq[*corev1.Container] {
	return func(yield func(*corev1.Container) bool) {
		for i := range spec.InitContainers {
			if c := &spec.InitContainers[i]; isSidecar(c) && !yield(c) {
				return
			}
		}
		for i := range spec.Containers {
			if !yield(&spec.Containers[i]) {
				return
			}
		}
	}
}

// steadyRequests totals the requests of a pod's steady-state containers.
func steadyRequests(spec *corev1.PodSpec) corev1.ResourceList {
	req := corev1.ResourceList{}
	for c := range steadyContainers(spec) {
		addQuantities(req, c.Resources.Requests)
	}
	return req
}

// podResources totals what the pod reserves in steady state. One container
// without a limit leaves the pod unbounded, so that limit is absent rather than
// the sum of the others. Pod-level resources override both.
func podResources(p *corev1.Pod) (req, lim corev1.ResourceList) {
	req, lim = steadyRequests(&p.Spec), corev1.ResourceList{}
	for c := range steadyContainers(&p.Spec) {
		addQuantities(lim, c.Resources.Limits)
	}
	for c := range steadyContainers(&p.Spec) {
		for _, name := range cpuMem {
			if _, ok := c.Resources.Limits[name]; !ok {
				delete(lim, name)
			}
		}
	}
	if r := p.Spec.Resources; r != nil {
		maps.Copy(req, r.Requests)
		maps.Copy(lim, r.Limits)
	}
	return req, lim
}

// addQuantities accumulates src into dst for cpu and memory only: those are the
// two the QoS class and the eviction ranking are computed from.
func addQuantities(dst, src corev1.ResourceList) {
	for _, name := range cpuMem {
		q, ok := src[name]
		if !ok {
			continue
		}
		if cur, ok := dst[name]; ok {
			cur.Add(q)
			dst[name] = cur
			continue
		}
		dst[name] = q.DeepCopy()
	}
}

// cpuMem are the two resources QoS classification reads.
var cpuMem = [...]corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory}

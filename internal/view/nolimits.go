package view

import (
	"context"
	"io"
	"slices"

	corev1 "k8s.io/api/core/v1"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

// NoLimits lists containers missing CPU and/or memory limits (kube-system
// excluded from the -A view), the usual source of noisy-neighbour and eviction
// surprises. --by-owner reads the workload specs instead of the running pods;
// see Reqlim's doc comment.
func NoLimits(ctx context.Context, c kube.Clients, f kube.Flags, args []string, out io.Writer) error {
	return reportMissing(ctx, c, f, out, func(r *corev1.ResourceRequirements) corev1.ResourceList {
		return r.Limits
	})
}

// reportMissing lists containers whose selected resource list is missing cpu
// and/or memory, with a MISSING column naming the gaps. Init and ephemeral
// containers are checked too: LimitRange and ResourceQuota admission apply to
// them as well, so an unbounded init container is a real gap, not a detail.
// kube-system is skipped only when listing across all namespaces.
func reportMissing(ctx context.Context, c kube.Clients, f kube.Flags, out io.Writer, pick func(*corev1.ResourceRequirements) corev1.ResourceList) error {
	pods, err := podsForView(ctx, c, f)
	if err != nil {
		return err
	}
	paint := kube.NewPainter(f)
	t := kube.NewTable(out, paint, slices.Concat(
		[]string{"NS", podColumn(f, "POD")}, ownerHeaders(f),
		[]string{"CONTAINER", "KIND", "MISSING"},
	)...)
	// Reused row buffer; see Reqlim for why this is not a slices.Concat.
	row := make([]string, 0, 6)
	for i := range pods {
		p := &pods[i]
		var shared corev1.ResourceList
		if p.Spec.Resources != nil {
			shared = pick(p.Spec.Resources) // set at pod level: covers every container
		}
		for pc := range eachContainer(&p.Spec) {
			if pc.Kind == kindEph {
				continue // ephemeral containers cannot carry resources
			}
			if m := missingResources(pick(&pc.Spec.Resources), shared); m != "" {
				row = append(row[:0], p.Namespace, p.Name)
				row = appendOwnerCells(row, paint, f.ByOwner, p)
				row = append(row, pc.Spec.Name, pc.Kind, paint.Warn(m))
				t.Row(row...)
			}
		}
	}
	t.FilterBy(f.NameColumns, f.Names)
	hideSystem(t, f)
	t.SortBy(podSort(f, f.Sort, "POD"))
	return t.Flush()
}

// missingResources returns which of cpu/memory are absent from both lists as a
// comma-joined string, or "" when neither is.
func missingResources(own, shared corev1.ResourceList) string {
	has := func(name corev1.ResourceName) bool {
		_, inOwn := own[name]
		_, inShared := shared[name]
		return inOwn || inShared
	}
	cpu, mem := has(corev1.ResourceCPU), has(corev1.ResourceMemory)
	switch {
	case !cpu && !mem:
		return "cpu,memory"
	case !cpu:
		return "cpu"
	case !mem:
		return "memory"
	}
	return ""
}

package view

import (
	"context"
	"io"
	"slices"
	"strings"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

// Images lists every container image per pod, one row per container, including
// init and ephemeral containers - their images are pulled and run on the node
// like any other, so an unpatched init image has to be visible here. --by-owner
// reads the workload specs instead of the running pods; see Reqlim's doc
// comment. System namespaces are never hidden here: their images are pulled too.
func Images(ctx context.Context, c kube.Clients, f kube.Flags, args []string, out io.Writer) error {
	pods, err := podsForView(ctx, c, f)
	if err != nil {
		return err
	}
	paint := kube.NewPainter(f)
	t := kube.NewTable(out, paint, slices.Concat(
		[]string{"NS", podColumn(f, "PODNAME")}, ownerHeaders(f),
		[]string{"CONTAINER", "KIND", "PULL", "IMAGE", "TAG"},
	)...)
	// Reused row buffer; see Reqlim for why this is not a slices.Concat.
	row := make([]string, 0, 8)
	for i := range pods {
		p := &pods[i]
		// An unset image would render as an empty repository on the "latest"
		// tag, which this view paints as a warning - a finding that is not real.
		if !specKnows(p, "images") {
			continue
		}
		for pc := range eachContainer(&p.Spec) {
			image, tag := splitImageTag(pc.Spec.Image)
			row = append(row[:0], p.Namespace, p.Name)
			row = appendOwnerCells(row, paint, f.ByOwner, p)
			row = append(row, pc.Spec.Name, pc.Kind, string(pc.Spec.ImagePullPolicy), image, latestTag(paint, tag))
			t.Row(row...)
		}
	}
	t.FilterBy(f.NameColumns, f.Names)
	t.SortBy(podSort(f, f.Sort, "PODNAME"))
	return t.Flush()
}

// latestTag highlights a floating "latest" tag, an operational anti-pattern.
func latestTag(paint kube.Painter, tag string) string {
	if tag == "latest" {
		return paint.Warn(tag)
	}
	return tag
}

// splitImageTag separates an image reference into its name (registry plus
// repository) and its tag or digest, defaulting to "latest" when neither is
// present. A digest takes precedence over a tag.
func splitImageTag(ref string) (name, tag string) {
	if repo, digest, ok := strings.CutLast(ref, "@"); ok {
		return repo, digest
	}
	// A colon after the last "/" is a tag; before it, it is a registry port.
	if repo, last, ok := strings.CutLast(ref, ":"); ok && !strings.Contains(last, "/") {
		return repo, last
	}
	return ref, "latest"
}

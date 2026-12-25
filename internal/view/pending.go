package view

import (
	"context"
	"fmt"
	"io"
	"iter"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

// Pending lists pods stuck in the Pending phase and synthesizes why: the
// scheduler's dominant rejection cause, or the container waiting reason (image
// pull / config errors). Everything is read from the pod object, so no events
// or extra API calls are needed. Oldest (most-stuck) pods sort first.
//
// The phase filter is pushed down to the apiserver. It is the difference between
// transferring three pods and transferring every pod in the cluster, since the
// interesting answer here is almost always a handful of rows.
func Pending(ctx context.Context, c kube.Clients, f kube.Flags, args []string, out io.Writer) error {
	pods, err := kube.ListPods(ctx, c, f.Scope(), metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("status.phase", string(corev1.PodPending)).String(),
	})
	if err != nil {
		return err
	}
	paint := kube.NewPainter(f)

	// pod is a pointer into pods: the entry only needs the namespace, name and
	// creation timestamp, so carrying the whole 1.2 kB object by value copied it
	// twice over (once out of the range, once into the slice).
	type entry struct {
		pod                  *corev1.Pod
		node, reason, detail string
	}
	list := make([]entry, 0, len(pods))
	for i := range pods {
		p := &pods[i]
		node := p.Spec.NodeName
		if node == "" {
			node = pinnedNode(p)
		}
		reason, detail := pendingReason(p)
		list = append(list, entry{p, node, reason, detail})
	}
	slices.SortStableFunc(list, func(a, b entry) int {
		return a.pod.CreationTimestamp.Compare(b.pod.CreationTimestamp.Time)
	})

	t := kube.NewTable(out, paint, "NS", "POD", "AGE", "NODE", "REASON", "DETAIL")
	for i := range list {
		e := &list[i]
		t.Row(e.pod.Namespace, e.pod.Name, age(e.pod.CreationTimestamp), orMutedDash(paint, e.node), paint.Status(e.reason), orMutedDash(paint, e.detail))
	}
	t.FilterBy(f.NameColumns, f.Names)
	hideSystem(t, f)
	t.SortBy(f.Sort)
	return t.Flush()
}

// pendingReason derives a Pending pod's blocking reason and a compact detail.
// Scheduling failure (PodScheduled=False) takes precedence over container
// waiting states (image pulls, config errors).
func pendingReason(p *corev1.Pod) (reason, detail string) {
	for _, cond := range p.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse {
			r := cond.Reason
			if r == "" {
				r = "Unschedulable"
			}
			if pinnedNode(p) != "" {
				if cause := pinnedCause(cond.Message); cause != "" {
					return r, cause
				}
			}
			return r, schedulerCause(cond.Message)
		}
	}
	// Init first: while one is stuck, every app container reads PodInitializing,
	// which hides the init container's own reason.
	for cs := range eachContainerStatus(p) {
		if w := cs.Status.State.Waiting; w != nil && w.Reason != "" {
			switch w.Reason {
			case "ImagePullBackOff", "ErrImagePull", "InvalidImageName":
				return w.Reason, containerImage(p, cs.Status.Name)
			default:
				return w.Reason, ""
			}
		}
	}
	return "Pending", ""
}

// containerImage returns the configured image for the named container.
// Container names are unique across init, app and ephemeral containers.
func containerImage(p *corev1.Pod, name string) string {
	for pc := range eachContainer(&p.Spec) {
		if pc.Spec.Name == name {
			return pc.Spec.Image
		}
	}
	return ""
}

// schedulerClauses yields each rejection clause of a scheduler message as its
// leading node count (-1 if none) and its phrase, and nothing when the message
// has no "available: " list.
func schedulerClauses(msg string) iter.Seq2[int, string] {
	return func(yield func(int, string) bool) {
		_, after, ok := strings.Cut(msg, "available: ")
		if !ok {
			return
		}
		tail, _, _ := strings.Cut(after, ". ") // drop the trailing "preemption: ..." sentence
		tail = strings.TrimRight(tail, ".")
		for clause := range strings.SplitSeq(tail, ", ") {
			count, phrase := splitLeadingCount(strings.TrimSpace(clause))
			phrase, _, _ = strings.Cut(phrase, " {") // strip the " {key: value}" blob
			if !yield(count, strings.TrimSpace(phrase)) {
				return
			}
		}
	}
}

// schedulerCause condenses a verbose scheduler message into one clause, e.g.
// "Insufficient cpu (3 nodes)". It picks the clause with the largest node count
// and falls back to the trimmed raw message when the format is unrecognized, so
// the result is never empty.
func schedulerCause(msg string) string {
	bestPhrase, bestCount := "", -1
	for count, phrase := range schedulerClauses(msg) {
		if count > bestCount {
			bestCount, bestPhrase = count, phrase
		}
	}
	if bestPhrase == "" {
		return trimSentence(msg)
	}
	if bestCount >= 0 {
		return fmt.Sprintf("%s (%d nodes)", bestPhrase, bestCount)
	}
	return bestPhrase
}

// pinnedNode returns the node a pod's required node affinity pins it to by
// name (how the DaemonSet controller targets each pod), or "" when unpinned.
func pinnedNode(p *corev1.Pod) string {
	a := p.Spec.Affinity
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return ""
	}
	terms := a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 1 {
		return ""
	}
	for _, r := range terms[0].MatchFields {
		if r.Key == "metadata.name" && r.Operator == corev1.NodeSelectorOpIn && len(r.Values) == 1 {
			return r.Values[0]
		}
	}
	return ""
}

// pinnedCause lists what blocks a pinned pod on its one node. Every other node
// fails node affinity by construction, so that clause is noise and dropped;
// the rest all describe the target node. Returns "" when nothing is left.
func pinnedCause(msg string) string {
	var causes []string
	for _, phrase := range schedulerClauses(msg) {
		if phrase == "" || strings.Contains(phrase, "NodeAffinity") || strings.Contains(phrase, "node affinity") {
			continue
		}
		causes = append(causes, phrase)
	}
	return strings.Join(causes, ", ")
}

// splitLeadingCount splits a leading integer off "3 Insufficient cpu" → (3,
// "Insufficient cpu"); returns (-1, s) when there is no leading count.
func splitLeadingCount(s string) (int, string) {
	if count, rest, ok := strings.Cut(s, " "); ok {
		if n, err := strconv.Atoi(count); err == nil {
			return n, rest
		}
	}
	return -1, s
}

// trimSentence keeps the first sentence of s, capped at 60 runes.
func trimSentence(s string) string {
	s = strings.TrimSpace(s)
	s, _, _ = strings.Cut(s, ". ")
	s = strings.TrimRight(s, ".")
	if utf8.RuneCountInString(s) > 60 {
		return string([]rune(s)[:60])
	}
	return s
}

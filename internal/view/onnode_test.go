package view

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

func TestOnNodeRequiresArg(t *testing.T) {
	c := fake.NewClientset()
	var buf bytes.Buffer
	err := OnNode(context.Background(), clients(c), kube.Flags{}, nil, &buf)
	if err == nil || !strings.Contains(err.Error(), "requires a node") {
		t.Fatalf("expected node-required error, got %v", err)
	}
}

func TestOnNodeFilters(t *testing.T) {
	// on-node relies entirely on the apiserver's field selector now that the
	// redundant client-side check is gone, so the fake must apply it.
	c := newClientsetWithFieldSelectors(
		pod("a", "default", "n1"),
		pod("b", "default", "n2"),
	)
	var buf bytes.Buffer
	if err := OnNode(context.Background(), clients(c), kube.Flags{}, []string{"n1"}, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "a") {
		t.Fatalf("pod a (on n1) should be listed:\n%s", out)
	}
	if strings.Contains(out, "\nb\t") || strings.Contains(out, " b ") {
		t.Fatalf("pod b (on n2) must not be listed:\n%s", out)
	}
	assertFieldSelector(t, c, "pods", "spec.nodeName=n1")
}

func TestOnNodeColor(t *testing.T) {
	running := &corev1.Pod{
		Name: "p1", Namespace: "ns",
		Spec:   corev1.PodSpec{NodeName: "node-a"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	c := fake.NewClientset(running)
	var buf bytes.Buffer
	if err := OnNode(context.Background(), clients(c), kube.Flags{Color: true, AllNamespaces: true}, []string{"node-a"}, &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "\x1b[32mRunning\x1b[0m") {
		t.Fatalf("Running phase not green:\n%s", buf.String())
	}
}

// TestOnNodeUnknownNode: a typo must not read like an empty node, and a role that
// cannot read nodes must not fail on the check.
func TestOnNodeUnknownNode(t *testing.T) {
	c := fake.NewClientset(&corev1.Node{Name: "empty"})
	if err := OnNode(context.Background(), clients(c), kube.Flags{}, []string{"empty"}, io.Discard); err != nil {
		t.Errorf("an empty node is fine, got %v", err)
	}
	if err := OnNode(context.Background(), clients(c), kube.Flags{}, []string{"typo"}, io.Discard); err == nil {
		t.Error("want an error for an unknown node")
	}
	c.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, apiForbidden() })
	if err := OnNode(context.Background(), clients(c), kube.Flags{}, []string{"typo"}, io.Discard); err != nil {
		t.Errorf("a refused check is not an answer, got %v", err)
	}
}

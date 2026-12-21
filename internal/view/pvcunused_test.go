package view

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

func pvcFor(name, ns, class, size string, phase corev1.PersistentVolumeClaimPhase) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		Name: name, Namespace: ns,
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &class,
			VolumeName:       "pv-" + name,
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase:    phase,
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
		},
	}
}

func podMounting(name, ns, claim string) *corev1.Pod {
	return &corev1.Pod{
		Name: name, Namespace: ns,
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
			Name: "data",
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: claim,
			},
		}}},
	}
}

// stsWithClaim builds a StatefulSet whose volumeClaimTemplate generates
// data-<name>-<ordinal> claims, the naming contract the controller relies on.
func stsWithClaim(name, ns string, replicas int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		Name: name, Namespace: ns,
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				{Name: "data"},
			},
		},
	}
}

func TestPvcUnused(t *testing.T) {
	c := fake.NewClientset(
		pvcFor("in-use", "app", "standard", "10Gi", corev1.ClaimBound),
		podMounting("web", "app", "in-use"),
		pvcFor("forgotten", "app", "premium-rwo", "100Gi", corev1.ClaimBound),
		pvcFor("waiting", "app", "standard", "5Gi", corev1.ClaimPending),
		pvcFor("broken", "app", "standard", "1Gi", corev1.ClaimLost),
		stsWithClaim("db", "app", 2),
		pvcFor("data-db-0", "app", "premium-rwo", "50Gi", corev1.ClaimBound),
		pvcFor("data-db-5", "app", "premium-rwo", "50Gi", corev1.ClaimBound),
	)
	var buf bytes.Buffer
	if err := PvcUnused(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, "in-use") {
		t.Fatalf("a mounted PVC must not be listed:\n%s", out)
	}
	for _, want := range []string{
		"NS", "PVC", "STATUS", "CAPACITY", "CLASS", "VOLUME", "VERDICT",
		"forgotten", "ORPHAN", "100Gi", "premium-rwo", "pv-forgotten",
		"waiting", "UNBOUND",
		"broken", "LOST",
		"data-db-0", "STS-RESERVED",
		"data-db-5", "SCALED-DOWN",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

// TestPvcUnusedStatefulSetNamespaceIsolation guards the owner match: a
// StatefulSet must not vouch for an identically named claim in another
// namespace, which would hide a real orphan.
func TestPvcUnusedStatefulSetNamespaceIsolation(t *testing.T) {
	c := fake.NewClientset(
		stsWithClaim("db", "prod", 2),
		pvcFor("data-db-0", "staging", "standard", "10Gi", corev1.ClaimBound),
	)
	var buf bytes.Buffer
	if err := PvcUnused(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "ORPHAN") {
		t.Fatalf("a StatefulSet in another namespace must not own the claim:\n%s", buf.String())
	}
}

// TestPvcUnusedCountsTerminatingPods keeps a claim mounted by a pod on its way
// out out of the list: its volume is still attached until the pod is gone.
func TestPvcUnusedCountsTerminatingPods(t *testing.T) {
	pod := podMounting("web", "app", "data")
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	c := fake.NewClientset(pvcFor("data", "app", "standard", "10Gi", corev1.ClaimBound), pod)
	var buf bytes.Buffer
	if err := PvcUnused(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "data") {
		t.Fatalf("a claim held by a terminating pod is still in use:\n%s", buf.String())
	}
}

// TestPvcUnusedNarrowsPodList locks the lazy pod list: none without claims, and
// only the claims' namespaces once there are some.
func TestPvcUnusedNarrowsPodList(t *testing.T) {
	c := fake.NewClientset(podMounting("noise", "other", "x"))
	if err := PvcUnused(context.Background(), clients(c), kube.Flags{}, nil, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(listedResources(c), "pods") {
		t.Errorf("pods listed with no claim in scope: %v", listedResources(c))
	}

	c = fake.NewClientset(
		pvcFor("data", "app", "standard", "10Gi", corev1.ClaimBound),
		podMounting("web", "app", "data"),
		podMounting("noise", "other", "x"),
	)
	var buf bytes.Buffer
	if err := PvcUnused(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	var scopes []string
	for _, a := range c.Actions() {
		if a.GetVerb() == "list" && a.GetResource().Resource == "pods" {
			scopes = append(scopes, a.GetNamespace())
		}
	}
	if !slices.Equal(scopes, []string{"app"}) {
		t.Errorf("pod lists scoped to %v, want [app] only", scopes)
	}
	if strings.Contains(buf.String(), "ORPHAN") {
		t.Errorf("the mounted claim must not be listed:\n%s", buf.String())
	}
}

func TestPvcUnusedColor(t *testing.T) {
	c := fake.NewClientset(
		pvcFor("forgotten", "app", "standard", "100Gi", corev1.ClaimBound),
		stsWithClaim("db", "app", 1),
		pvcFor("data-db-0", "app", "standard", "10Gi", corev1.ClaimBound),
		pvcFor("waiting", "app", "standard", "5Gi", corev1.ClaimPending),
	)
	var buf bytes.Buffer
	if err := PvcUnused(context.Background(), clients(c), kube.Flags{Color: true}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"\x1b[31mORPHAN", "\x1b[33mSTS-RESERVED", "\x1b[90mUNBOUND", "\x1b[32mBound"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing colored %q:\n%q", want, out)
		}
	}
}

// TestPvcUnusedIdle: a claim a workload names while it runs no pod is not an
// orphan.
func TestPvcUnusedIdle(t *testing.T) {
	spec := podMounting("x", "prod", "cron-data").Spec
	cron := &batchv1.CronJob{Namespace: "prod", Name: "nightly"}
	cron.Spec.JobTemplate.Spec.Template.Spec = spec
	zero := specDeploy("prod", "api", 0)
	zero.Spec.Template.Spec = podMounting("x", "prod", "api-data").Spec
	c := fake.NewClientset(cron, zero,
		pvcFor("cron-data", "prod", "ssd", "1Gi", corev1.ClaimBound),
		pvcFor("api-data", "prod", "ssd", "1Gi", corev1.ClaimBound),
		pvcFor("left", "prod", "ssd", "1Gi", corev1.ClaimBound),
	)
	var buf bytes.Buffer
	if err := PvcUnused(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"cron-data": "IDLE", "api-data": "IDLE", "left": "ORPHAN"} {
		if row := rowFor(t, buf.String(), name); !strings.Contains(row, want) {
			t.Errorf("%s: want %s, got %q", name, want, row)
		}
	}
}

// TestPvcUnusedRefusedTemplates: without the templates an unmounted claim cannot
// be told from an orphan, so a refused list fails; with every claim mounted they
// are not even asked for.
func TestPvcUnusedRefusedTemplates(t *testing.T) {
	refuse := func(objs ...runtime.Object) kube.Clients {
		c := fake.NewClientset(objs...)
		c.PrependReactor("list", "cronjobs", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, apiForbidden() })
		return clients(c)
	}
	claim := pvcFor("data", "prod", "ssd", "1Gi", corev1.ClaimBound)
	if err := PvcUnused(context.Background(), refuse(claim), kube.Flags{}, nil, io.Discard); !apierrors.IsForbidden(err) {
		t.Errorf("want the Forbidden error, got %v", err)
	}
	if err := PvcUnused(context.Background(), refuse(claim, podMounting("p", "prod", "data")), kube.Flags{}, nil, io.Discard); err != nil {
		t.Errorf("every claim is mounted, want no error, got %v", err)
	}
}

func TestMatchStatefulSetClaimOrdinalStart(t *testing.T) {
	set := stsWithClaim("db", "prod", 2)
	set.Spec.Ordinals = &appsv1.StatefulSetOrdinals{Start: 5}
	owners := statefulSetClaims([]appsv1.StatefulSet{*set})
	prefix := "prod/" + set.Spec.VolumeClaimTemplates[0].Name + "-db-"
	for ordinal, beyond := range map[string]bool{"0": true, "4": true, "5": false, "6": false, "7": true} {
		got, ok := matchStatefulSetClaim(prefix+ordinal, owners)
		if !ok || got.beyondScale != beyond {
			t.Errorf("ordinal %s: owned=%v beyondScale=%v, want true, %v", ordinal, ok, got.beyondScale, beyond)
		}
	}
}

// TestPvcUnusedEphemeralVolume: the claim of a generic ephemeral volume is named
// after its pod, not in the volume source.
func TestPvcUnusedEphemeralVolume(t *testing.T) {
	p := &corev1.Pod{Namespace: "prod", Name: "web", Spec: corev1.PodSpec{Volumes: []corev1.Volume{
		{Name: "scratch", Ephemeral: &corev1.EphemeralVolumeSource{}},
	}}}
	c := fake.NewClientset(p, pvcFor("web-scratch", "prod", "ssd", "1Gi", corev1.ClaimBound))
	var buf bytes.Buffer
	if err := PvcUnused(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "web-scratch") {
		t.Fatalf("a mounted ephemeral claim is in use:\n%s", buf.String())
	}
}

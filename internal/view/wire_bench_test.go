package view

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

// Benchmarks against a stub apiserver over loopback HTTP, for what the fake
// clientset hides: the bytes a selector saves, their decoding, and how long a
// failing list keeps the user waiting. Bytes and requests are exact; the times
// carry no network but the delay a bench adds.

// wireAPI serves lists from memory, keyed by the last path segment. A resource
// it does not know answers with an empty list.
type wireAPI struct {
	lists  map[string]func(fields.Selector) runtime.Object
	delay  map[string]time.Duration
	refuse map[string]bool
	bytes  atomic.Int64
	reqs   atomic.Int64
}

func (a *wireAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	resource := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
	a.reqs.Add(1)
	select {
	case <-time.After(a.delay[resource]):
	case <-r.Context().Done():
		return
	}
	if a.refuse[resource] {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`)
		return
	}
	var obj runtime.Object = &corev1.PodList{}
	if list := a.lists[resource]; list != nil {
		sel, err := fields.ParseSelector(r.URL.Query().Get("fieldSelector"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		obj = list(sel)
	}
	gvks, _, err := scheme.Scheme.ObjectKinds(obj)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	obj = obj.DeepCopyObject()
	obj.GetObjectKind().SetGroupVersionKind(gvks[0])
	w.Header().Set("Content-Type", runtime.ContentTypeProtobuf)
	n := &countingWriter{w: w}
	_ = protobuf.NewSerializer(scheme.Scheme, scheme.Scheme).Encode(obj, n)
	a.bytes.Add(n.n)
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// benchWire runs fn against api and reports the bytes and requests one run
// costs. check validates the outcome of each run.
func benchWire(b *testing.B, api *wireAPI, fn benchRunFunc, f kube.Flags, check func(error) bool) {
	b.Helper()
	srv := httptest.NewServer(api)
	defer srv.Close()
	c, err := kubernetes.NewForConfig(&rest.Config{
		Host: srv.URL, QPS: -1,
		ContentType: runtime.ContentTypeProtobuf, AcceptContentTypes: runtime.ContentTypeProtobuf,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := fn(context.Background(), clients(c), f, nil, io.Discard); !check(err) {
			b.Fatalf("unexpected outcome: %v", err)
		}
	}
	b.ReportMetric(float64(api.bytes.Load())/float64(b.N)/1024, "wire-KiB/op")
	b.ReportMetric(float64(api.reqs.Load())/float64(b.N), "requests/op")
}

func succeeded(err error) bool { return err == nil }

// BenchmarkWireUnusedConfig lists 1000 secrets over 40 namespaces, 400 of them
// Helm release records of 60 KiB and 200 service-account tokens.
func BenchmarkWireUnusedConfig(b *testing.B) {
	secrets := make([]corev1.Secret, 0, 1000)
	add := func(n, size int, typ corev1.SecretType) {
		for range n {
			i := len(secrets)
			secrets = append(secrets, corev1.Secret{
				Name: "secret-" + strconv.Itoa(i), Namespace: "namespace-" + strconv.Itoa(i%40),
				Type: typ, Data: map[string][]byte{"data": make([]byte, size)},
			})
		}
	}
	add(400, 1<<10, corev1.SecretTypeOpaque)
	add(400, 60<<10, "helm.sh/release.v1")
	add(200, 3<<10, corev1.SecretTypeServiceAccountToken)
	api := &wireAPI{lists: map[string]func(fields.Selector) runtime.Object{
		"secrets": func(sel fields.Selector) runtime.Object {
			var out corev1.SecretList
			for i := range secrets {
				if sel.Matches(fields.Set{"type": string(secrets[i].Type)}) {
					out.Items = append(out.Items, secrets[i])
				}
			}
			return &out
		},
	}}
	benchWire(b, api, UnusedConfig, kube.Flags{}, succeeded)
}

// BenchmarkWireForbidden is how long a refused list takes to reach the user while
// the pod list next to it needs 300 ms.
func BenchmarkWireForbidden(b *testing.B) {
	api := &wireAPI{
		refuse: map[string]bool{"secrets": true},
		delay:  map[string]time.Duration{"pods": 300 * time.Millisecond},
	}
	benchWire(b, api, UnusedConfig, kube.Flags{}, apierrors.IsForbidden)
}

// BenchmarkWirePvcUnused has 500 claims over 40 namespaces, every one mounted or
// all but one. Each list takes 20 ms, so an extra sequential step shows.
func BenchmarkWirePvcUnused(b *testing.B) {
	for name, pods := range map[string]int{"AllMounted": 500, "OneUnmounted": 499} {
		b.Run(name, func(b *testing.B) {
			var claims corev1.PersistentVolumeClaimList
			var mounting corev1.PodList
			for _, o := range benchObjects(pods, 500) {
				switch o := o.(type) {
				case *corev1.PersistentVolumeClaim:
					claims.Items = append(claims.Items, *o)
				case *corev1.Pod:
					mounting.Items = append(mounting.Items, *o)
				}
			}
			jobs := &batchv1.JobList{Items: make([]batchv1.Job, 200)}
			api := &wireAPI{
				lists: map[string]func(fields.Selector) runtime.Object{
					"persistentvolumeclaims": func(fields.Selector) runtime.Object { return &claims },
					"pods":                   func(fields.Selector) runtime.Object { return &mounting },
					"jobs":                   func(fields.Selector) runtime.Object { return jobs },
				},
				delay: map[string]time.Duration{},
			}
			for _, r := range []string{"persistentvolumeclaims", "pods", "statefulsets", "deployments", "daemonsets", "jobs", "cronjobs"} {
				api.delay[r] = 20 * time.Millisecond
			}
			benchWire(b, api, PvcUnused, kube.Flags{}, succeeded)
		})
	}
}

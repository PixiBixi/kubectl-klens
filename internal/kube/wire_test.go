package kube

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	goruntime "runtime"
	"strconv"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
)

// encodeProto writes obj exactly as the apiserver does: magic + runtime.Unknown.
func encodeProto(t *testing.T, obj runtime.Object) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := protobuf.NewSerializer(scheme.Scheme, scheme.Scheme).Encode(obj, &buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

var managed = []metav1.ManagedFieldsEntry{{Manager: "kubectl", Operation: "Apply", FieldsV1: metav1.NewFieldsV1(`{"f:spec":{}}`)}}

// fullPod carries every field the pod pruning touches, plus neighbours it must
// keep.
func fullPod(i int) corev1.Pod {
	cmRef := &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
		Name: "cm-" + strconv.Itoa(i), Key: "k",
	}}
	ctr := func(name string) corev1.Container {
		return corev1.Container{
			Name: name, Image: "img:" + strconv.Itoa(i), Args: []string{"--config=cfg"},
			Env: []corev1.EnvVar{
				{Name: "PLAIN", Value: "v"},
				{Name: "FROM", ValueFrom: cmRef},
				{Name: "PLAIN2", Value: "w"},
			},
			EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{Name: "s"}}},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			},
			LivenessProbe: &corev1.Probe{InitialDelaySeconds: 3},
		}
	}
	return corev1.Pod{
		Name: "pod-" + strconv.Itoa(i), Namespace: "ns", Labels: map[string]string{"app": "a"},
		Annotations: map[string]string{"x": "y"}, ManagedFields: managed,
		OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "rs", UID: "u"}},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{ctr("init")},
			Containers:     []corev1.Container{ctr("app"), ctr("sidecar")},
			NodeName:       "node-1",
			Volumes:        []corev1.Volume{{Name: "v", ConfigMap: &corev1.ConfigMapVolumeSource{Name: "cm"}}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", RestartCount: int32(i)}}},
	}
}

// leanPod is fullPod as decodePod must return it.
func leanPod(i int) corev1.Pod {
	p := fullPod(i)
	p.ManagedFields = nil
	for _, list := range [][]corev1.Container{p.Spec.InitContainers, p.Spec.Containers} {
		for j := range list {
			list[j].Env = []corev1.EnvVar{{ValueFrom: list[j].Env[1].ValueFrom}}
		}
	}
	return p
}

// TestDecodeListPods round-trips a PodList through the apiserver encoding. More
// than one item also proves the reused item buffer: gogo copies out of it.
func TestDecodeListPods(t *testing.T) {
	list := &corev1.PodList{Continue: "tok"}
	var want []corev1.Pod
	for i := range 3 {
		list.Items = append(list.Items, fullPod(i))
		want = append(want, leanPod(i))
	}
	var meta []metav1.ListMeta
	got, lm, err := decodeList[corev1.Pod](bufio.NewReader(bytes.NewReader(encodeProto(t, list))), 10, func(m metav1.ListMeta) {
		meta = append(meta, m)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("decoded pods differ:\ngot  %+v\nwant %+v", got, want)
	}
	if len(meta) != 1 || meta[0].Continue != "tok" || lm.Continue != "tok" {
		t.Errorf("onMeta calls = %+v, ListMeta = %+v; want one call with continue tok", meta, lm)
	}
}

// TestDecodeListGenericDropsManagedFields covers the non-pod path, binary data
// included.
func TestDecodeListGenericDropsManagedFields(t *testing.T) {
	cm := corev1.ConfigMap{
		Name: "c", Namespace: "ns", ManagedFields: managed, Labels: map[string]string{"a": "b"},
		Data:       map[string]string{"k": "v"},
		BinaryData: map[string][]byte{"b": {0, 1, 2}},
	}
	list := &corev1.ConfigMapList{Items: []corev1.ConfigMap{cm, cm}}
	got, _, err := decodeList[corev1.ConfigMap](bufio.NewReader(bytes.NewReader(encodeProto(t, list))), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	cm.ManagedFields = nil
	if want := []corev1.ConfigMap{cm, cm}; !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestDecodeListTruncated(t *testing.T) {
	body := encodeProto(t, &corev1.PodList{Items: []corev1.Pod{fullPod(0)}})
	for _, cut := range []int{len(body) - 1, len(body) / 2, 6} {
		_, _, err := decodeList[corev1.Pod](bufio.NewReader(bytes.NewReader(body[:cut])), 0, nil)
		if !errors.Is(err, errTruncated) {
			t.Errorf("cut at %d/%d: err = %v, want errTruncated", cut, len(body), err)
		}
	}
}

// TestDecodeListLyingLength: an item declaring 2 GiB in a body of a few bytes is
// a truncation, found without allocating what it declares.
func TestDecodeListLyingLength(t *testing.T) {
	body := append([]byte{}, pbMagic...)
	for range 2 { // the envelope's List, then the List's first item
		body = append(body, 2<<3|2)
		body = binary.AppendUvarint(body, math.MaxInt32)
	}
	body = append(body, "short"...)
	var before, after goruntime.MemStats
	goruntime.ReadMemStats(&before)
	_, _, err := decodeList[corev1.Pod](bufio.NewReader(bytes.NewReader(body)), 0, nil)
	goruntime.ReadMemStats(&after)
	if !errors.Is(err, errTruncated) {
		t.Errorf("err = %v, want errTruncated", err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 4*maxUpfront {
		t.Errorf("allocated %d bytes for a %d byte body", got, len(body))
	}
}

// TestWireReaderRead covers both sides of maxUpfront with a reused buffer: the
// chunked growth must neither lose nor repeat bytes, nor miscount the offset.
func TestWireReaderRead(t *testing.T) {
	sizes := []int{10, 0, maxUpfront, maxUpfront + 1, 7, 5*maxUpfront + 3, 2 * maxUpfront}
	var src []byte
	for i, n := range sizes {
		for j := range n {
			src = append(src, byte(j%251+i))
		}
	}
	d := wireReader{r: bufio.NewReader(bytes.NewReader(src))}
	var buf []byte
	off := 0
	for i, n := range sizes {
		var err error
		if buf, err = d.read(buf, n); err != nil {
			t.Fatalf("read %d (%d bytes): %v", i, n, err)
		}
		if !bytes.Equal(buf, src[off:off+n]) {
			t.Fatalf("read %d (%d bytes): wrong content", i, n)
		}
		if off += n; d.off != off {
			t.Fatalf("read %d: off = %d, want %d", i, d.off, off)
		}
	}
	if _, err := d.read(buf, 1); !errors.Is(err, errTruncated) {
		t.Errorf("read past the end: err = %v, want errTruncated", err)
	}
}

// protoPodServer pages total pods in protobuf, as a real apiserver would.
func protoPodServer(t *testing.T, total int, reqs *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		start := 0
		if cont := r.URL.Query().Get("continue"); cont != "" {
			start, _ = strconv.Atoi(cont)
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		end := min(start+limit, total)
		list := &corev1.PodList{}
		for i := start; i < end; i++ {
			list.Items = append(list.Items, fullPod(i))
		}
		if end < total {
			list.Continue = strconv.Itoa(end)
		}
		w.Header().Set("Content-Type", "application/vnd.kubernetes.protobuf")
		_, _ = w.Write(encodeProto(t, list))
	}))
}

// TestListPodsStreamsProtobuf drives the real client against a protobuf server:
// every page is followed, in order, and decoded lean.
func TestListPodsStreamsProtobuf(t *testing.T) {
	var reqs atomic.Int32
	total := ChunkSize*2 + 3
	srv := protoPodServer(t, total, &reqs)
	defer srv.Close()
	c, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	pods, err := ListPods(context.Background(), c, Scope{}, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pods) != total || reqs.Load() != 3 {
		t.Fatalf("got %d pods in %d requests, want %d in 3", len(pods), reqs.Load(), total)
	}
	for i := range pods {
		if pods[i].Name != "pod-"+strconv.Itoa(i) {
			t.Fatalf("pods[%d] = %s, out of order", i, pods[i].Name)
		}
	}
	if want := leanPod(total - 1); !equality.Semantic.DeepEqual(pods[total-1], want) {
		t.Errorf("last pod = %+v, want %+v", pods[total-1], want)
	}
}

// TestListPodsServerError keeps client-go's error for a non-2xx answer.
func TestListPodsServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"pods is forbidden","reason":"Forbidden","code":403}`))
	}))
	defer srv.Close()
	c, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ListPods(context.Background(), c, Scope{}, metav1.ListOptions{})
	if err == nil || err.Error() != "pods is forbidden" {
		t.Errorf("err = %v, want the apiserver's Status message", err)
	}
}

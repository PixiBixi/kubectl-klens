package kube

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

// TestListAllFollowsContinueTokens drives listAll directly rather than through a
// fake clientset: the fake's tracker ignores Limit and Continue entirely, so it
// cannot exercise a multi-page walk. Paging is also the only part of this file
// with real logic, so testing it in isolation is the point.
func TestListAllFollowsContinueTokens(t *testing.T) {
	const total = 2300
	var gotOpts []metav1.ListOptions
	items, err := listAll(t.Context(), metav1.ListOptions{}, func(_ context.Context, o metav1.ListOptions) ([]int, metav1.ListMeta, error) {
		gotOpts = append(gotOpts, o)
		start := 0
		if o.Continue != "" {
			var err error
			if start, err = strconv.Atoi(o.Continue); err != nil {
				return nil, metav1.ListMeta{}, err
			}
		}
		end := min(start+int(o.Limit), total)
		batch := make([]int, 0, end-start)
		for i := start; i < end; i++ {
			batch = append(batch, i)
		}
		var meta metav1.ListMeta
		if end < total {
			meta.Continue = strconv.Itoa(end)
			remaining := int64(total - end)
			meta.RemainingItemCount = &remaining
		}
		return batch, meta, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != total {
		t.Fatalf("got %d items, want %d", len(items), total)
	}
	for i, v := range items {
		if v != i {
			t.Fatalf("item %d = %d, want %d (pages stitched in the wrong order)", i, v, i)
		}
	}
	if want := (total + ChunkSize - 1) / ChunkSize; len(gotOpts) != want {
		t.Fatalf("made %d requests, want %d", len(gotOpts), want)
	}
	for i, o := range gotOpts {
		if o.Limit != ChunkSize {
			t.Errorf("request %d: Limit = %d, want %d", i, o.Limit, ChunkSize)
		}
		if i == 0 && o.Continue != "" {
			t.Errorf("first request must not carry a continue token, got %q", o.Continue)
		}
		if i > 0 && o.Continue == "" {
			t.Errorf("request %d: missing continue token", i)
		}
	}
}

// TestListAllPreservesCallerOptions checks the caller's selector survives paging:
// a pushed-down FieldSelector has to be repeated on every page, not just the
// first, or later pages would quietly widen the query.
func TestListAllPreservesCallerOptions(t *testing.T) {
	const selector = "status.phase=Pending"
	var gotOpts []metav1.ListOptions
	_, err := listAll(t.Context(), metav1.ListOptions{FieldSelector: selector}, func(_ context.Context, o metav1.ListOptions) ([]int, metav1.ListMeta, error) {
		gotOpts = append(gotOpts, o)
		if len(gotOpts) < 3 {
			return []int{len(gotOpts)}, metav1.ListMeta{Continue: "more"}, nil
		}
		return []int{len(gotOpts)}, metav1.ListMeta{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotOpts) != 3 {
		t.Fatalf("made %d requests, want 3", len(gotOpts))
	}
	for i, o := range gotOpts {
		if o.FieldSelector != selector {
			t.Errorf("request %d: FieldSelector = %q, want %q", i, o.FieldSelector, selector)
		}
	}
}

// TestListAllSinglePageDoesNotCopy pins the no-copy fast path: a collection that
// fits in one page must come back as the server's own slice, since these objects
// are large (a corev1.Pod is ~1.2 kB) and copying them all is pure waste.
func TestListAllSinglePageDoesNotCopy(t *testing.T) {
	src := []int{1, 2, 3}
	got, err := listAll(t.Context(), metav1.ListOptions{}, func(context.Context, metav1.ListOptions) ([]int, metav1.ListMeta, error) {
		return src, metav1.ListMeta{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(src) || &got[0] != &src[0] {
		t.Fatal("a single page should be returned without copying")
	}
}

func TestListAllPropagatesErrorMidWalk(t *testing.T) {
	boom := errors.New("boom")
	calls := 0
	got, err := listAll(t.Context(), metav1.ListOptions{}, func(context.Context, metav1.ListOptions) ([]int, metav1.ListMeta, error) {
		calls++
		if calls == 2 {
			return nil, metav1.ListMeta{}, boom
		}
		return []int{calls}, metav1.ListMeta{Continue: "next"}, nil
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if got != nil {
		t.Fatalf("a failed walk must not return partial results, got %v", got)
	}
}

// TestChunkSizeBounded pins the two properties ChunkSize has to keep: it must be
// set (an unlimited List makes the apiserver materialize the whole collection in
// one response) and it must stay within what an apiserver serves comfortably in
// a single page.
func TestChunkSizeBounded(t *testing.T) {
	if ChunkSize <= 0 || ChunkSize > 5000 {
		t.Fatalf("ChunkSize = %d, want a bound in (0, 5000]", ChunkSize)
	}
}

// TestListAllUsesChunkSize checks the constant actually reaches the request:
// dropping Limit would silently restore the unbounded List it exists to prevent.
func TestListAllUsesChunkSize(t *testing.T) {
	var got int64
	if _, err := listAll(t.Context(), metav1.ListOptions{}, func(_ context.Context, o metav1.ListOptions) ([]int, metav1.ListMeta, error) {
		got = o.Limit
		return nil, metav1.ListMeta{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if got != ChunkSize {
		t.Fatalf("Limit = %d, want ChunkSize (%d)", got, ChunkSize)
	}
}

// TestListAllBoundsInFlight checks the semaphore actually caps concurrent
// requests. Without it the two fan-out layers multiply: a 10-list view under a
// 16-namespace glob would put 160 requests on the wire at once.
func TestListAllBoundsInFlight(t *testing.T) {
	var mu sync.Mutex
	cur, peak := 0, 0
	page := func(_ context.Context, o metav1.ListOptions) ([]int, metav1.ListMeta, error) {
		mu.Lock()
		cur++
		peak = max(peak, cur)
		mu.Unlock()
		time.Sleep(2 * time.Millisecond) // hold the slot long enough to overlap
		mu.Lock()
		cur--
		mu.Unlock()
		return nil, metav1.ListMeta{}, nil
	}

	var wg sync.WaitGroup
	const callers = MaxInFlight * 4
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			if _, err := listAll(t.Context(), metav1.ListOptions{}, page); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	if peak > MaxInFlight {
		t.Fatalf("peak concurrency %d, want at most MaxInFlight (%d)", peak, MaxInFlight)
	}
	// A bound that never binds would make the test vacuous.
	if peak < 2 {
		t.Fatalf("peak concurrency %d: the requests never overlapped, the test proves nothing", peak)
	}
}

// TestConcurrentCancelsSiblings: the first error comes back at once, as itself,
// not after the slow call next to it nor as that call's cancellation.
func TestConcurrentCancelsSiblings(t *testing.T) {
	boom := errors.New("boom")
	err := Concurrent(t.Context(),
		func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Second):
				return errors.New("never canceled")
			}
		},
		func(context.Context) error { return boom },
	)
	if !errors.Is(err, boom) {
		t.Fatalf("got %v, want the first real error", err)
	}
}

// takeAllSlots fills inFlight, failing if a slot is not given back in time.
func takeAllSlots(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for i := range MaxInFlight {
		if err := acquireSlot(ctx); err != nil {
			t.Fatalf("slot %d never freed: %v", i, err)
		}
		t.Cleanup(releaseSlot)
	}
}

// TestWalkCancelsPrefetchOnError: page 2 is already on the wire when page 1
// fails mid-decode, and must be canceled rather than left holding its slot.
func TestWalkCancelsPrefetchOnError(t *testing.T) {
	boom := errors.New("boom")
	started, canceled := make(chan struct{}), make(chan struct{})
	_, err := walk(t.Context(), metav1.ListOptions{}, func(ctx context.Context, o metav1.ListOptions, onMeta func(metav1.ListMeta)) ([]int, metav1.ListMeta, error) {
		if o.Continue == "" {
			onMeta(metav1.ListMeta{Continue: "next"})
			<-started
			return nil, metav1.ListMeta{}, boom
		}
		close(started)
		<-ctx.Done()
		close(canceled)
		return nil, metav1.ListMeta{}, ctx.Err()
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the prefetched page was never canceled")
	}
	takeAllSlots(t)
}

// TestSlotWaitIsCancellable: with every slot taken, a canceled call returns
// instead of queueing, and never issues its request.
func TestSlotWaitIsCancellable(t *testing.T) {
	takeAllSlots(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 2)
	go func() {
		_, err := listAll(ctx, metav1.ListOptions{}, func(context.Context, metav1.ListOptions) ([]int, metav1.ListMeta, error) {
			t.Error("request issued without a slot")
			return nil, metav1.ListMeta{}, nil
		})
		done <- err
	}()
	go func() {
		_, err := GetSecret(ctx, nil, "ns", "s")
		done <- err
	}()
	cancel()
	for range 2 {
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("still waiting for a slot after cancellation")
		}
	}
}

// TestListWideFilteredReleasesDropped: the slots past the kept objects must not
// keep the dropped ones reachable.
func TestListWideFilteredReleasesDropped(t *testing.T) {
	var src []corev1.Pod
	for _, ns := range []string{"a", "x", "b", "y"} {
		src = append(src, corev1.Pod{Name: "pod-" + ns, Namespace: ns})
	}
	got, err := listWideFiltered[corev1.Pod](t.Context(), Scope{names: []string{"a", "b"}}, metav1.ListOptions{},
		func(context.Context, string, metav1.ListOptions, func(metav1.ListMeta)) ([]corev1.Pod, metav1.ListMeta, error) {
			return src, metav1.ListMeta{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "pod-a" || got[1].Name != "pod-b" {
		t.Fatalf("got %+v, want pod-a and pod-b", got)
	}
	for i, p := range src[len(got):] {
		if p.Name != "" {
			t.Errorf("tail slot %d still holds %s", i, p.Name)
		}
	}
}

var secretCreated = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// secretTable renders secrets under the given columns, as the apiserver does
// with includeObject=Metadata.
func secretTable(cont string, columns []string, secrets ...corev1.Secret) *metav1.Table {
	t := &metav1.Table{Kind: "Table", APIVersion: "meta.k8s.io/v1", Continue: cont}
	for _, name := range columns {
		t.ColumnDefinitions = append(t.ColumnDefinitions, metav1.TableColumnDefinition{Name: name})
	}
	for i := range secrets {
		s := &secrets[i]
		all := map[string]any{"Name": s.Name, "Type": string(s.Type), "Data": len(s.Data), "Age": "5d"}
		var row metav1.TableRow
		for _, name := range columns {
			row.Cells = append(row.Cells, all[name])
		}
		row.Object = runtime.RawExtension{Object: &metav1.PartialObjectMetadata{
			Kind: "PartialObjectMetadata", APIVersion: "meta.k8s.io/v1", ObjectMeta: s.ObjectMeta,
		}}
		t.Rows = append(t.Rows, row)
	}
	return t
}

func testSecret(ns, name string, keys int) corev1.Secret {
	s := corev1.Secret{
		Kind: "Secret", APIVersion: "v1",
		Name: name, Namespace: ns, CreationTimestamp: metav1.NewTime(secretCreated),
		Annotations: map[string]string{corev1.LastAppliedConfigAnnotation: "copy of the data"},
		Type:        corev1.SecretTypeOpaque, Data: map[string][]byte{},
	}
	for i := range keys {
		s.Data["k"+strconv.Itoa(i)] = []byte("v")
	}
	return s
}

// secretServer answers Table requests with table and any other with full, the
// complete SecretList. fulls counts the latter.
func secretServer(t *testing.T, table http.HandlerFunc, full ...corev1.Secret) (c Clients, fulls func() int) {
	t.Helper()
	var (
		mu sync.Mutex
		n  int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Accept") == "application/json;as=Table;v=v1;g=meta.k8s.io" {
			if got := r.URL.Query().Get("includeObject"); got != "Metadata" {
				t.Errorf("includeObject = %q, want Metadata", got)
			}
			table(w, r)
			return
		}
		mu.Lock()
		n++
		mu.Unlock()
		writeJSON(t, w, &corev1.SecretList{Kind: "SecretList", APIVersion: "v1", Items: full})
	}))
	t.Cleanup(srv.Close)
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	return Clients{Interface: cs}, func() int { mu.Lock(); defer mu.Unlock(); return n }
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Error(err)
	}
}

// Rows come from the Table alone, across pages, whatever the column order.
func TestListSecretRowsFromTable(t *testing.T) {
	for _, columns := range [][]string{
		{"Name", "Type", "Data", "Age"},
		{"Data", "Age", "Labels", "Type", "Name"},
	} {
		c, fulls := secretServer(t, func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if got := q.Get("limit"); got != strconv.Itoa(ChunkSize) {
				t.Errorf("limit = %q, want ChunkSize", got)
			}
			if got := q.Get("fieldSelector"); got != "type=Opaque" {
				t.Errorf("fieldSelector = %q, want the caller's", got)
			}
			if q.Get("continue") == "" {
				writeJSON(t, w, secretTable("p2", columns, testSecret("a", "one", 3)))
				return
			}
			writeJSON(t, w, secretTable("", columns, testSecret("b", "two", 0)))
		})
		rows, err := ListSecretRows(t.Context(), c, Scope{}, metav1.ListOptions{FieldSelector: "type=Opaque"})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].Namespace != "a" || rows[0].Name != "one" || rows[0].Keys != 3 ||
			rows[1].Namespace != "b" || rows[1].Name != "two" || rows[1].Keys != 0 {
			t.Fatalf("%v: got %+v", columns, rows)
		}
		if r := rows[0]; r.Type != "Opaque" || !r.CreationTimestamp.Time.Equal(secretCreated) || r.Annotations != nil {
			t.Errorf("%v: got %+v, want type, creation time and no annotation", columns, r)
		}
		if n := fulls(); n != 0 {
			t.Errorf("%v: %d full lists, want none", columns, n)
		}
	}
}

// A multi-namespace scope asks for one Table per namespace.
func TestListSecretRowsFansOut(t *testing.T) {
	c, fulls := secretServer(t, func(w http.ResponseWriter, r *http.Request) {
		ns := "a"
		if r.URL.Path != "/api/v1/namespaces/a/secrets" {
			ns = "b"
		}
		writeJSON(t, w, secretTable("", []string{"Name", "Type", "Data"}, testSecret(ns, "in-"+ns, 1)))
	})
	rows, err := ListSecretRows(t.Context(), c, NamespaceSet("a", "b"), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Name != "in-a" || rows[1].Name != "in-b" || fulls() != 0 {
		t.Errorf("got %+v and %d full lists", rows, fulls())
	}
}

func TestListSecretRowsFallsBack(t *testing.T) {
	secret := testSecret("a", "one", 2)
	answer := func(v any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { writeJSON(t, w, v) }
	}
	columns := []string{"Name", "Type", "Data"}
	badCell := secretTable("", columns, secret)
	badCell.Rows[0].Cells[2] = "2"
	shortRow := secretTable("", columns, secret)
	shortRow.Rows[0].Cells = shortRow.Rows[0].Cells[:2]
	noObject := secretTable("", columns, secret)
	noObject.Rows[0].Object = runtime.RawExtension{}
	for name, table := range map[string]http.HandlerFunc{
		"not a table": answer(&corev1.SecretList{Kind: "SecretList", APIVersion: "v1", Items: []corev1.Secret{secret}}),
		"not json":    func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("k8s\x00")) },
		"not acceptable": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotAcceptable)
			writeJSON(t, w, &metav1.Status{Kind: "Status", APIVersion: "v1", Status: "Failure", Reason: metav1.StatusReasonNotAcceptable, Code: http.StatusNotAcceptable})
		},
		"no Type column": answer(secretTable("", []string{"Name", "Data"}, secret)),
		"no Data column": answer(secretTable("", []string{"Name", "Type"}, secret)),
		"bad cell":       answer(badCell),
		"short row":      answer(shortRow),
		"no object":      answer(noObject),
	} {
		t.Run(name, func(t *testing.T) {
			c, fulls := secretServer(t, table, secret)
			rows, err := ListSecretRows(t.Context(), c, Scope{}, metav1.ListOptions{})
			assertOneSecretRow(t, rows, err)
			if n := fulls(); n != 1 {
				t.Errorf("%d full lists, want 1", n)
			}
		})
	}
	t.Run("fake client", func(t *testing.T) {
		rows, err := ListSecretRows(t.Context(), Clients{Interface: fake.NewClientset(&secret)}, Scope{}, metav1.ListOptions{})
		assertOneSecretRow(t, rows, err)
	})
}

func assertOneSecretRow(t *testing.T, rows []SecretRow, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(rows, []string{"a/one"}, func(r SecretRow, want string) bool {
		return r.Namespace+"/"+r.Name == want && r.Type == "Opaque" && r.Keys == 2 && r.CreationTimestamp.Time.Equal(secretCreated)
	}) {
		t.Errorf("got %+v, want a/one, Opaque, 2 keys", rows)
	}
}

// An API error is the answer: it must not turn into a full List of payloads.
func TestListSecretRowsReturnsAPIError(t *testing.T) {
	c, fulls := secretServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		writeJSON(t, w, &metav1.Status{Kind: "Status", APIVersion: "v1", Status: "Failure", Message: "secrets is forbidden", Reason: metav1.StatusReasonForbidden, Code: http.StatusForbidden})
	})
	_, err := ListSecretRows(t.Context(), c, Scope{}, metav1.ListOptions{})
	if !apierrors.IsForbidden(err) || err.Error() != "secrets is forbidden" || fulls() != 0 {
		t.Errorf("err = %v with %d full lists, want the apiserver's Forbidden and none", err, fulls())
	}
}

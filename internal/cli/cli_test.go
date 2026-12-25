package cli

import (
	"bytes"
	"context"
	"flag"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

// namespaceObjs turns names into Namespace objects. Every dispatcher test needs
// them now: -n is validated against the cluster before the command runs, so a
// fake with no namespaces makes every scoped command fail.
func namespaceObjs(names ...string) []runtime.Object {
	objs := make([]runtime.Object, len(names))
	for i, n := range names {
		objs[i] = &corev1.Namespace{Name: n}
	}
	return objs
}

func testApp(out, errw *bytes.Buffer) App {
	return App{
		Info: BuildInfo{Version: "test", Commit: "abc", Date: "today"},
		NewClient: func(kube.Flags) (kube.Clients, error) {
			return kube.Clients{Interface: fake.NewClientset(namespaceObjs("current-ns")...)}, nil
		},
		Namespace: func(kube.Flags) (string, error) { return "current-ns", nil },
		Out:       out,
		Err:       errw,
	}
}

// listedNamespace returns the namespace of the first pods "list" action the
// fake clientset recorded, or "<none>" if no such action happened.
func listedNamespace(c *fake.Clientset) string {
	for _, action := range c.Actions() {
		if action.GetVerb() == "list" && action.GetResource().Resource == "pods" {
			return action.GetNamespace()
		}
	}
	return "<none>"
}

func TestRunNoArgs(t *testing.T) {
	var out, errw bytes.Buffer
	if code := testApp(&out, &errw).Run(nil); code != 1 {
		t.Fatalf("want exit 1, got %d", code)
	}
	if !strings.Contains(errw.String(), "Usage:") {
		t.Fatalf("want usage, got %q", errw.String())
	}
}

func TestRunUnknown(t *testing.T) {
	var out, errw bytes.Buffer
	if code := testApp(&out, &errw).Run([]string{"bogus"}); code != 1 {
		t.Fatalf("want exit 1, got %d", code)
	}
	if !strings.Contains(errw.String(), "unknown subcommand") {
		t.Fatalf("want unknown subcommand, got %q", errw.String())
	}
}

func TestRunVersion(t *testing.T) {
	var out, errw bytes.Buffer
	if code := testApp(&out, &errw).Run([]string{"--version"}); code != 0 {
		t.Fatalf("want exit 0, got %d", code)
	}
	if !strings.Contains(out.String(), "test") {
		t.Fatalf("want version, got %q", out.String())
	}
}

func TestRunHelpListsAllCommands(t *testing.T) {
	var out, errw bytes.Buffer
	testApp(&out, &errw).Run([]string{"--help"})
	for _, c := range commands {
		if !strings.Contains(out.String(), c.Name) {
			t.Fatalf("help missing %q", c.Name)
		}
	}
}

func TestRunOnNodeMissingArg(t *testing.T) {
	var out, errw bytes.Buffer
	if code := testApp(&out, &errw).Run([]string{"on-node"}); code != 1 {
		t.Fatalf("want exit 1, got %d", code)
	}
	if !strings.Contains(errw.String(), "requires a node") {
		t.Fatalf("want node-required error, got %q", errw.String())
	}
}

func TestRunDispatchesNodes(t *testing.T) {
	var out, errw bytes.Buffer
	if code := testApp(&out, &errw).Run([]string{"nodes"}); code != 0 {
		t.Fatalf("want exit 0, got %d (err=%q)", code, errw.String())
	}
	if !strings.Contains(out.String(), "NODEPOOL") {
		t.Fatalf("want nodes header, got %q", out.String())
	}
}

// reqlimApp builds an App whose injected client and namespace resolver are
// observable: it records resolver calls and exposes the fake clientset.
func reqlimApp(out, errw *bytes.Buffer, resolved string) (App, *fake.Clientset, *bool) {
	c := fake.NewClientset(namespaceObjs(resolved, "custom")...)
	called := false
	return App{
		Info:      BuildInfo{Version: "test"},
		NewClient: func(kube.Flags) (kube.Clients, error) { return kube.Clients{Interface: c}, nil },
		Namespace: func(kube.Flags) (string, error) { called = true; return resolved, nil },
		Out:       out,
		Err:       errw,
	}, c, &called
}

func TestRunReqlimDefaultsToCurrentNamespace(t *testing.T) {
	var out, errw bytes.Buffer
	app, c, called := reqlimApp(&out, &errw, "team-a")
	if code := app.Run([]string{"reqlim"}); code != 0 {
		t.Fatalf("want exit 0, got %d (err=%q)", code, errw.String())
	}
	if !*called {
		t.Fatal("resolver should be called when neither -n nor -A is set")
	}
	if got := listedNamespace(c); got != "team-a" {
		t.Fatalf("want list scoped to current namespace team-a, got %q", got)
	}
}

func TestRunReqlimAllNamespaces(t *testing.T) {
	var out, errw bytes.Buffer
	app, c, called := reqlimApp(&out, &errw, "team-a")
	if code := app.Run([]string{"reqlim", "-A"}); code != 0 {
		t.Fatalf("want exit 0, got %d (err=%q)", code, errw.String())
	}
	if *called {
		t.Fatal("resolver must not be called when -A is set")
	}
	if got := listedNamespace(c); got != "" {
		t.Fatalf("want list across all namespaces (empty), got %q", got)
	}
}

func TestRunReqlimExplicitNamespace(t *testing.T) {
	var out, errw bytes.Buffer
	app, c, called := reqlimApp(&out, &errw, "team-a")
	if code := app.Run([]string{"reqlim", "-n", "custom"}); code != 0 {
		t.Fatalf("want exit 0, got %d (err=%q)", code, errw.String())
	}
	if *called {
		t.Fatal("resolver must not be called when -n is set")
	}
	if got := listedNamespace(c); got != "custom" {
		t.Fatalf("want list scoped to custom, got %q", got)
	}
}

func TestRunPodCommandStaysClusterWide(t *testing.T) {
	// image-count has no CurrentNSDefault: it must keep listing all namespaces.
	var out, errw bytes.Buffer
	app, c, called := reqlimApp(&out, &errw, "team-a")
	if code := app.Run([]string{"image-count"}); code != 0 {
		t.Fatalf("want exit 0, got %d (err=%q)", code, errw.String())
	}
	if *called {
		t.Fatal("resolver must not be called for non-CurrentNSDefault commands")
	}
	if got := listedNamespace(c); got != "" {
		t.Fatalf("want image-count across all namespaces (empty), got %q", got)
	}
}

// TestSortColumnsMatchHeaders guards against a declared --sort column drifting
// from a command's actual table headers.
func TestSortColumnsMatchHeaders(t *testing.T) {
	for _, c := range commands {
		if len(c.SortColumns) == 0 || c.Name == "autoscaler" {
			// autoscaler needs a status ConfigMap and prints a summary line
			// before its table: see TestAutoscalerSortColumnsMatchHeaders.
			continue
		}
		// The positional arg is a node name for the commands that take one, and
		// node-ips errors out when it names nothing, so back it with a node.
		objs := []runtime.Object{&corev1.Node{Name: "dummy"}}
		// --by-owner renames the pod column to WORKLOAD and netpol has another
		// table for a single namespace, so the declared set only fully appears
		// across modes; a column has to be a header in at least one of them.
		got := map[string]bool{}
		for _, flags := range []kube.Flags{{}, {ByOwner: true}, {Namespace: "default"}} {
			if flags.ByOwner && !c.ByOwner {
				continue
			}
			var buf bytes.Buffer
			if err := c.Run(context.Background(), kube.Clients{Interface: fake.NewClientset(objs...)}, flags, []string{"dummy"}, &buf); err != nil {
				t.Fatalf("%s: run failed: %v", c.Name, err)
			}
			header, _, _ := strings.Cut(buf.String(), "\n")
			for h := range strings.FieldsSeq(strings.ToLower(header)) {
				got[h] = true
			}
		}
		for _, col := range c.SortColumns {
			if !got[col] {
				t.Errorf("%s: sort column %q is not a header in any mode (%v)", c.Name, col, got)
			}
		}
	}
}

// TestNameColumnsMatchHeaders guards the positional name filter: a declared
// column absent from the header would make the filter a silent no-op. Every
// mode has to carry at least one of them, and each one some mode.
func TestNameColumnsMatchHeaders(t *testing.T) {
	for _, c := range commands {
		if len(c.NameColumns) == 0 || c.Name == "autoscaler" {
			continue // autoscaler: see TestAutoscalerSortColumnsMatchHeaders
		}
		if c.OwnArgs > 0 {
			t.Errorf("%s: sets both NameColumns and OwnArgs", c.Name)
		}
		seen := map[string]bool{}
		for _, byOwner := range []bool{false, true} {
			if byOwner && !c.ByOwner {
				continue
			}
			var buf bytes.Buffer
			if err := c.Run(context.Background(), kube.Clients{Interface: fake.NewClientset()}, kube.Flags{ByOwner: byOwner}, nil, &buf); err != nil {
				t.Fatalf("%s: run failed: %v", c.Name, err)
			}
			header, _, _ := strings.Cut(buf.String(), "\n")
			got := map[string]bool{}
			for h := range strings.FieldsSeq(strings.ToLower(header)) {
				got[h], seen[h] = true, true
			}
			if !slices.ContainsFunc(c.NameColumns, func(col string) bool { return got[col] }) {
				t.Errorf("%s (by-owner=%v): none of %q is a header (%q)", c.Name, byOwner, c.NameColumns, header)
			}
		}
		for _, col := range c.NameColumns {
			if !seen[col] {
				t.Errorf("%s: name column %q is not a header in any mode", c.Name, col)
			}
		}
	}
}

func TestNameFilter(t *testing.T) {
	pdb := func(name string) runtime.Object {
		return &policyv1.PodDisruptionBudget{Name: name, Namespace: "current-ns"}
	}
	tests := []struct {
		name    string
		args    []string
		want    []string
		notWant []string
	}{
		{"exact", []string{"pdb", "kafka"}, []string{"kafka "}, []string{"kafka-exporter", "api"}},
		{"glob", []string{"pdb", "kafka*"}, []string{"kafka ", "kafka-exporter"}, []string{"api"}},
		{"flag after the name", []string{"pdb", "api", "--sort", "name"}, []string{"api"}, []string{"kafka"}},
		{"no name lists all", []string{"pdb"}, []string{"kafka ", "kafka-exporter", "api"}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errw bytes.Buffer
			app := testApp(&out, &errw)
			app.NewClient = func(kube.Flags) (kube.Clients, error) {
				objs := append(namespaceObjs("current-ns"), pdb("kafka"), pdb("kafka-exporter"), pdb("api"))
				return kube.Clients{Interface: fake.NewClientset(objs...)}, nil
			}
			if code := app.Run(tc.args); code != 0 {
				t.Fatalf("exit %d: %s", code, errw.String())
			}
			for _, w := range tc.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("missing %q:\n%s", w, out.String())
				}
			}
			for _, w := range tc.notWant {
				if strings.Contains(out.String(), w) {
					t.Errorf("unexpected %q:\n%s", w, out.String())
				}
			}
		})
	}
}

func TestNameRejections(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"command without a name column", []string{"netpol", "web"}, `netpol does not take a name (got "web")`},
		{"malformed glob", []string{"pdb", "kafka["}, `invalid name pattern "kafka["`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errw bytes.Buffer
			if code := testApp(&out, &errw).Run(tc.args); code != 1 {
				t.Fatalf("want exit 1, got %d (stderr %q)", code, errw.String())
			}
			if !strings.Contains(errw.String(), tc.want) {
				t.Fatalf("stderr %q, want it to contain %q", errw.String(), tc.want)
			}
		})
	}
}

// assertSortColumnsInHeader checks every declared sort column appears as a
// whitespace-separated token in the (case-insensitive) header line.
func assertSortColumnsInHeader(t *testing.T, name string, cols []string, header string) {
	t.Helper()
	got := map[string]bool{}
	for h := range strings.FieldsSeq(strings.ToLower(header)) {
		got[h] = true
	}
	for _, col := range cols {
		if !got[col] {
			t.Errorf("%s: sort column %q not a header (%q)", name, col, header)
		}
	}
}

func autoscalerStatusCM(status string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		Name: "cluster-autoscaler-status", Namespace: "kube-system",
		Data: map[string]string{"status": status},
	}
}

// TestAutoscalerSortColumnsMatchHeaders is the autoscaler-specific counterpart
// to TestSortColumnsMatchHeaders: it backs the command with a status ConfigMap
// and locates the table header beneath the cluster-wide summary.
func TestAutoscalerSortColumnsMatchHeaders(t *testing.T) {
	cmd, ok := lookup("autoscaler")
	if !ok {
		t.Fatal("autoscaler command not found")
	}
	const status = `autoscalerStatus: Running
nodeGroups:
  - name: grp-a
    health:
      status: Healthy
      cloudProviderTarget: 1
      minSize: 0
      maxSize: 3
`
	var buf bytes.Buffer
	if err := cmd.Run(context.Background(), kube.Clients{Interface: fake.NewClientset(autoscalerStatusCM(status))}, kube.Flags{}, nil, &buf); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	var header string
	for line := range strings.SplitSeq(buf.String(), "\n") {
		if strings.HasPrefix(line, "NODEGROUP") {
			header = line
			break
		}
	}
	if header == "" {
		t.Fatalf("no nodegroup table header in output:\n%s", buf.String())
	}
	assertSortColumnsInHeader(t, "autoscaler", cmd.SortColumns, header)
	assertSortColumnsInHeader(t, "autoscaler names", cmd.NameColumns, header)
}

func TestRunRejectsInvalidSort(t *testing.T) {
	var out, errw bytes.Buffer
	if code := testApp(&out, &errw).Run([]string{"zones", "--sort", "bogus"}); code != 1 {
		t.Fatalf("want exit 1, got %d", code)
	}
	if !strings.Contains(errw.String(), "invalid --sort") {
		t.Fatalf("want invalid --sort error, got %q", errw.String())
	}
}

func TestRunRejectsSortOnNonSortable(t *testing.T) {
	var out, errw bytes.Buffer
	// secret declares no SortColumns, so --sort is an unknown flag.
	if code := testApp(&out, &errw).Run([]string{"secret", "--sort", "name"}); code != 1 {
		t.Fatalf("want exit 1, got %d", code)
	}
}

func TestRunRejectsInvalidColor(t *testing.T) {
	var out, errw bytes.Buffer
	if code := testApp(&out, &errw).Run([]string{"nodes", "--color", "bogus"}); code != 1 {
		t.Fatalf("want exit 1, got %d", code)
	}
	if !strings.Contains(errw.String(), "invalid --color") {
		t.Fatalf("want invalid --color error, got %q", errw.String())
	}
}

func TestRunAcceptsColorNever(t *testing.T) {
	var out, errw bytes.Buffer
	if code := testApp(&out, &errw).Run([]string{"nodes", "--color", "never"}); code != 0 {
		t.Fatalf("want exit 0, got %d (err=%q)", code, errw.String())
	}
	if strings.Contains(out.String(), "\x1b[") {
		t.Fatalf("want no ANSI with --color never, got %q", out.String())
	}
}

func TestRunAcceptsSingularAlias(t *testing.T) {
	var out, errw bytes.Buffer
	// "image" (singular) must resolve to the "images" command.
	if code := testApp(&out, &errw).Run([]string{"image"}); code != 0 {
		t.Fatalf("want exit 0, got %d (err=%q)", code, errw.String())
	}
	if !strings.Contains(out.String(), "PODNAME") {
		t.Fatalf("want images header from singular alias, got %q", out.String())
	}
}

// TestCurrentNSDefaultFlags locks in which commands scope to the current
// kubeconfig namespace by default (vs. all namespaces).
func TestCurrentNSDefaultFlags(t *testing.T) {
	want := map[string]bool{
		"certs":         true,
		"reqlim":        true,
		"svc-fqdn":      true,
		"svc-backends":  true,
		"ingress":       true,
		"secret":        true,
		"pvc":           true,
		"pvc-unused":    true,
		"pvc-resize":    true,
		"images":        true,
		"restarts":      true,
		"no-limits":     true,
		"no-requests":   true,
		"privileged":    true,
		"pdb":           true,
		"pending":       true,
		"hpa":           true,
		"spread":        true,
		"probes":        true,
		"rollouts":      true,
		"qos":           true,
		"unused-config": true,
	}
	for _, c := range commands {
		if got := c.CurrentNSDefault; got != want[c.Name] {
			t.Errorf("%s: CurrentNSDefault = %v, want %v", c.Name, got, want[c.Name])
		}
	}
}

// TestRequestTimeoutReachesClient checks the flag is wired through to the client
// builder: the timeout only protects anything if kube.NewClients sees it.
func TestRequestTimeoutReachesClient(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want time.Duration
	}{
		{"default applies", []string{"nodes"}, kube.DefaultRequestTimeout},
		{"explicit value", []string{"nodes", "--request-timeout", "5s"}, 5 * time.Second},
		{"zero disables", []string{"nodes", "--request-timeout", "0"}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got time.Duration
			var out, errw bytes.Buffer
			app := testApp(&out, &errw)
			app.NewClient = func(f kube.Flags) (kube.Clients, error) {
				got = f.RequestTimeout
				return kube.Clients{Interface: fake.NewClientset()}, nil
			}
			if code := app.Run(tc.args); code != 0 {
				t.Fatalf("exit %d: %s", code, errw.String())
			}
			if got != tc.want {
				t.Fatalf("RequestTimeout = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestRequestTimeoutRejectsGarbage keeps the flag from silently falling back to
// the default when the value is unparseable.
func TestRequestTimeoutRejectsGarbage(t *testing.T) {
	var out, errw bytes.Buffer
	if code := testApp(&out, &errw).Run([]string{"nodes", "--request-timeout", "soon"}); code != 1 {
		t.Fatalf("want exit 1 for an invalid duration, got %d", code)
	}
}

// TestRequestTimeoutInHelp guards that the flag is listed, since globalFlags
// drives both registration and the help text.
func TestRequestTimeoutInHelp(t *testing.T) {
	var out, errw bytes.Buffer
	testApp(&out, &errw).Run([]string{"--help"})
	if !strings.Contains(out.String(), "--request-timeout") {
		t.Fatalf("--request-timeout missing from help:\n%s", out.String())
	}
}

// TestCanceledContextExits130 pins the interrupt path: a command that stops
// because the user hit Ctrl-C is not a failure, and should report the
// conventional SIGINT exit code rather than a generic error.
func TestCanceledContextExits130(t *testing.T) {
	var out, errw bytes.Buffer
	app := testApp(&out, &errw)
	app.NewClient = func(kube.Flags) (kube.Clients, error) {
		c := fake.NewClientset()
		c.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			// Stand in for the signal arriving mid-request.
			return true, nil, context.Canceled
		})
		return kube.Clients{Interface: c}, nil
	}
	code := app.Run([]string{"nodes"})
	if code != 130 {
		t.Fatalf("want exit 130 on cancellation, got %d (stderr: %s)", code, errw.String())
	}
	if !strings.Contains(errw.String(), "canceled") {
		t.Fatalf("want a 'canceled' notice, got %q", errw.String())
	}
}

// TestTimeoutErrorNamesTheFlag guards that hitting the default bound produces an
// actionable message: a default timeout with an opaque error would be a trap.
func TestTimeoutErrorNamesTheFlag(t *testing.T) {
	var out, errw bytes.Buffer
	app := testApp(&out, &errw)
	app.NewClient = func(kube.Flags) (kube.Clients, error) {
		c := fake.NewClientset()
		c.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, context.DeadlineExceeded
		})
		return kube.Clients{Interface: c}, nil
	}
	if code := app.Run([]string{"nodes", "--request-timeout", "3s"}); code != 1 {
		t.Fatalf("want exit 1 on timeout, got %d", code)
	}
	for _, want := range []string{"timed out after 3s", "--request-timeout"} {
		if !strings.Contains(errw.String(), want) {
			t.Fatalf("want %q in stderr, got %q", want, errw.String())
		}
	}
}

// TestWatchFlags locks the set of commands that offer -w/--watch: views whose
// answer changes while you look at them. Update this map deliberately.
func TestWatchFlags(t *testing.T) {
	want := map[string]bool{
		"pending":         true,
		"restarts":        true,
		"rollouts":        true,
		"terminating":     true,
		"autoscaler":      true,
		"node-conditions": true,
		"svc-backends":    true,
		"max-pods":        true,
		"pvc-resize":      true,
	}
	for _, c := range commands {
		if got := c.Watch; got != want[c.Name] {
			t.Errorf("%s: Watch = %v, want %v", c.Name, got, want[c.Name])
		}
	}
}

func TestWatchRejections(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		// A static inventory has nothing to redraw, and the message has to name
		// the command rather than leave the flag package to say "not defined".
		{"unsupported command", []string{"nodes", "--watch"}, "nodes does not support --watch"},
		{"unsupported short flag", []string{"nodes", "-w"}, "nodes does not support --watch"},
		{"interval floor", []string{"pending", "-w", "--interval", "500ms"}, "--interval 500ms is below the 1s minimum"},
		// A bytes.Buffer is not a TTY, so this also covers the piped case.
		{"needs a tty", []string{"pending", "--watch"}, "--watch needs a terminal"},
		// A flag after a positional must still be parsed, not taken for a name.
		{"flag after a name", []string{"rollouts", "web", "--watch"}, "--watch needs a terminal"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errw bytes.Buffer
			if code := testApp(&out, &errw).Run(tc.args); code != 1 {
				t.Fatalf("want exit 1, got %d (stderr %q)", code, errw.String())
			}
			if !strings.Contains(errw.String(), tc.want) {
				t.Fatalf("stderr %q, want it to contain %q", errw.String(), tc.want)
			}
		})
	}
}

func TestParseInterspersed(t *testing.T) {
	tests := []struct {
		args     []string
		wantPos  []string
		wantSort string
	}{
		{[]string{"web", "--sort", "name"}, []string{"web"}, "name"},
		{[]string{"--sort", "name", "web", "api"}, []string{"web", "api"}, "name"},
		{[]string{"web", "--sort=name", "api"}, []string{"web", "api"}, "name"},
		{[]string{"web", "--", "--sort", "name"}, []string{"web", "--sort", "name"}, ""},
		{nil, nil, ""},
	}
	for _, tc := range tests {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		var sort string
		fs.StringVar(&sort, "sort", "", "")
		pos, err := parseInterspersed(fs, tc.args)
		if err != nil {
			t.Fatalf("%q: %v", tc.args, err)
		}
		if !slices.Equal(pos, tc.wantPos) || sort != tc.wantSort {
			t.Errorf("%q: pos %q sort %q, want %q %q", tc.args, pos, sort, tc.wantPos, tc.wantSort)
		}
	}
}

func TestWantsWatch(t *testing.T) {
	for _, a := range []string{"-w", "--watch", "-watch", "--watch=true", "-w=false"} {
		if !wantsWatch([]string{"-A", a}) {
			t.Errorf("wantsWatch(%q) = false, want true", a)
		}
	}
	for _, a := range []string{"-A", "--sort=name", "--wait", "worker-1"} {
		if wantsWatch([]string{a}) {
			t.Errorf("wantsWatch(%q) = true, want false", a)
		}
	}
}

// listedNamespaces returns every namespace a pods "list" was scoped to, in
// order, so a fanned-out glob can be told from a single cluster-wide list.
func listedNamespaces(c *fake.Clientset) []string {
	var out []string
	for _, action := range c.Actions() {
		if action.GetVerb() == "list" && action.GetResource().Resource == "pods" {
			out = append(out, action.GetNamespace())
		}
	}
	return out
}

func TestRunNamespaceGlobFansOut(t *testing.T) {
	var out, errw bytes.Buffer
	c := fake.NewClientset(namespaceObjs("be-znof", "be-alpha", "fe-web")...)
	app := App{
		Info:      BuildInfo{Version: "test"},
		NewClient: func(kube.Flags) (kube.Clients, error) { return kube.Clients{Interface: c}, nil },
		Namespace: func(kube.Flags) (string, error) { return "current-ns", nil },
		Out:       &out,
		Err:       &errw,
	}
	if code := app.Run([]string{"reqlim", "-n", "be-*"}); code != 0 {
		t.Fatalf("want exit 0, got %d (err=%q)", code, errw.String())
	}
	got := listedNamespaces(c)
	want := []string{"be-alpha", "be-znof"}
	if len(got) != 2 || !slices.Equal(slices.Sorted(slices.Values(got)), want) {
		t.Fatalf("want one list per matched namespace %v, got %v", want, got)
	}
}

// TestRunRejectsUnknownNamespace: the old behaviour printed an empty table, so
// a typo was indistinguishable from a clean namespace.
func TestRunRejectsUnknownNamespace(t *testing.T) {
	var out, errw bytes.Buffer
	if code := testApp(&out, &errw).Run([]string{"reqlim", "-n", "be-znof"}); code != 1 {
		t.Fatalf("want exit 1, got %d", code)
	}
	if !strings.Contains(errw.String(), `namespace "be-znof" not found`) {
		t.Fatalf("want a not-found error, got %q", errw.String())
	}
	if out.String() != "" {
		t.Fatalf("want no table on a bad namespace, got %q", out.String())
	}
}

func TestRunRejectsGlobMatchingNothing(t *testing.T) {
	var out, errw bytes.Buffer
	if code := testApp(&out, &errw).Run([]string{"reqlim", "-n", "be-*"}); code != 1 {
		t.Fatalf("want exit 1, got %d", code)
	}
	if !strings.Contains(errw.String(), `no namespace matches "be-*"`) {
		t.Fatalf("want a no-match error, got %q", errw.String())
	}
}

// TestRunSkipsNamespaceResolutionForClusterCommands: -n means nothing to a node
// view, so it must not cost a request, and must not fail a run that was always
// going to be correct.
func TestRunSkipsNamespaceResolutionForClusterCommands(t *testing.T) {
	var out, errw bytes.Buffer
	c := fake.NewClientset()
	app := App{
		Info:      BuildInfo{Version: "test"},
		NewClient: func(kube.Flags) (kube.Clients, error) { return kube.Clients{Interface: c}, nil },
		Namespace: func(kube.Flags) (string, error) { return "current-ns", nil },
		Out:       &out,
		Err:       &errw,
	}
	if code := app.Run([]string{"nodes", "-n", "does-not-exist"}); code != 0 {
		t.Fatalf("want exit 0, got %d (err=%q)", code, errw.String())
	}
	for _, a := range c.Actions() {
		if a.GetResource().Resource == "namespaces" {
			t.Fatalf("a cluster-scoped command must not touch namespaces, got %v", c.Actions())
		}
	}
}

// TestIgnoresNamespaceFlags locks in which commands read only cluster-scoped
// objects and therefore skip -n resolution. Every other command is validated
// against the cluster, so moving one here silently drops that check.
func TestIgnoresNamespaceFlags(t *testing.T) {
	want := map[string]bool{
		"nodes": true, "taints": true, "capacity": true, "zones": true,
		"node-ips": true, "max-pods": true, "node-conditions": true, "autoscaler": true,
		"pv-orphan": true,
	}
	for _, c := range commands {
		if c.IgnoresNamespace != want[c.Name] {
			t.Errorf("%s: IgnoresNamespace = %v, want %v", c.Name, c.IgnoresNamespace, want[c.Name])
		}
	}
}

// TestByOwnerFlags locks in which commands accept --by-owner: only views whose
// rows are pod spec. A view of runtime state would hide the one pod that
// differs, which is the pod the user is looking for.
func TestByOwnerFlags(t *testing.T) {
	want := map[string]bool{
		"reqlim": true, "no-limits": true, "no-requests": true,
		"images": true, "probes": true, "qos": true,
	}
	for _, c := range commands {
		if c.ByOwner != want[c.Name] {
			t.Errorf("%s: ByOwner = %v, want %v", c.Name, c.ByOwner, want[c.Name])
		}
	}
}

func TestRunRejectsByOwnerOnUnsupportedCommand(t *testing.T) {
	var out, errw bytes.Buffer
	if code := testApp(&out, &errw).Run([]string{"nodes", "--by-owner"}); code != 1 {
		t.Fatalf("want exit 1, got %d", code)
	}
}

func TestOwnArgsRejectsExtras(t *testing.T) {
	for _, args := range [][]string{
		{"on-node", "a", "b"}, {"node-ips", "a", "b"}, {"certs", "a", "b"}, {"secret", "a", "k", "x"},
	} {
		var out, errw bytes.Buffer
		if code := testApp(&out, &errw).Run(args); code != 1 || !strings.Contains(errw.String(), "at most") {
			t.Errorf("%v: code %d, stderr %q", args, code, errw.String())
		}
	}
}

func TestCommandHelp(t *testing.T) {
	var out, errw bytes.Buffer
	if code := testApp(&out, &errw).Run([]string{"nodes", "--help"}); code != 0 || errw.Len() > 0 || !strings.Contains(out.String(), "-sort") {
		t.Errorf("--help: code %d, stdout %q, stderr %q", code, out.String(), errw.String())
	}
	out.Reset()
	if code := testApp(&out, &errw).Run([]string{"nodes", "--nope"}); code != 1 || out.Len() > 0 || errw.Len() == 0 {
		t.Errorf("bad flag: code %d, stdout %q, stderr %q", code, out.String(), errw.String())
	}
}

func TestFailEscapesMessage(t *testing.T) {
	var out, errw bytes.Buffer
	testApp(&out, &errw).fail("%v", "denied\nby \x1b[2Jhook")
	if got, want := errw.String(), "error: denied\nby "+`\x1b[2Jhook`+"\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

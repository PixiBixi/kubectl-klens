package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

func completeOut(t *testing.T, args ...string) string {
	t.Helper()
	var out, errw bytes.Buffer
	app := testApp(&out, &errw)
	full := append([]string{"__complete"}, args...)
	if code := app.Run(full); code != 0 {
		t.Fatalf("complete exit = %d, want 0 (err=%q)", code, errw.String())
	}
	return out.String()
}

func TestCompleteSubcommands(t *testing.T) {
	out := completeOut(t, "")
	for _, want := range []string{"nodes", "pvc", "secret"} {
		if !strings.Contains(out, want) {
			t.Errorf("completion missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, ":4") {
		t.Errorf("missing directive line:\n%s", out)
	}
	if strings.Contains(out, "--kubeconfig") {
		t.Errorf("should not offer flags when completing a subcommand:\n%s", out)
	}
}

func TestCompleteSubcommandPrefix(t *testing.T) {
	out := completeOut(t, "no")
	if !strings.Contains(out, "nodes") {
		t.Errorf("want nodes:\n%s", out)
	}
	if strings.Contains(out, "pvc") {
		t.Errorf("pvc should be filtered out by prefix 'no':\n%s", out)
	}
}

func TestCompleteFlags(t *testing.T) {
	out := completeOut(t, "nodes", "-")
	for _, want := range []string{"--kubeconfig", "-n", "-A"} {
		if !strings.Contains(out, want) {
			t.Errorf("flag completion missing %q:\n%s", want, out)
		}
	}
}

func TestCompleteLongFlagPrefix(t *testing.T) {
	out := completeOut(t, "nodes", "--name")
	if !strings.Contains(out, "--namespace") {
		t.Errorf("want --namespace:\n%s", out)
	}
}

func TestCompleteOffersSortForSortableCommands(t *testing.T) {
	for _, name := range []string{"image-count", "nodes", "zones", "autoscaler"} {
		if out := completeOut(t, name, "-"); !strings.Contains(out, "--sort") {
			t.Errorf("want --sort offered for %s:\n%s", name, out)
		}
	}
	// Commands without sort columns must not offer --sort.
	if out := completeOut(t, "secret", "-"); strings.Contains(out, "--sort") {
		t.Errorf("--sort must not be offered for secret:\n%s", out)
	}
}

func TestCompleteSortColumns(t *testing.T) {
	out := completeOut(t, "image-count", "--sort", "")
	for _, want := range []string{"count", "registry", "image", "tag"} {
		if !strings.Contains(out, want) {
			t.Errorf("sort-column completion missing %q:\n%s", want, out)
		}
	}
}

func TestCompleteOffersColorFlag(t *testing.T) {
	out := completeOut(t, "nodes", "--col")
	if !strings.Contains(out, "--color") {
		t.Errorf("want --color offered:\n%s", out)
	}
}

func TestCompleteColorValues(t *testing.T) {
	out := completeOut(t, "nodes", "--color", "")
	for _, want := range []string{"auto", "always", "never"} {
		if !strings.Contains(out, want) {
			t.Errorf("color-value completion missing %q:\n%s", want, out)
		}
	}
}

func TestCompleteAfterSubcommandNoNames(t *testing.T) {
	out := completeOut(t, "secret", "")
	if strings.Contains(out, "nodes") {
		t.Errorf("should not offer subcommand names after a subcommand:\n%s", out)
	}
}

func TestCompleteOffersCompletion(t *testing.T) {
	out := completeOut(t, "comp")
	if !strings.Contains(out, "completion") {
		t.Errorf("want completion in candidates:\n%s", out)
	}
}

func TestCompleteCompletionInstall(t *testing.T) {
	out := completeOut(t, "completion", "")
	if !strings.Contains(out, "install") {
		t.Errorf("want install candidate:\n%s", out)
	}
}

func TestCompletionInstallWritesShim(t *testing.T) {
	dir := t.TempDir()
	var out, errw bytes.Buffer
	app := testApp(&out, &errw)
	if code := app.Run([]string{"completion", "install", "--dir", dir}); code != 0 {
		t.Fatalf("exit = %d, want 0 (err=%q)", code, errw.String())
	}
	path := filepath.Join(dir, "kubectl_complete-klens")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("shim not written: %v", err)
	}
	if fi.Mode().Perm()&0o100 == 0 {
		t.Errorf("shim is not executable: %v", fi.Mode())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `exec kubectl-klens __complete "$@"`) {
		t.Errorf("unexpected shim content:\n%s", b)
	}
}

func TestCompletionInstallRequiresInstallArg(t *testing.T) {
	var out, errw bytes.Buffer
	app := testApp(&out, &errw)
	if code := app.Run([]string{"completion"}); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(errw.String(), "completion install") {
		t.Errorf("want usage hint, got %q", errw.String())
	}
}

func TestCompletionOffersWatchOnlyWhereRegistered(t *testing.T) {
	got := App{}.completions([]string{"pending"}, "-")
	for _, want := range []string{"-w", "--watch", "--interval"} {
		if !slices.Contains(got, want) {
			t.Errorf("pending completion missing %q: %v", want, got)
		}
	}
	got = App{}.completions([]string{"nodes"}, "-")
	for _, unwanted := range []string{"-w", "--watch", "--interval"} {
		if slices.Contains(got, unwanted) {
			t.Errorf("nodes completion offers %q, which it does not accept: %v", unwanted, got)
		}
	}
}

func TestCompleteNamespaces(t *testing.T) {
	c := fake.NewClientset(
		&corev1.Namespace{Name: "be-znof"},
		&corev1.Namespace{Name: "be-alpha"},
		&corev1.Namespace{Name: "fe-web"},
	)
	app := App{NewClient: func(kube.Flags) (kube.Clients, error) { return kube.Clients{Interface: c}, nil }}
	for _, flag := range []string{"-n", "--namespace"} {
		got := app.completions([]string{"reqlim", flag}, "be-")
		want := []string{"be-alpha", "be-znof"}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", flag, got, want)
		}
	}
}

// TestCompleteNamespacesHonorsClusterFlags: the namespaces offered must come
// from the cluster the user already pointed at, in either flag spelling.
func TestCompleteNamespacesHonorsClusterFlags(t *testing.T) {
	var got kube.Flags
	app := App{NewClient: func(f kube.Flags) (kube.Clients, error) {
		got = f
		return kube.Clients{}, errors.New("stop")
	}}
	for _, prior := range [][]string{
		{"reqlim", "--context", "prod", "--kubeconfig", "/k", "-n"},
		{"reqlim", "--context=prod", "--kubeconfig=/k", "-n"},
	} {
		got = kube.Flags{}
		app.completions(prior, "")
		if got.Context != "prod" || got.Kubeconfig != "/k" {
			t.Errorf("%v: client built with context %q kubeconfig %q, want prod and /k", prior, got.Context, got.Kubeconfig)
		}
	}
}

// TestCompleteNamespacesStaysSilentOnFailure: completion writes to the shell's
// stdout, so an unreachable cluster has to yield nothing rather than an error
// the shell would paste into the command line.
func TestCompleteNamespacesStaysSilentOnFailure(t *testing.T) {
	app := App{NewClient: func(kube.Flags) (kube.Clients, error) { return kube.Clients{}, errors.New("no kubeconfig") }}
	if got := app.completions([]string{"reqlim", "-n"}, ""); got != nil {
		t.Fatalf("want no candidates when the client cannot be built, got %v", got)
	}
	if got := (App{}).completions([]string{"reqlim", "-n"}, ""); got != nil {
		t.Fatalf("want no candidates with no client factory, got %v", got)
	}
}

func TestCompleteOffersByOwnerOnlyWhereSupported(t *testing.T) {
	if got := (App{}).completions([]string{"reqlim"}, "--by"); !slices.Contains(got, "--by-owner") {
		t.Fatalf("want --by-owner offered for reqlim, got %v", got)
	}
	if got := (App{}).completions([]string{"nodes"}, "--by"); slices.Contains(got, "--by-owner") {
		t.Fatalf("--by-owner must not be offered for nodes, got %v", got)
	}
}

// TestChosenCommandSkipsFlagValues: a namespace or context can be named like a
// command, and the value of a flag is never the command.
func TestChosenCommandSkipsFlagValues(t *testing.T) {
	for _, tc := range []struct {
		prior []string
		want  string // "" for none
	}{
		{[]string{"-n", "secret"}, ""},
		{[]string{"-n", "secret", "pvc"}, "pvc"},
		{[]string{"--namespace", "ingress", "pods-per-node"}, "pods-per-node"},
		{[]string{"-namespace", "ingress", "pvc"}, "pvc"},
		{[]string{"--context", "nodes", "--kubeconfig", "certs", "pvc"}, "pvc"},
		{[]string{"--request-timeout", "nodes", "pvc"}, "pvc"},
		{[]string{"--sort", "image", "pvc"}, "pvc"},
		{[]string{"--namespace=ingress", "pvc"}, "pvc"}, // inline value: the next word counts
		{[]string{"-A", "pvc"}, "pvc"},                  // a bool flag takes no value
		{[]string{"--include-system", "pvc"}, "pvc"},
		{[]string{"-w", "pvc"}, "pvc"},
		{[]string{"image", "-n", "secret"}, "images"},
		{[]string{"-n"}, ""},
	} {
		cmd, ok := chosenCommand(tc.prior)
		if cmd.Name != tc.want || ok != (tc.want != "") {
			t.Errorf("chosenCommand(%q) = %q, %v; want %q", tc.prior, cmd.Name, ok, tc.want)
		}
	}
	// End to end: after "-n secret" the command is still to be typed.
	if out := completeOut(t, "-n", "secret", "no"); !strings.Contains(out, "nodes") {
		t.Errorf("want command names after a flag value:\n%s", out)
	}
}

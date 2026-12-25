package view

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

func dbCreds() *corev1.Secret {
	return &corev1.Secret{
		Name: "db-creds", Namespace: "default",
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"username": []byte("admin"),
			"password": []byte("s3cr3t"),
		},
	}
}

func TestSecretListsWhenNoName(t *testing.T) {
	c := fake.NewClientset(
		dbCreds(),
		&corev1.Secret{Name: "tls", Namespace: "default", Type: corev1.SecretTypeTLS},
	)
	var buf bytes.Buffer
	if err := Secret(context.Background(), clients(c), kube.Flags{Namespace: "default"}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"NAME", "TYPE", "KEYS", "AGE", "db-creds", "tls", "Opaque"} {
		if !strings.Contains(out, want) {
			t.Errorf("listing missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "s3cr3t") {
		t.Errorf("listing must not reveal values:\n%s", out)
	}
}

// The piped listing must never request the payloads it does not print.
func TestSecretListingAsksForTable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if accept := r.Header.Get("Accept"); !strings.Contains(accept, "as=Table") {
			t.Errorf("Accept = %q, want a Table", accept)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"Table","apiVersion":"meta.k8s.io/v1","metadata":{},
			"columnDefinitions":[{"name":"Name"},{"name":"Type"},{"name":"Data"},{"name":"Age"}],
			"rows":[
				{"cells":["z","Opaque",12,"5d"],"object":{"metadata":{"name":"z","namespace":"b"}}},
				{"cells":["tls","kubernetes.io/tls",2,"5d"],"object":{"metadata":{"name":"tls","namespace":"a"}}}]}`))
	}))
	defer srv.Close()
	c, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := Secret(t.Context(), kube.Clients{Interface: c}, kube.Flags{AllNamespaces: true}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	var got []string
	for line := range strings.Lines(buf.String()) {
		got = append(got, strings.Join(strings.Fields(line)[:4], " "))
	}
	if want := "NS NAME TYPE KEYS|a tls kubernetes.io/tls 2|b z Opaque 12"; strings.Join(got, "|") != want {
		t.Errorf("got %q, want %q", strings.Join(got, "|"), want)
	}
}

func TestSecretListsKeys(t *testing.T) {
	c := fake.NewClientset(dbCreds())
	var buf bytes.Buffer
	if err := Secret(context.Background(), clients(c), kube.Flags{Namespace: "default"}, []string{"db-creds"}, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"KEY", "BYTES", "username", "password"} {
		if !strings.Contains(out, want) {
			t.Errorf("keys listing missing %q:\n%s", want, out)
		}
	}
	for _, leak := range []string{"admin", "s3cr3t"} {
		if strings.Contains(out, leak) {
			t.Errorf("keys listing must not reveal value %q:\n%s", leak, out)
		}
	}
}

func TestSecretShowsOneKey(t *testing.T) {
	c := fake.NewClientset(dbCreds())
	var buf bytes.Buffer
	if err := Secret(context.Background(), clients(c), kube.Flags{Namespace: "default"}, []string{"db-creds", "username"}, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "admin") {
		t.Errorf("expected value 'admin':\n%s", out)
	}
	if strings.Contains(out, "s3cr3t") {
		t.Errorf("must not reveal other keys' values:\n%s", out)
	}
}

func TestSecretAllDumpsValues(t *testing.T) {
	c := fake.NewClientset(dbCreds())
	var buf bytes.Buffer
	if err := Secret(context.Background(), clients(c), kube.Flags{Namespace: "default"}, []string{"db-creds", "all"}, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"username", "admin", "password", "s3cr3t"} {
		if !strings.Contains(out, want) {
			t.Errorf("dump missing %q:\n%s", want, out)
		}
	}
}

func TestPickKeyAutoSelectsSingleKey(t *testing.T) {
	s := &corev1.Secret{
		Name: "single", Namespace: "default",
		Data: map[string][]byte{"token": []byte("abc")},
	}
	key, err := pickKey(s)
	if err != nil {
		t.Fatal(err)
	}
	if key != "token" {
		t.Errorf("expected auto-selected key %q, got %q", "token", key)
	}
}

func TestSecretKeyNotFound(t *testing.T) {
	c := fake.NewClientset(dbCreds())
	var buf bytes.Buffer
	err := Secret(context.Background(), clients(c), kube.Flags{Namespace: "default"}, []string{"db-creds", "nope"}, &buf)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not-found error, got %v", err)
	}
}

// TestSecretAcrossNamespaces: a Get needs a namespace, so a wider scope looks the
// name up, and refuses to choose between several.
func TestSecretAcrossNamespaces(t *testing.T) {
	c := clients(fake.NewClientset(
		secretWith("once", "a", corev1.SecretTypeOpaque, map[string][]byte{"k": []byte("v")}),
		secretWith("twice", "a", corev1.SecretTypeOpaque, nil),
		secretWith("twice", "b", corev1.SecretTypeOpaque, nil),
	))
	run := func(args ...string) (string, error) {
		var buf bytes.Buffer
		err := Secret(context.Background(), c, kube.Flags{AllNamespaces: true}, args, &buf)
		return buf.String(), err
	}
	if out, err := run("once", "k"); err != nil || out != "v\n" {
		t.Errorf("got (%q, %v), want the value", out, err)
	}
	if _, err := run("twice", "k"); err == nil || !strings.Contains(err.Error(), "a, b") {
		t.Errorf("want an error naming both namespaces, got %v", err)
	}
	if _, err := run("never", "k"); err == nil {
		t.Error("want an error for an unknown secret")
	}
}

func TestSecretAll(t *testing.T) {
	var buf bytes.Buffer
	pem := secretWith("s", "a", corev1.SecretTypeOpaque, map[string][]byte{"k": []byte("one\ntwo\x1b[2J")})
	if err := emitValue(&buf, kube.Painter{}, pem, "all"); err != nil {
		t.Fatal(err)
	}
	if out := buf.String(); !strings.Contains(out, "one\ntwo") || strings.Contains(out, "\x1b") {
		t.Errorf("want newlines kept and escapes neutralized, got %q", out)
	}
	buf.Reset()
	named := secretWith("s", "a", corev1.SecretTypeOpaque, map[string][]byte{"all": []byte("v"), "k": []byte("w")})
	if err := emitValue(&buf, kube.Painter{}, named, "all"); err != nil || buf.String() != "v\n" {
		t.Errorf("a key named all wins over the keyword, got (%q, %v)", buf.String(), err)
	}
}

// A terminal gets the value escaped, a pipe gets its exact bytes.
func TestSecretValueEscapedOnTerminalOnly(t *testing.T) {
	const v = "one\n\ttwo\x1b]52;c;eA==\x07\xff"
	if got, want := valueText(v, true), "one\n\ttwo"+`\x1b]52;c;eA==\a\xff`; got != want {
		t.Errorf("terminal: got %q, want %q", got, want)
	}
	var buf bytes.Buffer
	s := secretWith("s", "a", corev1.SecretTypeOpaque, map[string][]byte{"k": []byte(v)})
	if err := emitValue(&buf, kube.Painter{}, s, "k"); err != nil || buf.String() != v+"\n" {
		t.Errorf("piped: got (%q, %v), want the raw bytes", buf.String(), err)
	}
}

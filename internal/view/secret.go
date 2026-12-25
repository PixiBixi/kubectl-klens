package view

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/manifoldco/promptui"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

// Secret browses secrets. With a terminal it opens interactive pickers; when
// the output is piped it falls back to plain listings. Args short-circuit the
// pickers:
//
//	secret               pick a secret, then a key (list secrets when piped)
//	secret <name>        pick a key of <name> (list its keys when piped)
//	secret <name> <key>  print the decoded value of <key>
//	secret <name> all    print all decoded key/value pairs
func Secret(ctx context.Context, c kube.Clients, f kube.Flags, args []string, out io.Writer) error {
	paint := kube.NewPainter(f)
	var (
		s   *corev1.Secret
		err error
	)
	// Resolve the secret (named, listed or picked), then the key.
	switch {
	case len(args) >= 2 || len(args) == 1 && args[0] != "":
		s, err = findSecret(ctx, c, f.Scope(), args[0])
	case !kube.IsTTY(out):
		return listSecrets(ctx, c, f, paint, out)
	default:
		s, err = pickSecret(ctx, c, f)
	}
	if err != nil {
		return err
	}
	if len(args) >= 2 {
		return emitValue(out, paint, s, args[1])
	}
	if !kube.IsTTY(out) {
		return emitKeys(out, paint, s)
	}
	key, err := pickKey(s)
	if err != nil {
		return err
	}
	return emitValue(out, paint, s, key)
}

// findSecret resolves a secret by name. Past a single namespace the name can
// match several, which is an error: printing one at random would be worse.
func findSecret(ctx context.Context, c kubernetes.Interface, scope kube.Scope, name string) (*corev1.Secret, error) {
	if ns, ok := scope.One(); ok {
		return kube.GetSecret(ctx, c, ns, name)
	}
	found, err := kube.ListSecrets(ctx, c, scope, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", name).String(),
	})
	if err != nil {
		return nil, err
	}
	found = slices.DeleteFunc(found, func(s corev1.Secret) bool { return s.Name != name })
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("secret %q not found in the namespaces in scope", name)
	case 1:
		return &found[0], nil
	}
	namespaces := make([]string, len(found))
	for i := range found {
		namespaces[i] = found[i].Namespace
	}
	slices.Sort(namespaces)
	return nil, fmt.Errorf("secret %q exists in several namespaces, pick one with -n: %s", name, strings.Join(namespaces, ", "))
}

func listSecrets(ctx context.Context, c kube.Clients, f kube.Flags, paint kube.Painter, out io.Writer) error {
	list, err := kube.ListSecretRows(ctx, c, f.Scope(), metav1.ListOptions{})
	if err != nil {
		return err
	}
	slices.SortFunc(list, func(a, b kube.SecretRow) int { return byNsName(&a.ObjectMeta, &b.ObjectMeta) })
	t := kube.NewTable(out, paint, "NS", "NAME", "TYPE", "KEYS", "AGE")
	for i := range list {
		s := &list[i]
		t.Row(s.Namespace, s.Name, s.Type, strconv.Itoa(s.Keys), age(s.CreationTimestamp))
	}
	return t.Flush()
}

func emitKeys(out io.Writer, paint kube.Painter, s *corev1.Secret) error {
	t := kube.NewTable(out, paint, "KEY", "BYTES")
	for _, k := range sortedKeys(s.Data) {
		t.Row(k, strconv.Itoa(len(s.Data[k])))
	}
	return t.Flush()
}

func emitValue(out io.Writer, paint kube.Painter, s *corev1.Secret, key string) error {
	v, ok := s.Data[key]
	if key == "all" && !ok {
		t := kube.NewTable(out, paint, "KEY", "VALUE")
		t.Multiline()
		for _, k := range sortedKeys(s.Data) {
			t.Row(k, string(s.Data[k]))
		}
		return t.Flush()
	}
	if !ok {
		return fmt.Errorf("key %q not found in secret %q", key, s.Name)
	}
	fmt.Fprintln(out, valueText(string(v), kube.IsTTY(out)))
	return nil
}

// valueText escapes a value bound for a terminal, which anyone able to write the
// secret could otherwise drive. Piped values stay raw: scripts need the bytes.
func valueText(v string, tty bool) string {
	if !tty {
		return v
	}
	return kube.Painter{}.EscapeMultiline(v)
}

func pickSecret(ctx context.Context, c kube.Clients, f kube.Flags) (*corev1.Secret, error) {
	list, err := kube.ListSecretMeta(ctx, c, f.Scope(), metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errors.New("no secrets found in the current scope")
	}
	slices.SortFunc(list, func(a, b metav1.PartialObjectMetadata) int { return byNsName(&a.ObjectMeta, &b.ObjectMeta) })
	_, single := f.Scope().One()
	allNS := !single
	items := make([]string, len(list))
	for i := range list {
		s := &list[i]
		if allNS {
			items[i] = s.Namespace + "/" + s.Name
		} else {
			items[i] = s.Name
		}
	}
	idx, _, err := (&promptui.Select{
		Label:    "Select secret",
		Items:    items,
		Size:     15,
		Searcher: substringSearcher(items),
	}).Run()
	if err != nil {
		return nil, err
	}
	return kube.GetSecret(ctx, c, list[idx].Namespace, list[idx].Name)
}

func pickKey(s *corev1.Secret) (string, error) {
	keys := sortedKeys(s.Data)
	if len(keys) == 0 {
		return "", fmt.Errorf("secret %q has no data", s.Name)
	}
	if len(keys) == 1 {
		return keys[0], nil
	}
	items := keys
	if _, taken := s.Data["all"]; !taken {
		items = append([]string{"all"}, keys...)
	}
	_, choice, err := (&promptui.Select{
		Label:    fmt.Sprintf("Key in %q", s.Name),
		Items:    items,
		Size:     15,
		Searcher: substringSearcher(items),
	}).Run()
	return choice, err
}

// substringSearcher backs promptui's '/' filter: case-insensitive substring
// match against the visible item labels.
func substringSearcher(items []string) func(input string, index int) bool {
	return func(input string, index int) bool {
		return strings.Contains(strings.ToLower(items[index]), strings.ToLower(strings.TrimSpace(input)))
	}
}

func sortedKeys(m map[string][]byte) []string {
	return slices.Sorted(maps.Keys(m))
}

package view

import (
	"cmp"
	"context"
	"io"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

// UnusedConfig lists ConfigMaps and Secrets nothing references: leftovers from a
// migration, a renamed key, a chart that moved on. Every object is billed no
// space to speak of, but each one is read by anybody auditing the namespace, and
// a stale secret is a credential nobody rotates.
//
// The reference scan is the whole value of this command, so it reads pod
// templates as well as live pods (a CronJob between runs and a workload scaled to
// zero have no pods, and calling their config unused would be wrong), it counts a
// name cited in a container's args or command (the `--configmap=ns/name` flag
// several ingress controllers take), and it ignores what the platform manages:
// the kube-root-ca.crt ConfigMap, service-account tokens, Helm release history,
// and the objects a sidecar consumes by label selector rather than by name.
//
// An object a controller created keeps its OWNER, because that is the object to
// act on: deleting a Secret an ExternalSecret owns just has it recreated a minute
// later. Rows are biggest first.
func UnusedConfig(ctx context.Context, c kube.Clients, f kube.Flags, args []string, out io.Writer) error {
	var (
		cms     []corev1.ConfigMap
		secrets []corev1.Secret
		pods    []corev1.Pod
		w       workloadTemplates
		sas     []corev1.ServiceAccount
		ings    []networkingv1.Ingress
		gws     []unstructured.Unstructured
	)
	scope := f.Scope()
	opts := metav1.ListOptions{}
	err := kube.Concurrent(ctx, append(w.listers(c, scope),
		func(ctx context.Context) (err error) { cms, err = kube.ListConfigMaps(ctx, c, scope, opts); return err },
		func(ctx context.Context) (err error) {
			secrets, err = kube.ListSecrets(ctx, c, scope, metav1.ListOptions{FieldSelector: userSecretSelector})
			return err
		},
		func(ctx context.Context) (err error) { pods, err = kube.ListPods(ctx, c, scope, opts); return err },
		func(ctx context.Context) (err error) {
			sas, err = kube.ListServiceAccounts(ctx, c, scope, opts)
			return err
		},
		func(ctx context.Context) (err error) { ings, err = kube.ListIngresses(ctx, c, scope, opts); return err },
		optionalCRD(c, gatewayGVR, scope, &gws),
	)...)
	if err != nil {
		return err
	}

	used := newRefSet(len(cms), len(secrets))
	for i := range cms {
		if !platformConfigMap(&cms[i]) {
			used[refConfigMap][objKey(&cms[i].ObjectMeta)] = false
		}
	}
	for i := range secrets {
		if !platformSecret(&secrets[i]) {
			used[refSecret][objKey(&secrets[i].ObjectMeta)] = false
		}
	}
	for i := range pods {
		used.addPodSpec(pods[i].Namespace, &pods[i].Spec)
	}
	for ns, spec := range w.specs() {
		used.addPodSpec(ns, spec)
	}
	for i := range sas {
		used.addServiceAccount(&sas[i])
	}
	for i := range ings {
		used.addIngress(&ings[i])
	}
	for i := range gws {
		used.addGateway(&gws[i])
	}
	paint := kube.NewPainter(f)

	type entry struct {
		ns, kind, name, typ string
		owner               string
		size                int
		created             metav1.Time
	}
	var list []entry
	for i := range cms {
		cm := &cms[i]
		if platformConfigMap(cm) || used[refConfigMap][objKey(&cm.ObjectMeta)] {
			continue
		}
		list = append(list, entry{
			ns: cm.Namespace, kind: "ConfigMap", name: cm.Name, typ: paint.Muted("-"),
			owner: ownerCell(paint, cm.Name, cm.OwnerReferences),
			size:  configMapSize(cm), created: cm.CreationTimestamp,
		})
	}
	for i := range secrets {
		s := &secrets[i]
		if platformSecret(s) || used[refSecret][objKey(&s.ObjectMeta)] {
			continue
		}
		list = append(list, entry{
			ns: s.Namespace, kind: "Secret", name: s.Name, typ: secretTypeCell(s.Type),
			owner: ownerCell(paint, s.Name, s.OwnerReferences),
			size:  secretSize(s), created: s.CreationTimestamp,
		})
	}
	// Biggest first: the size is what makes one leftover worth deleting before
	// another. Ties fall back to a stable ns/kind/name order.
	slices.SortStableFunc(list, func(a, b entry) int {
		return cmp.Or(
			cmp.Compare(b.size, a.size),
			cmp.Compare(a.ns, b.ns),
			cmp.Compare(a.kind, b.kind),
			cmp.Compare(a.name, b.name),
		)
	})

	t := kube.NewTable(out, paint, "NS", "KIND", "NAME", "TYPE", "OWNER", "SIZE", "AGE")
	for i := range list {
		e := &list[i]
		t.Row(e.ns, e.kind, e.name, e.typ, e.owner, humanBytes(e.size), age(e.created))
	}
	t.FilterBy(f.NameColumns, f.Names)
	hideSystem(t, f)
	t.SortQuantity("SIZE")
	t.SortAge("AGE")
	t.SortBy(f.Sort)
	return t.Flush()
}

// userSecretSelector leaves out server side what platformSecret would drop: Helm
// release records are routinely most of the secret bytes on a cluster.
const userSecretSelector = "type!=" + helmReleaseType + ",type!=" + string(corev1.SecretTypeServiceAccountToken)

const helmReleaseType = "helm.sh/release.v1"

// gatewayGVR is the Gateway API resource whose listeners name TLS secrets.
var gatewayGVR = schema.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "gateways"}

// refKind distinguishes the two namespaces of names a reference can land in.
type refKind int

const (
	refConfigMap refKind = iota
	refSecret
	refKinds
)

// refSet holds the candidate ConfigMaps and Secrets, per kind, and whether
// something points at them. Seed it before adding references: only candidates
// are stored, so the many references and arg tokens that match none cost nothing.
type refSet [refKinds]map[types.NamespacedName]bool

func newRefSet(configMaps, secrets int) refSet {
	return refSet{
		refConfigMap: make(map[types.NamespacedName]bool, configMaps),
		refSecret:    make(map[types.NamespacedName]bool, secrets),
	}
}

func (r refSet) add(kind refKind, ns, name string) {
	key := types.NamespacedName{Namespace: ns, Name: name}
	if used, candidate := r[kind][key]; candidate && !used {
		r[kind][key] = true
	}
}

// addAnyKind marks a name cited in a container's args or command, which cannot
// be attributed to a kind.
func (r refSet) addAnyKind(ns, name string) {
	r.add(refConfigMap, ns, name)
	r.add(refSecret, ns, name)
}

// addPodSpec collects every reference a pod spec can carry: volumes (including
// the projected sources that mount several at once), the env of every container
// kind, and the image-pull secrets.
func (r refSet) addPodSpec(ns string, spec *corev1.PodSpec) {
	for i := range spec.Volumes {
		r.addVolume(ns, &spec.Volumes[i])
	}
	for i := range spec.ImagePullSecrets {
		r.add(refSecret, ns, spec.ImagePullSecrets[i].Name)
	}
	for pc := range eachContainer(spec) {
		r.addContainer(ns, pc.Spec)
		r.addArgs(ns, pc.Spec)
	}
}

// nameRune reports whether c can appear in an object name or in "ns/name",
// which is what splits an argument into candidate references.
func nameRune(c rune) bool {
	return c == '-' || c == '.' || c == '/' || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func notNameRune(c rune) bool { return !nameRune(c) }

// addArgs looks up whole command-line tokens, not substrings: "--operator-image"
// must not cite "operator". Each "/" segment is a name in the pod's namespace
// and in the one the previous segment names (`--configmap=ns/name`).
func (r refSet) addArgs(ns string, c *corev1.Container) {
	for _, list := range [][]string{c.Command, c.Args} {
		for _, arg := range list {
			for token := range strings.FieldsFuncSeq(arg, notNameRune) {
				prev := ""
				for name := range strings.SplitSeq(token, "/") {
					r.addAnyKind(ns, name)
					if prev != "" {
						r.addAnyKind(prev, name)
					}
					prev = name
				}
			}
		}
	}
}

func (r refSet) addVolume(ns string, v *corev1.Volume) {
	if v.ConfigMap != nil {
		r.add(refConfigMap, ns, v.ConfigMap.Name)
	}
	if v.Secret != nil {
		r.add(refSecret, ns, v.Secret.SecretName)
	}
	r.add(refSecret, ns, volumeCredentials(v))
	if v.Projected == nil {
		return
	}
	for i := range v.Projected.Sources {
		src := &v.Projected.Sources[i]
		if src.ConfigMap != nil {
			r.add(refConfigMap, ns, src.ConfigMap.Name)
		}
		if src.Secret != nil {
			r.add(refSecret, ns, src.Secret.Name)
		}
	}
}

// volumeCredentials names the secret a storage backend authenticates with, ""
// when the volume needs none.
func volumeCredentials(v *corev1.Volume) string {
	var ref *corev1.LocalObjectReference
	switch {
	case v.CSI != nil:
		ref = v.CSI.NodePublishSecretRef
	case v.AzureFile != nil:
		return v.AzureFile.SecretName
	case v.CephFS != nil:
		ref = v.CephFS.SecretRef
	case v.RBD != nil:
		ref = v.RBD.SecretRef
	case v.ISCSI != nil:
		ref = v.ISCSI.SecretRef
	case v.FlexVolume != nil:
		ref = v.FlexVolume.SecretRef
	case v.ScaleIO != nil:
		ref = v.ScaleIO.SecretRef
	case v.StorageOS != nil:
		ref = v.StorageOS.SecretRef
	}
	if ref == nil {
		return ""
	}
	return ref.Name
}

func (r refSet) addContainer(ns string, c *corev1.Container) {
	for i := range c.EnvFrom {
		src := &c.EnvFrom[i]
		if src.ConfigMapRef != nil {
			r.add(refConfigMap, ns, src.ConfigMapRef.Name)
		}
		if src.SecretRef != nil {
			r.add(refSecret, ns, src.SecretRef.Name)
		}
	}
	for i := range c.Env {
		from := c.Env[i].ValueFrom
		if from == nil {
			continue
		}
		if from.ConfigMapKeyRef != nil {
			r.add(refConfigMap, ns, from.ConfigMapKeyRef.Name)
		}
		if from.SecretKeyRef != nil {
			r.add(refSecret, ns, from.SecretKeyRef.Name)
		}
	}
}

// addServiceAccount collects the secrets an SA holds: a token it names stays in
// use as long as the SA exists, and so do its pull secrets.
func (r refSet) addServiceAccount(sa *corev1.ServiceAccount) {
	for i := range sa.Secrets {
		r.add(refSecret, sa.Namespace, sa.Secrets[i].Name)
	}
	for i := range sa.ImagePullSecrets {
		r.add(refSecret, sa.Namespace, sa.ImagePullSecrets[i].Name)
	}
}

// ingressSecretAnnotations are the ingress-nginx annotations naming a secret, as
// "name" or "ns/name".
var ingressSecretAnnotations = []string{
	"nginx.ingress.kubernetes.io/auth-secret",
	"nginx.ingress.kubernetes.io/auth-tls-secret",
	"nginx.ingress.kubernetes.io/proxy-ssl-secret",
}

// addIngress collects the secrets the ingress controller reads: TLS
// certificates, and the credentials its annotations name.
func (r refSet) addIngress(ing *networkingv1.Ingress) {
	for i := range ing.Spec.TLS {
		r.add(refSecret, ing.Namespace, ing.Spec.TLS[i].SecretName)
	}
	for _, key := range ingressSecretAnnotations {
		ref := ing.Annotations[key]
		if ns, name, ok := strings.Cut(ref, "/"); ok {
			r.add(refSecret, ns, name)
		} else {
			r.add(refSecret, ing.Namespace, ref)
		}
	}
}

// addGateway collects the certificates a Gateway's listeners serve. A ref kind
// other than Secret is looked up too: it can only hide a same-named leftover.
func (r refSet) addGateway(gw *unstructured.Unstructured) {
	listeners, _, _ := unstructured.NestedSlice(gw.Object, "spec", "listeners")
	for _, raw := range listeners {
		l, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		refs, _, _ := unstructured.NestedSlice(l, "tls", "certificateRefs")
		for _, raw := range refs {
			ref, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			name, _ := ref["name"].(string)
			ns, _ := ref["namespace"].(string)
			r.add(refSecret, cmp.Or(ns, gw.GetNamespace()), name)
		}
	}
}

// rootCAConfigMap is created by the apiserver in every namespace for pods to
// verify it. Reporting it would be one guaranteed false positive per namespace.
const rootCAConfigMap = "kube-root-ca.crt"

func platformConfigMap(cm *corev1.ConfigMap) bool {
	return cm.Name == rootCAConfigMap || sidecarSelected(cm.Labels)
}

// sidecarLabels are the label keys a sidecar selects on to load an object it
// never mounts. The Grafana sidecar convention is the one that matters in
// practice: every kube-prometheus-stack ships dozens of dashboard ConfigMaps
// that no pod references by name, and reporting them buries everything else.
var sidecarLabels = []string{
	"grafana_dashboard",
	"grafana_datasource",
	"grafana_alert",
	"grafana_folder",
}

func sidecarSelected(labels map[string]string) bool {
	return slices.ContainsFunc(sidecarLabels, func(k string) bool { _, ok := labels[k]; return ok })
}

// ownerCell names the controller that created the object, which is what has to
// be deleted for the object to stay gone. The owner's name is dropped when it
// matches the object's, which is the common case and pure width otherwise.
func ownerCell(paint kube.Painter, name string, refs []metav1.OwnerReference) string {
	if len(refs) == 0 {
		return paint.Muted("-")
	}
	if refs[0].Name == name {
		return refs[0].Kind
	}
	return refs[0].Kind + "/" + refs[0].Name
}

// secretTypeCell drops the kubernetes.io/ prefix every built-in secret type
// carries: 14 columns that say nothing, on a table already wide enough to wrap.
func secretTypeCell(t corev1.SecretType) string {
	return strings.TrimPrefix(string(t), "kubernetes.io/")
}

// platformSecret reports the secrets the platform owns: a service-account token
// belongs to its SA, and a Helm release record is the history of a chart, not
// configuration anything mounts.
func platformSecret(s *corev1.Secret) bool {
	switch s.Type {
	case corev1.SecretTypeServiceAccountToken, helmReleaseType:
		return true
	}
	return sidecarSelected(s.Labels)
}

func configMapSize(cm *corev1.ConfigMap) int {
	n := 0
	for _, v := range cm.Data {
		n += len(v)
	}
	for _, v := range cm.BinaryData {
		n += len(v)
	}
	return n
}

func secretSize(s *corev1.Secret) int {
	n := 0
	// StringData is write-only: the apiserver folds it into Data.
	for _, v := range s.Data {
		n += len(v)
	}
	return n
}

// humanBytes renders a size the way a reader scans it, in the binary units
// kubectl uses everywhere else.
func humanBytes(n int) string {
	const unit = 1024
	if n < unit {
		return strconv.Itoa(n) + "B"
	}
	value, units := float64(n), []string{"KiB", "MiB", "GiB"}
	for _, u := range units {
		value /= unit
		if value < unit {
			return strconv.FormatFloat(value, 'f', 1, 64) + u
		}
	}
	return strconv.FormatFloat(value, 'f', 1, 64) + "GiB"
}

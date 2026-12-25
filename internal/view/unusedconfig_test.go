package view

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

func cmWith(name, ns string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{Name: name, Namespace: ns, Data: data}
}

func secretWith(name, ns string, typ corev1.SecretType, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{Name: name, Namespace: ns, Type: typ, Data: data}
}

func TestUnusedConfig(t *testing.T) {
	envPod := &corev1.Pod{
		Name: "web", Namespace: "app",
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{{
				Name:      "conf",
				ConfigMap: &corev1.ConfigMapVolumeSource{Name: "mounted-cm"},
			}},
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "registry"}},
			Containers: []corev1.Container{{
				Name: "app",
				EnvFrom: []corev1.EnvFromSource{{
					SecretRef: &corev1.SecretEnvSource{Name: "envfrom-secret"},
				}},
				Env: []corev1.EnvVar{{
					Name: "K",
					ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						Name: "keyref-cm",
					}},
				}},
			}},
		},
	}
	c := fake.NewClientset(
		envPod,
		cmWith("mounted-cm", "app", map[string]string{"a": "1"}),
		cmWith("keyref-cm", "app", map[string]string{"a": "1"}),
		cmWith("leftover", "app", map[string]string{"big": strings.Repeat("x", 2048)}),
		cmWith(rootCAConfigMap, "app", map[string]string{"ca.crt": "..."}),
		secretWith("registry", "app", corev1.SecretTypeDockerConfigJson, nil),
		secretWith("envfrom-secret", "app", corev1.SecretTypeOpaque, nil),
		secretWith("stale-creds", "app", corev1.SecretTypeOpaque, map[string][]byte{"password": []byte("hunter2")}),
		secretWith("sa-token", "app", corev1.SecretTypeServiceAccountToken, map[string][]byte{"token": []byte("x")}),
		secretWith("sh.helm.release.v1.app.v1", "app", "helm.sh/release.v1", map[string][]byte{"release": []byte("x")}),
	)
	var buf bytes.Buffer
	if err := UnusedConfig(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"NS", "KIND", "NAME", "TYPE", "OWNER", "SIZE", "AGE", "leftover", "2.0KiB", "stale-creds"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"mounted-cm", "keyref-cm", "registry", "envfrom-secret", rootCAConfigMap, "sa-token", "sh.helm.release"} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("%q is referenced or platform-owned and must not be listed:\n%s", unwanted, out)
		}
	}
	// Biggest first, so the leftover worth deleting is the top row.
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if !strings.Contains(lines[1], "leftover") {
		t.Fatalf("want the biggest object first, got %q", lines[1])
	}
}

// TestUnusedConfigReadsPodTemplates is the false-positive guard: a CronJob
// between runs and a workload scaled to zero have no pods, and their config is
// still very much in use.
func TestUnusedConfigReadsPodTemplates(t *testing.T) {
	specWith := func(cm string) corev1.PodSpec {
		return corev1.PodSpec{Volumes: []corev1.Volume{{
			Name:      "conf",
			ConfigMap: &corev1.ConfigMapVolumeSource{Name: cm},
		}}}
	}
	zero := int32(0)
	c := fake.NewClientset(
		cmWith("cron-cm", "app", map[string]string{"a": "1"}),
		cmWith("deploy-cm", "app", map[string]string{"a": "1"}),
		cmWith("sts-cm", "app", map[string]string{"a": "1"}),
		cmWith("ds-cm", "app", map[string]string{"a": "1"}),
		cmWith("job-cm", "app", map[string]string{"a": "1"}),
		&batchv1.CronJob{Name: "nightly", Namespace: "app", Spec: batchv1.CronJobSpec{
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{Spec: specWith("cron-cm")},
			}},
		}},
		&appsv1.Deployment{Name: "web", Namespace: "app", Spec: appsv1.DeploymentSpec{
			Replicas: &zero,
			Template: corev1.PodTemplateSpec{Spec: specWith("deploy-cm")},
		}},
		&appsv1.StatefulSet{Name: "db", Namespace: "app", Spec: appsv1.StatefulSetSpec{
			Template: corev1.PodTemplateSpec{Spec: specWith("sts-cm")},
		}},
		&appsv1.DaemonSet{Name: "agent", Namespace: "app", Spec: appsv1.DaemonSetSpec{
			Template: corev1.PodTemplateSpec{Spec: specWith("ds-cm")},
		}},
		&batchv1.Job{Name: "once", Namespace: "app", Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{Spec: specWith("job-cm")},
		}},
	)
	var buf bytes.Buffer
	if err := UnusedConfig(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	for _, cm := range []string{"cron-cm", "deploy-cm", "sts-cm", "ds-cm", "job-cm"} {
		if strings.Contains(buf.String(), cm) {
			t.Fatalf("%s is referenced by a pod template:\n%s", cm, buf.String())
		}
	}
}

// TestUnusedConfigCountsIngressAndServiceAccount covers the two referrers that
// are not pods: a TLS certificate the ingress controller reads, and the secrets
// a service account holds.
func TestUnusedConfigCountsIngressAndServiceAccount(t *testing.T) {
	c := fake.NewClientset(
		secretWith("web-tls", "app", corev1.SecretTypeTLS, map[string][]byte{"tls.crt": []byte("x")}),
		secretWith("sa-pull", "app", corev1.SecretTypeDockerConfigJson, nil),
		secretWith("sa-extra", "app", corev1.SecretTypeOpaque, nil),
		&networkingv1.Ingress{Name: "web", Namespace: "app", Spec: networkingv1.IngressSpec{
			TLS: []networkingv1.IngressTLS{{Hosts: []string{"app.example.com"}, SecretName: "web-tls"}},
		}},
		&corev1.ServiceAccount{
			Name: "runner", Namespace: "app",
			Secrets:          []corev1.ObjectReference{{Name: "sa-extra"}},
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "sa-pull"}},
		},
	)
	var buf bytes.Buffer
	if err := UnusedConfig(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"web-tls", "sa-pull", "sa-extra"} {
		if strings.Contains(buf.String(), s) {
			t.Fatalf("%s is referenced:\n%s", s, buf.String())
		}
	}
}

// TestUnusedConfigProjectedVolume covers a projected volume, which mounts
// several sources at once and is easy to miss when collecting references.
func TestUnusedConfigProjectedVolume(t *testing.T) {
	pod := &corev1.Pod{
		Name: "web", Namespace: "app",
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
			Name: "all",
			Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
				{ConfigMap: &corev1.ConfigMapProjection{Name: "proj-cm"}},
				{Secret: &corev1.SecretProjection{Name: "proj-secret"}},
			}},
		}}},
	}
	c := fake.NewClientset(pod,
		cmWith("proj-cm", "app", map[string]string{"a": "1"}),
		secretWith("proj-secret", "app", corev1.SecretTypeOpaque, nil),
	)
	var buf bytes.Buffer
	if err := UnusedConfig(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "proj-") {
		t.Fatalf("projected sources are references too:\n%s", buf.String())
	}
}

func TestUnusedConfigExcludesKubeSystemClusterWide(t *testing.T) {
	c := fake.NewClientset(
		cmWith("orphan", "kube-system", map[string]string{"a": "1"}),
		cmWith("orphan", "app", map[string]string{"a": "1"}),
	)
	var buf bytes.Buffer
	if err := UnusedConfig(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "kube-system") {
		t.Fatalf("kube-system must be excluded cluster-wide:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "app") {
		t.Fatalf("workload namespace missing:\n%s", buf.String())
	}
}

// TestUnusedConfigNamesOwner points the reader at the object to act on: deleting
// a Secret an ExternalSecret owns just has it recreated.
func TestUnusedConfigNamesOwner(t *testing.T) {
	owned := secretWith("pullsecret-default", "app", corev1.SecretTypeDockerConfigJson, map[string][]byte{"a": []byte("x")})
	owned.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "external-secrets.io/v1", Kind: "ExternalSecret", Name: "cluster-secrets-pullsecret",
	}}
	var buf bytes.Buffer
	if err := UnusedConfig(context.Background(), clients(fake.NewClientset(owned)), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "OWNER") || !strings.Contains(out, "ExternalSecret/cluster-secrets-pullsecret") {
		t.Fatalf("want the owning controller named:\n%s", out)
	}
}

// TestUnusedConfigSkipsSidecarSelected covers the objects a sidecar loads by
// label selector: every kube-prometheus-stack ships dozens of dashboards no pod
// names, and listing them buries everything else.
func TestUnusedConfigSkipsSidecarSelected(t *testing.T) {
	dash := cmWith("prometheus-k8s-resources-pod", "monitoring", map[string]string{"dash.json": "{}"})
	dash.Labels = map[string]string{"grafana_dashboard": "1"}
	ds := secretWith("grafana-datasource", "monitoring", corev1.SecretTypeOpaque, map[string][]byte{"d": []byte("x")})
	ds.Labels = map[string]string{"grafana_datasource": "1"}
	var buf bytes.Buffer
	if err := UnusedConfig(context.Background(), clients(fake.NewClientset(dash, ds)), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "prometheus-k8s-resources-pod") || strings.Contains(buf.String(), "grafana-datasource") {
		t.Fatalf("a sidecar-selected object is not unused:\n%s", buf.String())
	}
}

// TestUnusedConfigCountsArgReference covers the --configmap=ns/name flag several
// ingress controllers take, the one reference form that is neither a mount nor
// an env var.
func TestUnusedConfigCountsArgReference(t *testing.T) {
	pod := &corev1.Pod{
		Name: "haproxy", Namespace: "app",
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "controller",
			Args: []string{"--configmap=app/haproxy-kubernetes-ingress", "--default-ssl-certificate=app/default-cert"},
		}}},
	}
	c := fake.NewClientset(pod,
		cmWith("haproxy-kubernetes-ingress", "app", map[string]string{"a": "1"}),
		secretWith("default-cert", "app", corev1.SecretTypeTLS, map[string][]byte{"tls.crt": []byte("x")}),
		cmWith("really-unused", "app", map[string]string{"a": "1"}),
	)
	var buf bytes.Buffer
	if err := UnusedConfig(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, referenced := range []string{"haproxy-kubernetes-ingress", "default-cert"} {
		if strings.Contains(out, referenced) {
			t.Fatalf("%s is named on a command line:\n%s", referenced, out)
		}
	}
	if !strings.Contains(out, "really-unused") {
		t.Fatalf("a name no argument mentions must still be listed:\n%s", out)
	}
}

// TestUnusedConfigArgMatchIsWholeToken keeps the argument scan from swallowing a
// real leftover: a substring match would consider a Secret named "operator"
// referenced by any flag containing the word.
func TestUnusedConfigArgMatchIsWholeToken(t *testing.T) {
	pod := &corev1.Pod{
		Name: "app", Namespace: "app",
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app",
			Args: []string{"--leader-election-id=my-operator-lock"},
		}}},
	}
	c := fake.NewClientset(pod, secretWith("operator", "app", corev1.SecretTypeOpaque, map[string][]byte{"a": []byte("x")}))
	var buf bytes.Buffer
	if err := UnusedConfig(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "operator") {
		t.Fatalf("a substring must not count as a reference:\n%s", buf.String())
	}
}

func TestUnusedConfigPushesSecretSelectorDown(t *testing.T) {
	c := fake.NewClientset()
	if err := UnusedConfig(context.Background(), clients(c), kube.Flags{}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	assertFieldSelector(t, c, "secrets", "type!=helm.sh/release.v1,type!=kubernetes.io/service-account-token")
}

// TestUnusedConfigIndirectReferences covers the references that sit outside a
// pod's mounts and env: controllers read these secrets on their own.
func TestUnusedConfigIndirectReferences(t *testing.T) {
	var objs []runtime.Object
	for _, name := range []string{"basic-auth", "gw-tls", "ceph-key", "rollout-env", "leftover"} {
		objs = append(objs, secretWith(name, "prod", corev1.SecretTypeOpaque, nil))
	}
	objs = append(objs,
		secretWith("client-ca", "shared", corev1.SecretTypeOpaque, nil),
		cmWith("tcp-services", "shared", nil),
		&networkingv1.Ingress{Namespace: "prod", Name: "web", Annotations: map[string]string{
			"nginx.ingress.kubernetes.io/auth-secret":     "basic-auth",
			"nginx.ingress.kubernetes.io/auth-tls-secret": "shared/client-ca",
		}},
		&corev1.Pod{Namespace: "prod", Name: "ctl", Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "c", Args: []string{"--tcp-services-configmap=shared/tcp-services"}}},
			Volumes: []corev1.Volume{{
				Name: "v", CephFS: &corev1.CephFSVolumeSource{SecretRef: &corev1.LocalObjectReference{Name: "ceph-key"}},
			}},
		}},
	)
	gw := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1", "kind": "Gateway",
		"metadata": map[string]any{"name": "edge", "namespace": "infra"},
		"spec": map[string]any{"listeners": []any{map[string]any{"tls": map[string]any{
			"certificateRefs": []any{map[string]any{"name": "gw-tls", "namespace": "prod"}},
		}}}},
	}}
	ro := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Rollout",
		"metadata": map[string]any{"name": "canary", "namespace": "prod"},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{
			"name": "c", "envFrom": []any{map[string]any{"secretRef": map[string]any{"name": "rollout-env"}}},
		}}}}},
	}}
	c := clients(fake.NewClientset(objs...))
	c.Dynamic = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gatewayGVR: "GatewayList", rolloutGVR: "RolloutList"}, ro)
	// Created, not seeded: the fake guesses "gatewaies" as the plural.
	if _, err := c.Dynamic.Resource(gatewayGVR).Namespace("infra").Create(context.Background(), gw, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := UnusedConfig(context.Background(), c, kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	out := strings.TrimSpace(buf.String())
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, "leftover") {
		t.Fatalf("want the leftover alone:\n%s", out)
	}
}

// BenchmarkUnusedConfig is 6500 pods in replicas of the same templates, each
// citing its config by env and arg, over 2000 ConfigMaps and Secrets.
func BenchmarkUnusedConfig(b *testing.B) {
	objs := benchObjects(benchPods, 0)
	for i, o := range objs {
		p, ok := o.(*corev1.Pod)
		if !ok {
			continue
		}
		name, c := "config-"+strconv.Itoa(i%200), &p.Spec.Containers[0]
		c.Args = []string{"--configmap=" + name, "--log-level=info", "--listen-address=0.0.0.0:8080", "--cache-dir=/var/cache/app"}
		c.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{Name: name}}}
	}
	for i := range 1000 {
		ns, name := "namespace-"+strconv.Itoa(i%40), "config-"+strconv.Itoa(i)
		objs = append(objs, cmWith(name, ns, nil), secretWith(name, ns, corev1.SecretTypeOpaque, nil))
	}
	benchView(b, UnusedConfig, objs)
}

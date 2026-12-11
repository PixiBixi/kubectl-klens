package view

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
)

func podRestarts(name, container string, restarts int32, waitingReason string) *corev1.Pod {
	cs := corev1.ContainerStatus{Name: container, RestartCount: restarts}
	if waitingReason != "" {
		cs.State.Waiting = &corev1.ContainerStateWaiting{Reason: waitingReason}
	}
	return &corev1.Pod{
		Name: name, Namespace: "default",
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{cs}},
	}
}

// TestRestartsInitContainer guards the blind spot that mattered most for
// debugging: an init container looping in CrashLoopBackOff wedges the whole pod
// and used to be invisible here.
func TestRestartsInitContainer(t *testing.T) {
	c := fake.NewClientset(&corev1.Pod{
		Name: "wedged", Namespace: "default",
		Status: corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name:         "migrate",
				RestartCount: 42,
				State:        corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				LastTerminationState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 1},
				},
			}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "api", RestartCount: 0}},
		},
	})
	var buf bytes.Buffer
	if err := Restarts(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"migrate", kindInit, "42", "CrashLoopBackOff"} {
		if !strings.Contains(out, want) {
			t.Fatalf("want %q in output:\n%s", want, out)
		}
	}
}

func TestRestarts(t *testing.T) {
	c := fake.NewClientset(
		podRestarts("calm", "app", 0, ""),
		podRestarts("flaky", "app", 3, "CrashLoopBackOff"),
		podRestarts("worst", "app", 9, "CrashLoopBackOff"),
	)
	var buf bytes.Buffer
	if err := Restarts(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, "calm") {
		t.Fatalf("zero-restart container must be omitted:\n%s", out)
	}
	if !strings.Contains(out, "CrashLoopBackOff") {
		t.Fatalf("want crash reason:\n%s", out)
	}
	// Sorted by restarts desc: worst (9) before flaky (3).
	if strings.Index(out, "worst") > strings.Index(out, "flaky") {
		t.Fatalf("want worst (9) before flaky (3):\n%s", out)
	}
}

// podRestartsExit builds a running container that has restarted after a
// terminated run recorded in LastTerminationState (the tensorflow-serving case:
// Running now, but last exit 137 = SIGKILL/OOM).
func podRestartsExit(name, container string, restarts, exit int32) *corev1.Pod {
	cs := corev1.ContainerStatus{Name: container, RestartCount: restarts}
	cs.State.Running = &corev1.ContainerStateRunning{}
	cs.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: exit}
	return &corev1.Pod{
		Name: name, Namespace: "default",
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{cs}},
	}
}

func TestRestartsExitCode(t *testing.T) {
	c := fake.NewClientset(
		podRestartsExit("oom", "web-api", 1, 137),
		podRestarts("waiting", "app", 2, "CrashLoopBackOff"),
	)
	var buf bytes.Buffer
	if err := Restarts(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "EXIT") {
		t.Fatalf("want EXIT header:\n%s", out)
	}
	if !strings.Contains(out, "137") {
		t.Fatalf("want last exit code 137:\n%s", out)
	}
	// A container that never completed a run has no exit code.
	if !strings.Contains(out, "-") {
		t.Fatalf("want muted placeholder for missing exit code:\n%s", out)
	}
}

func TestRestartsExitCodeColor(t *testing.T) {
	c := fake.NewClientset(podRestartsExit("oom", "web-api", 1, 137))
	var buf bytes.Buffer
	if err := Restarts(context.Background(), clients(c), kube.Flags{Color: true}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	if out := buf.String(); !strings.Contains(out, "\x1b[31m137\x1b[0m") {
		t.Fatalf("non-zero exit code not red:\n%s", out)
	}
}

func TestRestartsColor(t *testing.T) {
	c := fake.NewClientset(podRestarts("flaky", "app", 5, "CrashLoopBackOff"))
	var buf bytes.Buffer
	if err := Restarts(context.Background(), clients(c), kube.Flags{Color: true}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "\x1b[33m5\x1b[0m") {
		t.Fatalf("restart count not yellow:\n%s", out)
	}
	if !strings.Contains(out, "\x1b[31mCrashLoopBackOff\x1b[0m") {
		t.Fatalf("crash reason not red:\n%s", out)
	}
}

// TestRestartsLastColumn covers the three sources of the LAST timestamp: the
// current run's start for a container back up, the last termination for one
// stuck in CrashLoopBackOff, and the muted placeholder when the kubelet
// recorded neither.
func TestRestartsLastColumn(t *testing.T) {
	back := metav1.NewTime(time.Date(2026, 3, 4, 5, 6, 7, 0, time.Local))
	crashed := metav1.NewTime(time.Date(2026, 3, 4, 8, 9, 10, 0, time.Local))
	c := fake.NewClientset(&corev1.Pod{
		Name: "p", Namespace: "default",
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			{
				Name: "backup", RestartCount: 1,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: back}},
			},
			{
				Name: "looping", RestartCount: 5,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				LastTerminationState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, FinishedAt: crashed},
				},
			},
			{Name: "unknown", RestartCount: 2},
		}},
	})
	var buf bytes.Buffer
	if err := Restarts(context.Background(), clients(c), kube.Flags{}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"LAST", "03-04 05:06:07", "03-04 08:09:10"} {
		if !strings.Contains(out, want) {
			t.Fatalf("want %q in output:\n%s", want, out)
		}
	}
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, "unknown") && !strings.HasSuffix(line, "-") {
			t.Fatalf("want a muted placeholder for a container with no recorded restart time:\n%s", line)
		}
	}
}

func TestRestartsSortLastAcrossYearBoundary(t *testing.T) {
	december := podRestarts("december", "app", 1, "")
	december.Status.ContainerStatuses[0].State.Running = &corev1.ContainerStateRunning{
		StartedAt: metav1.NewTime(time.Date(2026, time.December, 30, 12, 0, 0, 0, time.UTC)),
	}
	january := podRestarts("january", "app", 2, "")
	january.Status.ContainerStatuses[0].State.Running = &corev1.ContainerStateRunning{
		StartedAt: metav1.NewTime(time.Date(2027, time.January, 2, 12, 0, 0, 0, time.UTC)),
	}
	unknown := podRestarts("unrecorded", "app", 1, "")

	var buf bytes.Buffer
	c := fake.NewClientset(january, unknown, december)
	if err := Restarts(context.Background(), clients(c), kube.Flags{Sort: "last"}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	missing, dec, jan := strings.Index(out, "unrecorded"), strings.Index(out, "december"), strings.Index(out, "january")
	if missing < 0 || dec < 0 || jan < 0 || !(missing < dec && dec < jan) {
		t.Fatalf("want unrecorded, December, then January in LAST sort order:\n%s", out)
	}
}

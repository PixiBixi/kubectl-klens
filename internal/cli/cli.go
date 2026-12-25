package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/PixiBixi/kubectl-klens/internal/kube"
	"github.com/PixiBixi/kubectl-klens/internal/view"
)

// BuildInfo carries ldflags-injected version metadata.
type BuildInfo struct {
	Version, Commit, Date string
}

// RunFunc is the signature every subcommand implements.
type RunFunc func(ctx context.Context, c kube.Clients, f kube.Flags, args []string, out io.Writer) error

// Command is a registry entry. CurrentNSDefault means that, absent -n and -A,
// the command scopes to the current kubeconfig namespace instead of all
// namespaces.
type Command struct {
	Name             string
	Summary          string
	Run              RunFunc
	CurrentNSDefault bool
	// SortColumns lists the column names accepted by --sort (lowercased headers).
	// When non-empty the dispatcher registers --sort, validates the value, and
	// the command sorts its output by that column.
	SortColumns []string
	// Watch opts the command into -w/--watch. Reserved for views whose answer
	// changes while the user is looking at it (a rollout, a scale-up, a
	// crashloop); a static inventory would just redraw the same table.
	Watch bool
	// IgnoresNamespace marks a command that reads only cluster-scoped objects,
	// so -n means nothing to it. The dispatcher skips namespace resolution for
	// these: validating a namespace the command will never list would cost a
	// round trip and could fail a run that was always going to be correct.
	// Locked in by TestIgnoresNamespaceFlags.
	IgnoresNamespace bool
	// ByOwner opts the command into --by-owner, which collapses the per-pod
	// rows onto the owning workload. Only for views whose rows are pod spec,
	// identical across replicas; a view of runtime state (restarts, pending)
	// would hide the one pod that differs.
	ByOwner bool
	// NameColumns opts the command into positional name filtering: each arg is
	// a name or glob, and a row stays when one of these columns (lowercased
	// headers) matches one. Guarded by TestNameColumnsMatchHeaders.
	NameColumns []string
	// OwnArgs is how many positional args the command interprets itself (a node,
	// a secret and its key). Args past it, or on a command with neither this nor
	// NameColumns, are rejected instead of silently ignored.
	OwnArgs int
}

// commands is the registry of every subcommand. Built once at init; callers
// only range over it, so sharing the slice is safe.
var commands = []Command{
	{Name: "nodes", Summary: "List nodes with their pool, instance-type, compute class and spot/on-demand provisioning", Run: view.Nodes, SortColumns: []string{"name", "status", "nodepool", "instance-type", "class", "provisioning"}, IgnoresNamespace: true, NameColumns: []string{"name"}},
	{Name: "taints", Summary: "List taints of all nodes", Run: view.Taints, SortColumns: []string{"name", "taints"}, IgnoresNamespace: true, NameColumns: []string{"name"}},
	{Name: "capacity", Summary: "Show CPU/memory capacity and allocatable per node", Run: view.Capacity, SortColumns: []string{"name", "cpu_cap", "cpu_alloc", "mem_cap", "mem_alloc"}, IgnoresNamespace: true, NameColumns: []string{"name"}},
	{Name: "zones", Summary: "Show region and zone per node", Run: view.Zones, SortColumns: []string{"name", "region", "zone"}, IgnoresNamespace: true, NameColumns: []string{"name"}},
	{Name: "node-ips", Summary: "Show internal and external IP per node; a node name narrows it to that node", Run: view.NodeIPs, SortColumns: []string{"name", "class", "internal-ip", "external-ip"}, IgnoresNamespace: true, OwnArgs: 1},
	{Name: "pods-per-node", Summary: "Count pods per node", Run: view.PodsPerNode, SortColumns: []string{"node", "pods"}, NameColumns: []string{"node"}},
	{Name: "max-pods", Summary: "Show pod ceiling (allocatable), current count, and free slots per node", Run: view.MaxPods, SortColumns: []string{"node", "maxpods", "used", "free"}, Watch: true, IgnoresNamespace: true, NameColumns: []string{"node"}},
	{Name: "node-conditions", Summary: "Show node readiness and memory/disk/pid pressure", Run: view.NodeConditions, SortColumns: []string{"name", "status", "memory", "disk", "pid"}, Watch: true, IgnoresNamespace: true, NameColumns: []string{"name"}},
	{Name: "reqlim", Summary: "Show requests/limits per container in the current namespace (-A for all; -A excludes system namespaces)", Run: view.Reqlim, CurrentNSDefault: true, SortColumns: []string{"ns", "pod", "workload", "container", "kind", "req_cpu", "lim_cpu", "req_mem", "lim_mem"}, ByOwner: true, NameColumns: []string{"pod", "workload"}},
	{Name: "no-limits", Summary: "List containers missing CPU/memory limits in the current namespace (-A for all; -A excludes system namespaces)", Run: view.NoLimits, CurrentNSDefault: true, SortColumns: []string{"ns", "pod", "workload", "container", "kind", "missing"}, ByOwner: true, NameColumns: []string{"pod", "workload"}},
	{Name: "no-requests", Summary: "List containers missing CPU/memory requests in the current namespace (-A for all; -A excludes system namespaces)", Run: view.NoRequests, CurrentNSDefault: true, SortColumns: []string{"ns", "pod", "workload", "container", "kind", "missing"}, ByOwner: true, NameColumns: []string{"pod", "workload"}},
	{Name: "images", Summary: "List images per container per pod in the current namespace (-A for all)", Run: view.Images, CurrentNSDefault: true, SortColumns: []string{"ns", "podname", "workload", "container", "kind", "pull", "image", "tag"}, ByOwner: true, NameColumns: []string{"podname", "workload"}},
	{Name: "image-count", Summary: "Count image occurrences split by registry/image/tag across the cluster", Run: view.ImageCount, SortColumns: []string{"count", "registry", "image", "tag"}, NameColumns: []string{"image"}},
	{Name: "on-node", Summary: "List pods scheduled on a given node", Run: view.OnNode, SortColumns: []string{"ns", "pod", "status", "node"}, OwnArgs: 1},
	{Name: "restarts", Summary: "List containers that have restarted, with the crash reason, in the current namespace (-A for all)", Run: view.Restarts, CurrentNSDefault: true, SortColumns: []string{"ns", "pod", "container", "kind", "restarts", "state", "exit", "last"}, Watch: true, NameColumns: []string{"pod"}},
	{Name: "pvc", Summary: "List PVCs bound to a pod and node, with their storage class and size, in the current namespace (-A for all)", Run: view.Pvc, CurrentNSDefault: true, SortColumns: []string{"ns", "pod", "node", "pvc", "class", "capacity"}, NameColumns: []string{"pvc", "pod"}},
	{Name: "pvc-unused", Summary: "List PVCs no pod mounts, with the reason they are still around, in the current namespace (-A for all)", Run: view.PvcUnused, CurrentNSDefault: true, SortColumns: []string{"ns", "pvc", "status", "capacity", "class", "volume", "verdict"}, NameColumns: []string{"pvc"}},
	{Name: "pvc-resize", Summary: "List PVCs whose provisioned size does not match the request, with why the resize is stuck, in the current namespace (-A for all)", Run: view.PvcResize, CurrentNSDefault: true, SortColumns: []string{"ns", "pvc", "capacity", "requested", "class", "pod", "verdict"}, Watch: true, NameColumns: []string{"pvc"}},
	{Name: "pv-orphan", Summary: "List PersistentVolumes no claim depends on any more, with the disk left behind, cluster-wide", Run: view.PvOrphan, IgnoresNamespace: true, SortColumns: []string{"pv", "status", "reclaim", "capacity", "claim", "disk", "age", "verdict"}, NameColumns: []string{"pv"}},
	{Name: "default-sa", Summary: "List pods still using the default service account", Run: view.DefaultSA, SortColumns: []string{"ns", "pod"}, NameColumns: []string{"pod"}},
	{Name: "privileged", Summary: "List containers with privileged/host security flags in the current namespace (-A for all)", Run: view.Privileged, CurrentNSDefault: true, SortColumns: []string{"ns", "pod", "container", "kind", "flags"}, NameColumns: []string{"pod"}},
	{Name: "svc-fqdn", Summary: "Show in-cluster FQDN of services in the current namespace (-A for all)", Run: view.SvcFQDN, CurrentNSDefault: true, SortColumns: []string{"ns", "service", "fqdn"}, NameColumns: []string{"service"}},
	{Name: "svc-backends", Summary: "List services with the pods actually behind them and a wiring verdict in the current namespace (-A for all)", Run: view.SvcBackends, CurrentNSDefault: true, SortColumns: []string{"ns", "service", "type", "selector", "ready", "notready", "verdict"}, Watch: true, NameColumns: []string{"service"}},
	{Name: "ingress", Summary: "Flatten ingress rules with backend and TLS checks in the current namespace (-A for all)", Run: view.Ingress, CurrentNSDefault: true, SortColumns: []string{"ns", "ingress", "class", "host", "path", "backend", "tls", "verdict"}, NameColumns: []string{"ingress"}},
	{Name: "pdb", Summary: "List PodDisruptionBudgets with a drain-safety verdict in the current namespace (-A for all)", Run: view.Pdb, CurrentNSDefault: true, SortColumns: []string{"ns", "name", "policy", "expected", "desired", "healthy", "allowed", "verdict"}, NameColumns: []string{"name"}},
	{Name: "netpol", Summary: "Show NetworkPolicy coverage per namespace, or per pod with -n, with an ingress/egress verdict (cluster-wide)", Run: view.Netpol, SortColumns: []string{"ns", "policies", "pods", "pod", "ingress", "egress"}},
	{Name: "pending", Summary: "List Pending pods with the synthesized blocking reason in the current namespace (-A for all; -A excludes system namespaces)", Run: view.Pending, CurrentNSDefault: true, SortColumns: []string{"ns", "pod", "node", "reason"}, Watch: true, NameColumns: []string{"pod"}},
	{Name: "hpa", Summary: "List HorizontalPodAutoscalers with an autoscaling verdict in the current namespace (-A for all)", Run: view.Hpa, CurrentNSDefault: true, SortColumns: []string{"ns", "name", "ref", "targets", "min", "max", "current", "desired", "verdict"}, NameColumns: []string{"name"}},
	{Name: "spread", Summary: "Show replica placement across nodes/zones with a single-point-of-failure verdict in the current namespace (-A for all)", Run: view.Spread, CurrentNSDefault: true, SortColumns: []string{"ns", "workload", "replicas", "nodes", "zones", "verdict"}, NameColumns: []string{"workload"}},
	{Name: "qos", Summary: "Show each pod's QoS class and effective requests/limits with an eviction-risk verdict in the current namespace (-A for all; -A excludes system namespaces)", Run: view.Qos, CurrentNSDefault: true, SortColumns: []string{"ns", "pod", "workload", "qos", "req_cpu", "lim_cpu", "req_mem", "lim_mem", "verdict"}, ByOwner: true, NameColumns: []string{"pod", "workload"}},
	{Name: "rollouts", Summary: "List workloads that are not finished rolling out, incl. Argo Rollouts, in the current namespace (-A for all; -A excludes system namespaces)", Run: view.Rollouts, CurrentNSDefault: true, SortColumns: []string{"ns", "kind", "name", "desired", "ready", "updated", "available", "state", "verdict"}, Watch: true, NameColumns: []string{"name"}},
	{Name: "probes", Summary: "List containers' readiness/liveness/startup probes with a reliability verdict in the current namespace (-A for all; -A excludes system namespaces)", Run: view.Probes, CurrentNSDefault: true, SortColumns: []string{"ns", "pod", "workload", "container", "readiness", "liveness", "startup", "verdict"}, ByOwner: true, NameColumns: []string{"pod", "workload"}},
	{Name: "terminating", Summary: "List pods and namespaces stuck being deleted, with the blocker (cluster-wide)", Run: view.Terminating, SortColumns: []string{"kind", "ns", "name", "stuck-for", "blocker", "finalizers", "verdict"}, Watch: true, NameColumns: []string{"name"}},
	{Name: "autoscaler", Summary: "Print the cluster-autoscaler status (kube-system)", Run: view.Autoscaler, SortColumns: []string{"nodegroup", "health", "ready", "target", "min", "max", "scaleup", "scaledown", "last-change"}, Watch: true, IgnoresNamespace: true, NameColumns: []string{"nodegroup"}},
	{Name: "unused-config", Summary: "List ConfigMaps and Secrets nothing references in the current namespace (-A for all; -A excludes system namespaces)", Run: view.UnusedConfig, CurrentNSDefault: true, SortColumns: []string{"ns", "kind", "name", "type", "owner", "size", "age"}, NameColumns: []string{"name"}},
	{Name: "certs", Summary: "List TLS secrets with their certificate expiry and a renewal verdict in the current namespace (-A for all); a secret name prints all its names", Run: view.Certs, CurrentNSDefault: true, SortColumns: []string{"ns", "secret", "names", "issuer", "not_after", "in", "verdict"}, OwnArgs: 1},
	{Name: "secret", Summary: "Browse secrets interactively (pick secret, then key); args skip the pickers", Run: view.Secret, CurrentNSDefault: true, OwnArgs: 2},
}

// globalFlag is a flag shared by every subcommand. The globalFlags table is the
// single source for both registration (Run) and the help listing (usage), so
// adding a flag can't leave the two out of sync.
type globalFlag struct {
	usage    string // how it appears in --help, e.g. "-n, --namespace string"
	help     string
	register func(fs *flag.FlagSet, f *kube.Flags, help string)
}

// colorModes are the values --color accepts.
var colorModes = []string{"auto", "always", "never"}

var globalFlags = []globalFlag{
	{"--kubeconfig string", "path to the kubeconfig file",
		func(fs *flag.FlagSet, f *kube.Flags, h string) { fs.StringVar(&f.Kubeconfig, "kubeconfig", "", h) }},
	{"--context string", "kubeconfig context to use",
		func(fs *flag.FlagSet, f *kube.Flags, h string) { fs.StringVar(&f.Context, "context", "", h) }},
	{"-n, --namespace string", "namespace scope; accepts a glob (e.g. 'be-*')",
		func(fs *flag.FlagSet, f *kube.Flags, h string) {
			fs.StringVar(&f.Namespace, "namespace", "", h)
			fs.StringVar(&f.Namespace, "n", "", h)
		}},
	{"-A, --all-namespaces", "list across all namespaces",
		func(fs *flag.FlagSet, f *kube.Flags, h string) {
			fs.BoolVar(&f.AllNamespaces, "all-namespaces", false, h)
			fs.BoolVar(&f.AllNamespaces, "A", false, h)
		}},
	{"--include-system", "keep system namespaces (kube-*, gke-*, ...) in an all-namespaces view",
		func(fs *flag.FlagSet, f *kube.Flags, h string) {
			fs.BoolVar(&f.IncludeSystem, "include-system", false, h)
		}},
	{"--color string", "colorize output: " + strings.Join(colorModes, "|") + " (default auto)",
		func(fs *flag.FlagSet, f *kube.Flags, h string) { fs.StringVar(&f.ColorMode, "color", "", h) }},
	{"--request-timeout duration", "per-request timeout, 0 for none (default 1m0s)",
		func(fs *flag.FlagSet, f *kube.Flags, h string) {
			fs.DurationVar(&f.RequestTimeout, "request-timeout", kube.DefaultRequestTimeout, h)
		}},
}

// commandFlag is a flag only the commands that opt in register. The
// commandFlags table drives both registration (Run) and completion, so a
// completion never offers a flag the dispatcher would reject.
type commandFlag struct {
	on       func(c Command) bool
	tokens   []string // as offered by completion
	register func(fs *flag.FlagSet, f *kube.Flags, c Command)
}

var commandFlags = []commandFlag{
	{func(c Command) bool { return len(c.SortColumns) > 0 }, []string{"--sort"},
		func(fs *flag.FlagSet, f *kube.Flags, c Command) {
			fs.StringVar(&f.Sort, "sort", "", "sort by column: "+strings.Join(c.SortColumns, "|"))
		}},
	{func(c Command) bool { return c.Watch }, []string{"-w", "--watch", "--interval"},
		func(fs *flag.FlagSet, f *kube.Flags, _ Command) {
			fs.BoolVar(&f.Watch, "watch", false, "re-run until interrupted")
			fs.BoolVar(&f.Watch, "w", false, "re-run until interrupted")
			fs.DurationVar(&f.Interval, "interval", kube.DefaultWatchInterval, "--watch poll period")
		}},
	{func(c Command) bool { return c.ByOwner }, []string{"--by-owner"},
		func(fs *flag.FlagSet, f *kube.Flags, _ Command) {
			fs.BoolVar(&f.ByOwner, "by-owner", false, "one row per owning workload instead of per pod")
		}},
}

// App wires dependencies so dispatch is testable with an injected client.
type App struct {
	Info      BuildInfo
	NewClient func(kube.Flags) (kube.Clients, error)
	Namespace func(kube.Flags) (string, error)
	Out       io.Writer
	Err       io.Writer
}

// NewApp returns an App backed by the real kube client and os streams.
func NewApp(info BuildInfo) App {
	var l kube.Loader // shared, so the kubeconfig is read once
	return App{Info: info, NewClient: l.NewClients, Namespace: l.CurrentNamespace, Out: os.Stdout, Err: os.Stderr}
}

// Run parses args, dispatches the subcommand, and returns a process exit code.
func (a App) Run(args []string) int {
	if len(args) > 0 && args[0] == "__complete" {
		return a.complete(args[1:])
	}
	if len(args) == 0 {
		a.usage(a.Err)
		return 1
	}
	switch args[0] {
	case "-h", "--help", "help":
		a.usage(a.Out)
		return 0
	case "-v", "--version", "version":
		fmt.Fprintf(a.Out, "klens %s (commit %s, built %s)\n", a.Info.Version, a.Info.Commit, a.Info.Date)
		return 0
	case "completion":
		return a.completionInstall(args[1:])
	}
	cmd, ok := lookup(args[0])
	if !ok {
		fmt.Fprintf(a.Err, "unknown subcommand %q\n\n", args[0])
		a.usage(a.Err)
		return 1
	}
	fs := flag.NewFlagSet("klens "+cmd.Name, flag.ContinueOnError)
	// Held back until the outcome is known: help was asked for and goes to
	// stdout, a bad flag is an error and goes to stderr.
	var flagOut bytes.Buffer
	fs.SetOutput(&flagOut)
	var f kube.Flags
	for _, gf := range globalFlags {
		gf.register(fs, &f, gf.help)
	}
	// --watch is registered per command, so it stays out of the shared help
	// listing; catch it here to explain itself instead of letting the flag
	// package print a bare "flag provided but not defined".
	if !cmd.Watch && wantsWatch(args[1:]) {
		return a.fail("%s does not support --watch", cmd.Name)
	}
	for _, cf := range commandFlags {
		if cf.on(cmd) {
			cf.register(fs, &f, cmd)
		}
	}
	pos, err := parseInterspersed(fs, args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprint(a.Out, flagOut.String())
		return 0
	case err != nil:
		fmt.Fprint(a.Err, flagOut.String())
		return 1
	}
	switch {
	case len(cmd.NameColumns) > 0:
		for _, n := range pos {
			if _, err := path.Match(n, ""); err != nil {
				return a.fail("invalid name pattern %q: %v", n, err)
			}
		}
		f.Names, f.NameColumns = pos, cmd.NameColumns
	case cmd.OwnArgs > 0:
		if len(pos) > cmd.OwnArgs {
			return a.fail("%s takes at most %d argument(s), got extra %q", cmd.Name, cmd.OwnArgs, strings.Join(pos[cmd.OwnArgs:], " "))
		}
	case len(pos) > 0:
		return a.fail("%s does not take a name (got %q)", cmd.Name, strings.Join(pos, " "))
	}
	if f.Sort != "" && !slices.Contains(cmd.SortColumns, f.Sort) {
		return a.fail("invalid --sort %q for %s (want %s)", f.Sort, cmd.Name, strings.Join(cmd.SortColumns, "|"))
	}
	if f.Watch {
		if f.Interval < kube.MinWatchInterval {
			return a.fail("--interval %s is below the %s minimum", f.Interval, kube.MinWatchInterval)
		}
		// Redrawing means clear-screen escapes, which are garbage in a pipe or a
		// file. Refusing beats emitting them.
		if !kube.IsTTY(a.Out) {
			return a.fail("--watch needs a terminal, output is not a TTY")
		}
	}
	if f.ColorMode != "" && !slices.Contains(colorModes, f.ColorMode) {
		return a.fail("invalid --color %q (want %s)", f.ColorMode, strings.Join(colorModes, "|"))
	}
	f.Color = kube.ResolveColor(f.ColorMode, a.Out)
	client, err := a.NewClient(f)
	if err != nil {
		return a.fail("failed to build kubernetes clients: %v", err)
	}
	if cmd.CurrentNSDefault && !f.AllNamespaces && f.Namespace == "" {
		ns, err := a.Namespace(f)
		if err != nil {
			return a.fail("failed to resolve current namespace: %v", err)
		}
		f.Namespace = ns
	}
	// Ctrl-C cancels in-flight requests instead of leaving them to be reaped by
	// process exit, so a long cluster-wide list stops the moment the user asks.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Resolve -n once, here, so every command gets the same verdict on a bad
	// namespace and the same expansion of a glob. Under --watch it stays outside
	// the redraw loop: the namespace set is what the user asked for, not
	// something to re-derive every two seconds.
	if !cmd.IgnoresNamespace {
		if err := kube.ResolveScope(ctx, client, &f); err != nil {
			return a.fail("%v", err)
		}
	}
	if f.Watch {
		paint := kube.NewPainter(f)
		header := func() string { return paint.Escape(paint.Muted(watchHeader(f.Interval, args, time.Now()))) }
		err = watch(ctx, a.Out, f.Interval, header, func(w io.Writer) error {
			return cmd.Run(ctx, client, f, pos, w)
		})
	} else {
		err = cmd.Run(ctx, client, f, pos, a.Out)
	}
	var timeout interface{ Timeout() bool }
	switch {
	case err == nil:
		return 0

	// Only our own signal handler cancels this context, so a cancellation means
	// the user interrupted: not a failure, and worth the conventional SIGINT exit
	// code rather than a generic one.
	case ctx.Err() != nil || errors.Is(err, context.Canceled):
		fmt.Fprintln(a.Err, "canceled")
		return 130

	// A timeout has to name itself and its escape hatch. --request-timeout
	// defaults to a bound, so a user on a cluster big enough to hit it would
	// otherwise get an opaque failure with no hint that a flag controls it.
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()):
		return a.fail("request timed out after %s; raise it or pass --request-timeout=0 to disable", f.RequestTimeout)

	default:
		return a.fail("%v", err)
	}
}

// fail reports a dispatch error on stderr and returns the exit code for it. The
// message is escaped: apiserver errors can quote cluster-controlled text.
func (a App) fail(format string, args ...any) int {
	fmt.Fprintln(a.Err, "error: "+kube.Painter{}.EscapeMultiline(fmt.Sprintf(format, args...)))
	return 1
}

// lookup resolves a subcommand by name, accepting singular or plural forms
// (e.g. "image" and "images") by toggling a trailing "s".
func lookup(name string) (Command, bool) {
	alt := name + "s"
	if before, ok := strings.CutSuffix(name, "s"); ok {
		alt = before
	}
	// The exact name wins over the toggled one.
	for _, n := range []string{name, alt} {
		if i := slices.IndexFunc(commands, func(c Command) bool { return c.Name == n }); i >= 0 {
			return commands[i], true
		}
	}
	return Command{}, false
}

func (a App) usage(w io.Writer) {
	fmt.Fprint(w, `klens - kubectl plugin for quick cluster inspection

Usage:
  kubectl klens <command> [flags]

`)
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	fmt.Fprintln(tw, "Commands:")
	for _, c := range commands {
		fmt.Fprintf(tw, "  %s\t%s\n", c.Name, c.Summary)
	}
	fmt.Fprintln(tw, "\nFlags:")
	for _, gf := range globalFlags {
		fmt.Fprintf(tw, "  %s\t%s\n", gf.usage, gf.help)
	}
	fmt.Fprintf(tw, "  %s\t%s\n", "--version", "print version")
	fmt.Fprintln(tw, "\nOther:")
	fmt.Fprintf(tw, "  %s\t%s\n", "completion install", "install the shell-completion shim on your PATH")
	tw.Flush()
}

// parseInterspersed parses flags wherever they sit among the positional args,
// kubectl-style: the flag package alone stops at the first positional, so in
// "rollouts web --watch" the --watch was silently taken for a name. A "--"
// still ends flag parsing.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		if consumed := len(args) - len(rest); consumed > 0 && args[consumed-1] == "--" {
			return append(pos, rest...), nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

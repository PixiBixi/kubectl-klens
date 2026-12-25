# Architecture

kubectl-klens is three packages under `internal/`, layered **cli → view → kube**.
Nothing in `view` or `kube` imports `cli`; `cli` orchestrates the other two.

```
main.go                 wires BuildInfo + os streams → cli.NewApp → App.Run
  └─ internal/cli       the dispatcher: registry, flag parsing, namespace defaulting, completion
       └─ internal/view one file per subcommand (a RunFunc) + shared node helpers
            └─ internal/kube  kubeconfig plumbing, Clients, Flags, the Table renderer, the color Painter
```

## The dispatcher (`internal/cli`)

`App` holds injected `NewClient` and `Namespace` functions so `Run` is testable
without a real cluster; `NewApp` wires the production versions
(the `NewClients` and `CurrentNamespace` methods of one shared `kube.Loader`)
and `os.Stdout/os.Stderr`. See
[`cli.go`](../internal/cli/cli.go).

`commands` (a package-level `[]Command`) is the **single registry** of every
subcommand. `App.Run` (`cli.go`):

1. Intercepts `__complete` (shell completion), `--help`/`--version`, and
   `completion install` - none of these need a cluster.
2. `lookup`s the subcommand (honoring singular/plural aliases via a trailing
   `s` toggle).
3. Registers the global flags, plus `--sort` if the command declares
   `SortColumns` and `-w/--watch` + `--interval` if it declares `Watch`, then
   parses args with `parseInterspersed`, so flags are read on either side of a
   positional (the `flag` package alone stops at the first one). `-w` on a
   command that does not declare `Watch` is caught before parsing (`wantsWatch`
   in `watch.go`) so the error names the command instead of leaving the `flag`
   package to say "not defined".
4. Routes the positionals: into `Flags.Names` (with `Flags.NameColumns`) for a
   command that declares `NameColumns`, to the command untouched for one that
   sets `OwnArgs` (refusing more than that many), and otherwise refuses them.
   Validates `--sort` against the
   command's columns, `--color` against
   `auto|always|never`, and `--interval` against `kube.MinWatchInterval`;
   resolves `Flags.Color` once via `kube.ResolveColor`. `--watch` on a non-TTY
   stdout is refused here, before any cluster call.
5. Builds the client, applies **namespace defaulting** (below), wraps the context
   in `signal.NotifyContext` (SIGINT/SIGTERM), then calls `cmd.Run` - or, under
   `--watch`, hands it to the redraw loop in
   [`watch.go`](../internal/cli/watch.go), which re-runs `cmd.Run` into a buffer
   every interval.
6. Maps the outcome to an exit code: `0` on success; `130` with a plain
   `canceled` when the context was cancelled (an interrupt is not a failure); a
   message naming `--request-timeout` when the error is a deadline or a transport
   timeout; `1` otherwise. A watch that ends on `Ctrl-C` returns `nil`, so it
   exits `0`: the interrupt is how a watch is meant to end.

### The Command registry entry

```go
type Command struct {
    Name             string
    Summary          string
    Run              RunFunc
    CurrentNSDefault bool     // scope to current ns when neither -n nor -A given
    SortColumns      []string // lowercased headers; enables --sort
    Watch            bool     // enables -w/--watch + --interval
    IgnoresNamespace bool     // cluster-scoped only; skips -n resolution
    ByOwner          bool     // enables --by-owner
    NameColumns      []string // lowercased headers positional names match
    OwnArgs          int      // how many positional args the command reads itself
}
```

Everything registry-driven flows from here: dispatch, the `--help` listing, and
shell completion candidates all read the same slice, so they cannot drift.

### Global flags - one source of truth

Global flags (`--kubeconfig`, `--context`, `-n/--namespace`, `-A/--all-namespaces`,
`--include-system`, `--color`, `--request-timeout`) live once in the `globalFlags` table in `cli.go`.
That table drives **both** FlagSet registration and the `--help` listing, so the
two can't diverge. Add a global flag there, not in two places.

`completionFlags` in `complete.go`, the tokens offered during shell completion,
is derived from the `globalFlags` usage strings. Per-command flags (`--sort`,
`-w/--watch/--interval`, `--by-owner`) follow the same rule through the
`commandFlags` table, which drives both their registration and their
completion.

### The watch loop (`watch.go`)

`--watch` is a **re-poll, not a Kubernetes watch stream**. The views are
aggregations (pods joined with nodes, events, owner refs), so streaming would
mean an informer cache per view; re-running the existing `RunFunc` every tick
gets the same answer for one buffer and a ticker.

`watch(ctx, out, interval, header, render)` builds each frame in a
`bytes.Buffer` and emits `clear + header + frame` in a single write, so a slow
poll never leaves a half-drawn table on screen. A render error is printed and the
loop continues, because a transient `503` mid-rollout is not a reason to eject
the user. An error that arrives together with a cancelled context is swallowed
instead: it is just the interrupt surfacing. `Watch: true` is reserved for views
whose answer changes while you look at them; `TestWatchFlags` locks that set the
way `TestCurrentNSDefaultFlags` locks namespace scoping.

### The RunFunc contract

Every subcommand implements one signature (defined in `cli.go`):

```go
type RunFunc func(ctx context.Context, c kube.Clients, f kube.Flags, args []string, out io.Writer) error
```

It receives `kube.Clients` (a real clientset in production, a fake in tests),
the resolved `Flags`, positional args, and the output writer. It validates its
own required positional args (e.g. `on-node` returns a "requires a node" error).

`kube.Clients` embeds `kubernetes.Interface` and adds `Dynamic
dynamic.Interface`. The embedding is what keeps every view calling
`c.CoreV1()` unchanged and passable to the `kube.List*` helpers; `Dynamic` is
only for resources the typed clientset has no scheme for - CRDs such as Argo
Rollouts, read by `rollouts`, or cert-manager `Certificate`s, read by `certs`.
`Dynamic` is nil in tests that never touch a CRD, so a view must treat a missing
dynamic client as "CRD unavailable" rather than dereference it.
`Metadata metadata.Interface` lists objects without their payload: callers that
only need Secret names (`ingress`, the `secret` picker) go through
`kube.ListSecretMeta`, which falls back to the typed client when `Metadata` is
nil, as it is in tests.

### Completion (`complete.go`)

`complete.go` implements the cobra-compatible `__complete` protocol kubectl
invokes through the `completion/kubectl_complete-klens` shim. It completes
subcommand names, global flags, `--sort` columns (per the chosen command),
`--by-owner` where the registry allows it, and `--color` values - all derived
from the same `commands` registry. `completion install` writes the shim into
krew's bin dir (or `--dir`) and needs no cluster.

The command being completed is the first prior word that names one, skipping
the value of any flag that takes an argument (`valueFlags`, built from
`globalFlags` and `commandFlags`): in `-n secret` the word is a namespace, not
the `secret` command.

One completion does hit the cluster: after `-n` / `--namespace` it lists
namespaces, honouring a `--kubeconfig` or `--context` already typed on the line.
It is bounded by a 2s timeout and returns **no candidates and no message** on
any failure (no kubeconfig, no network, no list rights): completion output goes
to the shell's stdout, so an error would be pasted into the user's command line.

## Namespace defaulting

`Command.CurrentNSDefault` controls scoping and is **subtle enough to have a
guard test**:

- `true` + user passed neither `-n` nor `-A` → the dispatcher resolves the
  current kubeconfig namespace (`kube.Loader.CurrentNamespace`, i.e. the kubens/kubectx
  namespace) and sets `Flags.Namespace` before running.
- `false` → the command lists across all namespaces by default.

The authoritative set of `CurrentNSDefault: true` commands is locked by
`TestCurrentNSDefaultFlags` in `cli_test.go`. **Update that test's map whenever
you change a command's scoping** - it is the source of truth, and CI fails if
the registry and the map disagree.

### Resolving `-n` into a `Scope`

`kube.ResolveScope` (`internal/kube/scope.go`) runs once in the dispatcher,
after the current-namespace defaulting and before the command, for every command
that does not set `IgnoresNamespace`. It turns the raw `-n` value into
`Flags.Namespaces`, and it is strict on purpose - the behaviour it replaces was
printing an empty table for a typo, which reads as "nothing to report":

- a literal name → one `Get`; `NotFound` is an error, while a 403 trusts the
  literal, so a user with RBAC only inside their namespace can still run
  commands (the lists that follow are authoritative);
- a glob (`*`, `?`, `[`) → one namespace `List` filtered with `path.Match`, and
  an empty match is an error like an unknown name;
- `-A`, or no `-n` → nothing, no request.

`Flags.Scope()` turns the result into a `kube.Scope`, the value every namespaced
`List` helper takes. It falls back to `Flags.Namespace` when `Namespaces` is
empty, which is what lets a hand-built `kube.Flags{Namespace: "x"}` - every view
test - work without a dispatcher round trip.

`Flags.ScopeIsAll()` is the allocation-free form of that check, used by
`hideSystem`.

## The `kube` package

### Listing: paging and pushdown (`internal/kube/list.go`)

**Views never call the clientset's `List` directly.** They go through one
`kube.List<Kind>` wrapper per resource kind (`ListPods`, `ListNodes`,
`ListServices`, `ListIngresses`, `ListConfigMaps`, ... - `list.go` is the
inventory, plus `ListCustom` for a dynamic-client GVR). Each is one line over the
generic `typedScoped` (namespaced) or `typedCluster` pager, which feed a
generic `walk` that sets `Limit = ChunkSize` (2000; see its doc comment for
why not kubectl's 500) and follows the server's `continue` token until it
stops handing one out. Built-in kinds stream: `rawPage` (`wire.go`) issues the
GET on the group's REST client and decodes the protobuf body item by item,
dropping `metadata.managedFields` (and, for pods, every env entry without a
`valueFrom`: `decodePod` - extend it before a view reads env names or values),
and `walk` requests the next page as soon as
the current one's ListMeta is decoded (see
[performance](performance.md#streaming-decode-and-page-prefetch)). With a fake
clientset (no REST client), and for `ListCustom`/`ListSecretMeta`, they fall
back to the client's own `List` through `scoped`/`cluster`.
`walk` runs under its own cancelable context: when a page fails, the page
already requested ahead of it is canceled and frees its slot.
An unlimited `List` makes the apiserver materialize the whole collection in one
response, which spikes memory on both ends on a cluster with tens of thousands
of pods. Paging stays an implementation detail: callers get the full slice, and
a single-page collection is returned as the server's own slice with no copy.

Every namespaced helper takes a `kube.Scope` rather than a namespace string, and
`listScoped` dispatches on it: an all-namespaces or single-namespace scope takes
the original single-List path unchanged, while a glob-expanded scope fans out one
concurrent `List` per namespace and concatenates. Past `MaxNamespaceFanout` (16)
it falls back to a single cluster-wide List filtered locally, or keeps the
fan-out when that List is Forbidden: a user with rights namespace by namespace
still gets an answer. The measurement that picked 16 is in
[performance](performance.md#the-pattern-that-pays-lazy-and-narrowed-lists).

A view that needs one named secret calls `kube.GetSecret`, which counts against
`MaxInFlight` like any list. The wait for a slot (`acquireSlot`) gives up with
`ctx`, so a canceled call does not queue behind running requests.

On top of paging, eleven views push their filter **down to the apiserver** with
a field selector instead of listing everything and filtering in the loop:

| View              | Field selector                                                                             |
| ----------------- | ------------------------------------------------------------------------------------------ |
| `on-node`         | `spec.nodeName=<node>`                                                                     |
| `pending`         | `status.phase=Pending`                                                                     |
| `default-sa`      | `spec.serviceAccountName=default`                                                          |
| `node-ips <node>` | `metadata.name=<node>` (only when a node is named)                                         |
| `certs`           | `type=kubernetes.io/tls` on secrets                                                        |
| `secret <name>`   | `metadata.name=<name>` on secrets (only under `-A` or a glob, otherwise one `Get`)         |
| `secret` (piped)  | no selector: `ListSecretRows` asks for the server-side Table, so `data` is never fetched   |
| `netpol`          | `status.phase!=Failed,status.phase!=Succeeded`, plus `spec.hostNetwork=false` without `-n` |
| `max-pods`        | `status.phase!=Failed,status.phase!=Succeeded`                                             |
| `pods-per-node`   | `status.phase!=Failed,status.phase!=Succeeded`                                             |
| `spread`          | `status.phase!=Failed,status.phase!=Succeeded`                                             |
| `unused-config`   | `type!=helm.sh/release.v1,type!=kubernetes.io/service-account-token` on secrets            |

Pushdown only works for the [field selectors the apiserver actually
supports](../internal/view/fake_test.go) - `podFields` mirrors the pod set, and
nodes are indexed on `metadata.name` alone. An unsupported field matches nothing
rather than everything, so it fails silently: verify against a real cluster, and
see the Testing section for the fake that honors selectors.

### `Table` (`internal/kube/table.go`)

All columnar output goes through `kube.NewTable(out, painter, headers...)`.
`Row(cols...)` buffers rows; `Flush()` renders them. Two things make it robust:

- **ANSI-aware alignment.** Column widths are measured on _visible_ width
  (`stripANSI`), so colored cells still line up.
- **Named-column sort.** `SortBy(column)` sorts ascending by a header name at
  `Flush`, auto-detecting numeric columns so counts order by value. `SortRank`
  registers a custom key for a column whose alphabetical order is meaningless -
  used by verdict commands to order a `VERDICT` column worst-first.
  `SortQuantity` and `SortAge` do the same for columns of Kubernetes quantities
  (`250m`, `1Gi`) and ages (`3h20m`): a new column of either kind needs the call,
  or it sorts as text. Placeholders (`-`, `none`) sort first.
- **Sanitized cells.** `Row` escapes control characters and any escape sequence
  other than the `Painter`'s own colors: cell content is written by whoever can
  write to the cluster. `Multiline()` lets newlines and tabs through, for the
  one table that prints raw values (`secret <name> all`). A color code is the
  painter's own only when it carries the per-process `colorTag`, which `Row`
  strips: a color sequence coming from cluster data is escaped like any other.
  A painted string printed outside a `Table` must go through `paint.Escape`
  (or `EscapeMultiline`), or the tag reaches the terminal;
  `TestColorTagNeverPrinted` is the guard.
- **Cell width cap.** In a table of more than one row, a cell of a non-last
  column wider than `maxCellWidth` (300) is cut with `...` at `Flush`; sorting
  and filtering still see the full value.
- **Name filter.** `FilterBy(columns, names)` drops, at `Flush` and before the
  sort, every row where none of the columns matches one of the names
  (`path.Match` globs, ANSI stripped, except that `*` also crosses `/` and a
  pattern may match the last `/` segment alone). Absent columns or no names
  keep all rows.
- **Hidden rows.** `HideRows(column, hide, note)` drops, after the name filter,
  the rows whose cell matches `hide`, and writes a muted `N rows hidden <note>`
  line under the table so the drop is never silent.

Headers are bolded via the `Painter`. `kube.Label(painter, labels, keys...)` renders
the value of the first key present or a muted `<none>`.

### `Painter` (`internal/kube/color.go`)

`paint := kube.NewPainter(f)` yields a `Painter` whose methods
(`OK`/`Warn`/`Bad`/`Muted`/`Header`) wrap a string in ANSI color - or return it
unchanged when color is disabled or the string is empty. `Painter.Status`
classifies well-known status tokens (`Ready`/`Running` → green, `Pending` →
yellow, `CrashLoopBackOff`/`Unknown`/… → red).

Color is resolved **once** in the dispatcher into `Flags.Color`. Precedence
(`ResolveColor`): explicit `--color` > `KLENS_COLOR` > `NO_COLOR` > TTY
detection. `IsTTY` checks whether the writer is a terminal.

### kubeconfig plumbing (`internal/kube/client.go`)

`Loader.clientConfig` builds a deferred-loading `clientcmd.ClientConfig` from
the default loading rules plus the explicit `--kubeconfig` path and `--context`
override, and caches it per (path, context) so the dispatcher reads the
kubeconfig once for both the client and the namespace. `Client` builds the clientset and sets two things on the `rest.Config`:

- `Timeout` from `Flags.RequestTimeout` (`--request-timeout`, default 1m0s, `0`
  disables) - without it, a hung control plane hangs the command indefinitely,
  since nothing else sets a deadline.
- `QPS = -1`, which turns off client-go's client-side rate limiter. Its default
  (QPS 5 / Burst 10) is sized for a long-running controller and throttles the
  paged lists a one-shot command issues; `TestNoClientSideThrottling` in
  `client_test.go` guards it. See [performance.md](performance.md#client-configuration)
  for the measurements.

`Loader.CurrentNamespace` reads the active context's namespace (defaulting to
`default`).

> **Protobuf is already the default - do not "optimise" it.** Setting
> `ContentType`/`AcceptContentTypes` to protobuf on the config is a **no-op**: the
> typed clientset negotiates it on its own. Measured over every pod on a 6300-pod
> cluster, the default transfers 85.7 MiB in 3.0s and the response comes back as
> `application/vnd.kubernetes.protobuf`, versus 116.5 MiB in 5.4s with JSON
> forced. `client.go` carries a comment with these numbers for the same reason.

> **client-go auth providers.** `main.go` blank-imports
> `k8s.io/client-go/plugin/pkg/client/auth` to register the non-static auth
> providers (`oidc`, `gcp`, `azure`); exec-based auth is handled by client-go's
> core. Without that import, clusters authenticating via OIDC fail with
> `no Auth Provider found for name "oidc"`.

## The verdict-command pattern

`pdb`, `hpa`, `spread`, `probes`, `qos`, `svc-backends`, `rollouts`, `ingress`,
`terminating`, `pvc-unused`, `pvc-resize`, `pv-orphan`, `certs` and `pending`
share a shape (see
[`internal/view/pdb.go`](../internal/view/pdb.go) as the reference):

1. List the resource, then classify each item with a pure `xVerdict(...)`
   function returning `(verdict, severity)`. The rules are **total** (first match
   wins, a default catch-all), so a verdict is always produced.
2. Severity is one of `ok`/`warn`/`bad`/`muted`, mapped to a `Painter` method by
   `sevPaint`.
3. The `VERDICT` cell is colored by severity. Rows are pre-sorted with
   `byNsName` as a tiebreak, then `flushVerdicts(t, f.Sort, worstFirst...)`
   ranks `VERDICT` and defaults to risk order so the riskiest rows sit nearest
   the prompt.

A design principle to preserve: **a control that exists but gives zero
protection must read as bad, not OK** - e.g. a PDB with `DesiredHealthy == 0` on
a multi-replica workload is `NO-GUARD` (red), because a drain can evict every
replica at once. See `pdbVerdict` for the canonical example.

Shared helpers (`flushVerdicts`, `byNsName`, `sevPaint`, `verdictRank`) live in
[`internal/view/verdict.go`](../internal/view/verdict.go); `pdb`, `hpa`,
`spread`, `probes`, `qos`, `svc-backends`, `rollouts`, `ingress`,
`terminating`, `pvc-unused`, `pvc-resize`, `pv-orphan` and `certs` reuse them.
`pending` renders a plain `REASON` column and only needs `SortBy`. `netpol` has
two verdict columns, so `flushNetpol` registers a rank on both `INGRESS` and
`EGRESS` instead of calling `flushVerdicts`.

## Shared view helpers (`internal/view/view.go`)

- `eachContainer(spec)` / `eachContainerStatus(p)` iterate a pod's containers in
  startup order - **init, then app, then ephemeral** - each tagged with its kind
  (`app`/`init`/`eph`, surfaced as the `KIND` column). Pod views must use these
  rather than walking `p.Spec.Containers`: init containers carry the same
  security context, images and resource requests as app containers, and walking
  only `spec.containers` is exactly the blind spot that made `privileged` report
  "clean" on a privileged init container.
- `hideSystem(t, f)` drops system-namespace rows (`systemPrefixes`) **only from
  the cluster-wide (`-A`) listing**, unless `--include-system`, through
  `Table.HideRows`: applied at `Flush` after `FilterBy`, so the "N rows hidden"
  footer counts only rows the user would have seen. An explicit
  `-n kube-system` must still return rows.
- `nodeStatus(n)` returns `Ready` / `NotReady` / `Unknown`. `Unknown` is kept
  distinct on purpose: it means the kubelet stopped reporting altogether (the
  state that starts the eviction clock), not a kubelet answering unready.
- `bothLists(ctx, listA, listB)` runs two independent list calls concurrently,
  cancels the other when one fails, and returns the first real error.
  `max-pods` and `spread` each need nodes _and_ pods with no dependency between
  them; issued in sequence, the smaller list's latency is
  pure addition (measured ~14% and ~10% of total on a 6300-pod cluster).
  `kube.Concurrent(ctx, fns...)` is the n-way form. `builtinWorkloads.listers` and
  `optionalCRD` supply the calls shared by `--by-owner`, `rollouts`,
  `unused-config` and `certs`. `workloadTemplates` adds Jobs, CronJobs and Argo
  Rollouts, and its `specs()` yields every pod template: use it when a view must
  know what a pod _could_ reference while none runs (`unused-config`,
  `pvc-unused`).
- `tolerateForbidden(list, err)` turns a refused list into an empty one, for a
  list that only adds detail: `spread` reads nodes that way, `terminating` nodes
  and namespaces, so a namespaced role loses the zone, the blocker or the
  namespace rows, not the table.
- `finished(p)` / `activePodsSelector` are the two halves of "skip Failed and
  Succeeded pods"; `isSidecar(init)` spots a native sidecar, which counts as a
  long-running container in `probes`. `steadyContainers(spec)` (`qos.go`) yields
  the app containers plus those sidecars, for a view about the running pod.
- `nodeTable(ctx, c, f, out, headers, row)` renders one row per node for the
  node inventory views; `renderNodes` is the same for a caller that lists the
  nodes itself (`node-ips`).
- `qtyOrNone(paint, rl, name)` renders a resource quantity or a muted `none`;
  `appendCPUMem` appends the cpu/memory pair of two lists, `orMutedDash` mutes
  an empty cell, `objKey` and `claimRefs` give allocation-free map keys.

## The `--by-owner` source switch (`internal/view/byowner.go`)

Six views (`reqlim`, `no-limits`, `no-requests`, `images`, `probes`, `qos`) set
`ByOwner: true` in the registry and fetch through `podsForView` instead of
`kube.ListPods`. Without the flag it _is_ `ListPods`; with it, `workloadPods`
lists Deployments, StatefulSets, DaemonSets, Argo Rollouts, Strimzi PodSets and
CloudNativePG Clusters concurrently (`kube.Concurrent`) and turns each into a
**synthetic pod**: Namespace/Name from the controller, `Spec` its pod template,
`Status` left zero. The row then flows through the view's normal per-container
loop unmodified - which is why a view qualifies only if it reads nothing but the
container spec. `TestByOwnerFlags` locks that set. The user-facing semantics
(desired spec vs. running pods) live in
[quickstart.md](quickstart.md#by-owner---by-owner); the measurements live in
[performance.md](performance.md#ask-the-controllers-not-the-pods).

Four mechanics to preserve when adding a kind:

- **Templates are not defaulted.** The apiserver copies a missing request from
  its limit on a pod, not on a template, so `syntheticPod` does it
  (`defaultRequests`). Build the pod through it, or `no-requests` and `qos`
  disagree with the running pods. An Argo Rollout using `workloadRef` takes the
  template of the Deployment it names, and has no row when that cannot be read.
- **In-process annotations, never sent anywhere.** The replica count rides on
  `klens.io/replicas` (`replicasAnnotation`, read back by `replicasOf`) because
  a synthetic pod has no `Status` to carry it. Nothing writes these objects to an
  apiserver.
- **Honest gaps, not inferred ones.** A kind that cannot answer a view lists the
  aspects it cannot speak for in `klens.io/unknown` (`unknownAnnotation`); views
  gate on `specKnows(p, aspect)` and skip the row. A CNPG `Cluster` exposes only
  `instances` and `resources`, so it is `probes,images` unknown while the
  resource columns and the QoS class stay correct.
- **A missing CRD is not an error.** `absentCRD(err)` swallows no-match,
  `NotFound` _and_ `Forbidden`, so a cluster without Argo Rollouts / Strimzi /
  CNPG / cert-manager installed - or a user without rights on them - still gets
  a table of the built-in kinds instead of a failure. `certs` uses the same
  helper for its cert-manager read. Strimzi is tried at `v1` then the legacy
  `v1beta2`. `kube.ListCustom` returns nothing on a nil `Dynamic`, which is how
  these paths survive tests that never wire a dynamic client.

The set of kinds is closed and the set of pod-owning controllers is not, so a
workload owned by any other custom resource simply has no row under the flag.

## Cross-cloud node labels (`internal/view/nodelabels.go`)

The `nodes` view answers "which pool, which class, spot or on-demand?" from node
labels, and every cloud spells those differently. `nodelabels.go` holds that
mapping in three ordered tables - `nodePoolLabels`, `computeClassLabels`,
`provisioningLabels` - read by `kube.Label` (first key present wins) and
`nodeProvisioning` (first key whose _value_ is recognised wins). The `CLASS`
cell goes through `nodeClass(paint, labels)` rather than `kube.Label` directly,
because two views print it (`nodes`, `node-ips`): adding a class label key to
`computeClassLabels` must reach both, not just the one being edited. Order is the
whole design, so append rather than reorder: GKE's boolean `gke-spot` /
`gke-preemptible` are checked before `gke-provisioning`, which only exists on
GKE 1.25.5+ nodes, and on AKS `kubernetes.azure.com/priority` comes before the
deprecated `kubernetes.azure.com/scalesetpriority` (which maps `spot` only - a
regular AKS node carries no priority label and reaches `on-demand` through the
inference below).

Three rules the tables encode, worth keeping when adding a cloud:

- **Never guess.** `nodeProvisioning` returns `""` when no cloud label at all is
  present, and the caller draws a muted `<none>`. Reporting `on-demand` for a
  node klens knows nothing about would be a confident wrong answer.
- **But do infer the unlabeled default.** On-demand is usually implicit - an AKS
  "regular" node carries no `scalesetpriority` label - so a node bearing _any_
  label from a known cloud namespace (`cloudLabelPrefixes`) resolves to
  `on-demand` rather than unknown.
- **`CLASS` stays empty off GKE.** Only GKE has a real compute class (Autopilot
  built-ins and custom ComputeClasses); synthesizing one from an AWS instance
  family or an Azure pool name would invent a distinction that does not exist.

Values are normalized into one lowercase vocabulary (`spot`, `preemptible`,
`on-demand`, `capacity-block`, `reserved`) so `--sort provisioning` groups the
same thing across clouds. `paintProvisioning` in
[`nodes.go`](../internal/view/nodes.go) colors it: green `on-demand`, yellow
`spot`/`preemptible`, unstyled for the rest - the healthy common state is
colored too, not only the anomaly.

## Adding a subcommand

1. Create `internal/view/<name>.go` implementing the `RunFunc` signature; build
   output with `kube.NewTable`/`kube.Label`. Validate required positional args
   inside the func. Fetch through the `kube.List*` helpers (never the clientset
   directly, or you lose paging), push any filter the apiserver can evaluate
   into the `ListOptions` field selector, and **do not issue a list until you
   know the view needs it** - `pvc-resize` and `ingress` return early before
   fetching pods / Services+Secrets, which is the single biggest win available
   (see [performance.md](performance.md#the-pattern-that-pays-lazy-and-narrowed-lists)).
   Enumerate containers via
   `eachContainer`/`eachContainerStatus`. **Iterate API objects by index, not by
   value** - `for i := range pods { p := &pods[i] }`, and take `*corev1.Pod` in
   helpers. gocritic's `performance` tag is enabled in `.golangci.yml` and fails
   CI on `for _, p := range pods`, because `corev1.Pod` is 1192 bytes (`Node` 768,
   `Container` 408). Two things this rule deliberately does _not_ cover:
   `hugeParam`'s threshold is raised to 256 so `kube.Flags` (104 B) and `cli.App`
   (96 B) stay by-value - they are threaded through every `RunFunc` by design and
   copied once per process, and making them pointers would invite mutation of
   shared flags for nothing. And it is not a speed optimisation: measured on a
   6400-pod cluster the conversion was inside run-to-run noise, since wall time
   is apiserver-bound and loop copies never reach peak RSS. It exists to stop the
   copy from being reintroduced where it _would_ matter - a long-lived slice of
   Pods, or a nested loop.
2. Register it in the `commands` slice in `internal/cli/cli.go`:
   - set `CurrentNSDefault: true` if it should scope to the current namespace
     (and update `TestCurrentNSDefaultFlags`);
   - set `SortColumns` to the lowercased headers to enable `--sort`, then call
     `t.SortBy(f.Sort)` in the view. `TestSortColumnsMatchHeaders` guards that
     those columns actually exist as headers;
   - set `NameColumns` to the lowercased headers positional names match, and
     call `t.FilterBy(f.NameColumns, f.Names)` before `Flush` (or set `OwnArgs`
     if the command reads its args itself). `TestNameColumnsMatchHeaders` guards
     the columns;
   - set `Watch: true` only if the view's answer changes while you watch it (and
     update `TestWatchFlags`);
   - set `ByOwner: true` only if the view's rows are pod _spec_ and nothing else,
     fetch through `podsForView`, and update `TestByOwnerFlags`. A view of
     runtime state would hide the one pod that differs from its template.
3. Add a `_test.go` next to it. Completion, `--help`, and dispatch are all
   registry-driven - no extra wiring.
4. To color cells, build `paint := kube.NewPainter(f)`, wrap status cells
   (`paint.OK/Warn/Bad/Muted` or `paint.Status`), and pass `paint` to
   `kube.NewTable`. **Name the painter `paint`, not `p`**, to avoid shadowing the
   `p` pod loop variable. Color is off in tests (they pass `kube.Flags{}`), so
   plain-output assertions stay byte-identical - add separate `...Color` tests.
5. Update the docs before committing - all of the ones the change reaches, not
   just the README:
   - `README.md`'s usage section (repo convention);
   - the command catalog in [quickstart.md](quickstart.md);
   - the [pushdown table](#listing-paging-and-pushdown-internalkubelistgo) above
     if the view pushes a field selector down;
   - the [Testing](#testing) section if you touch the shared fake helpers.

   A note that names a helper which no longer exists sends the next reader
   hunting for a dead symbol, so treat a rename as a doc change too.

## Testing

Tests use `k8s.io/client-go/kubernetes/fake.NewClientset(objs...)`, run the
command against a `bytes.Buffer`, and assert on substrings. Dispatcher tests in
`cli_test.go` inject a fake client + an observable `Namespace` resolver and
inspect `clientset.Actions()` to assert the namespace a list was scoped to
(see `listedNamespace` and the `reqlim` tests). Because color is off under
`kube.Flags{}`, plain-output assertions are byte-stable across the color
feature.

`fake.NewClientset` **ignores field selectors** - it returns every object
regardless - so a view that pushes filtering down would pass its test no matter
what it asked for. `internal/view/fake_test.go` supplies both halves of that
contract: `newClientsetWithFieldSelectors` installs list reactors (pods and
nodes) that apply the selector the way the apiserver would, and
`assertFieldSelector(t, c, resource, want)` asserts the view issued exactly one
list of that resource carrying the expected selector. Use both when adding or
changing a pushdown view. A new resource kind needs one
`addFieldSelectorReactor` line plus a `filter<Kind>` mirroring the fields the
apiserver indexes for it.

## Where to change what

| You want to…                                    | Touch                                                                                                            |
| ----------------------------------------------- | ---------------------------------------------------------------------------------------------------------------- |
| Add/rename a command                            | `commands` slice in `internal/cli/cli.go` (+ its view file + test)                                               |
| Add a global flag                               | `globalFlags` table in `cli.go` (drives registration _and_ help)                                                 |
| Change a command's namespace scope              | `CurrentNSDefault` in the registry + `TestCurrentNSDefaultFlags`                                                 |
| Fetch a new resource kind / change paging       | `internal/kube/list.go`                                                                                          |
| Change table alignment/sorting                  | `internal/kube/table.go`                                                                                         |
| Add a behavior applied to every table at flush  | every flush path: `t.Flush`, `flushVerdicts`, `flushNetpol`, `renderAutoscalerStatus`, `renderNodes`/`nodeTable` |
| Change colors / color precedence                | `internal/kube/color.go`                                                                                         |
| Change kubeconfig/context resolution            | `internal/kube/client.go`                                                                                        |
| Change request bounds / interrupts              | `cfg.Timeout` in `client.go` + the exit-code switch in `cli.go`                                                  |
| Change the watch loop / which commands watch    | `internal/cli/watch.go` + `Watch` in the registry + `TestWatchFlags`                                             |
| Add/adjust a health verdict                     | the command's `xVerdict` in `internal/view/<name>.go`                                                            |
| Add a controller kind to `--by-owner`           | `internal/view/byowner.go` (+ `unknownAnnotation` for what it cannot answer)                                     |
| Support another cloud's node-pool / spot labels | the ordered tables in `internal/view/nodelabels.go`                                                              |
| Change completion behaviour                     | `internal/cli/complete.go`                                                                                       |

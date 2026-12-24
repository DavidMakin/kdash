# kdash

[![Release](https://img.shields.io/github/v/release/DavidMakin/kdash?style=flat&label=release)](https://github.com/DavidMakin/kdash/releases/latest)
![Coded with AI](https://img.shields.io/badge/Coded_with-AI-8a2be2?style=flat)

A terminal dashboard that shows how every Kubernetes cluster in your kubeconfig is doing, and what is wrong.

<table><tr>
<td align="center"><img src="docs/screenshots/dashboard.png" width="400" alt="Clusters, issues and events"><br><sub><b>Clusters, issues and events</b></sub></td>
<td align="center"><img src="docs/screenshots/issue.png" width="400" alt="An opened issue with a search"><br><sub><b>An opened issue</b></sub></td>
<td align="center"><img src="docs/screenshots/keys.png" width="400" alt="The key reference"><br><sub><b>Keys</b></sub></td>
</tr></table>

It only reads. See [What kdash asks the clusters](#what-kdash-asks-the-clusters).

## Install

Needs Go 1.27 or newer. `kubectl` is needed to open an issue (describe, logs, events).

Download a binary for Linux or macOS from the [latest release](https://github.com/DavidMakin/kdash/releases/latest), or build it:

```sh
make install          # builds into ~/.local/bin
make release          # linux and darwin binaries, amd64 and arm64, in dist/
```

## Run

```sh
kdash                      # live view of one context per cluster
kdash -n 30s               # refresh every 30s (default 1m, minimum 5s)
kdash -theme nord          # terminal, dracula, nord or gruvbox
kdash -tool sofka          # what the K key opens: k9s or sofka
kdash -once                # print the report once and exit
kdash prod staging         # only the named contexts
kdash -version             # also --version and -v
```

When several contexts point at the same cluster, kdash uses the one with the shortest name.

## Screen

- **clusters**: one row per cluster with Kubernetes version, node and pod health, average node CPU and memory,
  node churn (`+3 −2`: nodes created and removed in the last hour), error and warning counts, and a sparkline
  of the issue count over the last refreshes.
- **issues**: every problem found, errors first. `new` marks an issue for three refreshes after it first appears.
- **events**: `Warning` events from all clusters, newest first, grouped by namespace, object kind and reason.

If every cluster rejects your credentials, the clusters box says so and names the command to log in again.

## Keys

Press `?` in kdash for the same list.

| Key | Does |
| --- | --- |
| `↑` `↓` `j` `k` `pgup` `pgdn` `space` `g` `home` `G` `end` | move through the issues |
| `enter` | open the selected issue |
| `/` | filter issues and events by text; `esc` clears it |
| `tab` `shift+tab` | show one cluster at a time |
| `e` | errors only |
| `m` | mute: the issue, its kind in the namespace, the namespace, or the kind in the cluster. On a muted issue, unmute |
| `M` | show muted issues |
| `P` | hide test namespaces |
| `w` | hide or show the events panel |
| `v` | group events, or list them one by one |
| `N` | desktop notifications on or off |
| `t` | theme menu: `↑` `↓` preview, `enter` keeps and saves, `esc` restores |
| `K` | open the selection's cluster and namespace in k9s or sofka; kdash resumes when it exits |
| `T` | choose which of the two `K` opens |
| `y` | copy the `kubectl` command for the selection |
| `r` | refresh now |
| `?` | all keys, and the version |
| `q` `ctrl+c` | quit; `esc` quits too once the filter is clear |

In an open issue:

| Key | Does |
| --- | --- |
| `d` `l` `p` `e` | describe, logs, logs of the previous container run, events |
| `f` | follow the logs: streams `kubectl logs -f` until you press `f` again or leave |
| `/` | search the text; `n` `N` next and previous match; `esc` clears the search. Colour codes in logs are removed |
| `K` `y` | k9s or sofka, copy the `kubectl` command |
| `↑` `↓` `j` `k` `pgup` `pgdn` `space` | scroll |
| `←` `→` | pan long lines |
| `esc` `q` `enter` `backspace` | back |

## What counts as a problem

| Object | Error | Warning |
| --- | --- | --- |
| Cluster | a required list cannot be fetched (`DOWN` when unreachable, `ERROR` otherwise) | |
| Node | not Ready | memory, disk or PID pressure; cordoned; CPU or memory above 90% of allocatable; kubelet behind the control plane |
| Pod | a container stuck waiting (`CrashLoopBackOff`, `ImagePullBackOff`, ...); Pending for over 5 minutes | restarted in the last hour; not ready for over 5 minutes; Failed or Evicted; a container over 90% of its memory limit |
| Deployment | nothing available; rollout stuck (`ProgressDeadlineExceeded`) | fewer available than wanted |
| StatefulSet, DaemonSet | nothing available | fewer available than wanted |
| HPA | | cannot scale for over 5 minutes (for example it cannot read metrics); at its maximum replicas |
| PVC | Pending for over 5 minutes; Lost | volume over 90% full |
| Job | failed, unless a CronJob owns it | |
| CronJob | | the last run did not succeed; a run is more than 10 minutes overdue |
| Certificate (cert-manager) | not Ready | renewal more than an hour overdue; without a renewal time, expiry within 14 days |

Pods with the same owner and problem are shown as one row with a count.

Everything except the first seven lists is optional: a cluster without metrics-server, cert-manager or access to
node stats shows `-` or simply has no such rows.

## Config

`~/.config/kdash/config.json`. kdash writes it when you change a setting, and refuses to start if it is not
valid JSON rather than overwrite it.

| Field | Meaning |
| --- | --- |
| `theme` | the chosen theme. `-theme`, then `KDASH_THEME`, take precedence |
| `muted` | mute rules, see below |
| `hide_test` | whether test namespaces are hidden (`P`) |
| `hide_namespaces` | regular expression for a test namespace. Default `(^\|-)(test\|dev\|staging\|sandbox)$` |
| `notify` | whether to send desktop notifications (`N`) |
| `tool` | `k9s` or `sofka` for the `K` key, set with `T`. Default: the first one installed. `-tool` takes precedence |

A mute rule is `cluster|kind|namespace|name`. Each field may be a shell glob, so rules you write by hand can be
broader than the menu's:

```json
{ "muted": ["*|Certificate|*-test|*", "prod|Job|scanner|*"] }
```

A rule ignores the problem text, so it survives the text changing. `m` on a muted issue removes every rule that
matches it, broad ones included, and says which. kdash reads the file only when it starts, so edit it while
kdash is not running.

Notifications use `notify-send`. One is sent per cluster refresh when an error appears that was not there on the
previous refreshes, is not muted, and is not in a test namespace. A warning that becomes an error counts, and so
does a cluster that stops answering. Nothing is sent for what a cluster's first refresh finds.

## What kdash asks the clusters

kdash talks to the API server itself, with the credentials of each kubeconfig context. It sends only `GET` requests:

| Request | For |
| --- | --- |
| `/api/v1/nodes`, `/api/v1/pods`, `/apis/apps/v1/{deployments,statefulsets,daemonsets}`, `/apis/batch/v1/{jobs,cronjobs}` | the health rules (required) |
| `/apis/autoscaling/v2/horizontalpodautoscalers`, `/api/v1/persistentvolumeclaims` | HPA and PVC rules |
| `/api/v1/events` filtered to `type=Warning` | the events panel |
| `/api/v1/events` filtered to `reason=RemovingNode` | node churn |
| `/apis/metrics.k8s.io/v1beta1/{nodes,pods}` | CPU and memory |
| `/version` | the Kubernetes version |
| `/apis/cert-manager.io/v1/certificates` | certificate rules |
| `/api/v1/nodes/<node>/proxy/stats/summary` | volume usage, only for nodes running a pod that mounts a PVC |

The last three are fetched on a cluster's first successful refresh and on every tenth refresh after that.

A credential helper such as `aws eks get-token` runs once per cluster and its token is reused until it expires.
While the helper fails it runs once per refresh. A cluster that does not answer within 90 seconds is reported as timed out.

Opening an issue runs `kubectl describe`, `kubectl logs` or `kubectl events --for`. The `K` key starts k9s or
sofka, which are separate tools with their own permissions.

## About

kdash is a single Go binary built on [Bubble Tea](https://github.com/charmbracelet/bubbletea) and
[client-go](https://github.com/kubernetes/client-go). It reads clusters and never changes them.
`kdash -version` and the `?` overlay show the version you are running. Releases are on the
[releases page](https://github.com/DavidMakin/kdash/releases).

## Develop

```sh
make lint test
```

Pushing a tag such as `v0.1.0` runs the release workflow: it tests, builds the binaries and publishes them.

The screenshots come from made-up clusters served by `docs/demo`. `make screenshots` regenerates them
(needs `uv`). To try kdash against the same clusters:

```sh
go run ./docs/demo -kubeconfig /tmp/kdash-demo.yaml &
KUBECONFIG=/tmp/kdash-demo.yaml kdash
```

`kube.go` holds the health rules and the `kubectl` commands, `fetch.go` the API requests, `main.go` the state and
key handling, `view.go` the drawing, `config.go` the config file.

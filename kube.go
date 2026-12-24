package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

const (
	sevErr = iota
	sevWarn
)

const (
	grace         = 5 * time.Minute
	restartWindow = time.Hour
	churnWindow   = time.Hour
	cronGrace     = 10 * time.Minute
	certWarning   = 14 * 24 * time.Hour
	renewGrace    = time.Hour
	busyPercent   = 90
	maxEvents     = 200
	maxLogLines   = 5000
)

type condition struct {
	Type, Status, Reason string
	LastTransitionTime   time.Time
}

type containerStatus struct {
	RestartCount int
	State        struct {
		Waiting *struct{ Reason string }
	}
	LastState struct {
		Terminated *struct {
			Reason     string
			FinishedAt time.Time
		}
	}
}

type object struct {
	Kind     string
	Metadata struct {
		Name, Namespace   string
		CreationTimestamp time.Time
		OwnerReferences   []struct{ Kind, Name string }
	}
	Spec struct {
		Replicas, MinReplicas        *int
		MaxReplicas                  int
		Unschedulable, Suspend       bool
		Schedule, TimeZone, NodeName string
		Containers                   []struct {
			Name      string
			Resources struct{ Limits map[string]string }
		}
		Volumes []struct {
			PersistentVolumeClaim *struct{ ClaimName string }
		}
	}
	Status struct {
		Phase, Reason                                                                              string
		Conditions                                                                                 []condition
		InitContainerStatuses, ContainerStatuses                                                   []containerStatus
		AvailableReplicas, ReadyReplicas, DesiredNumberScheduled, NumberAvailable, CurrentReplicas int
		NodeInfo                                                                                   struct{ KubeletVersion string }
		Allocatable                                                                                map[string]string
		LastScheduleTime, LastSuccessfulTime, NotAfter, RenewalTime                                time.Time
		// Active is a count on a Job and a list on a CronJob.
		Active json.RawMessage
	}
}

type issue struct {
	sev                                     int
	cluster, kind, namespace, name, problem string
	// target is the object to describe when name is a group label, as it is for pods grouped by owner.
	target string
}

type event struct {
	cluster, namespace, kind, name, reason, message string
	count                                           int
	last                                            time.Time
}

// usage is CPU in millicores and memory in bytes.
type usage struct{ cpu, mem int64 }

type metrics struct {
	nodes map[string]usage
	// pods maps "namespace/name" to the memory each container uses, in bytes.
	pods map[string]map[string]int64
}

// snapshot is what one refresh learned about a cluster. Everything but items may be empty.
type snapshot struct {
	items   []object
	version string
	metrics metrics
	// volumes maps a PVC's "namespace/name" to how full it is, in percent.
	volumes map[string]int
	// removed counts the nodes deleted within churnWindow.
	removed int
}

// stats.cpu and stats.mem are averages over the nodes that report usage, or -1 when none does.
type stats struct{ nodes, nodesOK, pods, podsOK, cpu, mem, added, removed int }

// found is a rule's verdict on one object; an empty problem means healthy.
type found struct {
	sev     int
	problem string
}

func (o object) condition(kind string) condition {
	for _, c := range o.Status.Conditions {
		if c.Type == kind {
			return c
		}
	}
	return condition{}
}

func (o object) key() string { return o.Metadata.Namespace + "/" + o.Metadata.Name }

// minor extracts 36 from "v1.36.5-eks-91f89a9", or -1.
func minor(version string) int {
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		return -1
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil {
		return -1
	}
	return n
}

// nodeIssues takes use in percent of the node's allocatable resources.
func nodeIssues(o object, serverVersion string, use usage, hasUsage bool) (all []found) {
	if o.condition("Ready").Status != "True" {
		all = append(all, found{sevErr, "NotReady"})
	}
	for _, kind := range []string{"MemoryPressure", "DiskPressure", "PIDPressure"} {
		if o.condition(kind).Status == "True" {
			all = append(all, found{sevWarn, kind})
		}
	}
	if o.Spec.Unschedulable {
		all = append(all, found{sevWarn, "cordoned"})
	}
	if hasUsage && use.cpu > busyPercent {
		all = append(all, found{sevWarn, fmt.Sprintf("cpu %d%%", use.cpu)})
	}
	if hasUsage && use.mem > busyPercent {
		all = append(all, found{sevWarn, fmt.Sprintf("memory %d%%", use.mem)})
	}
	kubelet, server := minor(o.Status.NodeInfo.KubeletVersion), minor(serverVersion)
	if kubelet >= 0 && server >= 0 && kubelet < server {
		all = append(all, found{sevWarn, fmt.Sprintf("kubelet 1.%d behind control plane 1.%d", kubelet, server)})
	}
	return all
}

// podIssue takes memory as bytes used per container name.
func podIssue(o object, memory map[string]int64, now time.Time) found {
	if o.Status.Phase == "Failed" {
		return found{sevWarn, cmp.Or(o.Status.Reason, "Failed")}
	}
	containers := append(append([]containerStatus{}, o.Status.InitContainerStatuses...), o.Status.ContainerStatuses...)
	for _, c := range containers {
		if w := c.State.Waiting; w != nil && w.Reason != "" && w.Reason != "ContainerCreating" && w.Reason != "PodInitializing" {
			return found{sevErr, w.Reason}
		}
	}
	if age := now.Sub(o.Metadata.CreationTimestamp); o.Status.Phase == "Pending" && age > grace {
		// The age stays out of the text so replicas of different ages group into one row.
		return found{sevErr, "Pending (" + cmp.Or(o.condition("PodScheduled").Reason, "starting") + ")"}
	}
	for _, c := range containers {
		if t := c.LastState.Terminated; t != nil && !t.FinishedAt.IsZero() && now.Sub(t.FinishedAt) < restartWindow {
			return found{sevWarn, fmt.Sprintf("restarted: %s (x%d)", t.Reason, c.RestartCount)}
		}
	}
	if ready := o.condition("Ready"); o.Status.Phase == "Running" && ready.Status == "False" {
		since := ready.LastTransitionTime
		if since.IsZero() {
			since = o.Metadata.CreationTimestamp
		}
		if now.Sub(since) > grace {
			return found{sevWarn, "not ready"}
		}
	}
	for _, c := range o.Spec.Containers {
		// The percentage stays out of the text so replicas group into one row.
		if limit := quantity(c.Resources.Limits["memory"], false); limit > 0 && memory[c.Name]*100 > limit*busyPercent {
			return found{sevWarn, fmt.Sprintf("memory over %d%% of limit", busyPercent)}
		}
	}
	return found{}
}

func workloadIssue(o object) found {
	want, have := 1, o.Status.ReadyReplicas
	if o.Spec.Replicas != nil {
		want = *o.Spec.Replicas
	}
	switch o.Kind {
	case "DaemonSet":
		want, have = o.Status.DesiredNumberScheduled, o.Status.NumberAvailable
	case "Deployment":
		have = o.Status.AvailableReplicas
	}
	if have == 0 && want > 0 {
		return found{sevErr, fmt.Sprintf("0/%d available", want)}
	}
	// A stuck rollout can leave the old pods serving, so availability alone would call it healthy.
	if progress := o.condition("Progressing"); progress.Status == "False" && progress.Reason == "ProgressDeadlineExceeded" {
		return found{sevErr, "rollout stuck"}
	}
	if have < want {
		return found{sevWarn, fmt.Sprintf("%d/%d available", have, want)}
	}
	return found{}
}

func hpaIssue(o object, now time.Time) found {
	// New pods report no metrics for a while, so a rollout trips this condition briefly.
	if active := o.condition("ScalingActive"); active.Status == "False" && active.Reason != "ScalingDisabled" && now.Sub(active.LastTransitionTime) > grace {
		return found{sevWarn, "cannot scale: " + active.Reason}
	}
	fixed := o.Spec.MinReplicas != nil && *o.Spec.MinReplicas == o.Spec.MaxReplicas
	limited := o.condition("ScalingLimited")
	if !fixed && o.Spec.MaxReplicas > 0 && o.Status.CurrentReplicas >= o.Spec.MaxReplicas && limited.Status == "True" && limited.Reason == "TooManyReplicas" {
		return found{sevWarn, fmt.Sprintf("at max replicas (%d)", o.Spec.MaxReplicas)}
	}
	return found{}
}

// pvcIssue takes full as the volume's fill in percent, when known.
func pvcIssue(o object, full int, known bool, now time.Time) found {
	switch {
	case o.Status.Phase == "Lost":
		return found{sevErr, "Lost"}
	case o.Status.Phase == "Pending" && now.Sub(o.Metadata.CreationTimestamp) > grace:
		return found{sevErr, "Pending"}
	case known && full > busyPercent:
		return found{sevWarn, fmt.Sprintf("volume %d%% full", full)}
	}
	return found{}
}

func jobIssue(o object) found {
	// A CronJob keeps its last failed Job around after later runs succeed, so cronIssue judges those.
	if len(o.Metadata.OwnerReferences) > 0 && o.Metadata.OwnerReferences[0].Kind == "CronJob" {
		return found{}
	}
	if failed := o.condition("Failed"); failed.Status == "True" {
		return found{sevErr, strings.TrimSuffix("failed: "+failed.Reason, ": ")}
	}
	return found{}
}

func cronIssue(o object, now time.Time) found {
	if o.Spec.Suspend {
		return found{}
	}
	last := o.Status.LastScheduleTime
	running := len(o.Status.Active) > 0 && string(o.Status.Active) != "null" && string(o.Status.Active) != "[]"
	if !last.IsZero() && !running && o.Status.LastSuccessfulTime.Before(last) && now.Sub(last) > cronGrace {
		return found{sevWarn, "last run did not succeed"}
	}
	schedule, err := cron.ParseStandard(o.Spec.Schedule)
	if err != nil {
		return found{}
	}
	zone := time.UTC
	if loaded, err := time.LoadLocation(o.Spec.TimeZone); err == nil && o.Spec.TimeZone != "" {
		zone = loaded
	}
	from := last
	if from.IsZero() {
		from = o.Metadata.CreationTimestamp
	}
	// Next is zero for a date that never comes, such as 31 February on a manually triggered CronJob.
	if due := schedule.Next(from.In(zone)); !due.IsZero() && now.Sub(due) > cronGrace {
		return found{sevWarn, "missed run due " + due.UTC().Format("02 Jan 15:04 UTC")}
	}
	return found{}
}

func certIssue(o object, now time.Time) found {
	if ready := o.condition("Ready"); ready.Status != "True" {
		return found{sevErr, strings.TrimSuffix("not ready: "+ready.Reason, ": ")}
	}
	// Short-lived certificates are always close to expiry, so an overdue renewal is the signal when cert-manager reports one.
	if renewal := o.Status.RenewalTime; !renewal.IsZero() {
		if late := now.Sub(renewal); late > renewGrace {
			return found{sevWarn, "renewal overdue by " + age(late)}
		}
		return found{}
	}
	if left := o.Status.NotAfter.Sub(now); !o.Status.NotAfter.IsZero() && left < certWarning {
		return found{sevWarn, fmt.Sprintf("expires in %dd", max(int(left.Hours()/24), 0))}
	}
	return found{}
}

func podOwner(o object) string {
	if len(o.Metadata.OwnerReferences) == 0 {
		return o.Metadata.Name
	}
	ref := o.Metadata.OwnerReferences[0]
	if i := strings.LastIndex(ref.Name, "-"); ref.Kind == "ReplicaSet" && i > 0 {
		return ref.Name[:i]
	}
	return ref.Name
}

func analyze(cluster string, snap snapshot, now time.Time) (stats, []issue) {
	st := stats{cpu: -1, mem: -1, removed: snap.removed}
	var issues []issue
	var cpu, mem, measured int64
	pods := map[issue]int{}
	firstPod := map[issue]string{}
	for _, o := range snap.items {
		base := issue{cluster: cluster, kind: o.Kind, namespace: o.Metadata.Namespace, name: o.Metadata.Name}
		var verdict found
		switch o.Kind {
		case "Node":
			st.nodes++
			if now.Sub(o.Metadata.CreationTimestamp) < churnWindow {
				st.added++
			}
			var use usage
			raw, hasUsage := snap.metrics.nodes[o.Metadata.Name]
			allocCPU, allocMem := quantity(o.Status.Allocatable["cpu"], true), quantity(o.Status.Allocatable["memory"], false)
			if hasUsage = hasUsage && allocCPU > 0 && allocMem > 0; hasUsage {
				use = usage{raw.cpu * 100 / allocCPU, raw.mem * 100 / allocMem}
				cpu, mem, measured = cpu+use.cpu, mem+use.mem, measured+1
			}
			ready := true
			for _, f := range nodeIssues(o, snap.version, use, hasUsage) {
				ready = ready && f.sev != sevErr
				base.sev, base.problem = f.sev, f.problem
				issues = append(issues, base)
			}
			if ready {
				st.nodesOK++
			}
			continue
		case "Pod":
			if o.Status.Phase == "Succeeded" {
				continue
			}
			st.pods++
			f := podIssue(o, snap.metrics.pods[o.key()], now)
			if f.problem == "" {
				st.podsOK++
				continue
			}
			base.sev, base.problem, base.name = f.sev, f.problem, podOwner(o)
			if pods[base] == 0 {
				firstPod[base] = o.Metadata.Name
			}
			pods[base]++
			continue
		case "Deployment", "StatefulSet", "DaemonSet":
			verdict = workloadIssue(o)
		case "Job":
			verdict = jobIssue(o)
		case "CronJob":
			verdict = cronIssue(o, now)
		case "Certificate":
			verdict = certIssue(o, now)
		case "HorizontalPodAutoscaler":
			verdict = hpaIssue(o, now)
		case "PersistentVolumeClaim":
			full, known := snap.volumes[o.key()]
			verdict = pvcIssue(o, full, known, now)
		}
		if verdict.problem != "" {
			base.sev, base.problem = verdict.sev, verdict.problem
			issues = append(issues, base)
		}
	}
	for grouped, n := range pods {
		grouped.target = firstPod[grouped]
		if n > 1 {
			grouped.problem += fmt.Sprintf(" ×%d", n)
		}
		issues = append(issues, grouped)
	}
	if measured > 0 {
		st.cpu, st.mem = int(cpu/measured), int(mem/measured)
	}
	sortIssues(issues)
	return st, issues
}

func sortIssues(issues []issue) {
	slices.SortFunc(issues, func(a, b issue) int {
		return cmp.Or(cmp.Compare(a.sev, b.sev), cmp.Compare(a.cluster, b.cluster), cmp.Compare(a.kind, b.kind),
			cmp.Compare(a.namespace, b.namespace), cmp.Compare(a.name, b.name), cmp.Compare(a.problem, b.problem))
	})
}

// locate finds selected in a rebuilt list, so a refresh does not move the selection to another issue.
func locate(issues []issue, selected issue, fallback int) int {
	if i := slices.Index(issues, selected); i >= 0 {
		return i
	}
	sameObject := func(i issue) bool {
		return i.cluster == selected.cluster && i.kind == selected.kind && i.namespace == selected.namespace && i.name == selected.name
	}
	if i := slices.IndexFunc(issues, sameObject); i >= 0 {
		return i
	}
	return fallback
}

func mentions(err error, signs ...string) bool {
	msg := strings.ToLower(err.Error())
	return slices.ContainsFunc(signs, func(sign string) bool { return strings.Contains(msg, sign) })
}

// unreachable separates a cluster that does not answer from one that answers with an error such as Forbidden.
func unreachable(err error) bool {
	return mentions(err, "timed out", "timeout", "deadline exceeded", "unable to connect", "connection refused", "no such host")
}

// authHint says how to log in again when every cluster rejects the credentials, and is empty otherwise.
func authHint(errs []error) string {
	aws := false
	for _, err := range errs {
		if err == nil || !mentions(err, "getting credentials", "unauthorized", "expiredtoken", "token has expired") {
			return ""
		}
		aws = aws || mentions(err, "executable aws failed")
	}
	switch {
	case len(errs) == 0:
		return ""
	case aws:
		return "Credentials rejected on every cluster. Run: aws sso login"
	}
	return "Credentials rejected on every cluster. Log in again."
}

func sparkline(samples []int) string {
	const blocks = "▁▂▃▄▅▆▇█"
	top := slices.Max(append([]int{0}, samples...))
	var out strings.Builder
	for _, sample := range samples {
		level := 0
		if sample > 0 {
			level = max(sample*7/top, 1)
		}
		out.WriteString(string([]rune(blocks)[level]))
	}
	return out.String()
}

func parseEvents(cluster string, raw []byte) []event {
	var list struct {
		Items []struct {
			Metadata struct {
				Namespace         string
				CreationTimestamp time.Time
			}
			LastTimestamp, EventTime time.Time
			Count                    int
			Reason, Message          string
			InvolvedObject           struct{ Kind, Name string }
			Series                   *struct {
				Count            int
				LastObservedTime time.Time
			}
		}
	}
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	events := make([]event, 0, len(list.Items))
	for _, item := range list.Items {
		e := event{cluster: cluster, namespace: item.Metadata.Namespace, kind: item.InvolvedObject.Kind, name: item.InvolvedObject.Name,
			reason: item.Reason, message: strings.Join(strings.Fields(item.Message), " "), count: max(item.Count, 1), last: item.LastTimestamp}
		if item.Series != nil {
			e.count, e.last = max(item.Series.Count, e.count), item.Series.LastObservedTime
		}
		for _, fallback := range []time.Time{item.EventTime, item.Metadata.CreationTimestamp} {
			if e.last.IsZero() {
				e.last = fallback
			}
		}
		events = append(events, e)
	}
	sortEvents(events)
	return events[:min(len(events), maxEvents)]
}

func sortEvents(events []event) {
	sort.SliceStable(events, func(a, b int) bool { return events[a].last.After(events[b].last) })
}

// eventGroup is the events of one reason on one kind of object in a namespace.
type eventGroup struct {
	event
	objects int
}

// groupEvents keeps the newest event of each group and sums the occurrences. events must be newest first.
func groupEvents(events []event) []eventGroup {
	type id struct{ cluster, namespace, kind, reason string }
	index := map[id]int{}
	names := map[id]map[string]bool{}
	var groups []eventGroup
	for _, e := range events {
		key := id{e.cluster, e.namespace, e.kind, e.reason}
		at, seen := index[key]
		if !seen {
			at = len(groups)
			index[key], names[key] = at, map[string]bool{}
			groups = append(groups, eventGroup{event: e})
			groups[at].count = 0
		}
		groups[at].count += e.count
		names[key][e.name] = true
		groups[at].objects = len(names[key])
	}
	return groups
}

// removedNodes counts the distinct nodes with a removal event inside churnWindow.
func removedNodes(events []event, now time.Time) int {
	names := map[string]bool{}
	for _, e := range events {
		if now.Sub(e.last) < churnWindow {
			names[e.name] = true
		}
	}
	return len(names)
}

var views = []string{"describe", "logs", "previous", "events"}

var hasLogs = []string{"pod", "deployment", "statefulset", "daemonset", "job"}

// command returns the kubectl arguments behind one of views, or nil when the view does not apply.
func command(i issue, view string) []string {
	kind, name := strings.ToLower(i.kind), cmp.Or(i.target, i.name)
	if kind == "cluster" {
		return nil
	}
	args := []string{"--context", i.cluster, "--request-timeout=20s"}
	switch view {
	case "logs", "previous":
		if !slices.Contains(hasLogs, kind) {
			return nil
		}
		args = append(args, "logs", kind+"/"+name, "--all-containers", "--prefix", "--tail=500")
		if view == "previous" {
			// The run before the last restart is where a crash-looping container explains itself.
			args = append(args, "--previous")
		}
	case "events":
		args = append(args, "events", "--for", kind+"/"+name)
		if i.namespace == "" {
			args = append(args, "-A")
		}
	default:
		args = append(args, "describe", kind, name)
	}
	if i.namespace != "" {
		args = append(args, "-n", i.namespace)
	}
	return args
}

// A carriage return would send the cursor back over the frame, so each one starts a new line instead.
var plain = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\t", "    ")

func inspect(i issue, view string) string {
	args := command(i, view)
	if args == nil {
		return "This kind has no logs."
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	// Killing kubectl leaves its credential helper holding the output pipes; WaitDelay stops waiting for it.
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	text := plain.Replace(strings.TrimRight(string(out), "\r\n"))
	if err != nil {
		return fmt.Sprintf("%s\n%v", text, err)
	}
	return text
}

// logStream is a running `kubectl logs -f`. lines closes when the process ends.
type logStream struct {
	lines chan string
	stop  context.CancelFunc
}

func followLogs(i issue) (*logStream, error) {
	args := command(i, "logs")
	if args == nil {
		return nil, errors.New("this kind has no logs")
	}
	// The request timeout that suits a one-off read would end the stream after 20 seconds.
	args = append(slices.DeleteFunc(args, func(arg string) bool { return strings.HasPrefix(arg, "--request-timeout") }), "-f")
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.WaitDelay = time.Second
	read, write := io.Pipe()
	cmd.Stdout, cmd.Stderr = write, write
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	exited := make(chan struct{})
	// stop returns once kubectl is gone, so quitting right after it cannot leave the process behind.
	stream := &logStream{lines: make(chan string, 256), stop: func() { cancel(); <-exited }}
	go func() {
		write.CloseWithError(cmd.Wait())
		close(exited)
	}()
	go func() {
		defer close(stream.lines)
		// Without a reader kubectl's output has nowhere to go, and waiting for it to exit would never end.
		defer read.Close()
		scanner := bufio.NewScanner(read)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		for scanner.Scan() {
			select {
			case stream.lines <- plain.Replace(scanner.Text()):
			case <-ctx.Done():
				return
			}
		}
	}()
	return stream, nil
}

// next waits for a line, then takes whatever else has arrived. done reports that the stream ended.
func (s *logStream) next() (lines []string, done bool) {
	line, open := <-s.lines
	if !open {
		return nil, true
	}
	lines = append(lines, line)
	for len(lines) < 500 {
		select {
		case line, open := <-s.lines:
			if !open {
				return lines, true
			}
			lines = append(lines, line)
		default:
			return lines, false
		}
	}
	return lines, false
}

var plurals = map[string]string{"": "pods", "Cluster": "pods"}

// toolCommand builds the command line that opens tool on an issue's cluster, namespace and kind.
func toolCommand(tool string, i issue) []string {
	resource := cmp.Or(plurals[i.kind], strings.ToLower(i.kind)+"s")
	namespace := []string{"-A"}
	if i.namespace != "" {
		namespace = []string{"-n", i.namespace}
	}
	if tool == "sofka" {
		return append([]string{"sofka", resource, "--context", i.cluster}, namespace...)
	}
	return append([]string{tool, "--context", i.cluster, "--command", resource}, namespace...)
}

var tools = []string{"k9s", "sofka"}

// pickTool returns preferred when it is installed, or else the first installed tool.
func pickTool(preferred string, installed func(string) bool) (string, error) {
	if preferred != "" {
		if !installed(preferred) {
			return "", fmt.Errorf("%s is not installed", preferred)
		}
		return preferred, nil
	}
	if i := slices.IndexFunc(tools, installed); i >= 0 {
		return tools[i], nil
	}
	return "", fmt.Errorf("none of %s is installed", strings.Join(tools, ", "))
}

var dash0Keys = map[string]string{
	"Pod": "k8s.pod.name", "Node": "k8s.node.name", "Deployment": "k8s.deployment.name", "StatefulSet": "k8s.statefulset.name",
	"DaemonSet": "k8s.daemonset.name", "Job": "k8s.job.name", "CronJob": "k8s.cronjob.name",
}

// dash0URL links to the last hour of logs for an issue. clusterName is the cluster's name in Dash0, or empty when unknown.
func dash0URL(base, clusterName string, i issue) string {
	type filter struct {
		Key      string `json:"key"`
		Operator string `json:"operator"`
		Value    string `json:"value"`
	}
	var filters []filter
	add := func(key, value string) {
		if key != "" && value != "" {
			filters = append(filters, filter{key, "is", value})
		}
	}
	add("k8s.cluster.name", clusterName)
	add("k8s.namespace.name", i.namespace)
	if i.kind == "Pod" {
		// A grouped pod row is named after its owner, which is not a pod name.
		add(dash0Keys[i.kind], i.target)
	} else {
		add(dash0Keys[i.kind], i.name)
	}
	raw, _ := json.Marshal(filters)
	separator := "?"
	if strings.Contains(base, "?") {
		separator = "&"
	}
	return base + separator + "from=now-1h&to=now&filter=" + url.QueryEscape(string(raw))
}

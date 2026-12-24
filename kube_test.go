package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }

func parse(t *testing.T, raw string) object {
	t.Helper()
	var o object
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return o
}

// check runs a rule over a table of JSON objects.
func check(t *testing.T, rule func(object) found, cases map[string]found) {
	t.Helper()
	for raw, want := range cases {
		if got := rule(parse(t, raw)); got != want {
			t.Errorf("%s: got %+v, want %+v", raw, got, want)
		}
	}
}

func TestAnalyze(t *testing.T) {
	pod := func(name, phase, state string, age time.Duration) string {
		return fmt.Sprintf(`{"kind":"Pod","metadata":{"name":%q,"namespace":"ns","creationTimestamp":%q,
			"ownerReferences":[{"kind":"ReplicaSet","name":"web-abc12"}]},
			"status":{"phase":%q,"containerStatuses":[{"restartCount":0,"state":%s}]}}`, name, ago(age), phase, state)
	}
	node := func(name, ready string, age time.Duration) string {
		return fmt.Sprintf(`{"kind":"Node","metadata":{"name":%q,"creationTimestamp":%q},
			"status":{"allocatable":{"cpu":"2","memory":"8Gi"},"conditions":[{"type":"Ready","status":%q}]}}`, name, ago(age), ready)
	}
	crash := `{"waiting":{"reason":"CrashLoopBackOff"}}`
	raw := "[" + strings.Join([]string{
		node("n1", "False", 30*time.Minute), node("n2", "True", 48*time.Hour),
		pod("web-abc12-x", "Running", crash, time.Hour), pod("web-abc12-y", "Running", crash, time.Hour),
		pod("web-abc12-z", "Running", `{"running":{}}`, time.Hour),
		pod("new", "Pending", `{"waiting":{"reason":"ContainerCreating"}}`, time.Minute),
		pod("done", "Succeeded", `{"terminated":{}}`, time.Hour),
		`{"kind":"Deployment","metadata":{"name":"web","namespace":"ns"},"spec":{"replicas":3},"status":{"availableReplicas":1}}`,
		`{"kind":"PersistentVolumeClaim","metadata":{"name":"data","namespace":"ns"},"status":{"phase":"Bound"}}`,
	}, ",") + "]"
	var snap snapshot
	if err := json.Unmarshal([]byte(raw), &snap.items); err != nil {
		t.Fatal(err)
	}
	gib := int64(1 << 30)
	snap.metrics.nodes = map[string]usage{"n1": {800, 4 * gib}, "n2": {400, 8*gib - gib/4}}
	snap.volumes = map[string]int{"ns/data": 95}
	snap.removed = 2

	st, issues := analyze("c", snap, now)

	if want := (stats{nodes: 2, nodesOK: 1, pods: 4, podsOK: 2, cpu: 30, mem: 73, added: 1, removed: 2}); st != want {
		t.Errorf("stats = %+v, want %+v", st, want)
	}
	want := []issue{
		{sevErr, "c", "Node", "", "n1", "NotReady", ""},
		{sevErr, "c", "Pod", "ns", "web", "CrashLoopBackOff ×2", "web-abc12-x"},
		{sevWarn, "c", "Deployment", "ns", "web", "1/3 available", ""},
		{sevWarn, "c", "Node", "", "n2", "memory 96%", ""},
		{sevWarn, "c", "PersistentVolumeClaim", "ns", "data", "volume 95% full", ""},
	}
	if !reflect.DeepEqual(issues, want) {
		t.Errorf("issues = %+v\nwant %+v", issues, want)
	}

	snap.metrics = metrics{}
	if st, _ := analyze("c", snap, now); st.cpu != -1 || st.mem != -1 {
		t.Errorf("without usage: cpu %d mem %d, want -1 -1", st.cpu, st.mem)
	}
}

func TestPodIssue(t *testing.T) {
	notReady := func(d time.Duration) string {
		return `{"phase":"Running","conditions":[{"type":"Ready","status":"False","lastTransitionTime":"` + ago(d) + `"}]}`
	}
	restarted := func(d time.Duration) string {
		return `{"phase":"Running","containerStatuses":[{"restartCount":3,"state":{"running":{}},
			"lastState":{"terminated":{"reason":"OOMKilled","finishedAt":"` + ago(d) + `"}}}]}`
	}
	cases := []struct {
		name, status string
		age          time.Duration
		want         found
	}{
		{"healthy", `{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}`, time.Hour, found{}},
		{"pending within grace", `{"phase":"Pending"}`, 3 * time.Minute, found{}},
		{"pending too long", `{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable"}]}`,
			10 * time.Minute, found{sevErr, "Pending (Unschedulable)"}},
		{"init container cannot pull", `{"phase":"Pending","initContainerStatuses":[{"state":{"waiting":{"reason":"ImagePullBackOff"}}}]}`,
			time.Minute, found{sevErr, "ImagePullBackOff"}},
		{"restarted recently", restarted(10 * time.Minute), time.Hour, found{sevWarn, "restarted: OOMKilled (x3)"}},
		{"restarted long ago", restarted(2 * time.Hour), 3 * time.Hour, found{}},
		{"not ready too long", notReady(10 * time.Minute), time.Hour, found{sevWarn, "not ready"}},
		{"not ready within grace", notReady(time.Minute), time.Hour, found{}},
		{"evicted", `{"phase":"Failed","reason":"Evicted"}`, time.Hour, found{sevWarn, "Evicted"}},
	}
	for _, c := range cases {
		pod := parse(t, `{"kind":"Pod","metadata":{"creationTimestamp":"`+ago(c.age)+`"},"status":`+c.status+`}`)
		if got := podIssue(pod, nil, now); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestPodMemoryNearLimit(t *testing.T) {
	pod := parse(t, `{"kind":"Pod","spec":{"containers":[
		{"name":"app","resources":{"limits":{"memory":"1Gi"}}},{"name":"sidecar","resources":{}}]},"status":{"phase":"Running"}}`)
	mib := int64(1 << 20)
	for name, c := range map[string]struct {
		memory map[string]int64
		want   found
	}{
		"under the limit":            {map[string]int64{"app": 900 * mib}, found{}},
		"over 90% of the limit":      {map[string]int64{"app": 950 * mib}, found{sevWarn, "memory over 90% of limit"}},
		"no limit, any usage":        {map[string]int64{"sidecar": 4096 * mib}, found{}},
		"no metrics for this pod":    {nil, found{}},
		"exactly 90% is not over it": {map[string]int64{"app": 1024 * mib * 9 / 10}, found{}},
	} {
		if got := podIssue(pod, c.memory, now); got != c.want {
			t.Errorf("%s: got %+v, want %+v", name, got, c.want)
		}
	}
}

func TestWorkloadIssue(t *testing.T) {
	stuck := `"conditions":[{"type":"Progressing","status":"False","reason":"ProgressDeadlineExceeded"}]`
	check(t, workloadIssue, map[string]found{
		`{"kind":"DaemonSet","status":{"desiredNumberScheduled":3}}`:                                                                                                           {sevErr, "0/3 available"},
		`{"kind":"DaemonSet","status":{"desiredNumberScheduled":3,"numberAvailable":3}}`:                                                                                       {},
		`{"kind":"StatefulSet","spec":{"replicas":3},"status":{"readyReplicas":2}}`:                                                                                            {sevWarn, "2/3 available"},
		`{"kind":"Deployment","spec":{"replicas":0},"status":{}}`:                                                                                                              {},
		`{"kind":"Deployment","spec":{"replicas":2},"status":{"availableReplicas":2,` + stuck + `}}`:                                                                           {sevErr, "rollout stuck"},
		`{"kind":"Deployment","spec":{"replicas":2},"status":{"availableReplicas":1,` + stuck + `}}`:                                                                           {sevErr, "rollout stuck"},
		`{"kind":"Deployment","spec":{"replicas":2},"status":{"availableReplicas":0,` + stuck + `}}`:                                                                           {sevErr, "0/2 available"},
		`{"kind":"Deployment","spec":{"replicas":2},"status":{"availableReplicas":2,"conditions":[{"type":"Progressing","status":"True","reason":"NewReplicaSetAvailable"}]}}`: {},
	})
}

func TestHPAIssue(t *testing.T) {
	hpa := func(spec, current string, conditions ...string) string {
		return `{"kind":"HorizontalPodAutoscaler","spec":` + spec + `,"status":{"currentReplicas":` + current + `,"conditions":[` + strings.Join(conditions, ",") + `]}}`
	}
	cond := func(kind, status, reason string, since time.Duration) string {
		return fmt.Sprintf(`{"type":%q,"status":%q,"reason":%q,"lastTransitionTime":%q}`, kind, status, reason, ago(since))
	}
	limited := cond("ScalingLimited", "True", "TooManyReplicas", time.Hour)
	rule := func(o object) found { return hpaIssue(o, now) }
	check(t, rule, map[string]found{
		hpa(`{"minReplicas":2,"maxReplicas":10}`, "10", limited):                                                               {sevWarn, "at max replicas (10)"},
		hpa(`{"minReplicas":2,"maxReplicas":10}`, "4", cond("ScalingLimited", "False", "DesiredWithinRange", time.Hour)):       {},
		hpa(`{"minReplicas":3,"maxReplicas":3}`, "3", limited):                                                                 {},
		hpa(`{"minReplicas":2,"maxReplicas":10}`, "2", cond("ScalingActive", "False", "FailedGetResourceMetric", time.Hour)):   {sevWarn, "cannot scale: FailedGetResourceMetric"},
		hpa(`{"minReplicas":2,"maxReplicas":10}`, "2", cond("ScalingActive", "False", "FailedGetResourceMetric", time.Minute)): {},
		hpa(`{"minReplicas":2,"maxReplicas":10}`, "0", cond("ScalingActive", "False", "ScalingDisabled", time.Hour)):           {},
	})
}

func TestPVCIssue(t *testing.T) {
	pvc := func(phase string, age time.Duration) object {
		return parse(t, `{"kind":"PersistentVolumeClaim","metadata":{"creationTimestamp":"`+ago(age)+`"},"status":{"phase":"`+phase+`"}}`)
	}
	for name, c := range map[string]struct {
		claim object
		full  int
		known bool
		want  found
	}{
		"bound, usage unknown":  {pvc("Bound", time.Hour), 0, false, found{}},
		"bound, room left":      {pvc("Bound", time.Hour), 90, true, found{}},
		"bound, nearly full":    {pvc("Bound", time.Hour), 93, true, found{sevWarn, "volume 93% full"}},
		"pending, just created": {pvc("Pending", time.Minute), 0, false, found{}},
		"pending for too long":  {pvc("Pending", 10*time.Minute), 0, false, found{sevErr, "Pending"}},
		"lost its volume":       {pvc("Lost", time.Hour), 0, false, found{sevErr, "Lost"}},
	} {
		if got := pvcIssue(c.claim, c.full, c.known, now); got != c.want {
			t.Errorf("%s: got %+v, want %+v", name, got, c.want)
		}
	}
}

func TestNodeIssues(t *testing.T) {
	node := parse(t, `{"kind":"Node","spec":{"unschedulable":true},"status":{"nodeInfo":{"kubeletVersion":"v1.35.2-eks-1"},"conditions":[
		{"type":"Ready","status":"True"},{"type":"DiskPressure","status":"True"}]}}`)
	want := []found{
		{sevWarn, "DiskPressure"}, {sevWarn, "cordoned"}, {sevWarn, "cpu 97%"},
		{sevWarn, "kubelet 1.35 behind control plane 1.36"},
	}
	if got := nodeIssues(node, "v1.36.5-eks-91f89a9", usage{cpu: 97, mem: 90}, true); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	healthy := parse(t, `{"kind":"Node","status":{"nodeInfo":{"kubeletVersion":"v1.36.5"},"conditions":[{"type":"Ready","status":"True"}]}}`)
	if got := nodeIssues(healthy, "v1.36.5", usage{}, false); got != nil {
		t.Errorf("healthy node: got %+v", got)
	}
}

func TestJobIssue(t *testing.T) {
	failed := `"status":{"conditions":[{"type":"Failed","status":"True","reason":"BackoffLimitExceeded"}]}`
	check(t, jobIssue, map[string]found{
		`{"kind":"Job",` + failed + `}`: {sevErr, "failed: BackoffLimitExceeded"},
		`{"kind":"Job","metadata":{"ownerReferences":[{"kind":"CronJob","name":"nightly"}]},` + failed + `}`: {},
		`{"kind":"Job","status":{"conditions":[{"type":"Complete","status":"True"}]}}`:                       {},
	})
}

func TestCronIssue(t *testing.T) {
	cron := func(spec, status string) object {
		return parse(t, `{"kind":"CronJob","metadata":{"creationTimestamp":"`+ago(72*time.Hour)+`"},"spec":`+spec+`,"status":`+status+`}`)
	}
	hourly := `{"schedule":"0 * * * *"}`
	cases := []struct {
		name string
		job  object
		want found
	}{
		{"ran on time and succeeded", cron(hourly, `{"lastScheduleTime":"`+ago(0)+`","lastSuccessfulTime":"`+ago(-time.Minute)+`"}`), found{}},
		{"last run failed", cron(hourly, `{"lastScheduleTime":"`+ago(30*time.Minute)+`","lastSuccessfulTime":"`+ago(90*time.Minute)+`"}`),
			found{sevWarn, "last run did not succeed"}},
		{"last run still going", cron(hourly, `{"lastScheduleTime":"`+ago(30*time.Minute)+`","active":[{"name":"x"}]}`), found{}},
		{"missed three runs", cron(hourly, `{"lastScheduleTime":"`+ago(3*time.Hour)+`","lastSuccessfulTime":"`+ago(3*time.Hour-time.Minute)+`"}`),
			found{sevWarn, "missed run due 01 Jan 10:00 UTC"}},
		{"suspended", cron(`{"schedule":"0 * * * *","suspend":true}`, `{"lastScheduleTime":"`+ago(9*time.Hour)+`"}`), found{}},
		{"unparseable schedule", cron(`{"schedule":"whenever"}`, `{}`), found{}},
		{"date that never comes", cron(`{"schedule":"0 0 31 2 *"}`, `{}`), found{}},
		{"time zone moves the due time", cron(`{"schedule":"0 9 * * *","timeZone":"Europe/Copenhagen"}`,
			`{"lastScheduleTime":"`+ago(28*time.Hour)+`","lastSuccessfulTime":"`+ago(27*time.Hour)+`"}`), found{sevWarn, "missed run due 01 Jan 08:00 UTC"}},
	}
	for _, c := range cases {
		if got := cronIssue(c.job, now); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestCertIssue(t *testing.T) {
	day := 24 * time.Hour
	cert := func(ready string, left time.Duration, renewal string) object {
		return parse(t, `{"kind":"Certificate","status":{"notAfter":"`+ago(-left)+`"`+renewal+`,"conditions":[{"type":"Ready","status":"`+ready+`","reason":"Expired"}]}}`)
	}
	renews := func(since time.Duration) string { return `,"renewalTime":"` + ago(since) + `"` }
	for name, c := range map[string]struct {
		cert object
		want found
	}{
		"healthy":                      {cert("True", 60*day, ""), found{}},
		"expiring, no renewal time":    {cert("True", 3*day+time.Hour, ""), found{sevWarn, "expires in 3d"}},
		"not ready":                    {cert("False", 60*day, ""), found{sevErr, "not ready: Expired"}},
		"short-lived, renewal not due": {cert("True", 3*day, renews(-2*day)), found{}},
		"renewal overdue":              {cert("True", 3*day, renews(5*time.Hour)), found{sevWarn, "renewal overdue by 5h"}},
	} {
		if got := certIssue(c.cert, now); got != c.want {
			t.Errorf("%s: got %+v, want %+v", name, got, c.want)
		}
	}
}

func TestParseMetrics(t *testing.T) {
	nodes := parseNodeMetrics([]byte(`{"items":[{"metadata":{"name":"n1"},"usage":{"cpu":"36550989n","memory":"224320Ki"}},{"metadata":{"name":"n2"},"usage":{}}]}`))
	if want := (map[string]usage{"n1": {37, 224320 * 1024}, "n2": {}}); !reflect.DeepEqual(nodes, want) {
		t.Errorf("nodes: got %+v, want %+v", nodes, want)
	}
	pods := parsePodMetrics([]byte(`{"items":[{"metadata":{"name":"p","namespace":"ns"},"containers":[{"name":"app","usage":{"cpu":"1m","memory":"52256Ki"}}]}]}`))
	if want := (map[string]map[string]int64{"ns/p": {"app": 52256 * 1024}}); !reflect.DeepEqual(pods, want) {
		t.Errorf("pods: got %+v, want %+v", pods, want)
	}
	if got := parseNodeMetrics([]byte("not json")); len(got) != 0 {
		t.Errorf("bad input: got %+v", got)
	}
}

func TestParseVolumes(t *testing.T) {
	raw := `{"pods":[{"volume":[
		{"name":"data","usedBytes":930,"capacityBytes":1000,"pvcRef":{"name":"data","namespace":"ns"}},
		{"name":"tmp","usedBytes":999,"capacityBytes":1000},
		{"name":"empty","usedBytes":0,"capacityBytes":0,"pvcRef":{"name":"empty","namespace":"ns"}}]}]}`
	if got, want := parseVolumes([]byte(raw)), (map[string]int{"ns/data": 93}); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestParseEvents(t *testing.T) {
	raw := `{"items":[
		{"metadata":{"namespace":"a","creationTimestamp":"` + ago(time.Hour) + `"},"lastTimestamp":"` + ago(10*time.Minute) + `","count":3,
		 "reason":"BackOff","message":"Back-off\n  restarting","involvedObject":{"kind":"Pod","name":"p1"}},
		{"metadata":{"namespace":"b","creationTimestamp":"` + ago(time.Hour) + `"},"lastTimestamp":null,"eventTime":"` + ago(time.Minute) + `",
		 "reason":"FailedMount","message":"m","involvedObject":{"kind":"Pod","name":"p2"},"series":{"count":7,"lastObservedTime":"` + ago(time.Second) + `"}}
	]}`
	got := parseEvents("c", []byte(raw))
	want := []event{
		{"c", "b", "Pod", "p2", "FailedMount", "m", 7, now.Add(-time.Second)},
		{"c", "a", "Pod", "p1", "BackOff", "Back-off restarting", 3, now.Add(-10 * time.Minute)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	if got := parseEvents("c", []byte("not json")); len(got) != 0 {
		t.Errorf("bad input: got %+v", got)
	}
}

func TestGroupEvents(t *testing.T) {
	at := func(d time.Duration) time.Time { return now.Add(-d) }
	events := []event{
		{"c", "ns", "Pod", "p1", "Unhealthy", "newest", 3, at(time.Second)},
		{"c", "ns", "Pod", "p2", "Unhealthy", "older", 5, at(time.Minute)},
		{"c", "ns", "Pod", "p1", "BackOff", "other reason", 1, at(2 * time.Minute)},
		{"c", "ns", "Pod", "p1", "Unhealthy", "oldest", 2, at(time.Hour)},
		{"c", "other", "Pod", "p1", "Unhealthy", "other namespace", 1, at(2 * time.Hour)},
	}
	got := groupEvents(events)
	want := []eventGroup{
		{event{"c", "ns", "Pod", "p1", "Unhealthy", "newest", 10, at(time.Second)}, 2},
		{event{"c", "ns", "Pod", "p1", "BackOff", "other reason", 1, at(2 * time.Minute)}, 1},
		{event{"c", "other", "Pod", "p1", "Unhealthy", "other namespace", 1, at(2 * time.Hour)}, 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestRemovedNodes(t *testing.T) {
	events := []event{
		{name: "n1", last: now.Add(-10 * time.Minute)}, {name: "n1", last: now.Add(-20 * time.Minute)},
		{name: "n2", last: now.Add(-59 * time.Minute)}, {name: "n3", last: now.Add(-2 * time.Hour)},
	}
	if got := removedNodes(events, now); got != 2 {
		t.Errorf("got %d, want 2", got)
	}
}

func TestSparkline(t *testing.T) {
	for want, samples := range map[string][]int{
		"":     nil,
		"▁▁▁":  {0, 0, 0},
		"▁▂▄█": {0, 1, 4, 8},
		"██":   {1, 1},
		"▂█":   {1, 100},
	} {
		if got := sparkline(samples); got != want {
			t.Errorf("%v: got %q, want %q", samples, got, want)
		}
	}
}

func TestCommand(t *testing.T) {
	pod := issue{cluster: "c", kind: "Pod", namespace: "ns", name: "web", target: "web-abc12-x"}
	node := issue{cluster: "c", kind: "Node", name: "n1"}
	for want, got := range map[string][]string{
		"describe pod web-abc12-x -n ns":                                             command(pod, "describe"),
		"logs pod/web-abc12-x --all-containers --prefix --tail=500 -n ns":            command(pod, "logs"),
		"logs pod/web-abc12-x --all-containers --prefix --tail=500 --previous -n ns": command(pod, "previous"),
		"events --for pod/web-abc12-x -n ns":                                         command(pod, "events"),
		"describe node n1":                                                           command(node, "describe"),
		"events --for node/n1 -A":                                                    command(node, "events"),
		"describe horizontalpodautoscaler app -n ns":                                 command(issue{cluster: "c", kind: "HorizontalPodAutoscaler", namespace: "ns", name: "app"}, "describe"),
	} {
		if want = "--context c --request-timeout=20s " + want; strings.Join(got, " ") != want {
			t.Errorf("got %q, want %q", strings.Join(got, " "), want)
		}
	}
	for _, kind := range []string{"Node", "CronJob", "Certificate", "HorizontalPodAutoscaler", "PersistentVolumeClaim", "Cluster"} {
		if got := command(issue{cluster: "c", kind: kind, name: "x"}, "logs"); got != nil {
			t.Errorf("%s logs: got %v, want nil", kind, got)
		}
	}
}

func TestToolCommand(t *testing.T) {
	pod := issue{cluster: "ctx", kind: "Pod", namespace: "ns", name: "web"}
	for want, got := range map[string][]string{
		"k9s --context ctx --command pods -n ns":   toolCommand("k9s", pod),
		"sofka pods --context ctx -n ns":           toolCommand("sofka", pod),
		"k9s --context ctx --command nodes -A":     toolCommand("k9s", issue{cluster: "ctx", kind: "Node", name: "n1"}),
		"sofka pods --context ctx -A":              toolCommand("sofka", issue{cluster: "ctx", kind: "Cluster"}),
		"sofka certificates --context ctx -n prod": toolCommand("sofka", issue{cluster: "ctx", kind: "Certificate", namespace: "prod"}),
	} {
		if strings.Join(got, " ") != want {
			t.Errorf("got %q, want %q", strings.Join(got, " "), want)
		}
	}
}

func TestPickTool(t *testing.T) {
	only := func(names ...string) func(string) bool {
		return func(name string) bool { return strings.Contains(" "+strings.Join(names, " ")+" ", " "+name+" ") }
	}
	for name, c := range map[string]struct {
		preferred string
		installed func(string) bool
		want      string
	}{
		"both installed, no preference": {"", only("k9s", "sofka"), "k9s"},
		"only sofka installed":          {"", only("sofka"), "sofka"},
		"preference wins":               {"sofka", only("k9s", "sofka"), "sofka"},
		"preferred tool missing":        {"k9s", only("sofka"), ""},
		"nothing installed":             {"", only(), ""},
	} {
		got, err := pickTool(c.preferred, c.installed)
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, c.want)
		}
	}
}

func TestDash0URL(t *testing.T) {
	filters := func(link string) map[string]string {
		t.Helper()
		parsed, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}
		query := parsed.Query()
		if query.Get("from") != "now-1h" || query.Get("to") != "now" || query.Get("dataset") != "default" {
			t.Errorf("query lost a parameter: %s", link)
		}
		var list []struct{ Key, Operator, Value string }
		if err := json.Unmarshal([]byte(query.Get("filter")), &list); err != nil {
			t.Fatalf("filter is not JSON: %v in %s", err, link)
		}
		got := map[string]string{}
		for _, f := range list {
			got[f.Key] = f.Operator + " " + f.Value
		}
		return got
	}
	grouped := issue{cluster: "ctx", kind: "Pod", namespace: "prod", name: "web", target: "web-abc12-x"}
	want := map[string]string{"k8s.cluster.name": "is main", "k8s.namespace.name": "is prod", "k8s.pod.name": "is web-abc12-x"}
	if got := filters(dash0URL(defaultDash0, "main", grouped)); !reflect.DeepEqual(got, want) {
		t.Errorf("pod: got %v, want %v", got, want)
	}
	deployment := issue{cluster: "ctx", kind: "Deployment", namespace: "prod", name: "web"}
	want = map[string]string{"k8s.namespace.name": "is prod", "k8s.deployment.name": "is web"}
	if got := filters(dash0URL("https://example.test/logs?dataset=default&org=o", "", deployment)); !reflect.DeepEqual(got, want) {
		t.Errorf("deployment, cluster name unknown: got %v, want %v", got, want)
	}
	want = map[string]string{"k8s.cluster.name": "is main", "k8s.namespace.name": "is prod"}
	if got := filters(dash0URL(defaultDash0, "main", issue{kind: "Certificate", namespace: "prod", name: "tls"})); !reflect.DeepEqual(got, want) {
		t.Errorf("kind without a Dash0 attribute: got %v, want %v", got, want)
	}
}

func TestLocate(t *testing.T) {
	a := issue{cluster: "c", kind: "Node", name: "n1", problem: "DiskPressure"}
	b := issue{cluster: "c", kind: "Node", name: "n1", problem: "cordoned"}
	pending := issue{cluster: "c", kind: "Pod", namespace: "ns", name: "web", problem: "Pending (Unschedulable)"}
	later := pending
	later.problem = "Pending (Unschedulable) ×2"

	if got := locate([]issue{a, b, later}, b, 0); got != 1 {
		t.Errorf("exact match: got %d, want 1", got)
	}
	if got := locate([]issue{a, later}, pending, 0); got != 1 {
		t.Errorf("same object with new problem text: got %d, want 1", got)
	}
	if got := locate([]issue{a, b}, pending, 1); got != 1 {
		t.Errorf("gone: got %d, want the fallback 1", got)
	}
}

func TestUnreachable(t *testing.T) {
	for msg, want := range map[string]bool{
		"context deadline exceeded":                                           true,
		"dial tcp: lookup x.eks.amazonaws.com: no such host":                  true,
		`Forbidden: nodes is forbidden: User "u" cannot list`:                 false,
		"getting credentials: exec: executable aws failed with exit code 255": false,
	} {
		if got := unreachable(errors.New(msg)); got != want {
			t.Errorf("%q: got %v, want %v", msg, got, want)
		}
	}
}

func TestAuthHint(t *testing.T) {
	aws := errors.New("getting credentials: exec: executable aws failed with exit code 255")
	unauthorized := errors.New("Unauthorized: Unauthorized")
	for name, c := range map[string]struct {
		errs []error
		want string
	}{
		"every cluster, aws helper":   {[]error{aws, aws}, "Credentials rejected on every cluster. Run: aws sso login"},
		"every cluster, mixed":        {[]error{unauthorized, aws}, "Credentials rejected on every cluster. Run: aws sso login"},
		"every cluster, no aws":       {[]error{unauthorized}, "Credentials rejected on every cluster. Log in again."},
		"one cluster still works":     {[]error{aws, nil}, ""},
		"one fails for another cause": {[]error{aws, errors.New("context deadline exceeded")}, ""},
		"no clusters":                 {nil, ""},
		"aws is not installed":        {[]error{errors.New("getting credentials: exec: executable aws not found")}, "Credentials rejected on every cluster. Log in again."},
	} {
		if got := authHint(c.errs); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestMuteMatches(t *testing.T) {
	cert := issue{cluster: "web", kind: "Certificate", namespace: "api-auth-test", name: "user-tls", problem: "renewal overdue by 2h"}
	for rule, want := range map[string]bool{
		"web|Certificate|api-auth-test|user-tls": true,
		"*|Certificate|*-test|*":                 true,
		"web|*|api-auth-test|*":                  true,
		"web|Certificate|*|*":                    true,
		"*|Certificate|*-prod|*":                 false,
		"other|Certificate|*|*":                  false,
		"web|Job|*|*":                            false,
		"web|Certificate|api-auth-test":          false,
		"web|Certificate|[|*":                    false,
	} {
		if got := muteMatches(rule, cert); got != want {
			t.Errorf("%q: got %v, want %v", rule, got, want)
		}
	}
	node := issue{cluster: "web", kind: "Node", name: "n1"}
	if !muteMatches(muteKey(node), node) || muteMatches("web|Node|*-test|*", node) {
		t.Error("a cluster-scoped issue must match its own key and not a namespace pattern")
	}
	byARN := issue{cluster: "arn:aws:eks:eu-central-1:1:cluster/web", kind: "Certificate", namespace: "api-test", name: "tls"}
	if !muteMatches("*|Certificate|*-test|*", byARN) {
		t.Error("a * must match a context named by ARN, slash included")
	}
	odd := issue{cluster: "kind[1]", kind: "Pod", namespace: "ns", name: "web"}
	if !muteMatches(muteKey(odd), odd) {
		t.Error("an issue must match its own key even when a name holds glob characters")
	}
}

func TestConfigRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kdash", "config.json")
	if got, err := loadConfig(path); err != nil || !reflect.DeepEqual(got, config{}) {
		t.Errorf("missing file: got %+v, %v; want the zero config", got, err)
	}
	want := config{Theme: "nord", Muted: []string{"c|Pod|ns|web"}, HideTest: true, Notify: true, Tool: "sofka", Dash0: "https://example.test"}
	if err := want.save(path); err != nil {
		t.Fatal(err)
	}
	got, err := loadConfig(path)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v; want %+v", got, err, want)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil {
		t.Error("corrupt file: want an error, so kdash does not overwrite it")
	}
}

// fakeKubectl puts a kubectl on PATH that runs the given shell script.
func fakeKubectl(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestInspectTurnsCarriageReturnsIntoLines(t *testing.T) {
	fakeKubectl(t, `printf 'one\r\ntwo\rthree\n'`)
	if got := inspect(issue{cluster: "c", kind: "Pod", namespace: "ns", name: "p"}, "logs"); got != "one\ntwo\nthree" {
		t.Errorf("got %q", got)
	}
}

func TestFollowLogsStreamsUntilStopped(t *testing.T) {
	args := filepath.Join(t.TempDir(), "args")
	fakeKubectl(t, `echo "$*" > `+args+`; echo first; echo second; exec sleep 30`)
	pod := issue{cluster: "c", kind: "Pod", namespace: "ns", name: "p"}
	stream, err := followLogs(pod)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for len(lines) < 2 {
		more, done := stream.next()
		if done {
			t.Fatalf("stream ended early after %v", lines)
		}
		lines = append(lines, more...)
	}
	if !reflect.DeepEqual(lines, []string{"first", "second"}) {
		t.Errorf("lines: got %v", lines)
	}
	if raw, _ := os.ReadFile(args); !strings.HasSuffix(strings.TrimSpace(string(raw)), " -f") || strings.Contains(string(raw), "--request-timeout") {
		t.Errorf("kubectl was run with %q; want -f and no request timeout", raw)
	}

	stopped := make(chan bool)
	go func() {
		_, done := stream.next()
		stopped <- done
	}()
	stream.stop()
	select {
	case done := <-stopped:
		if !done {
			t.Error("next returned lines after stop")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not end the stream: kubectl is still running")
	}

	pid := filepath.Join(t.TempDir(), "pid")
	fakeKubectl(t, `echo $$ > `+pid+`; echo started; exec sleep 30`)
	if stream, err = followLogs(pod); err != nil {
		t.Fatal(err)
	}
	stream.next()
	stream.stop()
	raw, _ := os.ReadFile(pid)
	if _, err := os.Stat("/proc/" + strings.TrimSpace(string(raw))); err == nil {
		t.Errorf("kubectl (pid %s) was still running when stop returned", strings.TrimSpace(string(raw)))
	}

	// Neither a log that never pauses nor a line too long to buffer may keep stop from returning.
	for name, script := range map[string]string{"flood": `exec yes line`, "huge line": `head -c 2000000 /dev/zero | tr '\0' x; exec sleep 30`} {
		fakeKubectl(t, script)
		if stream, err = followLogs(pod); err != nil {
			t.Fatal(err)
		}
		stream.next()
		returned := make(chan bool)
		go func() { stream.stop(); close(returned) }()
		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: stop did not return", name)
		}
	}

	if _, err := followLogs(issue{cluster: "c", kind: "Node", name: "n1"}); err == nil {
		t.Error("following a node: want an error")
	}
}

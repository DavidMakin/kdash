// Command demo serves made-up clusters, so screenshots show no real names.
//
//	go run ./docs/demo -kubeconfig /tmp/kdash-demo.yaml &
//	KUBECONFIG=/tmp/kdash-demo.yaml kdash
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type cluster struct {
	name, version   string
	nodes, pods     int
	cpu, mem        int // node usage in percent
	removed         int // nodes removed in the last hour
	young           int // nodes created in the last hour
	extra           map[string][]string
	events          []string
	appearsOnVisit4 string // a pod that turns up after a few refreshes
}

func ago(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }

func meta(namespace, name string, age time.Duration) string {
	return fmt.Sprintf(`"metadata":{"name":%q,"namespace":%q,"creationTimestamp":%q}`, name, namespace, ago(age))
}

func pod(namespace, owner, name, status string) string {
	return fmt.Sprintf(`{"metadata":{"name":%q,"namespace":%q,"creationTimestamp":%q,"ownerReferences":[{"kind":"ReplicaSet","name":%q}]},
		"spec":{"nodeName":"node-0","containers":[{"name":"app","resources":{"limits":{"memory":"1Gi"}}}],
		"volumes":[{"persistentVolumeClaim":{"claimName":"kafka-data"}}]},"status":%s}`, name, namespace, ago(3*time.Hour), owner, status)
}

func waiting(reason string) string {
	return fmt.Sprintf(`{"phase":"Running","containerStatuses":[{"restartCount":14,"state":{"waiting":{"reason":%q}}}]}`, reason)
}

func event(namespace, kind, name, reason, message string, count int, age time.Duration) string {
	return fmt.Sprintf(`{"metadata":{"namespace":%q},"lastTimestamp":%q,"count":%d,"reason":%q,"message":%q,"involvedObject":{"kind":%q,"name":%q}}`,
		namespace, ago(age), count, reason, message, kind, name)
}

func cert(namespace, name string, overdue time.Duration) string {
	return fmt.Sprintf(`{%s,"status":{"notAfter":%q,"renewalTime":%q,"conditions":[{"type":"Ready","status":"True"}]}}`,
		meta(namespace, name, 40*24*time.Hour), ago(-48*time.Hour), ago(overdue))
}

const running = `{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}`

var clusters = []cluster{
	{name: "prod-eu-west", version: "v1.36.5", nodes: 31, pods: 318, cpu: 41, mem: 63, young: 3, removed: 2,
		extra: map[string][]string{
			"/api/v1/pods": {
				pod("payments-prod", "checkout-7c9d8f6b5", "checkout-7c9d8f6b5-x2k8p", waiting("CrashLoopBackOff")),
				pod("payments-prod", "checkout-7c9d8f6b5", "checkout-7c9d8f6b5-m4wqz", waiting("CrashLoopBackOff")),
			},
			"/apis/apps/v1/deployments": {
				`{` + meta("payments-prod", "checkout", 90*24*time.Hour) + `,"spec":{"replicas":4},"status":{"availableReplicas":4,
					"conditions":[{"type":"Progressing","status":"False","reason":"ProgressDeadlineExceeded"}]}}`,
				`{` + meta("search-prod", "indexer", 90*24*time.Hour) + `,"spec":{"replicas":3},"status":{"availableReplicas":2}}`,
			},
			"/apis/autoscaling/v2/horizontalpodautoscalers": {
				`{` + meta("shop-prod", "storefront", 90*24*time.Hour) + `,"spec":{"minReplicas":4,"maxReplicas":20},"status":{"currentReplicas":20,
					"conditions":[{"type":"ScalingLimited","status":"True","reason":"TooManyReplicas"}]}}`,
			},
		},
		events: []string{
			event("payments-prod", "Pod", "checkout-7c9d8f6b5-x2k8p", "BackOff", "Back-off restarting failed container app in pod checkout-7c9d8f6b5-x2k8p", 212, 20*time.Second),
			event("payments-prod", "Pod", "checkout-7c9d8f6b5-m4wqz", "BackOff", "Back-off restarting failed container app in pod checkout-7c9d8f6b5-m4wqz", 198, 45*time.Second),
			event("search-prod", "Pod", "indexer-5d7f9c8b6-9hx2v", "Unhealthy", "Readiness probe failed: HTTP probe failed with statuscode: 503", 37, 2*time.Minute),
		}},
	{name: "prod-us-east", version: "v1.36.5", nodes: 24, pods: 251, cpu: 38, mem: 57, young: 1,
		appearsOnVisit4: pod("shop-prod", "cart-6b8c7d9f4", "cart-6b8c7d9f4-t7n3q", waiting("ImagePullBackOff"))},
	{name: "staging", version: "v1.36.5", nodes: 9, pods: 96, cpu: 22, mem: 44,
		extra: map[string][]string{
			"/apis/cert-manager.io/v1/certificates": {cert("shop-test", "storefront-tls", 3*time.Hour), cert("payments-test", "checkout-tls", 2*time.Hour)},
			"/apis/batch/v1/cronjobs": {
				`{` + meta("reports-test", "nightly-export", 60*24*time.Hour) + `,"spec":{"schedule":"0 * * * *"},
					"status":{"lastScheduleTime":"` + ago(25*time.Minute) + `","lastSuccessfulTime":"` + ago(26*time.Hour) + `"}}`,
			},
		},
		events: []string{
			event("shop-test", "HorizontalPodAutoscaler", "storefront", "FailedGetResourceMetric", "failed to get cpu utilization: did not receive metrics for targeted pods", 64, 30*time.Second),
			event("reports-test", "Job", "nightly-export-29431200", "BackoffLimitExceeded", "Job has reached the specified backoff limit", 1, 24*time.Minute),
		}},
	{name: "data-platform", version: "v1.36.5", nodes: 12, pods: 74, cpu: 71, mem: 78,
		extra: map[string][]string{
			"/api/v1/pods":                   {pod("ingest", "kafka", "kafka-2", running)},
			"/api/v1/persistentvolumeclaims": {`{` + meta("ingest", "kafka-data", 200*24*time.Hour) + `,"status":{"phase":"Bound"}}`},
			"/apis/batch/v1/jobs": {
				`{` + meta("warehouse", "backfill-orders-2026-12", 5*time.Hour) + `,"status":{"conditions":[{"type":"Failed","status":"True","reason":"BackoffLimitExceeded"}]}}`,
			},
		},
		events: []string{event("ingest", "Pod", "kafka-2", "Unhealthy", "Liveness probe failed: command timed out", 3, 4*time.Minute)}},
	{name: "dev", version: "v1.35.9", nodes: 6, pods: 58, cpu: 12, mem: 31,
		extra: map[string][]string{
			"/apis/apps/v1/daemonsets": {`{` + meta("kube-system", "node-exporter", 300*24*time.Hour) + `,"status":{"desiredNumberScheduled":6,"numberAvailable":5}}`},
		}},
	{name: "ci-runners", version: "v1.36.5", nodes: 8, pods: 43, cpu: 64, mem: 52, young: 5, removed: 6},
}

var (
	mu     sync.Mutex
	visits = map[string]int{}
)

func (c cluster) list(path string) string {
	items := append([]string{}, c.extra[path]...)
	switch path {
	case "/api/v1/nodes":
		for n := range c.nodes {
			age := 20 * 24 * time.Hour
			if n < c.young {
				age = 20 * time.Minute
			}
			items = append(items, fmt.Sprintf(`{"metadata":{"name":"node-%d","creationTimestamp":%q},"status":{"nodeInfo":{"kubeletVersion":%q},
				"allocatable":{"cpu":"4","memory":"16Gi"},"conditions":[{"type":"Ready","status":"True"}]}}`, n, ago(age), c.version))
		}
	case "/api/v1/pods":
		for n := range c.pods {
			items = append(items, fmt.Sprintf(`{"metadata":{"name":"app-%d","namespace":"apps","creationTimestamp":%q},"status":%s}`, n, ago(48*time.Hour), running))
		}
		mu.Lock()
		visits[c.name]++
		if visits[c.name] >= 4 && c.appearsOnVisit4 != "" {
			items = append(items, c.appearsOnVisit4)
		}
		mu.Unlock()
	case "/apis/metrics.k8s.io/v1beta1/nodes":
		for n := range c.nodes {
			items = append(items, fmt.Sprintf(`{"metadata":{"name":"node-%d"},"usage":{"cpu":"%dm","memory":"%dMi"}}`, n, c.cpu*40, c.mem*16384/100))
		}
	case "/apis/metrics.k8s.io/v1beta1/pods":
		items = append(items, `{"metadata":{"name":"kafka-2","namespace":"ingest"},"containers":[{"name":"app","usage":{"memory":"990Mi"}}]}`)
	}
	return `{"items":[` + strings.Join(items, ",") + `]}`
}

func (c cluster) serve(w http.ResponseWriter, r *http.Request, path string) {
	switch {
	case r.Method != http.MethodGet:
		http.Error(w, "read-only", http.StatusMethodNotAllowed)
	case path == "/version":
		fmt.Fprintf(w, `{"gitVersion":%q}`, c.version)
	case path == "/api/v1/events" && strings.Contains(r.URL.RawQuery, "RemovingNode"):
		var gone []string
		for n := range c.removed {
			gone = append(gone, event("", "Node", fmt.Sprintf("old-node-%d", n), "RemovingNode", "Removing Node from Controller", 1, 15*time.Minute))
		}
		fmt.Fprint(w, `{"items":[`+strings.Join(gone, ",")+`]}`)
	case path == "/api/v1/events":
		fmt.Fprint(w, `{"items":[`+strings.Join(c.events, ",")+`]}`)
	case strings.HasSuffix(path, "/proxy/stats/summary"):
		fmt.Fprint(w, `{"pods":[{"volume":[{"usedBytes":94,"capacityBytes":100,"pvcRef":{"name":"kafka-data","namespace":"ingest"}}]}]}`)
	default:
		fmt.Fprint(w, c.list(path))
	}
}

func main() {
	kubeconfig := flag.String("kubeconfig", "kdash-demo.yaml", "where to write the kubeconfig for the demo clusters")
	flag.Parse()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	var config strings.Builder
	config.WriteString("apiVersion: v1\nkind: Config\nusers:\n- name: demo\n  user: {}\nclusters:\n")
	for _, c := range clusters {
		fmt.Fprintf(&config, "- name: %s\n  cluster:\n    server: http://%s/%s\n", c.name, listener.Addr(), c.name)
	}
	config.WriteString("contexts:\n")
	for _, c := range clusters {
		fmt.Fprintf(&config, "- name: %s\n  context:\n    cluster: %s\n    user: demo\n", c.name, c.name)
	}
	if err := os.WriteFile(*kubeconfig, []byte(config.String()), 0o600); err != nil {
		log.Fatal(err)
	}
	log.Printf("demo clusters on %s, kubeconfig in %s", listener.Addr(), *kubeconfig)
	log.Fatal(http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, c := range clusters {
			if path, ok := strings.CutPrefix(r.URL.Path, "/"+c.name); ok {
				c.serve(w, r, path)
				return
			}
		}
		http.NotFound(w, r)
	})))
}

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const requestTimeout = 30 * time.Second

// quantity parses a Kubernetes quantity such as "250m" or "8Gi", in thousandths when milli is set; 0 when it does not parse.
func quantity(s string, milli bool) int64 {
	q, err := resource.ParseQuantity(s)
	switch {
	case err != nil:
		return 0
	case milli:
		return q.MilliValue()
	}
	return q.Value()
}

// api reads one cluster. It only ever sends GET requests.
type api struct {
	host string
	http *http.Client
}

// helperStderr, when set, is where credential helpers write instead of the terminal.
var helperStderr *os.File

var (
	apisMu sync.Mutex
	// apis keeps one client per context, so a credential helper's token is reused until it expires.
	apis = map[string]*api{}
)

func connect(cluster string) (*api, error) {
	apisMu.Lock()
	defer apisMu.Unlock()
	if a := apis[cluster]; a != nil {
		return a, nil
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{CurrentContext: cluster}).ClientConfig()
	if err != nil {
		return nil, err
	}
	if cfg.ExecProvider != nil {
		// A helper that prompts would fight the TUI for the keyboard.
		cfg.ExecProvider.StdinUnavailable = true
		cfg.ExecProvider.StdinUnavailableMessage = "kdash runs credential helpers without a terminal"
	}
	// The helper inherits the stderr that exists while its client is built.
	if helperStderr != nil {
		saved := os.Stderr
		os.Stderr = helperStderr
		defer func() { os.Stderr = saved }()
	}
	client, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, err
	}
	apis[cluster] = &api{host: strings.TrimRight(cfg.Host, "/"), http: client}
	return apis[cluster], nil
}

func (a *api) get(path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.host+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		// The wrapped error says what went wrong without repeating the URL.
		var wrapped *url.Error
		if errors.As(err, &wrapped) {
			err = wrapped.Err
		}
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var status struct{ Reason, Message string }
		_ = json.Unmarshal(body, &status)
		return nil, fmt.Errorf("%s: %s", cmp.Or(status.Reason, resp.Status), cmp.Or(status.Message, "request failed"))
	}
	return body, nil
}

func (a *api) list(kind, path string) ([]object, error) {
	raw, err := a.get(path)
	if err != nil {
		return nil, err
	}
	var list struct{ Items []object }
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	// A list response leaves the kind off its items.
	for i := range list.Items {
		list.Items[i].Kind = kind
	}
	return list.Items, nil
}

var resources = []struct {
	kind, path string
	required   bool
}{
	{"Node", "/api/v1/nodes", true},
	{"Pod", "/api/v1/pods", true},
	{"Deployment", "/apis/apps/v1/deployments", true},
	{"StatefulSet", "/apis/apps/v1/statefulsets", true},
	{"DaemonSet", "/apis/apps/v1/daemonsets", true},
	{"Job", "/apis/batch/v1/jobs", true},
	{"CronJob", "/apis/batch/v1/cronjobs", true},
	{"HorizontalPodAutoscaler", "/apis/autoscaling/v2/horizontalpodautoscalers", false},
	{"PersistentVolumeClaim", "/api/v1/persistentvolumeclaims", false},
}

type usageList struct {
	Items []struct {
		Metadata   struct{ Name, Namespace string }
		Usage      struct{ CPU, Memory string }
		Containers []struct {
			Name  string
			Usage struct{ Memory string }
		}
	}
}

func parseNodeMetrics(raw []byte) map[string]usage {
	var list usageList
	_ = json.Unmarshal(raw, &list)
	nodes := map[string]usage{}
	for _, item := range list.Items {
		nodes[item.Metadata.Name] = usage{quantity(item.Usage.CPU, true), quantity(item.Usage.Memory, false)}
	}
	return nodes
}

func parsePodMetrics(raw []byte) map[string]map[string]int64 {
	var list usageList
	_ = json.Unmarshal(raw, &list)
	pods := map[string]map[string]int64{}
	for _, item := range list.Items {
		containers := map[string]int64{}
		for _, c := range item.Containers {
			containers[c.Name] = quantity(c.Usage.Memory, false)
		}
		pods[item.Metadata.Namespace+"/"+item.Metadata.Name] = containers
	}
	return pods
}

// parseVolumes reads a kubelet stats summary into percent full per PVC.
func parseVolumes(raw []byte) map[string]int {
	var summary struct {
		Pods []struct {
			Volume []struct {
				UsedBytes, CapacityBytes int64
				PvcRef                   *struct{ Name, Namespace string }
			}
		}
	}
	_ = json.Unmarshal(raw, &summary)
	volumes := map[string]int{}
	for _, pod := range summary.Pods {
		for _, v := range pod.Volume {
			if v.PvcRef != nil && v.CapacityBytes > 0 {
				volumes[v.PvcRef.Namespace+"/"+v.PvcRef.Name] = int(v.UsedBytes * 100 / v.CapacityBytes)
			}
		}
	}
	return volumes
}

// volumeUsage asks the kubelet of each node that runs a pod with a PVC. ok is false when no node answered.
func (a *api) volumeUsage(items []object) (volumes map[string]int, ok bool) {
	nodes := map[string]bool{}
	for _, o := range items {
		for _, v := range o.Spec.Volumes {
			if o.Kind == "Pod" && v.PersistentVolumeClaim != nil && o.Spec.NodeName != "" {
				nodes[o.Spec.NodeName] = true
			}
		}
	}
	volumes, ok = map[string]int{}, len(nodes) == 0
	var mu sync.Mutex
	var wg sync.WaitGroup
	for node := range nodes {
		wg.Go(func() {
			raw, err := a.get("/api/v1/nodes/" + url.PathEscape(node) + "/proxy/stats/summary")
			if err != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			ok = true
			for pvc, full := range parseVolumes(raw) {
				volumes[pvc] = full
			}
		})
	}
	wg.Wait()
	return volumes, ok
}

type clusterState struct {
	loaded bool
	err    error
	stats  stats
	issues []issue
	events []event
	// eventsErr is set when the events could not be listed, which is not the same as having none.
	eventsErr error
	version   string
	certs     []object
	volumes   map[string]int
	// full records that a slow refresh has succeeded, so version, certs and volumes are known.
	full bool
}

// loadWithin gives up on a load that outlasts the limit, as one does when a credential helper hangs:
// nothing can interrupt the helper, and without a result the cluster would block every later refresh.
func loadWithin(limit time.Duration, cluster string, prev clusterState, slow bool) clusterState {
	done := make(chan clusterState, 1)
	go func() { done <- load(cluster, prev, slow) }()
	select {
	case state := <-done:
		return state
	case <-time.After(limit):
		// A copy: the abandoned load still reads prev.
		state := prev
		state.loaded, state.err = true, errors.New("timed out waiting for the cluster or its credential helper")
		// Like any failed load, it reports no issues or events of its own.
		state.issues, state.events, state.eventsErr = nil, nil, nil
		return state
	}
}

// load fails only when a required list does; the other sources are optional. prev supplies the
// version, certificates and volume usage on refreshes that skip fetching them.
func load(cluster string, prev clusterState, slow bool) clusterState {
	state := clusterState{loaded: true, version: prev.version, certs: prev.certs, volumes: prev.volumes, full: prev.full}
	a, err := connect(cluster)
	if err != nil {
		state.err = err
		return state
	}
	var snap snapshot
	// One request goes first: a failing credential helper is started again by every request that needs it.
	if snap.items, state.err = a.list(resources[0].kind, resources[0].path); state.err != nil {
		return state
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, r := range resources[1:] {
		wg.Go(func() {
			items, err := a.list(r.kind, r.path)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				snap.items = append(snap.items, items...)
			} else if r.required && state.err == nil {
				state.err = err
			}
		})
	}
	wg.Go(func() {
		raw, err := a.get("/api/v1/events?fieldSelector=" + url.QueryEscape("type=Warning"))
		state.events, state.eventsErr = parseEvents(cluster, raw), err
	})
	wg.Go(func() {
		if raw, err := a.get("/api/v1/events?fieldSelector=" + url.QueryEscape("involvedObject.kind=Node,reason=RemovingNode")); err == nil {
			snap.removed = removedNodes(parseEvents(cluster, raw), time.Now())
		}
	})
	wg.Go(func() {
		if raw, err := a.get("/apis/metrics.k8s.io/v1beta1/nodes"); err == nil {
			snap.metrics.nodes = parseNodeMetrics(raw)
		}
	})
	wg.Go(func() {
		if raw, err := a.get("/apis/metrics.k8s.io/v1beta1/pods"); err == nil {
			snap.metrics.pods = parsePodMetrics(raw)
		}
	})
	if slow {
		wg.Go(func() {
			if raw, err := a.get("/version"); err == nil {
				var version struct{ GitVersion string }
				_ = json.Unmarshal(raw, &version)
				state.version = version.GitVersion
			}
		})
		wg.Go(func() {
			// A failed fetch keeps the known certificates, so their issues do not vanish.
			if certs, err := a.list("Certificate", "/apis/cert-manager.io/v1/certificates"); err == nil {
				state.certs = certs
			}
		})
	}
	wg.Wait()
	if state.err != nil {
		return state
	}
	if slow {
		state.full = true
		if volumes, ok := a.volumeUsage(snap.items); ok {
			state.volumes = volumes
		}
	}
	snap.items = append(snap.items, state.certs...)
	snap.version, snap.volumes = state.version, state.volumes
	state.stats, state.issues = analyze(cluster, snap, time.Now())
	return state
}

// kubeContexts returns one context per cluster, the shortest-named, and each one's cluster name as AWS and Dash0 know it.
func kubeContexts() (names []string, clusterNames map[string]string, err error) {
	cfg, err := clientcmd.NewDefaultClientConfigLoadingRules().Load()
	if err != nil {
		return nil, nil, err
	}
	perCluster := map[string]string{}
	clusterNames = map[string]string{}
	for name, c := range cfg.Contexts {
		if best, seen := perCluster[c.Cluster]; !seen || len(name) < len(best) || len(name) == len(best) && name < best {
			perCluster[c.Cluster] = name
		}
		// An EKS cluster is listed by ARN; the part after the last slash is its name.
		clusterNames[name] = c.Cluster[strings.LastIndex(c.Cluster, "/")+1:]
	}
	for _, name := range perCluster {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, clusterNames, nil
}

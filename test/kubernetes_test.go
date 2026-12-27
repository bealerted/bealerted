package test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/discovery"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/kubernetes"
	"github.com/bealerted/bealerted/internal/service"
)

// fakeKubernetes is an API of Kubernetes. Its objects are by path of their kind, then by name.
type fakeKubernetes struct {
	*httptest.Server

	mu      sync.Mutex
	version int
	objects map[string]map[string]jsonObject
	// events are all the changes, whose number is their version.
	events map[string][]jsonObject
	// status answers to all the requests if it is not zero.
	status int
	// expired answers 410 to the next watch of all the namespaces, then becomes false.
	expired bool
	// changed is closed at each change.
	changed  chan struct{}
	requests []*http.Request
}

const (
	ruleObjects = "/apis/monitoring.coreos.com/v1/prometheusrules"
	sliceList   = "/apis/discovery.k8s.io/v1/endpointslices"
)

func newKubernetes(t *testing.T) *fakeKubernetes {
	t.Helper()
	k := &fakeKubernetes{version: 1, objects: map[string]map[string]jsonObject{}, events: map[string][]jsonObject{}, changed: make(chan struct{})}
	k.Server = httptest.NewServer(http.HandlerFunc(k.serve))
	t.Cleanup(func() {
		k.CloseClientConnections()
		k.Close()
	})
	return k
}

// split returns the kind and the namespace of a path.
func split(path string) (string, string) {
	before, after, ok := strings.Cut(path, "/namespaces/")
	if !ok {
		return path, ""
	}
	namespace, kind, _ := strings.Cut(after, "/")
	return before + "/" + kind, namespace
}

func (k *fakeKubernetes) serve(w http.ResponseWriter, r *http.Request) {
	path, namespace := split(r.URL.Path)
	k.mu.Lock()
	k.requests = append(k.requests, r)
	if k.status != 0 {
		defer k.mu.Unlock()
		w.WriteHeader(k.status)
		_, _ = fmt.Fprint(w, `{"kind":"Status","message":"told by the API"}`)
		return
	}
	in := func(o jsonObject) bool {
		return namespace == "" || o["metadata"].(jsonObject)["namespace"] == namespace
	}
	if r.FormValue("watch") == "" {
		defer k.mu.Unlock()
		items := []jsonObject{}
		for _, name := range slices.Sorted(maps.Keys(k.objects[path])) {
			if o := k.objects[path][name]; in(o) {
				items = append(items, o)
			}
		}
		// Two objects by page, whatever is asked.
		from, _ := strconv.Atoi(r.FormValue("continue"))
		more := ""
		if len(items) > from+2 {
			items, more = items[:from+2], strconv.Itoa(from+2)
		}
		_ = json.NewEncoder(w).Encode(jsonObject{"metadata": jsonObject{"resourceVersion": strconv.Itoa(k.version), "continue": more}, "items": items[from:]})
		return
	}
	if k.expired && !strings.Contains(r.URL.Path, "/namespaces/") {
		k.expired = false
		k.mu.Unlock()
		_, _ = fmt.Fprintln(w, `{"type":"ERROR","object":{"kind":"Status","code":410,"message":"too old"}}`)
		return
	}
	k.mu.Unlock()
	sent, _ := strconv.Atoi(r.FormValue("resourceVersion"))
	_, _ = fmt.Fprintf(w, `{"type":"BOOKMARK","object":{"metadata":{"resourceVersion":"%d"}}}`+"\n", sent)
	for {
		k.mu.Lock()
		changed := k.changed
		for _, event := range k.events[path] {
			if version := event["version"].(int); version > sent {
				sent = version
				if in(event["object"].(jsonObject)) {
					_ = json.NewEncoder(w).Encode(event)
				}
			}
		}
		k.mu.Unlock()
		w.(http.Flusher).Flush()
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		}
	}
}

// put creates or replaces an object, given in JSON without its metadata.
func (k *fakeKubernetes) put(path, name, content string, about ...string) {
	k.change("MODIFIED", path, name, content, about...)
}

func (k *fakeKubernetes) remove(path, name string) { k.change("DELETED", path, name, "{}") }

func (k *fakeKubernetes) change(kind, path, name, content string, about ...string) {
	o := jsonObject{}
	metadata := jsonObject{}
	if err := json.Unmarshal([]byte(content), &o); err != nil {
		panic(err)
	}
	for _, text := range about {
		if err := json.Unmarshal([]byte(text), &metadata); err != nil {
			panic(err)
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.version++
	metadata["namespace"], metadata["name"], _ = cut(name)
	metadata["resourceVersion"] = strconv.Itoa(k.version)
	o["metadata"] = metadata
	if k.objects[path] == nil {
		k.objects[path] = map[string]jsonObject{}
	}
	if kind == "DELETED" {
		delete(k.objects[path], name)
	} else {
		k.objects[path][name] = o
	}
	k.events[path] = append(k.events[path], jsonObject{"type": kind, "version": k.version, "object": o})
	close(k.changed)
	k.changed = make(chan struct{})
}

func cut(name string) (string, string, bool) { return strings.Cut(name, "/") }

// answer gives the same status to all the requests, and cuts those in progress. Zero ends this.
func (k *fakeKubernetes) answer(status int) {
	k.mu.Lock()
	k.status = status
	k.mu.Unlock()
	k.CloseClientConnections()
}

func (k *fakeKubernetes) seen() []*http.Request {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.requests)
}

// follow returns the names of the objects known by a watcher, until the end of the test.
func follow(t *testing.T, k *fakeKubernetes, c kubernetes.Config, resource kubernetes.Resource) (func() string, *kubernetes.Watcher[kubernetes.Object]) {
	t.Helper()
	c.URL, _ = url.Parse(k.URL)
	c.Timeout = time.Second
	client, err := kubernetes.New(c)
	if err != nil {
		t.Fatal(err)
	}
	w := kubernetes.NewWatcher[kubernetes.Object](client, resource, client.Namespaces[0], func() {}, slog.New(slog.DiscardHandler))
	t.Cleanup(runInBackground(w.Run))
	return func() string {
		objects, _, _ := w.Objects()
		return strings.Join(slices.Sorted(maps.Keys(objects)), " ")
	}, w
}

func TestKubernetesWatch(t *testing.T) {
	k := newKubernetes(t)
	for _, name := range []string{"a/1", "a/2", "b/3", "b/4", "b/5"} {
		k.put(ruleObjects, name, "{}")
	}
	rulesOf := kubernetes.Resource{Path: "/apis/monitoring.coreos.com/v1", Name: "prometheusrules", Labels: "a=b", Fields: "metadata.name!=x"}
	names, w := follow(t, k, kubernetes.Config{}, rulesOf)
	waitFor(t, "all the pages", func() bool { return names() == "a/1 a/2 b/3 b/4 b/5" })
	one, _ := follow(t, k, kubernetes.Config{Namespaces: []string{"b"}}, rulesOf)
	waitFor(t, "a single namespace", func() bool { return one() == "b/3 b/4 b/5" })

	k.put(ruleObjects, "a/6", "{}")
	k.remove(ruleObjects, "b/3")
	waitFor(t, "changes", func() bool { return names() == "a/1 a/2 a/6 b/4 b/5" && one() == "b/4 b/5" })

	// A cut connection goes on from the last version, without reading everything again.
	lists := func() int {
		count := 0
		for _, r := range k.seen() {
			if r.FormValue("watch") == "" && r.FormValue("continue") == "" {
				count++
			}
		}
		return count
	}
	k.CloseClientConnections()
	k.put(ruleObjects, "a/7", "{}")
	waitFor(t, "a change after a cut", func() bool { return strings.Contains(names(), "a/7") })
	if n := lists(); n != 2 {
		t.Errorf("%d lists after a cut, want one for each watcher", n)
	}

	// A version that is too old needs everything again.
	k.mu.Lock()
	k.expired = true
	delete(k.objects[ruleObjects], "a/1")
	k.mu.Unlock()
	k.CloseClientConnections()
	waitFor(t, "a new list", func() bool { return lists() == 3 })

	// An outage forgets nothing.
	// The list was asked for: its answer comes later.
	waitFor(t, "its content", func() bool { return names() == "a/2 a/6 a/7 b/4 b/5" })
	before := names()
	k.answer(http.StatusForbidden)
	waitFor(t, "a failure", func() bool { _, _, err := w.Objects(); return err != nil })
	if _, known, err := w.Objects(); !known || names() != before || w.Failures() == 0 || !strings.Contains(err.Error(), "the rights list and watch are missing for prometheusrules in all the namespaces") {
		t.Errorf("during the outage: %q, want %q, %v", names(), before, err)
	}
	k.put(ruleObjects, "c/8", "{}")
	k.remove(ruleObjects, "a/7")
	k.answer(0)
	waitFor(t, "the end of the outage", func() bool { _, _, err := w.Objects(); return err == nil && names() == "a/2 a/6 b/4 b/5 c/8" })
	for _, r := range k.seen() {
		if r.Method != http.MethodGet || r.FormValue("labelSelector") != "a=b" || r.FormValue("fieldSelector") != "metadata.name!=x" {
			t.Errorf("request %s %s", r.Method, r.URL)
		}
	}
}

func TestKubernetesErrors(t *testing.T) {
	for status, want := range map[int]string{
		401: "refuses the token",
		403: "the rights list and watch are missing for pods in the namespace a",
		404: "the API of Kubernetes has no pods",
		500: "told by the API",
	} {
		k := newKubernetes(t)
		k.status = status
		_, w := follow(t, k, kubernetes.Config{Namespaces: []string{"a"}}, kubernetes.Resource{Path: "/api/v1", Name: "pods"})
		waitFor(t, want, func() bool { _, _, err := w.Objects(); return err != nil })
		if _, known, err := w.Objects(); known || !strings.Contains(err.Error(), want) {
			t.Errorf("%d: %v, want %s", status, err, want)
		}
	}
	// A server that is not Kubernetes must not look like an API without any object.
	for _, answer := range []string{"{}", "[]", "<html>", `{"items":[]}`, `{"metadata":{"resourceVersion":"1"}}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, answer) }))
		defer server.Close()
		_, w := follow(t, &fakeKubernetes{Server: server}, kubernetes.Config{}, kubernetes.Resource{Path: "/api/v1", Name: "pods"})
		waitFor(t, answer, func() bool { _, _, err := w.Objects(); return err != nil })
		if _, known, err := w.Objects(); known || !strings.Contains(err.Error(), "invalid answer") {
			t.Errorf("%s: %v", answer, err)
		}
	}
}

// Inside a cluster, everything comes from what Kubernetes gives to the container.
func TestKubernetesInCluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := kubernetes.New(kubernetes.Config{}); err == nil || !strings.Contains(err.Error(), "api_server is required") {
		t.Errorf("outside a cluster: %v", err)
	}
	tokens := make(chan string, 1000)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokens <- r.Header.Get("Authorization") + " " + r.URL.Path
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	t.Setenv("KUBERNETES_SERVICE_HOST", u.Hostname())
	t.Setenv("KUBERNETES_SERVICE_PORT", u.Port())
	directory := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("ca.crt", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
	write("token", "first\n")
	c := kubernetes.Config{Config: httpclient.Config{Timeout: time.Second}, OwnNamespace: true, Namespaces: []string{"b"}, ServiceAccount: directory}
	if _, err := kubernetes.New(c); err == nil || !strings.Contains(err.Error(), "the namespace of this program is not known") {
		t.Errorf("without namespace: %v", err)
	}
	write("namespace", "mine")
	client, err := kubernetes.New(c)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(client.Namespaces, []string{"b", "mine"}) {
		t.Errorf("namespaces = %v", client.Namespaces)
	}
	w := kubernetes.NewWatcher[kubernetes.Object](client, kubernetes.Resource{Path: "/api/v1", Name: "pods"}, "mine", func() {}, slog.New(slog.DiscardHandler))
	// Kubernetes replaces the token every hour.
	for _, token := range []string{"first", "second"} {
		write("token", token)
		_ = w.Load(t.Context())
		if got, want := <-tokens, "Bearer "+token+" /api/v1/namespaces/mine/pods"; got != want {
			t.Errorf("request %q, want %q", got, want)
		}
	}
}

// These objects and the expected labels were compared with those of a real Prometheus 3.17.
func addObjects(k *fakeKubernetes) {
	k.put("/api/v1/services", "m/vm", `{"spec":{"type":"ClusterIP","clusterIP":"10.0.0.1","ports":[{"name":"http","port":80,"protocol":"TCP"}]}}`, `{"labels":{"app.kubernetes.io/name":"vm"},"annotations":{"a/b":"c"}}`)
	k.put("/api/v1/services", "m/dual", `{"spec":{"ipFamilyPolicy":"PreferDualStack","ipFamilies":["IPv4","IPv6"]}}`)
	k.put("/api/v1/services", "x/lb", `{"spec":{"type":"LoadBalancer","loadBalancerIP":"1.1.1.1","ports":[{"port":81}]},"status":{"loadBalancer":{"ingress":[{"ip":"5.5.5.5"},{"hostname":"h"},{"ip":"6.6.6.6"}]}}}`)
	k.put("/api/v1/services", "x/ext", `{"spec":{"type":"ExternalName","externalName":"example.com","ports":[{"port":82}]}}`)
	k.put("/api/v1/pods", "m/vm-0", `{"spec":{"nodeName":"n1","initContainers":[{"name":"init","image":"i:1","ports":[{"containerPort":7000}]}],
		"containers":[{"name":"vm","image":"vm:1","ports":[{"name":"http","containerPort":8428,"protocol":"TCP"},{"name":"more","containerPort":9}]},{"name":"side","image":"s:1"}]},
		"status":{"phase":"Running","podIP":"10.1.0.1","hostIP":"9.9.9.9","conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"name":"vm","containerID":"c1"}]}}`,
		`{"uid":"u-1","ownerReferences":[{"kind":"Other","name":"o"},{"kind":"StatefulSet","name":"vm","controller":true}]}`)
	k.put("/api/v1/pods", "m/pending", `{"spec":{"containers":[{"name":"vm","ports":[{"containerPort":1}]}]},"status":{"phase":"Pending"}}`)
	k.put(sliceList, "m/vm-1", `{"addressType":"IPv4","ports":[{"name":"http","port":8428,"protocol":"TCP","appProtocol":"http"}],
		"endpoints":[{"addresses":["10.1.0.1"],"conditions":{"ready":true,"terminating":false},"nodeName":"n1","zone":"z1","targetRef":{"kind":"Pod","namespace":"m","name":"vm-0"}},
		{"addresses":["10.1.0.2"],"conditions":{"ready":false},"hostname":"h2"}]}`, `{"labels":{"kubernetes.io/service-name":"vm"}}`)
	k.put(sliceList, "m/dual-4", `{"addressType":"IPv4","ports":[{"port":5}],"endpoints":[{"addresses":["10.2.0.1"]}]}`, `{"labels":{"kubernetes.io/service-name":"dual"}}`)
	k.put(sliceList, "m/dual-6", `{"addressType":"IPv6","ports":[{"port":5}],"endpoints":[{"addresses":["fd00::1"]}]}`, `{"labels":{"kubernetes.io/service-name":"dual"}}`)
	k.put("/api/v1/endpoints", "m/vm", `{"subsets":[{"ports":[{"name":"http","port":8428,"protocol":"TCP"}],"addresses":[{"ip":"10.1.0.1","nodeName":"n1","targetRef":{"kind":"Pod","namespace":"m","name":"vm-0"}}],"notReadyAddresses":[{"ip":"10.1.0.2","hostname":"h2"}]}]}`)
}

func TestKubernetesDiscovery(t *testing.T) {
	k := newKubernetes(t)
	addObjects(k)
	sd := func(role, more string) string {
		return "kubernetes_sd_configs: [{api_server: '" + k.URL + "', role: " + role + more + "}]"
	}
	const m = "__meta_kubernetes_"
	for name, test := range map[string]struct {
		role, more string
		labels     []string
		want       []string
	}{
		"slices": {"endpointslice", "", []string{
			m + "endpointslice_name", m + "namespace", m + "service_name", m + "service_label_app_kubernetes_io_name", m + "service_annotationpresent_a_b",
			m + "endpointslice_port_name", m + "endpointslice_endpoint_conditions_ready", m + "endpointslice_endpoint_conditions_serving", m + "endpointslice_endpoint_zone", m + "endpointslice_endpoint_hostname",
			m + "pod_name", m + "pod_ready", m + "pod_container_name", m + "pod_container_init", m + "pod_container_port_name", m + "pod_controller_kind", m + "pod_uid", m + "pod_container_id",
		}, []string{
			"http://10.1.0.1:7000/vm-1~m~vm~vm~true~~~~~~vm-0~true~init~true~~StatefulSet~u-1~",
			"http://10.1.0.1:8428/vm-1~m~vm~vm~true~http~true~~z1~~vm-0~true~vm~false~http~StatefulSet~u-1~",
			"http://10.1.0.1:9/vm-1~m~vm~vm~true~~~~~~vm-0~true~vm~false~more~StatefulSet~u-1~",
			"http://10.1.0.2:8428/vm-1~m~vm~vm~true~http~false~~~h2~~~~~~~~",
			"http://10.2.0.1:5/dual-4~m~dual~~~~~~~~~~~~~~~",
		}},
		"endpoints": {"endpoints", "", []string{
			m + "endpoints_name", m + "service_name", m + "endpoint_ready", m + "endpoint_port_name", m + "endpoint_node_name", m + "endpoint_hostname", m + "endpoint_address_target_name", m + "pod_container_image",
		}, []string{
			"http://10.1.0.1:7000/vm~vm~~~~~~i:1", "http://10.1.0.1:8428/vm~vm~true~http~n1~~vm-0~vm:1",
			"http://10.1.0.1:9/vm~vm~~~~~~vm:1", "http://10.1.0.2:8428/vm~vm~false~http~~h2~~",
		}},
		"services": {"service", "", []string{
			m + "namespace", m + "service_type", m + "service_port_name", m + "service_cluster_ip", m + "service_external_name", m + "service_loadbalancer_ip", m + "service_loadbalancer_ips",
		}, []string{
			"http://ext.x.svc:82/x~ExternalName~~~example.com~~", "http://lb.x.svc:81/x~LoadBalancer~~~~1.1.1.1~,5.5.5.5,6.6.6.6,", "http://vm.m.svc:80/m~ClusterIP~http~10.0.0.1~~~",
		}},
		"pods": {"pod", "", []string{
			m + "namespace", m + "pod_name", m + "pod_container_name", m + "pod_container_id", m + "pod_container_port_number", m + "pod_phase", m + "pod_host_ip", m + "pod_node_name",
		}, []string{
			"http://10.1.0.1/m~vm-0~side~~~Running~9.9.9.9~n1", "http://10.1.0.1:7000/m~vm-0~init~~7000~Running~9.9.9.9~n1",
			"http://10.1.0.1:8428/m~vm-0~vm~c1~8428~Running~9.9.9.9~n1", "http://10.1.0.1:9/m~vm-0~vm~c1~9~Running~9.9.9.9~n1",
		}},
	} {
		got, status := discover(t, sd(test.role, test.more)+", "+labelsInPath(test.labels...), nil)
		if status.LastError != "" || !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: %s\n%s\nwant\n%s", name, status.LastError, strings.Join(got, "\n"), strings.Join(test.want, "\n"))
		}
	}
	// Each selector is only for its kind.
	before := len(k.seen())
	discover(t, sd("endpointslice", ", namespaces: {names: [m]}, selectors: [{role: endpointslice, label: 'a=b'}, {role: pod, field: 'spec.nodeName=n'}]"), nil)
	asked := map[string]string{}
	for _, r := range k.seen()[before:] {
		asked[r.URL.Path] = r.FormValue("labelSelector") + r.FormValue("fieldSelector")
	}
	if want := map[string]string{"/apis/discovery.k8s.io/v1/namespaces/m/endpointslices": "a=b", "/api/v1/namespaces/m/pods": "spec.nodeName=n", "/api/v1/namespaces/m/services": ""}; !reflect.DeepEqual(asked, want) {
		t.Errorf("selectors: %v, want %v", asked, want)
	}
}

func TestKubernetesDiscoveryChanges(t *testing.T) {
	k := newKubernetes(t)
	c, err := parseServer(t, "alertmanagers", "kubernetes_sd_configs: [{api_server: '"+k.URL+"', role: service}]")
	if err != nil {
		t.Fatal(err)
	}
	d, err := discovery.New(*c.Alertmanagers[0].Discovery, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runInBackground(func(ctx context.Context) { d.Run(ctx, func([]*url.URL) {}) }))
	found := func(want string) func() bool {
		return func() bool {
			targets, known := d.Targets()
			names := []string{}
			for _, u := range targets {
				names = append(names, u.Host)
			}
			return known && strings.Join(names, " ") == want
		}
	}
	waitFor(t, "an empty answer", found(""))
	k.put("/api/v1/services", "m/a", `{"spec":{"ports":[{"port":1}]}}`)
	waitFor(t, "a new service", found("a.m.svc:1"))
	k.answer(http.StatusInternalServerError)
	waitFor(t, "a failure", func() bool { return d.Status().LastError != "" })
	if status := d.Status(); !found("a.m.svc:1")() || status.Failures == 0 || !strings.Contains(status.LastError, "told by the API") {
		t.Errorf("during an outage: %+v", status)
	}
	k.put("/api/v1/services", "m/b", `{"spec":{"ports":[{"port":2}]}}`)
	k.answer(0)
	waitFor(t, "the end of the outage", func() bool { return found("a.m.svc:1 b.m.svc:2")() && d.Status().LastError == "" })
	k.remove("/api/v1/services", "m/a")
	waitFor(t, "a service that is removed", found("b.m.svc:2"))
}

func TestKubernetesConfigErrors(t *testing.T) {
	const metrics = "datasources: [{name: a, type: prometheus, url: 'http://a'}, {name: l, type: victorialogs, url: 'http://l'}]\n"
	sd := func(text string) string {
		return metrics + "alertmanagers: [{name: x, kubernetes_sd_configs: [{" + text + "}]}]"
	}
	for text, want := range map[string]string{
		sd("namespaces: {names: [a]}"):         "role is required",
		sd("role: node"):                       "the role node is not supported",
		sd("role: ingress"):                    "the role ingress is not supported",
		sd("role: thing"):                      `unknown role "thing"`,
		sd("role: pod, kubeconfig_file: a"):    "kubeconfig_file is not supported",
		sd("role: pod, bearer_token_file: a"):  "bearer_token_file requires api_server",
		sd("role: pod, tls: {ca_file: a}"):     "tls requires api_server",
		sd("role: pod, api_server: 'ftp://a'"): "invalid api_server",
		sd("role: pod, api_server: 'https://a', namespaces: {own_namespace: true}"):      "own_namespace cannot be used with api_server",
		sd("role: pod, namespaces: {names: ['']}"):                                       "names must not have an empty text",
		sd("role: pod, selectors: [{role: service, label: a}]"):                          "a selector can only be about: pod",
		sd("role: endpoints, selectors: [{role: pod, label: a}, {role: pod, label: b}]"): "two selectors are about the role pod",
		sd("role: endpoints, selectors: [{label: a}]"):                                   "role is required",
		sd("role: pod, attach_metadata: {node: true}"):                                   `unknown field "attach_metadata"`,
		"kubernetes_rules: [{}]":                                                         "datasources must have at least one data source",
		metrics + "kubernetes_rules: [{}, {}]":                                           `kubernetes_rules "kubernetes" is defined twice`,
		metrics + "kubernetes_rules: [{name: ''}]":                                       "name must not be empty",
		metrics + "kubernetes_rules: [{datasource: z}]":                                  `unknown data source "z"`,
		metrics + "kubernetes_rules: [{datasource: l, headers: {a: b}}]":                 "headers requires api_server",
		"datasources: [{name: a, type: prometheus, url: 'http://a'}, {name: b, type: prometheus, url: 'http://b'}]\nkubernetes_rules: [{}]": "several data sources match",
	} {
		if _, err := config.Parse("c.yml", []byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s:\n%v, want %s", text, err, want)
		}
	}
	c, err := config.Parse("c.yml", []byte(metrics+"kubernetes_rules: [{selector: 'a in (b, c)', timeout: 3s}, {name: other, datasource: a, api_server: 'https://k', bearer_token: s3cret, namespaces: {names: [x]}}]"))
	if err != nil || len(c.KubernetesRules) != 2 || c.KubernetesRules[0].Name != "kubernetes" || c.KubernetesRules[0].Selector != "a in (b, c)" || c.KubernetesRules[1].URL.Host != "k" {
		t.Errorf("%+v, %v", c, err)
	}
}

func alertObject(name, expr string) string {
	return `{"spec":{"groups":[{"name":"g","interval":"50ms","partial_response_strategy":"warn","rules":[{"alert":"` + name + `","expr":` + strconv.Quote(expr) + `,"annotations":{"home":"%{HOME}"}}]}]}}`
}

func kubernetesConf(metrics, api, more string) string {
	return source(metrics) + "\nkubernetes_rules: [{api_server: '" + api + "', bearer_token: s3cret" + more + "}]\n"
}

func TestKubernetesRules(t *testing.T) {
	k, metrics := newKubernetes(t), newMetrics(t, map[string][]string{"up": {"a"}, "up2": {"a"}, "down": {"a"}, "file": {"f"}})
	k.put(ruleObjects, "team/one", alertObject("One", "up"))
	k.put(ruleObjects, "team/broken", alertObject("Broken", "sum("))
	k.put(ruleObjects, "team/record", `{"spec":{"groups":[{"name":"g","rules":[{"record":"r","expr":"up"}]}]}}`)
	k.put(ruleObjects, "team/empty", `{"spec":{}}`)
	r := startService(t, kubernetesConf(metrics.URL, k.URL, ""), map[string]string{"file.yml": ruleGroup("file", "alert: File, expr: file")})
	r.waitAlerts("File/f:firing One/a:firing")
	status := func() (all []struct {
		Name    string
		Objects int
		Invalid []struct {
			File, Error string
			Kept        bool
		}
		LastError string
	}) {
		var answer struct{ KubernetesRules json.RawMessage }
		_, body := r.request("GET", "/api/bealerted/v1/status")
		if err := json.Unmarshal([]byte(body), &answer); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(answer.KubernetesRules, &all); err != nil || len(all) != 1 || strings.Contains(body, "s3cret") {
			t.Fatalf("%v: %s", err, body)
		}
		return all
	}
	s := status()[0]
	if s.Name != "kubernetes" || s.Objects != 4 || s.LastError != "" || len(s.Invalid) != 2 || s.Invalid[0].File != "kubernetes/team/broken" || s.Invalid[0].Kept ||
		!strings.HasPrefix(s.Invalid[0].Error, `group "g": rule "Broken": invalid expr`) || !strings.Contains(s.Invalid[1].Error, "recording rules require remote_write") {
		t.Errorf("status: %+v", s)
	}
	for _, line := range []string{`bealerted_kubernetes_rules_objects{name="kubernetes",state="valid"} 2`, `bealerted_kubernetes_rules_objects{name="kubernetes",state="invalid"} 2`, `bealerted_kubernetes_rules_up{name="kubernetes"} 1`} {
		if !r.metric(line) {
			t.Errorf("no metric %s", line)
		}
	}
	// A team that can only write rules must not read the environment of bealerted.
	if _, body := r.request("GET", "/api/v1/rules"); !strings.Contains(body, `"home":"%{HOME}"`) || !strings.Contains(body, `"file":"kubernetes/team/one"`) {
		t.Errorf("rules: %s", body)
	}

	// The changes come alone. An object that becomes invalid keeps its rules, and its alert.
	k.put(ruleObjects, "team/one", alertObject("One", "up ("))
	k.put(ruleObjects, "team/two", alertObject("Two", "up2"))
	k.remove(ruleObjects, "team/broken")
	r.waitAlerts("File/f:firing One/a:firing Two/a:firing")
	if s := status()[0]; s.Objects != 4 || len(s.Invalid) != 2 || s.Invalid[0].File != "kubernetes/team/one" || !s.Invalid[0].Kept {
		t.Errorf("status: %+v", s)
	}

	// An outage removes nothing, even with a reload.
	k.answer(http.StatusInternalServerError)
	waitFor(t, "a failure", func() bool { return status()[0].LastError != "" })
	r.reload()
	if got := r.alerts(); got != "File/f:firing One/a:firing Two/a:firing" || !r.metric(`bealerted_kubernetes_rules_up{name="kubernetes"} 0`) {
		t.Errorf("during an outage: %s", got)
	}
	// Other settings that do not work are refused.
	r.write("bealerted.conf", kubernetesConf(metrics.URL, k.URL, ", namespaces: {names: [team]}"))
	if code, body := r.request("POST", "/-/reload"); code != 500 || !strings.Contains(body, "told by the API") {
		t.Errorf("reload: %d %s", code, body)
	}
	if got := r.alerts(); got != "File/f:firing One/a:firing Two/a:firing" {
		t.Errorf("after a reload that fails: %s", got)
	}
	k.answer(0)
	k.put(ruleObjects, "other/three", alertObject("Three", "up"))
	k.remove(ruleObjects, "team/two")
	r.reload()
	// The content that was valid survives, and the other namespace is not read.
	r.waitAlerts("File/f:firing One/a:firing")
	k.put(ruleObjects, "team/one", alertObject("One", "down"))
	k.put(ruleObjects, "team/four", alertObject("Four", "up"))
	r.waitAlerts("File/f:firing Four/a:firing One/a:firing")
	if s := status()[0]; len(s.Invalid) != 1 {
		t.Errorf("status: %+v", s)
	}
	// Without the setting, only the files remain.
	r.write("bealerted.conf", source(metrics.URL))
	r.reload()
	r.waitAlerts("File/f:firing")
}

// An API that does not answer at the start must not stop the other rules, and its alerts go on once it
// answers: they do not wait again.
func TestKubernetesRulesLate(t *testing.T) {
	k, metrics, server := newKubernetes(t), newMetrics(t, map[string][]string{"up": {"a"}, "file": {"f"}}), newChatServer(t)
	k.put(ruleObjects, "team/one", strings.Replace(alertObject("One", "up"), `"expr"`, `"for":"1s","expr"`, 1))
	r := storedRunning(t, server.URL)
	r.write("bealerted.conf", kubernetesConf(metrics.URL, k.URL, ""))
	r.write("file.yml", ruleGroup("file", "alert: File, expr: file"))
	options := func(o *service.Options) {
		o.Config, o.Rules = filepath.Join(r.dir, "bealerted.conf"), []string{filepath.Join(r.dir, "file.yml")}
	}
	startStored(t, r, options)
	r.waitAlerts("File/f:firing One/a:firing")
	since := func() any {
		for _, a := range r.get("/api/v1/alerts", "alerts") {
			if a["labels"].(jsonObject)["alertname"] == "One" {
				return a["activeAt"]
			}
		}
		return nil
	}
	waitFor(t, "the notifications", func() bool { return server.notified() == "File:firing One:firing" })
	r.delivered(2)
	r.stop()
	k.answer(http.StatusInternalServerError)
	startStored(t, r, options)
	r.waitAlerts("File/f:firing")
	k.mu.Lock()
	k.objects[ruleObjects]["team/one"]["spec"].(jsonObject)["groups"].([]any)[0].(jsonObject)["rules"].([]any)[0].(jsonObject)["for"] = "1h"
	k.mu.Unlock()
	k.answer(0)
	r.waitAlerts("File/f:firing One/a:firing")
	if since() == nil || server.notified() != "File:firing One:firing" {
		t.Errorf("notifications: %s", server.notified())
	}
}

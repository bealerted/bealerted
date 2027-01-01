package test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/bealerted/bealerted/internal/inventory"
)

// ranThere is a data source that knows containers: "where image", those of Kubernetes with a former
// kube-state-metrics have the namespace "old".
type ranThere struct {
	*httptest.Server
	mu       sync.Mutex
	pods     []string
	machines []string
	status   int
	queries  int
}

func newRanThere(t *testing.T, pods, machines []string) *ranThere {
	t.Helper()
	s := &ranThere{status: 200, pods: pods, machines: machines}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.queries++
		names, where := s.machines, "instance"
		if strings.Contains(r.FormValue("query"), "kube_pod_container_info") {
			names, where = s.pods, "namespace"
		}
		result := []any{}
		for _, one := range names {
			place, image, _ := strings.Cut(one, " ")
			labels := map[string]string{where: place, "image": image}
			if where == "namespace" && place != "old" {
				labels["image"], labels["image_spec"] = "registry.example.com/another/name:9", image
			}
			result = append(result, map[string]any{"metric": labels, "value": []any{1767225600, "1"}})
		}
		w.WriteHeader(s.status)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *ranThere) set(status int, pods ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.pods = status, pods
}

func (s *ranThere) section() string {
	return `datasources: [{name: main, type: prometheus, url: "` + s.URL + `"}]
`
}

// findServices runs the command, and returns its code with what it writes.
func findServices(t *testing.T, arguments ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr strings.Builder
	code := inventory.Run(t.Context(), append([]string{"find"}, arguments...), "1.2.3", &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func dockerContainer(name, image string) string {
	line, _ := json.Marshal(map[string]string{"Names": name, "Image": image, "State": "running", "Status": "Up 2 hours", "Labels": "token=secret-label"})
	return string(line) + "\n"
}

func TestInventoryFindFiles(t *testing.T) {
	pod := func(namespace, phase, image string) string {
		return `{"kind":"Pod","metadata":{"namespace":"` + namespace + `"},"spec":{"initContainers":[{"image":"busybox:1.37.0"}],"containers":[{"name":"a","image":"` + image + `","env":[{"name":"PASSWORD","value":"secret-password"}]}]},"status":{"phase":"` + phase + `"}}`
	}
	files := map[string]string{
		"docker ps":   dockerContainer("cache", "redis:8.2.1-alpine") + dockerContainer("old", "docker.io/library/redis:7.4.0"),
		"stopped":     dockerContainer("cache", "redis:8.2.1") + `{"Names":"off","Image":"nginx:1.29.4","State":"exited"}`,
		"compose":     `[{"Name":"shop-cache-1","Image":"redis:8.2.1","State":"running","Status":"Up 1 second"}]`,
		"podman":      `[{"Names":["cache"],"Image":"docker.io/library/redis:8.2.1","State":"running","Created":1767225600}]`,
		"inspect":     `[{"Name":"/cache","Image":"sha256:` + strings.Repeat("ab", 32) + `","State":{"Status":"running"},"Config":{"Image":"redis:8.2.1","Env":["PASSWORD=secret-password"]}}]`,
		"pods":        `{"kind":"List","items":[` + pod("shop", "Running", "redis:8.2.1") + `,` + pod("jobs", "Succeeded", "backup:1.0.0") + `,` + pod("shop", "Running", "redis@sha256:"+strings.Repeat("ab", 32)) + `]}`,
		"identifier":  dockerContainer("lost", "a6c6c1ee387a"),
		"nothing":     ` `,
		"all stopped": `{"Names":"off","Image":"nginx","State":"exited"}`,
		"table":       "CONTAINER ID   IMAGE\n1   redis",
		"services":    `{"kind":"List","items":[{"kind":"Service"}]}`,
		"other":       `{"name":"x"}`,
	}
	directory := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]struct {
		code  int
		texts []string
	}{
		"docker ps":   {1, []string{"  - name: redis\n    # redis: 7.4.0, 8.2.1-alpine, in cache, old\n    version: { image: redis }\n    latest: { github: redis/redis }\n"}},
		"stopped":     {1, []string{"not followed: 1.", "# redis: 8.2.1, in cache\n"}},
		"compose":     {1, []string{"# redis: 8.2.1, in shop-cache-1\n"}},
		"podman":      {1, []string{"# redis: 8.2.1, in cache\n"}},
		"inspect":     {1, []string{"# redis: 8.2.1, in cache\n"}},
		"pods":        {1, []string{"not followed: 1.", "  # - name: redis\n  #   # redis: no tag, 8.2.1, in shop\n  #   # The tag latest does not tell the version"}},
		"identifier":  {1, []string{"The image has no name, only an identifier, in: lost."}},
		"nothing":     {2, []string{"no container runs there"}},
		"all stopped": {2, []string{"no container runs there"}},
		"table":       {2, []string{"this is not the output of docker ps --format json"}},
		"services":    {2, []string{"this is not the output of docker ps --format json"}},
		"other":       {2, []string{"this is not the output of docker ps --format json"}},
		"absent":      {2, []string{"the file cannot be opened"}},
	} {
		code, stdout, stderr := findServices(t, filepath.Join(directory, name))
		if code != want.code {
			t.Errorf("%s: code %d, want %d", name, code, want.code)
		}
		for _, text := range want.texts {
			if !strings.Contains(stdout+stderr, text) {
				t.Errorf("%s: no %q in %s%s", name, text, stdout, stderr)
			}
		}
		if strings.Contains(stdout+stderr, "secret-") {
			t.Errorf("%s: a secret in %s%s", name, stdout, stderr)
		}
	}

	// Several files, one of them on the standard input.
	input, err := os.Open(filepath.Join(directory, "compose"))
	if err != nil {
		t.Fatal(err)
	}
	stdin := os.Stdin
	os.Stdin = input
	code, stdout, _ := findServices(t, "-", filepath.Join(directory, "docker ps"))
	os.Stdin = stdin
	_ = input.Close()
	if code != 1 || !strings.Contains(stdout, "# redis: 7.4.0, 8.2.1, 8.2.1-alpine, in cache, old, shop-cache-1\n") {
		t.Errorf("two files: code %d, %s", code, stdout)
	}
	for _, arguments := range [][]string{nil, {"--unknown"}, {"--config", filepath.Join(directory, "absent")}} {
		if code, _, stderr := findServices(t, arguments...); code != 2 || stderr == "" {
			t.Errorf("%v: code %d, %s", arguments, code, stderr)
		}
	}
}

// What is written must be a valid configuration, whatever the images are. Once it is used, nothing is left.
func TestInventoryFindLinesAreTrue(t *testing.T) {
	images := []string{
		"redis:8.2.1", "nginx", "postgres:17.2", "mysql:8.4", "coredns/coredns:1.14.6", "ghcr.io/acme/on:1.2.3", "registry.example.com:5000/shop/web:2.3.4", "quay.io/acme/1.5:1.0.0",
		"acme/web:3f2a1bcd", "acme/web:20261227", "other/web:1.0.0", "third/web:1.0.0", "registry.k8s.io/kube-proxy:v1.37.0", "registry.k8s.io/kube-scheduler:v1.37.0", "quay.io/prometheus/prometheus:v3.17.0@sha256:" + strings.Repeat("ab", 32),
		"Not An Image", "redis:8\n  - name: injected",
		"a.b\u2028-/x:1.0.0", "a.b\u009b/x:1.0.0", "a.b\u0085-/x:1.0.0", "é.example.com/x:1.0.0",
	}
	var content strings.Builder
	for _, image := range images {
		content.WriteString(dockerContainer("a\u2028b\n  - name: injected\n", image))
	}
	directory := t.TempDir()
	file, config := filepath.Join(directory, "ps.json"), filepath.Join(directory, "ba-inventory.yml")
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(file, content.String())
	code, written, stderr := findServices(t, file)
	if code != 1 {
		t.Fatalf("code %d: %s", code, stderr)
	}
	if strings.Contains(written, "\n  - name: injected") || strings.Contains(written, "\u2028") {
		t.Errorf("a name writes the configuration: %s", written)
	}
	names := func() []string {
		t.Helper()
		c, err := inventory.Load(config)
		if err != nil {
			t.Fatalf("%v: %s", err, written)
		}
		var all []string
		for _, s := range c.Services {
			all = append(all, s.Name)
		}
		return all
	}
	write(config, written)
	// The one of acme/web, whose tags are not versions, is a comment.
	if got := strings.Join(names(), " "); got != "1.5 coredns kubernetes on postgresql prometheus redis other-web registry.example.com-5000-shop-web third-web" {
		t.Errorf("ready: %v", got)
	}
	// Without the marks, the comments are valid too.
	write(config, strings.ReplaceAll(strings.ReplaceAll(written, "\n  # ", "\n  "), "\n  #   ", "\n    "))
	if got := names(); len(got) != 13 {
		t.Errorf("all: %v", got)
	}
	code, left, _ := findServices(t, "--config", config, file)
	if code != 1 || !strings.Contains(left, "# Everything that was found is followed.\n# Already followed: 14. Ignored: 0.\n# The image has no name") {
		t.Errorf("code %d, not followed: %s", code, left)
	}
}

func TestInventoryFindFollowed(t *testing.T) {
	directory := t.TempDir()
	config := filepath.Join(directory, "ba-inventory.yml")
	for _, test := range []struct {
		image, service, find string
		followed             bool
	}{
		{"redis:1.2.3", `version: {image: redis}`, "", true},
		{"docker.io/library/redis:1.2.3", `version: {image: [valkey/valkey, index.docker.io/redis]}`, "", true},
		{"redis:1.2.3", `version: {image: valkey/valkey}, latest: {github: redis/redis}`, "", false}, // Its containers are other ones.
		{"redis:1.2.3", `version: {url: "http://a"}, latest: {image: redis}`, "", true},
		{"redis:1.2.3", `version: {url: "http://a"}, latest: {image: quay.io/library/redis}`, "", false},
		{"redis:1.2.3", `version: {url: "http://a"}, latest: {github: Redis/redis}`, "", true},
		{"redis:1.2.3", `version: {url: "http://a"}, vulnerabilities: {github: redis/redis}`, "", true},
		{"ghcr.io/acme/web:1.2.3", `version: {url: "http://a"}, latest: {github: acme/web}`, "", true},
		{"acme/web:1.2.3", `version: {url: "http://a"}, latest: {github: acme/web2}`, "", false},
		{"redis:1.2.3", `version: {query: 'redis_instance_info', label: redis_version}`, "", false},
		{"redis:1.2.3", `version: {query: 'container_last_seen{image=~"redis:.+"}', label: image}`, "", true},
		{"redis:1.2.3", `version: {query: 'container_last_seen{image=~"(docker[.]io/)?(library/)?redis:.+"}', label: image}`, "", true},
		{"redis:1.2.3", `version: {query: 'container_last_seen{image=~"quay.io/redis:.+"}', label: image}`, "", false},
		{"quay.io/acme/web:1.2.3", `version: {query: 'container_last_seen{image=~"quay\\.io/acme/web:.+"}', label: image}`, "", true},
		{"redis:1.2.3", "", "ignore: [redis]", true},
		{"docker.io/library/redis:1.2.3", "", "ignore: [docker.io/redis]", true},
		{"acme/redis:1.2.3", "", "ignore: [redis]", false},
		{"registry.example.com/shop/web/front:1.2.3", "", "ignore: ['registry.example.com/shop/*']", true},
		{"registry.example.com/shopping:1.2.3", "", "ignore: ['registry.example.com/shop/*']", false},
		{"registry.example.com/shop/web-test:1.2.3", "", "ignore: ['*-test']", true},
		{"redis:1.2.3", "", "ignore: ['docker.io/*']", true},
		{"acme/redis:1.2.3", "", "ignore: ['docker.io/acme/*']", true},
		{"redis:1.2.3", "", "ignore: ['docker.io/library/*']", true},
		{"redis:1.2.3", "", "ignore: ['docker.io/redis*']", true},
		{"registry.example.com/shop/web:1.2.3", "", "ignore: ['docker.io/*']", false},
	} {
		text := `datasources: [{name: main, type: prometheus, url: "http://localhost:1"}]
find: {` + test.find + "}\nservices:\n"
		if test.service != "" {
			text += "  - {name: a, " + test.service + "}\n"
		}
		file := filepath.Join(directory, "ps.json")
		for path, content := range map[string]string{config: text, file: dockerContainer("x", test.image)} {
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		code, stdout, stderr := findServices(t, "--config", config, file)
		if followed := code == 0; followed != test.followed || code == 2 {
			t.Errorf("%s with %s%s: code %d, %s%s", test.image, test.service, test.find, code, stdout, stderr)
		}
	}
}

func TestInventoryImageVersion(t *testing.T) {
	server := newRanThere(t, []string{"shop redis:8.2.1-alpine", "blog docker.io/library/redis:8.4.0", "shop registry.example.com/web:2.3", "old postgres:17.2", "shop nginx", "shop acme/api:release-7"}, []string{"node-1:8080 redis:8.0.0"})
	project := newProjects(t, map[string]string{"/redis": "8.4.0"})
	config := server.section() + `services:
  - {name: redis, version: {image: redis}, latest: {url: "` + project.URL + `/redis"}}
  - {name: web, version: {image: registry.example.com/web}}
  - {name: web-fixed, version: {image: registry.example.com/web, pattern: '.+'}}
  - {name: api, version: {image: [acme/api, acme/api2], pattern: 'release-(.+)'}}
  - {name: api-wrong, version: {image: acme/api, pattern: 'v(.+)'}}
  - {name: postgresql, version: {image: postgres}}
  - {name: nginx, version: {image: nginx}}
  - {name: gone, version: {image: [acme/gone, acme/lost]}}
`
	b := startProgram(t, inventory.Run, config)
	b.waitInventory(map[string]string{
		"redis": "update minor: 8.0.0(node-1:8080) 8.2.1-alpine(shop) 8.4.0(blog) < 8.4.0",
		"web":   "untracked:  < none", "web-fixed": "untracked: 2.3(shop) < none", "api": "untracked: 7(shop) < none", "api-wrong": "untracked:  < none",
		"postgresql": "untracked: 17.2(old) < none", "nginx": "untracked:  < none", "gone": "untracked:  < none",
	})
	for name, want := range map[string]string{
		"web": `the tag "2.3" of registry.example.com/web, in shop, does not tell the version`, "nginx": `the tag "latest" of nginx, in shop, does not tell the version`,
		"api-wrong": `the tag "release-7" of acme/api: nothing matches the pattern`, "gone": "no container of acme/gone, acme/lost runs",
	} {
		if got := b.inventory()[name].RunningCheck.Error; got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	server.mu.Lock()
	queries := server.queries
	server.mu.Unlock()
	if queries > 12 { // Two for all the services, each second.
		t.Errorf("%d queries", queries)
	}
	server.set(500)
	waitFor(t, "the failure", func() bool {
		return b.inventory()["redis"].RunningCheck.Error != ""
	})
	if s := b.inventory()["redis"]; len(s.Running) != 3 || !strings.HasPrefix(s.RunningCheck.Error, `data source "main": HTTP status 500`) {
		t.Errorf("after a failure: %s, %s", inventoryLine(s), s.RunningCheck.Error)
	}
}

func (b *board) finding() (inventory.Finding, string) {
	b.t.Helper()
	_, body := b.ask("GET", inventoryAPI+"found")
	var finding inventory.Finding
	if err := json.Unmarshal([]byte(body), &finding); err != nil {
		b.t.Fatalf("%v: %s", err, body)
	}
	var names []string
	for _, one := range finding.Services {
		names = append(names, one.Name)
	}
	return finding, strings.Join(names, " ")
}

func TestInventoryFindPage(t *testing.T) {
	server := newRanThere(t, []string{"shop redis:8.2.1", "shop nginx"}, []string{"node-1:8080 acme/web:1.0.0", "node-1:8080 " + strings.Repeat("ab", 32)})
	b := startProgram(t, inventory.Run, server.section()+"find:\n")
	waitFor(t, "the services", func() bool { _, names := b.finding(); return names == "nginx redis web" })
	finding, _ := b.finding()
	if one := finding.Services[1]; !one.Ready || one.Reason != "" || !reflect.DeepEqual(one.Where, []string{"shop"}) || !strings.HasPrefix(one.Lines, "  - name: redis\n") {
		t.Errorf("redis: %+v", one)
	}
	if nginx := finding.Services[0]; nginx.Ready || nginx.Reason == "" || !strings.HasPrefix(nginx.Lines, "  # - name: nginx\n") {
		t.Errorf("nginx: %+v", nginx)
	}
	if !reflect.DeepEqual(finding.Unnamed, []string{"node-1:8080"}) {
		t.Errorf("unnamed: %v", finding.Unnamed)
	}
	if len(b.inventory()) != 0 {
		t.Error("a service is followed, and nobody asked")
	}
	if got := newAssistant(t, b.url, "", "").call("list_found_services", map[string]any{"limit": 1}); !strings.Contains(got, `"total":3`) || !strings.Contains(got, `- name: nginx`) || strings.Contains(got, "acme/web") {
		t.Errorf("assistant: %s", got)
	}
	b.waitMetric("ba_inventory_services_not_followed 3")
	b.waitMetric("ba_inventory_find_up 1")

	redis := finding.Services[1].Lines
	// The lines work, and the service leaves the list at once.
	b.configure(server.section() + "find: {ignore: ['acme/*']}\nservices:\n" + redis[:strings.Index(redis, "    latest")])
	b.reload()
	finding, names := b.finding()
	if names != "nginx" || finding.Followed != 1 || finding.Ignored != 1 {
		t.Errorf("after a reload: %s, %+v", names, finding)
	}
	waitFor(t, "the version", func() bool { return len(b.inventory()["redis"].Running) == 1 })

	// A failure is not an empty list, nor are metrics without any container.
	server.set(500)
	b.waitMetric("ba_inventory_find_up 0")
	if finding, names := b.finding(); names != "nginx" || finding.Error == "" || finding.ReadAt.IsZero() {
		t.Errorf("after a failure: %s, %+v", names, finding)
	}
	server.mu.Lock()
	server.status, server.pods, server.machines = 200, nil, nil
	server.mu.Unlock()
	waitFor(t, "the metrics that are missing", func() bool {
		finding, names := b.finding()
		return names == "nginx" && strings.Contains(finding.Error, "the data source knows no container")
	})
	b.configure(server.section() + `services: [{name: a, version: {image: a}}]`)
	b.reload()
	if response, body := b.ask("GET", inventoryAPI+"found"); response.StatusCode != 404 || !strings.Contains(body, "it has no find") {
		t.Errorf("without find: status %d, %s", response.StatusCode, body)
	}
	if strings.Contains(b.metrics(), "ba_inventory_find_up") {
		t.Error("a metric without find")
	}
}

func TestInventoryFindCommandMetrics(t *testing.T) {
	server := newRanThere(t, []string{"shop redis:8.2.1"}, nil)
	config := filepath.Join(t.TempDir(), "ba-inventory.yml")
	run := func(content string, arguments ...string) (int, string) {
		t.Helper()
		if err := os.WriteFile(config, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := findServices(t, append([]string{"--config", config}, arguments...)...)
		return code, stdout + stderr
	}
	if code, text := run(server.section() + "find: {}"); code != 1 || !strings.Contains(text, "# redis: 8.2.1, in shop\n    version: { image: redis }\n") || strings.Contains(text, "datasources:") {
		t.Errorf("code %d, %s", code, text)
	}
	second := strings.Replace(server.section(), "}]", `}, {name: second, type: prometheus, url: "`+server.URL+`"}]`, 1)
	if code, text := run(second + "find: {datasource: second}"); code != 1 || !strings.Contains(text, "version: { datasource: second, image: redis }") {
		t.Errorf("two data sources: code %d, %s", code, text)
	}
	if code, text := run(server.section() + "services: [{name: redis, version: {image: redis}}]"); code != 2 || !strings.Contains(text, "without find") {
		t.Errorf("without find: code %d, %s", code, text)
	}
	server.set(500)
	if code, text := run(server.section() + "find: {}"); code != 2 || !strings.Contains(text, `data source "main": HTTP status 500`) {
		t.Errorf("failure: code %d, %s", code, text)
	}
}

func TestInventoryFindConfiguration(t *testing.T) {
	source := "datasources: [{name: a, type: prometheus, url: 'http://a'}, {name: b, type: prometheus, url: 'http://b'}]\n"
	for content, want := range map[string]string{
		"find: {}": "find needs datasources: the metrics tell what runs",
		source + "find: {}\nservices: [{name: a, version: {url: 'http://a'}}]":            "datasource is required, as the configuration has 2 data sources",
		source + "find: {datasource: c}":                                                  `unknown data source "c"`,
		source + "find: {datasource: a, ignore: ['redis:8']}":                             "invalid image, want a name without any tag",
		source + "find: {datasource: a, other: 1}":                                        "other",
		source + "services: []":                                                           "services must have at least one service",
		source + "services: [{name: a, version: {datasource: a, image: 'redis:8'}}]":      "invalid image, want a name without any tag",
		source + "services: [{name: a, version: {datasource: a, image: []}}]":             "image must not be empty",
		source + "services: [{name: a, version: {image: redis}}]":                         "datasource is required",
		source + "services: [{name: a, version: {datasource: a, image: r, query: up}}]":   "query",
		source + "services: [{name: a, version: {datasource: a, image: r, label: x}}]":    "label",
		source + "services: [{name: a, version: {datasource: a, image: r, url: 'x://'}}]": "url",
		source + "services: [{name: a, version: {}}]":                                     "version needs url, query or image",
		"services: [{name: a, version: {image: redis}}]":                                  "data source",
	} {
		config := filepath.Join(t.TempDir(), "ba-inventory.yml")
		if err := os.WriteFile(config, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		var stderr strings.Builder
		if code := inventory.Run(t.Context(), []string{"check", "--config", config}, "", io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), want) {
			t.Errorf("%s: code %d, %s, want %s", content, code, &stderr, want)
		}
	}
}

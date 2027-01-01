package inventory

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/watch"
)

// Find is where to look for the services that nobody follows.
type Find struct {
	Datasource string
	// Ignore are the images that nobody wants to follow. A * is any text.
	Ignore []*regexp.Regexp
}

// container is one that runs. Several may be the same for us.
type container struct {
	// image is written as people did, and where is a namespace of Kubernetes, or a machine or the name of the
	// container for Docker.
	image, where string
}

// Finding is what runs and is not followed.
type Finding struct {
	Check
	Services []FoundService `json:"services"`
	// Unnamed tells where containers run whose image has no name: nobody can tell what they are.
	Unnamed []string `json:"unnamed"`
	// Followed and Ignored are the numbers of the others.
	Followed int `json:"followed"`
	Ignored  int `json:"ignored"`
}

// FoundService is a proposal. Nothing is followed before someone adds its lines to the configuration.
type FoundService struct {
	Name   string   `json:"name"`
	Images []string `json:"images"`
	// Versions are the tags, as they are written. An image without any has an empty one.
	Versions []string `json:"versions"`
	// Where are the namespaces of Kubernetes, or the machines of Docker.
	Where []string `json:"where"`
	// Ready tells that the lines can be used as they are. Otherwise they are comments, and Reason tells
	// what is missing.
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
	Lines  string `json:"lines"`

	project project
}

// project is what is known about the images of a public project.
type project struct {
	name string
	// images are written as in Docker, without docker.io.
	images []string
	// github has its releases, whose versions are those of the images. Otherwise the tags have them.
	github string
	// pattern leaves out the releases that are not versions, or not of this program.
	pattern string
	// advisories tells that the project publishes them on GitHub, and bitnami is its name in OSV.
	advisories bool
	bitnami    string
	// product is its name on endoflife.date.
	product string
	// short tells that 17.2 is a whole version. For the others it is a tag that moves.
	short bool
}

// projects were checked one by one: each name is known by GitHub, OSV and endoflife.date.
var projects = []project{
	{name: "alertmanager", images: []string{"prom/alertmanager", "quay.io/prometheus/alertmanager"}, github: "prometheus/alertmanager", advisories: true, bitnami: "alertmanager"},
	{name: "argo-cd", images: []string{"quay.io/argoproj/argocd"}, github: "argoproj/argo-cd", advisories: true, bitnami: "argo-cd", product: "argo-cd"},
	{name: "blackbox-exporter", images: []string{"prom/blackbox-exporter", "quay.io/prometheus/blackbox-exporter"}, github: "prometheus/blackbox_exporter"},
	{name: "caddy", images: []string{"caddy"}, github: "caddyserver/caddy", advisories: true},
	{name: "cert-manager", images: []string{"quay.io/jetstack/cert-manager-controller", "quay.io/jetstack/cert-manager-webhook", "quay.io/jetstack/cert-manager-cainjector"}, github: "cert-manager/cert-manager", advisories: true, bitnami: "cert-manager", product: "cert-manager"},
	{name: "consul", images: []string{"hashicorp/consul"}, github: "hashicorp/consul", bitnami: "consul", product: "consul"},
	{name: "coredns", images: []string{"registry.k8s.io/coredns/coredns", "coredns/coredns"}, github: "coredns/coredns", pattern: `^v?([0-9]+\.[0-9]+\..+)`, advisories: true},
	{name: "elasticsearch", images: []string{"elasticsearch", "docker.elastic.co/elasticsearch/elasticsearch"}, github: "elastic/elasticsearch", bitnami: "elasticsearch", product: "elasticsearch"},
	{name: "etcd", images: []string{"registry.k8s.io/etcd", "quay.io/coreos/etcd", "gcr.io/etcd-development/etcd"}, github: "etcd-io/etcd", advisories: true, bitnami: "etcd", product: "etcd"},
	{name: "gitea", images: []string{"gitea/gitea", "docker.gitea.com/gitea"}, github: "go-gitea/gitea", advisories: true, bitnami: "gitea"},
	{name: "grafana", images: []string{"grafana/grafana", "grafana/grafana-oss", "grafana/grafana-enterprise"}, github: "grafana/grafana", advisories: true, bitnami: "grafana", product: "grafana"},
	{name: "haproxy", images: []string{"haproxy"}, bitnami: "haproxy", product: "haproxy"},
	{name: "keycloak", images: []string{"quay.io/keycloak/keycloak", "keycloak/keycloak"}, github: "keycloak/keycloak", advisories: true, bitnami: "keycloak", product: "keycloak"},
	{name: "kube-state-metrics", images: []string{"registry.k8s.io/kube-state-metrics/kube-state-metrics"}, github: "kubernetes/kube-state-metrics"},
	{name: "kubernetes", images: []string{"registry.k8s.io/kube-apiserver", "registry.k8s.io/kube-controller-manager", "registry.k8s.io/kube-scheduler", "registry.k8s.io/kube-proxy"}, github: "kubernetes/kubernetes", product: "kubernetes"},
	{name: "loki", images: []string{"grafana/loki"}, github: "grafana/loki", product: "loki"},
	{name: "mariadb", images: []string{"mariadb"}, bitnami: "mariadb", product: "mariadb"},
	{name: "memcached", images: []string{"memcached"}, bitnami: "memcached", product: "memcached"},
	{name: "minio", images: []string{"minio/minio", "quay.io/minio/minio"}, github: "minio/minio", advisories: true},
	{name: "mongodb", images: []string{"mongo"}, bitnami: "mongodb", product: "mongodb"},
	{name: "mysql", images: []string{"mysql"}, product: "mysql"},
	{name: "nats", images: []string{"nats"}, github: "nats-io/nats-server", advisories: true, bitnami: "nats"},
	{name: "nextcloud", images: []string{"nextcloud"}, github: "nextcloud/server", bitnami: "nextcloud", product: "nextcloud"},
	{name: "nginx", images: []string{"nginx", "nginxinc/nginx-unprivileged"}, github: "nginx/nginx", bitnami: "nginx", product: "nginx"},
	{name: "node-exporter", images: []string{"prom/node-exporter", "quay.io/prometheus/node-exporter"}, github: "prometheus/node_exporter"},
	{name: "postgresql", images: []string{"postgres"}, bitnami: "postgresql", product: "postgresql", short: true},
	{name: "prometheus", images: []string{"prom/prometheus", "quay.io/prometheus/prometheus"}, github: "prometheus/prometheus", advisories: true, bitnami: "prometheus", product: "prometheus"},
	{name: "rabbitmq", images: []string{"rabbitmq"}, github: "rabbitmq/rabbitmq-server", advisories: true, bitnami: "rabbitmq", product: "rabbitmq"},
	{name: "redis", images: []string{"redis"}, github: "redis/redis", advisories: true, bitnami: "redis", product: "redis"},
	{name: "traefik", images: []string{"traefik"}, github: "traefik/traefik", advisories: true, product: "traefik"},
	{name: "valkey", images: []string{"valkey/valkey"}, github: "valkey-io/valkey", advisories: true, bitnami: "valkey", product: "valkey"},
	{name: "vault", images: []string{"hashicorp/vault"}, github: "hashicorp/vault", bitnami: "vault", product: "hashicorp-vault"},
	{name: "victoriametrics", images: []string{"victoriametrics/victoria-metrics", "quay.io/victoriametrics/victoria-metrics"}, github: "VictoriaMetrics/VictoriaMetrics", advisories: true},
}

// projectOf returns the project of an image, or one that only has the image.
func projectOf(name string) project {
	for _, p := range projects {
		if slices.Contains(p.images, name) {
			return p
		}
	}
	return project{name: name[strings.LastIndex(name, "/")+1:], images: []string{name}}
}

// repository reads the name of an image as Docker does: redis is docker.io/library/redis.
func repository(text string) (host, name string, ok bool) {
	host, name, found := strings.Cut(text, "/")
	if !found || !strings.ContainsAny(host, ".:") && host != "localhost" {
		host, name = dockerHub, text
	}
	host = strings.ToLower(host)
	if host == "index."+dockerHub {
		host = dockerHub
	}
	if host == dockerHub && !strings.Contains(name, "/") {
		name = "library/" + name
	}
	return host, name, validHost(host) && imagePath.MatchString(name)
}

// short is the usual name of an image, without what Docker adds.
func short(host, name string) string {
	if host != dockerHub {
		return host + "/" + name
	}
	return strings.TrimPrefix(name, "library/")
}

var (
	imageTag = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$`)
	imageID  = regexp.MustCompile(`^(?:sha256:)?[0-9a-f]{12,64}$`)
)

// reference reads the image of a container. The tag is empty if there is none.
func reference(text string) (name, tag string, ok bool) {
	if imageID.MatchString(text) { // Docker writes it once the tag is for another image.
		return "", "", false
	}
	text, _, _ = strings.Cut(text, "@")
	if i := strings.LastIndex(text, ":"); i > strings.LastIndex(text, "/") {
		text, tag = text[:i], text[i+1:]
		if !imageTag.MatchString(tag) {
			return "", "", false
		}
	}
	host, path, ok := repository(text)
	return short(host, path), tag, ok
}

// find returns nil without the section. An empty one is enough with a single data source.
func (p *parser) find(n *yaml.Node) *Find {
	if n == nil {
		return nil
	}
	f := &Find{}
	if document.IsNull(document.Resolve(n)) {
		n = &yaml.Node{Kind: yaml.MappingNode, Line: n.Line, Column: n.Column}
	}
	var ignore *yaml.Node
	found := p.Fields(n, "find", map[string]any{"datasource": &f.Datasource, "ignore": &ignore})
	if len(p.config.Datasources) == 0 {
		p.Errorf(n, "find needs datasources: the metrics tell what runs")
	} else {
		datasource.Choose(p.Parser, p.config.Datasources, n, found["datasource"], &f.Datasource)
	}
	if !document.IsNull(document.Resolve(ignore)) {
		for _, item := range p.Items(ignore, "ignore") {
			pattern, ok := ignored(document.Resolve(item).Value)
			if !ok {
				p.Errorf(item, "invalid image, want a name without any tag, such as redis or registry.example.com/shop/*")
				continue
			}
			f.Ignore = append(f.Ignore, pattern)
		}
	}
	return f
}

// spellings returns the names that people write for an image: redis is also docker.io/redis and
// docker.io/library/redis.
func spellings(name string) []string {
	host, path, _ := repository(name)
	if host != dockerHub {
		return []string{name}
	}
	return []string{name, dockerHub + "/" + name, dockerHub + "/" + path}
}

// ignored reads an image whose name may have a *.
func ignored(text string) (*regexp.Regexp, bool) {
	// A letter is accepted everywhere, except alone at the end of a host.
	host, name, ok := repository(strings.ReplaceAll(text, "*", "x"))
	if !ok {
		return nil, false
	}
	if !strings.Contains(text, "*") {
		text = short(host, name)
	}
	parts := strings.Split(text, "*")
	for i := range parts {
		parts[i] = regexp.QuoteMeta(parts[i])
	}
	return regexp.MustCompile("^" + strings.Join(parts, ".*") + "$"), true
}

// follows tells whether a service of the configuration is one of the image.
func (s *Service) follows(name string) bool {
	if len(s.Running.Images) > 0 {
		return slices.Contains(s.Running.Images, name)
	}
	if mentions(s.Running.Query, name) {
		return true
	}
	if s.Latest != nil && s.Latest.Kind == image {
		host := s.Latest.Source.URL.Host
		if host == dockerRegistry {
			host = dockerHub
		}
		if short(host, s.Latest.Project) == name {
			return true
		}
	}
	project := cmp.Or(projectOf(name).github, strings.TrimPrefix(name, "ghcr.io/"))
	return s.Latest != nil && strings.EqualFold(s.Latest.GitHub, project) || s.Vulnerabilities != nil && strings.EqualFold(s.Vulnerabilities.GitHub, project)
}

// mentions tells whether a query has the name of an image, and not only a longer name with it.
func mentions(query, name string) bool {
	escaped := strings.NewReplacer(`\\.`, ".", `\.`, ".", "[.]", ".").Replace(query)
	if !strings.Contains(escaped, name) { // Most of them: it costs much less.
		return false
	}
	return regexp.MustCompile(`["'|(?](?:docker\.io/)?(?:library/)?` + regexp.QuoteMeta(name) + `(?:["'|:@\[()]|\.[*+])`).MatchString(escaped)
}

// look compares what runs with what is followed.
func look(containers []container, services []Service, ignore []*regexp.Regexp) Finding {
	result := Finding{Services: []FoundService{}, Unnamed: []string{}}
	all, followed, left := map[string]*FoundService{}, map[string]bool{}, map[string]bool{}
	for _, c := range containers {
		name, tag, ok := reference(c.image)
		if !ok {
			result.Unnamed = append(result.Unnamed, watch.OneLine(c.where))
			continue
		}
		if slices.ContainsFunc(spellings(name), func(text string) bool {
			return slices.ContainsFunc(ignore, func(pattern *regexp.Regexp) bool { return pattern.MatchString(text) })
		}) {
			left[name] = true
			continue
		}
		if followed[name] || slices.ContainsFunc(services, func(s Service) bool { return s.follows(name) }) {
			followed[name] = true
			continue
		}
		p := projectOf(name)
		one := all[p.images[0]]
		if one == nil {
			one = &FoundService{Name: p.name, project: p}
			all[p.images[0]] = one
		}
		one.Images, one.Versions = append(one.Images, name), append(one.Versions, tag)
		if c.where != "" {
			one.Where = append(one.Where, watch.OneLine(c.where))
		}
	}
	result.Followed, result.Ignored = len(followed), len(left)
	result.Unnamed = unique(result.Unnamed)
	names := map[string]bool{}
	for _, s := range services {
		names[s.Name] = true
	}
	for _, k := range slices.SortedFunc(maps.Keys(all), func(a, b string) int {
		return cmp.Or(cmp.Compare(all[a].Name, all[b].Name), cmp.Compare(a, b))
	}) {
		one := all[k]
		one.Images, one.Versions, one.Where = unique(one.Images), unique(one.Versions), unique(one.Where)
		one.Name = free(names, one.Name, strings.NewReplacer("/", "-", ":", "-").Replace(one.Images[0]))
		names[one.Name] = true
		one.write()
		result.Services = append(result.Services, *one)
	}
	return result
}

// unique sorts the texts, and is never nil.
func unique(all []string) []string {
	slices.Sort(all)
	return append([]string{}, slices.Compact(all)...)
}

// free returns the first name that no service has.
func free(taken map[string]bool, names ...string) string {
	for _, name := range names {
		if !taken[name] {
			return name
		}
	}
	for i := 2; ; i++ {
		if name := fmt.Sprintf("%s-%d", names[0], i); !taken[name] {
			return name
		}
	}
}

// images returns the versions of the containers of some images, with the places where they run.
func (r *Running) images(containers []container) ([]Version, error) {
	instances := map[string][]string{}
	for _, c := range containers {
		name, tag, ok := reference(c.image)
		if !ok || !slices.Contains(r.Images, name) {
			continue
		}
		if r.Pattern != nil {
			found, err := extract([]string{tag}, r.Pattern)
			if err != nil {
				return nil, fmt.Errorf("the tag %q of %s: %w", tag, name, err)
			}
			tag = found[0]
		} else if whole, _ := projectOf(name).whole(tag); !whole {
			return nil, fmt.Errorf("the tag %q of %s, in %s, does not tell the version", cmp.Or(tag, "latest"), name, watch.OneLine(c.where))
		}
		all := instances[tag]
		if c.where != "" {
			all = append(all, watch.OneLine(c.where))
		}
		instances[tag] = all
	}
	if len(instances) == 0 {
		return nil, fmt.Errorf("no container of %s runs", listed(r.Images))
	}
	return sorted(instances), nil
}

// whole tells whether a tag is a whole version, and part whether it is the start of one: 8 and 8.2 are often
// tags that move to each new version.
func (p project) whole(tag string) (whole, part bool) {
	n, ok := parse(tag)
	if !ok {
		return false, false
	}
	return len(n.parts) > 2 || p.short && len(n.parts) == 2, true
}

// maxWritten is how many names a comment has.
const maxWritten = 5

// write writes the lines of the configuration. What cannot be known is never guessed: the lines are then
// comments, to complete.
func (f *FoundService) write() {
	var moving, others []string
	for _, tag := range f.Versions {
		if whole, part := f.project.whole(tag); !whole && part {
			moving = append(moving, tag)
		} else if !whole {
			others = append(others, cmp.Or(tag, "latest"))
		}
	}
	image := text(f.Images[0])
	if len(f.Images) > 1 {
		image = "[" + strings.Join(f.Images, ", ") + "]"
	}
	version := "{ image: " + image + " }"
	switch {
	case len(others) > 0:
		f.Reason = fmt.Sprintf("The tag %s does not tell the version: write where the service itself gives it, at an address or in a metric.", listed(unique(others)))
		version = `{ url: "https://…", json: version }`
	case len(moving) > 0:
		f.Reason = fmt.Sprintf("The tag %s may move to newer versions: use these lines only if it never does. Otherwise, write where the service itself gives its version.", listed(moving))
		version = "{ image: " + image + ", pattern: '.+' }"
	default:
		f.Ready = true
	}
	lines := []string{"version: " + version}
	p := f.project
	if p.github != "" {
		latest := "latest: { github: " + p.github
		if p.pattern != "" {
			latest += ", pattern: " + text(p.pattern)
		}
		lines = append(lines, latest+" }")
	} else {
		lines = append(lines, "latest: { image: "+text(f.Images[0])+" }")
	}
	var known []string
	if p.bitnami != "" {
		known = append(known, "package: "+p.bitnami)
	}
	if p.advisories {
		known = append(known, "github: "+p.github)
	}
	if len(known) > 0 {
		lines = append(lines, "vulnerabilities: { "+strings.Join(known, ", ")+" }")
	}
	if p.product != "" {
		lines = append(lines, "support: { product: "+p.product+" }")
	}
	var used []string
	for _, tag := range f.Versions {
		used = append(used, cmp.Or(tag, "no tag"))
	}
	comments := []string{"# " + listed(f.Images) + ": " + listed(used)}
	if len(f.Where) > 0 {
		comments[0] += ", in " + listed(f.Where)
	}
	if f.Reason != "" {
		comments = append(comments, "# "+f.Reason)
	}
	var b strings.Builder
	mark := ""
	if !f.Ready {
		mark = "# "
	}
	fmt.Fprintf(&b, "  %s- name: %s\n", mark, text(f.Name))
	for _, line := range append(comments, lines...) {
		fmt.Fprintf(&b, "  %s  %s\n", mark, line)
	}
	f.Lines = b.String()
}

// listed writes the first texts, and the number of the others.
func listed(all []string) string {
	if len(all) <= maxWritten {
		return strings.Join(all, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(all[:maxWritten], ", "), len(all)-maxWritten)
}

var plainText = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_./-]*$`)

// text writes a value in YAML. Everything has quotes, except what is certainly a text.
func text(value string) string {
	if plainText.MatchString(value) && !slices.Contains([]string{"true", "false", "null", "yes", "no", "on", "off", "y", "n"}, strings.ToLower(value)) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

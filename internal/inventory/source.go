package inventory

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
)

// Kinds of the servers that have the latest versions, other than GitHub.
const (
	gitLab = "gitlab"
	gitea  = "gitea"
	image  = "image"
)

const (
	gitLabHost = "https://gitlab.com"
	// dockerHub is the name of the registry in the images, and dockerRegistry the server that answers.
	dockerHub      = "docker.io"
	dockerRegistry = "registry-1.docker.io"
	dockerTokens   = "auth.docker.io"
	// maxReleases is how many of the most recent ones are read, and maxTags is for the tags, which
	// have no useful order.
	maxReleases = 100
	maxTags     = 1000
	// maxTagPages is for the images: some registries give a hundred tags at a time.
	maxTagPages = 50
	// sourceTimeout is longer than the others: some public servers are slow.
	sourceTimeout = 30 * time.Second
	// tooSoon is how long a server that refuses is left alone, if it does not tell.
	tooSoon = time.Minute
)

// Source is how to connect to a server that has the latest versions.
type Source struct {
	httpclient.Config
	// TokenServer is the host that receives the password too, to give the tokens of a registry.
	TokenServer string
}

// gate remembers that a server accepts no more requests.
type gate struct {
	mu          sync.Mutex
	closedUntil time.Time
}

// closed returns when it answers again, or a time in the past.
func (g *gate) closed() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closedUntil
}

func (g *gate) close(until time.Time) time.Time {
	// A wrong clock must not stop it for days.
	until = until.Add(time.Second)
	if last := time.Now().Add(time.Hour); until.After(last) {
		until = last
	}
	g.mu.Lock()
	g.closedUntil = until
	g.mu.Unlock()
	return until
}

// opens tells when a server that refuses accepts requests again, or zero if it does not tell.
func opens(header http.Header) time.Time {
	if seconds, err := strconv.ParseInt(header.Get("Retry-After"), 10, 32); err == nil {
		return time.Now().Add(time.Duration(seconds) * time.Second)
	}
	for _, prefix := range []string{"X-RateLimit-", "RateLimit-"} {
		if at, err := strconv.ParseInt(header.Get(prefix+"Reset"), 10, 64); err == nil && header.Get(prefix+"Remaining") == "0" {
			return time.Unix(at, 0)
		}
	}
	return time.Time{}
}

// source reads the versions of the projects of a server.
type source struct {
	gate
	kind   string
	config Source
	client *httpclient.Client
	cache  *cache[[]published]

	// tokens is the client of the server at realm, which gives the tokens of a registry.
	tokensMu sync.Mutex
	realm    string
	tokens   *httpclient.Client
}

// published is a release or a tag.
type published struct {
	Release
	prerelease bool
}

func newSource(l *Latest, keep time.Duration) (*source, error) {
	client, err := httpclient.New(l.Source.Config)
	return &source{kind: l.Kind, config: l.Source, client: client, cache: newCache[[]published](keep)}, err
}

// is tells whether a source is the server of a service, with the same settings.
func (s *source) is(l *Latest) bool { return s.kind == l.Kind && reflect.DeepEqual(s.config, l.Source) }

// releases returns the versions of a project.
func (s *source) releases(ctx context.Context, l *Latest) ([]Release, error) {
	all, err := s.cache.get(l.Project, func() ([]published, error) {
		if s.kind == image {
			return s.tags(ctx, l.Project)
		}
		return s.project(ctx, l.Project)
	})
	if err != nil {
		return nil, err
	}
	var found []Release
	for _, one := range all {
		if one.prerelease && !l.Prereleases || s.kind == image && l.Pattern == nil && !onlyVersion.MatchString(one.Version) {
			continue
		}
		versions, err := extract([]string{one.Version}, l.Pattern)
		if err != nil {
			continue // Those of another program, or of a variant of the image.
		}
		one.Version = versions[0]
		found = append(found, one.Release)
	}
	switch {
	case len(found) > 0:
		return found, nil
	case s.kind == image && l.Pattern == nil:
		return nil, errors.New("the image has no tag that is only a version, such as 1.2.3: pattern can choose the others")
	case s.kind == image:
		return nil, errors.New("the image has no tag that matches the pattern")
	}
	return nil, errors.New("the project has no release nor tag that can be used")
}

// onlyVersion leaves out the variants of an image, such as 1.2.3-alpine, and what may be a date or a
// tag that moves, such as 20261227 or 1.
var onlyVersion = regexp.MustCompile(`(?i)^v?[0-9]+(?:\.[0-9]+)+(?:[.-]?(?:alpha|beta|rc|pre|preview)(?:[.-]?[0-9]+)*)?$`)

// get sends a request, unless the server has asked to wait.
func (s *source) get(ctx context.Context, client *httpclient.Client, r httpclient.Request) (*httpclient.Response, error) {
	if until := s.closed(); until.After(time.Now()) {
		return nil, tooMany(until)
	}
	r.Method, r.MaxResponse = http.MethodGet, maxAnswer
	r.Headers = append(r.Headers, document.Header{Name: "Accept", Value: "application/json"}, document.Header{Name: "User-Agent", Value: "ba-inventory"})
	response, err := client.Do(ctx, r)
	if err != nil {
		return nil, err
	}
	until := opens(response.Header)
	if code := response.StatusCode; code == http.StatusTooManyRequests || code == http.StatusForbidden && !until.IsZero() {
		if until.IsZero() {
			until = time.Now().Add(tooSoon)
		}
		return nil, tooMany(s.close(until))
	}
	return response, nil
}

func tooMany(until time.Time) error {
	return fmt.Errorf("the server accepts no more requests until %s", until.UTC().Format("15:04 UTC"))
}

// nextPage returns the parameters of the next page, or nil. The rest of the address does not matter:
// the server cannot send the token elsewhere.
func nextPage(header http.Header) url.Values {
	for _, line := range header.Values("Link") {
		for link := range strings.SplitSeq(line, ",") {
			address, relation, _ := strings.Cut(link, ";")
			if !strings.Contains(strings.ReplaceAll(relation, `"`, ""), "rel=next") {
				continue
			}
			if u, err := url.Parse(strings.Trim(strings.TrimSpace(address), "<>")); err == nil && u.RawQuery != "" {
				return u.Query()
			}
		}
	}
	return nil
}

type forgeRelease struct {
	Tag         string    `json:"tag_name"`
	Name        string    `json:"name"` // Of a tag.
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
	Upcoming    bool      `json:"upcoming_release"`
	PublishedAt time.Time `json:"published_at"`
	ReleasedAt  time.Time `json:"released_at"`
	Page        string    `json:"html_url"`
	// Only the release notes use these two: the first one is of Gitea, and the other one of GitLab.
	Body        string `json:"body"`
	Description string `json:"description"`
	Links       struct {
		Self string `json:"self"`
	} `json:"_links"`
}

func (r *forgeRelease) release() Release {
	at := r.PublishedAt
	if at.IsZero() {
		at = r.ReleasedAt
	}
	return Release{r.Tag, cmp.Or(r.Page, r.Links.Self), at}
}

// paths are those of the releases and of the tags of a project.
func (s *source) paths(name string) (releases, tags string) {
	if s.kind == gitLab {
		base := "/api/v4/projects/" + url.PathEscape(name)
		return base + "/releases", base + "/repository/tags"
	}
	return "/api/v1/repos/" + name + "/releases", "/api/v1/repos/" + name + "/tags"
}

// tagOrder asks for the highest versions first, if the server can, or for more at a time.
func (s *source) tagOrder() url.Values {
	if s.kind == gitLab {
		return url.Values{"order_by": {"version"}, "sort": {"desc"}}
	}
	return url.Values{"limit": {"50"}}
}

func atLeast(n int) func([]forgeRelease) bool {
	return func(all []forgeRelease) bool { return len(all) >= n }
}

// project returns the releases of a project of GitLab or Gitea, or its tags if it has none.
func (s *source) project(ctx context.Context, name string) ([]published, error) {
	releases, tags := s.paths(name)
	list, _, err := s.pages(ctx, releases, nil, atLeast(maxReleases))
	// GitLab can hide the releases, and not the tags.
	if err != nil && (s.kind != gitLab || !errors.Is(err, errForbidden)) {
		return nil, err
	}
	var all []published
	for _, one := range list {
		if !one.Draft && !one.Upcoming {
			all = append(all, published{one.release(), one.Prerelease})
		}
	}
	if len(all) > 0 {
		return all, nil
	}
	list, more, err := s.pages(ctx, tags, s.tagOrder(), atLeast(maxTags))
	if err != nil {
		return nil, err
	}
	if more && s.kind != gitLab { // The latest version may be one of the others.
		return nil, errors.New("the project has too many tags to read them all")
	}
	for _, one := range list {
		all = append(all, published{Release: Release{Version: one.Name}})
	}
	return all, nil
}

// pages reads a list until its end, or until it is long enough. A server may give less than what is
// asked for each page.
func (s *source) pages(ctx context.Context, path string, query url.Values, enough func(all []forgeRelease) bool) (all []forgeRelease, more bool, err error) {
	query = maps.Clone(query)
	if query == nil {
		query = url.Values{}
	}
	if s.kind == gitLab {
		query.Set("per_page", strconv.Itoa(pageSize))
	} else { // It is slow with more: each release has all its files.
		if query.Get("limit") == "" {
			query.Set("limit", "20")
		}
	}
	for range maxTagPages {
		response, err := s.get(ctx, s.client, httpclient.Request{Path: path, Query: query})
		if err != nil {
			return nil, false, err
		}
		switch code := response.StatusCode; {
		case code == http.StatusForbidden:
			return nil, false, errForbidden
		case code == http.StatusNotFound || code == http.StatusUnauthorized:
			return nil, false, fmt.Errorf("HTTP status %s: this project does not exist, or its server needs a token in sources", response.Status)
		case code/100 == 3:
			return nil, false, errors.New("this project has another address now")
		case code != http.StatusOK:
			return nil, false, fmt.Errorf("HTTP status %s", response.Status)
		}
		var list []forgeRelease
		if err := json.Unmarshal(response.Body, &list); err != nil {
			return nil, false, fmt.Errorf("the answer is not the one of %s", map[string]string{gitLab: "GitLab", gitea: "Gitea"}[s.kind])
		}
		all = append(all, list...)
		if query = nextPage(response.Header); query == nil || len(list) == 0 {
			return all, false, nil
		}
		if enough(all) {
			break
		}
	}
	return all, true, nil
}

// errForbidden is for what a project does not show to everyone.
var errForbidden = errors.New("the project does not show its versions: its server needs a token in sources")

// tags returns those of an image.
func (s *source) tags(ctx context.Context, name string) ([]published, error) {
	link := ""
	if s.config.URL.Host == dockerRegistry {
		link = "https://hub.docker.com/r/" + name
		if official, ok := strings.CutPrefix(name, "library/"); ok {
			link = "https://hub.docker.com/_/" + official
		}
	}
	var all []published
	var headers []document.Header
	query := url.Values{"n": {strconv.Itoa(maxTags)}}
	for range maxTagPages {
		request := httpclient.Request{Path: "/v2/" + name + "/tags/list", Query: query, Headers: headers}
		response, err := s.get(ctx, s.client, request)
		if err != nil {
			return nil, err
		}
		if response.StatusCode == http.StatusUnauthorized && headers == nil {
			token, err := s.token(ctx, name, response.Header.Values("WWW-Authenticate"))
			if err != nil {
				return nil, err
			}
			headers = []document.Header{{Name: "Authorization", Value: "Bearer " + token}}
			request.Headers = headers
			if response, err = s.get(ctx, s.client, request); err != nil {
				return nil, err
			}
		}
		switch code := response.StatusCode; {
		case code == http.StatusNotFound || code == http.StatusUnauthorized || code == http.StatusForbidden:
			return nil, errNoImage
		case code/100 == 3:
			return nil, fmt.Errorf("HTTP status %s: the registry redirects elsewhere, which does not receive the password", response.Status)
		case code != http.StatusOK:
			return nil, fmt.Errorf("HTTP status %s", response.Status)
		}
		var answer struct {
			Tags []string `json:"tags"`
		}
		if err := json.Unmarshal(response.Body, &answer); err != nil {
			return nil, errors.New("the answer is not the one of a registry")
		}
		for _, tag := range answer.Tags {
			all = append(all, published{Release: Release{Version: tag, Link: link}})
		}
		if query = nextPage(response.Header); query == nil || len(answer.Tags) == 0 {
			// Several tags may be the same version, such as 1.2 and 1.2.0: the longest one is chosen.
			slices.SortStableFunc(all, func(a, b published) int { return cmp.Compare(len(b.Version), len(a.Version)) })
			return all, nil
		}
	}
	return nil, errors.New("the image has too many tags to read them all")
}

var errNoImage = errors.New("this image does not exist, or its registry needs an account in sources")

// parameter finds those of a WWW-Authenticate header.
var parameter = regexp.MustCompile(`([a-zA-Z_]+)="([^"]*)"`)

// token asks the one that reads an image to the server that the registry names. This server only
// receives the password if it is the registry, or if the configuration tells it.
func (s *source) token(ctx context.Context, name string, challenges []string) (string, error) {
	asked := map[string]string{}
	for _, challenge := range challenges {
		if scheme, rest, _ := strings.Cut(challenge, " "); strings.EqualFold(scheme, "Bearer") {
			for _, found := range parameter.FindAllStringSubmatch(rest, -1) {
				asked[strings.ToLower(found[1])] = found[2]
			}
		}
	}
	if s.config.BearerToken != "" || s.config.BearerTokenFile != "" || asked["realm"] == "" {
		return "", errNoImage
	}
	realm, err := url.Parse(asked["realm"])
	if err != nil || realm.Host == "" || realm.User != nil || realm.Scheme != "https" && (realm.Scheme != "http" || s.config.URL.Scheme == "https") {
		return "", errors.New("the registry gives an invalid address for its tokens")
	}
	client, err := s.tokenClient(realm)
	if err != nil {
		return "", err
	}
	query := url.Values{"scope": {"repository:" + name + ":pull"}}
	if asked["service"] != "" {
		query.Set("service", asked["service"])
	}
	response, err := s.get(ctx, client, httpclient.Request{Query: query})
	if err != nil {
		return "", fmt.Errorf("the token of the registry: %w", err)
	}
	var answer struct {
		Token  string `json:"token"`
		Access string `json:"access_token"`
	}
	switch code := response.StatusCode; {
	case code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusNotFound:
		return "", errNoImage
	case code != http.StatusOK:
		return "", fmt.Errorf("the token of the registry: HTTP status %s", response.Status)
	case json.Unmarshal(response.Body, &answer) != nil || answer.Token == "" && answer.Access == "":
		return "", errors.New("the registry gives no token")
	}
	return cmp.Or(answer.Token, answer.Access), nil
}

func (s *source) tokenClient(realm *url.URL) (*httpclient.Client, error) {
	s.tokensMu.Lock()
	defer s.tokensMu.Unlock()
	if s.realm == realm.String() {
		return s.tokens, nil
	}
	own := s.config.Config
	c := httpclient.Config{URL: realm, Timeout: own.Timeout, TLS: httpclient.TLS{CAFile: own.TLS.CAFile, InsecureSkipVerify: own.TLS.InsecureSkipVerify}}
	registry := own.URL.Host
	if own.Username != "" {
		if realm.Host != registry && realm.Host != s.config.TokenServer && (registry != dockerRegistry || realm.Host != dockerTokens) {
			return nil, fmt.Errorf("the registry wants the password to be sent to %s: write this host in token_server to accept it", realm.Host)
		}
		c.Username, c.Password, c.PasswordFile = own.Username, own.Password, own.PasswordFile
	}
	client, err := httpclient.New(c)
	if err == nil {
		s.realm, s.tokens = realm.String(), client
	}
	return client, err
}

// sources reads how to connect to the servers of the projects.
func (p *parser) sources(n *yaml.Node) {
	for _, item := range p.Items(n, "sources") {
		var s Source
		found := httpclient.Read(p.Parser, p.directory, item, "source", &s.Config, sourceTimeout, "", map[string]any{"token_server": &s.TokenServer})
		if m := document.Resolve(item); m == nil || m.Kind != yaml.MappingNode {
			continue
		}
		if s.URL == nil {
			if found["url"] == nil {
				p.Errorf(item, "url is required")
			}
			continue
		}
		s.URL = &url.URL{Scheme: s.URL.Scheme, Host: strings.ToLower(s.URL.Host), Path: strings.TrimRight(s.URL.Path, "/"), RawQuery: s.URL.RawQuery}
		if s.URL.RawQuery != "" {
			p.Errorf(found["url"], "url is the one of the server, without any parameter")
		}
		if found["token_server"] != nil {
			if u, err := url.Parse("https://" + s.TokenServer); err != nil || u.Host != s.TokenServer || s.TokenServer == "" {
				p.Errorf(found["token_server"], "invalid token_server, want a host such as gitlab.example.com")
			}
			if s.Username == "" {
				p.Errorf(found["token_server"], "token_server needs basic_auth")
			}
		}
		if slices.ContainsFunc(p.servers, func(other Source) bool { return *other.URL == *s.URL }) {
			p.Errorf(item, "the source %s is defined twice", s.URL.Host)
		}
		p.servers = append(p.servers, s)
	}
}

// server returns the settings of the one at an address, or the default ones.
func (p *parser) server(base *url.URL) Source {
	for _, s := range p.servers {
		if *s.URL == *base {
			return s
		}
	}
	return Source{Config: httpclient.Config{URL: base, Timeout: sourceTimeout}}
}

var (
	projectPath = regexp.MustCompile(`^[a-zA-Z0-9_.-]+(?:/[a-zA-Z0-9_.-]+)+$`)
	imagePath   = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
)

// forge reads the address of a project. A server may be behind a path: that of GitLab is then in
// sources, as its projects may be in several groups.
func (p *parser) forge(n *yaml.Node, l *Latest, text string) {
	want := "https://codeberg.org/forgejo/forgejo"
	if l.Kind == gitLab {
		want = "group/project, or https://gitlab.example.com/group/project"
		if !strings.Contains(text, "://") {
			text = gitLabHost + "/" + text
		}
	}
	u, err := url.Parse(text)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		p.Errorf(n, "invalid %s, want %s", l.Kind, want)
		return
	}
	base, project := &url.URL{Scheme: u.Scheme, Host: strings.ToLower(u.Host)}, strings.Trim(u.Path, "/")
	parts := strings.Split(project, "/")
	if l.Kind == gitea && len(parts) > 2 {
		base.Path = "/" + strings.Join(parts[:len(parts)-2], "/")
		project = strings.Join(parts[len(parts)-2:], "/")
	}
	if l.Kind == gitLab {
		for _, s := range p.servers {
			rest, inside := strings.CutPrefix("/"+project, s.URL.Path+"/")
			if inside && s.URL.Scheme == base.Scheme && s.URL.Host == base.Host && len(s.URL.Path) > len(base.Path) {
				base, project = s.URL, rest
				break
			}
		}
	}
	if !projectPath.MatchString(project) || slices.Contains(parts, "..") || slices.Contains(parts, ".") || slices.Contains(parts, "-") {
		p.Errorf(n, "invalid %s, want %s", l.Kind, want)
		return
	}
	l.Project, l.Source = project, p.server(base)
}

// image reads the name of an image as Docker does: redis is docker.io/library/redis.
func (p *parser) image(n *yaml.Node, l *Latest, text string) {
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
	if u, err := url.Parse("https://" + host); err != nil || u.Host != host || !imagePath.MatchString(name) {
		p.Errorf(n, "invalid image, want a name without any tag, such as redis or quay.io/prometheus/prometheus")
		return
	}
	l.Project, l.Source = name, p.server(&url.URL{Scheme: "https", Host: host})
	for _, s := range p.servers { // Only the configuration can tell that a registry has no HTTPS.
		if s.URL.Host == host && s.URL.Scheme == "http" && s.URL.Path == "" {
			l.Source = s
		}
	}
	if host == dockerHub {
		l.Source.URL = &url.URL{Scheme: "https", Host: dockerRegistry}
	}
	l.Source.Follow = true // Some registries send to the nearest server.
}

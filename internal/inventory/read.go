package inventory

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	// maxAnswer is enough for a hundred releases of a project, with their notes.
	maxAnswer = 32 << 20
	// maxVersion refuses a text that is certainly not a version, such as a whole page.
	maxVersion = 100
	// pageSize is the largest one of GitHub, and maxPages is for the tags, which have no useful order.
	pageSize = 100
	maxPages = 10
	// instanceLife is how long an instance still counts once the metrics no longer have it.
	instanceLife = time.Hour
)

// Version is a version that runs, and where.
type Version struct {
	Version string `json:"version"`
	// Instances are the values of the label instance of the metrics. There is none for an address.
	Instances []string `json:"instances,omitempty"`
	// Gone are the instances that the metrics no longer have, for a while: they may only be down.
	Gone []string `json:"gone,omitempty"`
}

// Release is a version of a project.
type Release struct {
	Version string `json:"version"`
	// Link and PublishedAt are only known for the releases of GitHub.
	Link        string    `json:"link,omitempty"`
	PublishedAt time.Time `json:"publishedAt,omitzero"`
}

// get reads the values of the page that may be a version.
func (p *Page) get(ctx context.Context, client *httpclient.Client) ([]string, error) {
	response, err := client.Do(ctx, httpclient.Request{Method: http.MethodGet, MaxResponse: maxAnswer})
	if err != nil {
		return nil, err
	}
	switch code := response.StatusCode; {
	case code/100 == 3:
		return nil, fmt.Errorf("HTTP status %s: the server redirects elsewhere, use the final address", response.Status)
	case code != http.StatusOK: // The text of the error may be long, or for the person who has the address.
		return nil, fmt.Errorf("HTTP status %s", response.Status)
	}
	values := []string{string(response.Body)}
	if p.JSON != nil {
		if values, err = find(response.Body, p.JSON); err != nil {
			return nil, err
		}
	}
	return extract(values, p.Pattern)
}

// extract returns the versions of the values. All of them must be possible: a page of errors is
// not a version.
func extract(values []string, pattern *regexp.Regexp) ([]string, error) {
	var found []string
	for _, value := range values {
		if pattern == nil {
			value = strings.TrimSpace(value)
			if value == "" || len(value) > maxVersion || strings.ContainsAny(value, "\r\n") {
				return nil, errors.New("the answer is not a version: json or pattern can tell where it is")
			}
			found = append(found, watch.OneLine(value))
			continue
		}
		for _, groups := range pattern.FindAllStringSubmatch(value, -1) {
			if version := strings.TrimSpace(groups[len(groups)-1]); version != "" && len(version) <= maxVersion {
				found = append(found, watch.OneLine(version))
			}
		}
	}
	if len(found) == 0 && pattern != nil {
		return nil, errors.New("nothing matches the pattern")
	}
	return found, nil
}

// find follows a path in a JSON content.
func find(content []byte, path []string) ([]string, error) {
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.UseNumber() // 1.10 is not 1.1.
	var root any
	if err := decoder.Decode(&root); err != nil {
		return nil, errors.New("the answer is not JSON")
	}
	values := []any{root}
	for _, name := range path {
		var next []any
		for _, value := range values {
			switch value := value.(type) {
			case map[string]any:
				if one, exists := value[name]; exists {
					next = append(next, one)
				} else if name == "*" {
					for _, one := range value {
						next = append(next, one)
					}
				}
			case []any:
				if name == "*" {
					next = append(next, value...)
				} else if i, err := strconv.Atoi(name); err == nil && i >= 0 && i < len(value) {
					next = append(next, value[i])
				}
			}
		}
		values = next
	}
	var texts []string
	for _, value := range values {
		switch value := value.(type) {
		case string:
			texts = append(texts, value)
		case json.Number:
			texts = append(texts, value.String())
		}
	}
	if len(texts) == 0 {
		return nil, fmt.Errorf("the answer has no text at %s", strings.Join(path, "."))
	}
	return texts, nil
}

// query reads the versions that the metrics have, the oldest first.
func (r *Running) query(ctx context.Context, client *datasource.Client, interval time.Duration) ([]Version, error) {
	result, err := client.Query(ctx, datasource.Query{Expr: r.Query, Time: time.Now(), Interval: interval})
	switch {
	case err != nil:
		return nil, err
	case result.Partial: // The missing series may be the oldest ones.
		return nil, errors.New("the answer of the data source is partial")
	case len(result.Samples) == 0:
		return nil, errors.New("the query finds no series")
	}
	instances := map[string][]string{}
	for _, sample := range result.Samples {
		text, exists := sample.Labels[r.Label]
		if !exists {
			return nil, fmt.Errorf("a series has no label %q", r.Label)
		}
		versions, err := extract([]string{text}, r.Pattern)
		if err != nil {
			return nil, fmt.Errorf("label %q: %w", r.Label, err)
		}
		all := instances[versions[0]]
		if instance := sample.Labels["instance"]; instance != "" {
			all = append(all, instance)
		}
		instances[versions[0]] = all
	}
	return sorted(instances), nil
}

// sorted returns the versions with their instances, the oldest first.
func sorted(instances map[string][]string) []Version {
	versions := make([]Version, 0, len(instances))
	for version, all := range instances {
		slices.Sort(all)
		versions = append(versions, Version{Version: version, Instances: slices.Compact(all)})
	}
	if len(versions) > 1 {
		// Parsing a version uses several regular expressions. Do it once per distinct text.
		numbers := make(map[string]number, len(versions))
		for _, v := range versions {
			numbers[v.Version], _ = parse(v.Version)
		}
		slices.SortFunc(versions, func(a, b Version) int {
			return cmp.Or(numbers[a.Version].compare(numbers[b.Version]), cmp.Compare(a.Version, b.Version))
		})
	}
	return versions
}

// seen tells when the metrics had an instance for the last time, with its versions.
type seen struct {
	versions []string
	at       time.Time
}

// remember adds the instances that have been missing for less than instanceLife: one that is down
// was not updated.
func (e *entry) remember(versions []Version, now time.Time) []Version {
	present := map[string]seen{}
	for _, v := range versions {
		for _, instance := range v.Instances {
			present[instance] = seen{append(present[instance].versions, v.Version), now}
		}
	}
	missing := map[string][]string{}
	for instance, one := range e.instances {
		if _, exists := present[instance]; exists || now.Sub(one.at) >= instanceLife {
			continue
		}
		present[instance] = one
		for _, version := range one.versions {
			missing[version] = append(missing[version], instance)
		}
	}
	e.instances = present
	if len(missing) == 0 {
		return versions // readRunning already sorted them.
	}
	for _, v := range sorted(missing) {
		i := slices.IndexFunc(versions, func(other Version) bool { return other.Version == v.Version })
		if i < 0 {
			i, versions = len(versions), append(versions, Version{Version: v.Version})
		}
		versions[i].Gone = v.Instances
	}
	slices.SortStableFunc(versions, func(a, b Version) int { return order(a.Version, b.Version) })
	return versions
}

// order puts what is not a version first.
func order(a, b string) int {
	x, _ := parse(a)
	y, _ := parse(b)
	return x.compare(y)
}

// newest returns the highest version. The project may have published an older one since, for
// those who cannot upgrade yet.
func (l *Latest) newest(releases []Release) (*Release, error) {
	var best *Release
	var top number
	for i := range releases {
		n, ok := parse(releases[i].Version)
		if !ok || len(n.before) > 0 && !l.Prereleases {
			continue
		}
		if best == nil || n.compare(top) > 0 {
			best, top = &releases[i], n
		}
	}
	if best == nil {
		return nil, errors.New("no final version is found")
	}
	return best, nil
}

// gitHub reads the releases and the advisories of the projects.
type gitHub struct {
	client *httpclient.Client
	mu     sync.Mutex
	// closedUntil is when it answers again, once it has refused.
	closedUntil time.Time
	cache       *cache[[]gitHubRelease]
	published   *cache[[]repositoryAdvisory]
}

type gitHubRelease struct {
	Tag         string    `json:"tag_name"`
	Name        string    `json:"name"` // Of a tag.
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
	Link        string    `json:"html_url"`
	PublishedAt time.Time `json:"published_at"`
}

// errNotGitHub is for another server, such as a proxy with a page to log in.
var errNotGitHub = errors.New("the answer is not the one of GitHub")

func (g *gitHub) get(ctx context.Context, repository, kind string, page int) (list []gitHubRelease, err error) {
	response, err := g.ask(ctx, repository, kind, url.Values{"per_page": {strconv.Itoa(pageSize)}, "page": {strconv.Itoa(page)}})
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(response.Body, &list); err != nil {
		return nil, errNotGitHub
	}
	return list, nil
}

func (g *gitHub) ask(ctx context.Context, repository, kind string, query url.Values) (*httpclient.Response, error) {
	closedUntil := g.closed()
	if closedUntil.After(time.Now()) {
		return nil, limited(closedUntil)
	}
	response, err := g.client.Do(ctx, httpclient.Request{
		Method: http.MethodGet, Path: "/repos/" + repository + "/" + kind, MaxResponse: maxAnswer,
		Query:   query,
		Headers: []document.Header{{Name: "Accept", Value: "application/vnd.github+json"}, {Name: "User-Agent", Value: "ba-inventory"}},
	})
	if err != nil {
		return nil, err
	}
	switch code := response.StatusCode; {
	case code == http.StatusForbidden || code == http.StatusTooManyRequests:
		until := time.Time{}
		if seconds, err := strconv.ParseInt(response.Header.Get("Retry-After"), 10, 32); err == nil {
			until = time.Now().Add(time.Duration(seconds) * time.Second)
		} else if at, err := strconv.ParseInt(response.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && response.Header.Get("X-RateLimit-Remaining") == "0" {
			until = time.Unix(at, 0)
		}
		if until.IsZero() {
			return nil, fmt.Errorf("HTTP status %s", response.Status)
		}
		// A wrong clock must not stop it for days.
		until = until.Add(time.Second)
		if last := time.Now().Add(time.Hour); until.After(last) {
			until = last
		}
		g.mu.Lock()
		g.closedUntil = until
		g.mu.Unlock()
		return nil, limited(until)
	case code == http.StatusNotFound:
		return nil, errors.New("this repository does not exist, or the token cannot read it")
	case code/100 == 3:
		return nil, errors.New("this repository has another name now")
	case code != http.StatusOK:
		return nil, fmt.Errorf("HTTP status %s", response.Status)
	}
	return response, nil
}

// closed returns when it answers again, or a time in the past.
func (g *gitHub) closed() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closedUntil
}

func limited(until time.Time) error {
	return fmt.Errorf("GitHub accepts no more requests until %s: a token gives more", until.UTC().Format("15:04 UTC"))
}

// list returns the releases of a repository, or its tags if it has none.
func (g *gitHub) list(ctx context.Context, name string) ([]gitHubRelease, error) {
	list, err := g.get(ctx, name, "releases", 1)
	if err != nil {
		return nil, err
	}
	list = slices.DeleteFunc(list, func(r gitHubRelease) bool { return r.Draft })
	if len(list) > 0 {
		return list, nil
	}
	for page := 1; page <= maxPages; page++ {
		tags, err := g.get(ctx, name, "tags", page)
		if err != nil {
			return nil, err
		}
		for _, tag := range tags {
			list = append(list, gitHubRelease{Tag: tag.Name})
		}
		if len(tags) < pageSize {
			return list, nil
		}
	}
	// They have no useful order: the latest version may be one of the others.
	return nil, errors.New("the repository has too many tags to read them all")
}

// releases returns the versions of a repository.
func (g *gitHub) releases(ctx context.Context, l *Latest) ([]Release, error) {
	list, err := g.cache.get(l.GitHub, func() ([]gitHubRelease, error) { return g.list(ctx, l.GitHub) })
	if err != nil {
		return nil, err
	}
	var all []Release
	for _, one := range list {
		if one.Prerelease && !l.Prereleases {
			continue
		}
		versions, err := extract([]string{one.Tag}, l.Pattern)
		if err != nil {
			continue // Those of another program of the same repository.
		}
		all = append(all, Release{versions[0], one.Link, one.PublishedAt})
	}
	if len(all) == 0 {
		return nil, errors.New("the repository has no release nor tag that can be used")
	}
	return all, nil
}

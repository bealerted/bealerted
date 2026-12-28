package incident

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/watch"
)

// The types of trackers.
const (
	gitHub = "github"
	gitLab = "gitlab"
	jira   = "jira"
)

const (
	trackerTimeout  = 20 * time.Second
	maxTrackerReply = 4 << 20
	defaultJiraType = "Task"
	maxLabelsLength = 255
)

// Tracker is a project where an issue can be created.
type Tracker struct {
	// Name is unique.
	Name, Type string
	// Project is owner/name, the path of the project on GitLab, or the key of the project on Jira.
	Project string
	Labels  []string
	// IssueType is only for Jira.
	IssueType  string
	Connection httpclient.Config
}

var (
	gitHubProject = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)
	gitLabProject = regexp.MustCompile(`^[\w.-]+(/[\w.-]+)+$`)
	jiraProject   = regexp.MustCompile(`^[A-Z][A-Z0-9_]+$`)
)

func parseTrackers(p *document.Parser, directory string, n *yaml.Node) []Tracker {
	var all []Tracker
	for _, item := range p.Items(n, "issue_trackers") {
		if m := document.Resolve(item); m == nil || m.Kind != yaml.MappingNode {
			p.Errorf(item, "each of the issue_trackers must be a mapping")
			continue
		}
		var t Tracker
		var labels *yaml.Node
		// The type gives the default address: it is read first, and checked below.
		address := ""
		for i := 0; i+1 < len(document.Resolve(item).Content); i += 2 {
			if pair := document.Resolve(item).Content[i:]; pair[0].Value == "type" {
				address = map[string]string{gitHub: "https://api.github.com", gitLab: "https://gitlab.com"}[document.Resolve(pair[1]).Value]
			}
		}
		found := httpclient.Read(p, directory, item, "issue_trackers", &t.Connection, trackerTimeout, address, map[string]any{
			"name": &t.Name, "type": &t.Type, "project": &t.Project, "labels": &labels, "issue_type": &t.IssueType,
		})
		if !p.Required(item, found, "type", t.Type) || !p.Required(item, found, "project", t.Project) {
			continue
		}
		form, want := gitHubProject, "owner/name"
		switch t.Type {
		case gitHub:
		case gitLab:
			form, want = gitLabProject, "group/name"
		case jira:
			form, want = jiraProject, "the key of a project, such as OPS"
			t.IssueType = cmp.Or(t.IssueType, defaultJiraType)
			if found["url"] == nil {
				p.Errorf(item, "url is required for jira")
			}
		default:
			p.Errorf(found["type"], "invalid type, want github, gitlab or jira")
			continue
		}
		if !form.MatchString(t.Project) {
			p.Errorf(found["project"], "invalid project, want %s", want)
		}
		if t.Type != jira && found["issue_type"] != nil {
			p.Errorf(found["issue_type"], "issue_type is only for jira")
		}
		if c := t.Connection; c.BearerToken == "" && c.BearerTokenFile == "" && c.Username == "" && len(c.Headers) == 0 && c.TLS.CertFile == "" {
			p.Errorf(item, "a token is required to create issues: use bearer_token_file, or basic_auth")
		}
		for _, one := range p.Items(labels, "labels") {
			label := document.Resolve(one)
			switch {
			case label == nil || label.Kind != yaml.ScalarNode || strings.TrimSpace(label.Value) == "" || len(label.Value) > maxLabelsLength:
				p.Errorf(one, "invalid label")
			case t.Type == jira && strings.ContainsAny(label.Value, " \t\n"):
				p.Errorf(one, "a label of jira must not have a space")
			case t.Type == gitLab && strings.Contains(label.Value, ","):
				p.Errorf(one, "a label of gitlab must not have a comma")
			default:
				t.Labels = append(t.Labels, label.Value)
			}
		}
		t.Name = watch.OneLine(cmp.Or(t.Name, t.Project))
		if len([]rune(t.Name)) > maxDestination {
			p.Errorf(item, "the name of an issue tracker must have %d characters at most", maxDestination)
		}
		if slices.ContainsFunc(all, func(one Tracker) bool { return one.Name == t.Name }) {
			p.Errorf(item, "the issue tracker %q is defined twice: give it another name", t.Name)
		}
		all = append(all, t)
	}
	return all
}

func checkTrackers(trackers []Tracker) error {
	var errs []error
	for _, t := range trackers {
		if _, err := httpclient.New(t.Connection); err != nil {
			errs = append(errs, fmt.Errorf("the issue tracker %q: %w", t.Name, err))
		}
	}
	return errors.Join(errs...)
}

// uncertain is an error after which nobody knows if the server did what was asked.
type uncertain struct{ error }

func (u uncertain) Unwrap() error { return u.error }

// ask sends a request, only once, and reads its answer. An error can be shown to the team.
func (t *Tracker) ask(ctx context.Context, method, path string, body, answer any) error {
	client, err := httpclient.New(t.Connection)
	if err != nil {
		return err
	}
	r := httpclient.Request{Method: method, Path: path, Once: true, MaxResponse: maxTrackerReply, Headers: []document.Header{
		{Name: "Accept", Value: "application/json"}, {Name: "User-Agent", Value: "ba-incident"},
	}}
	if body != nil {
		r.ContentType = "application/json"
		if r.Body, err = json.Marshal(body); err != nil {
			return err
		}
	}
	response, err := client.Do(ctx, r)
	if err != nil {
		if notSent(err) {
			return err
		}
		return uncertain{err}
	}
	switch code := response.StatusCode; {
	case code/100 == 2:
		if err := json.Unmarshal(response.Body, answer); err != nil {
			return uncertain{errors.New("its answer is not the one of " + t.Type + ": check its url")}
		}
		return nil
	case code >= 500 || code == http.StatusRequestTimeout: // A proxy, or a failure after the creation.
		return uncertain{fmt.Errorf("HTTP status %s", response.Status)}
	case code/100 == 3:
		return errors.New("it redirects to another address: the project may have another name now")
	case code == http.StatusUnauthorized:
		return errors.New("it refuses the token")
	case code == http.StatusNotFound:
		return errors.New("the project does not exist, or the token has no access to it")
	default:
		return fmt.Errorf("HTTP status %s%s", response.Status, reasonsIn(response.Body))
	}
}

// notSent tells that the server got nothing.
func notSent(err error) bool {
	if dial := (*net.OpError)(nil); errors.As(err, &dial) && dial.Op == "dial" {
		return true
	}
	return errors.As(err, new(*tls.CertificateVerificationError)) || errors.As(err, new(*fs.PathError))
}

// reasonsIn finds why a server refuses, in the formats of the three ones.
func reasonsIn(body []byte) string {
	var answer struct {
		Message       any
		Error         any
		ErrorMessages any
		Errors        any
	}
	if json.Unmarshal(body, &answer) != nil {
		return ""
	}
	var texts []string
	var add func(name string, value any)
	add = func(name string, value any) {
		switch value := value.(type) {
		case string:
			if value != "" {
				texts = append(texts, name+value)
			}
		case []any:
			for _, one := range value {
				add(name, one)
			}
		case map[string]any:
			if text, isText := value["message"].(string); isText {
				add(name, text)
				return
			}
			for _, key := range slices.Sorted(maps.Keys(value)) {
				add(key+": ", value[key])
			}
		}
	}
	for _, value := range []any{answer.Message, answer.Error, answer.ErrorMessages, answer.Errors} {
		add("", value)
	}
	if len(texts) == 0 {
		return ""
	}
	text := []rune(watch.OneLine(strings.ToValidUTF8(strings.Join(texts, "; "), "")))
	return ": " + string(text[:min(len(text), 500)])
}

func (t *Tracker) path() string {
	switch t.Type {
	case gitHub:
		return "/repos/" + t.Project
	case gitLab:
		return "/api/v4/projects/" + url.PathEscape(t.Project)
	}
	return "/rest/api/2/project/" + t.Project
}

// web is an address of Jira for a browser.
func (t *Tracker) web(key string) string { return t.Connection.URL.JoinPath("browse", key).String() }

// look tells who can read the project, public, internal or private, or nothing if it is not known.
// The link is for a browser.
func (t *Tracker) look(ctx context.Context) (visibility, link string, err error) {
	var answer struct {
		Private    *bool
		Visibility string
		HTMLURL    string `json:"html_url"`
		WebURL     string `json:"web_url"`
		Key        string
	}
	if err := t.ask(ctx, http.MethodGet, t.path(), nil, &answer); err != nil {
		return "", "", err
	}
	switch t.Type {
	case gitHub:
		if answer.Private == nil {
			return "", "", errors.New("its answer is not the one of github: check its url")
		}
		visibility, link = cmp.Or(answer.Visibility, "private"), answer.HTMLURL+"/issues"
		if !*answer.Private {
			visibility = "public"
		}
	case gitLab:
		if answer.Visibility == "" { // Only for those who are not logged in.
			return "", "", errors.New("it does not take the token into account")
		}
		visibility, link = answer.Visibility, answer.WebURL+"/-/issues"
	default:
		if answer.Key == "" {
			return "", "", errors.New("its answer is not the one of jira: check its url")
		}
		link = t.web(answer.Key)
	}
	return visibility, safeLink(link), nil
}

// create returns how people name the new issue, and its address.
func (t *Tracker) create(ctx context.Context, title, text string) (reference, link string, err error) {
	path, body := t.path()+"/issues", map[string]any{"title": title}
	switch t.Type {
	case gitHub:
		body["body"] = text
		if len(t.Labels) > 0 {
			body["labels"] = t.Labels
		}
	case gitLab:
		body["description"] = text
		if len(t.Labels) > 0 {
			body["labels"] = strings.Join(t.Labels, ",")
		}
	default:
		fields := map[string]any{"project": map[string]string{"key": t.Project}, "issuetype": map[string]string{"name": t.IssueType}, "summary": title, "description": text}
		if len(t.Labels) > 0 {
			fields["labels"] = t.Labels
		}
		path, body = "/rest/api/2/issue", map[string]any{"fields": fields}
	}
	var answer struct {
		Number  int64
		IID     int64
		Key     string
		HTMLURL string `json:"html_url"`
		WebURL  string `json:"web_url"`
	}
	if err := t.ask(ctx, http.MethodPost, path, body, &answer); err != nil {
		return "", "", err
	}
	switch number := answer.Number + answer.IID; {
	case t.Type == jira && jiraIssue.MatchString(answer.Key):
		reference, link = answer.Key, t.web(answer.Key)
	case t.Type != jira && number > 0:
		reference, link = t.Project+"#"+strconv.FormatInt(number, 10), answer.HTMLURL+answer.WebURL
	default:
		return "", "", uncertain{errors.New("its answer is not the one of " + t.Type + ": check its url")}
	}
	return reference, safeLink(link), nil
}

var jiraIssue = regexp.MustCompile(`^[A-Z][A-Z0-9_]+-[0-9]+$`)

// safeLink keeps an address for a browser, or nothing.
func safeLink(text string) string {
	u, err := url.Parse(text)
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" || len(text) > 2000 {
		return ""
	}
	return u.String()
}

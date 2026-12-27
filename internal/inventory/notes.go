package inventory

import (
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
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	// maxNotePages is how many pages of releases are read, of GitHub. The others give fewer at a time.
	maxNotePages = 5
	maxNoted     = maxNotePages * pageSize
	// maxAlone is how many releases can be asked one by one, instead of the next pages.
	maxAlone = 10
	// maxNote is the longest text of a version, in bytes, and maxNotes the one of all of them.
	maxNote  = 64 << 10
	maxNotes = 4 << 20
	// notesTimeout is for all the requests that a person waits for.
	notesTimeout = time.Minute
	// notesLife is when the notes that are read in advance are read again.
	notesLife = 24 * time.Hour
)

// Reasons why the notes of a version are missing.
const (
	// NoNotes is for a project that wrote none.
	NoNotes = "none"
	// Unread is for those that ba-inventory did not read, as there are too many.
	Unread = "unread"
)

// Notes are those of the versions between the one that runs and the latest one.
type Notes struct {
	Service string `json:"service"`
	Title   string `json:"title"`
	// Running is the oldest version that runs, and Latest the latest one of the project.
	Running string `json:"running"`
	Latest  string `json:"latest"`
	// Versions have the newest first.
	Versions []VersionNotes `json:"versions"`
	// Warning tells that other versions may be missing.
	Warning string    `json:"warning,omitempty"`
	ReadAt  time.Time `json:"readAt,omitzero"`
	// Error tells why these notes are not those of now.
	Error string `json:"error,omitempty"`
}

// VersionNotes are those of a version. The text comes from the project: it is never HTML.
type VersionNotes struct {
	Release
	Text string `json:"text,omitempty"`
	// Cut tells that the text goes on.
	Cut bool `json:"cut,omitempty"`
	// Missing tells why there is no text.
	Missing string `json:"missing,omitempty"`
}

// noted is a release or a tag of a project.
type noted struct {
	tag, link, text string
	at              time.Time
	prerelease      bool
}

// notesReader is where the notes are.
type notesReader interface {
	// noteTags returns the names of the tags. If some are missing, more is true.
	noteTags(ctx context.Context, project string, enough func(tag string) bool) (tags []string, more bool, err error)
	// noteReleases gives the releases, by pages, until enough returns true or until their end.
	noteReleases(ctx context.Context, project string, enough func(page []noted) bool) (more bool, err error)
	// noteRelease returns the one of a tag, or nil if there is none.
	noteRelease(ctx context.Context, project, tag string) (*noted, error)
}

func (g *gitHub) noteTags(ctx context.Context, project string, _ func(string) bool) ([]string, bool, error) {
	// Unlike the list of the tags, this one has no pages.
	response, err := g.ask(ctx, project, "git/matching-refs/tags/", nil)
	if err != nil {
		return nil, false, err
	}
	var list []struct {
		Ref string `json:"ref"`
	}
	if json.Unmarshal(response.Body, &list) != nil {
		return nil, false, errNotGitHub
	}
	tags := make([]string, len(list))
	for i, one := range list {
		tags[i] = strings.TrimPrefix(one.Ref, "refs/tags/")
	}
	return tags, false, nil
}

func (g *gitHub) noteReleases(ctx context.Context, project string, enough func([]noted) bool) (bool, error) {
	for page := 1; page <= maxNotePages; page++ {
		response, err := g.ask(ctx, project, "releases", url.Values{"per_page": {strconv.Itoa(pageSize)}, "page": {strconv.Itoa(page)}})
		if err != nil {
			return false, err
		}
		var list []gitHubNote
		if json.Unmarshal(response.Body, &list) != nil {
			return false, errNotGitHub
		}
		var found []noted
		for _, one := range list {
			if !one.Draft {
				found = append(found, one.noted())
			}
		}
		if stop := enough(found); len(list) < pageSize || stop {
			return len(list) == pageSize, nil
		}
	}
	return true, nil
}

type gitHubNote struct {
	gitHubRelease
	Body string `json:"body"`
}

func (n *gitHubNote) noted() noted {
	return noted{n.Tag, n.Link, n.Body, n.PublishedAt, n.Prerelease}
}

func (g *gitHub) noteRelease(ctx context.Context, project, tag string) (*noted, error) {
	response, err := g.ask(ctx, project, "releases/tags/"+url.PathEscape(tag), nil)
	if errors.Is(err, errNoRepository) { // The repository itself was read before.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var one gitHubNote
	if json.Unmarshal(response.Body, &one) != nil {
		return nil, errNotGitHub
	}
	found := one.noted()
	return &found, nil
}

func (s *source) noteTags(ctx context.Context, project string, enough func(string) bool) ([]string, bool, error) {
	_, path := s.paths(project)
	list, more, err := s.pages(ctx, path, s.tagOrder(), func(all []forgeRelease) bool {
		return len(all) >= maxTags || s.kind == gitLab && enough(all[len(all)-1].Name)
	})
	tags := make([]string, len(list))
	for i, one := range list {
		tags[i] = one.Name
	}
	if more && s.kind == gitLab && len(tags) > 0 && enough(tags[len(tags)-1]) {
		more = false // The others are older.
	}
	return tags, more, err
}

func (s *source) noteReleases(ctx context.Context, project string, enough func([]noted) bool) (bool, error) {
	path, _ := s.paths(project)
	done := 0
	list, more, err := s.pages(ctx, path, nil, func(all []forgeRelease) bool {
		stop := enough(notedOf(all[done:]))
		done = len(all)
		return stop || done >= maxNoted
	})
	if err == nil {
		enough(notedOf(list[done:])) // The last page.
	}
	return more, err
}

func (s *source) noteRelease(ctx context.Context, project, tag string) (*noted, error) {
	path, _ := s.paths(project)
	if s.kind == gitea {
		path += "/tags"
	}
	response, err := s.get(ctx, s.client, httpclient.Request{Path: path + "/" + url.PathEscape(tag)})
	switch {
	case err != nil:
		return nil, err
	case response.StatusCode == http.StatusNotFound:
		return nil, nil
	case response.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("HTTP status %s", response.Status)
	}
	var one forgeRelease
	if err := json.Unmarshal(response.Body, &one); err != nil {
		return nil, fmt.Errorf("the answer about the version %s is not a release", tag)
	}
	if found := notedOf([]forgeRelease{one}); len(found) > 0 {
		return &found[0], nil
	}
	return nil, nil
}

func notedOf(list []forgeRelease) []noted {
	var found []noted
	for _, one := range list {
		if !one.Draft && !one.Upcoming {
			r := one.release()
			found = append(found, noted{one.Tag, r.Link, cmp.Or(one.Body, one.Description), r.PublishedAt, one.Prerelease})
		}
	}
	return found
}

// hasNotes tells whether a project can have some: an image and an address have none.
func (l *Latest) hasNotes() bool {
	return l != nil && (l.GitHub != "" || l.Kind == gitLab || l.Kind == gitea)
}

// refusal is an error for the person who asks, with its status.
type refusal struct {
	status int
	text   string
}

func (r refusal) Error() string { return r.text }

// gathered tells whether the notes of a service are read in advance. Without a token, GitHub accepts so
// few requests that the versions themselves could not be read any more.
func (c *Config) gathered(s *Service) bool {
	g := &c.GitHub
	return s.Notes && (s.Latest.GitHub == "" || g.BearerToken != "" || g.BearerTokenFile != "" || g.Username != "" || len(g.Headers) > 0)
}

// tidy forgets the notes of the versions that no longer matter. While a version is unknown, all remain.
// The lock must be held.
func (e *entry) tidy(status *Status) {
	if e.notes == nil || status.State != Current && status.State != Update {
		return
	}
	if status.State == Current {
		e.notes = nil
		return
	}
	running := status.Running[0].Version
	from, _ := parse(running)
	before, _ := parse(e.notes.Running)
	if from.compare(before) <= 0 {
		return
	}
	n := *e.notes // Someone may be reading it.
	n.Running, n.Versions = running, slices.DeleteFunc(slices.Clone(n.Versions), func(v VersionNotes) bool {
		v1, _ := parse(v.Version)
		return v1.compare(from) <= 0
	})
	e.notes = &n
}

// covers tells whether the notes are those of the versions of a status, and recent.
func (n *Notes) covers(status *Status, life time.Duration) bool {
	return n != nil && n.Running == status.Running[0].Version && n.Latest == status.Latest.Version && time.Since(n.ReadAt) < life
}

// readNotes asks the project for the notes of a service that has an update, and keeps them.
func (i *inventory) readNotes(ctx context.Context, clients *clients, e *entry, status *Status) (*Notes, error) {
	s := &e.service
	n := Notes{Running: status.Running[0].Version, Latest: status.Latest.Version, Versions: []VersionNotes{}}
	reader, project, server := notesReader(clients.gitHub), s.Latest.GitHub, ""
	if project == "" {
		one := clients.source(s.Latest)
		reader, project, server = one, s.Latest.Project, one.config.URL.String()
	}
	pattern := ""
	if s.Latest.Pattern != nil {
		pattern = s.Latest.Pattern.String()
	}
	// Several services may be the same program.
	key, _ := json.Marshal([]any{server, project, pattern, s.Latest.Prereleases, n.Running, n.Latest}) // It has no error.
	all, err := clients.notes.get(string(key), func() (Notes, error) {
		limited, cancel := context.WithTimeout(ctx, notesTimeout)
		defer cancel()
		err := n.read(limited, reader, project, s.Latest)
		if errors.Is(limited.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("the project did not answer in %s", notesTimeout)
		}
		n.ReadAt = time.Now()
		return n, err
	})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	failing := e.notesFailing
	e.notesFailing = err != nil
	if err != nil {
		text := watch.OneLine(err.Error())
		if !failing {
			i.Log.Warn("the release notes cannot be read", "service", s.Name, "error", text)
		}
		return nil, errors.New(text)
	}
	if failing {
		i.Log.Info("the release notes are read again", "service", s.Name)
	}
	all.Service, all.Title = s.Name, s.Title
	e.notes = &all
	return &all, nil
}

// notes returns those of a service. Those that are too old or for other versions are better than none,
// if the project does not answer.
func (i *inventory) notes(ctx context.Context, name string) (*Notes, error) {
	i.mu.Lock()
	k := slices.IndexFunc(i.entries, func(e *entry) bool { return e.service.Name == name })
	if k < 0 {
		i.mu.Unlock()
		return nil, refusal{http.StatusNotFound, "this service does not exist"}
	}
	e, clients := i.entries[k], i.clients
	s, status, life := &e.service, e.status(), clients.notes.keep
	if i.config.gathered(s) {
		life = notesLife + retry // The next read may be in progress.
	}
	e.tidy(&status)
	known := e.notes
	i.mu.Unlock()
	switch {
	case !s.Notes:
		return nil, refusal{http.StatusNotFound, "ba-inventory does not read the release notes of this service"}
	case status.State != Current && status.State != Update:
		return nil, refusal{http.StatusConflict, "the versions of this service are unknown, or cannot be compared"}
	case status.State == Current:
		return &Notes{Service: s.Name, Title: s.Title, Running: status.Running[0].Version, Latest: status.Latest.Version, Versions: []VersionNotes{}}, nil
	case known.covers(&status, life):
		return known, nil
	}
	n, err := i.readNotes(ctx, clients, e, &status)
	switch {
	case err == nil:
		return n, nil
	case known == nil:
		return nil, refusal{http.StatusBadGateway, "the release notes cannot be read: " + err.Error()}
	}
	old := *known
	old.Error = err.Error()
	return &old, nil
}

// gather reads the notes of a service in advance, each time that its versions change and once a day: a
// project may correct them.
func (i *inventory) gather(ctx context.Context, room chan struct{}, clients *clients, e *entry) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	var tried [2]string // The versions of the last failure.
	var again time.Time
	for {
		select {
		case <-timer.C:
		case <-e.changed:
		case <-ctx.Done():
			return
		}
		i.mu.Lock()
		status := e.status()
		e.tidy(&status)
		known := e.notes
		i.mu.Unlock()
		if status.State != Update || known.covers(&status, notesLife) {
			timer.Reset(retry)
			continue
		}
		versions := [2]string{status.Running[0].Version, status.Latest.Version}
		if left := time.Until(again); versions == tried && left > 0 {
			timer.Reset(left)
			continue
		}
		select {
		case room <- struct{}{}:
		case <-ctx.Done():
			return
		}
		_, err := i.readNotes(ctx, clients, e, &status)
		<-room
		tried = [2]string{}
		if err != nil {
			tried, again = versions, time.Now().Add(retry)
		}
		timer.Reset(retry)
	}
}

// candidate is a version between the two ones, which may have no release.
type candidate struct {
	number number
	noted
	version  string
	released bool
}

// read finds the versions between the two ones. The tags tell which ones have no notes.
func (n *Notes) read(ctx context.Context, reader notesReader, project string, l *Latest) error {
	from, _ := parse(n.Running)
	to, _ := parse(n.Latest)
	shape := shapeOf(n.Latest)
	var all []candidate
	hidden := []number{} // The versions that are not final, whatever their names.
	// between returns the version of a tag, if it is one of those.
	between := func(tag string) (string, number, bool) {
		versions, err := extract([]string{tag}, l.Pattern)
		if err != nil {
			return "", number{}, false
		}
		v, ok := parse(versions[0])
		return versions[0], v, ok && v.compare(from) > 0 && v.compare(to) <= 0 && (l.Prereleases || len(v.before) == 0)
	}
	place := func(v number) int {
		return slices.IndexFunc(all, func(c candidate) bool { return c.number.compare(v) == 0 })
	}
	tags, more, err := reader.noteTags(ctx, project, func(tag string) bool {
		versions, err := extract([]string{tag}, l.Pattern)
		if err != nil {
			return false
		}
		v, ok := parse(versions[0])
		return ok && v.compare(from) <= 0
	})
	if err != nil {
		return err
	}
	for _, tag := range tags {
		version, v, ok := between(tag)
		// The others are those of another program, or of a variant.
		if ok && (shapeOf(version) == shape || len(v.before) > 0) && place(v) < 0 {
			all = append(all, candidate{number: v, noted: noted{tag: tag}, version: version})
		}
	}
	if more {
		n.Warning = "The project has too many tags to read them all: other versions without notes may be missing."
	}
	use := func(one noted) {
		version, v, ok := between(one.tag)
		if !ok {
			return
		}
		if one.prerelease && !l.Prereleases {
			hidden = append(hidden, v)
			return
		}
		found := candidate{v, one, version, true}
		switch k := place(v); {
		case k < 0:
			all = append(all, found)
		case !all[k].released || shapeOf(all[k].version) != shape && shapeOf(version) == shape:
			all[k] = found
		}
	}
	// alone returns the versions without a release, once those that are not final are left out.
	alone := func() []candidate {
		all = slices.DeleteFunc(all, func(c candidate) bool {
			return !c.released && slices.ContainsFunc(hidden, func(v number) bool { return v.compare(c.number) == 0 })
		})
		return slices.DeleteFunc(slices.Clone(all), func(c candidate) bool { return c.released })
	}
	unread, err := reader.noteReleases(ctx, project, func(page []noted) bool {
		for _, one := range page {
			use(one)
		}
		return !more && len(alone()) <= maxAlone
	})
	if err != nil {
		return err
	}
	if left := alone(); unread && len(left) <= maxAlone {
		for _, c := range left {
			one, err := reader.noteRelease(ctx, project, c.tag)
			if err != nil {
				return err
			}
			if one != nil {
				use(*one)
			}
		}
		unread = false
		alone()
	}
	slices.SortFunc(all, func(a, b candidate) int { return b.number.compare(a.number) })
	base := "" // Of the addresses of the versions.
	for _, c := range all {
		if before, ok := strings.CutSuffix(c.link, "/"+c.tag); ok && base == "" {
			base = before
		}
	}
	size := 0
	for _, c := range all {
		one := VersionNotes{Release: Release{Version: c.version, Link: c.link, PublishedAt: c.at}}
		if one.Link == "" && base != "" {
			one.Link = base + "/" + url.PathEscape(c.tag)
		}
		one.Text, one.Cut = readable(c.text)
		switch size += len(one.Text); {
		case !c.released && unread, size > maxNotes:
			one.Text, one.Cut, one.Missing = "", false, Unread
		case one.Text == "":
			one.Missing = NoNotes
		}
		n.Versions = append(n.Versions, one)
	}
	return nil
}

var (
	someDigits = regexp.MustCompile(`[0-9]+(?:[._-][0-9]+)*`)
	comments   = regexp.MustCompile(`(?s)<!--.*?-->`)
	emptyLines = regexp.MustCompile(`\n(?:[ \t]*\n){2,}`)
)

// shapeOf is the same for v1.2 and v1.10.3, but not for v1.10.3-cluster nor chart-1.2.
func shapeOf(version string) string { return someDigits.ReplaceAllString(version, "0") }

// readable removes from a text what a person does not see, and cuts it if it is too long.
func readable(text string) (string, bool) {
	text = strings.ReplaceAll(strings.ToValidUTF8(text, ""), "\r\n", "\n")
	text = strings.Map(func(r rune) rune {
		// Some characters change the order of the others: the text would not be what it seems.
		if unicode.IsControl(r) && r != '\n' && r != '\t' || unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, comments.ReplaceAllString(text, ""))
	text = strings.TrimSpace(emptyLines.ReplaceAllString(text, "\n\n"))
	if len(text) <= maxNote {
		return text, false
	}
	end := maxNote
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end], true
}

func (i *inventory) serveNotes(w http.ResponseWriter, r *http.Request) {
	// Once it is started, the answer is also for the next person.
	all, err := i.notes(context.WithoutCancel(r.Context()), r.URL.Query().Get("service"))
	var body any = all
	if err != nil {
		code := http.StatusInternalServerError
		if refused := (refusal{}); errors.As(err, &refused) {
			code = refused.status
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(code)
		body = map[string]string{"error": err.Error()}
	}
	content, _ := json.Marshal(body) // Texts and dates have no error.
	if err != nil {
		_, _ = w.Write(content)
		return
	}
	send(w, r, content, "")
}

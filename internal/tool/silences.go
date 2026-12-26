package tool

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"

	"github.com/bealerted/bealerted/internal/client"
	"github.com/bealerted/bealerted/internal/document"
)

const defaultSilence = time.Hour

type apiMatcher struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	IsRegex bool   `json:"isRegex"`
	// IsEqual is true if it is missing.
	IsEqual *bool `json:"isEqual,omitempty"`
}

func (m apiMatcher) kind() labels.MatchType {
	equal := m.IsEqual == nil || *m.IsEqual
	switch {
	case m.IsRegex && equal:
		return labels.MatchRegexp
	case m.IsRegex:
		return labels.MatchNotRegexp
	case equal:
		return labels.MatchEqual
	}
	return labels.MatchNotEqual
}

type apiSilence struct {
	ID          string            `json:"id,omitempty"`
	Matchers    []apiMatcher      `json:"matchers"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt"`
	UpdatedAt   time.Time         `json:"updatedAt,omitzero"`
	CreatedBy   string            `json:"createdBy"`
	Comment     string            `json:"comment"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Status      *silenceStatus    `json:"status,omitempty"`

	sortedMatchers []string
}

type silenceStatus struct {
	State string `json:"state"`
}

func (s *apiSilence) state() string {
	if s.Status == nil {
		return ""
	}
	return s.Status.State
}

func (s *apiSilence) setMatchers(matchers labels.Matchers) {
	s.sortedMatchers = nil
	s.Matchers = nil
	for _, m := range matchers {
		equal := m.Type == labels.MatchEqual || m.Type == labels.MatchRegexp
		s.Matchers = append(s.Matchers, apiMatcher{m.Name, m.Value, m.Type == labels.MatchRegexp || m.Type == labels.MatchNotRegexp, &equal})
	}
}

// matcherTexts returns the matchers as they are written.
func (s *apiSilence) matcherTexts() []string {
	list := make([]string, len(s.Matchers))
	for i, m := range s.Matchers {
		list[i] = (&labels.Matcher{Type: m.kind(), Name: m.Name, Value: m.Value}).String()
	}
	return list
}

// matcherKey formats and sorts each silence only once during an import.
// Keep the original order for display and for posting the silence.
func (s *apiSilence) matcherKey() []string {
	if s.sortedMatchers == nil {
		s.sortedMatchers = s.matcherTexts()
		slices.Sort(s.sortedMatchers)
	}
	return s.sortedMatchers
}

// same tells whether two silences have the same effect from now on, and the same texts. An
// Alertmanager only keeps the milliseconds of the times.
func (s *apiSilence) same(o *apiSilence, now time.Time) bool {
	near := func(a, b time.Time) bool { return a.Sub(b).Abs() <= time.Millisecond }
	start := func(one *apiSilence) time.Time {
		if one.StartsAt.Before(now) {
			return now
		}
		return one.StartsAt
	}
	return s.CreatedBy == o.CreatedBy && s.Comment == o.Comment && len(s.Matchers) == len(o.Matchers) &&
		near(start(s), start(o)) && near(s.EndsAt, o.EndsAt) && maps.Equal(s.Annotations, o.Annotations) &&
		slices.Equal(s.matcherKey(), o.matcherKey())
}

// post creates a silence, or changes the one that has its identifier, and returns the
// identifier of the result.
func post(ctx context.Context, server *client.Client, s apiSilence) (string, error) {
	s.UpdatedAt, s.Status = time.Time{}, nil // The server gives them.
	var answer struct{ SilenceID string }
	err := server.Send(ctx, http.MethodPost, "/api/v2/silences", s, &answer)
	return answer.SilenceID, err
}

func silencePath(id string) string { return "/api/v2/silence/" + url.PathEscape(id) }

func listSilences(ctx context.Context, c *call) (int, bool) {
	state := c.choice("state", "", "active", "pending", "expired", "all")
	output := c.choice("output", "text", "json", "id")
	args, err := c.parse()
	if err != nil {
		return c.wrong(err)
	}
	matchers, err := readMatchers(args)
	if err != nil {
		return c.wrong(err)
	}
	server, err := c.client()
	if err != nil {
		return c.wrong(err)
	}
	list := []*apiSilence{}
	if err := server.Get(ctx, "/api/v2/silences", url.Values{"filter": texts(matchers)}, &list); err != nil {
		return c.fail(err)
	}
	list = slices.DeleteFunc(list, func(s *apiSilence) bool {
		return *state == "" && s.state() == "expired" || *state != "" && *state != "all" && s.state() != *state
	})
	switch *output {
	case "json":
		return c.json(list)
	case "id":
		for _, s := range list {
			c.line("%s", s.ID)
		}
		return 0, true
	}
	lines := [][]string{{"ID", "STATE", "TIME", "MATCHERS", "AUTHOR", "COMMENT"}}
	for _, s := range list {
		when := "ends in " + short(s.EndsAt.Sub(c.now))
		switch s.state() {
		case "pending":
			when = "starts in " + short(s.StartsAt.Sub(c.now))
		case "expired":
			when = "ended " + short(c.now.Sub(s.EndsAt)) + " ago"
		}
		lines = append(lines, []string{s.ID, s.state(), when, strings.Join(s.matcherTexts(), " "), s.CreatedBy, s.Comment})
	}
	return c.table(lines)
}

// silenceOptions are those that create or change a silence.
type silenceOptions struct {
	comment, author *string
	start, end      *time.Time
	lasts           time.Duration
}

func (c *call) silenceOptions() *silenceOptions {
	o := &silenceOptions{comment: c.flags.String("comment", "", ""), author: c.flags.String("author", "", ""), start: c.time("start"), end: c.time("end")}
	c.flags.Func("for", "", func(text string) (err error) {
		if o.lasts, err = document.ParseDuration(text); err != nil || o.lasts <= 0 {
			return errors.New("want a duration such as 2h or 1d")
		}
		return nil
	})
	return o
}

// check refuses what contradicts itself.
func (o *silenceOptions) check() error {
	if o.lasts > 0 && !o.end.IsZero() {
		return errors.New("--for and --end cannot be used together")
	}
	return nil
}

func addSilence(ctx context.Context, c *call) (int, bool) {
	o := c.silenceOptions()
	args, err := c.parse()
	if err == nil {
		err = o.check()
	}
	if err == nil && *o.comment == "" {
		err = errors.New("--comment is required: tell why the alerts are muted")
	}
	if err == nil && len(args) == 0 {
		err = errors.New("tell which alerts to mute, such as team=\"db\"")
	}
	if err != nil {
		return c.wrong(err)
	}
	matchers, err := readMatchers(args)
	if err != nil {
		return c.wrong(err)
	}
	server, err := c.client()
	if err != nil {
		return c.wrong(err)
	}
	s := apiSilence{StartsAt: *o.start, EndsAt: *o.end, CreatedBy: cmp.Or(*o.author, login()), Comment: *o.comment}
	s.setMatchers(matchers)
	if s.StartsAt.IsZero() {
		s.StartsAt = c.now
	}
	if s.EndsAt.IsZero() {
		s.EndsAt = s.StartsAt.Add(cmp.Or(o.lasts, defaultSilence))
	}
	id, err := post(ctx, server, s)
	if err != nil {
		return c.fail(err)
	}
	c.line("%s", id)
	return 0, true
}

// login returns the name of the person who runs the command.
func login() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "ba-tool"
}

func updateSilence(ctx context.Context, c *call) (int, bool) {
	o := c.silenceOptions()
	args, err := c.parse()
	if err == nil {
		err = o.check()
	}
	if err == nil && len(args) == 0 {
		err = errors.New("give the identifier of the silence")
	}
	if err != nil {
		return c.wrong(err)
	}
	matchers, err := readMatchers(args[1:])
	if err != nil {
		return c.wrong(err)
	}
	server, err := c.client()
	if err != nil {
		return c.wrong(err)
	}
	var s apiSilence
	if err := server.Get(ctx, silencePath(args[0]), nil, &s); err != nil {
		return c.fail(err)
	}
	if s.state() == "expired" {
		return c.fail(errors.New("this silence is over: create another one with add-silence"))
	}
	if c.set("comment") {
		s.Comment = *o.comment
	}
	if c.set("author") {
		s.CreatedBy = *o.author
	}
	if len(matchers) > 0 {
		s.setMatchers(matchers)
	}
	if c.set("start") {
		s.StartsAt = *o.start
	}
	if c.set("end") {
		s.EndsAt = *o.end
	}
	if o.lasts > 0 {
		from := c.now
		if s.StartsAt.After(from) {
			from = s.StartsAt
		}
		s.EndsAt = from.Add(o.lasts)
	}
	id, err := post(ctx, server, s)
	if err != nil {
		return c.fail(err)
	}
	// It is another one if the change would rewrite the past.
	c.line("%s", id)
	return 0, true
}

func endSilences(ctx context.Context, c *call) (int, bool) {
	args, err := c.parse()
	if err == nil && len(args) == 0 {
		err = errors.New("give the identifiers of the silences")
	}
	if err != nil {
		return c.wrong(err)
	}
	server, err := c.client()
	if err != nil {
		return c.wrong(err)
	}
	code := 0
	for _, id := range args {
		if err := server.Send(ctx, http.MethodDelete, silencePath(id), nil, nil); err != nil {
			code, _ = c.fail(fmt.Errorf("%s: %w", client.Clean(id), err))
			continue
		}
		c.line("ended: %s", id)
	}
	return code, true
}

func importSilences(ctx context.Context, c *call) (int, bool) {
	args, err := c.parse()
	if err == nil && len(args) != 1 {
		err = errors.New("give one file, or - for the standard input")
	}
	if err != nil {
		return c.wrong(err)
	}
	server, err := c.client()
	if err != nil {
		return c.wrong(err)
	}
	wanted, err := readSilences(args[0])
	if err != nil {
		return c.fail(err)
	}
	var present []*apiSilence
	if err := server.Get(ctx, "/api/v2/silences", nil, &present); err != nil {
		return c.fail(err)
	}
	// Group candidates by matchers. same still checks the full silence, including
	// millisecond tolerance and annotations. Keep both indexes current after a post.
	byID := make(map[string]*apiSilence, len(present))
	byMatchers := make(map[string][]*apiSilence, len(present))
	key := func(s *apiSilence) string { return strings.Join(s.matcherKey(), "\n") }
	add := func(s *apiSilence, k string) {
		if s.ID != "" {
			byID[s.ID] = s
		}
		byMatchers[k] = append(byMatchers[k], s)
	}
	for _, s := range present {
		if s.state() != "expired" {
			add(s, key(s))
		}
	}
	code, created, changed, there, over := 0, 0, 0, 0, 0
	for _, s := range wanted {
		if !s.EndsAt.After(c.now) {
			over++
			continue
		}
		k := key(s)
		if slices.ContainsFunc(byMatchers[k], func(p *apiSilence) bool { return s.same(p, c.now) }) {
			there++
			continue
		}
		// Another server, or this one if the silence ended, does not know its identifier.
		old := byID[s.ID]
		if old == nil {
			s.ID = ""
		}
		id, err := post(ctx, server, *s)
		if err != nil {
			code, _ = c.fail(fmt.Errorf("%s: %w", client.Clean(strings.Join(s.matcherTexts(), " ")), err))
			continue
		}
		s.ID = id
		if old == nil {
			created++
		} else {
			changed++
			delete(byID, old.ID)
			previous := key(old)
			byMatchers[previous] = slices.DeleteFunc(byMatchers[previous], func(p *apiSilence) bool { return p == old })
		}
		add(s, k)
	}
	c.line("%d created, %d changed, %d already there, %d over", created, changed, there, over)
	return code, true
}

func readSilences(name string) ([]*apiSilence, error) {
	var data []byte
	var err error
	if name == "-" {
		name = "standard input"
		data, err = io.ReadAll(os.Stdin)
	} else {
		data, err = os.ReadFile(name)
	}
	if err != nil {
		return nil, err
	}
	var list []*apiSilence
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("%s: want the output of \"ba-tool silences --output json\": %w", name, err)
	}
	if list == nil {
		return nil, fmt.Errorf("%s: want the output of \"ba-tool silences --output json\": expected an array", name)
	}
	for i, s := range list {
		if s == nil || len(s.Matchers) == 0 || s.EndsAt.IsZero() {
			return nil, fmt.Errorf("%s: the silence %d has no matchers or no end", name, i+1)
		}
	}
	return list, nil
}

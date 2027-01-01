package mcp

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/pattern"
)

const (
	// defaultLimit is how many items an assistant gets, unless it asks for another number.
	defaultLimit = 50
	maxLimit     = 200
	// maxSilence is long enough for an incident: a longer one deserves a person.
	maxSilence = 24 * time.Hour
)

// Limit reads how many items an assistant wants. Zero is the default.
func Limit(limit int) (int, error) {
	switch {
	case limit == 0:
		return defaultLimit, nil
	case limit < 0 || limit > maxLimit:
		return 0, fmt.Errorf("invalid limit, want a number from 1 to %d", maxLimit)
	}
	return limit, nil
}

// List is the start of a list, which tells how long it is.
type List[T any] struct {
	Total int `json:"total"`
	Items []T `json:"items"`
	// Problems tell what the list may lack, such as the alerts of a server that does not answer.
	Problems []string `json:"problems,omitempty"`
}

// NewList keeps the start of a list.
func NewList[T any](list []T, limit int, problems ...string) (any, error) {
	limit, err := Limit(limit)
	if err != nil {
		return nil, err
	}
	return List[T]{len(list), append([]T{}, list[:min(limit, len(list))]...), problems}, nil
}

// Query leaves out what is not given.
func Query(texts map[string]string, lists map[string][]string) url.Values {
	query := url.Values{}
	for name, text := range texts {
		if text != "" {
			query.Set(name, text)
		}
	}
	for name, list := range lists {
		query[name] = list
	}
	return query
}

// Filter reads matchers such as team="db".
func Filter(texts []string) (labels.Matchers, error) {
	var filter labels.Matchers
	budget := pattern.Budget{Filters: true}
	for _, text := range texts {
		matcher, err := alertmanager.ParseMatcher(text, &budget)
		if err != nil {
			return nil, fmt.Errorf("invalid matcher: %w", err)
		}
		filter = append(filter, matcher)
	}
	return filter, nil
}

// Matches tells whether labels match all the matchers.
func Matches(filter labels.Matchers, set map[string]string) bool {
	for _, m := range filter {
		if !m.Matches(set[m.Name]) {
			return false
		}
	}
	return true
}

// Silence has the arguments of a tool that creates one.
type Silence struct {
	Matchers []string `json:"matchers" jsonschema:"what the alerts must all match, such as alertname=\"DiskFull\" and host=\"db1\""`
	Minutes  int      `json:"minutes" jsonschema:"how long, from 1 to 1440"`
	Comment  string   `json:"comment" jsonschema:"why, for the team"`
}

// Read checks the silence, and returns its labels and its times. A mistake, or a text that fools the
// assistant, must not mute everything.
func (s Silence) Read() (list labels.Matchers, start, end time.Time, err error) {
	if list, err = Filter(s.Matchers); err != nil {
		return nil, start, end, err
	}
	exact := false
	for _, m := range list {
		exact = exact || m.Type == labels.MatchEqual && m.Value != ""
	}
	start = time.Now().UTC()
	end = start.Add(time.Duration(s.Minutes) * time.Minute)
	switch {
	case !exact:
		err = errors.New("at least one matcher must be an exact value, such as alertname=\"DiskFull\"")
	case s.Minutes < 1 || s.Minutes > int(maxSilence/time.Minute):
		err = errors.New("invalid minutes, want a number from 1 to 1440")
	case strings.TrimSpace(s.Comment) == "":
		err = errors.New("the comment is empty: tell why")
	}
	return list, start, end, err
}

type changes struct {
	User   string   `json:"user,omitempty" jsonschema:"only what this person did"`
	Words  []string `json:"words,omitempty" jsonschema:"texts that must all be in the change, such as a label or a comment"`
	From   string   `json:"from,omitempty" jsonschema:"only the changes at this time, or later"`
	To     string   `json:"to,omitempty" jsonschema:"only the changes before this time"`
	Limit  int      `json:"limit,omitempty" jsonschema:"number of changes, 50 by default and 200 at most"`
	Cursor string   `json:"cursor,omitempty" jsonschema:"the next of the previous answer, to continue it with the same arguments"`
}

// Changes is the tool that reads the audit log of a program, at an address of its API.
func Changes(path, example string) Tool {
	return Read("list_changes", "The audit log: which person changed what, and when, such as "+example+".", func(api *API, in changes) (any, error) {
		limit, err := Limit(in.Limit)
		if err != nil {
			return nil, err
		}
		var answer any
		err = api.Get(path, Query(map[string]string{"user": in.User, "from": in.From, "to": in.To, "cursor": in.Cursor, "limit": strconv.Itoa(limit)}, map[string][]string{"word": in.Words}), &answer)
		return answer, err
	})
}

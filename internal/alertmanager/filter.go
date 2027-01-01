package alertmanager

import (
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/pattern"
)

// Filter has the matchers of a request. It stops after a while: each label of thousands of alerts is
// compared with its regular expressions.
type Filter struct {
	Matchers labels.Matchers
	spent    time.Duration
}

const (
	maxFilterTime = 2 * time.Second
	maxMatchers   = 200
)

var errSlowFilter = errors.New("the filter takes too long, are its regular expressions too large?")

// ReadFilter reads matchers such as team="db".
func ReadFilter(texts []string) (*Filter, error) {
	if len(texts) > maxMatchers {
		return nil, fmt.Errorf("there are %d matchers, %d at most", len(texts), maxMatchers)
	}
	f := &Filter{}
	budget := pattern.Budget{Filters: true}
	for _, text := range texts {
		matcher, err := ParseMatcher(text, &budget)
		if err != nil {
			return nil, err
		}
		f.Matchers = append(f.Matchers, matcher)
	}
	return f, nil
}

// Matches tells whether labels match all the matchers. Once it takes too long, none do: see Err.
func (f *Filter) Matches(set model.LabelSet) bool {
	return f.matches(func(name string) string { return string(set[model.LabelName(name)]) })
}

// MatchesLabels is Matches for labels that are texts.
func (f *Filter) MatchesLabels(set map[string]string) bool {
	return f.matches(func(name string) string { return set[name] })
}

func (f *Filter) matches(value func(name string) string) bool {
	if len(f.Matchers) == 0 {
		return true
	}
	if f.Err() != nil {
		return false
	}
	start := time.Now()
	defer func() { f.spent += time.Since(start) }()
	for _, m := range f.Matchers {
		if !m.Matches(value(m.Name)) {
			return false
		}
	}
	return true
}

// Err tells that the filter took too long, so what matches is not known.
func (f *Filter) Err() error {
	if f.spent > maxFilterTime {
		return errSlowFilter
	}
	return nil
}

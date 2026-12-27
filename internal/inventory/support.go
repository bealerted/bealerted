package inventory

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	endOfLifeURL = "https://endoflife.date"
	// defaultSupportWarning is for the releases that are maintained long enough. The others are told
	// for the last quarter of their life.
	defaultSupportWarning = 90 * 24 * time.Hour
)

// States of the maintenance of a version, with Unknown.
const (
	Supported = "supported"
	Ending    = "ending"
	Ended     = "ended"
	// Undated is a version that is maintained, but nobody tells until when.
	Undated = "undated"
)

// Support tells where the end of the maintenance of the versions is.
type Support struct {
	// Product is the name in endoflife.date. It may be empty.
	Product string
	// Extended takes the end of the extended support, for those who have it.
	Extended bool
	// Dates are those of the configuration, by start of the version. They come before the others.
	Dates map[string]time.Time
	// WarnBefore is when the end is soon, or zero to depend on the life of the release.
	WarnBefore time.Duration
}

// VersionSupport is the maintenance of a version that runs.
type VersionSupport struct {
	Version string `json:"version"`
	State   string `json:"state"`
	// Release is the one of the version, such as 17 for 17.4. It is empty if it is not known.
	Release string `json:"release,omitempty"`
	// EndsAt is the first day without maintenance. It may be unknown, even once it has ended.
	EndsAt time.Time `json:"endsAt,omitzero"`
	// Link is the page about the product.
	Link string `json:"link,omitempty"`
	// Reason tells why the state is unknown.
	Reason string `json:"reason,omitempty"`
}

// product is what endoflife.date knows about one.
type product struct {
	link     string
	releases []release
}

// release has several versions, such as 17 or 13.4.
type release struct {
	name  string
	parts []string
	// variant is what follows the number, such as -lts: the version that runs does not tell it.
	variant string
	start   time.Time
	// security and extended are the ends.
	security, extended end
}

// end is when a maintenance stops. Without a date, over tells whether it already has.
type end struct {
	at   time.Time
	over bool
	// known is false if there is no such maintenance.
	known bool
}

var (
	releaseName = regexp.MustCompile(`^v?([0-9]+(?:\.[0-9]+)*)([-_ ].*)?$`)
	ownRelease  = regexp.MustCompile(`^v?[0-9]+(?:\.[0-9]+)*$`)
	productName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
)

func newRelease(name string) (release, bool) {
	found := releaseName.FindStringSubmatch(name)
	if found == nil {
		return release{}, false
	}
	r := release{name: name, variant: found[2]}
	for part := range strings.SplitSeq(found[1], ".") {
		r.parts = append(r.parts, plain(part))
	}
	return r, true
}

// releasesOf returns the releases of a version with the longest name: 8.4.9 is in 8.4, and not in 8. There
// may be several variants of the same one.
func releasesOf(all []release, version number) []release {
	var best []release
	for _, r := range all {
		if len(r.parts) > len(version.parts) || !slices.Equal(r.parts, version.parts[:len(r.parts)]) {
			continue
		}
		switch {
		case len(best) == 0 || len(r.parts) > len(best[0].parts):
			best = []release{r}
		case len(r.parts) == len(best[0].parts):
			best = append(best, r)
		}
	}
	return best
}

func (s *Support) own() []release {
	var all []release
	for _, name := range slices.Sorted(maps.Keys(s.Dates)) {
		if r, ok := newRelease(name); ok {
			r.security = end{at: s.Dates[name], known: true}
			all = append(all, r)
		}
	}
	return all
}

func (s *Support) end(r release) end {
	if s.Extended && r.extended.known {
		return r.extended
	}
	return r.security
}

// of tells about a version. The product is nil if it was never read.
func (s *Support) of(text string, p *product, now time.Time) VersionSupport {
	one := VersionSupport{Version: text, State: Unknown}
	version, ok := parse(text)
	switch {
	case !ok:
		one.Reason = "this is not a version"
		return one
	case len(version.before) > 0:
		one.Reason = "this version is not a final one"
		return one
	}
	found := releasesOf(s.own(), version)
	if len(found) == 0 {
		if s.Product != "" && p == nil {
			return one
		}
		if p != nil {
			found, one.Link = releasesOf(p.releases, version), p.link
		}
	}
	if len(found) == 0 {
		one.Reason = "no date for this version"
		return one
	}
	until := s.end(found[0])
	for _, other := range found[1:] {
		if s.end(other) != until {
			one.Reason = fmt.Sprintf("the date depends on the variant: %s or %s", found[0].name, other.name)
			return one
		}
	}
	one.Release, one.EndsAt = found[0].name, until.at
	before := s.WarnBefore
	if before == 0 {
		before = defaultSupportWarning
		if life := until.at.Sub(found[0].start); !found[0].start.IsZero() && life > 0 {
			before = min(before, life/4)
		}
	}
	switch {
	case !until.known:
		one.Release, one.Reason = "", "no date for this version"
	case until.at.IsZero() && until.over, !until.at.IsZero() && !now.Before(until.at):
		one.State = Ended
	case until.at.IsZero():
		one.State = Undated
	case !now.Add(before).Before(until.at):
		one.State = Ending
	default:
		one.State = Supported
	}
	return one
}

// supported adds the maintenance of the versions to a status.
func (e *entry) supported(one *Status, now time.Time) {
	s := e.service.Support
	if s == nil {
		return
	}
	if s.Product != "" {
		check := e.productRead
		one.SupportCheck = &check
	}
	one.Support = []VersionSupport{}
	for _, version := range e.running {
		one.Support = append(one.Support, s.of(version.Version, e.product, now))
	}
}

// outdated returns the versions whose maintenance has ended or ends soon, the first one first.
func (s *Status) outdated() []VersionSupport {
	var all []VersionSupport
	for _, one := range s.Support {
		if one.State == Ended || one.State == Ending {
			all = append(all, one)
		}
	}
	slices.SortStableFunc(all, func(a, b VersionSupport) int { // An unknown end is before all the others.
		return cmp.Or(cmp.Compare(a.State, b.State), a.EndsAt.Compare(b.EndsAt))
	})
	return all
}

// supportAlert returns the alert about the maintenance of a service, or nil if there is none. An
// alert about a version that no longer runs is over, even if nothing is known about the next one.
func (e *entry) supportAlert(s *Status, common map[string]string) (one *watch.Notice, known bool) {
	service := &e.service
	level := service.Levels[support]
	if service.Support == nil || level == "" {
		e.warned = nil
		return nil, true
	}
	all := s.outdated()
	if len(all) == 0 {
		if len(s.Support) == 0 || slices.ContainsFunc(s.Support, func(v VersionSupport) bool {
			_, isVersion := parse(v.Version)
			return v.State == Unknown && (!isVersion || v.Reason == "" || slices.Contains(e.warned, v.Version))
		}) {
			return nil, false
		}
		e.warned = nil
		return nil, true
	}
	e.warned = nil
	for _, v := range all {
		e.warned = append(e.warned, v.Version)
	}
	first := all[0]
	what := "is no longer maintained"
	switch {
	case first.State == Ending:
		what = "is maintained until " + first.EndsAt.Format(time.DateOnly)
	case !first.EndsAt.IsZero():
		what += " since " + first.EndsAt.Format(time.DateOnly)
	}
	text := "After its end, a version receives no correction, even for a vulnerability."
	if s.State == Update {
		text += " The latest version is " + s.Latest.Version + "."
	}
	if len(all) > 1 {
		text += " Also " + some(e.warned[1:]) + "."
	}
	return &watch.Notice{Labels: labels("ServiceSupportEnding", level, service, common), Link: cmp.Or(first.Link, service.Link), Annotations: map[string]string{
		"summary": fmt.Sprintf("%s: %s %s", s.Title, first.Version, what), "description": text,
	}}, true
}

// endOfLife reads the dates of the products. It never tells which version runs.
type endOfLife struct {
	client *httpclient.Client
	cache  *cache[*product]
}

type endOfLifeAnswer struct {
	Result struct {
		Links struct {
			HTML string `json:"html"`
		} `json:"links"`
		Releases []struct {
			Name        string `json:"name"`
			ReleaseDate string `json:"releaseDate"`
			IsEOL       *bool  `json:"isEol"`
			EOLFrom     string `json:"eolFrom"`
			IsEOES      *bool  `json:"isEoes"`
			EOESFrom    string `json:"eoesFrom"`
		} `json:"releases"`
	} `json:"result"`
}

func (o *endOfLife) read(ctx context.Context, name string) (*product, error) {
	return o.cache.get(name, func() (*product, error) {
		response, err := o.client.Do(ctx, httpclient.Request{
			Method: http.MethodGet, Path: "/api/v1/products/" + name, MaxResponse: maxAnswer,
			Headers: []document.Header{{Name: "Accept", Value: "application/json"}, {Name: "User-Agent", Value: "ba-inventory"}},
		})
		if err != nil {
			return nil, err
		}
		switch response.StatusCode {
		case http.StatusOK:
		case http.StatusNotFound:
			return nil, fmt.Errorf("endoflife.date does not know the product %s: the name may be wrong", name)
		default:
			return nil, fmt.Errorf("HTTP status %s", response.Status)
		}
		var answer endOfLifeAnswer
		if err := json.Unmarshal(response.Body, &answer); err != nil {
			return nil, errors.New("the answer is not the one of endoflife.date")
		}
		return answer.product()
	})
}

func (a *endOfLifeAnswer) product() (*product, error) {
	p := &product{}
	if link := a.Result.Links.HTML; strings.HasPrefix(link, "https://") {
		p.link = watch.OneLine(link)
	}
	for _, one := range a.Result.Releases {
		r, ok := newRelease(watch.OneLine(one.Name))
		if !ok { // The names of some products are not versions.
			continue
		}
		var errs [3]error
		if one.ReleaseDate != "" {
			r.start, errs[0] = time.Parse(time.DateOnly, one.ReleaseDate)
		}
		r.security, errs[1] = newEnd(one.IsEOL, one.EOLFrom)
		r.extended, errs[2] = newEnd(one.IsEOES, one.EOESFrom)
		if err := errors.Join(errs[:]...); err != nil {
			return nil, errors.New("endoflife.date has an invalid date")
		}
		p.releases = append(p.releases, r)
	}
	if len(p.releases) == 0 {
		return nil, errors.New("endoflife.date has no version with a number for this product")
	}
	return p, nil
}

func newEnd(over *bool, from string) (end, error) {
	e := end{known: over != nil || from != "", over: over != nil && *over}
	if from == "" {
		return e, nil
	}
	var err error
	// The date decides: the answer may be a day old.
	e.at, err = time.Parse(time.DateOnly, from)
	e.over = false
	return e, err
}

// supportWarning reads a section support. What is missing is what was before.
func (p *parser) supportWarning(n *yaml.Node, before document.Duration, others map[string]any) (document.Duration, map[string]*yaml.Node) {
	if document.IsNull(document.Resolve(n)) {
		return before, nil
	}
	fields := map[string]any{"warn_before": &before}
	maps.Copy(fields, others)
	found := p.Fields(n, "support", fields)
	if found["warn_before"] != nil && before <= 0 {
		p.Errorf(found["warn_before"], "warn_before must be positive")
	}
	return before, found
}

func (p *parser) support(n *yaml.Node) *Support {
	s := &Support{}
	var dates *yaml.Node
	before, found := p.supportWarning(n, p.supportBefore, map[string]any{"product": &s.Product, "extended": &s.Extended, "dates": &dates})
	s.WarnBefore = time.Duration(before)
	if document.Resolve(n).Kind != yaml.MappingNode {
		return s
	}
	switch {
	case found["product"] == nil && document.IsNull(document.Resolve(dates)):
		p.Errorf(n, "support needs product, dates or both")
	case found["product"] == nil && found["extended"] != nil:
		p.Errorf(found["extended"], "extended needs product")
	case found["product"] != nil && !productName.MatchString(s.Product):
		p.Errorf(found["product"], "invalid product, want the name in the address of its page, such as postgresql for https://endoflife.date/postgresql")
	}
	s.Dates = map[string]time.Time{}
	starts := map[string]string{}
	texts := p.Names(dates, "date", nil)
	for _, name := range slices.Sorted(maps.Keys(texts)) {
		at, err := time.Parse(time.DateOnly, texts[name])
		r, _ := newRelease(name)
		start := strings.Join(r.parts, ".")
		switch other, twice := starts[start]; {
		case !ownRelease.MatchString(name):
			p.Errorf(dates, "invalid version %q, want the start of a version, such as 4 or 4.2", name)
		case err != nil:
			p.Errorf(dates, "invalid date for %s, want the first day without maintenance, such as 2028-11-09", name)
		case twice:
			p.Errorf(dates, "%s and %s are the same version", other, name)
		}
		s.Dates[name], starts[start] = at, name
	}
	return s
}

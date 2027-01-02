package watch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"

	"github.com/bealerted/bealerted/internal/httpclient"
)

// maxRefresh is how long a change waits for the result of a new read.
const maxRefresh = 5 * time.Second

// Matcher is a condition on a label, in the format of Alertmanager.
type Matcher struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	IsRegex bool   `json:"isRegex"`
	// IsEqual is true if it is missing.
	IsEqual *bool `json:"isEqual,omitempty"`
}

// NewMatcher writes a matcher in this format.
func NewMatcher(m *labels.Matcher) Matcher {
	equal := m.Type == labels.MatchEqual || m.Type == labels.MatchRegexp
	return Matcher{m.Name, m.Value, m.Type == labels.MatchRegexp || m.Type == labels.MatchNotRegexp, &equal}
}

// Compile returns the matcher to use on labels.
func (m Matcher) Compile() (*labels.Matcher, error) {
	kind := labels.MatchEqual
	switch different := m.IsEqual != nil && !*m.IsEqual; {
	case m.IsRegex && different:
		kind = labels.MatchNotRegexp
	case m.IsRegex:
		kind = labels.MatchRegexp
	case different:
		kind = labels.MatchNotEqual
	}
	return labels.NewMatcher(kind, m.Name, m.Value)
}

// MatchersText writes matchers for people, such as {alertname="A"}.
func MatchersText(matchers []Matcher) string {
	texts := make([]string, len(matchers))
	for i, m := range matchers {
		if one, err := m.Compile(); err == nil {
			texts[i] = one.String()
		} else {
			texts[i] = OneLine(m.Name + " " + m.Value)
		}
	}
	return "{" + strings.Join(texts, ", ") + "}"
}

// ServerSilence is a silence in the format of Alertmanager.
type ServerSilence struct {
	ID          string            `json:"id,omitempty"`
	Matchers    []Matcher         `json:"matchers"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt"`
	CreatedBy   string            `json:"createdBy"`
	Comment     string            `json:"comment"`
	Annotations map[string]string `json:"annotations,omitempty"`
	// UpdatedAt is the last change, given by the server.
	UpdatedAt time.Time `json:"updatedAt,omitzero"`
	Status    struct {
		State string `json:"state"`
	} `json:"status,omitzero"`
}

// Target is a silence of a server. To create one, it has no identifier.
type Target struct {
	Server string `json:"server"`
	ID     string `json:"id"`
}

// MergedSilence is a silence of one or several servers.
type MergedSilence struct {
	Matchers  []Matcher `json:"matchers"`
	StartsAt  time.Time `json:"startsAt"`
	EndsAt    time.Time `json:"endsAt"`
	CreatedBy string    `json:"createdBy"`
	Comment   string    `json:"comment"`
	// State is active or pending.
	State string `json:"state"`
	// Annotations are those of the bealerted that have some.
	Annotations map[string]string `json:"annotations,omitempty"`
	Targets     []Target          `json:"targets"`
}

func (one *ServerSilence) mergeKey() string {
	matchers := make([]string, len(one.Matchers))
	for i, m := range one.Matchers {
		matchers[i] = fmt.Sprintf("%q %q %t %t", m.Name, m.Value, m.IsRegex, m.IsEqual == nil || *m.IsEqual)
	}
	slices.Sort(matchers)
	// An Alertmanager only keeps the milliseconds.
	key := fmt.Sprintf("%q %d %q %q %q %q", matchers, one.EndsAt.UnixMilli(), one.CreatedBy, one.Comment, one.Status.State, one.Annotations)
	// A pending start is scheduled, not the time the server received the silence.
	if one.Status.State == "pending" {
		key += fmt.Sprintf(" %d", one.StartsAt.UnixMilli())
	}
	return key
}

// mergeSilences gathers the silences that differ only by their server. Each server has its own
// start, as it replaces one in the past.
func mergeSilences(sources []*Source) []*MergedSilence {
	found := map[string]*MergedSilence{}
	list := []*MergedSilence{}
	for _, s := range sources {
		for i, one := range s.result.silences {
			var key string
			if s.result.silenceKeys != nil {
				key = s.result.silenceKeys[i]
			} else {
				key = one.mergeKey()
			}
			merged := found[key]
			if merged == nil {
				merged = &MergedSilence{
					Matchers: one.Matchers, StartsAt: one.StartsAt, EndsAt: one.EndsAt, CreatedBy: one.CreatedBy, Comment: one.Comment,
					State: one.Status.State, Annotations: one.Annotations,
				}
				found[key] = merged
				list = append(list, merged)
			}
			if one.StartsAt.Before(merged.StartsAt) {
				merged.StartsAt = one.StartsAt
			}
			merged.Targets = append(merged.Targets, Target{s.server.Name, one.ID})
		}
	}
	slices.SortStableFunc(list, func(a, b *MergedSilence) int {
		return cmp.Or(a.EndsAt.Compare(b.EndsAt), strings.Compare(a.Targets[0].ID, b.Targets[0].ID))
	})
	return list
}

// Send does a request that changes something. It only tries another instance of a cluster if
// the first one could not receive it: the same silence must not be created twice.
func (s *Source) Send(ctx context.Context, request httpclient.Request, answer any) (err error) {
	used := int(s.used.Load())
	for i := range s.clients {
		err = do(ctx, s.clients[(used+i)%len(s.clients)], request, answer)
		if dial := (*net.OpError)(nil); !errors.As(err, &dial) || dial.Op != "dial" {
			break
		}
	}
	if err == nil || errors.Is(err, ErrNotFound) {
		return err
	}
	text := errors.New(OneLine(err.Error()))
	if errors.As(err, new(*lost)) {
		return &lost{text}
	}
	return text
}

// SendAlerts gives alerts, in the format of the API, to all the instances: they do not share them.
// It works if one instance has them.
func (s *Source) SendAlerts(ctx context.Context, body []byte) error {
	errs := make([]error, len(s.clients))
	var wg sync.WaitGroup
	for i, client := range s.clients {
		wg.Go(func() {
			errs[i] = do(ctx, client, httpclient.Request{Method: http.MethodPost, Path: "/api/v2/alerts", ContentType: "application/json", Body: body}, nil)
		})
	}
	wg.Wait()
	if slices.Contains(errs, nil) {
		return nil
	}
	if err := errs[0]; errors.Is(err, ErrNotFound) {
		return err
	}
	return errors.New(OneLine(errs[0].Error()))
}

// Get reads an address of the API, like the alerts.
func (s *Source) Get(ctx context.Context, path string, answer any) (err error) {
	used := int(s.used.Load())
	for i := range s.clients {
		if err = get(ctx, s.clients[(used+i)%len(s.clients)], path, nil, answer); err == nil || errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return errors.New(OneLine(err.Error()))
}

// lost is the error of a request that the server may have received.
type lost struct{ error }

func (l *lost) Unwrap() error { return l.error }

// Lost tells whether nobody knows if the server did what Send asked.
func Lost(err error) bool { return errors.As(err, new(*lost)) }

// Refresh reads a server again, and returns once the page has the result.
func (s *Source) Refresh(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, maxRefresh)
	defer cancel()
	done := make(chan struct{})
	select {
	case s.wake <- done:
		select {
		case <-done:
		case <-ctx.Done():
		}
	case <-ctx.Done():
	}
}

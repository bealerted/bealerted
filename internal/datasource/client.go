package datasource

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/query"
)

// maxResponse limits the memory used by an answer.
const maxResponse = 256 << 20

// Client queries a data source. It can be used concurrently.
type Client struct {
	config  Config
	servers *servers
}

// New returns a client for a data source. It fails if the certificates cannot be
// read. With a discovery, Run must be called too.
func New(config Config, log *slog.Logger) (*Client, error) {
	s, err := newServers(config, log)
	if err != nil {
		return nil, fmt.Errorf("data source %q: %w", config.Name, err)
	}
	return &Client{config: config, servers: s}, nil
}

// Name returns the name of the data source.
func (c *Client) Name() string { return c.config.Name }

// Query evaluates an expression. An error means that the result is unknown, not
// that it is empty.
func (c *Client) Query(ctx context.Context, q Query) (Result, error) {
	result, err := c.query(ctx, q)
	if err != nil {
		return Result{}, fmt.Errorf("data source %q: %w", c.config.Name, err)
	}
	return result, nil
}

func (c *Client) query(ctx context.Context, q Query) (Result, error) {
	path, form, err := c.form(q)
	if err != nil {
		return Result{}, err
	}
	answer, err := c.post(ctx, path, form, q)
	if err != nil {
		return Result{}, err
	}
	return c.parse(answer)
}

// post sends a query and returns the body of the answer.
func (c *Client) post(ctx context.Context, path string, form url.Values, q Query) ([]byte, error) {
	answer, err := c.servers.post(ctx, httpclient.Request{
		Path:        path,
		ContentType: "application/x-www-form-urlencoded",
		Body:        []byte(form.Encode()),
		Headers:     q.Headers,
		MaxResponse: cmp.Or(q.MaxResponse, maxResponse),
	})
	if err != nil {
		return nil, err
	}
	if answer.StatusCode != http.StatusOK {
		var parsed response
		if json.Unmarshal(answer.Body, &parsed) == nil && parsed.Error != "" {
			return nil, fmt.Errorf("HTTP status %s: %s", answer.Status, parsed.Error)
		}
		return nil, answer.Error()
	}
	return answer.Body, nil
}

// victoriaStep is how far VictoriaMetrics looks back for the last sample of a series, and the
// window of functions without one. It is the default of vmalert. With the interval of the
// group, an alert would end between two samples when they are less frequent than evaluations.
const victoriaStep = "5m"

// form returns the path and the parameters of a query.
func (c *Client) form(q Query) (string, url.Values, error) {
	form := url.Values{}
	maps.Copy(form, q.Params)
	form.Set("query", q.Expr)
	form.Set("time", timestamp(q.Time))
	path := "/api/v1/query"
	switch c.config.Type {
	case VictoriaMetrics:
		if !form.Has("step") {
			form.Set("step", victoriaStep)
		}
	case Loki:
		path = "/loki/api/v1/query"
	case VictoriaLogs:
		path = "/select/logsql/stats_query"
		filtered, err := query.HasTimeFilter(q.Expr)
		if err != nil {
			return "", nil, err
		}
		if !filtered {
			// Without a range, the query would read all the logs.
			if q.Interval <= 0 {
				return "", nil, errors.New("the query has no time filter and no evaluation interval")
			}
			form.Set("start", timestamp(q.Time.Add(-q.Interval)))
			form.Set("end", timestamp(q.Time))
		}
	}
	return path, form, nil
}

func timestamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

type response struct {
	Status    string   `json:"status"`
	Error     string   `json:"error"`
	Warnings  []string `json:"warnings"`
	IsPartial bool     `json:"isPartial"`
	Data      struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
	} `json:"data"`
}

func decode(body []byte) (response, error) {
	var parsed response
	if err := json.Unmarshal(body, &parsed); err != nil {
		return parsed, fmt.Errorf("invalid response: %w", err)
	}
	if parsed.Status != "success" {
		return parsed, fmt.Errorf("the query failed: status %q: %s", parsed.Status, parsed.Error)
	}
	return parsed, nil
}

// omitted is what Prometheus writes instead of the last remarks about a query.
var omitted = regexp.MustCompile(`^\d+ more (warning|info) annotations omitted$`)

// partial tells whether some data is missing from an answer. Loki only tells it in a warning, and so do Thanos,
// when one of its stores does not answer, and Prometheus, for a remote storage. The other warnings of these two
// are remarks about the query itself, which come with each answer.
func (c *Client) partial(answer response) bool {
	switch c.config.Type {
	case Loki:
		return slices.ContainsFunc(answer.Warnings, func(text string) bool { return strings.Contains(strings.ToLower(text), "partial") })
	case Prometheus:
		return answer.IsPartial || slices.ContainsFunc(answer.Warnings, func(text string) bool {
			return !strings.HasPrefix(text, "PromQL warning") && !strings.HasPrefix(text, "PromQL info") && !omitted.MatchString(text)
		})
	}
	return answer.IsPartial
}

func (c *Client) parse(body []byte) (Result, error) {
	parsed, err := decode(body)
	if err != nil {
		return Result{}, err
	}
	result := Result{Partial: c.partial(parsed), Warnings: parsed.Warnings}
	switch parsed.Data.ResultType {
	case "scalar":
		var v value
		if err := json.Unmarshal(parsed.Data.Result, &v); err != nil {
			return Result{}, fmt.Errorf("invalid response: %w", err)
		}
		result.Samples = []Sample{{Labels: map[string]string{}, Value: float64(v)}}
	case "vector":
		var series []struct {
			Metric map[string]string `json:"metric"`
			Value  *value            `json:"value"`
		}
		if err := json.Unmarshal(parsed.Data.Result, &series); err != nil {
			return Result{}, fmt.Errorf("invalid response: %w", err)
		}
		for _, s := range series {
			if s.Value == nil {
				return Result{}, HistogramError(s.Metric)
			}
			if s.Metric == nil {
				s.Metric = map[string]string{}
			}
			if name, ok := s.Metric["__name__"]; ok && c.config.Type == VictoriaLogs {
				// The name of the stats function: a query may have several, which
				// must remain distinct. Same label as vmalert.
				delete(s.Metric, "__name__")
				s.Metric["stats_result"] = name
			}
			result.Samples = append(result.Samples, Sample{Labels: s.Metric, Value: float64(*s.Value)})
		}
	default:
		return Result{}, fmt.Errorf("unexpected result type %q, want an instant vector or a scalar", parsed.Data.ResultType)
	}
	return result, nil
}

// HistogramError tells that the result of a rule is a native histogram.
func HistogramError(series map[string]string) error {
	return fmt.Errorf("the series %v has no value: native histograms are not supported, use a function such as histogram_quantile", series)
}

// value is a [timestamp, "value"] pair.
type value float64

// point is a value with its timestamp.
type point struct {
	at    time.Time
	value value
}

func (p *point) UnmarshalJSON(data []byte) error {
	var pair []json.RawMessage
	if err := json.Unmarshal(data, &pair); err != nil {
		return err
	}
	if len(pair) != 2 {
		return fmt.Errorf("a value must be a pair, got %s", data)
	}
	var seconds float64
	if err := json.Unmarshal(pair[0], &seconds); err != nil {
		return err
	}
	p.at = time.UnixMilli(int64(math.Round(seconds * 1000)))
	return p.value.UnmarshalJSON(data)
}

func (v *value) UnmarshalJSON(data []byte) error {
	var pair []any
	if err := json.Unmarshal(data, &pair); err != nil {
		return err
	}
	if len(pair) != 2 {
		return fmt.Errorf("a value must be a pair, got %s", data)
	}
	text, ok := pair[1].(string)
	if !ok {
		return fmt.Errorf("a value must be a string, got %s", data)
	}
	number, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return err
	}
	*v = value(number)
	return nil
}

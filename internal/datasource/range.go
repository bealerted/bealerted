package datasource

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// simultaneous is the number of queries sent together by queryEach.
const simultaneous = 4

// QueryRange evaluates an expression at count times: the time of the query, then one at
// each step. It returns the result of each time. As for Query, an error means that
// they are unknown.
func (c *Client) QueryRange(ctx context.Context, q Query, count int) ([]Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("data source %q: %w", c.config.Name, err)
	}
	q.Step = cmp.Or(q.Step, q.Interval)
	read := c.queryEach
	if c.config.Type == Prometheus {
		read = c.queryRange
	}
	results, err := read(ctx, q, count)
	if err != nil {
		return nil, fmt.Errorf("data source %q: %w", c.config.Name, err)
	}
	return results, nil
}

func (c *Client) queryRange(ctx context.Context, q Query, count int) ([]Result, error) {
	form := url.Values{}
	maps.Copy(form, q.Params)
	form.Set("query", q.Expr)
	form.Set("start", timestamp(q.Time))
	form.Set("end", timestamp(q.Time.Add(time.Duration(count-1)*q.Step)))
	form.Set("step", strconv.FormatFloat(q.Step.Seconds(), 'f', -1, 64))
	body, err := c.post(ctx, "/api/v1/query_range", form, q)
	if err != nil {
		return nil, err
	}
	parsed, err := decode(body)
	if err != nil {
		return nil, err
	}
	if parsed.Data.ResultType != "matrix" {
		return nil, fmt.Errorf("unexpected result type %q, want a matrix", parsed.Data.ResultType)
	}
	var series []struct {
		Metric     map[string]string `json:"metric"`
		Values     []point           `json:"values"`
		Histograms json.RawMessage   `json:"histograms"`
	}
	if err := json.Unmarshal(parsed.Data.Result, &series); err != nil {
		return nil, fmt.Errorf("invalid response: %w", err)
	}
	results, partial := make([]Result, count), c.partial(parsed)
	for i := range results {
		results[i].Partial = partial
	}
	results[0].Warnings = parsed.Warnings
	for _, s := range series {
		if s.Histograms != nil {
			return nil, HistogramError(s.Metric)
		}
		for _, p := range s.Values {
			since := p.at.Sub(q.Time)
			i := int(since / q.Step)
			if since < 0 || since%q.Step != 0 || i >= count {
				return nil, fmt.Errorf("the server gives a value at %s, which was not asked", timestamp(p.at))
			}
			// Each one is changed separately.
			labels := maps.Clone(s.Metric)
			if labels == nil {
				labels = map[string]string{}
			}
			results[i].Samples = append(results[i].Samples, Sample{Labels: labels, Value: float64(p.value)})
		}
	}
	return results, nil
}

// queryEach sends a query for each time. The range queries of VictoriaMetrics and VictoriaLogs
// do not give the same results. Those of VictoriaMetrics look for the previous samples as far
// as it guesses from their interval. Those of VictoriaLogs refuse time filters, and have
// nothing for the intervals without logs. Loki may move the times to multiples of the step.
func (c *Client) queryEach(ctx context.Context, q Query, count int) ([]Result, error) {
	if c.config.Type == VictoriaMetrics {
		// Otherwise it may move the time, and its cache may miss the series that were just
		// written.
		q.Params = maps.Clone(q.Params)
		if q.Params == nil {
			q.Params = url.Values{}
		}
		q.Params.Set("nocache", "1")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results, errs := make([]Result, count), make([]error, count)
	slots := make(chan struct{}, simultaneous)
	var wg sync.WaitGroup
	for i := range count {
		// A failed query cancels the rest of the range.
		if ctx.Err() != nil {
			break
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return
			}
			at := q
			at.Time = q.Time.Add(time.Duration(i) * q.Step)
			if results[i], errs[i] = c.query(ctx, at); errs[i] != nil {
				cancel()
			}
		})
	}
	wg.Wait()
	// The first failure cancels the other queries: it is the useful one.
	var failure error
	for _, err := range errs {
		if err != nil && (failure == nil || errors.Is(failure, context.Canceled)) {
			failure = err
		}
	}
	if failure == nil {
		failure = ctx.Err()
	}
	return results, failure
}

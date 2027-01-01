package template

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	texttemplate "text/template"
	"time"

	common "github.com/prometheus/common/helpers/templates"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
)

// functions returns the functions of Prometheus and vmalert. Where they differ,
// it follows Prometheus. Those that depend on the evaluation read it in the runner at each call.
func functions(run *runner) texttemplate.FuncMap {
	return texttemplate.FuncMap{
		// Queries
		"query": func(expr string) ([]datasource.Sample, error) {
			if run.env.Query == nil {
				return nil, &QueryError{errors.New("queries are not available")}
			}
			if err := run.spend(queryWork + len(expr)); err != nil {
				return nil, err
			}
			start := time.Now()
			samples, err := run.env.Query(run.ctx, expr)
			run.queries += time.Since(start)
			if err != nil {
				return nil, &QueryError{err}
			}
			return samples, nil
		},
		"first": func(samples []datasource.Sample) (datasource.Sample, error) {
			if len(samples) == 0 {
				return datasource.Sample{}, errors.New("the query has no result")
			}
			return samples[0], nil
		},
		"label": func(name string, s datasource.Sample) string { return s.Labels[name] },
		"value": func(s datasource.Sample) float64 { return s.Value },
		"strvalue": func(s datasource.Sample) string {
			return cmp.Or(s.Labels["__value__"], s.Labels["__name__"])
		},
		"sortByLabel": func(name string, samples []datasource.Sample) ([]datasource.Sample, error) {
			if err := run.spend(nodeWork * len(samples)); err != nil {
				return nil, err
			}
			// The result may be shared with other templates.
			samples = slices.Clone(samples)
			slices.SortStableFunc(samples, func(a, b datasource.Sample) int {
				return cmp.Compare(a.Labels[name], b.Labels[name])
			})
			return samples, nil
		},

		// Numbers
		"humanize": func(v any) (string, error) {
			return humanize(v, 1000, []string{"k", "M", "G", "T", "P", "E", "Z", "Y"}, []string{"m", "u", "n", "p", "f", "a", "z", "y"})
		},
		"humanize1024": func(v any) (string, error) {
			return humanize(v, 1024, []string{"ki", "Mi", "Gi", "Ti", "Pi", "Ei", "Zi", "Yi"}, nil)
		},
		"humanizePercentage": func(v any) (string, error) {
			f, err := common.ConvertToFloat(v)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("%.4g%%", f*100), nil
		},

		// Times and durations
		"now":               func() float64 { return float64(run.env.Now.UnixMilli()) / 1000 },
		"humanizeDuration":  common.HumanizeDuration,
		"humanizeTimestamp": common.HumanizeTimestamp,
		"toTime":            toTime,
		"formatTime": func(layout string, v any) (string, error) {
			t, err := toTime(v)
			if err != nil {
				return "", err
			}
			return run.written(t.Format(layout))
		},
		"toDuration": func(v any) (time.Duration, error) {
			f, err := common.ConvertToFloat(v)
			if err != nil {
				return 0, err
			}
			f *= float64(time.Second)
			if math.IsNaN(f) || math.Abs(f) >= math.MaxInt64 {
				return 0, fmt.Errorf("%v cannot be converted to a duration", v)
			}
			return time.Duration(f), nil
		},
		"parseDuration": func(text string) (float64, error) {
			d, err := run.duration(text)
			return d.Seconds(), err
		},
		"parseDurationTime": run.duration,

		// Text
		"title":   run.text(func(text string) string { return cases.Title(language.AmericanEnglish, cases.NoLower).String(text) }),
		"print":   run.join(fmt.Sprint),
		"println": run.join(fmt.Sprintln),
		"printf":  run.printf,
		"toUpper": run.text(strings.ToUpper),
		"toLower": run.text(strings.ToLower),
		"match": func(expr, text string) (bool, error) {
			re, err := run.expression(expr, text)
			if err != nil {
				return false, err
			}
			return re.MatchString(text), nil
		},
		"reReplaceAll": run.replace,
		"stripPort": run.text(func(address string) string {
			if host, _, err := net.SplitHostPort(address); err == nil {
				return host
			}
			return address
		}),
		"stripDomain": run.text(stripDomain),

		// Escaping
		"safeHtml":       func(text string) string { return text },
		"htmlEscape":     run.text(html.EscapeString),
		"html":           run.join(texttemplate.HTMLEscaper),
		"js":             run.join(texttemplate.JSEscaper),
		"urlquery":       run.join(texttemplate.URLQueryEscaper),
		"jsonEscape":     run.text(jsonEscape),
		"quotesEscape":   run.text(func(text string) string { quoted := jsonEscape(text); return quoted[1 : len(quoted)-1] }),
		"crlfEscape":     run.text(strings.NewReplacer("\n", `\n`, "\r", `\r`).Replace),
		"pathEscape":     run.text(url.PathEscape),
		"queryEscape":    run.text(url.QueryEscape),
		"urlQueryEscape": run.text(url.QueryEscape),

		// Links
		"externalURL": func() string { return run.env.External.URL },
		"pathPrefix":  func() string { return run.env.External.Path },
		"graphLink":   run.text(func(expr string) string { return "/graph?g0.expr=" + url.QueryEscape(expr) + "&g0.tab=0" }),
		"tableLink":   run.text(func(expr string) string { return "/graph?g0.expr=" + url.QueryEscape(expr) + "&g0.tab=1" }),

		// Several arguments for a nested template
		"args": func(args ...any) (map[string]any, error) {
			// They may be inside each other.
			if size := sizeOf(args); size > maxText {
				return nil, errLong
			} else if len(args) > maxArgs {
				return nil, &limitError{fmt.Sprintf("args has too many arguments, %d at most", maxArgs)}
			} else if err := run.spend(size); err != nil {
				return nil, err
			} else {
				run.longest = max(run.longest, size)
			}
			named := make(map[string]any, len(args))
			for i, arg := range args {
				named[fmt.Sprintf("arg%d", i)] = arg
			}
			return named, nil
		},
	}
}

func (run *runner) duration(text string) (time.Duration, error) {
	if err := run.spend(20 * len(text)); err != nil {
		return 0, err
	}
	return document.ParseDuration(text)
}

// humanize divides large values by the base until a prefix fits, and multiplies
// small ones if there are prefixes for them.
func humanize(value any, base float64, large, small []string) (string, error) {
	v, err := common.ConvertToFloat(value)
	if err != nil {
		return "", err
	}
	prefix := ""
	if v != 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
		if math.Abs(v) >= 1 {
			for _, p := range large {
				if math.Abs(v) < base {
					break
				}
				prefix, v = p, v/base
			}
		} else {
			for _, p := range small {
				if math.Abs(v) >= 1 {
					break
				}
				prefix, v = p, v*base
			}
		}
	}
	return fmt.Sprintf("%.4g%s", v, prefix), nil
}

func toTime(v any) (time.Time, error) {
	f, err := common.ConvertToFloat(v)
	if err != nil {
		return time.Time{}, err
	}
	t, err := common.FloatToTime(f)
	if err != nil {
		return time.Time{}, err
	}
	return *t, nil
}

func stripDomain(address string) string {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return address
	}
	host, _, _ = strings.Cut(host, ".")
	if port != "" {
		return net.JoinHostPort(host, port)
	}
	return host
}

func jsonEscape(text string) string {
	quoted, _ := json.Marshal(text) // A string is always valid.
	return string(quoted)
}

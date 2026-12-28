package tool

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/client"
	"github.com/bealerted/bealerted/internal/document"
)

const (
	// historyPage is how many alerts of the history are asked for together.
	historyPage = "500"
	// defaultPast is how far the history goes without any option.
	defaultPast = 24 * time.Hour
)

// pastAlert is an alert of the history, as the API gives it.
type pastAlert struct {
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	State        string            `json:"state"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt,omitzero"`
	GeneratorURL string            `json:"generatorURL"`
	Receivers    []string          `json:"receivers"`
}

func (a *pastAlert) duration(now time.Time) time.Duration {
	if a.EndsAt.IsZero() {
		return max(now.Sub(a.StartsAt), 0)
	}
	return a.EndsAt.Sub(a.StartsAt)
}

// searchHistory shows the alerts of the past, or writes them for another program.
func searchHistory(ctx context.Context, c *call) (int, bool) {
	from, to := c.time("from"), c.time("to")
	last := c.duration("last")
	state := c.choice("state", "", "firing", "resolved")
	receiver := c.flags.String("receiver", "", "")
	output := c.choice("output", "text", "json", "csv")
	columns := c.flags.String("columns", "", "")
	args, err := c.parse()
	if err != nil {
		return c.wrong(err)
	}
	matchers, err := readMatchers(args)
	if err != nil {
		return c.wrong(err)
	}
	switch {
	case *last > 0 && !from.IsZero():
		return c.wrong(errors.New("use --last or --from, not both"))
	case c.set("columns") && *output != "csv":
		return c.wrong(errors.New("--columns is only for --output csv"))
	case from.IsZero():
		end := *to
		if end.IsZero() {
			end = c.now
		}
		*from = end.Add(-cmp.Or(*last, defaultPast))
	}
	if !to.IsZero() && to.Before(*from) {
		return c.wrong(errors.New("--to is before --from"))
	}
	var names []string
	if *columns != "" {
		names = strings.Split(*columns, ",")
		if slices.Contains(names, "") {
			return c.wrong(errors.New("--columns wants names of labels, such as team,severity"))
		}
	}
	server, err := c.client()
	if err != nil {
		return c.wrong(err)
	}

	query := url.Values{"filter": texts(matchers), "from": {from.UTC().Format(time.RFC3339Nano)}}
	if !to.IsZero() {
		query.Set("to", to.UTC().Format(time.RFC3339Nano))
	}
	if *state != "" {
		query.Set("state", *state)
	}
	var write pastWriter
	switch *output {
	case "csv":
		write = &pastCSV{now: c.now, columns: names}
	case "json":
		write = &pastJSON{}
	default:
		write = &pastTable{call: c}
	}
	oldest, err := c.export(write, func(use func(a *pastAlert) error) (time.Time, error) {
		return readHistory(ctx, server, query, func(a *pastAlert) error {
			// The server has no such filter, and an old one would not say so.
			if *receiver != "" && !slices.Contains(a.Receivers, *receiver) {
				return nil
			}
			return use(a)
		})
	})
	if err != nil {
		return c.fail(err)
	}
	if (*last > 0 || c.set("from")) && oldest.After(*from) {
		_, _ = fmt.Fprintf(c.stderr, "warning: the history of this server starts at %s, after the start of the period\n", oldest.UTC().Format(time.RFC3339))
	}
	return 0, true
}

// readHistory gives all the alerts of a search, page by page, and the beginning of the history.
// An error means that some may be missing.
func readHistory(ctx context.Context, server *client.Client, query url.Values, use func(a *pastAlert) error) (time.Time, error) {
	query.Set("limit", historyPage)
	type occurrence struct {
		id    model.Fingerprint
		start int64
	}
	// An alert that ends while the pages are read is there twice.
	firing := map[occurrence]bool{}
	var oldest time.Time
	for {
		var page struct {
			Alerts []*pastAlert `json:"alerts"`
			Next   string       `json:"next"`
			Oldest time.Time    `json:"oldest"`
		}
		if err := server.Get(ctx, "/api/bealerted/v1/history", query, &page); err != nil {
			return oldest, needs(err, "0.15.0")
		}
		// The positions of the pages are only valid in the same history.
		if !oldest.IsZero() && !page.Oldest.Equal(oldest) {
			return oldest, errors.New("the history changed while it was read, so some alerts may be missing: the server restarted, removed its oldest alerts, or is not always the same one behind this address. Try again")
		}
		oldest = page.Oldest
		for _, a := range page.Alerts {
			if a == nil {
				return oldest, errors.New("the server gives an alert without any content")
			}
			set := make(model.LabelSet, len(a.Labels))
			for name, value := range a.Labels {
				set[model.LabelName(name)] = model.LabelValue(value)
			}
			one := occurrence{set.Fingerprint(), a.StartsAt.UnixNano()}
			if firing[one] {
				continue
			}
			if a.EndsAt.IsZero() {
				firing[one] = true
			}
			if err := use(a); err != nil {
				return oldest, err
			}
		}
		if page.Next == "" {
			return oldest, nil
		}
		if page.Next == query.Get("cursor") {
			return oldest, errors.New("the server gives the same page of the history again")
		}
		query.Set("cursor", page.Next)
	}
}

// pastWriter writes the alerts of the history in a format.
type pastWriter interface {
	start(w io.Writer) error
	add(a *pastAlert) error
	end() error
}

// export shows nothing if the reading fails, so that nobody uses a part as if it was the whole.
// A long history waits in a file, not in memory.
func (c *call) export(write pastWriter, read func(use func(a *pastAlert) error) (time.Time, error)) (oldest time.Time, err error) {
	file, err := os.CreateTemp("", "ba-tool-history-*")
	if err != nil {
		return oldest, err
	}
	// Without its name, the file disappears even if this program is killed. Windows refuses that.
	_ = os.Remove(file.Name())
	defer func() {
		_ = file.Close()
		_ = os.Remove(file.Name())
	}()
	if err := write.start(file); err != nil {
		return oldest, err
	}
	if oldest, err = read(write.add); err != nil {
		return oldest, err
	}
	if err := write.end(); err != nil {
		return oldest, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return oldest, err
	}
	if _, err := io.Copy(c.stdout, file); err != nil {
		return oldest, fmt.Errorf("the output is not complete: %w", err)
	}
	return oldest, nil
}

type pastJSON struct {
	w       *bufio.Writer
	row     bytes.Buffer
	encoder *json.Encoder
	count   int
}

func (p *pastJSON) start(w io.Writer) error {
	p.w = bufio.NewWriter(w)
	p.encoder = json.NewEncoder(&p.row)
	p.encoder.SetEscapeHTML(false)
	p.encoder.SetIndent("  ", "  ")
	return p.w.WriteByte('[')
}

func (p *pastJSON) add(a *pastAlert) error {
	if a.Receivers == nil {
		a.Receivers = []string{}
	}
	p.row.Reset()
	if p.count > 0 {
		p.row.WriteByte(',')
	}
	p.row.WriteString("\n  ")
	if err := p.encoder.Encode(a); err != nil {
		return err
	}
	p.count++
	// Encode ends with a newline. The comma follows the closing brace.
	_, err := p.w.Write(bytes.TrimSuffix(p.row.Bytes(), []byte("\n")))
	return err
}

func (p *pastJSON) end() error {
	text := "]\n"
	if p.count > 0 {
		text = "\n]\n"
	}
	if _, err := p.w.WriteString(text); err != nil {
		return err
	}
	return p.w.Flush()
}

// plainJSON writes a value on one line without changing characters such as <.
func plainJSON(value any) (string, error) {
	var text strings.Builder
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(value)
	return strings.TrimSuffix(text.String(), "\n"), err
}

// pastCSV has one line per alert, for a spreadsheet.
type pastCSV struct {
	now     time.Time
	columns []string
	w       *csv.Writer
}

func (p *pastCSV) start(w io.Writer) error {
	p.w = csv.NewWriter(w)
	return p.write(slices.Concat([]string{"start_utc", "end_utc", "duration_seconds", "state", "alertname"}, p.columns, []string{"summary", "receivers", "labels", "annotations"}))
}

func (p *pastCSV) add(a *pastAlert) error {
	end := ""
	if !a.EndsAt.IsZero() {
		end = a.EndsAt.UTC().Format(time.DateTime)
	}
	line := []string{a.StartsAt.UTC().Format(time.DateTime), end, strconv.FormatInt(int64(a.duration(p.now).Seconds()), 10), a.State, a.Labels["alertname"]}
	for _, name := range p.columns {
		line = append(line, a.Labels[name])
	}
	line = append(line, a.Annotations["summary"], strings.Join(a.Receivers, ", "))
	for _, set := range []map[string]string{a.Labels, a.Annotations} {
		if set == nil {
			set = map[string]string{}
		}
		text, err := plainJSON(set)
		if err != nil {
			return err
		}
		line = append(line, text)
	}
	return p.write(line)
}

func (p *pastCSV) write(line []string) error {
	for i, text := range line {
		line[i] = cell(text)
	}
	return p.w.Write(line)
}

func (p *pastCSV) end() error {
	p.w.Flush()
	return p.w.Error()
}

// formula finds what a spreadsheet would calculate. In many languages it expects semicolons
// between the values, so the text after one can become a cell too.
var formula = regexp.MustCompile(`(^|;)([\s"']*)([=+\-@＝＋－＠])`)

// cell makes a value safe for a spreadsheet: a text on one line, never a formula. The texts of the
// alerts come from anyone.
func cell(text string) string {
	return formula.ReplaceAllString(client.Clean(text), "$1'$2$3")
}

// pastTable is for people.
type pastTable struct {
	call  *call
	w     io.Writer
	lines [][]string
}

func (p *pastTable) start(w io.Writer) error {
	p.w = w
	p.lines = [][]string{{"START", "DURATION", "STATE", "ALERT", "LABELS", "NOTIFIED", "SUMMARY"}}
	return nil
}

func (p *pastTable) add(a *pastAlert) error {
	name := a.Labels["alertname"]
	delete(a.Labels, "alertname")
	p.lines = append(p.lines, []string{
		a.StartsAt.UTC().Format(time.RFC3339), short(a.duration(p.call.now)), a.State, name, labelText(a.Labels),
		strings.Join(a.Receivers, ", "), a.Annotations["summary"],
	})
	return nil
}

func (p *pastTable) end() error { return writeTable(p.w, p.lines) }

// duration defines an option that is a positive duration.
func (c *call) duration(name string) *time.Duration {
	var value time.Duration
	c.flags.Func(name, "", func(text string) (err error) {
		if value, err = document.ParseDuration(text); err != nil || value <= 0 {
			return errors.New("want a duration such as 7d")
		}
		return nil
	})
	return &value
}

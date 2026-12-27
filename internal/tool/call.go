package tool

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/prometheus/alertmanager/pkg/labels"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/client"
	"github.com/bealerted/bealerted/internal/config"
)

// serverCommands are the commands that call a server. Like the others, they return false if
// the command line is wrong.
var serverCommands = map[string]func(ctx context.Context, c *call) (int, bool){
	"alerts":          listAlerts,
	"history":         searchHistory,
	"send-alert":      sendAlert,
	"silences":        listSilences,
	"add-silence":     addSilence,
	"update-silence":  updateSilence,
	"end-silence":     endSilences,
	"import-silences": importSilences,
	"route":           route,
	"compare":         compare,
	"status":          status,
}

// call is a command line that uses a server.
type call struct {
	flags          *flag.FlagSet
	args           []string
	version        string
	stdout, stderr io.Writer
	lineErr        error
	url, httpFile  *string
	now            time.Time
}

func newCall(name string, args []string, version string, stdout, stderr io.Writer) *call {
	c := &call{flags: flag.NewFlagSet(name, flag.ContinueOnError), args: args, version: version, stdout: stdout, stderr: stderr, now: time.Now()}
	c.flags.SetOutput(io.Discard)
	c.url = c.flags.String("url", cmp.Or(os.Getenv("BEALERTED_URL"), "http://"+config.DefaultListen), "")
	c.httpFile = c.flags.String("http-config-file", "", "")
	return c
}

// parse reads the options, which can be before or after the other arguments, and returns the
// latter. After --, there are no more options.
func (c *call) parse() ([]string, error) {
	var others []string
	args := c.args
	for len(args) > 0 {
		arg := args[0]
		if arg == "--" {
			return append(others, args[1:]...), nil
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			others, args = append(others, arg), args[1:]
			continue
		}
		// Every server option takes a value. A separate value can itself be "--".
		n := 1
		if !strings.Contains(arg, "=") && len(args) > 1 {
			n++
		}
		if err := c.flags.Parse(args[:n]); err != nil {
			return nil, err
		}
		args = args[n:]
	}
	return others, nil
}

func (c *call) set(name string) bool {
	found := false
	c.flags.Visit(func(f *flag.Flag) { found = found || f.Name == name })
	return found
}

func (c *call) client() (*client.Client, error) { return client.New(*c.url, *c.httpFile, c.version) }

// fail shows an error, and returns the exit code of a failure.
func (c *call) fail(err error) (int, bool) { return c.stop(1, err) }

// wrong is for an invalid command line. It says what is wrong instead of the whole usage.
func (c *call) wrong(err error) (int, bool) { return c.stop(2, err) }

func (c *call) stop(code int, err error) (int, bool) {
	_, _ = fmt.Fprintln(c.stderr, err)
	return code, true
}

// choice defines an option that has a few values, the first one being the default.
func (c *call) choice(name string, values ...string) *string {
	value := values[0]
	c.flags.Func(name, "", func(text string) error {
		if !slices.Contains(values, text) {
			return errors.New("want " + strings.TrimPrefix(strings.Join(values, ", "), ", "))
		}
		value = text
		return nil
	})
	return &value
}

// time defines an option that is a time.
func (c *call) time(name string) *time.Time {
	var at time.Time
	c.flags.Func(name, "", func(text string) (err error) {
		if text == "now" {
			at = c.now
		} else if at, err = time.Parse(time.RFC3339, text); err != nil {
			return errors.New("want now, or a time such as 2026-01-31T08:00:00Z")
		}
		return nil
	})
	return &at
}

// json shows a value for other programs.
func (c *call) json(value any) (int, bool) {
	encoder := json.NewEncoder(c.stdout)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return c.fail(err)
	}
	return 0, true
}

// table shows lines with aligned columns.
func (c *call) table(lines [][]string) (int, bool) {
	if err := writeTable(c.stdout, lines); err != nil {
		return c.fail(err)
	}
	return 0, true
}

func writeTable(w io.Writer, lines [][]string) error {
	widths := make([]int, len(lines[0]))
	for _, line := range lines {
		for i := range line {
			line[i] = client.Clean(line[i])
			widths[i] = max(widths[i], utf8.RuneCountInString(line[i]))
		}
	}
	var text strings.Builder
	for _, line := range lines {
		// Trailing empty columns need no padding, however wide other rows are.
		last := len(line) - 1
		for last >= 0 && strings.TrimRight(line[last], " ") == "" {
			last--
		}
		for i := 0; i < last; i++ {
			text.WriteString(line[i])
			text.WriteString(strings.Repeat(" ", widths[i]-utf8.RuneCountInString(line[i])+2))
		}
		if last >= 0 {
			text.WriteString(strings.TrimRight(line[last], " "))
		}
		text.WriteByte('\n')
	}
	_, err := io.WriteString(w, text.String())
	return err
}

// line shows a text on one line.
func (c *call) line(format string, args ...any) {
	if c.lineErr == nil {
		_, c.lineErr = fmt.Fprintln(c.stdout, client.Clean(fmt.Sprintf(format, args...)))
	}
}

// readMatchers reads arguments such as team="db". The first one may be the name of an alert.
func readMatchers(args []string) (labels.Matchers, error) {
	var all labels.Matchers
	for i, text := range args {
		if i == 0 && text != "" && !strings.ContainsAny(text, "=~!{") {
			m, err := labels.NewMatcher(labels.MatchEqual, "alertname", text)
			if err != nil {
				return nil, err
			}
			all = append(all, m)
			continue
		}
		list, err := alertmanager.ParseMatchers(text)
		if err != nil {
			return nil, fmt.Errorf("invalid matcher %q: %w", text, err)
		}
		if len(list) == 0 {
			return nil, fmt.Errorf("invalid matcher %q: it has no label", text)
		}
		all = append(all, list...)
	}
	return all, nil
}

func texts(matchers labels.Matchers) []string {
	list := make([]string, len(matchers))
	for i, m := range matchers {
		list[i] = m.String()
	}
	return list
}

// labelArgs reads arguments such as team=db. Everything after = is the value.
func labelArgs(args []string) (map[string]string, error) {
	set := map[string]string{}
	for i, text := range args {
		name, value, found := strings.Cut(text, "=")
		if !found && i == 0 {
			name, value = "alertname", text
		} else if !found || name == "" {
			return nil, fmt.Errorf("invalid label %q, want name=value", text)
		}
		if _, exists := set[name]; exists {
			return nil, fmt.Errorf("the label %q is given twice", name)
		}
		set[name] = value
	}
	return set, nil
}

// short writes a duration with its two largest units.
func short(d time.Duration) string {
	rest := d.Abs().Round(time.Second)
	var parts []string
	for _, unit := range []struct {
		name string
		size time.Duration
	}{{"d", 24 * time.Hour}, {"h", time.Hour}, {"m", time.Minute}, {"s", time.Second}} {
		if rest >= unit.size && len(parts) < 2 {
			parts = append(parts, fmt.Sprint(int64(rest/unit.size), unit.name))
		}
		rest %= unit.size
	}
	return cmp.Or(strings.Join(parts, " "), "0s")
}

package tool

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/files"
	"github.com/bealerted/bealerted/internal/ruletest"
)

// finding is a problem, or a warning, as the outputs show it.
type finding struct {
	File string `json:"file"`
	// Line and Column start at 1. Zero means that the position is unknown.
	Line     int    `json:"line,omitempty"`
	Column   int    `json:"column,omitempty"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
	// Check is what lint-rules looks for, or nothing.
	Check string `json:"check,omitempty"`
}

const (
	severityError   = "error"
	severityWarning = "warning"
)

func (f finding) String() string {
	position := f.File
	if f.Line > 0 {
		position += fmt.Sprintf(":%d", f.Line)
		if f.Column > 0 {
			position += fmt.Sprintf(":%d", f.Column)
		}
	}
	if f.Severity == severityWarning {
		position += ": warning"
	}
	if f.Check != "" {
		return position + ": " + f.Message + " (" + f.Check + ")"
	}
	return position + ": " + f.Message
}

// checkedFile is a file in the JSON output.
type checkedFile struct {
	File    string `json:"file"`
	Program string `json:"program"`
}

// review is the check of all the files.
type review struct {
	allowMissing bool
	findings     []finding
}

// outputFlag is the option of the commands that a CI can run.
func outputFlag(flags *flag.FlagSet) *string {
	output := "text"
	flags.Func("output", "", func(text string) error {
		if !slices.Contains([]string{"text", "github", "gitlab", "json"}, text) {
			return errors.New("want text, github, gitlab or json")
		}
		output = text
		return nil
	})
	return &output
}

// checkAllCommand returns false if the command line is wrong.
func checkAllCommand(args []string, stdout, stderr io.Writer) (int, bool) {
	flags := flag.NewFlagSet("check-all", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	output := outputFlag(flags)
	r := &review{}
	flags.BoolVar(&r.allowMissing, "allow-missing", false, "")
	if err := flags.Parse(args); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 0, false
	}
	paths := flags.Args()
	if len(paths) == 0 {
		paths = []string{"."}
	}
	f := &finder{seen: map[string]bool{}}
	f.problem = func(path string, err error) { r.add(path, err, severityError) }
	f.warn = func(path string, err error) { r.add(path, err, severityWarning) }
	for _, path := range paths {
		f.add(path)
	}
	valid := io.Discard
	if *output == "text" || *output == "github" {
		valid = stdout
	}
	checked := r.check(f.targets, valid)
	if len(f.targets) == 0 && len(r.findings) == 0 {
		// A CI that checks nothing must not succeed.
		_, _ = fmt.Fprintf(stderr, "no file of these programs in %s\n", strings.Join(paths, ", "))
		if *output == "text" || *output == "github" {
			return 1, true
		}
	}
	failed, err := r.write(*output, checked, f.others, stdout, stderr)
	if err != nil || failed || len(checked) == 0 {
		return 1, true
	}
	return 0, true
}

// check returns the files that were really checked.
func (r *review) check(targets []target, valid io.Writer) []checkedFile {
	// The rules that a configuration names are checked with it, in the language of their data source.
	isRules := func(t target) bool { return t.kind == kindRules }
	targets = slices.Concat(slices.DeleteFunc(slices.Clone(targets), isRules), slices.DeleteFunc(slices.Clone(targets), func(t target) bool { return !isRules(t) }))
	used, uncertain := map[string]bool{}, ""
	checked := []checkedFile{}
	for _, one := range targets {
		if one.kind == kindRules && !used[absolute(one.path)] && uncertain != "" {
			r.add(one.path, fmt.Errorf("not checked, as %s is invalid and could name this file", uncertain), severityWarning)
			continue
		}
		checked = append(checked, checkedFile{relative(one.path), one.kind})
		c := &checker{stdout: valid, report: func(err error) { r.add(one.path, err, severityError) }}
		switch one.kind {
		case kindBealerted:
			c.all(one.path, "", "", nil, nil)
			configuration, err := config.Load(one.path)
			if err != nil {
				uncertain = relative(one.path)
				continue
			}
			for _, pattern := range configuration.RuleFiles {
				matches, _ := files.Match(pattern) // Its problem is already told.
				for _, path := range matches {
					used[absolute(path)] = true
				}
			}
		case kindAlertmanager:
			c.all("", one.path, "", nil, nil)
		case kindWeb:
			c.all("", "", one.path, nil, nil)
		case kindRules:
			if !used[absolute(one.path)] {
				c.rules(nil, nil, []string{one.path})
			}
		case kindTests:
			if count, err := ruletest.Check(one.path); err != nil {
				c.problem(err)
			} else {
				c.valid("%s: valid, tests: %d, to run with test-rules", one.path, count)
			}
		default:
			if summary, warned, err := companions[one.kind].check(one.path); err != nil {
				c.problem(err)
			} else {
				for _, warning := range warned {
					r.add(one.path, warning, severityWarning)
				}
				c.valid("%s: %s", one.path, summary)
			}
		}
	}
	return checked
}

// add keeps the problems of a file. They can be in another one, which it names.
func (r *review) add(path string, err error, severity string) {
	for _, one := range document.Problems(err) {
		f := finding{File: path, Severity: severity}
		if r.allowMissing && severity == severityError && path != missingPath(one) && isMissing(one) {
			f.Severity = severityWarning
		}
		if positioned, ok := one.(*document.Error); ok { //nolint:errorlint // Around it, a text would be lost.
			f.File, f.Line, f.Column = positioned.File, positioned.Line, positioned.Column
			f.Message = strings.TrimPrefix(positioned.Error(), (&document.Error{File: f.File, Line: f.Line, Column: f.Column, Err: errors.New("")}).Error())
		} else {
			f.Message = strings.TrimPrefix(one.Error(), path+": ")
			named := before(f.Message)
			if info, err := os.Stat(named); err == nil && info.Mode().IsRegular() {
				f.File, f.Message, path = named, strings.TrimPrefix(f.Message, named+": "), named
			}
			f.Line = lineOf(path, cmp.Or(missingPath(one), named))
		}
		f.File = relative(f.File)
		f.Message = strings.ReplaceAll(f.Message, "\n", "; ")
		if !slices.Contains(r.findings, f) {
			r.findings = append(r.findings, f)
		}
	}
}

// isMissing tells whether the only problem is that files are not there.
func isMissing(err error) bool {
	switch e := err.(type) { //nolint:errorlint // It follows every branch itself.
	case interface{ Unwrap() []error }:
		all := e.Unwrap()
		return len(all) > 0 && !slices.ContainsFunc(all, func(one error) bool { return !isMissing(one) })
	case interface{ Unwrap() error }:
		if next := e.Unwrap(); next != nil {
			return isMissing(next)
		}
	}
	return errors.Is(err, fs.ErrNotExist)
}

func missingPath(err error) string {
	if e := (*fs.PathError)(nil); errors.As(err, &e) {
		return e.Path
	}
	return ""
}

// before returns the path or the pattern that starts a message, or nothing.
func before(message string) string {
	if start, _, ok := strings.Cut(message, ": "); ok && strings.ContainsAny(start, "./") && !strings.Contains(start, " ") {
		return start
	}
	return ""
}

// lineOf returns the first line of a file that names another one, or zero: the checks that open the
// other files do not know where they are named.
func lineOf(path, named string) int {
	if named == "" || named == path {
		return 0
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	for i, line := range strings.Split(string(content), "\n") {
		if text := strings.TrimSpace(line); !strings.HasPrefix(text, "#") && strings.Contains(text, filepath.Base(named)) {
			return i + 1
		}
	}
	return 0
}

func absolute(path string) string {
	if full, err := filepath.Abs(path); err == nil {
		return full
	}
	return path
}

// relative returns the path from the current directory, which the pages of GitHub and GitLab need.
func relative(path string) string {
	if filepath.IsAbs(path) {
		if short, err := filepath.Rel(absolute("."), path); err == nil && filepath.IsLocal(short) {
			path = short
		}
	}
	return filepath.ToSlash(path)
}

// sort puts the problems in the order of the files.
func (r *review) sort() {
	slices.SortStableFunc(r.findings, func(a, b finding) int {
		return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Column, b.Column))
	})
}

// write shows the result, and tells whether there is an error.
func (r *review) write(output string, checked []checkedFile, others int, stdout, stderr io.Writer) (failed bool, err error) {
	r.sort()
	count := 0
	for _, f := range r.findings {
		if f.Severity == severityError {
			count++
		}
	}
	summary := fmt.Sprintf("files: %d, errors: %d, warnings: %d, other YAML files: %d", len(checked), count, len(r.findings)-count, others)
	return count > 0, show(output, r.findings, summary, map[string]any{"files": checked, "problems": append([]finding{}, r.findings...), "others": others}, stdout, stderr)
}

// show writes the problems in the format of an output. The object is the one of the JSON output.
func show(output string, findings []finding, summary string, object any, stdout, stderr io.Writer) error {
	switch output {
	case "json":
		return writeJSON(stdout, object)
	case "gitlab":
		for _, f := range findings {
			_, _ = fmt.Fprintln(stderr, f) // The report is a file, that the job does not show.
		}
		_, _ = fmt.Fprintln(stderr, summary)
		return writeJSON(stdout, gitLab(findings))
	case "github":
		for _, f := range findings {
			_, _ = fmt.Fprintln(stdout, gitHub(f))
		}
	default:
		for _, f := range findings {
			_, _ = fmt.Fprintln(stderr, f)
		}
	}
	_, err := fmt.Fprintln(stdout, summary)
	return err
}

func writeJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

var (
	gitHubText     = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
	gitHubProperty = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C")
)

// gitHub returns a command of GitHub Actions, which becomes an annotation of the file.
func gitHub(f finding) string {
	command := "::" + f.Severity + " file=" + gitHubProperty.Replace(f.File)
	if f.Line > 0 {
		command += fmt.Sprintf(",line=%d", f.Line)
		if f.Column > 0 {
			command += fmt.Sprintf(",col=%d", f.Column)
		}
	}
	// The log only shows the message: it needs the position too.
	return command + "::" + gitHubText.Replace(f.String())
}

type gitLabIssue struct {
	Description string `json:"description"`
	CheckName   string `json:"check_name"`
	Fingerprint string `json:"fingerprint"`
	Severity    string `json:"severity"`
	Location    struct {
		Path  string `json:"path"`
		Lines struct {
			Begin int `json:"begin"`
		} `json:"lines"`
	} `json:"location"`
}

// gitLab returns a Code Quality report. A fingerprint has no line, so that a problem which only moves
// is not a new one.
func gitLab(findings []finding) []gitLabIssue {
	list, seen := []gitLabIssue{}, map[string]int{}
	for _, f := range findings {
		one := gitLabIssue{Description: f.Message, CheckName: "ba-tool " + cmp.Or(f.Check, "check-all"), Severity: "major"}
		if f.Severity == severityWarning {
			one.Severity = "minor"
		}
		key := f.File + "\n" + f.Message
		sum := sha256.Sum256(fmt.Appendf(nil, "%s\n%d", key, seen[key]))
		seen[key]++
		one.Fingerprint = hex.EncodeToString(sum[:])
		one.Location.Path, one.Location.Lines.Begin = f.File, max(f.Line, 1)
		list = append(list, one)
	}
	return list
}

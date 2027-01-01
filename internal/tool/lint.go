package tool

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/bealerted/bealerted/internal/command"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/lint"
	"github.com/bealerted/bealerted/internal/query"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// lintRules returns false if the command line is wrong.
func lintRules(args []string, stdout, stderr io.Writer) (int, bool) {
	flags := flag.NewFlagSet("lint-rules", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configFile := flags.String("config", "", "")
	output := outputFlag(flags)
	templatePatterns := command.Repeated(flags, "templates")
	var options lint.Options
	flags.Func("disable", "", func(text string) error {
		for name := range strings.SplitSeq(text, ",") {
			if name = strings.TrimSpace(name); name == lint.All {
				options.Disabled = append(options.Disabled, lint.Checks...)
				continue
			} else if !slices.Contains(lint.Checks, name) {
				return lint.Unknown(name)
			}
			options.Disabled = append(options.Disabled, name)
		}
		return nil
	})
	if err := flags.Parse(args); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 0, false
	}
	if *configFile == "" && flags.NArg() == 0 {
		return 0, false
	}
	r := &review{}
	count, weak := 0, 0
	r.lint(*configFile, *templatePatterns, flags.Args(), options, &count, &weak)
	summary := fmt.Sprintf("alerting rules: %d, to improve: %d", count, weak)
	r.sort()
	err := show(*output, r.findings, summary, map[string]any{"rules": count, "weak": weak, "problems": append([]finding{}, r.findings...)}, stdout, stderr)
	if err != nil || len(r.findings) > 0 {
		return 1, true
	}
	return 0, true
}

func (r *review) lint(configFile string, templatePatterns, patterns []string, options lint.Options, count, weak *int) {
	fail := func(path string, err error) { r.add(path, err, severityError) }
	var (
		configuration *config.Config
		resolve       rules.Resolver
		err           error
	)
	options.Language = func(g *rules.Group) query.Language {
		switch g.Type {
		case rules.TypeLogs:
			return query.LogsQL
		case rules.TypeLoki:
			return query.LogQL
		}
		return query.MetricsQL
	}
	if configFile != "" {
		if configuration, err = config.Load(configFile); err != nil {
			fail(configFile, err)
			return
		}
		resolve = configuration.Resolve
		options.Interval, options.Labels = configuration.EvaluationInterval, configuration.External.Labels
		options.Language = func(g *rules.Group) query.Language {
			_, language, _ := configuration.Resolve(g.Datasource, g.Type) // The file is valid.
			return language
		}
	}
	if patterns = configuration.RulePatterns(patterns); len(patterns) == 0 {
		fail(configFile, errors.New("it names no rule file: give them after the options"))
		return
	}
	templates, err := template.Load(configuration.TemplatePatterns(templatePatterns)...)
	if err != nil {
		fail(configFile, err)
		return
	}
	files, err := rules.Load(resolve, templates, patterns...)
	if err != nil {
		fail(configFile, err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file.Path)
		if err != nil {
			fail(file.Path, err)
			continue
		}
		list, alerts, err := lint.File(file, data, options)
		if err != nil {
			fail(file.Path, err)
		}
		*count += alerts
		last := [2]int{}
		for _, one := range list {
			if at := [2]int{one.Line, one.Column}; at != last {
				last = at
				*weak++
			}
			r.findings = append(r.findings, finding{
				File: relative(file.Path), Line: one.Line, Column: one.Column, Severity: severityWarning, Check: one.Check,
				Message: fmt.Sprintf("group %q: rule %q: %s", one.Group, one.Rule, one.Text),
			})
		}
	}
}

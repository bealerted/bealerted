package tool

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/command"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

type writtenGroup struct {
	Name     string        `yaml:"name"`
	Interval string        `yaml:"interval,omitempty"`
	Rules    []writtenRule `yaml:"rules"`
}

type writtenRule struct {
	Record      string            `yaml:"record,omitempty"`
	Alert       string            `yaml:"alert,omitempty"`
	Expr        string            `yaml:"expr"`
	Labels      map[string]string `yaml:"labels,omitempty"`
	Annotations map[string]string `yaml:"annotations,omitempty"`
}

// objectiveRules shows the rules that bealerted makes for objectives, as a rule file of Prometheus.
func objectiveRules(args []string, stdout, stderr io.Writer) (int, bool) {
	flags := flag.NewFlagSet("objective-rules", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configFile := flags.String("config", "", "")
	templatePatterns := command.Repeated(flags, "templates")
	if err := flags.Parse(args); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 0, false
	}
	if *configFile == "" && flags.NArg() == 0 {
		return 0, false
	}
	groups, err := groupsOfObjectives(*configFile, *templatePatterns, flags.Args())
	if err == nil {
		encoder := yaml.NewEncoder(stdout)
		encoder.SetIndent(2)
		err = encoder.Encode(map[string]any{"groups": groups})
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1, true
	}
	return 0, true
}

func groupsOfObjectives(configFile string, templatePatterns, patterns []string) ([]writtenGroup, error) {
	var (
		configuration *config.Config
		resolve       rules.Resolver
		err           error
	)
	if configFile != "" {
		if configuration, err = config.Load(configFile); err != nil {
			return nil, err
		}
		resolve = configuration.Resolve
	}
	templates, err := template.Load(configuration.TemplatePatterns(templatePatterns)...)
	if err != nil {
		return nil, err
	}
	files, err := rules.Load(resolve, templates, configuration.RulePatterns(patterns)...)
	if err != nil {
		return nil, err
	}
	var groups []writtenGroup
	for _, file := range files {
		for _, g := range file.Groups {
			if g.Objective == nil {
				continue
			}
			one := writtenGroup{Name: g.Name}
			if g.Interval > 0 {
				one.Interval = model.Duration(g.Interval).String()
			}
			for _, r := range g.Rules {
				one.Rules = append(one.Rules, writtenRule{r.Record, r.Alert, r.Expr, r.Labels, r.Annotations})
			}
			groups = append(groups, one)
		}
	}
	if len(groups) == 0 {
		return nil, errors.New(cmp.Or(configFile, "these files") + ": no objective, in a document with version: prometheus/v1 and slos")
	}
	return groups, nil
}

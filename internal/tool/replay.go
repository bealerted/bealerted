package tool

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/bealerted/bealerted/internal/command"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// replay returns false if the command line is wrong.
func replay(ctx context.Context, args []string, stderr io.Writer) (int, bool) {
	flags := flag.NewFlagSet("replay", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configFile := flags.String("config", "", "")
	templatePatterns := command.Repeated(flags, "templates")
	options := evaluation.ReplayOptions{To: time.Now(), RetryWait: time.Second}
	for name, value := range map[string]*time.Time{"from": &options.From, "to": &options.To} {
		flags.Func(name, "", func(text string) error {
			at, err := time.Parse(time.RFC3339, text)
			if err != nil {
				return errors.New("want a time such as 2026-01-31T08:00:00Z")
			}
			*value = at
			return nil
		})
	}
	flags.IntVar(&options.MaxPoints, "max-points", 1000, "")
	flags.DurationVar(&options.RulesDelay, "rules-delay", 5*time.Second, "")
	err := flags.Parse(args)
	switch {
	case err != nil:
	case *configFile == "" || options.From.IsZero():
		return 0, false
	case !options.From.Before(options.To):
		err = errors.New("--from must be before --to")
	case options.MaxPoints < 1:
		err = errors.New("--max-points must be at least 1")
	case options.RulesDelay < 0:
		err = errors.New("--rules-delay must not be negative")
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2, true
	}
	c, err := config.Load(*configFile)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1, true
	}
	patterns := c.RulePatterns(flags.Args())
	if len(patterns) == 0 {
		_, _ = fmt.Fprintln(stderr, "no rule file is given: set rule_files in the configuration, or name them (the objects of kubernetes_rules cannot be replayed)")
		return 2, true
	}
	templates, err := template.Load(c.TemplatePatterns(*templatePatterns)...)
	var files []rules.File
	if err == nil {
		files, err = rules.Load(c.Resolve, templates, patterns...)
	}
	if err == nil {
		err = evaluation.Replay(ctx, c, files, options, slog.New(slog.NewTextHandler(stderr, nil)))
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1, true
	}
	return 0, true
}

package tool

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"

	"github.com/bealerted/bealerted/internal/command"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/files"
	"github.com/bealerted/bealerted/internal/ruletest"
	"github.com/bealerted/bealerted/internal/template"
)

// testRules returns false if the command line is wrong.
func testRules(ctx context.Context, args []string, stdout, stderr io.Writer) (int, bool) {
	flags := flag.NewFlagSet("test-rules", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configFile := flags.String("config", "", "")
	templatePatterns := command.Repeated(flags, "templates")
	var options ruletest.Options
	flags.Func("run", "", func(text string) (err error) {
		options.Run, err = regexp.Compile(text)
		return err
	})
	if err := flags.Parse(args); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2, true
	}
	if flags.NArg() == 0 {
		return 0, false
	}
	fail := func(err error) (int, bool) {
		_, _ = fmt.Fprintln(stderr, err)
		return 1, true
	}
	var err error
	if *configFile != "" {
		if options.Config, err = config.Load(*configFile); err != nil {
			return fail(err)
		}
	}
	if options.Templates, err = template.Load(options.Config.TemplatePatterns(*templatePatterns)...); err != nil {
		return fail(err)
	}
	var paths []string
	seen := make(map[string]bool)
	for _, pattern := range flags.Args() {
		matches, err := files.Match(pattern)
		if err != nil {
			return fail(err)
		}
		for _, path := range matches {
			if !seen[path] {
				seen[path] = true
				paths = append(paths, path)
			}
		}
	}
	code, total := 0, 0
	for _, path := range paths {
		count, err := ruletest.Run(ctx, path, options)
		if total += count; ctx.Err() != nil {
			return fail(errors.New("stopped"))
		}
		if err != nil {
			code, _ = fail(err)
			continue
		}
		if _, err := fmt.Fprintf(stdout, "%s: passed, tests: %d\n", path, count); err != nil {
			return 1, true
		}
	}
	if total == 0 && code == 0 {
		return fail(errors.New("no test has a name that matches --run"))
	}
	return code, true
}

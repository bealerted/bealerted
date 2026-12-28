// Package tool handles the ba-tool command line.
package tool

import (
	"context"
	"fmt"
	"io"
	"maps"

	"github.com/bealerted/bealerted/internal/command"
)

const usage = `Usage: ba-tool <command>

Commands:
  check [--config <file>] [--alertmanager-config <file>]
        [--web-config-file <file>] [--templates <file>] [<rule file>...]
           Check the files, without starting anything. With a configuration, the
           files that it names are checked too, and the expressions in the
           language of their data source.
  check-all [--output text|github|gitlab|json] [--allow-missing]
            [<path>|<program>=<file>...]
           Find the files of bealerted, of its companion programs and of
           Alertmanager in directories, the current one by default, and check all
           of them, without calling any server. A file is known by its name, such
           as ba-status.yml, or by its content. <program>=<file> tells whose file
           it is. --allow-missing only warns about the files that a configuration
           names and that are not there, such as the secrets in a CI. The output
           github writes annotations, and gitlab a Code Quality report. The exit
           code is 1 if there is a problem, or no file.
  lint-rules [--config <file>] [--disable <check>,...]
             [--output text|github|gitlab|json] [--templates <file>]
             [<rule file>...]
           Find the alerting rules that are valid but weak. The checks are for,
           level, description, last_values, single_event, low_traffic and
           short_range. --disable turns some off for all the rules, and a comment
           "# ba-tool: ignore for, level" for a rule, a group or a file. The exit
           code is 1 if there is something to improve.
  objective-rules [--config <file>] [--templates <file>] [<rule file>...]
           Show the rules that bealerted makes for the service level objectives of
           these files, in the format of Prometheus.
  replay --config <file> --from <time> [--to <time>] [--templates <file>]
         [<rule file>...]
           Evaluate the rules in the past, and write the series of the recording
           rules and the states of the alerts to the remote_write of the
           configuration. No alert is sent. The times are like
           2026-01-31T08:00:00Z, and --to is now by default.
           --max-points <number> is how many evaluations are asked for together,
           1000 by default. --rules-delay <duration> is the wait after each rule,
           until the storage shows its series to the next ones, 5s by default.
  test-rules [--config <file>] [--templates <file>] [--run <regexp>]
             <test file>...
           Run the unit tests of rules, in the format of "promtool test rules" or
           "vmalert-tool unittest", without any server. With a configuration,
           each rule is evaluated in the language of its data source. --run only
           runs the tests whose name matches.
  test-receiver [--config <file>] [--alertmanager-config <file>]
                [--channel <name>] [--label <name>=<value>]
                [--annotation <name>=<value>] [--external-url <address>]
                <receiver>
           Send a test alert to the channels of a receiver, then its end, and
           show the result of each one. --channel only tests one, such as
           'slack[0]'. --label and --annotation, repeated, change the alert.
  alerts [--state <state>] [--receiver <name>] [--output text|json]
         [<matcher>...]
           List the current alerts. The state is firing, silenced, inhibited or
           muted.
  history [--last <duration> | --from <time>] [--to <time>]
          [--state firing|resolved] [--receiver <name>]
          [--output text|json|csv] [--columns <label>,...] [<matcher>...]
           List the alerts that fired at some time of a period, the last 24
           hours by default, and who was notified. --receiver only keeps those
           that a receiver was notified of. The output csv is for a spreadsheet,
           and --columns gives labels a column of their own. If the history
           cannot be read to the end, nothing is written and the exit code is 1.
  send-alert [--annotation <name>=<value>] [--start <time>] [--end <time>]
             [--generator-url <address>] <label>...
           Send an alert to the server, or its end with --end now.
  silences [--state <state>] [--output text|json|id] [<matcher>...]
           List the silences that have these matchers. The state is active,
           pending, expired or all: the first two by default.
  add-silence --comment <text> [--author <name>] [--start <time>]
              [--for <duration> | --end <time>] <matcher>...
           Mute the alerts that match, for 1h by default, and show the
           identifier of the silence.
  update-silence [--comment <text>] [--author <name>] [--start <time>]
                 [--for <duration> | --end <time>] <id> [<matcher>...]
           Change a silence. --for counts from now, or from its start if it is
           later.
  end-silence <id>...
           End silences now.
  import-silences <file>
           Create the silences of a file made by "silences --output json", or by
           amtool, unless they are already there. The file - is the standard
           input.
  route [--config <file>] [--alertmanager-config <file>] [--at <time>]
        [--expect <receiver>,...] [--output text|json] <label>...
           Tell who would be notified of an alert, without sending it. With a
           file, the server is not used, so the silences and the inhibition do
           not count. --expect fails if others would be notified. The labels are
           those of the alert when it is sent: with external_labels and after
           alert_relabel_configs.
  compare (--old-config <file> | --old-alertmanager-config <file>)
          (--config <file> | --alertmanager-config <file>)
          [--history <duration> | --alerts <file> | <label>...]
          [--at <time>] [--output text|json]
           Tell which alerts would go to other receivers with the second
           configuration. The alerts are the current ones of the server, those of
           its history, such as --history 7d, those of a file made by "alerts
           --output json", or a single one with its labels. The time intervals
           are those of now, or of the start of each alert of the history. The
           exit code is 1 if a receiver changes, and 2 if nothing could be
           compared.
  status [--output text|json]
           Show the state of bealerted, and fail if something is wrong.
  migrate --output <file> [--datasource-type <type>]
          [--command-file <file>] [<command>] [-- <command>]
           Write the configuration of bealerted from the command of vmalert, of
           Alertmanager, or both, such as "vmalert -rule=rules.yml ...", and tell
           what has no equivalent. Run it in the directory where the command
           starts. The file must not exist. The type is victoriametrics, the
           default, or prometheus. --command-file reads the commands in a file,
           such as /proc/<pid>/cmdline, so that a password is not typed.
  completion bash|zsh|fish
           Write the completion of the commands, the options and the files for a
           shell, such as "source <(ba-tool completion bash)". The packages
           install it.
  version, --version
           Show the version

The commands from alerts to status can call a server, with these options:
  --url <address>
           Its address, such as http://localhost:8880, the default, or
           unix:///run/bealerted.sock. The variable BEALERTED_URL replaces the
           default. alerts, send-alert, compare without --history and the
           commands of the silences also work with an Alertmanager.
  --http-config-file <file>
           The passwords and certificates, like http_config of Prometheus.

A matcher is like team="db" or severity=~"page|high", a label like team=db. The
first one can be the name of the alert alone. A time is like
2026-01-31T08:00:00Z, or now.`

// Run is a command.Runner.
func Run(ctx context.Context, args []string, version string, stdout, stderr io.Writer) int {
	if command.IsVersion(args) {
		return command.PrintVersion(stdout, "ba-tool", version)
	}
	if len(args) > 0 && args[0] == completeCommand {
		return complete(args[1:], stdout)
	}
	commands := map[string]func(args []string) (int, bool){}
	for name, run := range serverCommands {
		commands[name] = func(args []string) (int, bool) {
			c := newCall(name, args, version, stdout, stderr)
			code, ok := run(ctx, c)
			if c.lineErr != nil {
				return c.fail(c.lineErr)
			}
			return code, ok
		}
	}
	maps.Copy(commands, map[string]func(args []string) (int, bool){
		"check":           func(args []string) (int, bool) { return checkCommand(args, stdout, stderr) },
		"completion":      func(args []string) (int, bool) { return completionCommand(args, stdout, stderr) },
		"check-all":       func(args []string) (int, bool) { return checkAllCommand(args, stdout, stderr) },
		"lint-rules":      func(args []string) (int, bool) { return lintRules(args, stdout, stderr) },
		"objective-rules": func(args []string) (int, bool) { return objectiveRules(args, stdout, stderr) },
		"replay":          func(args []string) (int, bool) { return replay(ctx, args, stderr) },
		"migrate":         func(args []string) (int, bool) { return migrateCommand(args, stdout, stderr) },
		"test-rules":      func(args []string) (int, bool) { return testRules(ctx, args, stdout, stderr) },
		"test-receiver":   func(args []string) (int, bool) { return testReceiver(ctx, args, version, stdout, stderr) },
	})
	if len(args) > 0 && commands[args[0]] != nil {
		if code, ok := commands[args[0]](args[1:]); ok {
			return code
		}
	}
	_, _ = fmt.Fprintln(stderr, usage)
	return 2
}

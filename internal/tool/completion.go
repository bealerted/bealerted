package tool

import (
	"embed"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/bealerted/bealerted/internal/lint"
)

// completions has a small script for each shell. All of them ask complete what can follow, so that the
// answers are the same, and are those of the version that is installed. The packages install these files.
//
//go:embed completion/ba-tool.bash completion/ba-tool.zsh completion/ba-tool.fish
var completions embed.FS

// completeCommand is what the scripts call. It is not in the usage, as nobody types it.
const completeCommand = "__complete"

var shells = []string{"bash", "zsh", "fish"}

// word is something that can be typed, with a few words about it for the shells that show them.
type word struct{ text, about string }

// option is an option of a command.
type option struct {
	name, about string
	// flag tells that it has no value.
	flag bool
	// file tells that its value is a file. Otherwise it is one of values, if there are some.
	file   bool
	values []string
	// list tells that it accepts several values with commas, and repeated that it can be given again.
	list, repeated bool
}

// syntax is what follows the name of a command.
type syntax struct {
	name, about string
	options     []option
	// files tells that the other arguments are files. Otherwise they are one of values, if there are some.
	files  bool
	values []string
}

var (
	configOption       = option{name: "config", about: "configuration of bealerted", file: true}
	alertmanagerOption = option{name: "alertmanager-config", about: "configuration of Alertmanager", file: true}
	templatesOption    = option{name: "templates", about: "file of templates", file: true, repeated: true}
	outputOption       = option{name: "output", about: "format of the output", values: []string{"text", "json"}}
	reportOption       = option{name: "output", about: "format of the output", values: []string{"text", "github", "gitlab", "json"}}
	receiverOption     = option{name: "receiver", about: "name of a receiver"}
	annotationOption   = option{name: "annotation", about: "annotation of the alert, <name>=<value>", repeated: true}
	externalOption     = option{name: "external-url", about: "address of the links"}
	authorOption       = option{name: "author", about: "who creates the silence"}
	commentOption      = option{name: "comment", about: "why the alerts are muted"}
	forOption          = option{name: "for", about: "how long, such as 2h"}
	startOption        = timeOption("start", "when it starts")
	endOption          = timeOption("end", "when it ends")
)

// serverOptions are those of all the commands that can call a server.
var serverOptions = []option{
	{name: "url", about: "address of the server"},
	{name: "http-config-file", about: "passwords and certificates for the server", file: true},
}

func timeOption(name, about string) option {
	return option{name: name, about: about + ", such as 2026-01-31T08:00:00Z", values: []string{"now"}}
}

// syntaxes are the commands in the order of the usage. A test compares them with it, and with the options
// that the commands accept.
var syntaxes = []syntax{
	{name: "check", about: "check the files", files: true, options: []option{
		configOption, alertmanagerOption, {name: "web-config-file", about: "passwords and HTTPS of the web server", file: true}, templatesOption,
	}},
	{name: "check-all", about: "find the files of all the programs, and check them", files: true, options: []option{
		reportOption, {name: "allow-missing", about: "only warn about the missing files", flag: true},
	}},
	{name: "lint-rules", about: "find the alerting rules that are weak", files: true, options: []option{
		configOption, {name: "disable", about: "checks to turn off", values: lint.Checks, list: true}, reportOption, templatesOption,
	}},
	{name: "objective-rules", about: "show the rules made for the objectives", files: true, options: []option{configOption, templatesOption}},
	{name: "replay", about: "evaluate the rules in the past", files: true, options: []option{
		configOption, {name: "from", about: "start, such as 2026-01-31T08:00:00Z"}, {name: "to", about: "end, now by default"}, templatesOption,
		{name: "max-points", about: "evaluations asked for together"}, {name: "rules-delay", about: "wait after each rule, such as 5s"},
	}},
	{name: "test-rules", about: "run the unit tests of rules", files: true, options: []option{
		configOption, templatesOption, {name: "run", about: "only the tests whose name matches"},
	}},
	{name: "test-receiver", about: "send a test alert to a receiver", options: []option{
		configOption, alertmanagerOption, {name: "channel", about: "only one channel, such as slack[0]"},
		{name: "label", about: "label of the alert, <name>=<value>", repeated: true}, annotationOption, externalOption,
	}},
	ofServer("alerts", "list the current alerts", option{name: "state", about: "state of the alerts", values: []string{"firing", "silenced", "inhibited", "muted"}}, receiverOption, outputOption),
	ofServer("history", "list the alerts of a period", option{name: "last", about: "length of the period, such as 7d"}, timeOption("from", "start of the period"), timeOption("to", "end of the period"),
		option{name: "state", about: "state of the alerts", values: []string{"firing", "resolved"}}, receiverOption,
		option{name: "output", about: "format of the output", values: []string{"text", "json", "csv"}}, option{name: "columns", about: "labels with their own column"}),
	ofServer("send-alert", "send an alert, or its end", annotationOption, startOption, endOption, option{name: "generator-url", about: "address of the source of the alert"}),
	ofServer("silences", "list the silences", option{name: "state", about: "state of the silences", values: []string{"active", "pending", "expired", "all"}},
		option{name: "output", about: "format of the output", values: []string{"text", "json", "id"}}),
	ofServer("add-silence", "mute the alerts that match", commentOption, authorOption, startOption, forOption, endOption),
	ofServer("update-silence", "change a silence", commentOption, authorOption, startOption, forOption, endOption),
	ofServer("end-silence", "end silences now"),
	withFiles(ofServer("import-silences", "create the silences of a file")),
	ofServer("route", "tell who would be notified of an alert", configOption, alertmanagerOption, timeOption("at", "when the alert fires"), option{name: "expect", about: "receivers that must be notified"}, outputOption),
	ofServer("compare", "tell which alerts would change of receiver", option{name: "old-config", about: "first configuration", file: true},
		option{name: "old-alertmanager-config", about: "first configuration, of Alertmanager", file: true}, option{name: "config", about: "second configuration", file: true},
		option{name: "alertmanager-config", about: "second configuration, of Alertmanager", file: true}, option{name: "history", about: "alerts of the history, such as 7d"},
		option{name: "alerts", about: "file of alerts", file: true}, timeOption("at", "when the alerts fire"), outputOption),
	ofServer("status", "show the state of bealerted", outputOption),
	{name: "migrate", about: "write a configuration from the command of vmalert or Alertmanager", files: true, options: []option{
		{name: "output", about: "file to write", file: true}, {name: "datasource-type", about: "type of the data source", values: []string{"victoriametrics", "prometheus"}},
		{name: "command-file", about: "file with the commands", file: true},
	}},
	{name: "completion", about: "write the completion of a shell", values: shells},
	{name: "version", about: "show the version"},
}

func ofServer(name, about string, options ...option) syntax {
	return syntax{name: name, about: about, options: append(options, serverOptions...)}
}

func withFiles(s syntax) syntax {
	s.files = true
	return s
}

// completionCommand writes the script of a shell.
func completionCommand(args []string, stdout, stderr io.Writer) (int, bool) {
	if len(args) != 1 || !slices.Contains(shells, args[0]) {
		return 0, false
	}
	script, err := completions.ReadFile("completion/ba-tool." + args[0])
	if err == nil {
		_, err = stdout.Write(script)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1, true
	}
	return 0, true
}

// complete writes what can be the last word of a command line, without its first word. It reads no file and
// calls no server. The first line is "files" if the shell must complete a file, after the = of an option if
// there is one, or "words" for those of the next lines, each with a tab and a text about it.
func complete(args []string, stdout io.Writer) int {
	last := ""
	if len(args) > 0 {
		last, args = args[len(args)-1], args[:len(args)-1]
	}
	words, files := completionsOf(args, last)
	text := "words\n"
	if files {
		text = "files\n"
	}
	for _, one := range words {
		if strings.HasPrefix(one.text, last) {
			text += one.text + "\t" + one.about + "\n"
		}
	}
	if _, err := io.WriteString(stdout, text); err != nil {
		return 1
	}
	return 0
}

func completionsOf(args []string, last string) (words []word, files bool) {
	if len(args) == 0 {
		for _, s := range syntaxes {
			words = append(words, word{s.name, s.about})
		}
		return words, false
	}
	i := slices.IndexFunc(syntaxes, func(s syntax) bool { return s.name == args[0] })
	if i < 0 {
		return nil, false
	}
	s := &syntaxes[i]
	given, open, optionsEnd := s.read(args[1:])
	if open != nil {
		return open.complete("", last)
	}
	if !optionsEnd && strings.HasPrefix(last, "-") {
		dashes := last[:len(last)-len(strings.TrimLeft(last, "-"))]
		if name, value, hasValue := strings.Cut(last[len(dashes):], "="); hasValue {
			if o := s.option(name); o != nil && !o.flag {
				return o.complete(dashes+name+"=", value)
			}
			return nil, false
		}
		return s.left(given, last), false
	}
	switch {
	case s.files:
		return nil, true
	case len(s.values) > 0:
		if len(args) > 1 {
			return nil, false
		}
		for _, value := range s.values {
			words = append(words, word{value, ""})
		}
		return words, false
	case last == "" && !optionsEnd: // The rest is free: the options may help.
		return s.left(given, last), false
	}
	return nil, false
}

// read returns the names of the options that are given, the one that still waits for its value, and
// whether no option can follow.
func (s *syntax) read(args []string) (given []string, open *option, optionsEnd bool) {
	anywhere := serverCommands[s.name] != nil // The options of the other commands are before the arguments.
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return given, nil, true
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			if !anywhere {
				return given, nil, true
			}
			continue
		}
		name, _, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		o := s.option(name)
		if o == nil {
			continue
		}
		given = append(given, name)
		if hasValue || o.flag {
			continue
		}
		if i++; i == len(args) {
			return given, o, false
		}
	}
	return given, nil, false
}

func (s *syntax) option(name string) *option {
	for i := range s.options {
		if s.options[i].name == name {
			return &s.options[i]
		}
	}
	return nil
}

// left returns the options that can still be given, with one dash if this is how the word starts.
func (s *syntax) left(given []string, last string) (words []word) {
	dashes := "--"
	if len(last) > 1 && last[1] != '-' {
		dashes = "-"
	}
	for _, o := range s.options {
		if o.repeated || !slices.Contains(given, o.name) {
			words = append(words, word{dashes + o.name, o.about})
		}
	}
	return words
}

// complete returns the values of an option. The prefix is what is before the value in the same word.
func (o *option) complete(prefix, value string) (words []word, files bool) {
	if o.file {
		return nil, true
	}
	var before []string
	if o.list {
		if i := strings.LastIndex(value, ","); i >= 0 {
			before = strings.Split(value[:i], ",")
			prefix += value[:i+1]
		}
	}
	for _, one := range o.values {
		if !slices.Contains(before, one) {
			words = append(words, word{prefix + one, ""})
		}
	}
	return words, false
}

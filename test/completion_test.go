package test

import (
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// completed returns what ba-tool gives for the last word, without the texts about them.
func completed(t *testing.T, words ...string) string {
	t.Helper()
	code, stdout, stderr := baTool(append([]string{"__complete"}, words...)...)
	if code != 0 || stderr != "" {
		t.Errorf("%q: code %d: %s", words, code, stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	for i := range lines[1:] {
		lines[i+1], _, _ = strings.Cut(lines[i+1], "\t")
	}
	return strings.Join(lines, " ")
}

func TestCompletion(t *testing.T) {
	const server = " --url --http-config-file"
	for line, want := range map[string]string{
		"al":                                    "words alerts",
		"che":                                   "words check check-all",
		"unknown ":                              "words",
		"unknown --o":                           "words",
		"version ":                              "words",
		"completion ":                           "words bash zsh fish",
		"completion f":                          "words fish",
		"completion fish ":                      "words",
		"check ":                                "files",
		"check rul":                             "files",
		"check --config ":                       "files",
		"check --config=b":                      "files",
		"check --config b.yml ":                 "files",
		"check --":                              "words --config --alertmanager-config --web-config-file --templates",
		"check -":                               "words --config --alertmanager-config --web-config-file --templates",
		"check -c":                              "words -config",
		"check --config b --":                   "words --alertmanager-config --web-config-file --templates",
		"check --config=b --al":                 "words --alertmanager-config",
		"check --templates a --templates b --t": "words --templates",
		// The options of the files are before them, and those of a server anywhere.
		"check a.yml --":                    "files",
		"alerts Down --sta":                 "words --state",
		"alerts ":                           "words --state --receiver --output" + server,
		"alerts D":                          "words",
		"alerts --state ":                   "words firing silenced inhibited muted",
		"alerts --state=fi":                 "words --state=firing",
		"alerts -state=fi":                  "words -state=firing",
		"alerts --state --output":           "words", // Its value, as for ba-tool.
		"alerts -- --sta":                   "words",
		"alerts --receiver ":                "words",
		"alerts --receiver=":                "words",
		"alerts --nothing=":                 "words",
		"check-all --allow-missing ":        "files",
		"check-all --allow-missing=":        "words",
		"check-all --allow-missing --out":   "words --output",
		"lint-rules --disable for,lev":      "words for,level",
		"lint-rules --disable=for,level,l":  "words --disable=for,level,last_values --disable=for,level,low_traffic",
		"silences --output ":                "words text json id",
		"history --output=c":                "words --output=csv",
		"send-alert Down --end ":            "words now",
		"import-silences ":                  "files",
		"import-silences --":                "words" + server,
		"route --http-config-file ":         "files",
		"test-receiver --config a ":         "words --alertmanager-config --channel --label --annotation --external-url",
		"migrate --output a -- vmalert -ru": "files",
	} {
		if got := completed(t, strings.Split(line, " ")...); got != want {
			t.Errorf("%q: %s, want %s", line, got, want)
		}
	}
	if got := completed(t); !strings.HasPrefix(got, "words check check-all lint-rules ") {
		t.Errorf("nothing typed: %s", got)
	}
	for _, args := range []string{"completion", "completion tcsh", "completion bash zsh"} {
		if code, stdout, stderr := baTool(strings.Fields(args)...); code != 2 || stdout != "" || !strings.Contains(stderr, "Usage: ba-tool") {
			t.Errorf("%s: code %d", args, code)
		}
	}
}

// TestCompletionIsTrue compares the completion with the usage, and with what the commands accept.
func TestCompletionIsTrue(t *testing.T) {
	_, _, usage := baTool()
	commands, options, _ := strings.Cut(usage, "\nThe commands from alerts to status")
	optionPattern := regexp.MustCompile(`--[a-z][a-z-]*`)
	common := strings.Fields(strings.Join(regexp.MustCompile(`\n  --[a-z-]+`).FindAllString(options, -1), ""))
	quoted := regexp.MustCompile(`"[^"]*"`) // An example of another command.
	names := strings.Fields(completed(t))[1:]
	var described []string
	for _, section := range regexp.MustCompile(`\n  ([a-z][a-z-]*)`).FindAllStringSubmatchIndex(commands, -1) {
		name := commands[section[2]:section[3]]
		described = append(described, name)
		if name == "version" {
			continue
		}
		text := quoted.ReplaceAllString(commands[section[3]:], "")
		if end := regexp.MustCompile(`\n  [a-z]`).FindStringIndex(text); end != nil {
			text = text[:end[0]]
		}
		want := map[string]bool{}
		for _, one := range optionPattern.FindAllString(text, -1) {
			want[one] = true
		}
		got := map[string]bool{}
		for _, one := range strings.Fields(completed(t, name, "-"))[1:] {
			got[one] = true
		}
		if got["--url"] {
			for _, one := range common {
				want[one] = true
			}
		}
		if g, w := slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)); !slices.Equal(g, w) {
			t.Errorf("%s completes %v, but the usage has %v", name, g, w)
		}
		if name == "completion" {
			continue
		}
		undefined := "flag provided but not defined"
		if _, _, stderr := baTool(name, "--no-such-option=x"); !strings.Contains(stderr, undefined) {
			t.Errorf("%s does not refuse an unknown option: %s", name, stderr)
		}
		for one := range got {
			// The second option is always wrong, so that nothing runs.
			if _, _, stderr := baTool(name, one+"="+firstValue(t, name, one), "--no-such-option=x"); !strings.Contains(stderr, undefined+": -no-such-option") {
				t.Errorf("%s does not accept %s: %s", name, one, stderr)
			}
		}
	}
	if !slices.Equal(names, described) {
		t.Errorf("the commands are %v, but the usage has %v", names, described)
	}
}

// firstValue returns a value that an option accepts.
func firstValue(t *testing.T, name, option string) string {
	t.Helper()
	if values := strings.Fields(completed(t, name, option, "")); len(values) > 1 && option != "--allow-missing" {
		return values[1]
	}
	switch option {
	case "--allow-missing":
		return "true"
	case "--from", "--to":
		return "2026-01-31T08:00:00Z"
	case "--label", "--annotation":
		return "a=b"
	case "--max-points":
		return "10"
	}
	return "5m"
}

// terminal is a shell in a pseudo terminal.
type terminal struct {
	t      *testing.T
	input  io.Writer
	output *safeBuffer
}

// complete types a line and a tab, and returns the words that the shell then has.
func (s *terminal) complete(line string) string {
	s.t.Helper()
	before := len(s.output.String())
	// Then the start of the line, to show it instead of running it.
	_, _ = io.WriteString(s.input, line+"\t\x01show \n")
	var words []string
	waitFor(s.t, "the words of "+line, func() bool {
		found := regexp.MustCompile(`(?s)\{\{(.*?)\}\}`).FindStringSubmatch(s.output.String()[before:])
		if found == nil {
			return false
		}
		words = strings.Split(strings.Trim(found[1], "<>"), "><")
		return true
	})
	return strings.Join(words, "|")
}

// TestCompletionShells tries the scripts in the real shells.
func TestCompletionShells(t *testing.T) {
	if _, err := exec.LookPath("script"); err != nil {
		t.Skip("no script(1)")
	}
	directory := t.TempDir()
	// A shell may still write in its home directory when it stops.
	t.Cleanup(func() {
		waitFor(t, "the end of the shells", func() bool { return os.RemoveAll(directory) == nil })
	})
	if out, err := exec.Command("go", "build", "-o", filepath.Join(directory, "bin", "ba-tool"), "../cmd/ba-tool").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	work := filepath.Join(directory, "work")
	for _, name := range []string{"bealerted.yml", "my rules.yml", "sub/other.yml"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const show = `printf '{'; printf '{'; printf '<%s>' `
	for shell, c := range map[string]struct{ command, prepare string }{
		"bash": {"bash --norc --noprofile -i", "bind 'set bell-style none'; show() { " + show + "\"$@\"; printf '}'; echo '}'; }; source <(ba-tool completion bash)"},
		"zsh":  {"zsh -f -i", "bindkey -e; setopt no_beep; show() { " + show + "\"$@\"; printf '}'; echo '}'; }; autoload -Uz compinit; compinit -u -D; source <(ba-tool completion zsh)"},
		"fish": {"fish --no-config -i", "function show; " + show + "$argv; printf '}'; echo '}'; end; ba-tool completion fish | source"},
	} {
		t.Run(shell, func(t *testing.T) {
			if _, err := exec.LookPath(shell); err != nil {
				if os.Getenv("BEALERTED_TEST_SHELLS") != "" {
					t.Fatal(err)
				}
				t.Skip(err)
			}
			process := exec.CommandContext(t.Context(), "script", "-qec", "stty cols 300; exec "+c.command, "/dev/null")
			process.Dir = work
			process.Env = append(os.Environ(), "PATH="+filepath.Join(directory, "bin")+":"+os.Getenv("PATH"), "HOME="+directory, "TERM=xterm", "PS1=> ")
			output := &safeBuffer{}
			process.Stdout, process.Stderr = output, output
			input, err := process.StdinPipe()
			if err == nil {
				err = process.Start()
			}
			if err != nil {
				t.Fatal(err)
			}
			ended := make(chan struct{})
			go func() { _ = process.Wait(); close(ended) }()
			defer func() {
				// Killed, script would leave the shell alone for a moment.
				_, _ = fmt.Fprint(input, "\x15exit\n")
				select {
				case <-ended:
				case <-time.After(5 * time.Second):
					_ = process.Process.Kill()
					<-ended
				}
				_ = input.Close()
			}()
			s := &terminal{t, input, output}
			waitFor(t, "the prompt", func() bool { return output.String() != "" })
			time.Sleep(300 * time.Millisecond)
			_, _ = fmt.Fprintf(input, "%s; echo rea''dy\n", c.prepare)
			waitFor(t, "the script", func() bool { return strings.Contains(output.String(), "ready\r") })
			for line, want := range map[string]string{
				"ba-tool lin":                            "ba-tool|lint-rules",
				"ba-tool alerts Down --sta":              "ba-tool|alerts|Down|--state",
				"ba-tool alerts --state fir":             "ba-tool|alerts|--state|firing",
				"ba-tool alerts --state=fir":             "ba-tool|alerts|--state=firing",
				"ba-tool lint-rules --disable=for,sh":    "ba-tool|lint-rules|--disable=for,short_range",
				"ba-tool check --config bea":             "ba-tool|check|--config|bealerted.yml",
				"ba-tool check --config=bea":             "ba-tool|check|--config=bealerted.yml",
				"ba-tool check my":                       "ba-tool|check|my rules.yml",
				"ba-tool check --templates sub/o":        "ba-tool|check|--templates|sub/other.yml",
				"ba-tool alerts --url http://a:1 --outp": "ba-tool|alerts|--url|http://a:1|--output",
				"ba-tool alerts 'a=\"b c\"' --output=js": "ba-tool|alerts|a=\"b c\"|--output=json",
				"ba-tool alerts --receiver bea":          "ba-tool|alerts|--receiver|bea", // Not a file.
				"../bin/ba-tool sile":                    "../bin/ba-tool|silences",
			} {
				if got := s.complete(line); got != want {
					t.Errorf("%s: %s, want %s", line, got, want)
				}
			}
			if t.Failed() {
				t.Logf("%q", output.String())
			}
		})
	}
}

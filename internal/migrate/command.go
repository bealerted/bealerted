package migrate

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
)

// The programs that bealerted replaces.
const (
	VMAlert      = "vmalert"
	Alertmanager = "alertmanager"
)

// Command is a program and its options.
type Command struct {
	Program string
	args    []string
}

// ParseCommands reads commands that -- separates.
func ParseCommands(args []string) ([]Command, error) {
	var commands []Command
	for len(args) > 0 {
		end := slices.Index(args, "--")
		if end < 0 {
			end = len(args)
		}
		if end > 0 {
			c, err := newCommand(args[:end])
			if err != nil {
				return nil, err
			}
			commands = append(commands, c)
		}
		args = args[min(end+1, len(args)):]
	}
	return commands, nil
}

func newCommand(args []string) (Command, error) {
	// Such as /usr/bin/vmalert-prod.
	name := path.Base(args[0])
	for _, program := range []string{VMAlert, Alertmanager} {
		if name == program || strings.HasPrefix(name, program+"-") && !strings.HasPrefix(name, VMAlert+"-tool") {
			return Command{Program: program, args: args[1:]}, nil
		}
	}
	// It is not shown: it may be the end of a secret.
	return Command{}, fmt.Errorf("a command must start with %s or %s", VMAlert, Alertmanager)
}

// ReadCommands reads a file with one command, or several on their own lines, as a shell would. It
// can also be the cmdline of a process, in /proc.
func ReadCommands(data string) ([]Command, error) {
	if strings.Contains(data, "\x00") {
		return ParseCommands(strings.Split(strings.TrimSuffix(data, "\x00"), "\x00"))
	}
	lines, err := split(data)
	if err != nil {
		return nil, err
	}
	var commands []Command
	for _, args := range lines {
		args[0] = strings.TrimPrefix(args[0], "ExecStart=")
		c, err := newCommand(args)
		if err != nil {
			return nil, err
		}
		commands = append(commands, c)
	}
	return commands, nil
}

// split returns the words of each line that has some.
func split(text string) ([][]string, error) {
	var (
		lines  [][]string
		words  []string
		word   strings.Builder
		inWord bool
		quote  rune
	)
	endWord := func() {
		if inWord {
			words = append(words, word.String())
			word.Reset()
			inWord = false
		}
	}
	runes := []rune(strings.ReplaceAll(text, "\r\n", "\n"))
	for i := 0; i < len(runes); i++ {
		r, next := runes[i], rune(0)
		if i+1 < len(runes) {
			next = runes[i+1]
		}
		switch {
		case r == '\\' && quote != '\'':
			i++
			if next == '\n' || next == 0 {
				continue
			}
			if quote == '"' && !strings.ContainsRune("\\\"$`", next) {
				word.WriteRune(r)
			}
			word.WriteRune(next)
			inWord = true
		case quote != '\'' && (r == '`' || r == '$' && startsExpansion(next)):
			return nil, errors.New("the command has a variable of the shell: replace it with its value")
		case r == quote:
			quote = 0
		case quote != 0:
			word.WriteRune(r)
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == '#' && !inWord:
			for i+1 < len(runes) && runes[i+1] != '\n' {
				i++
			}
		case r == '\n':
			if endWord(); len(words) > 0 {
				lines, words = append(lines, words), nil
			}
		case r == ' ' || r == '\t':
			endWord()
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, errors.New("the command has a quote without end")
	}
	if endWord(); len(words) > 0 {
		lines = append(lines, words)
	}
	return lines, nil
}

// startsExpansion recognizes shell parameters and substitutions after a dollar sign.
func startsExpansion(next rune) bool {
	return next >= 'A' && next <= 'Z' || next >= 'a' && next <= 'z' || next >= '0' && next <= '9' ||
		strings.ContainsRune("_{(@*#?$!-", next)
}

// option is one that is given. The name has no dash.
type option struct{ name, value string }

// options reads the options of a command. A switch has no value after it, but can have one with =.
func (c Command) options(isSwitch func(name string) bool) ([]option, error) {
	var list []option
	for i := 0; i < len(c.args); i++ {
		arg := c.args[i]
		name := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
		if name == arg || name == "" {
			return nil, fmt.Errorf("%s: the argument %d is not an option", c.Program, i+1)
		}
		name, value, hasValue := strings.Cut(name, "=")
		switch next := i + 1; {
		case hasValue:
		case isSwitch(name):
			value = "true"
		case next < len(c.args) && (known(c.Program, name) || !strings.HasPrefix(c.args[next], "-")):
			value = c.args[next]
			i++
		case known(c.Program, name):
			return nil, fmt.Errorf("%s: -%s needs a value", c.Program, name)
		default:
			value = "true"
		}
		list = append(list, option{name, value})
	}
	return list, nil
}

func known(program, name string) bool {
	if program == VMAlert {
		return vmalertUsed[name]
	}
	return alertmanagerUsed[name]
}

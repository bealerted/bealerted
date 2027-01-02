package channels

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	amtemplate "github.com/prometheus/alertmanager/template"
	commoncfg "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/dispatch"
)

// message is a notification to write with the templates of a channel.
type message struct {
	dispatch.Notification
	data     *amtemplate.Data
	template *amtemplate.Template
	log      *slog.Logger
	// content replaces the one of a webhook. It is nil for the alerts.
	content any
	// err is the first error of a template.
	err error
	// refused is the error of a recipient that never gets the message, even if others have it.
	refused error
	// once is for a text that nobody must receive twice: it is not sent again if it may already be.
	once bool
}

func newMessage(t *amtemplate.Template, n dispatch.Notification, log *slog.Logger) *message {
	m := &message{Notification: n, template: t, log: log}
	m.setData()
	return m
}

// setData gives the alerts to the templates.
func (m *message) setData() {
	m.data = m.template.Data(m.Receiver, m.GroupLabels, m.RouteLabels, string(m.Reason), m.Alerts...)
	amtemplate.MarkRouteLabelsRendered(m.data)
}

// text expands a template. After an error, it returns nothing.
func (m *message) text(template string) string {
	return m.expand(template, m.template.ExecuteTextString)
}

func (m *message) html(template string) string {
	return m.expand(template, m.template.ExecuteHTMLString)
}

func (m *message) expand(template string, execute func(string, any) (string, error)) string {
	if m.err != nil {
		return ""
	}
	text, err := execute(template, m.data)
	if err != nil {
		m.err = fmt.Errorf("invalid template: %w", err)
		return ""
	}
	return text
}

// secret returns a value of the configuration or of a file, which may be a template.
// Errors do not show it.
func (m *message) secret(value commoncfg.Secret, file string) (string, error) {
	text, err := secret(value, file)
	if err != nil || !strings.Contains(text, "{{") {
		return text, err
	}
	if text, err = m.template.ExecuteTextString(text, m.data); err != nil {
		return "", errors.New("invalid template in a key")
	}
	return strings.TrimSpace(text), nil
}

// texts expands the values of a mapping.
func (m *message) texts(templates map[string]string) map[string]string {
	all := make(map[string]string, len(templates))
	for name, text := range templates {
		all[name] = m.text(text)
	}
	return all
}

// value expands all the texts of a value. A text that is a number, a list or a mapping
// once expanded becomes one.
func (m *message) value(v any) (any, error) {
	return amtemplate.DeepCopyWithTemplate(v, func(text string) (string, error) { return m.text(text), m.err })
}

// firing tells whether at least one alert is active.
func (m *message) firing() bool { return m.data.Status == string(model.AlertFiring) }

// groupID identifies the group for a server, like Alertmanager: an incident that it
// opened can be closed.
func (m *message) groupID() string { return fmt.Sprintf("%x", sha256.Sum256([]byte(m.GroupKey))) }

const ellipsis = "…"

// shorten limits a text to a number of characters: the servers refuse longer ones.
func (m *message) shorten(what, text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	m.log.Warn("the text is too long and is cut", "text", what, "max_characters", limit)
	return string([]rune(text)[:limit-1]) + ellipsis
}

// shortenBytes limits a text to a number of bytes.
func (m *message) shortenBytes(what, text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	m.log.Warn("the text is too long and is cut", "text", what, "max_bytes", limit)
	end := limit - len(ellipsis)
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + ellipsis
}

// shortenJSON limits a text to a number of bytes once it is in the JSON of a request that is plain: a quote or a
// new line takes two of them.
func (m *message) shortenJSON(what, text string, limit int) string {
	size, end := 0, 0
	for i, r := range text {
		switch {
		case r == '"' || r == '\\' || r == '\n' || r == '\r' || r == '\t' || r == '\b' || r == '\f':
			size += 2
		case r < ' ' || r == '\u2028' || r == '\u2029' || r == utf8.RuneError:
			size += 6
		default:
			size += utf8.RuneLen(r)
		}
		if size > limit {
			m.log.Warn("the text is too long and is cut", "text", what, "max_bytes", limit)
			return text[:end] + ellipsis
		}
		if size <= limit-len(ellipsis) {
			_, width := utf8.DecodeRuneInString(text[i:])
			end = i + width
		}
	}
	return text
}

// color chooses a color from the status of the alerts.
func color[T any](m *message, firing, resolved T) T {
	if m.firing() {
		return firing
	}
	return resolved
}

// field is a table cell of Slack and Rocket.Chat.
type field struct {
	Title string `json:"title,omitempty"`
	Value string `json:"value,omitempty"`
	Short bool   `json:"short"`
}

func (m *message) fields(list []alertmanager.Field, short bool) []field {
	var all []field
	for _, f := range list {
		one := field{m.text(f.Title), m.text(f.Value), short}
		if f.Short != nil {
			one.Short = *f.Short
		}
		all = append(all, one)
	}
	return all
}

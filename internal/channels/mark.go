package channels

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/dispatch"
)

// fallbackLabel is the label of the route that tells the templates and the webhooks for which
// receiver a fallback is used.
const fallbackLabel = "fallback_for"

// maxMarked is how many alerts the start of a message names.
const maxMarked = 3

// marked returns the channel and the notification with a text that tells what is special: the
// receiver whose fallback is used, and the alerts that became unstable or stable. The results are
// those of the same channel.
func (s *Set) marked(e *entry, n dispatch.Notification) (*entry, dispatch.Notification, error) {
	if n.FallbackFor != "" {
		n.RouteLabels = maps.Clone(n.RouteLabels)
		if n.RouteLabels == nil {
			n.RouteLabels = model.LabelSet{}
		}
		n.RouteLabels[fallbackLabel] = model.LabelValue(n.FallbackFor)
	}
	text := markOf(n)
	if text == "" {
		return e, n, nil
	}
	n.Channel.Config = withMark(e.settings, text)
	sender, err := newSender(n.Channel, s.agent)
	return &entry{sender, e.settings, e.counters, e.last, e.events}, n, err
}

// markOf returns the text at the start of a notification, or nothing.
func markOf(n dispatch.Notification) string {
	text := ""
	if n.FallbackFor != "" {
		text = "[Fallback for " + n.FallbackFor + "] "
	}
	if len(n.Unstable) > 0 {
		text += "[Unstable: " + names(n.Unstable) + "] "
	}
	if len(n.Calm) > 0 {
		text += "[Stable again: " + names(n.Calm) + "] "
	}
	return text
}

// names returns the names of the first alerts, each one once.
func names(alerts []*alert.Alert) string {
	var list []string
	for _, a := range alerts {
		if name := cmp.Or(a.Name(), "alert without name"); !slices.Contains(list, name) {
			list = append(list, name)
		}
	}
	if more := len(list) - maxMarked; more > 0 {
		list = append(list[:maxMarked], fmt.Sprintf("and %d more", more))
	}
	return strings.Join(list, ", ")
}

// withMark returns the settings of a channel, whose title or message starts with a text. A webhook
// has it in the labels of the route or in the annotations, as its content may have any form.
func withMark(config any, text string) any {
	// It is written as a text of a template: its own braces must not be one.
	mark := "{{ " + strconv.Quote(text) + " }}"
	switch c := config.(type) {
	case alertmanager.Discord:
		c.Title = mark + c.Title
		return c
	case alertmanager.Email:
		c.Headers = maps.Clone(c.Headers)
		if c.Headers == nil {
			c.Headers = map[string]string{}
		}
		c.Headers["Subject"] = mark + cmp.Or(c.Headers["Subject"], defaultSubject)
		return c
	case alertmanager.Jira:
		c.Summary.Template = mark + c.Summary.Template
		if own, ok := c.Fields["summary"].(string); ok {
			c.Fields = maps.Clone(c.Fields)
			c.Fields["summary"] = mark + own
		}
		return c
	case alertmanager.Mattermost:
		if len(c.Attachments) > 0 {
			c.Text = mark + c.Text
		} else {
			c.Title = mark + c.Title
		}
		c.Fallback = mark + c.Fallback
		return c
	case alertmanager.MSTeams:
		c.Title, c.Summary = mark+c.Title, mark+c.Summary
		return c
	case alertmanager.Opsgenie:
		c.Message = mark + c.Message
		return c
	case alertmanager.PagerDuty:
		c.Description = mark + c.Description
		return c
	case alertmanager.Pushover:
		c.Title = mark + c.Title
		return c
	case alertmanager.RocketChat:
		c.Title = mark + c.Title
		return c
	case alertmanager.Slack:
		c.Title, c.Fallback = mark+c.Title, mark+c.Fallback
		return c
	case alertmanager.SNS:
		if c.PhoneNumber != "" {
			c.Message = mark + c.Message
		} else {
			c.Subject = mark + c.Subject
		}
		return c
	case alertmanager.Telegram:
		// It is a plain text in the middle of a markup: Telegram refuses the whole message if a character of
		// the markup is alone. In HTML, the template escapes it.
		switch c.ParseMode {
		case "Markdown":
			text = escape(text, "_*`[")
		case "MarkdownV2":
			text = escape(text, "\\_*[]()~`>#+-=|{}.!")
		}
		c.Message = "{{ " + strconv.Quote(text) + " }}" + c.Message
		return c
	case alertmanager.VictorOps:
		c.EntityDisplayName, c.StateMessage = mark+c.EntityDisplayName, mark+c.StateMessage
		return c
	case alertmanager.Webex:
		c.Message = mark + c.Message
		return c
	case alertmanager.WeChat:
		c.Message = mark + c.Message
		return c
	case alertmanager.Apprise:
		c.Title = mark + c.Title
		return c
	case alertmanager.DingTalk:
		c.Title = mark + c.Title
		return c
	case alertmanager.Feishu:
		c.Title = mark + c.Title
		return c
	case alertmanager.GoogleChat:
		c.Text = mark + c.Text
		return c
	case alertmanager.Gotify:
		c.Title = mark + c.Title
		return c
	case alertmanager.Line:
		c.Message = mark + c.Message
		return c
	case alertmanager.Matrix:
		c.Text = mark + c.Text
		if c.HTML != "" {
			c.HTML = mark + c.HTML
		}
		return c
	case alertmanager.NextcloudTalk:
		c.Message = mark + c.Message
		return c
	case alertmanager.Ntfy:
		c.Title = mark + c.Title
		return c
	case alertmanager.Signal:
		c.Message = mark + c.Message
		return c
	case alertmanager.SMS:
		c.Message = mark + c.Message
		return c
	case alertmanager.Zulip:
		c.Message = mark + c.Message
		return c
	}
	return config // The webhooks and incident.io.
}

// escape puts a backslash before some characters.
func escape(text, characters string) string {
	var b strings.Builder
	for _, r := range text {
		if strings.ContainsRune(characters, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

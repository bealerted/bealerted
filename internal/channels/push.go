package channels

import (
	"cmp"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	amtemplate "github.com/prometheus/alertmanager/template"

	"github.com/bealerted/bealerted/internal/alertmanager"
)

type webhook struct {
	alertmanager.Webhook
	poster
}

func (c webhook) prepare(m *message) (attempt, error) {
	total := len(m.Alerts)
	if c.MaxAlerts > 0 && uint64(total) > c.MaxAlerts {
		m.Alerts = m.Alerts[:c.MaxAlerts]
		m.setData()
	}
	to, err := secret(c.URL, c.URLFile)
	if err != nil {
		return nil, err
	}
	// The format of Alertmanager.
	var body any = struct {
		*amtemplate.Data
		Version         string `json:"version"`
		GroupKey        string `json:"groupKey"`
		TruncatedAlerts int    `json:"truncatedAlerts"`
	}{m.data, "4", m.GroupKey, total - len(m.Alerts)}
	if m.content != nil {
		body = m.content
	} else if c.Payload != nil {
		if body, err = m.value(c.Payload); err != nil {
			return nil, fmt.Errorf("invalid payload: %w", err)
		}
	}
	return c.request(request{address: m.text(to), body: body})
}

type gotify struct {
	alertmanager.Gotify
	poster
}

func (c gotify) prepare(m *message) (attempt, error) {
	token, err := secret(c.Token, c.TokenFile)
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(m.text(c.Priority))
	priority, err := strconv.ParseUint(text, 10, 31)
	if err != nil && m.content != nil {
		priority = 5 // The default one: a digest or a summary may not have the labels of the template.
	} else if err != nil {
		return nil, fmt.Errorf("invalid priority %q, want a positive number", text)
	}
	extras := object{}
	if c.Markdown {
		extras["client::display"] = object{"contentType": "text/markdown"}
	}
	if link := m.text(c.ClickURL); link != "" {
		extras["client::notification"] = object{"click": object{"url": link}}
	}
	return c.request(request{
		address: c.URL.JoinPath("message").String(),
		headers: map[string]string{"X-Gotify-Key": token},
		body: struct {
			Title    string `json:"title"`
			Message  string `json:"message"`
			Priority uint64 `json:"priority"`
			Extras   object `json:"extras,omitempty"`
		}{m.text(c.Title), m.text(c.Message), priority, extras},
	})
}

type ntfy struct {
	alertmanager.Ntfy
	poster
}

var ntfyPriorities = map[string]int{
	"1": 1, "2": 2, "3": 3, "4": 4, "5": 5, "min": 1, "low": 2, "default": 3, "high": 4, "max": 5, "urgent": 5,
}

const (
	// maxNtfyMessage is the size from which ntfy turns a message into a file.
	maxNtfyMessage = 4096
	// maxNtfyJSON keeps the whole request under 8 KB: ntfy refuses it above.
	maxNtfyJSON = 5500
)

func (c ntfy) prepare(m *message) (attempt, error) {
	text := strings.TrimSpace(m.text(c.Priority))
	priority, exists := ntfyPriorities[text]
	if !exists && m.content != nil {
		priority = ntfyPriorities["default"]
	} else if !exists {
		return nil, fmt.Errorf("invalid priority %q, want 1 to 5, min, low, default, high or max", text)
	}
	return c.request(request{address: c.URL.String(), plain: true, body: struct {
		Topic    string   `json:"topic"`
		Title    string   `json:"title,omitempty"`
		Message  string   `json:"message"`
		Priority int      `json:"priority"`
		Tags     []string `json:"tags,omitempty"`
		Click    string   `json:"click,omitempty"`
		Icon     string   `json:"icon,omitempty"`
		Markdown bool     `json:"markdown,omitempty"`
	}{
		m.text(c.Topic), m.shorten("title", m.text(c.Title), 250), m.shortenJSON("message", m.shortenBytes("message", m.text(c.Message), maxNtfyMessage), maxNtfyJSON), priority, split(m.text(c.Tags)),
		m.text(c.ClickURL), m.text(c.IconURL), c.Markdown,
	}})
}

type pushover struct {
	alertmanager.Pushover
	poster
}

const pushoverAddress = "https://api.pushover.net/1/messages.json"

func (c pushover) prepare(m *message) (attempt, error) {
	user, err := m.secret(c.UserKey, c.UserKeyFile)
	if err != nil {
		return nil, err
	}
	token, err := m.secret(c.Token, c.TokenFile)
	if err != nil {
		return nil, err
	}
	inSeconds := func(d time.Duration) string { return strconv.FormatInt(int64(d.Seconds()), 10) }
	form := url.Values{
		"token": {token}, "user": {user}, "priority": {m.text(c.Priority)}, "retry": {inSeconds(c.Retry)}, "expire": {inSeconds(c.Expire)},
		"title": {m.shorten("title", m.text(c.Title), 250)}, "url": {m.shorten("url", m.text(c.URL), 512)},
		"url_title": {m.text(c.URLTitle)}, "device": {m.text(c.Device)}, "sound": {m.text(c.Sound)},
	}
	text := ""
	if c.HTML {
		text = m.html(c.Message)
		form.Set("html", "1")
	} else {
		text = m.text(c.Message)
	}
	// Pushover refuses an empty message.
	form.Set("message", cmp.Or(strings.TrimSpace(m.shorten("message", text, 1024)), "(no details)"))
	if c.Monospace {
		form.Set("monospace", "1")
	}
	if c.TTL >= time.Second {
		form.Set("ttl", inSeconds(c.TTL))
	}
	return c.request(request{address: pushoverAddress, body: form, refused: func(r reply) error {
		// Too many requests means that the messages of the month are used.
		f := refusal(r)
		f.permanent = r.status/100 != 5
		return f
	}})
}

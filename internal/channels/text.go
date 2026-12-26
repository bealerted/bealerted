package channels

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync/atomic"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/digest"
	"github.com/bealerted/bealerted/internal/dispatch"
)

// The texts, which are already written: they are not templates.
const (
	textTitle   = `{{ .CommonAnnotations.title }}`
	textText    = `{{ .CommonAnnotations.text }}`
	textMessage = textTitle + "\n\n" + textText
	textHTML    = `{{ .CommonAnnotations.html | safeHtml }}`
	textURL     = `{{ .CommonAnnotations.url }}`
)

// SendDigest sends a digest to a channel, and tries again until the context is done or the server
// refuses it. It is not in the counters of the notifications.
func (s *Set) SendDigest(ctx context.Context, receiver string, channel alertmanager.Channel, r digest.Message) error {
	_, err := s.sendText(ctx, receiver, channel, "digest", text{
		name:  r.Data.Name,
		title: r.Title, text: r.Text, html: r.HTML, url: r.Data.URL, topic: "Digests", tag: "bar_chart",
		key: fmt.Sprintf("digest/%q/%d", r.Data.Name, r.Data.To.UnixNano()),
		content: struct {
			Version string `json:"version"`
			Type    string `json:"type"`
			Title   string `json:"title"`
			Text    string `json:"text"`
			digest.Data
		}{"1", "digest", r.Title, r.Text, r.Data},
	})
	return err
}

// Text is a message that has nothing to do with an alert.
type Text struct {
	Title string `json:"title"`
	Text  string `json:"text"`
	// URL is an address to know more. It may be empty.
	URL string `json:"url"`
	// Details are only for the webhooks.
	Details map[string]string `json:"details"`
}

// doubt is an error after which some people may have the message.
type doubt struct{ error }

func (d *doubt) Unwrap() error { return d.error }

// MaybeSent tells whether the message may be sent, despite an error of SendText.
func MaybeSent(err error) bool { return errors.As(err, new(*doubt)) }

// SendText sends a message to a channel. Unlike a digest, it is only tried again if it is certain
// that nobody has it. If only some of the recipients have it, this is not an error, as they would
// get it again: missed tells why.
func (s *Set) SendText(ctx context.Context, receiver string, channel alertmanager.Channel, m Text) (missed, err error) {
	name := rand.Text()
	body, page := withLink(channel.Config, m.Text, m.URL)
	return s.sendText(ctx, receiver, channel, "message", text{
		name:  name,
		title: m.Title, text: body, html: page, url: m.URL, once: true, topic: "Messages", tag: "speech_balloon",
		key: "message/" + name,
		content: struct {
			Version string `json:"version"`
			Type    string `json:"type"`
			Text
		}{"1", "message", m},
	})
}

// text is a content already written, without any alert.
type text struct {
	// name is for the log.
	name                   string
	title, text, html, url string
	// topic and tag are for the channels that have some, and key for those that gather messages.
	topic, tag, key string
	// content is for the webhooks.
	content any
	// once tells that nobody must receive it twice.
	once bool
}

// hasLink tells whether a channel has its own place for the address of a text: see withText.
func hasLink(config any) bool {
	switch config.(type) {
	case alertmanager.Mattermost, alertmanager.Pushover, alertmanager.RocketChat, alertmanager.Slack,
		alertmanager.Webhook, alertmanager.Gotify, alertmanager.Ntfy:
		return true
	}
	return false
}

func (s *Set) sendText(ctx context.Context, receiver string, channel alertmanager.Channel, kind string, t text) (missed, err error) {
	log := s.log.With(kind, t.name, "receiver", receiver, "channel", channel.String())
	settings, sender, m, err := s.written(dispatch.Notification{
		Receiver: receiver, Channel: channel, GroupKey: t.key,
		GroupLabels: model.LabelSet{}, RouteLabels: model.LabelSet{}, Memory: map[string]string{},
	}, t, log)
	if err != nil {
		return nil, err
	}
	e := &entry{sender, settings, &counters{}, &last{changes: &atomic.Uint64{}}, &events{}}
	attempts, problem, err := e.deliver(ctx, m)
	if errors.As(problem, new(*partial)) {
		return problem, err
	}
	if err != nil && t.once && attempts > 0 && (uncertain(err) || uncertain(m.refused)) {
		err = &doubt{err}
	}
	return m.refused, err
}

// written prepares a message whose texts are already written, with the settings of a channel.
func (s *Set) written(n dispatch.Notification, t text, log *slog.Logger) (settings any, sender sender, m *message, err error) {
	if settings, err = withText(n.Channel.Config, t.topic, t.tag); err != nil {
		return nil, nil, nil, err
	}
	n.Channel.Config = settings
	if sender, err = newSender(n.Channel, s.agent); err != nil {
		return nil, nil, nil, err
	}
	m = newMessage(s.template, n, log)
	m.data.CommonAnnotations = map[string]string{"title": t.title, "text": t.text, "html": t.html, "url": t.url}
	m.content, m.once = t.content, t.once
	return settings, sender, m, nil
}

// withText returns the settings of a channel, with a text already written in place of those of the
// alerts. Who receives it, and what does not depend on the alerts, does not change.
func withText(config any, topic, tag string) (any, error) {
	switch c := config.(type) {
	case alertmanager.Discord:
		c.Content, c.Title, c.Message = "", textTitle, textText
		return c, nil
	case alertmanager.Email:
		c.Headers = maps.Clone(c.Headers)
		if c.Headers == nil {
			c.Headers = map[string]string{}
		}
		c.Headers["Subject"], c.Text, c.HTML, c.ThreadByDate = textTitle, textText, textHTML, ""
		return c, nil
	case alertmanager.Mattermost:
		c.Text, c.Card, c.Attachments, c.Priority = "", "", nil, alertmanager.MattermostPriority{}
		c.MattermostAttachment = alertmanager.MattermostAttachment{Fallback: textTitle, Title: textTitle, TitleLink: textURL, Text: textText}
		return c, nil
	case alertmanager.MSTeams:
		c.Title, c.Summary, c.Text = textTitle, textTitle, textText
		return c, nil
	case alertmanager.Pushover:
		c.Title, c.Message, c.HTML, c.URL, c.URLTitle = textTitle, textText, false, textURL, ""
		return c, nil
	case alertmanager.RocketChat:
		c.Title, c.TitleLink, c.Text, c.MessageText, c.ImageURL, c.ThumbURL, c.Fields, c.Actions = textTitle, textURL, textText, "", "", "", nil, nil
		return c, nil
	case alertmanager.Slack:
		c.Title, c.TitleLink, c.Pretext, c.Text, c.MessageText, c.Footer = textTitle, textURL, "", textText, "", ""
		c.Fallback, c.CallbackID, c.ImageURL, c.ThumbURL, c.Fields, c.Actions = textTitle, "", "", "", nil, nil
		c.UpdateMessage, c.PostUpdatesToThread = false, false
		return c, nil
	case alertmanager.SNS:
		c.Subject, c.Message = textTitle, textText
		if c.PhoneNumber != "" {
			c.Subject, c.Message = "", textMessage
		}
		return c, nil
	case alertmanager.Telegram:
		c.Message, c.ParseMode = textMessage, ""
		return c, nil
	case alertmanager.Webex:
		c.Message = textMessage
		return c, nil
	case alertmanager.Webhook:
		return c, nil // It gets the data.
	case alertmanager.WeChat:
		c.Message = textMessage
		return c, nil
	case alertmanager.Apprise:
		c.Title, c.Message, c.Type = textTitle, textText, "info"
		if c.Format == "html" {
			c.Message = textHTML
		}
		return c, nil
	case alertmanager.DingTalk:
		c.Title, c.Message, c.Mentions = textTitle, textText, ""
		return c, nil
	case alertmanager.Feishu:
		c.Title, c.Message, c.Color = textTitle, textText, "blue"
		return c, nil
	case alertmanager.GoogleChat:
		c.Text, c.ThreadKey = textMessage, ""
		return c, nil
	case alertmanager.Gotify:
		c.Title, c.Message, c.ClickURL = textTitle, textText, textURL
		return c, nil
	case alertmanager.Line:
		c.Message = textMessage
		return c, nil
	case alertmanager.Matrix:
		c.Text = textMessage
		if c.HTML != "" {
			c.HTML = "<p><b>" + textTitle + "</b></p>" + textHTML
		}
		return c, nil
	case alertmanager.NextcloudTalk:
		c.Message = textMessage
		return c, nil
	case alertmanager.Ntfy:
		c.Title, c.Message, c.Tags, c.ClickURL = textTitle, textText, tag, textURL
		return c, nil
	case alertmanager.Signal:
		c.Message, c.Styled = textMessage, false
		return c, nil
	case alertmanager.SMS:
		c.Message = textMessage
		return c, nil
	case alertmanager.Zulip:
		c.Topic, c.Message = topic, "**"+textTitle+"**\n\n"+textText
		return c, nil
	}
	return nil, fmt.Errorf("the channel %T cannot have a message", config)
}

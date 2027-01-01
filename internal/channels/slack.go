package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bealerted/bealerted/internal/alertmanager"
)

type slack struct {
	alertmanager.Slack
	poster
}

type slackConfirmation struct {
	Text        string `json:"text,omitempty"`
	Title       string `json:"title,omitempty"`
	OkText      string `json:"ok_text,omitempty"`
	DismissText string `json:"dismiss_text,omitempty"`
}

type slackAction struct {
	Type    string             `json:"type,omitempty"`
	Text    string             `json:"text,omitempty"`
	URL     string             `json:"url,omitempty"`
	Style   string             `json:"style,omitempty"`
	Name    string             `json:"name,omitempty"`
	Value   string             `json:"value,omitempty"`
	Confirm *slackConfirmation `json:"confirm,omitempty"`
}

type slackAttachment struct {
	Title      string        `json:"title,omitempty"`
	TitleLink  string        `json:"title_link,omitempty"`
	Pretext    string        `json:"pretext,omitempty"`
	Text       string        `json:"text"`
	Fallback   string        `json:"fallback"`
	CallbackID string        `json:"callback_id"`
	Fields     []field       `json:"fields,omitempty"`
	Actions    []slackAction `json:"actions,omitempty"`
	ImageURL   string        `json:"image_url,omitempty"`
	ThumbURL   string        `json:"thumb_url,omitempty"`
	Footer     string        `json:"footer"`
	Color      string        `json:"color,omitempty"`
	MrkdwnIn   []string      `json:"mrkdwn_in"`
}

type slackMessage struct {
	Channel     string            `json:"channel,omitempty"`
	Timestamp   string            `json:"ts,omitempty"`
	Thread      string            `json:"thread_ts,omitempty"`
	Username    string            `json:"username,omitempty"`
	IconEmoji   string            `json:"icon_emoji,omitempty"`
	IconURL     string            `json:"icon_url,omitempty"`
	LinkNames   bool              `json:"link_names,omitempty"`
	Text        string            `json:"text,omitempty"`
	Attachments []slackAttachment `json:"attachments"`
}

// The names of what is kept about the first message of a group.
const (
	slackChannel   = "slack_channel"
	slackTimestamp = "slack_ts"
)

func (c slack) prepare(m *message) (attempt, error) {
	to, err := address(c.APIURL, c.APIURLFile)
	if err != nil {
		return nil, err
	}
	content := c.message(m)
	if !c.UpdateMessage && !c.PostUpdatesToThread {
		return c.post(to, content, nil)
	}
	remember := func(channel, timestamp string) {
		m.Memory[slackChannel], m.Memory[slackTimestamp] = channel, timestamp
	}
	timestamp := m.Memory[slackTimestamp]
	if timestamp == "" {
		return c.post(to, content, remember)
	}

	// The group already has a message: change it, answer to it, or both.
	replacement, err := c.post(to, content, remember)
	if err != nil {
		return nil, err
	}
	content.Channel = m.Memory[slackChannel]
	update, answer := content, content
	update.Timestamp, answer.Thread = timestamp, timestamp
	var steps []attempt
	if c.UpdateMessage {
		step, err := c.post(strings.TrimSuffix(to, "chat.postMessage")+"chat.update", update, nil)
		if err != nil {
			return nil, err
		}
		steps = append(steps, step)
	}
	if c.PostUpdatesToThread {
		step, err := c.post(to, answer, nil)
		if err != nil {
			return nil, err
		}
		steps = append(steps, step)
	}
	change, gone := inOrder(steps...), false
	return func(ctx context.Context) error {
		if !gone {
			err := change(ctx)
			if gone = errors.Is(err, errSlackGone); !gone {
				return err
			}
			m.log.Warn("the first message of the group cannot be changed anymore, sending a new one", "error", err)
		}
		return replacement(ctx)
	}, nil
}

// errSlackGone means that someone deleted the message, or that it cannot change anymore.
var errSlackGone = errors.New("message not available")

var slackGone = map[string]bool{"message_not_found": true, "thread_not_found": true, "edit_window_closed": true, "cant_update_message": true}

func (c slack) message(m *message) slackMessage {
	content := slackAttachment{
		Title: m.shorten("title", m.text(c.Title), 1024), TitleLink: m.text(c.TitleLink), Pretext: m.text(c.Pretext),
		Text: m.text(c.Text), Fallback: m.text(c.Fallback), CallbackID: m.text(c.CallbackID), Fields: m.fields(c.Fields, c.ShortFields),
		ImageURL: m.text(c.ImageURL), ThumbURL: m.text(c.ThumbURL), Footer: m.text(c.Footer), Color: m.text(c.Color), MrkdwnIn: c.MrkdwnIn,
	}
	if len(content.MrkdwnIn) == 0 {
		content.MrkdwnIn = []string{"fallback", "pretext", "text"}
	}
	for _, a := range c.Actions {
		one := slackAction{
			Type: m.text(a.Type), Text: m.text(a.Text), URL: m.text(a.URL), Style: m.text(a.Style), Name: m.text(a.Name), Value: m.text(a.Value),
		}
		if a.Confirm != nil {
			one.Confirm = &slackConfirmation{m.text(a.Confirm.Text), m.text(a.Confirm.Title), m.text(a.Confirm.OkText), m.text(a.Confirm.DismissText)}
		}
		content.Actions = append(content.Actions, one)
	}
	return slackMessage{
		Channel: m.text(c.Channel), Username: m.text(c.Username), IconEmoji: m.text(c.IconEmoji), IconURL: m.text(c.IconURL),
		LinkNames: c.LinkNames, Text: m.text(c.MessageText), Attachments: []slackAttachment{content},
	}
}

// slackTemporary has the errors that Slack gives with a successful status, although they
// may not last.
var slackTemporary = map[string]bool{
	"ratelimited": true, "rate_limited": true, "internal_error": true, "fatal_error": true, "service_unavailable": true, "request_timeout": true,
}

// post sends a message. The API of Slack gives its channel and its timestamp, which
// identify it.
func (c slack) post(to string, content slackMessage, sent func(channel, timestamp string)) (attempt, error) {
	return c.request(request{address: to, body: content, accept: func(r reply) error {
		if !strings.HasPrefix(r.header.Get("Content-Type"), "application/json") {
			if string(r.body) != "ok" { // The answer of a webhook.
				return permanent(fmt.Errorf("refused by Slack: %.300s", r.body))
			}
			return nil
		}
		var answer struct {
			OK      bool
			Error   string
			Channel string
			TS      string
		}
		if err := json.Unmarshal(r.body, &answer); err != nil {
			return errors.New("the answer is not the one of Slack")
		}
		if !answer.OK {
			err := fmt.Errorf("refused by Slack for the channel %q: %s", content.Channel, answer.Error)
			if slackGone[answer.Error] {
				err = fmt.Errorf("%w (%w)", err, errSlackGone)
			}
			return &failure{
				error:     err,
				permanent: !slackTemporary[answer.Error],
				// Its documentation says that a part of the work may be done.
				uncertain: answer.Error == "internal_error" || answer.Error == "fatal_error",
			}
		}
		if sent != nil && answer.TS != "" && answer.Channel != "" {
			sent(answer.Channel, answer.TS)
		}
		return nil
	}})
}

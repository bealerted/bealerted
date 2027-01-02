package channels

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/bealerted/bealerted/internal/alertmanager"
)

type object map[string]any

type discord struct {
	alertmanager.Discord
	poster
}

func (c discord) prepare(m *message) (attempt, error) {
	type embed struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Color       int    `json:"color"`
	}
	to, err := address(c.WebhookURL, c.WebhookURLFile)
	if err != nil {
		return nil, err
	}
	// https://discord.com/developers/docs/resources/message#embed-object-embed-limits
	return c.request(request{address: to, body: struct {
		Content   string  `json:"content"`
		Embeds    []embed `json:"embeds"`
		Username  string  `json:"username,omitempty"`
		AvatarURL string  `json:"avatar_url,omitempty"`
	}{
		Content: m.shorten("content", m.text(c.Content), 2000),
		Embeds: []embed{{
			Title:       m.shorten("title", m.text(c.Title), 256),
			Description: m.shorten("message", m.text(c.Message), 4096),
			Color:       color(m, 0x992D22, 0x2ECC71),
		}},
		Username: c.Username, AvatarURL: c.AvatarURL,
	}})
}

// maxTeamsText keeps a message under the limit of Teams, which is 28 KB with the rest.
const maxTeamsText = 20_000

// teamsConnector sends to the old connectors of Microsoft Teams.
type teamsConnector struct {
	alertmanager.MSTeams
	poster
}

func (c teamsConnector) prepare(m *message) (attempt, error) {
	to, err := address(c.WebhookURL, c.WebhookURLFile)
	if err != nil {
		return nil, err
	}
	return c.request(request{
		address: to,
		plain:   true,
		body: object{
			"@context": "http://schema.org/extensions", "type": "MessageCard",
			"title": m.text(c.Title), "summary": m.text(c.Summary), "text": m.shortenJSON("text", m.text(c.Text), maxTeamsText),
			"themeColor": color(m, "8C1A1A", "2DC72D"),
		},
		// A connector may tell that Teams failed with a successful status.
		accept: func(r reply) error {
			if bytes.Contains(r.body, []byte("Microsoft Teams endpoint returned HTTP error")) {
				return fmt.Errorf("refused by Teams: %.300s", r.body)
			}
			return nil
		},
	})
}

// teamsWorkflow sends to the workflows of Microsoft Teams.
type teamsWorkflow struct {
	alertmanager.MSTeams
	poster
}

func (c teamsWorkflow) prepare(m *message) (attempt, error) {
	to, err := address(c.WebhookURL, c.WebhookURLFile)
	if err != nil {
		return nil, err
	}
	return c.request(request{address: to, plain: true, body: object{
		"type": "message",
		"attachments": []object{{
			"contentType": "application/vnd.microsoft.card.adaptive",
			"contentUrl":  nil,
			"content": object{
				"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
				"type":    "AdaptiveCard",
				"version": "1.2",
				"body": []object{
					{
						"type": "TextBlock", "text": m.text(c.Title), "weight": "Bolder", "size": "Medium", "wrap": true,
						"style": "heading", "color": color(m, "Attention", "Good"),
					},
					{"type": "TextBlock", "text": m.shortenJSON("text", m.text(c.Text), maxTeamsText), "wrap": true},
				},
				"msteams": object{"width": "full"},
			},
		}},
	}})
}

type googleChat struct {
	alertmanager.GoogleChat
	poster
}

func (c googleChat) prepare(m *message) (attempt, error) {
	to, err := address(c.WebhookURL, c.WebhookURLFile)
	if err != nil {
		return nil, err
	}
	content := object{"text": m.shorten("text", m.text(c.Text), 4096)}
	if key := m.text(c.ThreadKey); key != "" {
		content["thread"] = object{"threadKey": key}
		u, err := url.Parse(to)
		if err != nil {
			return nil, errAddress
		}
		// Without this option, the key is ignored.
		u.RawQuery = strings.TrimPrefix(u.RawQuery+"&messageReplyOption=REPLY_MESSAGE_FALLBACK_TO_NEW_THREAD", "&")
		to = u.String()
	}
	return c.request(request{address: to, body: content})
}

type rocketChat struct {
	alertmanager.RocketChat
	poster
}

type rocketChatAction struct {
	Type               string `json:"type"`
	Text               string `json:"text,omitempty"`
	URL                string `json:"url,omitempty"`
	ImageURL           string `json:"image_url,omitempty"`
	IsWebView          bool   `json:"is_webview"`
	WebviewHeightRatio string `json:"webview_height_ratio,omitempty"`
	Msg                string `json:"msg,omitempty"`
	MsgInChatWindow    bool   `json:"msg_in_chat_window"`
	MsgProcessingType  string `json:"msg_processing_type,omitempty"`
}

type rocketChatAttachment struct {
	Title     string             `json:"title,omitempty"`
	TitleLink string             `json:"title_link,omitempty"`
	Text      string             `json:"text,omitempty"`
	ImageURL  string             `json:"image_url,omitempty"`
	ThumbURL  string             `json:"thumb_url,omitempty"`
	Color     string             `json:"color,omitempty"`
	Fields    []field            `json:"fields,omitempty"`
	Actions   []rocketChatAction `json:"actions,omitempty"`
}

func (c rocketChat) prepare(m *message) (attempt, error) {
	user, err := secret(c.TokenID, c.TokenIDFile)
	if err != nil {
		return nil, err
	}
	token, err := secret(c.Token, c.TokenFile)
	if err != nil {
		return nil, err
	}
	content := rocketChatAttachment{
		Title: m.shorten("title", m.text(c.Title), 1024), TitleLink: m.text(c.TitleLink), Text: m.text(c.Text),
		ImageURL: m.text(c.ImageURL), ThumbURL: m.text(c.ThumbURL), Color: m.text(c.Color), Fields: m.fields(c.Fields, c.ShortFields),
	}
	for _, a := range c.Actions {
		content.Actions = append(content.Actions, rocketChatAction{
			Type: "button", Text: m.text(a.Text), URL: m.text(a.URL), ImageURL: a.ImageURL, IsWebView: a.IsWebView,
			WebviewHeightRatio: a.WebviewHeightRatio, Msg: m.text(a.Msg), MsgInChatWindow: a.MsgInChatWindow, MsgProcessingType: a.MsgProcessingType,
		})
	}
	return c.request(request{
		address: c.APIURL.JoinPath("api/v1/chat.postMessage").String(),
		headers: map[string]string{"X-User-Id": user, "X-Auth-Token": token},
		body: struct {
			Channel     string                 `json:"channel,omitempty"`
			Text        string                 `json:"text,omitempty"`
			Emoji       string                 `json:"emoji,omitempty"`
			Avatar      string                 `json:"avatar,omitempty"`
			Attachments []rocketChatAttachment `json:"attachments"`
		}{m.text(c.Channel), m.text(c.MessageText), m.text(c.Emoji), m.text(c.IconURL), []rocketChatAttachment{content}},
		accept: func(r reply) error {
			var answer struct {
				Success bool
				Error   string
			}
			if err := json.Unmarshal(r.body, &answer); err != nil {
				return errors.New("the answer is not the one of a Rocket.Chat server")
			}
			if !answer.Success {
				return permanent(fmt.Errorf("refused by Rocket.Chat: %s", answer.Error))
			}
			return nil
		},
	})
}

type webex struct {
	alertmanager.Webex
	poster
}

// maxWebexText is the number of bytes of a message that Webex accepts.
const maxWebexText = 7439

func (c webex) prepare(m *message) (attempt, error) {
	return c.request(request{address: c.APIURL.String(), body: object{
		"roomId": m.text(c.RoomID), "markdown": m.shortenBytes("message", m.text(c.Message), maxWebexText),
	}})
}

type mattermost struct {
	alertmanager.Mattermost
	poster
}

type mattermostAttachment struct {
	Fallback   string  `json:"fallback,omitempty"`
	Color      string  `json:"color,omitempty"`
	Pretext    string  `json:"pretext,omitempty"`
	Text       string  `json:"text,omitempty"`
	AuthorName string  `json:"author_name,omitempty"`
	AuthorLink string  `json:"author_link,omitempty"`
	AuthorIcon string  `json:"author_icon,omitempty"`
	Title      string  `json:"title,omitempty"`
	TitleLink  string  `json:"title_link,omitempty"`
	Fields     []field `json:"fields,omitempty"`
	ThumbURL   string  `json:"thumb_url,omitempty"`
	Footer     string  `json:"footer,omitempty"`
	FooterIcon string  `json:"footer_icon,omitempty"`
	ImageURL   string  `json:"image_url,omitempty"`
}

type mattermostPriority struct {
	Priority                string `json:"priority"`
	RequestedAck            bool   `json:"requested_ack,omitempty"`
	PersistentNotifications bool   `json:"persistent_notifications,omitempty"`
}

// maxMattermostText is the number of characters of a post.
const maxMattermostText = 16383

func (c mattermost) prepare(m *message) (attempt, error) {
	to, err := address(c.WebhookURL, c.WebhookURLFile)
	if err != nil {
		return nil, err
	}
	content := struct {
		Text        string                 `json:"text,omitempty"`
		Channel     string                 `json:"channel,omitempty"`
		Username    string                 `json:"username,omitempty"`
		IconURL     string                 `json:"icon_url,omitempty"`
		IconEmoji   string                 `json:"icon_emoji,omitempty"`
		Type        string                 `json:"type,omitempty"`
		Attachments []mattermostAttachment `json:"attachments"`
		Props       object                 `json:"props,omitempty"`
		Priority    *mattermostPriority    `json:"priority,omitempty"`
	}{
		Channel: m.text(c.Channel), Username: m.text(c.Username), IconURL: m.text(c.IconURL), IconEmoji: m.text(c.IconEmoji), Type: m.text(c.Type),
		Priority: c.priority(m),
	}
	if len(c.Attachments) == 0 {
		content.Attachments = []mattermostAttachment{c.attachment(m, c.MattermostAttachment)}
	} else {
		// The text is then the one of the message.
		content.Text = m.shorten("text", m.text(c.Text), maxMattermostText)
	}
	for _, a := range c.Attachments {
		content.Attachments = append(content.Attachments, c.attachment(m, a))
	}
	if c.Card != "" {
		content.Props = object{"card": m.text(c.Card)}
	}
	return c.request(request{address: to, body: content})
}

func (c mattermost) attachment(m *message, a alertmanager.MattermostAttachment) mattermostAttachment {
	return mattermostAttachment{
		Fallback: m.text(a.Fallback), Color: m.text(a.Color), Pretext: m.text(a.Pretext), Text: m.text(a.Text),
		AuthorName: m.text(a.AuthorName), AuthorLink: m.text(a.AuthorLink), AuthorIcon: m.text(a.AuthorIcon),
		Title: m.text(a.Title), TitleLink: m.text(a.TitleLink), Fields: m.fields(a.Fields, false), ThumbURL: m.text(a.ThumbURL),
		Footer: m.text(a.Footer), FooterIcon: m.text(a.FooterIcon), ImageURL: m.text(a.ImageURL),
	}
}

// priority leaves out what Mattermost would refuse.
func (c mattermost) priority(m *message) *mattermostPriority {
	if c.Priority.Priority == "" {
		return nil
	}
	name := strings.ToLower(m.text(c.Priority.Priority))
	if name != "urgent" && name != "important" && name != "standard" {
		m.log.Warn("unknown priority, standard is used", "priority", name)
		name = "standard"
	}
	return &mattermostPriority{
		Priority: name, RequestedAck: c.Priority.RequestedAck && name != "standard",
		PersistentNotifications: c.Priority.PersistentNotifications && name == "urgent",
	}
}

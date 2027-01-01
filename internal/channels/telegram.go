package channels

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/bealerted/bealerted/internal/alertmanager"
)

type telegram struct {
	alertmanager.Telegram
	poster
}

// The limits of https://core.telegram.org/bots/api#sendmessage: the first one is without
// the HTML tags.
const (
	maxTelegramText = 4096
	maxTelegramHTML = 1 << 15
)

var htmlTag = regexp.MustCompile(`<[^>]*>`)

func (c telegram) prepare(m *message) (attempt, error) {
	token, err := secret(c.BotToken, c.BotTokenFile)
	if err != nil {
		return nil, err
	}
	chat := c.ChatID
	if c.ChatIDFile != "" {
		text, err := readFile(c.ChatIDFile)
		if err != nil {
			return nil, err
		}
		if chat, err = strconv.ParseInt(text, 10, 64); err != nil {
			return nil, fmt.Errorf("%s: the identifier of the chat must be a number", c.ChatIDFile)
		}
	}
	return c.request(request{
		address: c.APIURL.JoinPath("bot"+token, "sendMessage").String(),
		body: struct {
			ChatID    int64  `json:"chat_id"`
			Thread    int    `json:"message_thread_id,omitempty"`
			Text      string `json:"text"`
			ParseMode string `json:"parse_mode,omitempty"`
			NoPreview bool   `json:"disable_web_page_preview"`
			Silent    bool   `json:"disable_notification"`
		}{chat, c.MessageThreadID, c.message(m), c.ParseMode, true, c.DisableNotifications},
		accept: telegramError, refused: telegramError,
	})
}

func (c telegram) message(m *message) string {
	if c.ParseMode != "HTML" {
		return m.shorten("message", m.text(c.Message), maxTelegramText)
	}
	// HTML cannot be cut anywhere: a message that is too long is replaced.
	text := m.html(c.Message)
	visible := html.UnescapeString(htmlTag.ReplaceAllString(text, ""))
	if len(text) <= maxTelegramHTML && utf8.RuneCountInString(visible) <= maxTelegramText {
		return text
	}
	m.log.Warn("the message is too long for Telegram, only its subject is sent")
	subject := []rune(markOf(m.Notification) + m.text(`{{ template "__subject" . }}`))
	return "<b>" + html.EscapeString(string(subject[:min(len(subject), maxTelegramText/2)])) + "</b>\nThe message is too long for Telegram."
}

func telegramError(r reply) error {
	var answer struct {
		OK          bool
		Code        int `json:"error_code"`
		Description string
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		}
	}
	// Something between bealerted and Telegram may answer in JSON too.
	if err := json.Unmarshal(r.body, &answer); err != nil || !answer.OK && answer.Code == 0 {
		if r.status/100 == 2 {
			return errors.New("the answer is not the one of Telegram")
		}
		return nil // The status tells enough.
	}
	if answer.OK {
		return nil
	}
	return &failure{
		error:     fmt.Errorf("refused by Telegram: %s", answer.Description),
		permanent: answer.Code/100 == 4 && answer.Code != 429,
		after:     time.Duration(answer.Parameters.RetryAfter) * time.Second,
		uncertain: brokenDuring(answer.Code),
	}
}

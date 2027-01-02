package channels

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"

	"github.com/bealerted/bealerted/internal/alertmanager"
)

// signature is the HMAC-SHA256 of a text, in Base64.
func signature(key, text string) string {
	hash := hmac.New(sha256.New, []byte(key))
	_, _ = hash.Write([]byte(text))
	return base64.StdEncoding.EncodeToString(hash.Sum(nil))
}

// robotAnswer returns the check of an answer: robots tell their errors with a successful
// status. The codes given are those of errors that do not last.
func robotAnswer(codeName, textName, service string, temporary ...int) func(r reply) error {
	return func(r reply) error {
		var content map[string]any
		_ = json.Unmarshal(r.body, &content)
		code, isNumber := content[codeName].(float64)
		if !isNumber {
			return fmt.Errorf("the answer is not the one of %s", service)
		}
		if code == 0 {
			return nil
		}
		text, _ := content[textName].(string)
		f := &failure{error: fmt.Errorf("refused by %s: %s (%.0f)", service, cmp.Or(text, "no reason"), code), permanent: true}
		for _, one := range temporary {
			if int(code) == one {
				f.permanent = false
			}
		}
		return f
	}
}

type feishu struct {
	alertmanager.Feishu
	poster
}

// maxFeishu keeps a request under 20 KB, once in JSON.
const maxFeishu = 15_000

func (c feishu) prepare(m *message) (attempt, error) {
	to, err := address(c.WebhookURL, c.WebhookURLFile)
	if err != nil {
		return nil, err
	}
	key, err := secret(c.Secret, c.SecretFile)
	if err != nil {
		return nil, err
	}
	content := object{"msg_type": "interactive", "card": object{
		"header":   object{"title": object{"tag": "plain_text", "content": m.shorten("title", m.text(c.Title), 250)}, "template": m.text(c.Color)},
		"elements": []object{{"tag": "markdown", "content": m.shortenJSON("message", m.text(c.Message), maxFeishu)}},
	}}
	return func(ctx context.Context) error {
		if key != "" {
			// The signature is valid for one hour.
			now := strconv.FormatInt(time.Now().Unix(), 10)
			content["timestamp"], content["sign"] = now, signature(now+"\n"+key, "")
		}
		return c.now(ctx, request{address: to, body: content, plain: true, accept: robotAnswer("code", "msg", "Feishu", 11232)})
	}, nil
}

type dingTalk struct {
	alertmanager.DingTalk
	poster
}

// maxDingTalk keeps a request under 20,000 bytes, once in JSON.
const maxDingTalk = 15_000

func (c dingTalk) prepare(m *message) (attempt, error) {
	to, err := address(c.WebhookURL, c.WebhookURLFile)
	if err != nil {
		return nil, err
	}
	key, err := secret(c.Secret, c.SecretFile)
	if err != nil {
		return nil, err
	}
	base, err := url.Parse(to)
	if err != nil {
		return nil, errAddress
	}
	title := m.shorten("title", m.text(c.Title), 250)
	text := "### " + title + "\n\n" + m.text(c.Message)
	at, mentions := object{}, ""
	for _, who := range split(m.text(c.Mentions)) {
		if who == "all" {
			at["isAtAll"] = true
			continue
		}
		numbers, _ := at["atMobiles"].([]string)
		at["atMobiles"] = append(numbers, who)
		mentions += " @" + who // DingTalk needs it in the text too.
	}
	// In Markdown, a line only ends with two spaces.
	text = m.shortenJSON("message", strings.ReplaceAll(text, "\n", "  \n"), maxDingTalk)
	if mentions != "" {
		text += "  \n" + mentions[1:]
	}
	content := object{"msgtype": "markdown", "markdown": object{"title": title, "text": text}, "at": at}
	return func(ctx context.Context) error {
		u := *base
		if key != "" {
			now := strconv.FormatInt(time.Now().UnixMilli(), 10)
			query := u.Query()
			query.Set("timestamp", now)
			query.Set("sign", signature(key, now+"\n"+key))
			u.RawQuery = query.Encode()
		}
		// Busy, and too many messages.
		return c.now(ctx, request{address: u.String(), body: content, plain: true, accept: robotAnswer("errcode", "errmsg", "DingTalk", -1, 130101, 410100)})
	}, nil
}

type line struct {
	alertmanager.Line
	poster
}

const (
	lineAddress = "https://api.line.me/v2/bot/message/push"
	maxLine     = 5000
)

func (c line) prepare(m *message) (attempt, error) {
	text := m.shortenUTF16("message", m.text(c.Message), maxLine)
	return m.toEach(m.text(c.To), func(to string) (attempt, error) {
		return c.request(request{
			address: lineAddress,
			// LINE refuses another attempt with the same key, if the first one was accepted.
			headers: map[string]string{"X-Line-Retry-Key": uuid.NewString()},
			body:    object{"to": to, "messages": []object{{"type": "text", "text": text}}, "notificationDisabled": c.Silent},
			refused: func(r reply) error {
				if r.status == http.StatusConflict && r.header.Get("X-Line-Accepted-Request-Id") != "" {
					return errAlreadySent
				}
				f := refusal(r)
				// The messages of the month are used.
				f.permanent = f.permanent || strings.Contains(string(r.body), "monthly limit")
				return f
			},
		})
	})
}

// errAlreadySent tells that a previous attempt was a success.
var errAlreadySent = errors.New("already sent")

// shortenUTF16 limits a text to a number of UTF-16 units: many emojis have two.
func (m *message) shortenUTF16(what, text string, limit int) string {
	units := utf16.Encode([]rune(text))
	if len(units) <= limit {
		return text
	}
	m.log.Warn("the text is too long and is cut", "text", what, "max_characters", limit)
	units = units[:limit-1]
	if last := units[len(units)-1]; last >= 0xD800 && last < 0xDC00 {
		units = units[:len(units)-1] // The first half of a character.
	}
	return string(utf16.Decode(units)) + ellipsis
}

package channels

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/bealerted/bealerted/internal/alertmanager"
)

type matrix struct {
	alertmanager.Matrix
	poster
}

// An event of Matrix has 65,536 bytes at most, with both texts and what the servers add.
const (
	maxMatrixText = 16_000
	maxMatrixHTML = 32_000
)

func (c matrix) prepare(m *message) (attempt, error) {
	content := object{"msgtype": "m." + c.MessageType, "body": m.shortenBytes("text", m.text(c.Text), maxMatrixText)}
	if html := strings.TrimSpace(m.html(c.HTML)); len(html) > maxMatrixHTML {
		m.log.Warn("the HTML is too long for Matrix, only the text is sent", "max_bytes", maxMatrixHTML)
	} else if html != "" {
		content["format"], content["formatted_body"] = "org.matrix.custom.html", html
	}
	room := strings.TrimSpace(m.text(c.Room))
	// The server ignores another attempt with the same identifier.
	id := rand.Text()
	return func(ctx context.Context) error {
		if strings.HasPrefix(room, "#") {
			var found struct {
				ID string `json:"room_id"`
			}
			err := c.now(ctx, request{method: http.MethodGet, address: c.address("directory/room", room), refused: matrixError, accept: func(r reply) error {
				if json.Unmarshal(r.body, &found) != nil || found.ID == "" {
					return errors.New("the answer is not the one of Matrix")
				}
				return nil
			}})
			if err != nil {
				return fmt.Errorf("search of the room: %w", err)
			}
			room = found.ID
		}
		return c.now(ctx, request{method: http.MethodPut, address: c.address("rooms", room, "send", "m.room.message", id), body: content, refused: matrixError})
	}, nil
}

func (c matrix) address(path string, parts ...string) string {
	for _, part := range parts {
		path += "/" + url.PathEscape(part)
	}
	return strings.TrimSuffix(c.URL.String(), "/") + "/_matrix/client/v3/" + path
}

// matrixError reads how long to wait, which old servers only tell in the content.
func matrixError(r reply) error {
	f := refusal(r)
	var content struct {
		RetryAfter int64 `json:"retry_after_ms"`
	}
	if f.after == 0 && json.Unmarshal(r.body, &content) == nil {
		f.after = seconds(float64(content.RetryAfter) / 1000)
	}
	return f
}

type zulip struct {
	alertmanager.Zulip
	poster
}

const (
	maxZulipMessage = 10_000
	maxZulipTopic   = 60
)

func (c zulip) prepare(m *message) (attempt, error) {
	key, err := secret(c.APIKey, c.APIKeyFile)
	if err != nil {
		return nil, err
	}
	form := url.Values{"content": {m.shorten("message", m.text(c.Message), maxZulipMessage)}}
	if c.Channel != "" {
		// Old servers do not know the type channel, and all of them know stream.
		form.Set("type", "stream")
		form.Set("to", m.text(c.Channel))
		form.Set("topic", m.shorten("topic", strings.Join(strings.Fields(m.text(c.Topic)), " "), maxZulipTopic))
	} else {
		to, err := json.Marshal(split(m.text(c.To)))
		if err != nil {
			return nil, err
		}
		form.Set("type", "private")
		form.Set("to", string(to))
	}
	return c.request(request{
		address: under(c.URL, "api/v1/messages").String(), body: form,
		// From the version 14, Zulip ignores another attempt with the same key.
		headers: map[string]string{"Authorization": basic(c.BotEmail, key), "Idempotency-Key": uuid.NewString()},
		refused: func(r reply) error {
			f := refusal(r)
			var content struct {
				Code       string  `json:"code"`
				RetryAfter float64 `json:"retry-after"`
			}
			if json.Unmarshal(r.body, &content) != nil {
				return f
			}
			if content.Code == "IDEMPOTENCY_KEY_IN_USE" {
				f.permanent = false // The previous attempt is not finished.
			}
			if f.after == 0 {
				f.after = seconds(content.RetryAfter)
			}
			return f
		},
	})
}

type signal struct {
	alertmanager.Signal
	poster
}

func (c signal) prepare(m *message) (attempt, error) {
	mode := "normal"
	if c.Styled {
		mode = "styled"
	}
	text := m.text(c.Message)
	return m.toEach(m.text(c.To), func(to string) (attempt, error) {
		return c.request(request{
			address: under(c.URL, "v2/send").String(),
			body:    object{"number": c.Number, "recipients": []string{to}, "message": text, "text_mode": mode},
			refused: func(r reply) error {
				f := refusal(r)
				// The server has the same status for all its errors, even those of the network.
				if body := strings.ToLower(string(r.body)); r.status == http.StatusBadRequest && !strings.Contains(body, "couldn't process request") && !strings.Contains(body, "unregistered") {
					f.permanent = false
				}
				return f
			},
		})
	})
}

type nextcloudTalk struct {
	alertmanager.NextcloudTalk
	poster
}

const maxNextcloudTalk = 32_000

func (c nextcloudTalk) prepare(m *message) (attempt, error) {
	text := m.shorten("message", m.text(c.Message), maxNextcloudTalk)
	headers := map[string]string{"OCS-APIRequest": "true", "Accept": "application/json"}
	path := "chat/" + url.PathEscape(m.text(c.Conversation))
	if c.BotSecret != "" || c.BotSecretFile != "" {
		key, err := secret(c.BotSecret, c.BotSecretFile)
		if err != nil {
			return nil, err
		}
		random := rand.Text() + rand.Text() // 32 characters at least.
		// Only the text is signed, not the whole content.
		hash := hmac.New(sha256.New, []byte(key))
		_, _ = hash.Write([]byte(random + text))
		headers["X-Nextcloud-Talk-Bot-Random"], headers["X-Nextcloud-Talk-Bot-Signature"] = random, hex.EncodeToString(hash.Sum(nil))
		path = "bot/" + url.PathEscape(m.text(c.Conversation)) + "/message"
	} else {
		password, err := secret(c.Password, c.PasswordFile)
		if err != nil {
			return nil, err
		}
		headers["Authorization"] = basic(c.Username, password)
	}
	return c.request(request{
		address: strings.TrimSuffix(c.URL.String(), "/") + "/ocs/v2.php/apps/spreed/api/v1/" + path,
		headers: headers, body: object{"message": text, "silent": c.Silent},
	})
}

type apprise struct {
	alertmanager.Apprise
	poster
}

func (c apprise) prepare(m *message) (attempt, error) {
	kind := strings.TrimSpace(m.text(c.Type))
	switch kind {
	case "info", "success", "warning", "failure":
	default:
		return nil, fmt.Errorf("invalid type %q, want info, success, warning or failure", kind)
	}
	expand := m.text
	if c.Format == "html" {
		expand = m.html
	}
	content := object{"title": m.text(c.Title), "body": expand(c.Message), "type": kind, "format": c.Format}
	to := strings.TrimSuffix(c.URL.String(), "/") + "/notify/"
	if c.Key != "" {
		to += url.PathEscape(m.text(c.Key))
		if tag := m.text(c.Tag); tag != "" {
			content["tag"] = tag
		}
	} else {
		urls, err := secret(c.URLs, c.URLsFile)
		if err != nil {
			return nil, err
		}
		content["urls"] = urls
	}
	return c.request(request{
		address: to, body: content, headers: map[string]string{"Accept": "application/json"},
		done: true,
		accept: func(r reply) error {
			if r.status == http.StatusNoContent {
				return permanent(errors.New("Apprise has no configuration for this key")) //nolint:staticcheck // A name.
			}
			return nil
		},
		refused: func(r reply) error {
			if r.status == http.StatusFailedDependency {
				// The answer may show the addresses of the services.
				return permanent(errors.New("Apprise failed for at least one service, or no service has this tag: see its logs")) //nolint:staticcheck // A name.
			}
			return nil
		},
	})
}

// toEach sends to each recipient of a list separated by commas. Another attempt is only
// for those that did not receive the message. If some of them are refused or still fail at
// the end, the notification is not a failure, as the others would receive it again.
func (m *message) toEach(list string, prepare func(to string) (attempt, error)) (attempt, error) {
	var waiting []attempt
	for _, to := range split(list) {
		send, err := prepare(to)
		if err != nil {
			return nil, err
		}
		waiting = append(waiting, send)
	}
	if len(waiting) == 0 {
		return nil, errors.New("there is no recipient")
	}
	sent := 0
	// doubt is the error of a recipient that may have the message, if it must not come twice.
	var refused, doubt error
	return func(ctx context.Context) error {
		var (
			again []attempt
			last  error
		)
		for _, send := range waiting {
			err := send(ctx)
			var f *failure
			switch {
			case err == nil:
				sent++
			case errors.As(err, &f) && f.permanent:
				refused, m.refused = err, err
				m.log.Error("a recipient is refused", "error", err)
			case m.once && uncertain(err):
				doubt = err
				m.log.Error("a recipient may not have the message", "error", err)
			default:
				again, last = append(again, send), err
			}
		}
		waiting = again
		if doubt != nil {
			m.refused = doubt
		}
		if last != nil && sent > 0 {
			return &partial{last}
		}
		if last != nil {
			return last
		}
		if sent == 0 {
			if doubt != nil {
				return doubt
			}
			return refused
		}
		return nil
	}, nil
}

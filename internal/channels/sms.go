package channels

import (
	"context"
	"crypto/sha1" //nolint:gosec // OVHcloud wants it.
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/alertmanager"
)

type sms struct {
	alertmanager.SMS
	poster
}

func (c sms) prepare(m *message) (attempt, error) {
	text := strings.TrimSpace(m.text(c.Message))
	if runes := []rune(text); len(runes) > c.MaxLength {
		m.log.Warn("the text is too long and is cut", "text", "message", "max_characters", c.MaxLength)
		// The character … would divide by two the size of an SMS.
		dots := min(3, c.MaxLength)
		text = string(runes[:c.MaxLength-dots]) + "..."[:dots]
	}
	switch {
	case c.FreeMobile != nil:
		return c.freeMobile(text)
	case c.OVH != nil:
		return c.ovh(m, text)
	}
	return c.twilio(m, text)
}

// phones removes the spaces inside the numbers.
func (c sms) phones(m *message) string { return strings.ReplaceAll(m.text(c.To), " ", "") }

func (c sms) freeMobile(text string) (attempt, error) {
	password, err := secret(c.FreeMobile.Password, c.FreeMobile.PasswordFile)
	if err != nil {
		return nil, err
	}
	return c.request(request{
		address: "https://smsapi.free-mobile.fr/sendmsg",
		body:    object{"user": c.FreeMobile.User, "pass": password, "msg": text},
		refused: func(r reply) error {
			switch r.status {
			case http.StatusPaymentRequired:
				return &failure{error: errors.New("too many SMS in a short time for Free Mobile"), after: 10 * time.Second}
			case http.StatusForbidden:
				return permanent(errors.New("refused by Free Mobile: the option is not active, or the user or the key is wrong"))
			}
			return nil
		},
	})
}

var ovhAddresses = map[string]string{"ovh-eu": "https://eu.api.ovh.com/1.0", "ovh-ca": "https://ca.api.ovh.com/1.0"}

func (c sms) ovh(m *message, text string) (attempt, error) {
	key, err := secret(c.OVH.ApplicationSecret, c.OVH.ApplicationSecretFile)
	if err != nil {
		return nil, err
	}
	consumer, err := secret(c.OVH.ConsumerKey, c.OVH.ConsumerKeyFile)
	if err != nil {
		return nil, err
	}
	to := split(c.phones(m))
	if len(to) == 0 {
		return nil, errors.New("there is no recipient")
	}
	body := object{"message": text, "receivers": to, "noStopClause": true, "priority": "high", "charset": "UTF-8"}
	if c.OVH.Sender != "" {
		body["sender"] = c.OVH.Sender
	} else {
		body["senderForResponse"] = true
	}
	content, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	address := ovhAddresses[c.OVH.Endpoint] + "/sms/" + url.PathEscape(c.OVH.ServiceName) + "/jobs"
	return func(ctx context.Context) error {
		// The signature is only valid for a short time. The API only accepts SHA-1 for it: see
		// the accepted exceptions in SECURITY.md.
		now := strconv.FormatInt(time.Now().Unix(), 10)
		hash := sha1.Sum([]byte(strings.Join([]string{key, consumer, http.MethodPost, address, string(content), now}, "+"))) //nolint:gosec // OVHcloud wants it.
		return c.now(ctx, request{
			address: address, body: json.RawMessage(content),
			headers: map[string]string{
				"X-Ovh-Application": c.OVH.ApplicationKey, "X-Ovh-Consumer": consumer,
				"X-Ovh-Timestamp": now, "X-Ovh-Signature": "$1$" + hex.EncodeToString(hash[:]),
			},
			done: true,
			accept: func(r reply) error {
				var report struct {
					Valid   []string `json:"validReceivers"`
					Invalid []string `json:"invalidReceivers"`
				}
				if err := json.Unmarshal(r.body, &report); err != nil || len(report.Invalid) == 0 {
					return nil // The message is accepted.
				}
				if len(report.Valid) == 0 {
					return permanent(errors.New("refused by OVHcloud: the phone numbers are not valid"))
				}
				m.refused = permanent(fmt.Errorf("refused by OVHcloud: some phone numbers are not valid (%d)", len(report.Invalid)))
				m.log.Error("some phone numbers are not valid for OVHcloud", "invalid", len(report.Invalid))
				return nil
			},
		})
	}, nil
}

func (c sms) twilio(m *message, text string) (attempt, error) {
	token, err := secret(c.Twilio.AuthToken, c.Twilio.AuthTokenFile)
	if err != nil {
		return nil, err
	}
	return m.toEach(c.phones(m), func(to string) (attempt, error) {
		form := url.Values{"To": {to}, "Body": {text}}
		if c.Twilio.From != "" {
			form.Set("From", c.Twilio.From)
		} else {
			form.Set("MessagingServiceSid", c.Twilio.MessagingServiceSID)
		}
		return c.request(request{
			address: "https://api.twilio.com/2010-04-01/Accounts/" + url.PathEscape(c.Twilio.AccountSID) + "/Messages.json",
			headers: map[string]string{"Authorization": basic(c.Twilio.AccountSID, token)}, body: form,
		})
	})
}

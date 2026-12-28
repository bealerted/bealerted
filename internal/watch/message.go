package watch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/bealerted/bealerted/internal/httpclient"
)

// messageTimeout is longer than what bealerted takes.
const messageTimeout = 40 * time.Second

// Message is a text that bealerted sends to a receiver. It is the one of its API.
type Message struct {
	Receiver string `json:"receiver"`
	// Channels are some of those of the receiver, or empty for all of them.
	Channels []string `json:"channels"`
	Title    string   `json:"title"`
	Text     string   `json:"text"`
	// URL is an address to know more. It may be empty.
	URL string `json:"url"`
	// Details are only for the webhooks.
	Details map[string]string `json:"details"`
}

// MessageResult is what happened to a message on a channel. If it is sent, the error tells why some
// recipients do not have it.
type MessageResult struct {
	Channel string `json:"channel"`
	Sent    bool   `json:"sent"`
	// Unknown tells that the message may be sent despite the error.
	Unknown bool   `json:"unknown,omitempty"`
	Error   string `json:"error"`
}

// SendMessage asks the server to send a message, once. The error is ErrNotFound if it cannot send any,
// and Lost if nobody knows whether it did.
func (s *Source) SendMessage(ctx context.Context, m Message) ([]MessageResult, error) {
	body, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	var results []MessageResult
	err = s.Send(ctx, httpclient.Request{Method: http.MethodPost, Path: "/api/bealerted/v1/messages", ContentType: "application/json", Body: body, Once: true, Timeout: messageTimeout}, &results)
	for i := range results {
		results[i].Error = OneLine(results[i].Error)
	}
	return results, err
}

// MessageReceiver is a receiver of a server, with its channels that can have a message.
type MessageReceiver struct {
	Name     string
	Channels []string
}

// MessageReceivers returns the receivers of the server.
func (s *Source) MessageReceivers(ctx context.Context) ([]MessageReceiver, error) {
	var list []MessageReceiver
	err := s.Get(ctx, "/api/bealerted/v1/receivers", &list)
	return list, err
}

// CannotSend is the problem of a server that answers ErrNotFound.
func CannotSend(server string) string {
	return server + " cannot send messages: it needs bealerted 0.10.0 or later, with its feature messages"
}

// MessageProblem tells why a message to a receiver would not be sent, from the answer of
// MessageReceivers. It is empty if nothing prevents it.
func MessageProblem(server, receiver string, list []MessageReceiver, err error) string {
	switch {
	case errors.Is(err, ErrNotFound):
		return CannotSend(server)
	case err != nil:
		return server + " does not answer: " + err.Error()
	}
	i := slices.IndexFunc(list, func(r MessageReceiver) bool { return r.Name == receiver })
	switch {
	case i < 0:
		return fmt.Sprintf("%s has no receiver %q", server, receiver)
	case len(list[i].Channels) == 0:
		return fmt.Sprintf("the receiver %q of %s has no channel for a message", receiver, server)
	}
	return ""
}

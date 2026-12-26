package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/channels"
	"github.com/bealerted/bealerted/internal/digest"
)

const (
	// maxMessageBody is far more than what a channel shows.
	maxMessageBody = 1 << 20
	// messageTimeout limits the attempts for a message, as someone waits for the result. The web
	// server cancels a request after 30s.
	messageTimeout = 25 * time.Second
)

// messageReceivers gives the receivers, with their channels that can have a message.
func (s *Service) messageReceivers(w http.ResponseWriter, _ *http.Request) {
	type receiver struct {
		Name     string   `json:"name"`
		Channels []string `json:"channels"`
	}
	list := []receiver{}
	if routing := s.alertmanager(); routing != nil {
		for _, r := range routing.Receivers {
			one := receiver{r.Name, []string{}}
			for _, c := range digest.Channels(r) {
				one.Channels = append(one.Channels, c.String())
			}
			list = append(list, one)
		}
	}
	write(w, http.StatusOK, list)
}

// sendMessage sends a text to the channels of a receiver, and answers when it knows the results.
// It has nothing to do with the alerts, their groups and their silences.
func (s *Service) sendMessage(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	routing, set := s.routing, s.channels
	s.mu.Unlock()
	if routing == nil || s.options.LogNotifications {
		write(w, http.StatusConflict, "this bealerted does not send notifications")
		return
	}
	var posted struct {
		Receiver string `json:"receiver"`
		// Channels are names such as slack[0], or empty for all of them.
		Channels []string `json:"channels"`
		channels.Text
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMessageBody)).Decode(&posted); err != nil {
		write(w, http.StatusBadRequest, "invalid message: "+err.Error())
		return
	}
	posted.Title = strings.Join(strings.Fields(posted.Title), " ") // It is the subject of an e-mail.
	if posted.Title == "" || strings.TrimSpace(posted.Text.Text) == "" {
		write(w, http.StatusBadRequest, "a message needs a title and a text")
		return
	}
	if u, err := url.Parse(posted.URL); posted.URL != "" && (err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "") {
		write(w, http.StatusBadRequest, "invalid url, want an address such as https://example.com/")
		return
	}
	// Not 404, which is for a bealerted that does not know this path.
	receiver, err := channels.FindReceiver(routing, posted.Receiver)
	if err != nil {
		write(w, http.StatusBadRequest, fmt.Sprintf("unknown receiver %q", posted.Receiver))
		return
	}
	list := digest.Channels(receiver)
	if len(list) == 0 {
		write(w, http.StatusBadRequest, fmt.Sprintf("the receiver %q has no channel for a message", receiver.Name))
		return
	}
	if len(posted.Channels) > 0 {
		var names []string
		chosen := list[:0]
		for _, c := range list {
			if names = append(names, c.String()); slices.Contains(posted.Channels, c.String()) {
				chosen = append(chosen, c)
			}
		}
		for _, name := range posted.Channels {
			if !slices.Contains(names, name) {
				write(w, http.StatusBadRequest, fmt.Sprintf("the receiver %q has no channel %q for a message, it has: %s", receiver.Name, name, strings.Join(names, ", ")))
				return
			}
		}
		list = chosen
	}
	type result struct {
		Channel string `json:"channel"`
		Sent    bool   `json:"sent"`
		// Unknown tells that it may be sent despite the error. It is not tried again.
		Unknown bool `json:"unknown"`
		// Error is why nobody has the message or, if it is sent, why some recipients do not.
		Error string `json:"error"`
	}
	results := make([]result, len(list))
	ctx, cancel := context.WithTimeout(r.Context(), messageTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for i, channel := range list {
		wg.Go(func() {
			missed, err := set.SendText(ctx, receiver.Name, channel, posted.Text)
			results[i] = result{Channel: channel.String(), Sent: err == nil, Unknown: channels.MaybeSent(err)}
			switch {
			case err != nil:
				results[i].Error = err.Error()
				s.log.Error("message not sent", "receiver", receiver.Name, "channel", channel.String(), "error", err)
			case missed != nil:
				results[i].Error = missed.Error()
			default:
				s.by(r).Info("message sent", "receiver", receiver.Name, "channel", channel.String())
			}
		})
	}
	wg.Wait()
	var reached []string
	for _, one := range results {
		if one.Sent || one.Unknown {
			reached = append(reached, one.Channel)
		}
	}
	if len(reached) > 0 {
		s.record(r, audit.Event{Action: "message sent", Target: receiver.Name, Details: map[string]string{"title": posted.Title, "channels": strings.Join(reached, ", ")}})
	}
	write(w, http.StatusOK, results)
}

package channels

import (
	"cmp"
	"fmt"
	"html"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/dispatch"
)

// maxSummarized is how many names of alerts a summary has: it may be a paid SMS.
const maxSummarized = 5

// summary prepares the message that replaces several notifications. The results are those of the
// same channel.
func (s *Set) summary(e *entry, n dispatch.Notification, log *slog.Logger) (*entry, *message, error) {
	names := map[string]int{}
	for _, a := range n.Alerts {
		names[cmp.Or(a.Name(), "alert without name")]++
	}
	title := "[Limit reached] "
	if n.FallbackFor != "" {
		title = "[Fallback for " + n.FallbackFor + "] " + title
	}
	var parts []string
	if len(n.Alerts) > 0 {
		parts = append(parts, counted(len(n.Alerts), "alert")+" firing")
	}
	if n.Summary.Resolved > 0 {
		parts = append(parts, counted(n.Summary.Resolved, "alert")+" resolved")
	}
	if len(parts) == 0 {
		parts = append(parts, counted(n.Summary.Missed, "alert")+" started and ended")
	}
	title += strings.Join(parts, ", ")

	var lines []string
	if len(names) > 0 {
		sorted := slices.SortedFunc(maps.Keys(names), func(a, b string) int { return cmp.Or(names[b]-names[a], cmp.Compare(a, b)) })
		var list []string
		for _, name := range sorted[:min(len(sorted), maxSummarized)] {
			list = append(list, fmt.Sprintf("%s (%d)", name, names[name]))
		}
		if more := len(sorted) - maxSummarized; more > 0 {
			list = append(list, fmt.Sprintf("and %d more", more))
		}
		lines = append(lines, strings.Join(list, ", "))
	}
	if n.Summary.Missed > 0 {
		lines = append(lines, counted(n.Summary.Missed, "alert")+" started and ended in the meantime.")
	}
	limit := n.Summary.Limit
	if n.Summary.Messages > 0 {
		lines = append(lines, fmt.Sprintf("This replaces %s.", counted(n.Summary.Messages, "message")))
	}
	lines = append(lines, fmt.Sprintf("The limit is %s in %s. Next summary in %s at the earliest.", counted(limit.Messages, "message"), model.Duration(limit.Within), model.Duration(limit.Summary)))

	address := ""
	if external := s.template.ExternalURL; external != nil {
		address = strings.TrimSuffix(external.String(), "/") + "/#/alerts?receiver=" + url.QueryEscape(n.Receiver)
	}
	plain := strings.Join(lines, "\n")
	body, page := withLink(n.Channel.Config, plain, address)
	settings, sender, m, err := s.written(n, text{
		title: title, text: body, html: page, url: address, topic: "Summaries", tag: "bar_chart",
		content: struct {
			Version  string `json:"version"`
			Type     string `json:"type"`
			Title    string `json:"title"`
			Text     string `json:"text"`
			URL      string `json:"url"`
			Receiver string `json:"receiver"`
			// Alerts has the number of alerts that fire, by name.
			Alerts   map[string]int `json:"alerts"`
			Firing   int            `json:"firing"`
			Resolved int            `json:"resolved"`
			Missed   int            `json:"missed"`
			Messages int            `json:"messages"`
			At       time.Time      `json:"at"`
		}{"1", "summary", title, plain, address, n.Receiver, names, len(n.Alerts), n.Summary.Resolved, n.Summary.Missed, n.Summary.Messages, time.Now().Round(0).UTC()},
	}, log)
	if err != nil {
		return nil, nil, err
	}
	return &entry{sender, settings, e.counters, e.last, e.events}, m, nil
}

func counted(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

// withLink returns a text and its HTML, with an address at the end if the channel has no other place
// for it.
func withLink(config any, text, address string) (plain, page string) {
	page = strings.ReplaceAll(html.EscapeString(text), "\n", "<br>\n")
	if address != "" && !hasLink(config) {
		text += "\n\n" + address
		page += "<br>\n<br>\n<a href=\"" + html.EscapeString(address) + `">` + html.EscapeString(address) + "</a>"
	}
	return text, page
}

package status

import (
	"bytes"
	"cmp"
	"encoding/xml"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bealerted/bealerted/internal/web"
)

const (
	// feedName and calendarName are with the page, so that what protects one protects the others.
	feedName     = "feed.xml"
	calendarName = "maintenances.ics"
	// maxFeeds limits those that are kept until the next change of the page: without url in the
	// configuration, there is one for each name of the server.
	maxFeeds = 10
	// maxLine is the longest line of a calendar, in bytes.
	maxLine = 75
)

// hasFeeds tells whether there is something to follow.
func (p *Page) hasFeeds() bool { return p.Feeds && p.Messages }

// publicHost is what may be in the header Host, and nothing that has a meaning in a feed.
var publicHost = regexp.MustCompile(`^[a-zA-Z0-9.-]+(?::[0-9]+)?$|^\[[0-9a-fA-F:.]+\](?::[0-9]+)?$`)

// address returns the one of the page: the readers need a whole one. It is empty if nobody knows it.
func (p *Page) address(r *http.Request) string {
	if p.URL != "" {
		return p.URL
	}
	if !publicHost.MatchString(r.Host) {
		return ""
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host + p.path()
}

// follows serves the feed or the calendar.
func (s *status) follows(extension string, write func(v *View, p *Page, address string, now time.Time) ([]byte, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		page, answers := s.find(r)
		if page == nil || !page.hasFeeds() {
			s.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		// An empty calendar would remove the maintenances of the customers.
		if s.published == nil {
			s.mu.Unlock()
			w.Header().Set("Retry-After", "60")
			reply(w, http.StatusServiceUnavailable, "the incidents and the maintenances are not known now")
			return
		}
		address := page.address(r)
		if address == "" {
			s.mu.Unlock()
			reply(w, http.StatusBadRequest, "invalid Host")
			return
		}
		f, exists := answers.feeds[extension+address]
		if !exists {
			content, err := write(answers.shown, page, address, time.Now())
			if err != nil {
				s.mu.Unlock()
				s.Log.Error("the feed cannot be written", "error", err)
				reply(w, http.StatusInternalServerError, "the feed cannot be written")
				return
			}
			f = web.NewFile(extension, content)
			if len(answers.feeds) < maxFeeds {
				answers.feeds[extension+address] = f
			}
		}
		s.mu.Unlock()
		f.Serve(w, r, "'none'")
	}
}

type rss struct {
	XMLName xml.Name   `xml:"rss"`
	Version string     `xml:"version,attr"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title       string    `xml:"title"`
	Link        string    `xml:"link"`
	Description string    `xml:"description"`
	Language    string    `xml:"language"`
	TTL         int       `xml:"ttl"` // In minutes.
	Items       []rssItem `xml:"item"`
}

type rssItem struct {
	Title       string  `xml:"title"`
	Link        string  `xml:"link"`
	Description string  `xml:"description,omitempty"`
	GUID        rssGUID `xml:"guid"`
	PubDate     string  `xml:"pubDate,omitempty"`

	at time.Time
}

type rssGUID struct {
	IsPermaLink bool   `xml:"isPermaLink,attr"`
	Value       string `xml:",chardata"`
}

// writeFeed has an item for each message: the readers only tell about the new ones, not about those
// that change.
func writeFeed(v *View, p *Page, address string, _ time.Time) ([]byte, error) {
	names := p.Texts.names()
	var items []rssItem
	add := func(id, title, text string, at time.Time) {
		one := rssItem{Title: title, Link: address, Description: paragraphs(text), GUID: rssGUID{Value: address + "#" + id}, at: at}
		if !at.IsZero() {
			one.PubDate = at.UTC().Format(time.RFC1123Z)
		}
		items = append(items, one)
	}
	for _, i := range v.Incidents {
		title := func(status string) string {
			if name := names[status]; name != "" {
				return i.Title + " – " + name
			}
			return i.Title
		}
		for _, m := range i.Messages {
			add(fmt.Sprintf("incident-%d-%d", i.ID, m.At.UnixMilli()), title(m.Status), m.Text, m.At)
		}
		// The team can end an incident without any message.
		if !i.ResolvedAt.IsZero() && (len(i.Messages) == 0 || i.Messages[0].Status != "resolved") {
			add(fmt.Sprintf("incident-%d-%d-end", i.ID, i.ResolvedAt.UnixMilli()), title("resolved"), "", i.ResolvedAt)
		}
	}
	slices.SortStableFunc(items, func(a, b rssItem) int { return b.at.Compare(a.at) })
	incidents := items
	items = nil
	for _, m := range v.Maintenances {
		// Nobody knows when it was announced, and another time is something new.
		const layout = "2006-01-02 15:04"
		times := m.StartsAt.In(p.Zone).Format(layout) + " – " + m.EndsAt.In(p.Zone).Format(layout+" MST")
		add(fmt.Sprintf("maintenance-%d-%d-%d", m.ID, m.StartsAt.Unix(), m.EndsAt.Unix()), m.Title+" – "+times, m.Text, time.Time{})
	}
	content, err := xml.MarshalIndent(rss{Version: "2.0", Channel: rssChannel{
		Title: p.Title, Link: address, Description: p.Texts.Incidents + ", " + p.Texts.Maintenances, Language: p.Language, TTL: 5, Items: append(items, incidents...),
	}}, "", " ")
	return append([]byte(xml.Header), append(content, '\n')...), err
}

// paragraphs writes a text as HTML, which is what a description is.
func paragraphs(text string) string {
	return strings.ReplaceAll(html.EscapeString(strings.ReplaceAll(text, "\r\n", "\n")), "\n", "<br>\n")
}

// writeCalendar has the maintenances that the page shows. It is the same on all the instances.
func writeCalendar(v *View, p *Page, address string, now time.Time) ([]byte, error) {
	host := "status"
	if u, err := url.Parse(address); err == nil {
		host = cmp.Or(u.Hostname(), host)
	}
	const layout = "20060102T150405Z"
	var out bytes.Buffer
	line := func(name, value string) { fold(&out, name+":"+value) }
	line("BEGIN", "VCALENDAR")
	line("VERSION", "2.0")
	line("PRODID", "-//bealerted//ba-status//EN")
	line("METHOD", "PUBLISH")
	title := escape(p.Title + " – " + p.Texts.Maintenances)
	line("NAME", title)
	line("X-WR-CALNAME", title)
	line("REFRESH-INTERVAL;VALUE=DURATION", "PT1H")
	line("X-PUBLISHED-TTL", "PT1H")
	for _, m := range v.Maintenances {
		line("BEGIN", "VEVENT")
		line("UID", fmt.Sprintf("maintenance-%d@%s", m.ID, host))
		line("DTSTAMP", now.UTC().Truncate(time.Hour).Format(layout))
		line("DTSTART", m.StartsAt.UTC().Format(layout))
		line("DTEND", m.EndsAt.UTC().Format(layout))
		line("SUMMARY", escape(m.Title))
		if m.Text != "" {
			line("DESCRIPTION", escape(m.Text))
		}
		line("URL", address)
		// The customers are not busy during a maintenance.
		line("TRANSP", "TRANSPARENT")
		line("END", "VEVENT")
	}
	line("END", "VCALENDAR")
	return out.Bytes(), nil
}

var escapes = strings.NewReplacer(`\`, `\\`, ";", `\;`, ",", `\,`, "\r\n", `\n`, "\n", `\n`)

// escape writes a text in a calendar. A control character would be an error, or another line.
func escape(text string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' && r != '\t' || r == 0x7f {
			return -1
		}
		return r
	}, escapes.Replace(strings.ToValidUTF8(text, "")))
}

// fold cuts a line that is too long, but not inside a character.
func fold(out *bytes.Buffer, line string) {
	room := maxLine
	for len(line) > room {
		end := room
		for !utf8.RuneStart(line[end]) {
			end--
		}
		out.WriteString(line[:end] + "\r\n ")
		line, room = line[end:], maxLine-1 // The space counts.
	}
	out.WriteString(line + "\r\n")
}

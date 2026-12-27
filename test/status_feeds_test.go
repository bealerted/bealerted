package test

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/status"
)

const (
	feedPath     = "/ba-status/feed.xml"
	calendarPath = "/ba-status/maintenances.ics"
)

// newPublished is a ba-incident with a public content. An empty one is an outage.
func newPublished(t *testing.T, content string) (string, *atomic.Value) {
	t.Helper()
	var current atomic.Value
	current.Store(content)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		text, _ := current.Load().(string)
		if text == "" {
			w.WriteHeader(http.StatusBadGateway)
		}
		_, _ = io.WriteString(w, text)
	}))
	t.Cleanup(server.Close)
	return server.URL, &current
}

type feedItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Description string `xml:"description"`
	GUID        string `xml:"guid"`
	PubDate     string `xml:"pubDate"`
}

func (b *board) feed() (link string, items []feedItem) {
	b.t.Helper()
	response, body := b.ask("GET", feedPath)
	var all struct {
		Channel struct {
			Title    string     `xml:"title"`
			Link     string     `xml:"link"`
			Language string     `xml:"language"`
			Items    []feedItem `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal([]byte(body), &all); err != nil || response.StatusCode != 200 || response.Header.Get("Content-Type") != "application/rss+xml; charset=utf-8" {
		b.t.Fatalf("feed: status %d, %v: %s", response.StatusCode, err, body)
	}
	return all.Channel.Link, all.Channel.Items
}

// calendar returns the lines, once they are whole again.
func (b *board) calendar() []string {
	b.t.Helper()
	response, body := b.ask("GET", calendarPath)
	if response.StatusCode != 200 || response.Header.Get("Content-Type") != "text/calendar; charset=utf-8" {
		b.t.Fatalf("calendar: status %d: %s", response.StatusCode, body)
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(body, "\r\n"), "\r\n") {
		if len(line) > 75 || strings.ContainsAny(line, "\r\n") || strings.ToValidUTF8(line, "") != line {
			b.t.Errorf("invalid line: %q", line)
		}
	}
	return strings.Split(strings.ReplaceAll(strings.TrimSuffix(body, "\r\n"), "\r\n ", ""), "\r\n")
}

func statusWith(server *fakeServer, incidents, page string) string {
	return `servers: [{name: a, url: "` + server.URL + `/prefix"}]
products: [{name: shop, title: Shop, degraded: [{matchers: [a=b]}]}]
page: {title: "Example, status"` + page + `}
incidents: {url: "` + incidents + `"}
`
}

func TestStatusFeeds(t *testing.T) {
	start := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	long := strings.Repeat("é", 200)
	maintenance := func(id int, title, text string, start time.Time) string {
		return fmt.Sprintf(`{"id":%d,"title":%q,"text":%q,"startsAt":%q,"endsAt":%q}`, id, title, text, start.Format(time.RFC3339), start.Add(time.Hour).Format(time.RFC3339))
	}
	recent := func(ago time.Duration) time.Time { return time.Now().Add(-ago).UTC().Truncate(time.Second) }
	message := func(at time.Time, state, text string) string {
		return fmt.Sprintf(`{"at":%q,"status":%q,"text":%q}`, at.Format(time.RFC3339), state, text)
	}
	content := `{"incidents":[
		{"id":2,"title":"Slow & <shop>","status":"identified","messages":[` + message(recent(3*time.Hour), "investigating", "We look\nat <b>it</b>") + "," + message(recent(time.Hour), "identified", "Found") + `]},
		{"id":1,"title":"Over","status":"resolved","resolvedAt":"` + recent(2*time.Hour).Format(time.RFC3339) + `","messages":[` + message(recent(5*time.Hour), "monitoring", "Look") + `]},
		{"id":3,"title":"Told","status":"resolved","resolvedAt":"` + recent(4*time.Hour).Format(time.RFC3339) + `","messages":[` + message(recent(4*time.Hour), "resolved", "Done") + `]},
		{"id":4,"title":"Too old","status":"resolved","resolvedAt":"` + recent(9*24*time.Hour).Format(time.RFC3339) + `","messages":[` + message(recent(9*24*time.Hour), "resolved", "Done") + `]}],
	"maintenances":[` + maintenance(7, "Move; new, site", "Line\\1\r\nBEGIN:VEVENT\n"+long, start) + "," + maintenance(8, "Before", "", start.Add(-72*time.Hour)) + `]}`
	server := newFakeServer(t, "[]")
	incidents, current := newPublished(t, "")
	b := startProgram(t, status.Run, statusWith(server, incidents, ", time_zone: Asia/Tokyo"))
	// Without any answer, nobody knows: an empty calendar would remove what the customers have.
	for _, path := range []string{feedPath, calendarPath} {
		if response, _ := b.ask("GET", path); response.StatusCode != 503 || response.Header.Get("Retry-After") == "" {
			t.Errorf("%s: status %d", path, response.StatusCode)
		}
	}
	current.Store(content)
	waitFor(t, "ba-incident", func() bool { return !b.products().IncidentsUnknown })

	link, items := b.feed()
	page := b.url + "/ba-status/"
	if link != page {
		t.Errorf("link %s, want %s", link, page)
	}
	tokyo := time.FixedZone("JST", 9*3600)
	var got []string
	seen := map[string]bool{}
	for _, one := range items {
		got = append(got, one.Title)
		if one.Link != page || !strings.HasPrefix(one.GUID, page+"#") || seen[one.GUID] {
			t.Errorf("item: %+v", one)
		}
		seen[one.GUID] = true
	}
	want := []string{
		"Move; new, site – " + start.In(tokyo).Format("2006-01-02 15:04") + " – " + start.Add(time.Hour).In(tokyo).Format("2006-01-02 15:04") + " JST",
		"Slow & <shop> – Identified", "Over – Resolved", "Slow & <shop> – Investigating", "Told – Resolved", "Over – Monitoring",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("items:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if one := items[3]; one.Description != "We look<br>\nat &lt;b&gt;it&lt;/b&gt;" || one.PubDate != recent(3*time.Hour).Format(time.RFC1123Z) && one.PubDate != recent(3*time.Hour+time.Second).Format(time.RFC1123Z) {
		t.Errorf("message: %+v", one)
	}
	if items[0].PubDate != "" { // Nobody knows when it was announced.
		t.Errorf("maintenance: %+v", items[0])
	}

	lines := b.calendar()
	host := strings.Split(strings.TrimPrefix(b.url, "http://"), ":")[0]
	const layout = "20060102T150405Z"
	for _, want := range []string{
		"BEGIN:VCALENDAR", "VERSION:2.0", `X-WR-CALNAME:Example\, status – Planned maintenances`, "UID:maintenance-7@" + host, "DTSTART:" + start.Format(layout), "DTEND:" + start.Add(time.Hour).Format(layout),
		`SUMMARY:Move\; new\, site`, `DESCRIPTION:Line\\1\nBEGIN:VEVENT\n` + long, "URL:" + page, "END:VCALENDAR",
	} {
		n := 0
		for _, line := range lines {
			if line == want {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d lines %q in:\n%s", n, want, strings.Join(lines, "\n"))
		}
	}
	if n := strings.Count(strings.Join(lines, "\n"), "\nBEGIN:VEVENT"); n != 1 {
		t.Errorf("%d events", n)
	}
	_, html := b.ask("GET", "/ba-status/")
	for _, want := range []string{`<link rel="alternate" type="application/rss+xml" title="Example, status" href="feed.xml">`, `<a href="feed.xml">RSS feed</a>`, `<a href="maintenances.ics">Calendar of the maintenances</a>`} {
		if !strings.Contains(html, want) {
			t.Errorf("no %s", want)
		}
	}

	// The readers ask often: nothing is sent again without a change, nor during an outage.
	first, _ := b.ask("GET", calendarPath)
	current.Store("")
	waitFor(t, "the outage", func() bool { return strings.Contains(b.logs.String(), "ba-incident does not answer") })
	request, err := http.NewRequestWithContext(t.Context(), "GET", b.url+calendarPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("If-None-Match", first.Header.Get("ETag"))
	response, err := b.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != 304 && time.Now().Minute() != 0 { // The calendar has the hour.
		t.Errorf("status %d", response.StatusCode)
	}
}

// The address of the page is the one of the configuration, or the one that the reader uses.
func TestStatusFeedsAddress(t *testing.T) {
	server := newFakeServer(t, "[]")
	incidents, _ := newPublished(t, `{"incidents":[],"maintenances":[{"id":1,"title":"a","startsAt":"2099-01-01T00:00:00Z","endsAt":"2099-01-02T00:00:00Z"}]}`)
	b := startProgram(t, status.Run, statusWith(server, incidents, ""))
	waitFor(t, "ba-incident", func() bool { return !b.products().IncidentsUnknown })
	get := func(host, scheme string) (int, string) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), "GET", b.url+feedPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Host = host
		request.Header.Set("X-Forwarded-Proto", scheme)
		response, err := b.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		_, after, _ := strings.Cut(string(body), "<link>")
		link, _, _ := strings.Cut(after, "</link>")
		return response.StatusCode, link
	}
	for i := range 30 { // More than those that are kept.
		if code, link := get(fmt.Sprintf("s%d.example.com", i), "https"); code != 200 || link != fmt.Sprintf("https://s%d.example.com/ba-status/", i) {
			t.Fatalf("status %d: %s", code, link)
		}
	}
	if code, link := get("[::1]:8884", "javascript"); code != 200 || link != "http://[::1]:8884/ba-status/" {
		t.Errorf("status %d: %s", code, link)
	}
	if code, _ := get("a'b", ""); code != 400 {
		t.Errorf("strange host: status %d", code)
	}
	b.configure(statusWith(server, incidents, ", url: 'https://status.example.com/'"))
	b.reload()
	if _, link := get("evil.example.com", ""); link != "https://status.example.com/" {
		t.Errorf("link: %s", link)
	}
	if lines := strings.Join(b.calendar(), "\n"); !strings.Contains(lines, "UID:maintenance-1@status.example.com\n") {
		t.Errorf("calendar: %s", lines)
	}

	// Nothing to follow.
	for _, config := range []string{statusWith(server, incidents, ", feeds: false"), strings.Split(statusWith(server, incidents, ""), "incidents:")[0]} {
		b.configure(config)
		b.reload()
		for _, path := range []string{feedPath, calendarPath} {
			if response, _ := b.ask("GET", path); response.StatusCode != 404 {
				t.Errorf("%s: status %d", path, response.StatusCode)
			}
		}
		if _, html := b.ask("GET", "/ba-status/"); strings.Contains(html, "feed.xml") || strings.Contains(html, ".ics") {
			t.Error("the page has the links")
		}
	}
}

func TestStatusFeedsPrivate(t *testing.T) {
	server := newFakeServer(t, "[]")
	incidents, _ := newPublished(t, `{"incidents":[],"maintenances":[]}`)
	b := startProgram(t, status.Run, statusWith(server, incidents, ", public: false")+`accounts: {users: [{name: bob, password_hash: "`+hashed(t, "two")+`"}]}`+"\n")
	for _, path := range []string{feedPath, calendarPath} {
		if response, body := b.ask("GET", path); response.StatusCode != 401 || strings.Contains(body, "Example") {
			t.Errorf("%s: status %d", path, response.StatusCode)
		}
	}
	b.user, b.passwd = "bob", "two" // The readers know this way to log in.
	for _, path := range []string{feedPath, calendarPath} {
		waitFor(t, path, func() bool { response, _ := b.ask("GET", path); return response.StatusCode == 200 })
	}
}

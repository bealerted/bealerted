package test

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/web"
)

func askAnswer(a *web.Answer, accept, etag string) *httptest.ResponseRecorder {
	request := httptest.NewRequest("GET", "/", nil)
	if accept != "" {
		request.Header.Set("Accept-Encoding", accept)
	}
	if etag != "" {
		request.Header.Set("If-None-Match", etag)
	}
	w := httptest.NewRecorder()
	a.Serve(w, request)
	return w
}

func gunzip(t *testing.T, body io.Reader) string {
	t.Helper()
	z, err := gzip.NewReader(body)
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestAnswerCompressed(t *testing.T) {
	text := strings.Repeat(`{"labels":{"alertname":"DiskFull"}}`, 1000)
	a := web.NewAnswer([]byte(text))
	var wait sync.WaitGroup
	for range 8 { // It is compressed once.
		wait.Go(func() { askAnswer(a, "gzip", "") })
	}
	wait.Wait()
	for accept, packed := range map[string]bool{
		"gzip": true, "gzip, deflate, br, zstd": true, "deflate, GZIP;q=0.5": true, "br , gzip ; q=1.0": true,
		"": false, "br": false, "identity": false, "gzip;q=0": false, "gzip; q=0.000, br": false, "gzip;Q=0": false, "gzip; Q=0.5": true, "x-gzip2": false,
	} {
		w := askAnswer(a, accept, "")
		if w.Code != 200 || w.Header().Get("Vary") != "Accept-Encoding" || (w.Header().Get("Content-Encoding") == "gzip") != packed {
			t.Errorf("%q: status %d, headers %v", accept, w.Code, w.Header())
			continue
		}
		got := w.Body.String()
		if packed {
			if len(got) > len(text)/20 {
				t.Errorf("%q: %d bytes of %d", accept, len(got), len(text))
			}
			got = gunzip(t, w.Body)
		}
		if got != text {
			t.Errorf("%q: other content", accept)
		}
	}
}

func TestAnswerNotModified(t *testing.T) {
	a := web.NewAnswer([]byte(strings.Repeat("hello ", 1000)))
	plain, packed := askAnswer(a, "", "").Header().Get("ETag"), askAnswer(a, "gzip", "").Header().Get("ETag")
	if plain == packed || !strings.HasPrefix(plain, `"`) || !strings.HasSuffix(packed, `"`) {
		t.Fatalf("ETags %s and %s", plain, packed)
	}
	for accept, own := range map[string]string{"": plain, "identity": plain, "gzip": packed} {
		// A proxy that compresses the answers itself gives the second one, and a cache the third one.
		for _, etag := range []string{own, "W/" + own, `"other", ` + own, "*"} {
			w := askAnswer(a, accept, etag)
			if w.Code != http.StatusNotModified || w.Body.Len() != 0 || w.Header().Get("ETag") != own || w.Header().Get("Content-Encoding") != "" || w.Header().Get("Vary") == "" {
				t.Errorf("%q, %s: status %d, headers %v", accept, etag, w.Code, w.Header())
			}
		}
		// A cache with the other form only cannot use it.
		for _, etag := range []string{plain, packed} {
			if w := askAnswer(a, accept, etag); etag != own && (w.Code != 200 || w.Header().Get("ETag") != own || w.Body.Len() == 0) {
				t.Errorf("%q, %s of the other form: status %d", accept, etag, w.Code)
			}
		}
		other := web.NewAnswer([]byte(strings.Repeat("other ", 1000)))
		for _, etag := range []string{plain, packed, `""`, "x"} {
			if w := askAnswer(other, accept, etag); w.Code != 200 || w.Body.Len() == 0 {
				t.Errorf("%q, %s of another content: status %d", accept, etag, w.Code)
			}
		}
	}
}

// What gains nothing is sent as it is.
func TestAnswerNotCompressed(t *testing.T) {
	var noise bytes.Buffer
	z := gzip.NewWriter(&noise)
	for i := range 5000 {
		_, _ = fmt.Fprint(z, i*i)
	}
	_ = z.Close()
	for name, content := range map[string][]byte{"empty": nil, "short": []byte(strings.Repeat("a", 500)), "compressed": noise.Bytes()} {
		w := askAnswer(web.NewAnswer(content), "gzip", "")
		if w.Code != 200 || w.Header().Get("Content-Encoding") != "" || !bytes.Equal(w.Body.Bytes(), content) {
			t.Errorf("%s: status %d, headers %v", name, w.Code, w.Header())
		}
	}
}

func TestAnswersOfPrograms(t *testing.T) {
	var alerts []string
	for i := range 50 {
		alerts = append(alerts, fakeAlert(fmt.Sprintf(`{"alertname":"DiskFull","instance":"db-%d"}`, i), "2026-01-01T08:00:00Z", free))
	}
	b := startBoard(t, `servers: [{name: one, url: "`+newFakeServer(t, "["+fakeGroup("ops", alerts...)+"]").URL+`/prefix"}]`)
	waitFor(t, "the alerts", func() bool { return len(b.page().Alerts) == 50 })
	for path, want := range map[string]string{"/ba-dashboard/app.js": "import", "/api/ba-dashboard/v1/alerts": `"db-49"`} {
		// With this header, the client does not decompress by itself.
		response, body := b.ask("GET", path, "Accept-Encoding", "gzip")
		if response.Header.Get("Content-Encoding") != "gzip" || !strings.Contains(gunzip(t, strings.NewReader(body)), want) {
			t.Errorf("%s: headers %v", path, response.Header)
		}
		if response, body = b.ask("GET", path, "Accept-Encoding", "identity"); response.Header.Get("Content-Encoding") != "" || !strings.Contains(body, want) {
			t.Errorf("%s: not as it is: headers %v", path, response.Header)
		}
	}
}

// BenchmarkAnswer is the page of ba-dashboard with thousands of alerts, for one more reader.
func BenchmarkAnswer(b *testing.B) {
	var text strings.Builder
	for i := range 10000 {
		_, _ = fmt.Fprintf(&text, `{"labels":{"alertname":"DiskFull%d","instance":"db-%d:9100","job":"node","severity":"critical"},"annotations":{"summary":"The disk of db-%d is %d%% full"},"startsAt":"2026-01-01T08:%02d:00Z"},`, i%50, i, i, i%100, i%60)
	}
	content := []byte(text.String())
	for name, again := range map[string]bool{"first": false, "next": true} {
		b.Run(name, func(b *testing.B) {
			a := web.NewAnswer(content)
			size := 0
			for b.Loop() {
				if !again {
					a = web.NewAnswer(content)
				}
				size = askAnswer(a, "gzip", "").Body.Len()
			}
			b.ReportMetric(float64(size), "B/answer")
			b.ReportMetric(float64(len(content)), "B/content")
		})
	}
}

// The page of ba-incident is written again only when something of it changes.
func TestIncidentAlertsWritten(t *testing.T) {
	group := func(names ...string) string {
		var alerts []string
		for _, name := range names {
			alerts = append(alerts, fakeAlert(`{"alertname":"`+name+`"}`, "2026-01-01T08:00:00Z", free))
		}
		return "[" + fakeGroup("ops", alerts...) + "]"
	}
	server := newFakeServer(t, group("A", "B"))
	b := startProgram(t, incident.Run, `servers: [{name: a, url: "`+server.URL+`/prefix"}]`+"\ndatabase: {path: \""+filepath.Join(t.TempDir(), "i.db")+"\"}\n")
	waitFor(t, "the alerts", func() bool { return len(b.incidentAlerts().Alerts) == 2 })
	etag := func() string {
		t.Helper()
		response, _ := b.ask("GET", incidentAPI+"alerts")
		if response.StatusCode != 200 || response.Header.Get("Cache-Control") != "no-cache" {
			t.Fatalf("status %d, headers %v", response.StatusCode, response.Header)
		}
		return response.Header.Get("ETag")
	}
	first := etag()
	asked := server.asked.Load()
	waitFor(t, "another read of the server", func() bool { return server.asked.Load() > asked+1 })
	if response, body := b.ask("GET", incidentAPI+"alerts", "If-None-Match", first); response.StatusCode != http.StatusNotModified || body != "" {
		t.Errorf("nothing changed: status %d", response.StatusCode)
	}
	i := b.must("POST", "incidents", incident.Change{Title: "x", Level: "high", Alerts: []string{b.incidentAlerts().Alerts[0].ID}})
	second := etag()
	if got := b.incidentAlerts().Alerts; second == first || got[0].Incident != i.ID || got[1].Incident != 0 {
		t.Errorf("after an incident: %s, %+v", second, got)
	}
	b.must("POST", fmt.Sprintf("incidents/%d/messages", i.ID), incident.Change{Status: "resolved"})
	if etag() != first {
		t.Error("the alerts are not free again")
	}
	other := group("A", "B", "C")
	server.groups.Store(&other)
	waitFor(t, "the new alert", func() bool { return len(b.incidentAlerts().Alerts) == 3 })
	if etag() == first {
		t.Error("same ETag with another alert")
	}
}

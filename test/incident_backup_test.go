package test

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3/driver"

	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/watch"
)

func (b *board) backups() incident.BackupState {
	b.t.Helper()
	response, body := b.ask("GET", incidentAPI+"backups")
	var state incident.BackupState
	if err := json.Unmarshal([]byte(body), &state); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d: %s", response.StatusCode, body)
	}
	return state
}

// place waits for the end of the backup in progress.
func (b *board) place(name string) incident.BackupPlace {
	b.t.Helper()
	var state incident.BackupState
	waitForLong(b.t, "the backup", func() bool { state = b.backups(); return !state.Running })
	for _, p := range state.Places {
		if p.Name == name {
			return p
		}
	}
	b.t.Fatalf("no %s in %+v", name, state)
	return incident.BackupPlace{}
}

func (b *board) backUp() {
	b.t.Helper()
	if status, _, answer := b.call("POST", "backups", incident.Change{}); status != 200 {
		b.t.Fatalf("status %d: %s", status, answer)
	}
}

// useIncident runs a command, and returns its code and what it writes.
func useIncident(t *testing.T, configuration string, arguments ...string) (int, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ba-incident.yml")
	if err := os.WriteFile(path, []byte("servers: [{name: a, url: \"http://127.0.0.1:1\"}]\n"+configuration), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := incident.Run(t.Context(), append([]string{arguments[0], "--config", path}, arguments[1:]...), "1.2.3", &out, &out)
	return code, out.String()
}

func unzip(t *testing.T, data []byte) string {
	t.Helper()
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	text, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func zip(t *testing.T, text string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestIncidentBackup(t *testing.T) {
	testIncidentBackup(t, `{path: "`+filepath.Join(t.TempDir(), "a.db")+`"}`, func(t *testing.T) string {
		return `{path: "` + filepath.Join(t.TempDir(), "b.db") + `"}`
	})
}

// testIncidentBackup copies a database, restores it into new ones, and compares.
func testIncidentBackup(t *testing.T, database string, others ...func(t *testing.T) string) {
	server := newFakeServer(t, "["+fakeGroup("ops", fakeAlert(`{"alertname":"é <b> 🔥","n":"1"}`, "2026-01-01T10:00:00Z", free))+"]")
	directory := t.TempDir()
	settings := `servers: [{name: a, url: "` + server.URL + `/prefix"}]` + "\ndatabase: %s\npublic_receivers: [{receiver: x}]\n"
	var created incident.Incident
	t.Run("copy", func(t *testing.T) {
		b := startProgram(t, incident.Run, fmt.Sprintf(settings, database)+"backups: {directory: \""+directory+"\"}\n")
		waitFor(t, "the alert", func() bool { return len(b.incidentAlerts().Alerts) == 1 })
		created = b.must("POST", "incidents", incident.Change{Title: "Titre é", Text: "line 1\n\"line\" 2 \\ 日本", Public: true, PublicTitle: "Public", Destinations: []string{"x"}, Alerts: []string{b.incidentAlerts().Alerts[0].ID}})
		b.sent(created.ID)
		b.must("POST", fmt.Sprintf("incidents/%d/messages", created.ID), incident.Change{Status: "resolved"})
		if status, _, answer := b.call("PUT", fmt.Sprintf("incidents/%d/review", created.ID), incident.Change{Cause: "é\n\"b\" 日本"}); status != 200 {
			t.Fatalf("review: status %d: %s", status, answer)
		}
		if status, _, answer := b.call("POST", fmt.Sprintf("incidents/%d/tasks", created.ID), incident.Change{Title: "é 日本", Person: "robin", Due: "2199-01-31"}); status != 200 {
			t.Fatalf("task: status %d: %s", status, answer)
		}
		created = b.incident(created.ID)
		b.maintain("POST", "maintenances", incident.Change{Title: "m", Servers: []string{"a"}, Matchers: []watch.Matcher{{Name: "a", Value: "b"}}, StartsAt: time.Now().Add(time.Hour), EndsAt: time.Now().Add(2 * time.Hour)})
		b.place("directory")
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second))) // For another name.
		b.backUp()
		if p := b.place("directory"); p.Error != "" || len(p.Backups) != 2 || time.Since(p.LastSuccess) > time.Minute || p.Backups[0].Size < 100 {
			t.Fatalf("place = %+v", p)
		}
	})
	// Check both the automatic and manual backups, including after a restore.
	latest := func(t *testing.T, dir string, want int) string {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(dir, "*"))
		if err != nil || len(files) != want {
			t.Fatalf("files = %q, want %d backups, %v", files, want, err)
		}
		for _, path := range files {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Errorf("%s: mode = %04o, want 0600", path, got)
			}
		}
		return files[len(files)-1]
	}
	last := latest(t, directory, 2)
	text := unzip(t, readFile(t, last))
	if !strings.HasPrefix(text, `{"format":"ba-incident","schema":9,"program":"1.2.3","at":"`) {
		t.Errorf("header = %.100s", text)
	}
	lines := func(text string) string { _, text, _ = strings.Cut(text, "\n"); return text } // Without the date.
	for i, other := range others {
		t.Run(fmt.Sprint("restore ", i), func(t *testing.T) {
			database := "database: " + other(t) + "\n"
			if code, out := useIncident(t, database, "restore", last); code != 0 || !strings.HasPrefix(out, "restored: ") || !strings.Contains(out, "from ba-incident 1.2.3") {
				t.Fatalf("code %d: %s", code, out)
			}
			if code, out := useIncident(t, database, "restore", last); code != 1 || !strings.Contains(out, "already has data") {
				t.Errorf("again: code %d: %s", code, out)
			}
			again := t.TempDir()
			b := startProgram(t, incident.Run, fmt.Sprintf(settings, strings.TrimSpace(strings.TrimPrefix(database, "database: ")))+"backups: {directory: \""+again+"\"}\n")
			if got := b.incident(created.ID); !equalJSON(t, got, created) {
				t.Errorf("incident = %+v, want %+v", got, created)
			}
			if p := b.place("directory"); p.Error != "" || len(p.Backups) != 1 {
				t.Fatalf("place = %+v", p)
			}
			copied := latest(t, again, 1)
			if got := lines(unzip(t, readFile(t, copied))); withoutSilences(got) != withoutSilences(lines(text)) {
				t.Errorf("copy = %s\nwant %s", got, lines(text))
			}
			// The identifiers continue.
			if next := b.must("POST", "incidents", incident.Change{Title: "next", Text: "a"}); next.ID <= created.ID {
				t.Errorf("identifier %d after %d", next.ID, created.ID)
			}
		})
	}
}

// emptyDatabase removes the tables of a database that is only for the tests.
func emptyDatabase(t *testing.T, kind, address string) {
	t.Helper()
	for _, table := range []string{"audit_events", "issues", "tasks", "maintenance_silences", "maintenances", "reviews", "sends", "alerts", "entries", "incidents", "ba_incident_version"} {
		useDatabase(t, kind, address, "DROP TABLE "+table)
	}
}

// useDatabase runs a statement without ba-incident.
func useDatabase(t *testing.T, kind, address, statement string) {
	t.Helper()
	driverName, source := "mysql", "bealerted:bealerted@tcp("+address+")/bealerted"
	if kind == "postgresql" {
		driverName, source = "pgx", "postgres://bealerted:bealerted@"+address+"/bealerted?sslmode=disable"
	}
	db, err := sql.Open(driverName, source)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), statement); err != nil {
		t.Fatal(err)
	}
}

// withoutSilences leaves out the state of the maintenances, which goes on: this server has no silences.
func withoutSilences(text string) string {
	text, _, _ = strings.Cut(text, `{"table":"maintenance_silences"`)
	return text
}

func equalJSON(t *testing.T, a, b any) bool {
	t.Helper()
	first, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	second, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(first) == string(second)
}

// All the tables must be in the backups, even those of a later version.
func TestIncidentBackupTables(t *testing.T) {
	path, directory := filepath.Join(t.TempDir(), "a.db"), t.TempDir()
	t.Run("copy", func(t *testing.T) {
		b := startProgram(t, incident.Run, `servers: [{name: a, url: "http://127.0.0.1:1"}]`+"\ndatabase: {path: \""+path+"\"}\nbackups: {directory: \""+directory+"\"}\n")
		b.place("directory")
	})
	db, err := driver.Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(t.Context(), "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite%' AND name <> 'ba_incident_version'")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	files, _ := filepath.Glob(filepath.Join(directory, "*"))
	text, n := unzip(t, readFile(t, files[0])), 0
	for ; rows.Next(); n++ {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, `{"table":"`+name+`"`) {
			t.Errorf("the backups do not have the table %s", name)
		}
	}
	if err := rows.Err(); err != nil || n < 7 {
		t.Errorf("%d tables, %v", n, err)
	}
}

func TestIncidentRestoreRefused(t *testing.T) {
	const incidents = `{"table":"incidents","columns":["id","title","search_text","level","status","created_at","created_by","updated_at","resolved_at"]}` + "\n" + `[7,"old","old","","resolved",1,"a",1,1]` + "\n"
	const header = `{"format":"ba-incident","schema":1,"program":"0.10.0","at":"2026-01-01T00:00:00Z"}` + "\n"
	const end = `{"end":true,"rows":1}` + "\n"
	directory := t.TempDir()
	restore := func(name string, content []byte) (int, string, string) {
		t.Helper()
		file := filepath.Join(directory, "file")
		if err := os.WriteFile(file, content, 0o600); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(directory, name+".db")
		database := `database: {path: "` + path + `"}` + "\n"
		code, out := useIncident(t, database, "restore", file)
		// Check before the service opens the database. A refused restore
		// may leave no file, but any files it created must still be private.
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			info, err := os.Stat(path + suffix)
			if os.IsNotExist(err) && (code != 0 || suffix != "") {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Errorf("%s: mode = %04o, want 0600", info.Name(), got)
			}
		}
		return code, out, database
	}
	// A backup of an older version is updated.
	code, out, database := restore("old", zip(t, header+incidents+end))
	if code != 0 || out != "restored: 1 lines, from ba-incident 0.10.0, 2026-01-01T00:00:00Z\n" {
		t.Fatalf("code %d: %s", code, out)
	}
	t.Run("old", func(t *testing.T) {
		b := startProgram(t, incident.Run, `servers: [{name: a, url: "http://127.0.0.1:1"}]`+"\n"+database)
		if i := b.incident(7); i.Title != "old" || i.PublicTitle != "" {
			t.Errorf("incident = %+v", i)
		}
		if response, body := b.ask("GET", incidentAPI+"backups"); response.StatusCode != 409 || !strings.Contains(body, "the configuration has no backups") {
			t.Errorf("status %d: %s", response.StatusCode, body)
		}
	})
	whole := zip(t, header+incidents+end)
	for name, one := range map[string]struct {
		content []byte
		want    string
	}{
		"other":     {[]byte("hello"), "this is not a backup"},
		"format":    {zip(t, `{"format":"x"}`), "this is not a backup"},
		"newer":     {zip(t, `{"format":"ba-incident","schema":99,"program":"9.0.0"}`), "this backup is from ba-incident 9.0.0: use this version, or a newer one"},
		"end":       {zip(t, header+incidents), "a part of the backup is missing"},
		"line":      {zip(t, header+strings.Split(incidents, "\n")[0]+"\n"+end), "a part of the backup is missing"},
		"cut":       {whole[:len(whole)-4], "a part of the backup is missing"},
		"checksum":  {append(slices.Clone(whole[:len(whole)-8]), 1, 2, 3, 4, whole[len(whole)-4], 0, 0, 0), "a part of the backup is missing"},
		"injection": {zip(t, header+`{"table":"incidents","columns":["id) SELECT 1 --"]}`+"\n"+end), "unknown table"},
		"table":     {zip(t, header+`{"table":"sqlite_master","columns":["id"]}`+"\n"+end), "unknown table"},
		"width":     {zip(t, header+strings.Replace(incidents, "[7,", "[7,8,", 1)+end), "this backup is damaged"},
	} {
		code, out, database := restore(name, one.content)
		if code != 1 || !strings.Contains(out, one.want) {
			t.Errorf("%s: code %d: %s", name, code, out)
		}
		// Nothing remains of it: a good one can follow.
		if !strings.Contains(one.want, "part") && !strings.Contains(one.want, "damaged") {
			continue
		}
		if code, out := useIncident(t, database, "restore", filepath.Join(directory, "good")); code != 1 || !strings.Contains(out, "no such file") {
			t.Errorf("%s: code %d: %s", name, code, out)
		}
		if code, out, _ := restore(name, whole); code != 0 {
			t.Errorf("%s, then a good one: code %d: %s", name, code, out)
		}
	}
	if code, out := useIncident(t, database, "backups"); code != 1 || !strings.Contains(out, "the configuration has no backups") {
		t.Errorf("code %d: %s", code, out)
	}
	for _, arguments := range [][]string{{"restore"}, {"restore", "a", "b"}, {"backups", "a"}, {"check", "a"}} {
		if code, out := useIncident(t, database, arguments...); code != 2 || !strings.Contains(out, "Usage: ba-incident") {
			t.Errorf("%q: code %d: %s", arguments, code, out)
		}
	}
}

// fakeS3 keeps objects in memory.
type fakeS3 struct {
	*httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
	refuse  atomic.Bool
	noList  atomic.Bool
	problem string
}

func newFakeS3(t *testing.T) *fakeS3 {
	t.Helper()
	s := &fakeS3{objects: map[string][]byte{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		authorization := r.Header.Get("Authorization")
		if !strings.HasPrefix(authorization, "AWS4-HMAC-SHA256 Credential=KEY/") || !strings.Contains(authorization, "/eu-west-3/s3/aws4_request") || r.Header.Get("X-Amz-Content-Sha256") != fmt.Sprintf("%x", sha256.Sum256(body)) {
			s.problem = fmt.Sprintf("%s %s %q", r.Method, r.URL, authorization)
		}
		list := r.Method == "GET" && r.URL.Path == "/my.bucket" || r.URL.Path == "/my.bucket/"
		if s.refuse.Load() || list && s.noList.Load() {
			w.WriteHeader(403)
			_, _ = io.WriteString(w, `<?xml version="1.0"?><Error><Code>AccessDenied</Code><Message>No`+"\n"+`way</Message><AWSAccessKeyId>KEY</AWSAccessKeyId></Error>`)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/my.bucket/")
		switch {
		case list: // One object in each page.
			keys := []string{}
			for name := range s.objects {
				if strings.HasPrefix(name, r.URL.Query().Get("prefix")) && name > r.URL.Query().Get("continuation-token") {
					keys = append(keys, name)
				}
			}
			slices.Sort(keys)
			_, _ = fmt.Fprintf(w, "<ListBucketResult><IsTruncated>%t</IsTruncated>", len(keys) > 1)
			if len(keys) > 0 {
				_, _ = fmt.Fprintf(w, "<NextContinuationToken>%s</NextContinuationToken><Contents><Key>%s</Key><Size>%d</Size></Contents>", keys[0], keys[0], len(s.objects[keys[0]]))
			}
			_, _ = io.WriteString(w, "</ListBucketResult>")
		case r.Method == "PUT":
			s.objects[key] = body
		case r.Method == "DELETE":
			delete(s.objects, key)
			w.WriteHeader(204)
		case s.objects[key] == nil:
			w.WriteHeader(404)
		default:
			_, _ = w.Write(s.objects[key])
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *fakeS3) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := []string{}
	for name := range s.objects {
		keys = append(keys, name)
	}
	slices.Sort(keys)
	return keys
}

func TestIncidentBackupS3(t *testing.T) {
	s := newFakeS3(t)
	testBackupS3(t, `bucket: my.bucket, region: eu-west-3, endpoint: "`+s.URL+`", access_key: KEY, secret_key: hidden-secret`, func(name string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.objects["a/b/"+name] = []byte("x")
	}, func() []string { return s.keys() })
	if s.problem != "" {
		t.Errorf("request = %s", s.problem)
	}
}

func testBackupS3(t *testing.T, settings string, add func(name string), keys func() []string) {
	directory := t.TempDir()
	backups := "backups: {directory: \"" + directory + "\", s3: {prefix: /a/b, " + settings + "}, retention: 24h}\n"
	for i := range 6 {
		add(fmt.Sprintf("ba-incident-2026010%dT000000Z.jsonl.gz", i+1))
	}
	add("ba-incident-other.txt")
	t.Run("run", func(t *testing.T) {
		b := startProgram(t, incident.Run, `servers: [{name: a, url: "http://127.0.0.1:1"}]`+"\n"+backups)
		b.must("POST", "incidents", incident.Change{Title: "kept"})
		time.Sleep(1100 * time.Millisecond)
		b.backUp()
		// The old ones are removed, except the three most recent. Other files remain.
		if p := b.place("s3"); p.Error != "" || p.Warning != "" || len(p.Backups) != 3 || time.Since(p.LastSuccess) > time.Minute {
			t.Errorf("place = %+v", p)
		}
		if p := b.place("directory"); p.Error != "" || len(p.Backups) != 2 {
			t.Errorf("place = %+v", p)
		}
	})
	all := keys()
	if len(all) != 4 || all[3] != "a/b/ba-incident-other.txt" || all[0] != "a/b/ba-incident-20260106T000000Z.jsonl.gz" {
		t.Errorf("objects = %q", all)
	}
	// Only the bucket is left.
	if err := os.RemoveAll(directory); err != nil {
		t.Fatal(err)
	}
	code, out := useIncident(t, backups, "backups")
	name := strings.TrimPrefix(all[2], "a/b/")
	if code != 1 || !strings.Contains(out, "s3         "+name+"  ") || !strings.Contains(out, "directory: no such file") {
		t.Errorf("code %d: %s", code, out)
	}
	database := "database: {path: \"" + filepath.Join(t.TempDir(), "a.db") + "\"}\n"
	if code, out := useIncident(t, database+backups, "restore", name); code != 0 || !strings.HasPrefix(out, "restored: 4 lines") {
		t.Errorf("code %d: %s", code, out)
	}
	if code, out := useIncident(t, database+backups, "restore", "ba-incident-20200101T000000Z.jsonl.gz"); code != 1 || !strings.Contains(out, "s3: ") {
		t.Errorf("code %d: %s", code, out)
	}
}

// A failure is on the pages, in the metrics and, if the next attempt fails too, in an alert.
func TestIncidentBackupFailure(t *testing.T) {
	r, s := startReceiver(t), newFakeS3(t)
	directory := filepath.Join(t.TempDir(), "absent")
	b := startProgram(t, incident.Run, `servers: [{name: a, url: "`+r.url+`"}]
backups:
  directory: "`+directory+`"
  s3: {bucket: my.bucket, region: eu-west-3, endpoint: "`+s.URL+`", access_key: KEY, secret_key: hidden-secret}
  alert_labels: {team: infra, level: critical}
`)
	p := b.place("directory")
	if p.Error != "no such file or directory" || !p.LastSuccess.IsZero() || p.FailedAt.IsZero() {
		t.Errorf("place = %+v", p)
	}
	if p := b.place("s3"); p.Error != "" || len(p.Backups) != 1 {
		t.Errorf("s3 = %+v", p)
	}
	if next := time.Until(b.backups().Next); next > 5*time.Minute || next < 4*time.Minute {
		t.Errorf("next attempt in %s", next)
	}
	failing := func() string { return *b.incidentAlerts().FailingBackups }
	if got := failing(); got != "directory: no such file or directory" {
		t.Errorf("failing = %q", got)
	}
	if _, metrics := b.ask("GET", "/metrics"); !strings.Contains(metrics, `ba_incident_backup_failing{destination="directory"} 1`) || !strings.Contains(metrics, `ba_incident_backup_failing{destination="s3"} 0`) || !strings.Contains(metrics, `ba_incident_backup_last_success_timestamp_seconds{destination="directory"} 0`) {
		t.Errorf("metrics = %s", metrics)
	}
	alerts := func() string {
		var list []string
		for _, a := range b.incidentAlerts().Alerts {
			list = append(list, a.Labels["alertname"]+" "+a.Labels["destination"]+" "+a.Labels["team"]+" "+a.Level+": "+a.Annotations["description"])
		}
		slices.Sort(list)
		return strings.Join(list, "\n")
	}
	if got := alerts(); got != "" {
		t.Errorf("alerts = %s", got)
	}
	s.refuse.Store(true)
	b.backUp()
	waitForLong(t, "the alert", func() bool { return alerts() != "" })
	if got := alerts(); got != "BaIncidentBackupFailed directory infra critical: no such file or directory. There is no older backup." {
		t.Errorf("alerts = %s", got)
	}
	if got := b.place("s3").Error; got != "refused: AccessDenied: No way" {
		t.Errorf("s3 = %s", got)
	}
	b.backUp()
	waitForLong(t, "both alerts", func() bool { return strings.Count(alerts(), "\n") == 1 })
	if got := alerts(); !strings.Contains(got, "s3 infra critical: refused: AccessDenied: No way. The last one that succeeded is from 20") {
		t.Errorf("alerts = %s", got)
	}
	// During a backup, which may last 30 minutes, nobody sends the alerts again.
	func() {
		s.mu.Lock() // S3 does not answer.
		defer s.mu.Unlock()
		b.backUp()
		waitForLong(t, "a longer life", func() bool {
			var list []struct{ EndsAt time.Time }
			if _, body := r.request("GET", "/api/v2/alerts"); json.Unmarshal([]byte(body), &list) != nil {
				return false
			}
			return len(list) == 2 && time.Until(list[0].EndsAt) > 30*time.Minute && time.Until(list[1].EndsAt) > 30*time.Minute
		})
	}()
	waitForLong(t, "the end of the backup", func() bool { return !b.backups().Running })
	// A reload repairs nothing.
	since := b.place("s3").FailedAt
	b.reload()
	time.Sleep(time.Second)
	if p := b.place("s3"); !p.FailedAt.Equal(since) || strings.Count(alerts(), "\n") != 1 {
		t.Errorf("after a reload: s3 = %+v, alerts = %s", p, alerts())
	}
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	s.refuse.Store(false)
	s.noList.Store(true) // Not a failure of the backup.
	b.backUp()
	waitForLong(t, "the end of the alerts", func() bool { return alerts() == "" })
	if p := b.place("s3"); p.Error != "" || p.Warning != "the backups cannot be listed: refused: AccessDenied: No way" || time.Since(p.LastSuccess) > time.Minute || failing() != "" {
		t.Errorf("s3 = %+v", p)
	}
	_, page := b.ask("GET", incidentAPI+"backups")
	if text := b.logs.String() + page; strings.Contains(text, "hidden-secret") || strings.Contains(text, s.URL) || strings.Contains(page, directory) {
		t.Errorf("secret in %s", text)
	}
}

// After a stop, the backup that was missed is done at once, but not one that is recent enough.
func TestIncidentBackupMissed(t *testing.T) {
	for name, one := range map[string]struct {
		age  time.Duration
		want int
	}{"missed": {25 * time.Hour, 2}, "recent": {time.Second, 1}, "future": {-25 * time.Hour, 2}} {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			at := time.Now().Add(-one.age).UTC()
			if err := os.WriteFile(filepath.Join(directory, "ba-incident-"+at.Format("20060102T150405Z")+".jsonl.gz"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			later := time.Now().Add(2 * time.Hour)
			schedule := fmt.Sprintf(`"%d %d * * *"`, later.Minute(), later.Hour())
			b := startProgram(t, incident.Run, `servers: [{name: a, url: "http://127.0.0.1:1"}]`+"\nbackups: {directory: \""+directory+"\", schedule: "+schedule+"}\n")
			if p := b.place("directory"); len(p.Backups) != one.want {
				t.Errorf("backups = %+v", p.Backups)
			}
			if next := time.Until(b.backups().Next); next < time.Hour || next > 3*time.Hour {
				t.Errorf("next in %s", next)
			}
		})
	}
}

// The alert that was sent must end, with the labels that it had.
func TestIncidentBackupAlertLabels(t *testing.T) {
	r := startReceiver(t)
	servers, directory := `servers: [{name: a, url: "`+r.url+`"}]`+"\n", filepath.Join(t.TempDir(), "absent")
	labelled := func(team string) string {
		return servers + `backups: {directory: "` + directory + `", alert_labels: {team: ` + team + "}}\n"
	}
	b := startProgram(t, incident.Run, labelled("infra"))
	b.place("directory")
	b.backUp()
	teams := func() string {
		var list []struct{ Labels map[string]string }
		_, body := r.request("GET", "/api/v2/alerts")
		if err := json.Unmarshal([]byte(body), &list); err != nil {
			t.Fatal(err)
		}
		var all []string
		for _, a := range list {
			all = append(all, a.Labels["team"])
		}
		slices.Sort(all)
		return strings.Join(all, " ")
	}
	waitForLong(t, "the alert", func() bool { return teams() == "infra" })
	b.configure(labelled("storage"))
	b.reload()
	waitForLong(t, "the other labels", func() bool { return teams() == "storage" })
	b.configure(servers)
	b.reload()
	waitForLong(t, "the end", func() bool { return teams() == "" })
}

func TestIncidentBackupConfig(t *testing.T) {
	directory := t.TempDir()
	for text, want := range map[string]string{
		"backups: {}":                                                        "backups needs directory, s3, or both",
		"backups: {directory: a, schedule: x}":                               "invalid schedule: want 5 fields",
		"backups: {directory: a, timezone: x}":                               `unknown timezone "x"`,
		"backups: {directory: a, retention: 1m}":                             "retention must be at least 1h",
		"backups: {directory: a, x: 1}":                                      `unknown field "x" in backups`,
		"backups: {s3: {region: a}}":                                         "bucket",
		"backups: {s3: {bucket: abc}}":                                       "region",
		"backups: {s3: {bucket: \"https://a/b\", region: a}}":                "invalid bucket",
		"backups: {s3: {bucket: abc, region: a.b}}":                          "invalid region",
		"backups: {s3: {bucket: abc, region: a, prefix: a/../b}}":            "invalid prefix",
		"backups: {s3: {bucket: abc, region: a, prefix: \"a?b\"}}":           "invalid prefix",
		"backups: {s3: {bucket: abc, endpoint: \"ftp://hidden-secret\"}}":    "invalid endpoint",
		"backups: {s3: {bucket: abc, region: a, access_key: a}}":             "access_key needs secret_key",
		"backups: {s3: {bucket: abc, region: a, secret_key: hidden-secret}}": "access_key needs secret_key",

		"backups: {s3: {bucket: abc, region: a, access_key: a, secret_key: hidden-secret, secret_key_file: b}}": "secret_key_file",
		"backups: {s3: {bucket: abc, region: a, access_key: a, secret_key_file: absent}}":                       "backups: open ",
		"backups: {s3: {bucket: abc, region: a, tls: {ca_file: absent}}}":                                       "backups: open ",
	} {
		if code, out := useIncident(t, text, "check"); code != 1 || !strings.Contains(out, want) || strings.Contains(out, "hidden-secret") {
			t.Errorf("%s: code %d: %s", text, code, out)
		}
	}
	if code, out := useIncident(t, "backups: {directory: \""+directory+"\", s3: {bucket: abc, region: a}, retention: 0s, timezone: Europe/Paris, schedule: '@hourly'}", "check"); code != 0 || !strings.Contains(out, "backups: directory and s3") {
		t.Errorf("code %d: %s", code, out)
	}
	if _, out := useIncident(t, "", "check"); !strings.Contains(out, "backups: none") {
		t.Errorf("without backups: %s", out)
	}
}

// Only the backups that are older than the retention are removed, and nothing with 0.
func TestIncidentBackupRetention(t *testing.T) {
	for retention, want := range map[string]int{"1h": 3, "24h": 6, "0s": 8} {
		t.Run(retention, func(t *testing.T) {
			directory := t.TempDir()
			write := func(name string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(directory, name), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC()
			var previous []string
			for _, hours := range []int{2, 3, 4, 5, 6, 25, 26} {
				name := "ba-incident-" + now.Add(-time.Duration(hours)*time.Hour).Format("20060102T150405Z") + ".jsonl.gz"
				write(name)
				previous = append(previous, name)
			}
			const other = "ba-incident-20200101T000000Z.jsonl.gz.other"
			write(other)
			// Avoid a scheduled backup between the last file and our manual backup.
			later := now.Add(2 * time.Hour)
			schedule := fmt.Sprintf("'%d %d * * *'", later.Minute(), later.Hour())
			b := startProgram(t, incident.Run, `servers: [{name: a, url: "http://127.0.0.1:1"}]`+"\nbackups: {retention: "+retention+", timezone: UTC, schedule: "+schedule+", directory: \""+directory+"\"}\n")
			b.place("directory")
			b.backUp()
			p := b.place("directory")
			if len(p.Backups) != want || p.Warning != "" || p.Error != "" {
				t.Fatalf("place = %+v", p)
			}
			// Even when every previous backup has expired, keep the newest three in total.
			expected := append([]string{other, p.Backups[0].Name}, previous[:want-1]...)
			slices.Sort(expected)
			files, err := os.ReadDir(directory)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, file := range files {
				names = append(names, file.Name())
			}
			if !slices.Equal(names, expected) {
				t.Errorf("files = %q, want %q", names, expected)
			}
		})
	}
	if code, out := useIncident(t, `backups: {s3: {bucket: private-name, region: a, endpoint: "http://127.0.0.1:1", access_key: a, secret_key: b}}`, "backups"); code != 1 || !strings.Contains(out, "refused") || strings.Contains(out, "private-name") {
		t.Errorf("code %d: %s", code, out)
	}
}

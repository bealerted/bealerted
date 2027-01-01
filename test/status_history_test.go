package test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/status"
)

// noon returns a time zone where it is about noon, so that no test is near a change of day.
func noon() string {
	switch offset := time.Now().UTC().Hour() - 12; { // The signs of these names are reversed.
	case offset > 0:
		return "Etc/GMT+" + strconv.Itoa(offset)
	case offset < 0:
		return "Etc/GMT" + strconv.Itoa(offset)
	}
	return "Etc/GMT"
}

// pastState is a state from some minutes ago until others.
type pastState struct {
	from, until int
	code        byte
}

// writePast makes the file that ba-status would have written about the product shop. The first state
// starts the data.
func writePast(t *testing.T, storage string, states ...pastState) {
	t.Helper()
	now := time.Now().Unix() / 60
	days := map[int64][]byte{}
	for _, s := range states {
		for m := now - int64(s.from); m <= now-int64(s.until); m++ {
			if days[m/1440] == nil {
				days[m/1440] = []byte(strings.Repeat("-", 1440))
			}
			days[m/1440][m%1440] = s.code
		}
	}
	texts := map[int64]string{}
	for number, codes := range days {
		for i := 0; i < len(codes); {
			n := 1
			for i+n < len(codes) && codes[i+n] == codes[i] {
				n++
			}
			texts[number] += strconv.Itoa(n) + string(codes[i])
			i += n
		}
	}
	data, err := json.Marshal(map[string]any{"version": 1, "savedAt": time.Now(), "data": map[string]any{
		"products": map[string]any{"shop": map[string]any{"since": now - int64(states[0].from), "days": texts}}, "fixes": map[string]any{},
	}})
	if err == nil {
		err = os.MkdirAll(storage, 0o700)
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(storage, "history.json"), data, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func (b *board) history() []status.ProductAvailability {
	b.t.Helper()
	response, body := b.ask("GET", statusAPI+"history")
	var all status.Availability
	if err := json.Unmarshal([]byte(body), &all); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d, %v: %s", response.StatusCode, err, body)
	}
	return all.Products
}

// minutes writes the total of all the days: operational, degraded, unavailable, unknown.
func minutes(p status.ProductAvailability) string {
	o, d, u, x := 0, 0, 0, 0
	for _, day := range p.Days {
		o, d, u, x = o+day.Operational, d+day.Degraded, u+day.Unavailable, x+day.Unknown
	}
	return fmt.Sprintf("%d %d %d %d", o, d, u, x)
}

// near accepts one minute more, as the time goes on during a test.
func near(t *testing.T, p status.ProductAvailability, o, d, u, x int) {
	t.Helper()
	var got [4]int
	if _, err := fmt.Sscan(minutes(p), &got[0], &got[1], &got[2], &got[3]); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{o, d, u, x} {
		if got[i] < want-1 || got[i] > want+1 {
			t.Errorf("minutes = %v, want %d %d %d %d", got, o, d, u, x)
			return
		}
	}
}

const shopProduct = "products:\n  - {name: shop, title: Shop, unavailable: [{matchers: [alertname=Down]}], degraded: [{matchers: [alertname=Slow]}]}\n"

func shopConfig(server *fakeServer, storage, page string) string {
	return `servers: [{name: main, url: "` + server.URL + `/prefix"}]` + "\n" + shopProduct + "storage_path: " + storage + "\npage: {time_zone: " + noon() + page + "}\n"
}

func TestStatusHistory(t *testing.T) {
	const day = 1440
	server, storage := newFakeServer(t, "[]"), t.TempDir()
	// It stopped one hour ago. 3 days ago, it was unavailable for half an hour, and 2 days ago degraded.
	writePast(t, storage,
		pastState{10 * day, 61, 'o'}, pastState{3*day + 30, 3*day + 1, 'u'}, pastState{2*day + 90, 2*day + 1, 'd'})
	b := startProgram(t, status.Run, shopConfig(server, storage, ""))
	b.waitStates("operational: shop=operational")
	p := b.history()[0]
	near(t, p, 10*day-60-30-90, 90, 30, 60)
	if len(p.Days) != 90 || p.Percent == nil || *p.Percent != 99.79 {
		t.Errorf("percent = %v, %d days", *p.Percent, len(p.Days))
	}
	states := ""
	for _, d := range p.Days[78:] {
		states += d.State + " "
	}
	// The hour without ba-status is unknown, never operational.
	if states != "none operational operational operational operational operational operational operational unavailable degraded operational unknown " && states != "none none operational operational operational operational operational operational unavailable degraded operational unknown " {
		t.Errorf("states = %s", states)
	}
	if d := p.Days[86]; d.Unavailable != 30 || d.Operational != day-30 {
		t.Errorf("3 days ago: %+v", d)
	}
	_, page := b.ask("GET", "/ba-status/")
	for _, want := range []string{
		`Availability: <data value="99.79">99.79%</data>`, `<title>` + p.Days[86].Date + `: Unavailable 30 min</title>`, `<title>` + p.Days[87].Date + `: Degraded 1 h 30 min</title>`,
		"Days with a problem (3)", "No data",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page has no %s", want)
		}
	}
	b.waitMetric(`ba_status_availability_ratio{product="shop"} 0.9979`)

	// A restart keeps it, and changes nothing.
	b.stop()
	b = startProgram(t, status.Run, shopConfig(server, storage, ""))
	b.waitStates("operational: shop=operational")
	near(t, b.history()[0], 10*day-60-30-90, 90, 30, 60)
}

// The page waits for the delay before it shows a problem, but the past has it from its start.
func TestStatusHistoryStart(t *testing.T) {
	server, storage := newFakeServer(t, "[]"), t.TempDir()
	writePast(t, storage, pastState{100, 1, 'o'})
	server.fire(fakeAlert(`{"alertname":"Down"}`, before(6*time.Minute), free))
	b := startProgram(t, status.Run, shopConfig(server, storage, ""))
	b.waitStates("unavailable: shop=unavailable")
	near(t, b.history()[0], 94, 0, 7, 0)

	// An old alert, which a new configuration follows, does not change what was known long ago.
	server.fire(fakeAlert(`{"alertname":"Slow"}`, before(99*time.Minute), free))
	b.waitStates("degraded: shop=degraded")
	got := b.history()[0]
	if days := got.Days[88:]; days[0].Degraded+days[1].Degraded > 12 || days[0].Operational+days[1].Operational < 85 {
		t.Errorf("minutes = %s", minutes(got))
	}
}

// Without news for less than the delay, the last state remains. An alert explains a longer time.
func TestStatusHistoryGaps(t *testing.T) {
	old := before(80 * time.Minute)
	for _, c := range []struct {
		name       string
		states     []pastState
		alert      string
		o, d, u, x int
	}{
		{"short", []pastState{{100, 4, 'o'}}, "", 101, 0, 0, 0},
		{"short, after a problem", []pastState{{100, 11, 'o'}, {10, 4, 'u'}}, "", 91, 0, 10, 0},
		{"missing days", []pastState{{7200, 7141, 'o'}, {60, 1, 'd'}}, "", 61, 60, 0, 7080},
		{"long", []pastState{{100, 31, 'o'}}, "", 71, 0, 0, 30},
		{"long, with an alert", []pastState{{100, 81, 'o'}}, old, 20, 81, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			server, storage := newFakeServer(t, "[]"), t.TempDir()
			writePast(t, storage, c.states...)
			want := "operational: shop=operational"
			if c.alert != "" {
				server.fire(fakeAlert(`{"alertname":"Slow"}`, c.alert, free))
				want = "degraded: shop=degraded"
			}
			b := startProgram(t, status.Run, shopConfig(server, storage, ""))
			b.waitStates(want)
			near(t, b.history()[0], c.o, c.d, c.u, c.x)
		})
	}
}

// While a server is down, the time is not operational, even before the page tells it.
func TestStatusHistoryOutage(t *testing.T) {
	server, storage := newFakeServer(t, "[]"), t.TempDir()
	server.status.Store(500)
	writePast(t, storage, pastState{100, 31, 'o'})
	b := startProgram(t, status.Run, shopConfig(server, storage, ""))
	// The initial state is also unknown, but has no failure time yet.
	waitFor(t, "the first failed status check", func() bool {
		v := b.products()
		return v.State == status.Unknown && len(v.Products) == 1 && v.Products[0].Name == "shop" && v.Products[0].State == status.Unknown && !v.Products[0].Since.IsZero()
	})
	near(t, b.history()[0], 70, 0, 0, 31)
	// The page said that nobody knows: the short time before the answer remains unknown.
	b.stop()
	content, err := os.ReadFile(filepath.Join(storage, "history.json"))
	if err != nil || !strings.Contains(string(content), `"broken":true`) {
		t.Errorf("%v: %s", err, content)
	}
}

func TestStatusHistoryCorrections(t *testing.T) {
	server, storage := newFakeServer(t, "[]"), t.TempDir()
	writePast(t, storage, pastState{1000, 1, 'o'}, pastState{600, 501, 'u'}, pastState{100, 81, '-'})
	users := `accounts: {users: [{name: ann, password_hash: "` + hashed(t, "one") + `", role: editor}]}` + "\n"
	b := startProgram(t, status.Run, users+shopConfig(server, storage, ""))
	b.waitStates("operational: shop=operational")
	ann := b.statusLogin("ann", "one")
	near(t, b.history()[0], 881, 0, 100, 20)
	put := func(body string, want int) {
		t.Helper()
		if got := b.status(ann, "PUT", statusAPI+"corrections/shop", body); got != want {
			t.Fatalf("%s: status %d, want %d", body, got, want)
		}
	}
	ago := func(m int) string { return time.Now().Add(-time.Duration(m) * time.Minute).UTC().Format(time.RFC3339) }
	period := func(state string, from, until int) string {
		return `{"state":"` + state + `","from":"` + ago(from) + `","until":"` + ago(until) + `"}`
	}

	// A false alarm. The period is longer: another minute may have started since writePast.
	put(period("operational", 605, 495), 200)
	near(t, b.history()[0], 981, 0, 0, 20)
	if p := b.history()[0]; *p.Percent != 100 {
		t.Errorf("percent = %v", *p.Percent)
	}
	// Someone knows what happened while nobody watched.
	put(period("degraded", 100, 81), 200)
	near(t, b.history()[0], 981, 20, 0, 0)
	// The page itself has no correction.
	if p := b.team(ann)["shop"]; p.Correction != nil || p.State != "operational" {
		t.Errorf("shop = %+v", p)
	}
	put(period("computed", 550, 501), 200)
	near(t, b.history()[0], 931, 20, 50, 0)

	// A correction of now, which started before. It stays in the past after its end.
	put(`{"state":"unavailable","from":"`+ago(10)+`"}`, 200)
	if p := b.products().Products[0]; p.State != "unavailable" || time.Since(p.Since) < 9*time.Minute {
		t.Errorf("shop = %+v", p)
	}
	if got := b.status(ann, "DELETE", statusAPI+"corrections/shop", ""); got != 200 {
		t.Fatalf("status %d", got)
	}
	b.waitStates("operational: shop=operational")
	near(t, b.history()[0], 920, 20, 61, 0)
	b.stop()
	b = startProgram(t, status.Run, users+shopConfig(server, storage, ""))
	b.waitStates("operational: shop=operational")
	near(t, b.history()[0], 920, 20, 61, 0)

	ann = b.statusLogin("ann", "one")
	for _, body := range []string{
		period("operational", 50, 60), period("unknown", 60, 50), `{"state":"degraded","from":"` + in(time.Hour) + `"}`, period("degraded", 91*1440, 50),
		`{"state":"computed","from":"` + ago(10) + `"}`, `{"state":"computed","until":"` + in(time.Hour) + `"}`, `{"state":"operational","from":"` + ago(10) + `"}`,
		`{"state":"degraded","until":"` + ago(10) + `"}`,
	} {
		put(body, 400)
	}
	if got := b.status(ann, "PUT", statusAPI+"corrections/gone", period("degraded", 60, 50)); got != 404 {
		t.Errorf("status %d", got)
	}
	_, events := b.logged(ann, "GET", statusAPI+"audit", "")
	if strings.Count(events, `"action":"past corrected"`) != 3 || !strings.Contains(events, `"start"`) {
		t.Errorf("audit log: %d, %s", strings.Count(events, "past corrected"), events)
	}
	if _, page := b.ask("GET", "/ba-status/"); strings.Contains(page, ">ann") || strings.Contains(page, "by ann") {
		t.Error("the customers see who corrected the page")
	}
}

// The disk refuses: nobody must believe that the past changed.
func TestStatusHistoryDisk(t *testing.T) {
	server, storage := newFakeServer(t, "[]"), t.TempDir()
	writePast(t, storage, pastState{100, 1, 'o'})
	users := `accounts: {users: [{name: ann, password_hash: "` + hashed(t, "one") + `", role: editor}]}` + "\n"
	b := startProgram(t, status.Run, users+shopConfig(server, storage, ""))
	b.waitStates("operational: shop=operational")
	ann := b.statusLogin("ann", "one")
	if err := os.MkdirAll(filepath.Join(storage, "history.json.tmp", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := b.status(ann, "PUT", statusAPI+"corrections/shop", `{"state":"unavailable","from":"`+before(time.Hour)+`","until":"`+before(time.Minute)+`"}`); got != 503 {
		t.Errorf("status %d", got)
	}
	near(t, b.history()[0], 101, 0, 0, 0)
}

func TestStatusHistoryCluster(t *testing.T) {
	server := newFakeServer(t, "[]")
	c := newStatusCluster(t, 2, func(int) string {
		return `servers: [{name: main, url: "` + server.URL + `/prefix"}]` + "\n" + shopProduct + "page: {time_zone: " + noon() + "}\n"
	})
	for _, b := range c.boards {
		b.stop()
	}
	// Each one stopped for a while, and one saw a problem that the other missed.
	writePast(t, c.storages[0], pastState{1000, 1, 'o'}, pastState{500, 401, '-'})
	writePast(t, c.storages[1], pastState{1000, 1, 'o'}, pastState{600, 551, 'u'}, pastState{300, 201, '-'}, pastState{450, 401, '-'})
	for i := range c.boards {
		c.start(i)
	}
	c.connected()
	for _, b := range c.boards {
		b.waitStates("operational: shop=operational")
		waitForLong(t, "the same past", func() bool {
			p := b.history()[0]
			unknown := 0
			for _, d := range p.Days {
				unknown += d.Unknown
			}
			return unknown >= 50 && unknown <= 51
		})
		near(t, b.history()[0], 901, 0, 50, 50)
	}
	if one, two := *c.boards[0].history()[0].Percent, *c.boards[1].history()[0].Percent; one != two {
		t.Errorf("percents: %v and %v", one, two)
	}
}

func TestStatusHistoryOff(t *testing.T) {
	server, storage := newFakeServer(t, "[]"), filepath.Join(t.TempDir(), "none")
	b := startProgram(t, status.Run, shopConfig(server, storage, ", history_days: 0"))
	b.waitStates("operational: shop=operational")
	if response, _ := b.ask("GET", statusAPI+"history"); response.StatusCode != 404 {
		t.Errorf("status %d", response.StatusCode)
	}
	if _, page := b.ask("GET", "/ba-status/"); strings.Contains(page, "<data") || strings.Contains(page, `class="legend"`) {
		t.Errorf("page: %s", page)
	}
	if _, err := os.Stat(storage); err == nil {
		t.Error("there is a storage")
	}
}

// Before 0.16.0, such a configuration needed no storage: it must still start.
func TestStatusHistoryNoStorage(t *testing.T) {
	server, file := newFakeServer(t, "[]"), filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b := startProgram(t, status.Run, shopConfig(server, filepath.Join(file, "kept"), ", history_days: 7"))
	b.waitStates("operational: shop=operational")
	if !strings.Contains(b.logs.String(), "only in memory") || len(b.history()[0].Days) != 7 {
		t.Errorf("%d days, logs: %s", len(b.history()[0].Days), b.logs)
	}
}

func TestStatusHistoryDamaged(t *testing.T) {
	for _, days := range []string{`"20000":"1440x"`, `"20000":"1o"`, `"20000":"99999999999999999999o"`, `"20000":"1441o"`, `"20000":"1440o5"`, `"x":"1440o"`} {
		server, storage := newFakeServer(t, "[]"), t.TempDir()
		if err := os.WriteFile(filepath.Join(storage, "history.json"), []byte(`{"version":1,"data":{"products":{"shop":{"days":{`+days+`}}}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		b := startProgram(t, status.Run, shopConfig(server, storage, ""))
		b.waitStates("operational: shop=operational")
		if !strings.Contains(b.logs.String(), "it starts again") {
			t.Errorf("%s: logs: %s", days, b.logs)
		}
		b.stop()
	}
}

// The past that is on the disk comes back with the days, even without a restart.
func TestStatusHistoryBack(t *testing.T) {
	server, storage := newFakeServer(t, "[]"), t.TempDir()
	writePast(t, storage, pastState{120, 61, 'o'}, pastState{60, 1, 'u'})
	accounts := `accounts: {users: [{name: ann, password_hash: "` + hashed(t, "one") + `", role: editor}]}` + "\n"
	// The team knows that the product was only degraded.
	b := startProgram(t, status.Run, shopConfig(server, storage, ", history_days: 7")+accounts)
	b.waitStates("operational: shop=operational")
	ago := func(m int) string { return time.Now().Add(-time.Duration(m) * time.Minute).UTC().Format(time.RFC3339) }
	if got := b.status(b.statusLogin("ann", "one"), "PUT", statusAPI+"corrections/shop", `{"state":"degraded","from":"`+ago(60)+`","until":"`+ago(0)+`"}`); got != 200 {
		t.Fatalf("status %d", got)
	}
	b.stop()
	b = startProgram(t, status.Run, shopConfig(server, storage, ", history_days: 0")+accounts)
	b.waitStates("operational: shop=operational")
	b.configure(shopConfig(server, storage, ", history_days: 7") + accounts)
	b.reload()
	near(t, b.history()[0], 60, 60, 0, 0)
	b.stop()
	b = startProgram(t, status.Run, shopConfig(server, storage, ", history_days: 7")+accounts)
	near(t, b.history()[0], 60, 60, 0, 0)
}

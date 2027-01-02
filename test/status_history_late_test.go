package test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/status"
)

// pastFile is history.json.
type pastFile struct {
	Version int       `json:"version"`
	SavedAt time.Time `json:"savedAt"`
	Data    struct {
		Products map[string]struct {
			Since  int64            `json:"since"`
			Before int64            `json:"before,omitempty"`
			Days   map[int64]string `json:"days"`
			Broken bool             `json:"broken,omitempty"`
		} `json:"products"`
		Fixes map[string]map[string]any `json:"fixes"`
	} `json:"data"`
}

func readPast(t *testing.T, storage string) (p pastFile) {
	content, err := os.ReadFile(filepath.Join(storage, "history.json"))
	if err == nil {
		err = json.Unmarshal(content, &p)
	}
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// shiftPast moves everything by some days: a clock that is late sees the file like this.
func shiftPast(t *testing.T, storage string, days int64) {
	p := readPast(t, storage)
	for name, one := range p.Data.Products {
		moved := map[int64]string{}
		for d, text := range one.Days {
			moved[d+days] = text
		}
		one.Days, one.Since = moved, one.Since+days*1440
		if one.Before > 0 {
			one.Before += days * 1440
		}
		p.Data.Products[name] = one
	}
	fixes := map[string]map[string]any{}
	for _, f := range p.Data.Fixes {
		var changed time.Time
		for _, name := range []string{"from", "until", "changedAt"} {
			if text, ok := f[name].(string); ok {
				at, _ := time.Parse(time.RFC3339Nano, text)
				at = at.Add(time.Duration(days) * 24 * time.Hour)
				f[name] = at
				if name == "changedAt" {
					changed = at
				}
			}
		}
		fixes[fmt.Sprint(f["product"], " ", changed.UnixNano())] = f
	}
	p.Data.Fixes = fixes
	content, err := json.Marshal(p)
	if err == nil {
		err = os.WriteFile(filepath.Join(storage, "history.json"), content, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// The machine starts once with a clock 200 days late, which is then corrected.
func TestStatusHistoryLateFixes(t *testing.T) {
	const day = 1440
	show := func(late int64) (string, float64) {
		server, storage := newFakeServer(t, "[]"), t.TempDir()
		writePast(t, storage, pastState{10 * day, 1, 'o'})
		// The team said that it was unavailable from 3 to 2 days ago, with the button of the page.
		p := readPast(t, storage)
		now := time.Now().UTC()
		for at, state := range map[time.Time]string{now.Add(-72 * time.Hour): "unavailable", now.Add(-48 * time.Hour): ""} {
			p.Data.Fixes[fmt.Sprint("shop ", at.UnixNano())] = map[string]any{"product": "shop", "state": state, "from": at, "changedAt": at, "live": true}
		}
		content, _ := json.Marshal(p)
		if err := os.WriteFile(filepath.Join(storage, "history.json"), content, 0o600); err != nil {
			t.Fatal(err)
		}
		if late > 0 {
			shiftPast(t, storage, late)
			b := startProgram(t, status.Run, shopConfig(server, storage, ""))
			b.waitStates("operational: shop=operational")
			b.stop()
			shiftPast(t, storage, -late)
		}
		b := startProgram(t, status.Run, shopConfig(server, storage, ""))
		b.waitStates("operational: shop=operational")
		one := b.history()[0]
		counts := map[string]int{}
		for _, d := range one.Days {
			counts[d.State]++
		}
		b.stop()
		return fmt.Sprint(counts), *one.Percent
	}
	want, percent := show(0)
	got, after := show(200)
	if want != got || percent != after {
		t.Errorf("without the late clock: %s %v%%, after it: %s %v%%", want, percent, got, after)
	}
}

// Days without news between others are not a late start: nothing is lost, whatever the number of saves.
func TestStatusHistoryRealGaps(t *testing.T) {
	const day = 1440
	server, storage := newFakeServer(t, "[]"), t.TempDir()
	writePast(t, storage, pastState{30 * day, 30 * day, 'u'}, pastState{20 * day, 20 * day, 'u'}, pastState{10 * day, 10 * day, 'u'}, pastState{5, 5, 'u'})
	before := readPast(t, storage).Data.Products["shop"]
	for range 4 {
		b := startProgram(t, status.Run, shopConfig(server, storage, ""))
		b.waitStates("operational: shop=operational")
		b.stop()
		after := readPast(t, storage).Data.Products["shop"]
		if after.Since != before.Since {
			t.Errorf("the past starts at %d, want %d", after.Since, before.Since)
		}
		for number := range before.Days {
			if !strings.Contains(after.Days[number], "u") {
				t.Errorf("day %d is lost: %q", number, after.Days[number])
			}
		}
	}
}

package test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/display"
)

const planSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 80 50"/>`

func describeMap(m *display.MapView) string {
	if m == nil {
		return "none"
	}
	tell := func(c display.Count) string {
		text := fmt.Sprintf("%d %s", c.Alerts, c.Level)
		if c.Outdated {
			text += " outdated"
		}
		return strings.TrimSpace(text)
	}
	var all []string
	for _, p := range m.Places {
		all = append(all, fmt.Sprintf("%s@%g,%g=%s", p.Name, p.X, p.Y, tell(p.Count)))
	}
	return strings.Join(all, "; ") + "; elsewhere=" + tell(m.Elsewhere)
}

func TestDisplayMap(t *testing.T) {
	directory := brandFiles(t, map[string]string{"plan.svg": planSVG, "dark.png": rasterImage(t, "png")})
	path := func(name string) string { return filepath.Join(directory, name) }
	const at = "2026-01-01T10:00:00Z"
	server := newFakeServer(t, "["+fakeGroup("ops",
		fakeAlert(`{"alertname":"Low","level":"low","site":"paris"}`, at, free),
		fakeAlert(`{"alertname":"Down","level":"critical","site":"paris"}`, at, free),
		fakeAlert(`{"alertname":"Down","level":"critical","site":"lyon"}`, at, free),
		fakeAlert(`{"alertname":"Strange","site":"lille"}`, at, free),
		fakeAlert(`{"alertname":"Down","level":"critical","site":"nice"}`, at, free),
		fakeAlert(`{"alertname":"Muted","level":"critical","site":"brest"}`, at, oneSilence),
	)+"]")
	b := startProgram(t, display.Run, `servers: [{name: a, url: "`+server.URL+`/prefix"}]
screens:
  - {name: plain}
  - name: sites
    map:
      image: `+path("plan.svg")+`
      image_dark: `+path("dark.png")+`
      places: &places
        - {name: Paris, x: 50, y: 20.5, matchers: ['site="paris"']}
        - {name: North, x: 0, y: 100, matchers: ['site=~"paris|lille"']}
        - {name: Lille, x: 1, y: 1, matchers: ['site="lille"']}
        - {name: Brest, x: 2, y: 2, matchers: ['site="brest"']}
  - {name: serious, min_level: high, map: {image: `+path("plan.svg")+`, places: *places}}
`)
	waitFor(t, "the alerts", func() bool { return len(b.view("sites").Cards) > 0 })
	view := b.view("sites")
	if got := describeMap(view.Map); got != "Paris@50,20.5=2 critical; North@0,100=3 critical; Lille@1,1=1 none; Brest@2,2=0; elsewhere=2 critical" {
		t.Errorf("map: %s", got)
	}
	cards := map[string]string{}
	for _, c := range view.Cards {
		cards[c.Name] = strings.Join(c.Places, ",")
	}
	if fmt.Sprint(cards) != "map[Down:Paris,North Low:Paris,North Strange:North,Lille]" {
		t.Errorf("cards: %v", cards)
	}
	// The alerts that the screen hides are not on its map.
	if got := describeMap(b.view("serious").Map); got != "Paris@50,20.5=1 critical; North@0,100=1 critical; Lille@1,1=0; Brest@2,2=0; elsewhere=2 critical" {
		t.Errorf("min_level: %s", got)
	}
	if _, body := b.ask("GET", "/api/ba-display/v1/screens/plain"); strings.Contains(body, `"map"`) || strings.Contains(body, `"places"`) {
		t.Errorf("without a map: %s", body)
	}
	if _, body := b.ask("GET", "/api/ba-display/v1/screens/sites"); strings.Contains(body, directory) || strings.Contains(body, "=~") {
		t.Errorf("the page tells the configuration: %s", body)
	}
	name := regexp.MustCompile(`^map-[0-9a-f]{16}\.(svg|png)$`)
	for theme, class := range map[string]string{"light": "image/svg+xml", "dark": "image/png"} {
		file := view.Map.Pictures[theme]
		response, _ := b.ask("GET", "/ba-display/"+file)
		if !name.MatchString(file) || response.StatusCode != 200 || response.Header.Get("Content-Type") != class || !strings.Contains(response.Header.Get("Content-Security-Policy"), "sandbox") {
			t.Errorf("%s: %s, status %d, %v", theme, file, response.StatusCode, response.Header)
		}
	}
	if got := b.view("serious").Map.Pictures; got["dark"] != got["light"] {
		t.Errorf("one picture: %v", got)
	}
	server.Close()
	waitFor(t, "the outage", func() bool {
		return strings.HasPrefix(describeMap(b.view("sites").Map), "Paris@50,20.5=2 critical outdated;")
	})
}

// The numbers of the map have all the alerts, also those without any card.
func TestDisplayMapCrowd(t *testing.T) {
	directory := brandFiles(t, map[string]string{"plan.svg": planSVG})
	var alerts []string
	for i := range 1200 {
		alerts = append(alerts, fakeAlert(fmt.Sprintf(`{"alertname":"A%d","level":"high","site":"%d"}`, i, i%3), "2026-01-01T10:00:00Z", free))
	}
	server := newFakeServer(t, "["+fakeGroup("ops", alerts...)+"]")
	write := func(color string) string {
		return `servers: [{name: a, url: "` + server.URL + `/prefix"}]
screens: [{name: s, map: {image: ` + filepath.Join(directory, "plan.svg") + `, places: [{name: Zero, x: 1, y: 1, matchers: ['site="0"']}, {name: ` + color + `, x: 1, y: 1, matchers: ['site="1"']}]}}]
`
	}
	b := startProgram(t, display.Run, write("One"))
	waitFor(t, "the alerts", func() bool { return len(b.view("s").Cards) > 0 })
	v := b.view("s")
	if got := describeMap(v.Map); got != "Zero@1,1=400 high; One@1,1=400 high; elsewhere=400 high" || len(v.Cards) >= 1200 {
		t.Errorf("%d cards, %s", len(v.Cards), got)
	}
	before := v.Map.Pictures["light"]
	if err := os.WriteFile(filepath.Join(directory, "plan.svg"), []byte(planSVG+"<!-- new -->"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.configure(write("Uno"))
	b.reload()
	v = b.view("s")
	if after := v.Map.Pictures["light"]; after == before || v.Map.Places[1].Name != "Uno" {
		t.Errorf("after a reload: %s, %s", after, describeMap(v.Map))
	}
	if response, _ := b.ask("GET", "/ba-display/"+before); response.StatusCode != 404 {
		t.Errorf("the old picture: status %d", response.StatusCode)
	}
}

// The plan of a room is not more public than its screen.
func TestDisplayMapPassword(t *testing.T) {
	directory := brandFiles(t, map[string]string{"plan.svg": planSVG})
	b := startProgram(t, display.Run, `servers: [{name: a, url: "`+newFakeServer(t, "[]").URL+`/prefix"}]
screens: [{name: s, map: {image: `+filepath.Join(directory, "plan.svg")+`, places: [{name: A, x: 1, y: 1, matchers: ['a="b"']}]}}]
`, `, basic_auth_users: {bob: "`+hashed(t, "two")+`"}`)
	b.user, b.passwd = "bob", "two"
	file := "/ba-display/" + b.view("s").Map.Pictures["light"]
	for user, want := range map[string]int{"bob": 200, "": 401} {
		b.user = user
		if response, _ := b.ask("GET", file); response.StatusCode != want {
			t.Errorf("%q: status %d, want %d", user, response.StatusCode, want)
		}
	}
}

func TestDisplayMapCheck(t *testing.T) {
	large := planSVG + strings.Repeat(" ", 600<<10) // More than a logo can have.
	directory := brandFiles(t, map[string]string{
		"plan.svg": planSVG, "large.svg": large, "huge.svg": planSVG + strings.Repeat(" ", 5<<20), "text.svg": "hello", "percent.svg": `<svg xmlns="http://www.w3.org/2000/svg" width="100%" height="100%"/>`,
		"size.svg": `<svg xmlns="http://www.w3.org/2000/svg" width="80mm" height="50"/>`,
	})
	const place = "places: [{name: a, x: 1, y: 2, matchers: ['a=\"b\"']}]"
	many := strings.TrimSuffix(strings.Repeat("{x: 1}, ", 201), ", ")
	for content, want := range map[string]string{
		"{image: D/plan.svg, " + place + "}":                                             "",
		"{image: D/large.svg, " + place + "}":                                            "",
		"{image: D/size.svg, " + place + "}":                                             "",
		"{" + place + "}":                                                                "image is required",
		"{image_dark: D/plan.svg, " + place + "}":                                        "image is required",
		"{image: D/huge.svg, " + place + "}":                                             "is too large: 5120 KiB at most",
		"{image: D/text.svg, " + place + "}":                                             "is not an image",
		"{image: D/absent.svg, " + place + "}":                                           "no such file",
		"{image: D/percent.svg, " + place + "}":                                          "its element svg needs viewBox, or width and height",
		"{image: D/plan.svg}":                                                            "map must have at least one place",
		"{image: D/plan.svg, places: []}":                                                "map must have at least one place",
		"{image: D/plan.svg, places: [" + many + "]}":                                    "places must have 200 places at most",
		"{image: D/plan.svg, zoom: 2, " + place + "}":                                    `unknown field "zoom" in map`,
		"{image: D/plan.svg, places: [{x: 1, y: 2, matchers: ['a=\"b\"']}]}":             "name is required",
		"{image: D/plan.svg, places: [{name: a, y: 2, matchers: ['a=\"b\"']}]}":          "x is required: a percentage",
		"{image: D/plan.svg, places: [{name: a, x: 1, y: 101, matchers: ['a=\"b\"']}]}":  "y must be from 0 to 100",
		"{image: D/plan.svg, places: [{name: a, x: -1, y: 1, matchers: ['a=\"b\"']}]}":   "x must be from 0 to 100",
		"{image: D/plan.svg, places: [{name: a, x: .nan, y: 1, matchers: ['a=\"b\"']}]}": "x must be from 0 to 100",
		"{image: D/plan.svg, places: [{name: a, x: 1, y: 1}]}":                           "matchers is required",
		"{image: D/plan.svg, places: [{name: a, x: 1, y: 1, matchers: []}]}":             "matchers is required",
		"{image: D/plan.svg, places: [{name: a, x: 1, y: 1, matchers: ['a=~\"(\"']}]}":   "matcher",
		"{image: D/plan.svg, places: [{name: a, x: 1, y: 1, matchers: ['a=\"b\"']}, {name: a, x: 1, y: 1, matchers: ['a=\"b\"']}]}": `place "a" is defined twice`,
		"[]": "map",
	} {
		code, problems := checkDisplay(t, "screens: [{name: s, map: "+strings.ReplaceAll(content, "D/", directory+"/")+"}]\n")
		if (code == 0) != (want == "") || !strings.Contains(problems, want) {
			t.Errorf("%.120s: code %d, %q, want %q", content, code, problems, want)
		}
	}
	if code, problems := checkDisplay(t, "widgets: [{name: s, map: {}}]\n"); code == 0 || !strings.Contains(problems, `unknown field "map"`) {
		t.Errorf("a widget: code %d, %s", code, problems)
	}
}

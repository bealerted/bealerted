package test

import (
	"bytes"
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/brand"
	"github.com/bealerted/bealerted/internal/display"
)

func TestDisplayBrand(t *testing.T) {
	directory := brandFiles(t, map[string]string{"our logo.svg": svgLogo, "dark.png": rasterImage(t, "png"), "own.jpg": rasterImage(t, "jpg")})
	path := func(name string) string { return filepath.Join(directory, name) }
	b := startProgram(t, display.Run, `servers: [{name: a, url: "`+newFakeServer(t, "[]").URL+`/prefix"}]
brand:
  logo: `+path("our logo.svg")+`
  logo_dark: `+path("dark.png")+`
  light: {background: "#102030"}
  dark: {header: "#FFCC00"}
screens:
  - {name: hall}
  - {name: own, brand: {logo: "`+path("own.jpg")+`"}}
  - {name: none, brand: {}}
widgets: [{name: small}]
`)
	name := regexp.MustCompile(`^brand-[0-9a-f]{16}\.(svg|png|jpg)$`)
	looks := b.view("hall").Looks
	light, dark := looks["light"], looks["dark"]
	if len(looks) != 2 || !name.MatchString(light.Logo) || !strings.HasSuffix(light.Logo, ".svg") || !strings.HasSuffix(dark.Logo, ".png") {
		t.Fatalf("looks = %+v", looks)
	}
	// A dark background in the light theme needs the other colors of the dark one.
	if light.Theme != "dark" || light.Colors["--body"] != "#102030" || light.Colors["--text"] != "#e6ebe7" || light.Colors["--header"] != "" {
		t.Errorf("light = %+v", light)
	}
	if dark.Theme != "dark" || len(dark.Colors) != 2 || dark.Colors["--header"] != "#ffcc00" || dark.Colors["--on-header"] != "#000000" {
		t.Errorf("dark = %+v", dark)
	}
	// The one of a screen replaces all of it.
	own := b.view("own").Looks
	if own["light"].Logo != own["dark"].Logo || !strings.HasSuffix(own["dark"].Logo, ".jpg") || len(own["light"].Colors)+len(own["dark"].Colors) != 0 || own["light"].Theme != "light" {
		t.Errorf("own = %+v", own)
	}
	for _, address := range []string{"screens/none", "widgets/small"} {
		if _, body := b.ask("GET", "/api/ba-display/v1/"+address); strings.Contains(body, "looks") {
			t.Errorf("%s: %s", address, body)
		}
	}
	for file, class := range map[string]string{light.Logo: "image/svg+xml", dark.Logo: "image/png", own["dark"].Logo: "image/jpeg"} {
		response, body := b.ask("GET", "/ba-display/"+file)
		if response.StatusCode != 200 || response.Header.Get("Content-Type") != class || !strings.Contains(response.Header.Get("Content-Security-Policy"), "sandbox") || strings.HasSuffix(file, ".svg") != (body == svgLogo) {
			t.Errorf("%s: status %d, %v", file, response.StatusCode, response.Header)
		}
	}
	if response, _ := b.ask("GET", "/ba-display/brand-0000000000000000.svg"); response.StatusCode != 404 {
		t.Errorf("another file: status %d", response.StatusCode)
	}

	// Another content has another address: nobody loads the page of a screen again.
	if err := os.WriteFile(path("our logo.svg"), []byte("gone"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.reloadFails("our logo.svg is not an image")
	if got := b.view("hall").Looks["light"].Logo; got != light.Logo {
		t.Errorf("logo = %s", got)
	}
	if err := os.WriteFile(path("our logo.svg"), []byte(svgLogo+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.reload()
	waitFor(t, "the new logo", func() bool {
		got := b.view("hall").Looks["light"].Logo
		return got != light.Logo && strings.HasSuffix(got, ".svg")
	})
}

// The logo of the organization is not more public than its screens.
func TestDisplayBrandPassword(t *testing.T) {
	directory := brandFiles(t, map[string]string{"logo.svg": svgLogo})
	b := startProgram(t, display.Run, `servers: [{name: a, url: "`+newFakeServer(t, "[]").URL+`/prefix"}]
brand: {logo: `+filepath.Join(directory, "logo.svg")+"}\n", `, basic_auth_users: {bob: "`+hashed(t, "two")+`"}`)
	b.user, b.passwd = "bob", "two"
	file := b.view("main").Looks["dark"].Logo // The screen of a configuration without any.
	for _, c := range []struct {
		user string
		want int
	}{{"bob", 200}, {"", 401}} {
		b.user = c.user
		if response, _ := b.ask("GET", "/ba-display/"+file); response.StatusCode != c.want {
			t.Errorf("%q: status %d, want %d", c.user, response.StatusCode, c.want)
		}
	}
}

func checkDisplay(t *testing.T, more string) (code int, stderr string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "d.yml")
	if err := os.WriteFile(path, []byte("servers: [{name: a, url: 'http://localhost:1'}]\n"+more), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, problems bytes.Buffer
	code = display.Run(context.Background(), []string{"check", "--config", path}, "1", &out, &problems)
	return code, strings.ReplaceAll(problems.String(), path, "d.yml")
}

func TestDisplayBrandCheck(t *testing.T) {
	directory := brandFiles(t, map[string]string{"logo.svg": svgLogo, "text.svg": "hello"})
	for config, want := range map[string]string{
		"brand: {logo: " + directory + "/text.svg}\n":             "logo: " + directory + "/text.svg is not an image",
		"brand: {logo_dark: " + directory + "/logo.svg}\n":        "logo_dark needs logo",
		"brand: {light: {critical: '#fff'}}\n":                    `unknown field "critical" in light`,
		"brand: {accent: '#fff'}\n":                               `unknown field "accent" in brand`,
		"brand:\n  dark:\n    text: #fff\n":                       `d.yml:4:10: dark.text needs a color between quotes`,
		"screens: [{name: a, brand: {dark: {header: blue}}}]\n":   `screen "a": dark.header: invalid color "blue"`,
		"widgets: [{name: a, brand: {dark: {header: '#fff'}}}]\n": `unknown field "brand" in widget`,
	} {
		if code, problems := checkDisplay(t, config); code != 1 || !strings.Contains(problems, want) {
			t.Errorf("%s: code %d, %q, want %q", config, code, problems, want)
		}
	}
	for config, want := range map[string]string{
		"brand: {light: {header: '#0b3d91'}, dark: {background: '#0b1220', header: '#0b3d91'}}\n": "",
		"brand: {light: {background: '#000'}, dark: {background: '#fff'}}\n":                      "",
		"brand: {dark: {text: '#777'}}\n": "warning: d.yml:2:22: dark: the text #777777 is hard to read on the background #121815: the contrast is 4.0, and 4.5 or more is needed\n" +
			"warning: d.yml:2:22: dark: the text #777777 is hard to read on the cards #1b2420, with the color of their level: the contrast is 2.2, and 4.5 or more is needed\n" +
			"warning: d.yml:2:22: dark: the text #777777 is hard to read on the message of an outage #45211e: the contrast is 3.1, and 4.5 or more is needed\n",
		"brand: {dark: {block: '#d02f2f', text: '#fff'}}\n": "looks like the color of a level, which is then hard to see: critical",
		"brand: {light: {header: '#fbb315'}}\n":             "warning: d.yml:2:25: light: the header #fbb315 looks like the color of a level, which is then hard to see: high, medium\n",
	} {
		code, problems := checkDisplay(t, config)
		if code != 0 || want == "" && problems != "" || !strings.Contains(problems, want) {
			t.Errorf("%s: code %d, %q, want %q", config, code, problems, want)
		}
	}
}

// The colors of brand.go are those of the pages.
func TestDisplayBrandTheme(t *testing.T) {
	b := startProgram(t, display.Run, "servers: [{name: a, url: '"+newFakeServer(t, "[]").URL+"/prefix'}]\nbrand: {light: {text: '#18211d'}, dark: {text: '#e6ebe7'}}\n")
	_, css := b.ask("GET", "/ba-display/style.css")
	first, second, _ := strings.Cut(css, `:root[data-theme="dark"]`)
	first, _, _ = strings.Cut(first, "\n}")
	second, _, _ = strings.Cut(second, "\n}")
	looks := b.view("main").Looks
	for theme, usual := range map[string]map[string]string{"light": cssVariables(first), "dark": cssVariables(second)} {
		for _, name := range []string{"body", "block", "text"} {
			if got := looks[theme].Colors["--"+name]; got == "" || got != usual[name] {
				t.Errorf("%s: %s is %s, and %s in style.css", theme, name, got, usual[name])
			}
		}
	}
	source, err := os.ReadFile("../internal/display/brand.go")
	if err != nil {
		t.Fatal(err)
	}
	_, themes, _ := strings.Cut(string(source), "var themes")
	light, dark, _ := strings.Cut(themes, "true: {")
	merged := cssVariables(first)
	for i, part := range []string{light, dark} {
		if i == 1 {
			for name, value := range cssVariables(second) {
				merged[name] = value
			}
		}
		for _, name := range []string{"bad", "critical", "high", "medium", "low", "series-other"} {
			if !strings.Contains(part, merged[name]) {
				t.Errorf("theme %d: %s is %s in style.css, not in brand.go", i, name, merged[name])
			}
		}
	}
}

// Without a warning, everything can be read and told apart.
func TestDisplayBrandRandom(t *testing.T) {
	quiet := 0
	for range 400 {
		n := rand.Uint64() //nolint:gosec // Not a secret.
		color := func(shift int) brand.Color {
			return brand.Color{R: uint8(n >> shift), G: uint8(n >> (shift + 8)), B: uint8(n >> (shift + 16))}
		}
		background, text := color(0), color(24)
		code, problems := checkDisplay(t, `brand: {dark: {background: "`+background.String()+`", text: "`+text.String()+`"}}`+"\n")
		if low := brand.Contrast(background, text) < brand.TextContrast; code != 0 || low != strings.Contains(problems, "is hard to read on the background") {
			t.Fatalf("%s on %s: code %d, %s", text, background, code, problems)
		}
		if problems != "" {
			continue
		}
		quiet++
		for _, level := range []string{"#dc3c3d", "#f18a59", "#fbb315"} {
			if got := brand.Distance(background, brand.MustColor(level)); got < 20 {
				t.Errorf("%s is at %.1f of %s", background, got, level)
			}
		}
	}
	if quiet == 0 {
		t.Error("each color has a warning")
	}
}

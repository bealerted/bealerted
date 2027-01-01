package test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/brand"
	"github.com/bealerted/bealerted/internal/status"
)

const svgLogo = `<?xml version="1.0"?><!-- A logo --><svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 9 9"><style>.a{fill:red}</style><path class="a" d="M0 0h9v9z"/></svg>`

func rasterImage(t *testing.T, format string) string {
	t.Helper()
	picture := image.NewGray(image.Rect(0, 0, 2, 2))
	picture.Set(0, 0, color.White)
	var b bytes.Buffer
	err := png.Encode(&b, picture)
	if format == "jpg" {
		b.Reset()
		err = jpeg.Encode(&b, picture, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// brandFiles writes files and returns their directory.
func brandFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	directory := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return directory
}

func TestBrandColors(t *testing.T) {
	for text, want := range map[string]string{
		"#1a2B3c": "#1a2b3c", "#fff": "#ffffff", "#AbC": "#aabbcc",
		"": "", "#": "", "fff": "", "#ffff": "", "#1a2b3c4d": "", "red": "", "#ggg": "", "#+1+2+3": "", "#12345é": "", " #fff": "", "#fff;}": "",
	} {
		c, ok := brand.ParseColor(text)
		if ok != (want != "") || ok && c.String() != want {
			t.Errorf("%q: %s, %t", text, c, ok)
		}
	}
	// The values of other tools.
	for pair, want := range map[[2]string]float64{
		{"#000", "#fff"}: 21, {"#fff", "#fff"}: 1, {"#767676", "#fff"}: 4.54, {"#777", "#fff"}: 4.48, {"#ff0000", "#ffffff"}: 4.00, {"#0000ff", "#ffff00"}: 8.00,
	} {
		got := brand.Contrast(brand.MustColor(pair[0]), brand.MustColor(pair[1]))
		if other := brand.Contrast(brand.MustColor(pair[1]), brand.MustColor(pair[0])); got != other || got < want-0.01 || got > want+0.01 {
			t.Errorf("%v: %.3f and %.3f, want %.2f", pair, got, other, want)
		}
	}
	for range 2000 {
		n := rand.Uint32() //nolint:gosec // Not a secret.
		c := brand.Color{R: uint8(n), G: uint8(n >> 8), B: uint8(n >> 16)}
		if got := brand.Contrast(c, c.Over()); got < brand.TextContrast {
			t.Errorf("a text on %s has a contrast of %.2f", c, got)
		}
	}
}

func brandConfig(server *fakeServer, page string) string {
	return `servers: [{name: a, url: "` + server.URL + `/prefix"}]
products: [{name: shop, degraded: [{matchers: [a=b]}]}, {name: blog, degraded: [{matchers: [a=b]}]}]
` + page
}

func TestStatusBrand(t *testing.T) {
	directory := brandFiles(t, map[string]string{"our logo.svg": svgLogo, "dark.png": rasterImage(t, "png"), "wrong-name.png": rasterImage(t, "jpg")})
	path := func(name string) string { return filepath.Join(directory, name) }
	b := startProgram(t, status.Run, brandConfig(newFakeServer(t, "[]"), `page:
  products: [shop]
  brand:
    logo: `+path("our logo.svg")+`
    logo_dark: `+path("dark.png")+`
    icon: `+path("dark.png")+`
    light: {accent: "#0B3D91", header: "#ffcc00"}
    dark: {background: "#102030"}
pages:
  - {name: same, title: Same, products: [shop]}
  - {name: own, title: Own, products: [shop], brand: {logo: "`+path("wrong-name.png")+`"}}
  - {name: none, title: None, products: [shop], brand: {}}
`))
	get := func(address string, want int) (*http.Response, string) {
		t.Helper()
		response, body := b.ask("GET", "/ba-status/"+address)
		if response.StatusCode != want {
			t.Errorf("%s: status %d, want %d", address, response.StatusCode, want)
		}
		return response, body
	}
	// A page starts with the look of the root, and its own replaces all of it.
	for _, page := range []string{"", "same/"} {
		_, body := get(page, 200)
		for _, want := range []string{
			`<link rel="icon" href="brand-icon.png">`, `<link rel="stylesheet" href="brand.css">`, `<header class="band"><picture><source srcset="brand-logo-dark.png" media="(prefers-color-scheme: dark)"><img src="brand-logo.svg" alt=""></picture>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%q: no %s in %s", page, want, body)
			}
		}
		if strings.Contains(body, "our logo") || strings.Contains(body, directory) {
			t.Errorf("%q tells the path of a file", page)
		}
		for name, class := range map[string]string{"brand-logo.svg": "image/svg+xml", "brand-logo-dark.png": "image/png", "brand-icon.png": "image/png", "brand.css": "text/css; charset=utf-8"} {
			response, _ := get(page+name, 200)
			policy := response.Header.Get("Content-Security-Policy")
			if got := response.Header.Get("Content-Type"); got != class || response.Header.Get("X-Content-Type-Options") != "nosniff" || strings.HasPrefix(class, "image/") != strings.Contains(policy, "sandbox") {
				t.Errorf("%s: %s, %s", name, got, policy)
			}
			if again, _ := b.ask("GET", "/ba-status/"+page+name, "If-None-Match", response.Header.Get("ETag")); again.StatusCode != 304 {
				t.Errorf("%s: status %d for the same file", name, again.StatusCode)
			}
		}
	}
	if _, body := get("brand-logo.svg", 200); body != svgLogo {
		t.Errorf("logo = %s", body)
	}
	if _, body := get("own/", 200); !strings.Contains(body, `<header><picture><img src="brand-logo.jpg" alt="">`) || strings.Contains(body, "brand.css") || !strings.Contains(body, `href="logo.svg"`) {
		t.Errorf("own = %s", body)
	}
	get("own/brand-logo.jpg", 200)
	get("own/brand-logo.svg", 404)
	get("own/brand.css", 404)
	if _, body := get("none/", 200); strings.Contains(body, "brand") || strings.Contains(body, "<picture") {
		t.Errorf("none = %s", body)
	}
	get("none/brand.css", 404)
	get("brand", 404)
	// The page of the team is the one of a tool.
	if _, body := get("team", 200); strings.Contains(body, "brand.css") {
		t.Errorf("team = %s", body)
	}

	// A reload reads the files again. An error changes nothing.
	if err := os.WriteFile(path("our logo.svg"), []byte("gone"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.reloadFails("our logo.svg is not an image")
	get("brand-logo.svg", 200)
	if err := os.WriteFile(path("our logo.svg"), []byte(rasterImage(t, "png")), 0o600); err != nil {
		t.Fatal(err)
	}
	b.reload()
	waitFor(t, "the new logo", func() bool {
		response, _ := b.ask("GET", "/ba-status/brand-logo.png")
		return response.StatusCode == 200
	})
	get("brand-logo.svg", 404)
}

// A look must not tell which private pages exist.
func TestStatusBrandPrivate(t *testing.T) {
	directory := brandFiles(t, map[string]string{"logo.svg": svgLogo})
	server := newFakeServer(t, "[]")
	const page = "page: {products: [blog]}\npages: [{name: acme, title: Acme, products: [shop], public: false, brand: {logo: LOGO, light: {accent: '#0b3d91'}}}]\n"
	config := brandConfig(server, strings.Replace(page, "LOGO", filepath.Join(directory, "logo.svg"), 1))
	for name, b := range map[string]*board{
		"accounts": startProgram(t, status.Run, config+localAccounts(t)),
		"password": startProgram(t, status.Run, config, `, basic_auth_users: {bob: "`+hashed(t, "two")+`"}`),
	} {
		for _, file := range []string{"brand.css", "brand-logo.svg", "brand-logo.png", "brand-icon.png"} {
			response, body := b.ask("GET", "/ba-status/acme/"+file)
			other, otherBody := b.ask("GET", "/ba-status/other/"+file)
			if response.StatusCode != 401 || same(response, body) != same(other, otherBody) {
				t.Errorf("%s, %s: %s and %s", name, file, same(response, body), same(other, otherBody))
			}
		}
		b.user, b.passwd = "bob", "two"
		if response, _ := b.ask("GET", "/ba-status/acme/brand.css"); response.StatusCode != 200 {
			t.Errorf("%s: status %d", name, response.StatusCode)
		}
	}
}

var cssVariable = regexp.MustCompile(`--([a-z0-9-]+): ([^;]+);`)

func cssVariables(css string) map[string]string {
	all := map[string]string{}
	for _, m := range cssVariable.FindAllStringSubmatch(css, -1) {
		all[m[1]] = m[2]
	}
	return all
}

// checkStatus returns what check tells about a page.
func checkStatus(t *testing.T, page string) (code int, stdout, stderr string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.yml")
	config := "servers: [{name: a, url: 'http://localhost:1'}]\nproducts: [{name: shop, degraded: [{matchers: [a=b]}]}]\n" + page
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, problems bytes.Buffer
	code = status.Run(context.Background(), []string{"check", "--config", path}, "1", &out, &problems)
	return code, out.String(), strings.ReplaceAll(problems.String(), path, "s.yml")
}

func TestStatusBrandTheme(t *testing.T) {
	style := func(colors string) (light, dark map[string]string) {
		t.Helper()
		b := startProgram(t, status.Run, brandConfig(newFakeServer(t, "[]"), "page: {brand: {"+colors+"}}\n"))
		_, css := b.ask("GET", "/ba-status/brand.css")
		first, second, _ := strings.Cut(css, "@media (prefers-color-scheme: dark)")
		b.stop()
		return cssVariables(first), cssVariables(second)
	}
	// Without other colors, the program has the same ones as the page.
	usual := startProgram(t, status.Run, brandConfig(newFakeServer(t, "[]"), ""))
	_, css := usual.ask("GET", "/ba-status/status.css")
	usual.stop() // One program at a time receives the signals.
	first, second, _ := strings.Cut(css, "@media (prefers-color-scheme: dark)")
	second, _, _ = strings.Cut(second, "\n}")
	first, _, _ = strings.Cut(first, "\n}")
	light, dark := style(`light: {accent: "#0b3d91"}, dark: {accent: "#8ab4ff"}`)
	for theme, pair := range map[string][2]map[string]string{"light": {cssVariables(first), light}, "dark": {cssVariables(second), dark}} {
		if len(pair[0]) < 10 {
			t.Fatalf("%s: %v", theme, pair[0])
		}
		for name, value := range pair[0] {
			if !strings.HasPrefix(value, "var(") && pair[1][name] != value {
				t.Errorf("%s: %s is %s in status.css and %s in brand.css", theme, name, value, pair[1][name])
			}
		}
	}
	if light["accent"] != "#0b3d91" || light["link"] != "#0b3d91" || light["on-accent"] != "#ffffff" || dark["on-accent"] != "#000000" || light["header"] != "" {
		t.Errorf("light = %v, dark = %v", light, dark)
	}
	// A theme that is not in the configuration keeps its colors.
	if light, dark = style(`light: {header: "#ffcc00"}`); len(dark) > 0 || light["on-header"] != "#000000" || light["accent"] != light["text"] {
		t.Errorf("light = %v, dark = %v", light, dark)
	}
	// A dark site for everyone: what is not given follows.
	light, _ = style(`light: {background: "#102030"}`)
	if light["text"] != "#e6ebe7" || light["operational"] != dark["operational"] && light["operational"] != "#69c28d" || light["block"] == "#ffffff" {
		t.Errorf("light = %v", light)
	}
	for name, on := range map[string]string{"text": "block", "text-2": "block", "degraded": "block"} {
		if got := brand.Contrast(brand.MustColor(light[name]), brand.MustColor(light[on])); got < brand.TextContrast {
			t.Errorf("%s has a contrast of %.2f", name, got)
		}
	}
}

func TestStatusBrandCheck(t *testing.T) {
	directory := brandFiles(t, map[string]string{
		"logo.svg": svgLogo, "photo.jpg": rasterImage(t, "jpg"), "page.html": "<!DOCTYPE html><html><svg/></html>", "text.svg": "hello", "empty.svg": "",
		"bare.svg": `<svg viewBox="0 0 1 1"/>`, "large.png": rasterImage(t, "png") + strings.Repeat("x", 512<<10),
		"illustrator.svg": `<!DOCTYPE svg [<!ENTITY ns_svg "http://www.w3.org/2000/svg">]><svg xmlns="&ns_svg;"><g/></svg>`, "prefix.svg": `<s:svg xmlns:s="http://www.w3.org/2000/svg"/>`,
	})
	t.Chdir(directory)
	at := func(brand string) string {
		return "page: {brand: " + strings.ReplaceAll(brand, "DIR", directory) + "}\n"
	}
	for page, want := range map[string]string{
		at(`{logo: DIR/gone.svg}`):                          "logo: stat " + directory + "/gone.svg: no such file",
		at(`{logo: DIR}`):                                   directory + " is not a file",
		at(`{logo: DIR/page.html}`):                         "page.html is not an image that a page can show here, want svg, png, jpg, webp",
		at(`{logo: DIR/text.svg}`):                          "text.svg is not an image",
		at(`{logo: DIR/empty.svg}`):                         "empty.svg is not an image",
		at(`{logo: DIR/bare.svg}`):                          `bare.svg: browsers do not show this SVG: its element svg needs xmlns="http://www.w3.org/2000/svg"`,
		at(`{logo: DIR/large.png}`):                         "large.png is too large: 512 KiB at most",
		at(`{icon: DIR/photo.jpg}`):                         "photo.jpg is not an image that a page can show here, want svg, png\n",
		at(`{logo_dark: DIR/logo.svg}`):                     "logo_dark needs logo",
		at(`{light: {text: red}}`):                          `light.text: invalid color "red"`,
		at(`{dark: {accent: "#fff;} body{display:none"}}`):  "dark.accent: invalid color",
		at(`{light: {operational: "#fff"}}`):                `unknown field "operational" in light`,
		at(`{css: x}`):                                      `unknown field "css" in brand`,
		"page:\n  brand:\n    light:\n      header: #fff\n": `s.yml:6:14: light.header needs a color between quotes, such as "#1a2b3c": without them, YAML reads a comment`,
		"page: {brand: logo.svg}\n":                         "brand",
		"page: {brand: {logo: [a]}}\n":                      "logo",
		"page: {products: []}\npages: [{name: a, title: A, products: [shop], brand: {logo: gone.svg}}]\n": `page "a": logo: `,
	} {
		if code, stdout, problems := checkStatus(t, page); code != 1 || !strings.Contains(problems, want) || stdout != "" {
			t.Errorf("%s: code %d, %q, want %q", page, code, problems, want)
		}
	}

	// What is only hard to read remains valid.
	for page, want := range map[string]string{
		at(`{logo: DIR/logo.svg, logo_dark: DIR/photo.jpg}`): "",
		at(`{logo: DIR/illustrator.svg}`):                    "",
		at(`{logo: DIR/prefix.svg}`):                         "",
		at(`{light: {}, dark: }`):                            "",
		at(`{light: {accent: "#0b3d91", header: "#777"}, dark: {background: "#000", accent: "#8ab4ff"}}`): "",
		at(`{light: {background: "#000"}, dark: {background: "#fff"}}`):                                   "",
		at(`{light: {text: "#999"}}`): "warning: s.yml:3:30: light: the text #999999 is hard to read on the background #f7f8f6: the contrast is 2.6, and 4.5 or more is needed\n" +
			"warning: s.yml:3:30: light: the text #999999 is hard to read on the blocks #ffffff: the contrast is 2.8, and 4.5 or more is needed\n",
		at(`{light: {accent: "#777"}}`): "warning: s.yml:3:32: light: the accent #777777 is hard to see on the background #f7f8f6: the contrast is 4.2, and 4.5 or more is needed\n",
	} {
		code, stdout, problems := checkStatus(t, page)
		if code != 0 || problems != want || !strings.Contains(stdout, "valid, servers: 1") {
			t.Errorf("%s: code %d, %q, want %q", page, code, problems, want)
		}
	}
	// No state can be told apart on a gray of the middle.
	if _, _, problems := checkStatus(t, at(`{dark: {background: "#808080", block: "#808080"}}`)); !strings.Contains(problems, "dark: the colors of the states are hard to see on the blocks #808080 (operational, degraded, unavailable, unknown): the contrast is 1.") {
		t.Errorf("gray: %s", problems)
	}
	b := startProgram(t, status.Run, brandConfig(newFakeServer(t, "[]"), at(`{light: {text: "#999"}}`)))
	warnings := func() int {
		return strings.Count(b.logs.String(), `level=WARN msg="check the configuration" problem=`)
	}
	// They are written once the program listens.
	waitFor(t, "the warnings in the log", func() bool { return warnings() >= 2 })
	if warnings() != 2 {
		t.Errorf("logs: %s", b.logs)
	}
}

// Whatever the colors are, what the program chooses can be read, unless a warning tells it.
func TestStatusBrandRandom(t *testing.T) {
	for range 300 {
		n := rand.Uint64() //nolint:gosec // Not a secret.
		background, text := brand.Color{R: uint8(n), G: uint8(n >> 8), B: uint8(n >> 16)}, brand.Color{R: uint8(n >> 24), G: uint8(n >> 32), B: uint8(n >> 40)}
		code, _, problems := checkStatus(t, `page: {brand: {light: {background: "`+background.String()+`", text: "`+text.String()+`"}}}`+"\n")
		if low := brand.Contrast(background, text) < brand.TextContrast; code != 0 || low != strings.Contains(problems, "is hard to read on the background") {
			t.Fatalf("%s on %s, contrast %.2f: code %d, %s", text, background, brand.Contrast(background, text), code, problems)
		}
	}
}

// A CI shows the warnings, but does not fail for them.
func TestStatusBrandCheckAll(t *testing.T) {
	code, stdout, stderr := checkAll(t, map[string]string{
		"ba-status.yml": "servers: [{name: a, url: 'http://localhost:1'}]\nproducts: [{name: shop, degraded: [{matchers: [a=b]}]}]\npage: {brand: {dark: {accent: '#333'}}}\n",
	})
	if code != 0 || !strings.Contains(stderr, "ba-status.yml:3:31: warning: dark: the accent #333333 is hard to see on the background #121815") || !strings.Contains(stdout, "errors: 0, warnings: 2") {
		t.Errorf("code %d: %s%s", code, stdout, stderr)
	}
}

package test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/inventory"
)

// inDays returns a date such as 2026-12-27.
func inDays(days int) string { return time.Now().UTC().AddDate(0, 0, days).Format(time.DateOnly) }

// maintained is a release of endoflife.date. The ends are a date, true, false or an empty text, which
// is a missing one.
func maintained(name, start, end, extended string) string {
	fields := []string{fmt.Sprintf(`"name":%q`, name), `"isEoas":true`, `"eoasFrom":"2020-01-01"`}
	if start != "" {
		fields = append(fields, fmt.Sprintf(`"releaseDate":%q`, start))
	}
	add := func(is, from, value string) {
		switch value {
		case "":
			fields = append(fields, fmt.Sprintf(`%q:null,%q:null`, is, from))
		case "true", "false":
			fields = append(fields, fmt.Sprintf(`%q:%s,%q:null`, is, value, from))
		default: // The date decides, whatever the rest.
			fields = append(fields, fmt.Sprintf(`%q:false,%q:%q`, is, from, value))
		}
	}
	add("isEol", "eolFrom", end)
	add("isEoes", "eoesFrom", extended)
	return "{" + strings.Join(fields, ",") + "}"
}

func productOf(releases ...string) string {
	return `{"schema_version":"1.2.1","result":{"links":{"html":"https://endoflife.date/app"},"releases":[` + strings.Join(releases, ",") + `]}}`
}

// supportLine writes the maintenance of a service: "1.2 ending 2027-01-01".
func supportLine(s inventory.Status) string {
	var all []string
	for _, one := range s.Support {
		text := one.Version + " " + one.State
		if one.Release != "" {
			text += " " + one.Release
		}
		if !one.EndsAt.IsZero() {
			text += " " + one.EndsAt.Format(time.DateOnly)
		}
		if one.Reason != "" {
			text += ": " + one.Reason
		}
		all = append(all, text)
	}
	return strings.Join(all, ", ")
}

func (b *board) waitSupport(want map[string]string) {
	b.t.Helper()
	waitFor(b.t, "the maintenance", func() bool {
		for _, s := range b.inventory() {
			if s.RunningCheck.ReadAt.IsZero() || s.SupportCheck != nil && s.SupportCheck.ReadAt.IsZero() && s.SupportCheck.Error == "" {
				return false
			}
		}
		return true
	})
	all := b.inventory()
	for name, line := range want {
		if got := supportLine(all[name]); got != line {
			b.t.Errorf("%s: %q, want %q", name, got, line)
		}
	}
}

func TestInventorySupport(t *testing.T) {
	const page = "/api/v1/products/app"
	answers := map[string]string{
		page: productOf(
			maintained("strange", "", "false", ""), maintained("9", "", inDays(500), ""), maintained("8.4", "", inDays(400), ""), maintained("8", "", inDays(-400), ""),
			maintained("7", inDays(-1000), inDays(60), ""), maintained("6", inDays(-100), inDays(60), ""), maintained("5", "", inDays(0), ""), maintained("4", "", "false", ""),
			maintained("3", "", "true", ""), maintained("2", "", "", ""), maintained("1.0", "", inDays(1), inDays(900)),
			maintained("11", "", inDays(300), ""), maintained("11-lts", "", inDays(900), ""), maintained("12", "", inDays(300), "true"), maintained("12-lts", "", inDays(300), "true"),
			maintained("v24.04", "", inDays(700), ""),
		),
		"/api/v1/products/alias": "to /api/v1/products/app", "/api/v1/products/names": productOf(maintained("jammy", "", "false", "")),
		"/api/v1/products/page": "<html>", "/api/v1/products/down": "503", "/api/v1/products/day": productOf(maintained("1", "", "soon", "")),
	}
	config, want := "services:\n", map[string]string{}
	project := newProjects(t, answers)
	add := func(version, support, line string) {
		name := fmt.Sprintf("s%d", len(want))
		answers["/"+name], want[name] = version, line
		config += fmt.Sprintf("  - {name: %s, version: {url: %q}, support: {%s}}\n", name, project.URL+"/"+name, support)
	}
	for version, line := range map[string]string{
		"9.1.2":       "supported 9 " + inDays(500),
		"v8.4.9-1.el": "supported 8.4 " + inDays(400), // The longest name, not 8.
		"8.40.1":      "ended 8 " + inDays(-400),
		"7.1":         "ending 7 " + inDays(60),
		"6.1":         "supported 6 " + inDays(60), // It only lives 160 days.
		"5.0":         "ended 5 " + inDays(0),
		"4.0":         "undated 4",
		"3.0":         "ended 3",
		"2.0":         "unknown: no date for this version",
		"1.0.3":       "ending 1.0 " + inDays(1),
		"1":           "unknown: no date for this version", // It may be any 1.x.
		"10.1":        "unknown: no date for this version",
		"9.2-rc1":     "unknown: this version is not a final one",
		"hello":       "unknown: this is not a version",
		"11.4":        "unknown: the date depends on the variant: 11 or 11-lts",
		"12.4":        "supported 12 " + inDays(300),
		"24.04.3":     "supported v24.04 " + inDays(700),
	} {
		add(version, "product: app", version+" "+line)
	}
	add("1.0.3", "product: app, extended: true", "1.0.3 supported 1.0 "+inDays(900))
	add("12.4", "product: app, extended: true", "12.4 ended 12")
	add("7.1", "product: app, extended: true, warn_before: 30d", "7.1 supported 7 "+inDays(60)) // There is no extended support.
	add("9.1", "product: alias, warn_before: 600d", "9.1 ending 9 "+inDays(500))
	// The dates of the configuration come first, and need no server.
	add("9.1.2", "product: app, dates: {9.1: "+inDays(20)+"}", "9.1.2 ending 9.1 "+inDays(20))
	add("8.4.1", "product: app, dates: {9.1: "+inDays(20)+"}", "8.4.1 supported 8.4 "+inDays(400))
	add("1.10.3", "dates: {1.1: "+inDays(-5)+", 1.10: "+inDays(200)+"}", "1.10.3 supported 1.10 "+inDays(200))
	add("2.0", "dates: {1: "+inDays(200)+"}", "2.0 unknown: no date for this version")
	add("1.0", "product: down, dates: {1: "+inDays(200)+"}", "1.0 supported 1 "+inDays(200))
	failures := map[string]string{}
	for product, reason := range map[string]string{
		"nope": "endoflife.date does not know the product nope: the name may be wrong", "down": "HTTP status 503", "page": "the answer is not the one of endoflife.date",
		"names": "endoflife.date has no version with a number for this product", "day": "endoflife.date has an invalid date",
	} {
		add("1.0", "product: "+product, "1.0 unknown")
		failures[fmt.Sprintf("s%d", len(want)-1)] = reason
	}
	b := startProgram(t, inventory.Run, `endoflife: {url: "`+project.URL+`"}`+"\n"+config)
	b.waitSupport(want)
	all := b.inventory()
	for name, reason := range failures {
		if check := all[name].SupportCheck; check == nil || !strings.Contains(check.Error, reason) {
			t.Errorf("%s: %+v, want %s", name, check, reason)
		}
	}
	for name, s := range all {
		if strings.HasPrefix(supportLine(s), "1.10.3 ") && s.SupportCheck != nil {
			t.Errorf("%s has a check without any product", name)
		}
		if strings.HasPrefix(supportLine(s), "7.1 ending") && s.Support[0].Link != "https://endoflife.date/app" {
			t.Errorf("link: %+v", s.Support)
		}
	}
	// A product is asked once for all its services, without any version.
	if n := project.asked(page); n > 2 { // The other one is after a redirection.
		t.Errorf("asked %d times", n)
	}
	project.mu.Lock()
	defer project.mu.Unlock()
	for _, r := range project.requests {
		if strings.HasPrefix(r.URL.Path, "/api/") && (r.URL.RawQuery != "" || r.ContentLength > 0) {
			t.Errorf("request: %s", r.URL)
		}
	}
}

func TestInventorySupportAlerts(t *testing.T) {
	const page = "/api/v1/products/app"
	first := productOf(maintained("3", "", inDays(800), ""), maintained("2", "", inDays(10), ""), maintained("1", "", inDays(-10), ""))
	project := newProjects(t, map[string]string{"/app": "2.1", "/app/latest": "3.0", "/quiet": "1.1", page: first})
	server := newAlertServer(t)
	head := `servers: [{name: main, url: "` + server.URL + `"}]
endoflife: {url: "` + project.URL + `"}
`
	service := func(name, more string) string {
		return `  - {name: ` + name + `, version: {url: "` + project.URL + "/" + name + `"}, support: {product: app}` + more + "}\n"
	}
	latest := `, latest: {url: "` + project.URL + `/app/latest"}, alerts: {major: none}`
	b := startProgram(t, inventory.Run, head+"services:\n"+service("app", latest)+service("quiet", ", alerts: {support: none}"))
	waitFor(t, "the alert", func() bool { return server.firing() == "app medium" })
	waitFor(t, "the text", func() bool {
		one := server.get("app medium")
		return one.Annotations["description"] == "After its end, a version receives no correction, even for a vulnerability. The latest version is 3.0."
	})
	one := server.get("app medium")
	if one.Labels["alertname"] != "ServiceSupportEnding" || one.Annotations["summary"] != "app: 2.1 is maintained until "+inDays(10) || one.GeneratorURL != "https://endoflife.date/app" {
		t.Errorf("alert: %+v", one)
	}
	if s := b.inventory(); s["app"].Level != "medium" || s["quiet"].Level != "" {
		t.Errorf("levels: %+v", s)
	}
	b.waitMetric(`ba_inventory_support_ended{service="app",version="2.1"} 0`)
	b.waitMetric(`ba_inventory_support_ended{service="quiet",version="1.1"} 1`)
	b.waitMetric(`ba_inventory_check_up{check="support",service="app"} 1`)
	if end := `ba_inventory_support_end_timestamp_seconds{service="app",version="2.1"} `; !strings.Contains(b.metrics(), end) {
		t.Errorf("no %s", end)
	}

	still := func(what string) {
		t.Helper()
		time.Sleep(1200 * time.Millisecond)
		if got := server.firing(); got != "app medium" {
			t.Errorf("after %s: %q", what, got)
		}
	}
	// A failure, or a text that is not a version, ends nothing.
	project.set("/app", "oops")
	waitFor(t, "the unknown version", func() bool { return b.inventory()["app"].Support[0].State == inventory.Unknown })
	still("a strange answer")
	project.set("/app", "1.4") // It is the same alert, with another text.
	waitFor(t, "the end", func() bool {
		return server.get("app medium").Annotations["summary"] == "app: 1.4 is no longer maintained since "+inDays(-10)
	})
	// The release leaves the list: the version that runs is not better for it. The other address makes
	// it read again.
	project.set(page, productOf(maintained("2", "", inDays(10), "")))
	b.configure(strings.Replace(head, project.URL+`"`, project.URL+`/"`, 1) + "services:\n" + service("app", latest))
	b.reload()
	waitFor(t, "the next list", func() bool { return b.inventory()["app"].Support[0].State == inventory.Unknown })
	still("a release that is missing")
	// Nothing is known about the next version, but the previous one no longer runs.
	project.set("/app", "4.0")
	waitFor(t, "no alert", func() bool { return server.firing() == "" })
	if got := supportLine(b.inventory()["app"]); got != "4.0 unknown: no date for this version" {
		t.Errorf("support: %s", got)
	}
	if metrics := b.metrics(); strings.Contains(metrics, "ba_inventory_support_ended{") {
		t.Error("the metrics tell what is unknown")
	}
}

// The dates that were read remain during a failure and after a reload.
func TestInventorySupportFailure(t *testing.T) {
	const page = "/api/v1/products/app"
	project := newProjects(t, map[string]string{"/app": "2.1", page: productOf(maintained("2", "", inDays(800), ""))})
	config := func(path string) string {
		return `endoflife: {url: "` + project.URL + path + `"}` + "\n" + `services: [{name: app, version: {url: "` + project.URL + `/app"}, support: {product: app}}]` + "\n"
	}
	b := startProgram(t, inventory.Run, config(""))
	want := map[string]string{"app": "2.1 supported 2 " + inDays(800)}
	b.waitSupport(want)
	b.reload()
	b.waitSupport(want)
	if n := project.asked(page); n != 1 {
		t.Errorf("asked %d times", n)
	}
	project.set(page, "500")
	b.configure(config("/"))
	b.reload()
	waitFor(t, "the failure", func() bool { return b.inventory()["app"].SupportCheck.Error == "HTTP status 500 Internal Server Error" })
	b.waitSupport(want)
	b.waitMetric(`ba_inventory_check_up{check="support",service="app"} 0`)
}

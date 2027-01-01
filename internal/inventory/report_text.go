package inventory

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/watch"
)

// maxReportLines limits the services of each part: the channels cut a long text, and its end tells
// what is not known.
const maxReportLines = 20

// ReportMessage is what people receive.
type ReportMessage struct {
	Title string `json:"title"`
	Text  string `json:"text"`
}

// chapter is a part of the report, with a line for each service.
type chapter struct {
	name string
	// title is what the title of the report tells, after the number of services.
	title string
	lines []string
}

func (p *chapter) add(format string, values ...any) {
	p.lines = append(p.lines, watch.OneLine(fmt.Sprintf(format, values...)))
}

// writeReport writes the report, and returns the versions that it tells about. The title has all the
// numbers, as a channel may cut the text. The lock must be held.
func (i *inventory) writeReport(r *Report, now time.Time) (ReportMessage, map[string][]string) {
	location := r.Schedule.Location()
	date := func(at time.Time) string { return at.In(location).Format(time.DateOnly) }
	moment := func(at time.Time) string { return at.In(location).Format("2006-01-02 15:04") }
	entries := slices.Clone(i.entries)
	slices.SortStableFunc(entries, func(a, b *entry) int {
		return cmp.Compare(strings.ToLower(a.service.Title), strings.ToLower(b.service.Title))
	})
	updated := chapter{name: "Updated", title: "updated"}
	vulnerable := chapter{name: "With known vulnerabilities", title: "vulnerable"}
	late := chapter{name: "To update", title: "to update"}
	unsupported := chapter{name: "With a version whose maintenance ends", title: "at the end of the maintenance"}
	expiring := chapter{name: "With a certificate to renew", title: "with a certificate to renew"}
	untrusted := chapter{name: "With a certificate that is not trusted", title: "with a certificate that is not trusted"}
	unknown := chapter{name: "Not known", title: "not known"}
	fine, untracked := 0, 0
	sizes := map[string][]string{}
	for _, e := range entries {
		s := e.status()
		before, runs := i.report.state.Versions[s.Name], e.present()
		if len(before) > 0 && len(runs) > 0 && !slices.Equal(before, runs) {
			text := ""
			if was, ok := parse(before[len(before)-1]); ok {
				if is, ok := parse(runs[len(runs)-1]); ok && is.compare(was) < 0 {
					text = ", an older version"
				}
			}
			updated.add("%s: from %s to %s%s", s.Title, some(before), some(runs), text)
		}
		problem := false
		if len(s.Vulnerabilities) > 0 {
			problem = true
			versions, names, what, fixed := s.threat()
			text := ""
			if fixed != "" {
				text = ". Fixed in " + fixed
			}
			vulnerable.add("%s: %s has %s: %s%s", s.Title, some(versions), what, some(names), text)
		}
		if s.State == Update {
			problem = true
			text := map[string]string{"major": "major update", "minor": "minor update", "patch": "patch"}[s.Size]
			if !s.Latest.PublishedAt.IsZero() {
				text += " of " + date(s.Latest.PublishedAt)
			}
			one := chapter{}
			one.add("%s: %s runs, %s is the latest (%s)", s.Title, s.Running[0].Version, s.Latest.Version, text)
			sizes[s.Size] = append(sizes[s.Size], one.lines...)
		}
		if ending := s.outdated(); len(ending) > 0 {
			problem = true
			var texts []string
			for _, one := range ending {
				switch {
				case one.EndsAt.IsZero():
					texts = append(texts, one.Version+" is no longer maintained")
				case one.State == Ended:
					texts = append(texts, one.Version+" is no longer maintained since "+one.EndsAt.UTC().Format(time.DateOnly))
				default:
					texts = append(texts, one.Version+" is maintained until "+one.EndsAt.UTC().Format(time.DateOnly))
				}
			}
			unsupported.add("%s: %s", s.Title, strings.Join(texts, ", "))
		}
		if ending := s.ending(); len(ending) > 0 {
			problem = true
			var texts []string
			for _, one := range ending {
				verb := "expires"
				if one.State == Expired {
					verb = "expired"
				}
				texts = append(texts, one.Address+" "+verb+" on "+date(one.ExpiresAt))
			}
			expiring.add("%s: %s", s.Title, some(texts))
		}
		var distrust []string
		for _, one := range s.Certificates {
			if one.Problem != "" {
				distrust = append(distrust, one.Address+": "+one.Problem)
			}
		}
		if len(distrust) > 0 {
			problem = true
			untrusted.add("%s: %s", s.Title, some(distrust))
		}
		if reasons := s.unknowns(moment); len(reasons) > 0 {
			problem = true
			unknown.add("%s: %s", s.Title, strings.Join(reasons, "; "))
		}
		switch {
		case problem:
		case s.State == Untracked:
			untracked++
		default:
			fine++
		}
	}
	for _, size := range []string{"major", "minor", "patch"} { // What is late most is first.
		late.lines = append(late.lines, sizes[size]...)
	}

	var title []string
	text := []string{fmt.Sprintf("From %s to %s.", moment(i.report.state.From), moment(now))}
	for _, one := range []chapter{vulnerable, late, unsupported, expiring, untrusted, unknown, updated} {
		if n := len(one.lines); n > 0 {
			title = append(title, fmt.Sprintf("%d %s", n, one.title))
		}
	}
	if len(updated.lines) == 0 {
		text = append(text, "No version changed.")
	}
	for _, one := range []chapter{updated, vulnerable, late, unsupported, expiring, untrusted, unknown} {
		n := len(one.lines)
		if n == 0 {
			continue
		}
		lines := one.lines[:min(n, maxReportLines)]
		if more := n - len(lines); more > 0 {
			lines = append(slices.Clone(lines), fmt.Sprintf("and %d more", more))
		}
		text = append(text, fmt.Sprintf("%s (%d):\n- %s", one.name, n, strings.Join(lines, "\n- ")))
	}
	if fine > 0 {
		text = append(text, "Up to date, without any known problem: "+services(fine)+".")
	}
	if untracked > 0 {
		text = append(text, "Without any known problem, but nobody looks for the latest version: "+services(untracked)+".")
	}
	if len(title) == 0 {
		title = []string{"nothing to do"}
	}
	return ReportMessage{Title: "Services: " + strings.Join(title, ", "), Text: strings.Join(text, "\n\n")}, i.versionsNow()
}

func services(n int) string {
	if n == 1 {
		return "1 service"
	}
	return fmt.Sprintf("%d services", n)
}

// unknowns tells what the report does not know about a service, or only knows from before.
func (s *Status) unknowns(moment func(time.Time) string) []string {
	var all []string
	failed := func(what string, c *Check) bool {
		switch {
		case c == nil || c.done && c.Error == "":
			return false
		case !c.done && c.Error == "":
			all = append(all, what+" is not read yet")
		case c.ReadAt.IsZero():
			all = append(all, what+" was never read ("+c.Error+")")
		default:
			all = append(all, what+" is not read since "+moment(c.ReadAt)+" ("+c.Error+")")
		}
		return true
	}
	unread := failed("the version that runs", &s.RunningCheck)
	if len(s.Running) == 0 && !unread {
		all, unread = append(all, "no version runs"), true
	}
	if !failed("the latest version", s.LatestCheck) && s.State == Unknown && s.Reason != "" && !unread {
		all = append(all, s.Reason)
	}
	if !failed("the list of the vulnerabilities", s.VulnerabilitiesCheck) && s.VulnerabilitiesCheck != nil && s.Vulnerabilities == nil && !unread && s.State != Unknown {
		all = append(all, "a version cannot be compared with the known vulnerabilities")
	}
	if !failed("the end of the maintenance", s.SupportCheck) {
		for _, one := range s.Support {
			if one.State == Unknown {
				all = append(all, "until when "+one.Version+" is maintained: "+cmp.Or(one.Reason, "unknown"))
			}
		}
	}
	for _, one := range s.Certificates {
		check := one.Check
		failed("the certificate of "+one.Address, &check)
	}
	return all
}

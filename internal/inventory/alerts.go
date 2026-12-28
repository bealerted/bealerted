package inventory

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/watch"
)

// maxNames limits the instances and the vulnerabilities that an alert names.
const maxNames = 5

// update, vulnerability, certificate and support are the reasons of the alerts. The first one has the size as its level.
const (
	update        = "update"
	vulnerability = "vulnerability"
	certificate   = "certificate"
	support       = "support"
)

// level returns the most serious level of the alerts of a service, or an empty text.
func (s *Status) level(levels Levels) string {
	of := func(reason string, exists bool) int {
		if i := slices.Index(watch.Levels, levels[reason]); exists && i >= 0 {
			return i
		}
		return len(watch.Levels)
	}
	return append(slices.Clone(watch.Levels), "")[min(of(s.Size, s.State == Update), of(vulnerability, len(s.Vulnerabilities) > 0), of(certificate, len(s.ending()) > 0), of(support, len(s.outdated()) > 0))]
}

func labels(name, level string, service *Service, common map[string]string) map[string]string {
	labels := map[string]string{}
	maps.Copy(labels, common)
	maps.Copy(labels, service.Labels)
	maps.Copy(labels, map[string]string{"alertname": name, "service": service.Name, "level": level})
	return labels
}

// updateAlert returns the alert about an update, or nil if there is none. It is not known if one
// of the versions is not.
func (s *Status) updateAlert(service *Service, common map[string]string) (one *watch.Notice, known bool) {
	level := service.Levels[s.Size]
	if s.State != Update || level == "" {
		return nil, s.State != Unknown
	}
	oldest := s.Running[0]
	text := map[string]string{"major": "Major update.", "minor": "Minor update.", "patch": "Patch."}[s.Size]
	if !s.Latest.PublishedAt.IsZero() {
		text += " Published on " + s.Latest.PublishedAt.UTC().Format(time.DateOnly) + "."
	}
	if names := slices.Concat(oldest.Instances, oldest.Gone); len(names) > 0 {
		text += " Instances with " + oldest.Version + ": " + some(names) + "."
	}
	return &watch.Notice{Labels: labels("ServiceUpdateAvailable", level, service, common), Link: s.Latest.Link, Annotations: map[string]string{
		"summary": fmt.Sprintf("%s: %s can be updated to %s", s.Title, oldest.Version, s.Latest.Version), "description": text,
	}}, true
}

// vulnerabilityAlert is the same for the known vulnerabilities.
func (s *Status) vulnerabilityAlert(service *Service, common map[string]string) (one *watch.Notice, known bool) {
	level, all := service.Levels[vulnerability], s.Vulnerabilities
	if len(all) == 0 || level == "" {
		return nil, all != nil || service.Vulnerabilities == nil || level == ""
	}
	versions, names, what, fixed := s.threat()
	text := all[0].ID
	if all[0].Summary != "" {
		text += ": " + all[0].Summary
	}
	if len(names) > 1 {
		text += " Also " + some(names[1:]) + "."
	}
	if fixed != "" {
		text += " Fixed in " + fixed + "."
	}
	return &watch.Notice{Labels: labels("ServiceVulnerable", level, service, common), Link: all[0].Link, Annotations: map[string]string{
		"summary": fmt.Sprintf("%s: %s has %s", s.Title, some(versions), what), "description": text,
	}}, true
}

// threat sums up the known vulnerabilities, of which there is at least one: the versions that have
// them, their names, how many they are, and the first version without any, which may be empty.
func (s *Status) threat() (versions, names []string, what, fixed string) {
	all := s.Vulnerabilities
	var ends []string
	for _, v := range all {
		for _, version := range v.Versions {
			if !slices.Contains(versions, version) {
				versions = append(versions, version)
			}
		}
		names, ends = append(names, v.ID), append(ends, v.Fixed)
	}
	what = "a known vulnerability"
	if len(all) > 1 {
		what = fmt.Sprintf("%d known vulnerabilities", len(all))
	}
	if all[0].Severity != "" {
		what += ", " + all[0].Severity
		if len(all) > 1 {
			what += " at most"
		}
	}
	return versions, names, what, last(ends)
}

// some writes the first names of a list.
func some(names []string) string {
	text := strings.Join(names[:min(len(names), maxNames)], ", ")
	if more := len(names) - maxNames; more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return text
}

// findings returns the possible alerts.
func (i *inventory) findings() map[string]watch.Finding {
	i.mu.Lock()
	defer i.mu.Unlock()
	all := map[string]watch.Finding{}
	for _, e := range i.entries {
		status := e.status()
		for reason, find := range map[string]func(*Service, map[string]string) (*watch.Notice, bool){
			update: status.updateAlert, vulnerability: status.vulnerabilityAlert, certificate: status.certificateAlert,
			support: func(_ *Service, common map[string]string) (*watch.Notice, bool) {
				return e.supportAlert(&status, common)
			},
		} {
			var one watch.Finding
			one.Notice, one.Known = find(&e.service, i.config.Labels)
			all[reason+" "+e.service.Name] = one
		}
	}
	return all
}

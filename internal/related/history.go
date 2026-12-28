package related

import (
	"slices"
	"time"

	"github.com/prometheus/common/model"
)

// History is what the past says: how common each label is, and when each alert started.
type History struct {
	series int
	counts map[key]int
	starts map[model.Fingerprint][]time.Time
}

// Reader keeps what History needs of each alert that is over.
type Reader struct {
	labels map[model.Fingerprint]model.LabelSet
	starts map[model.Fingerprint][]time.Time
	names  names
}

// Add reads an alert, in any order. It began before its start if its rule has a "for".
func (r *Reader) Add(labels model.LabelSet, began time.Time) {
	if r.labels == nil {
		r.labels, r.starts = map[model.Fingerprint]model.LabelSet{}, map[model.Fingerprint][]time.Time{}
	}
	id := labels.Fingerprint()
	if _, known := r.labels[id]; !known {
		r.labels[id] = labels
		r.names.add(labels)
	}
	r.starts[id] = append(r.starts[id], began)
}

// History returns what the alerts say. Those with the same labels count once: one that starts again
// and again does not make its labels common.
func (r *Reader) History() *History {
	h := &History{series: len(r.labels), counts: map[key]int{}, starts: map[model.Fingerprint][]time.Time{}}
	r.names.link()
	for id, labels := range r.labels {
		seen := map[key]bool{}
		r.names.keys(labels, func(k key, _ model.LabelName) {
			if !seen[k] {
				seen[k] = true
				h.counts[k]++
			}
		})
		// Several starts in a row are one problem.
		all := r.starts[id]
		slices.SortFunc(all, time.Time.Compare)
		kept := all[:0]
		var last time.Time
		for _, t := range all {
			if len(kept) == 0 || t.Sub(last) > Together {
				kept = append(kept, t)
			}
			last = t
		}
		if len(kept) >= often {
			h.starts[id] = slices.Clone(kept)
		}
	}
	return h
}

func (h *History) total() int {
	if h == nil {
		return 0
	}
	return h.series
}

func (h *History) count(k key) int {
	if h == nil {
		return 0
	}
	return h.counts[k]
}

// before returns the starts of an alert before a time.
func (h *History) before(id model.Fingerprint, t time.Time) []time.Time {
	list := h.starts[id]
	n, _ := slices.BinarySearchFunc(list, t, time.Time.Compare)
	return list[:n]
}

// together counts the starts of a list that have one of the other list next to them.
func together(a, b []time.Time) (n int) {
	j := 0
	for _, t := range a {
		for j < len(b) && t.Sub(b[j]) > Together {
			j++
		}
		if j < len(b) && b[j].Sub(t) <= Together {
			n++
			j++ // Each one counts once.
		}
	}
	return n
}

package status

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type descriptions struct{ incidentsUp, subscriptions, messages, position, peer, availability, measure *prometheus.Desc }

func newDescriptions(prefix string) descriptions {
	describe := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc(prefix+name, help, labels, nil)
	}
	return descriptions{
		describe("incidents_up", "Whether ba-incident answered to the last request."),
		describe("subscriptions", "Customers who wait to know that a product works again.", "product"),
		describe("subscription_messages_total", "Messages to the customers, by result. One that failed is sent again later, one that is unknown may have arrived.", "result"),
		describe("cluster_position", "Rank of this instance to tell the subscribers, from 0."),
		describe("cluster_peer_up", "Whether the instance of the cluster answers.", "peer"),
		describe("availability_ratio", "Part of the known time of the last days when the product was not unavailable, from 0 to 1.", "product"),
		describe("measure_up", "Whether the page has the number of a measure. The log tells why it does not.", "product", "measure"),
	}
}

// metrics adds those of ba-incident and of the subscriptions to the metrics of the servers.
type metrics struct {
	prometheus.Collector
	status *status
	descriptions
}

// Describe implements prometheus.Collector.
func (m metrics) Describe(descs chan<- *prometheus.Desc) {
	m.Collector.Describe(descs)
	descs <- m.incidentsUp
	descs <- m.subscriptions
	descs <- m.messages
	descs <- m.position
	descs <- m.peer
	descs <- m.availability
	descs <- m.measure
}

// Collect implements prometheus.Collector.
func (m metrics) Collect(values chan<- prometheus.Metric) {
	m.Collector.Collect(values)
	s := m.status
	if s.cluster != nil {
		status := s.cluster.Status()
		values <- prometheus.MustNewConstMetric(m.position, prometheus.GaugeValue, float64(status.Position))
		for _, peer := range status.Peers {
			up := 0.0
			if peer.Running {
				up = 1
			}
			values <- prometheus.MustNewConstMetric(m.peer, prometheus.GaugeValue, up, peer.Address)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, percent := range s.percents {
		values <- prometheus.MustNewConstMetric(m.availability, prometheus.GaugeValue, percent/100, name)
	}
	numbers := s.numbers.Current(time.Now())
	for _, p := range s.current.Products {
		for _, one := range p.Measures {
			up := 0.0
			if numbers[one.Name].Number != nil {
				up = 1
			}
			values <- prometheus.MustNewConstMetric(m.measure, prometheus.GaugeValue, up, p.Name, one.Title)
		}
	}
	if s.current.Incidents != nil {
		up := 0.0
		if s.published != nil && s.silentSince.IsZero() {
			up = 1
		}
		values <- prometheus.MustNewConstMetric(m.incidentsUp, prometheus.GaugeValue, up)
	}
	if s.current.Subscriptions != nil {
		for _, p := range s.current.Products {
			if p.Internal {
				continue
			}
			count := 0
			for _, page := range s.current.all() {
				count += s.subscriptions.count(page.waitsFor(p.Name))
			}
			values <- prometheus.MustNewConstMetric(m.subscriptions, prometheus.GaugeValue, float64(count), p.Name)
		}
		values <- prometheus.MustNewConstMetric(m.messages, prometheus.CounterValue, float64(s.told), "sent")
		values <- prometheus.MustNewConstMetric(m.messages, prometheus.CounterValue, float64(s.failed), "failed")
		values <- prometheus.MustNewConstMetric(m.messages, prometheus.CounterValue, float64(s.unknown), "unknown")
	}
}

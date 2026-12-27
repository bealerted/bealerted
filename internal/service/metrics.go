package service

import (
	"net/http"
	"runtime"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/bealerted/bealerted/internal/channels"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/delivery"
	"github.com/bealerted/bealerted/internal/discovery"
	"github.com/bealerted/bealerted/internal/evaluation"
)

func (s *Service) metrics() http.Handler {
	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collector{s},
	)
	return promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
}

func desc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("bealerted_"+name, help, labels, nil)
}

var (
	buildInfo     = desc("build_info", "Version of bealerted.", "version", "goversion")
	reloadSuccess = desc("config_last_reload_successful", "Whether the last load of the configuration succeeded.")
	reloadTime    = desc("config_last_reload_success_timestamp_seconds", "When the current configuration was loaded.")

	groupInterval    = desc("group_interval_seconds", "Interval of the group.", "file", "group")
	groupEvaluations = desc("group_evaluations_total", "Evaluations of the group.", "file", "group")
	groupMissed      = desc("group_evaluations_missed_total", "Evaluations skipped because the group takes longer than its interval.", "file", "group")
	groupDuration    = desc("group_last_duration_seconds", "Duration of the last evaluation of the group.", "file", "group")
	groupLast        = desc("group_last_evaluation_timestamp_seconds", "Start of the last evaluation of the group. Zero before the first one.", "file", "group")

	ruleEvaluations = desc("rule_evaluations_total", "Evaluations of the rule, failures included.", "file", "group", "rule")
	ruleFailures    = desc("rule_evaluation_failures_total", "Evaluations of the rule that failed.", "file", "group", "rule")
	ruleSamples     = desc("rule_last_evaluation_samples", "Series given by the last evaluation of the rule.", "file", "group", "rule")
	ruleAlerts      = desc("alerts", "Current alerts of the rule.", "file", "group", "rule", "state")
	ruleMissing     = desc("rule_missing_data", "Whether the rule no longer finds data that it had, so it cannot do anything.", "file", "group", "rule")

	sourceUp       = desc("datasource_up", "Whether the last check of the data source succeeded.", "datasource")
	sourceDuration = desc("datasource_check_duration_seconds", "Duration of the last check of the data source.", "datasource")
	sourceQueries  = desc("datasource_queries_total", "Queries of the rules to the data source, failures included.", "datasource")
	sourceFailures = desc("datasource_query_failures_total", "Queries of the rules to the data source that failed.", "datasource")
	sourcePartial  = desc("datasource_partial_results_total", "Queries of the rules with a partial result.", "datasource")

	discoveryServers  = desc("discovery_servers", "Servers found by the discovery of a data source or of Alertmanagers.", "kind", "name")
	discoveryFailures = desc("discovery_failures_total", "Requests of the discovery that failed. The servers already found are kept.", "kind", "name")

	kubernetesObjects  = desc("kubernetes_rules_objects", "PrometheusRule objects of Kubernetes. The last valid rules of an invalid one are still evaluated.", "name", "state")
	kubernetesUp       = desc("kubernetes_rules_up", "Whether the API of Kubernetes gives the rules. The rules already known are kept.", "name")
	kubernetesFailures = desc("kubernetes_rules_failures_total", "Requests to the API of Kubernetes that failed.", "name")

	activeAlerts    = desc("active_alerts", "Alerts of the rules and of other servers that are not resolved, if the configuration has a route.")
	alertGroups     = desc("alert_groups", "Groups of alerts of all the routes.")
	unstableAlerts  = desc("unstable_alerts", "Alerts that start too often: their starts and ends are not notified until they are stable.")
	receivedAlerts  = desc("received_alerts_total", "Alerts received by the API, invalid ones included.", "status")
	receivedInvalid = desc("received_alerts_invalid_total", "Invalid alerts received by the API.")

	silences = desc("silences", "Silences by state, those that expired in the last 5 days included.", "state")

	storageSuccess = desc("storage_last_save_successful", "Whether the last save of the file succeeded.", "file")
	storageTime    = desc("storage_last_save_success_timestamp_seconds", "When the file was saved for the last time. Zero if it was not since the start.", "file")

	clusterPeer     = desc("cluster_peer_up", "Whether the instance of the cluster answers.", "peer")
	clusterPosition = desc("cluster_position", "Rank of this instance to notify, from 0.")

	receiverSent    = desc("receiver_notifications_total", "Notifications sent by the channel of a receiver.", "receiver", "channel")
	receiverFailed  = desc("receiver_notifications_failed_total", "Notifications that failed, after all the attempts. They are due again at the next group interval.", "receiver", "channel")
	receiverError   = desc("receiver_in_error", "Whether the last attempt to send a notification failed.", "receiver", "channel")
	receiverRecent  = desc("receiver_recent_notifications", "Notifications of the time of --notifier-retention, even before a restart. The result is sent or failed.", "receiver", "channel", "result")
	receiverSuccess = desc("receiver_last_success_timestamp_seconds", "When the last notification was sent.", "receiver", "channel")
	receiverFailure = desc("receiver_last_failure_timestamp_seconds", "When the last failure of a notification happened, as far as it is kept.", "receiver", "channel")
	limitReached    = desc("receiver_limit_reached", "Whether the channel sent as many messages as its limit: a summary replaces the next ones.", "receiver", "channel")
	limitWaiting    = desc("receiver_limit_waiting_messages", "Messages that the next summary will replace.", "receiver", "channel")
	digestLast      = desc("digest_last_run_timestamp_seconds", "When the digest was last due. Zero before the first one.", "digest")
	digestSuccess   = desc("digest_last_run_successful", "Whether all the channels received the last digest, or there was nothing to send.", "digest")

	receiverFailures = desc("receiver_failed_requests_total", "Attempts to send a notification that failed.", "receiver", "channel")

	alertDelivery  = newDeliveryDescs("notifications", "alerts", "alertmanager")
	sampleDelivery = newDeliveryDescs("remote_write", "samples", "remote_write")
)

type deliveryDescs struct{ sent, refused, dropped, failures, pending *prometheus.Desc }

func newDeliveryDescs(prefix, what, label string) deliveryDescs {
	return deliveryDescs{
		sent:     desc(prefix+"_sent_total", "Number of "+what+" accepted by the server.", label),
		refused:  desc(prefix+"_refused_total", "Number of "+what+" refused by the server.", label),
		dropped:  desc(prefix+"_dropped_total", "Number of "+what+" lost because they waited too long.", label),
		failures: desc(prefix+"_failed_requests_total", "Requests that failed and are tried again.", label),
		pending:  desc(prefix+"_pending", "Number of "+what+" that wait to be sent.", label),
	}
}

type collector struct{ service *Service }

// Describe implements prometheus.Collector.
func (c collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		buildInfo, reloadSuccess, reloadTime,
		groupInterval, groupEvaluations, groupMissed, groupDuration, groupLast,
		ruleEvaluations, ruleFailures, ruleSamples, ruleAlerts, ruleMissing,
		sourceUp, sourceDuration, sourceQueries, sourceFailures, sourcePartial, discoveryServers, discoveryFailures,
		kubernetesObjects, kubernetesUp, kubernetesFailures,
		activeAlerts, alertGroups, unstableAlerts, receivedAlerts, receivedInvalid, silences, storageSuccess, storageTime, clusterPeer, clusterPosition,
		receiverSent, receiverFailed, receiverFailures, receiverError, receiverRecent, receiverSuccess, receiverFailure, limitReached, limitWaiting, digestLast, digestSuccess,
	} {
		ch <- d
	}
	for _, d := range []deliveryDescs{alertDelivery, sampleDelivery} {
		for _, one := range []*prometheus.Desc{d.sent, d.refused, d.dropped, d.failures, d.pending} {
			ch <- one
		}
	}
}

// Collect implements prometheus.Collector.
func (c collector) Collect(ch chan<- prometheus.Metric) {
	send := func(d *prometheus.Desc, kind prometheus.ValueType, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, kind, value, labels...)
	}
	const gauge, counter = prometheus.GaugeValue, prometheus.CounterValue

	send(buildInfo, gauge, 1, c.service.options.Version, runtime.Version())
	c.service.mu.Lock()
	failed, at, set := c.service.reloadFailed, c.service.reloadedAt, c.service.channels
	c.service.mu.Unlock()
	success := 1.0
	if failed {
		success = 0
	}
	send(reloadSuccess, gauge, success)
	send(reloadTime, gauge, float64(at.Unix()))

	for _, file := range c.service.persistence.status() {
		saved, at := 1.0, 0.0
		if file.failed {
			saved = 0
		}
		if !file.savedAt.IsZero() {
			at = float64(file.savedAt.Unix())
		}
		send(storageSuccess, gauge, saved, file.name)
		send(storageTime, gauge, at, file.name)
	}

	status := c.service.status()
	for _, one := range c.service.kubernetesSet().Status() {
		up := 1.0
		if one.LastError != "" {
			up = 0
		}
		send(kubernetesUp, gauge, up, one.Name)
		send(kubernetesFailures, counter, float64(one.Failures), one.Name)
		send(kubernetesObjects, gauge, float64(one.Objects-len(one.Invalid)), one.Name, "valid")
		send(kubernetesObjects, gauge, float64(len(one.Invalid)), one.Name, "invalid")
	}
	found := func(kind, name string, d discovery.Status) {
		send(discoveryServers, gauge, float64(d.Targets), kind, name)
		send(discoveryFailures, counter, float64(d.Failures), kind, name)
	}
	for name, d := range status.Discoveries {
		found("alertmanager", name, d)
	}
	for _, source := range status.Sources {
		if source.Discovery != nil {
			found("datasource", source.Name, *source.Discovery)
		}
		if !source.CheckedAt.IsZero() {
			up := 0.0
			if source.Up() {
				up = 1
			}
			send(sourceUp, gauge, up, source.Name)
			send(sourceDuration, gauge, source.CheckDuration.Seconds(), source.Name)
		}
		send(sourceQueries, counter, float64(source.Queries), source.Name)
		send(sourceFailures, counter, float64(source.Failures), source.Name)
		send(sourcePartial, counter, float64(source.Partial), source.Name)
	}
	for _, group := range status.Groups {
		id := []string{group.File, group.Config.Name}
		send(groupInterval, gauge, group.Interval.Seconds(), id...)
		send(groupEvaluations, counter, float64(group.Evaluations), id...)
		send(groupMissed, counter, float64(group.Missed), id...)
		send(groupDuration, gauge, group.Duration.Seconds(), id...)
		last := 0.0
		if !group.LastEvaluation.IsZero() {
			last = float64(group.LastEvaluation.UnixMilli()) / 1000
		}
		send(groupLast, gauge, last, id...)
		for name, total := range sumByName(group.Rules) {
			id := append(id[:2:2], name)
			send(ruleEvaluations, counter, total.evaluations, id...)
			send(ruleFailures, counter, total.failures, id...)
			send(ruleSamples, gauge, total.samples, id...)
			if total.checked {
				send(ruleMissing, gauge, total.missing, id...)
			}
			if total.alerting {
				send(ruleAlerts, gauge, total.pending, append(id[:3:3], "pending")...)
				send(ruleAlerts, gauge, total.firing, append(id[:3:3], "firing")...)
			}
		}
	}
	deliveries := func(d deliveryDescs, servers []delivery.Status) {
		for _, s := range servers {
			send(d.sent, counter, float64(s.Sent), s.Name)
			send(d.refused, counter, float64(s.Refused), s.Name)
			send(d.dropped, counter, float64(s.Dropped), s.Name)
			send(d.failures, counter, float64(s.Failures), s.Name)
			send(d.pending, gauge, float64(s.Pending), s.Name)
		}
	}
	if c.service.dispatcher != nil {
		received := &c.service.received
		send(activeAlerts, gauge, float64(len(c.service.store.Active())))
		send(alertGroups, gauge, float64(c.service.dispatcher.Count()))
		for _, l := range c.service.dispatcher.Limits() {
			reached := 0.0
			if l.Reached() {
				reached = 1
			}
			send(limitReached, gauge, reached, l.Receiver, l.Channel)
			send(limitWaiting, gauge, float64(l.Waiting), l.Receiver, l.Channel)
		}
		if c.service.enabled(config.UnstableAlerts) {
			list, _ := c.service.unstable.List()
			send(unstableAlerts, gauge, float64(len(list)))
		}
		send(receivedAlerts, counter, float64(received.firing.Load()), "firing")
		send(receivedAlerts, counter, float64(received.resolved.Load()), "resolved")
		send(receivedInvalid, counter, float64(received.invalid.Load()))
		for state, count := range c.service.silences.Count(time.Now()) {
			send(silences, gauge, float64(count), string(state))
		}
		if c.service.cluster != nil {
			status := c.service.cluster.Status()
			send(clusterPosition, gauge, float64(status.Position))
			for _, peer := range status.Peers {
				up := 0.0
				if peer.Running {
					up = 1
				}
				send(clusterPeer, gauge, up, peer.Address)
			}
		}
		for _, status := range set.Status() {
			send(receiverSent, counter, float64(status.Sent), status.Receiver, status.Channel)
			send(receiverFailed, counter, float64(status.Failed), status.Receiver, status.Channel)
			send(receiverFailures, counter, float64(status.FailedRequests), status.Receiver, status.Channel)
			c.sendResults(send, status)
		}
	}
	if c.service.digests != nil {
		for _, r := range c.service.digests.Status() {
			last := 0.0
			if !r.Run.At.IsZero() {
				last = float64(r.Run.At.Unix())
			}
			send(digestLast, prometheus.GaugeValue, last, r.Name)
			if r.Run.Finished && last > 0 {
				success := 1.0
				if r.Run.Failed() {
					success = 0
				}
				send(digestSuccess, prometheus.GaugeValue, success, r.Name)
			}
		}
	}
	deliveries(alertDelivery, status.Alertmanagers)
	deliveries(sampleDelivery, status.RemoteWrite)
}

// sendResults gives the state of a channel, which is known after a restart.
func (c collector) sendResults(send func(d *prometheus.Desc, kind prometheus.ValueType, value float64, labels ...string), status channels.Status) {
	id := []string{status.Receiver, status.Channel}
	failed := 0.0
	if status.LastError != "" {
		failed = 1
	}
	send(receiverError, prometheus.GaugeValue, failed, id...)
	if !status.LastSent.IsZero() {
		send(receiverSuccess, prometheus.GaugeValue, float64(status.LastSent.UnixMilli())/1000, id...)
	}
	last := status.LastErrorAt
	if n := len(status.Failures); n > 0 && status.Failures[n-1].At.After(last) {
		last = status.Failures[n-1].At
	}
	if !last.IsZero() {
		send(receiverFailure, prometheus.GaugeValue, float64(last.UnixMilli())/1000, id...)
	}
	if c.service.options.NotifierRetention > 0 {
		sent, lost := status.Recent(time.Time{})
		send(receiverRecent, prometheus.GaugeValue, float64(sent), status.Receiver, status.Channel, "sent")
		send(receiverRecent, prometheus.GaugeValue, float64(lost), status.Receiver, status.Channel, "failed")
	}
}

type ruleTotal struct {
	alerting, checked                               bool
	missing                                         float64
	evaluations, failures, samples, pending, firing float64
}

// sumByName adds up the rules of a group that have the same name, such as an alert
// with several thresholds: a metric must be unique.
func sumByName(list []evaluation.RuleStatus) map[string]ruleTotal {
	totals := map[string]ruleTotal{}
	for _, rule := range list {
		name := rule.Config.Name()
		t := totals[name]
		t.alerting = t.alerting || rule.Config.Alert != ""
		t.evaluations += float64(rule.Evaluations)
		t.failures += float64(rule.Failures)
		t.samples += float64(rule.Samples)
		t.checked = t.checked || rule.Checked
		if len(rule.MissingData) > 0 {
			t.missing = 1
		}
		for _, alert := range rule.Alerts {
			if alert.State == evaluation.Firing {
				t.firing++
			} else {
				t.pending++
			}
		}
		totals[name] = t
	}
	return totals
}

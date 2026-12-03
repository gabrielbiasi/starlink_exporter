package exporter

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/jhump/protoreflect/dynamic"
	"github.com/prometheus/client_golang/prometheus"
	log "github.com/sirupsen/logrus"
)

const (
	// gpsEpochUnixSeconds is the GPS epoch, 1980-01-06T00:00:00Z, in unix seconds.
	gpsEpochUnixSeconds = 315964800
	// gpsLeapSeconds is how far GPS time runs ahead of UTC. GPS time does not apply leap seconds.
	gpsLeapSeconds = 18

	eventReasonPrefix   = "EVENT_REASON_"
	eventSeverityPrefix = "EVENT_SEVERITY_"
)

var (
	dishPopPingLatencyWindowSeconds = dishDesc(
		"pop_ping_latency_window_seconds",
		"Pop ping latency across the newest history samples (one per second). stat is min, max, mean or stddev; stddev is the jitter.",
		"stat",
	)
	dishPopPingDropRatioWindowMax      = dishDesc("pop_ping_drop_ratio_window_max", "Highest pop ping drop fraction across the newest history samples.")
	dishDownlinkThroughputWindowMaxBps = dishDesc("downlink_throughput_window_max_bps", "Highest downlink throughput across the newest history samples, in bits per second.")
	dishUplinkThroughputWindowMaxBps   = dishDesc("uplink_throughput_window_max_bps", "Highest uplink throughput across the newest history samples, in bits per second.")
	dishPowerWindowMaxWatts            = dishDesc("power_window_max_watts", "Highest power_in across the newest history samples, in watts.")

	dishEvents                         = dishDesc("events", "Number of entries in the dish event log, by reason and severity.", "reason", "severity")
	dishEventLastStartTimestampSeconds = dishDesc("event_last_start_timestamp_seconds", "Start of the newest event log entry, as a unix timestamp.", "reason", "severity")
	dishEventLastDurationSeconds       = dishDesc("event_last_duration_seconds", "Duration of the newest event log entry.", "reason", "severity")

	dishOutages                         = dishDesc("outages", "Number of outage records in the dish history response, by cause.", "cause")
	dishOutageLastStartTimestampSeconds = dishDesc("outage_last_start_timestamp_seconds", "Start of the newest outage record, as a unix timestamp. Converted from the GPS time the dish reports.", "cause")
	dishOutageLastDurationSeconds       = dishDesc("outage_last_duration_seconds", "Duration of the newest outage record.", "cause")
	dishOutageSwitches                  = dishDesc("outage_switches", "Number of outage records where the dish switched satellites.", "cause")
)

// historyExtraDescs lists every Desc emitHistoryExtra can publish.
var historyExtraDescs = []*prometheus.Desc{
	dishPopPingLatencyWindowSeconds,
	dishPopPingDropRatioWindowMax,
	dishDownlinkThroughputWindowMaxBps,
	dishUplinkThroughputWindowMaxBps,
	dishPowerWindowMaxWatts,
	dishEvents,
	dishEventLastStartTimestampSeconds,
	dishEventLastDurationSeconds,
	dishOutages,
	dishOutageLastStartTimestampSeconds,
	dishOutageLastDurationSeconds,
	dishOutageSwitches,
}

// unwrapRing returns the valid samples of a ring buffer in chronological order (oldest to newest).
// current is the total number of samples ever written, so the newest one sits at (current-1) % len(xs).
// Until the buffer has filled once only the first current slots hold data. The result never aliases xs.
func unwrapRing(xs []float64, current uint64) []float64 {
	n := uint64(len(xs))
	if n == 0 || current == 0 {
		return nil
	}
	if current < n {
		return append([]float64(nil), xs[:current]...)
	}
	oldest := current % n
	out := make([]float64, 0, n)
	out = append(out, xs[oldest:]...)
	return append(out, xs[:oldest]...)
}

// newestSamples returns the last window entries of a chronological series.
func newestSamples(xs []float64, window int) []float64 {
	if window <= 0 {
		return nil
	}
	if window >= len(xs) {
		return xs
	}
	return xs[len(xs)-window:]
}

type sampleStats struct {
	min, max, mean, stddev float64
}

// finiteStats summarises the finite samples in xs. stddev is the population standard deviation.
func finiteStats(xs []float64) (sampleStats, bool) {
	var (
		n   float64
		sum float64
		s   sampleStats
	)
	for _, v := range xs {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		if n == 0 || v < s.min {
			s.min = v
		}
		if n == 0 || v > s.max {
			s.max = v
		}
		sum += v
		n++
	}
	if n == 0 {
		return sampleStats{}, false
	}
	s.mean = sum / n
	var squares float64
	for _, v := range xs {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		squares += (v - s.mean) * (v - s.mean)
	}
	s.stddev = math.Sqrt(squares / n)
	return s, true
}

// gpsNsToUnixSeconds converts GPS time in nanoseconds (since 1980-01-06, no leap seconds) to unix seconds.
func gpsNsToUnixSeconds(ns float64) float64 {
	return ns/1e9 + gpsEpochUnixSeconds - gpsLeapSeconds
}

// historyCurrent reads history.current, the number of samples the dish has written so far.
// ok is false when the message has no such field. A zero counter is unset on the wire and reads as 0.
func historyCurrent(history *dynamic.Message) (uint64, bool) {
	v, ok := numberOrZero(history, "current")
	if !ok {
		return 0, false
	}
	if v <= 0 {
		return 0, true
	}
	return uint64(v), true
}

// numberOrZero reads a scalar number. Proto3 leaves zero values unset, so an unset field that
// exists in the schema reads as 0. ok is false only when the schema has no such numeric field.
func numberOrZero(m *dynamic.Message, name string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	fd := m.GetMessageDescriptor().FindFieldByName(name)
	if fd == nil || fd.IsRepeated() || fd.GetMessageType() != nil {
		return 0, false
	}
	v, err := m.TryGetField(fd)
	if err != nil {
		return 0, false
	}
	return asFloat(v)
}

// historySeries returns the named history array in chronological order (oldest to newest),
// unwrapped using history.current, containing only valid samples.
func historySeries(history *dynamic.Message, name string) ([]float64, error) {
	xs, err := floatList(history, name)
	if err != nil || len(xs) == 0 {
		return nil, err
	}
	current, ok := historyCurrent(history)
	if !ok {
		return nil, fmt.Errorf("history has no current counter to order %s", name)
	}
	return unwrapRing(xs, current), nil
}

// emitHistoryExtra publishes window summaries of the per-second history arrays plus event log and
// outage breakdowns. window is the number of newest one-second samples to summarise.
func emitHistoryExtra(ch chan<- prometheus.Metric, history *dynamic.Message, window int) {
	if history == nil {
		return
	}

	if latency, ok := finiteStats(historyWindow(history, "pop_ping_latency_ms", window)); ok {
		emitStat(ch, "min", latency.min/1000)
		emitStat(ch, "max", latency.max/1000)
		emitStat(ch, "mean", latency.mean/1000)
		emitStat(ch, "stddev", latency.stddev/1000)
	}
	emitWindowMax(ch, dishPopPingDropRatioWindowMax, history, "pop_ping_drop_rate", window)
	emitWindowMax(ch, dishDownlinkThroughputWindowMaxBps, history, "downlink_throughput_bps", window)
	emitWindowMax(ch, dishUplinkThroughputWindowMaxBps, history, "uplink_throughput_bps", window)
	emitWindowMax(ch, dishPowerWindowMaxWatts, history, "power_in", window)

	emitEventLog(ch, child(history, "event_log"))
	emitOutageRecords(ch, history)
}

func historyWindow(history *dynamic.Message, name string, window int) []float64 {
	xs, err := historySeries(history, name)
	if err != nil {
		log.Warnf("history %s: %s", name, err)
		return nil
	}
	return newestSamples(xs, window)
}

func emitStat(ch chan<- prometheus.Metric, stat string, seconds float64) {
	ch <- prometheus.MustNewConstMetric(dishPopPingLatencyWindowSeconds, prometheus.GaugeValue, seconds, stat)
}

func emitWindowMax(ch chan<- prometheus.Metric, desc *prometheus.Desc, history *dynamic.Message, name string, window int) {
	if stats, ok := finiteStats(historyWindow(history, name, window)); ok {
		emit(ch, desc, stats.max)
	}
}

// recordTotals aggregates the event or outage records that share one label set.
type recordTotals struct {
	count    float64
	switches float64

	// lastStartNs and lastDurationNs describe the record with the newest start.
	lastStartNs    float64
	lastDurationNs float64
	hasStart       bool
	hasDuration    bool
}

func (t *recordTotals) add(record *dynamic.Message) {
	t.count++
	if switched, _ := boolField(record, "did_switch"); switched {
		t.switches++
	}
	// A zero start is unset on the wire, so the record carries no usable time.
	start, ok := numberOrZero(record, "start_timestamp_ns")
	if !ok || start <= 0 || (t.hasStart && start < t.lastStartNs) {
		return
	}
	t.lastStartNs, t.hasStart = start, true
	t.lastDurationNs, t.hasDuration = numberOrZero(record, "duration_ns")
}

type eventKey struct {
	reason, severity string
}

func emitEventLog(ch chan<- prometheus.Metric, eventLog *dynamic.Message) {
	events, err := messageList(eventLog, "events")
	if err != nil {
		log.Warnf("history event_log.events: %s", err)
		return
	}
	totals := map[eventKey]*recordTotals{}
	for _, event := range events {
		key := eventKey{
			reason:   enumLabel(event, "reason", eventReasonPrefix),
			severity: enumLabel(event, "severity", eventSeverityPrefix),
		}
		if totals[key] == nil {
			totals[key] = &recordTotals{}
		}
		totals[key].add(event)
	}

	keys := make([]eventKey, 0, len(totals))
	for key := range totals {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].reason != keys[j].reason {
			return keys[i].reason < keys[j].reason
		}
		return keys[i].severity < keys[j].severity
	})
	for _, key := range keys {
		t := totals[key]
		labels := []string{key.reason, key.severity}
		ch <- prometheus.MustNewConstMetric(dishEvents, prometheus.GaugeValue, t.count, labels...)
		if !t.hasStart {
			continue
		}
		// Event log timestamps are already unix time.
		ch <- prometheus.MustNewConstMetric(dishEventLastStartTimestampSeconds, prometheus.GaugeValue, t.lastStartNs/1e9, labels...)
		if t.hasDuration {
			ch <- prometheus.MustNewConstMetric(dishEventLastDurationSeconds, prometheus.GaugeValue, t.lastDurationNs/1e9, labels...)
		}
	}
}

func emitOutageRecords(ch chan<- prometheus.Metric, history *dynamic.Message) {
	outages, err := messageList(history, "outages")
	if err != nil {
		log.Warnf("history outages: %s", err)
		return
	}
	totals := map[string]*recordTotals{}
	for _, outage := range outages {
		cause := enumLabel(outage, "cause", "")
		if totals[cause] == nil {
			totals[cause] = &recordTotals{}
		}
		totals[cause].add(outage)
	}

	causes := make([]string, 0, len(totals))
	for cause := range totals {
		causes = append(causes, cause)
	}
	sort.Strings(causes)
	for _, cause := range causes {
		t := totals[cause]
		ch <- prometheus.MustNewConstMetric(dishOutages, prometheus.GaugeValue, t.count, cause)
		ch <- prometheus.MustNewConstMetric(dishOutageSwitches, prometheus.GaugeValue, t.switches, cause)
		if !t.hasStart {
			continue
		}
		// Outage timestamps are GPS time, unlike the event log.
		ch <- prometheus.MustNewConstMetric(dishOutageLastStartTimestampSeconds, prometheus.GaugeValue, gpsNsToUnixSeconds(t.lastStartNs), cause)
		if t.hasDuration {
			ch <- prometheus.MustNewConstMetric(dishOutageLastDurationSeconds, prometheus.GaugeValue, t.lastDurationNs/1e9, cause)
		}
	}
}

// enumLabel returns an enum value name without prefix. Unset enums read as UNKNOWN,
// matching the cause label on outage_seconds.
func enumLabel(m *dynamic.Message, name, prefix string) string {
	label := strings.TrimPrefix(enumName(m, name), prefix)
	if label == "" {
		return "UNKNOWN"
	}
	return label
}

package exporter

import (
	"math"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/jhump/protoreflect/desc"
	"github.com/jhump/protoreflect/dynamic"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

func TestUnwrapRing(t *testing.T) {
	cases := []struct {
		name    string
		xs      []float64
		current uint64
		want    []float64
	}{
		{"nil buffer", nil, 7, nil},
		{"empty buffer", []float64{}, 7, nil},
		{"current zero", []float64{9, 9, 9}, 0, nil},
		{"one sample written", []float64{1, 0, 0, 0, 0}, 1, []float64{1}},
		{"not yet full", []float64{1, 2, 3, 0, 0}, 3, []float64{1, 2, 3}},
		{"one short of full", []float64{1, 2, 3, 4, 0}, 4, []float64{1, 2, 3, 4}},
		{"exactly full", []float64{1, 2, 3, 4, 5}, 5, []float64{1, 2, 3, 4, 5}},
		{"one past full", []float64{6, 2, 3, 4, 5}, 6, []float64{2, 3, 4, 5, 6}},
		{"wrapped mid buffer", []float64{11, 12, 8, 9, 10}, 12, []float64{8, 9, 10, 11, 12}},
		{"newest in last slot", []float64{6, 7, 8, 9, 10}, 10, []float64{6, 7, 8, 9, 10}},
		{"newest in first slot", []float64{11, 7, 8, 9, 10}, 11, []float64{7, 8, 9, 10, 11}},
		{"single slot", []float64{42}, 1000, []float64{42}},
		{"huge counter", []float64{1, 2, 3}, math.MaxUint64, []float64{1, 2, 3}},
	}
	for _, tc := range cases {
		got := unwrapRing(tc.xs, tc.current)
		if len(got) == 0 && len(tc.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: unwrapRing(%v, %d) = %v, want %v", tc.name, tc.xs, tc.current, got, tc.want)
		}
	}
}

// The live dish keeps 900 slots. With current=106896 the newest sample was observed at index 695.
func TestUnwrapRingDishShape(t *testing.T) {
	const size, current = 900, 106896
	xs := make([]float64, size)
	for i := range xs {
		xs[i] = float64(i)
	}
	got := unwrapRing(xs, current)
	if len(got) != size {
		t.Fatalf("len = %d, want %d", len(got), size)
	}
	if got[size-1] != 695 || got[0] != 696 || got[size-2] != 694 {
		t.Fatalf("oldest %v, newest %v, second newest %v", got[0], got[size-1], got[size-2])
	}
	if tail := newestSamples(got, 5); !reflect.DeepEqual(tail, []float64{691, 692, 693, 694, 695}) {
		t.Fatalf("newest five = %v", tail)
	}
}

func TestUnwrapRingDoesNotAliasInput(t *testing.T) {
	for _, current := range []uint64{2, 3, 5} {
		xs := []float64{1, 2, 3}
		got := unwrapRing(xs, current)
		for i := range got {
			got[i] = -1
		}
		if !reflect.DeepEqual(xs, []float64{1, 2, 3}) {
			t.Fatalf("current=%d: input was modified: %v", current, xs)
		}
	}
}

func TestNewestSamples(t *testing.T) {
	xs := []float64{1, 2, 3, 4}
	cases := []struct {
		window int
		want   []float64
	}{
		{-1, nil},
		{0, nil},
		{1, []float64{4}},
		{3, []float64{2, 3, 4}},
		{4, xs},
		{99, xs},
	}
	for _, tc := range cases {
		got := newestSamples(xs, tc.window)
		if len(got) == 0 && len(tc.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("newestSamples(window=%d) = %v, want %v", tc.window, got, tc.want)
		}
	}
	if got := newestSamples(nil, 5); len(got) != 0 {
		t.Errorf("newestSamples(nil) = %v", got)
	}
}

func TestFiniteStats(t *testing.T) {
	got, ok := finiteStats([]float64{2, 4, 4, 4, 5, 5, 7, 9})
	if !ok || got.min != 2 || got.max != 9 || got.mean != 5 || got.stddev != 2 {
		t.Fatalf("finiteStats() = %+v, %v", got, ok)
	}

	got, ok = finiteStats([]float64{math.NaN(), 2, math.Inf(1), 4, 4, 4, 5, math.Inf(-1), 5, 7, 9, math.NaN()})
	if !ok || got.min != 2 || got.max != 9 || got.mean != 5 || got.stddev != 2 {
		t.Fatalf("finiteStats() with non-finite samples = %+v, %v", got, ok)
	}

	got, ok = finiteStats([]float64{-3})
	if !ok || got.min != -3 || got.max != -3 || got.mean != -3 || got.stddev != 0 {
		t.Fatalf("finiteStats() of one sample = %+v, %v", got, ok)
	}

	for _, xs := range [][]float64{nil, {}, {math.NaN(), math.Inf(1)}} {
		if _, ok := finiteStats(xs); ok {
			t.Fatalf("finiteStats(%v) should be absent", xs)
		}
	}
}

func TestGPSNsToUnixSeconds(t *testing.T) {
	if got := gpsNsToUnixSeconds(0); got != 315964782 {
		t.Fatalf("GPS epoch = %v, want 315964782", got)
	}
	// Outage start reported by the dish, and the event log entry for the same outage in unix time.
	got := gpsNsToUnixSeconds(1480152490200529030)
	want := 1796117272200529030 / 1e9
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("gpsNsToUnixSeconds() = %f, want %f", got, want)
	}
}

// historyTestFile describes messages shaped like the dish history response:
//
//	enum OutageCause   { UNKNOWN = 0; BOOTING = 1; SKY_SEARCH = 2; OBSTRUCTED = 3; }
//	enum EventSeverity { EVENT_SEVERITY_UNKNOWN = 0; _ADVISORY = 1; _CAUTION = 2; _WARNING = 3; }
//	enum EventReason   { EVENT_REASON_UNKNOWN = 0; _OUTAGE_BOOTING = 1; _HIGH_DOWNLINK_PACKET_LOSS = 2; }
//	message Outage   { cause, start_timestamp_ns, duration_ns, did_switch }
//	message Event    { severity, reason, start_timestamp_ns, duration_ns }
//	message EventLog { repeated Event events }
//	message History  { current, the five float arrays, repeated Outage outages, EventLog event_log }
//	message Bare     { repeated float pop_ping_latency_ms; repeated string outages }  // no current counter
func historyTestFile(t *testing.T) *desc.FileDescriptor {
	t.Helper()
	const (
		optional = descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL
		repeated = descriptorpb.FieldDescriptorProto_LABEL_REPEATED
	)
	field := func(name string, number int32, label descriptorpb.FieldDescriptorProto_Label, typ descriptorpb.FieldDescriptorProto_Type, typeName string) *descriptorpb.FieldDescriptorProto {
		f := &descriptorpb.FieldDescriptorProto{
			Name:   proto.String(name),
			Number: proto.Int32(number),
			Label:  label.Enum(),
			Type:   typ.Enum(),
		}
		if typeName != "" {
			f.TypeName = proto.String(".test." + typeName)
		}
		return f
	}
	enum := func(name string, values ...string) *descriptorpb.EnumDescriptorProto {
		e := &descriptorpb.EnumDescriptorProto{Name: proto.String(name)}
		for i, value := range values {
			e.Value = append(e.Value, &descriptorpb.EnumValueDescriptorProto{Name: proto.String(value), Number: proto.Int32(int32(i))})
		}
		return e
	}
	message := func(name string, fields ...*descriptorpb.FieldDescriptorProto) *descriptorpb.DescriptorProto {
		return &descriptorpb.DescriptorProto{Name: proto.String(name), Field: fields}
	}
	const (
		typeFloat  = descriptorpb.FieldDescriptorProto_TYPE_FLOAT
		typeInt64  = descriptorpb.FieldDescriptorProto_TYPE_INT64
		typeUint64 = descriptorpb.FieldDescriptorProto_TYPE_UINT64
		typeBool   = descriptorpb.FieldDescriptorProto_TYPE_BOOL
		typeString = descriptorpb.FieldDescriptorProto_TYPE_STRING
		typeEnum   = descriptorpb.FieldDescriptorProto_TYPE_ENUM
		typeMsg    = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE
	)

	fd, err := desc.CreateFileDescriptor(&descriptorpb.FileDescriptorProto{
		Name:    proto.String("history.proto"),
		Package: proto.String("test"),
		Syntax:  proto.String("proto3"),
		EnumType: []*descriptorpb.EnumDescriptorProto{
			enum("OutageCause", "UNKNOWN", "BOOTING", "SKY_SEARCH", "OBSTRUCTED"),
			enum("EventSeverity", "EVENT_SEVERITY_UNKNOWN", "EVENT_SEVERITY_ADVISORY", "EVENT_SEVERITY_CAUTION", "EVENT_SEVERITY_WARNING"),
			enum("EventReason", "EVENT_REASON_UNKNOWN", "EVENT_REASON_OUTAGE_BOOTING", "EVENT_REASON_HIGH_DOWNLINK_PACKET_LOSS"),
		},
		MessageType: []*descriptorpb.DescriptorProto{
			message("Outage",
				field("cause", 1, optional, typeEnum, "OutageCause"),
				field("start_timestamp_ns", 2, optional, typeInt64, ""),
				field("duration_ns", 3, optional, typeUint64, ""),
				field("did_switch", 4, optional, typeBool, ""),
			),
			message("Event",
				field("severity", 1, optional, typeEnum, "EventSeverity"),
				field("reason", 2, optional, typeEnum, "EventReason"),
				field("start_timestamp_ns", 3, optional, typeInt64, ""),
				field("duration_ns", 4, optional, typeUint64, ""),
			),
			message("EventLog",
				field("events", 1, repeated, typeMsg, "Event"),
			),
			message("History",
				field("current", 1, optional, typeUint64, ""),
				field("pop_ping_drop_rate", 1001, repeated, typeFloat, ""),
				field("pop_ping_latency_ms", 1002, repeated, typeFloat, ""),
				field("downlink_throughput_bps", 1003, repeated, typeFloat, ""),
				field("uplink_throughput_bps", 1004, repeated, typeFloat, ""),
				field("outages", 1009, repeated, typeMsg, "Outage"),
				field("power_in", 1010, repeated, typeFloat, ""),
				field("event_log", 1014, optional, typeMsg, "EventLog"),
			),
			message("Bare",
				field("pop_ping_latency_ms", 1, repeated, typeFloat, ""),
				field("outages", 2, repeated, typeString, ""),
			),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return fd
}

func newTestMessage(t *testing.T, fd *desc.FileDescriptor, name string, fields map[string]interface{}) *dynamic.Message {
	t.Helper()
	md := fd.FindMessage("test." + name)
	if md == nil {
		t.Fatalf("no message %s", name)
	}
	m := dynamic.NewMessage(md)
	for field, value := range fields {
		if err := m.TrySetFieldByName(field, value); err != nil {
			t.Fatalf("set %s.%s: %s", name, field, err)
		}
	}
	return m
}

// collectExtra runs emitHistoryExtra and returns metric values keyed by "name{label values}".
// It fails on a repeated label set or a Desc missing from historyExtraDescs.
func collectExtra(t *testing.T, history *dynamic.Message, window int) map[string]float64 {
	t.Helper()
	ch := make(chan prometheus.Metric, 256)
	emitHistoryExtra(ch, history, window)
	close(ch)

	declared := map[*prometheus.Desc]bool{}
	for _, d := range historyExtraDescs {
		declared[d] = true
	}
	got := map[string]float64{}
	for m := range ch {
		if !declared[m.Desc()] {
			t.Fatalf("%s is not in historyExtraDescs", m.Desc())
		}
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			t.Fatal(err)
		}
		if pb.Gauge == nil || pb.Gauge.Value == nil {
			t.Fatalf("%s has no gauge value", m.Desc())
		}
		values := make([]string, 0, len(pb.Label))
		for _, l := range pb.Label {
			values = append(values, l.GetName()+"="+l.GetValue())
		}
		sort.Strings(values)
		key := strings.TrimPrefix(descName(t, m), "starlink_dish_") + "{" + strings.Join(values, ",") + "}"
		if _, dup := got[key]; dup {
			t.Fatalf("duplicate metric %s", key)
		}
		got[key] = *pb.Gauge.Value
	}
	return got
}

func wantMetrics(t *testing.T, got, want map[string]float64) {
	t.Helper()
	for key, w := range want {
		g, ok := got[key]
		if !ok {
			t.Errorf("missing %s", key)
			continue
		}
		if math.Abs(g-w) > 1e-6*math.Max(1, math.Abs(w)) {
			t.Errorf("%s = %v, want %v", key, g, w)
		}
	}
	for key, g := range got {
		if _, ok := want[key]; !ok {
			t.Errorf("unexpected %s = %v", key, g)
		}
	}
}

func TestHistorySeries(t *testing.T) {
	fd := historyTestFile(t)

	wrapped := newTestMessage(t, fd, "History", map[string]interface{}{
		"current":             uint64(7),
		"pop_ping_latency_ms": []float32{6, 7, 3, 4, 5},
	})
	got, err := historySeries(wrapped, "pop_ping_latency_ms")
	if err != nil || !reflect.DeepEqual(got, []float64{3, 4, 5, 6, 7}) {
		t.Fatalf("wrapped series = %v, %v", got, err)
	}

	filling := newTestMessage(t, fd, "History", map[string]interface{}{
		"current":             uint64(2),
		"pop_ping_latency_ms": []float32{1, 2, 0, 0, 0},
	})
	got, err = historySeries(filling, "pop_ping_latency_ms")
	if err != nil || !reflect.DeepEqual(got, []float64{1, 2}) {
		t.Fatalf("filling series = %v, %v", got, err)
	}

	// current is unset on the wire when it is zero: nothing has been written yet.
	unwritten := newTestMessage(t, fd, "History", map[string]interface{}{
		"pop_ping_latency_ms": []float32{0, 0, 0},
	})
	got, err = historySeries(unwritten, "pop_ping_latency_ms")
	if err != nil || len(got) != 0 {
		t.Fatalf("unwritten series = %v, %v", got, err)
	}

	for _, name := range []string{"power_in", "no_such_field"} {
		got, err = historySeries(wrapped, name)
		if err != nil || len(got) != 0 {
			t.Fatalf("absent series %s = %v, %v", name, got, err)
		}
	}
	if got, err = historySeries(nil, "power_in"); err != nil || len(got) != 0 {
		t.Fatalf("nil history = %v, %v", got, err)
	}
	withOutage := newTestMessage(t, fd, "History", map[string]interface{}{
		"current": uint64(7),
		"outages": []*dynamic.Message{newTestMessage(t, fd, "Outage", map[string]interface{}{"cause": int32(2)})},
	})
	if _, err = historySeries(withOutage, "outages"); err == nil {
		t.Fatal("a message list should not read as a float series")
	}

	// Samples without a counter cannot be ordered.
	bare := newTestMessage(t, fd, "Bare", map[string]interface{}{"pop_ping_latency_ms": []float32{1, 2}})
	if got, err = historySeries(bare, "pop_ping_latency_ms"); err == nil || got != nil {
		t.Fatalf("series without current = %v, %v", got, err)
	}
}

func TestEmitHistoryExtraWindow(t *testing.T) {
	fd := historyTestFile(t)
	// Eight slots, eleven samples written: slots 0..2 hold the newest three, slot 3 is the oldest.
	history := newTestMessage(t, fd, "History", map[string]interface{}{
		"current":                 uint64(11),
		"pop_ping_latency_ms":     []float32{30, 10, 20, 999, 999, 999, 999, 40},
		"pop_ping_drop_rate":      []float32{0, 0.25, 0, 1, 1, 1, 1, 0.5},
		"downlink_throughput_bps": []float32{100, 300, 200, 9e9, 9e9, 9e9, 9e9, 50},
		"uplink_throughput_bps":   []float32{10, 30, 20, 9e9, 9e9, 9e9, 9e9, 5},
		"power_in":                []float32{36, 38, 37, 500, 500, 500, 500, 35},
	})

	// Newest four samples are slots 7, 0, 1, 2.
	wantMetrics(t, collectExtra(t, history, 4), map[string]float64{
		"pop_ping_latency_window_seconds{stat=min}":    0.010,
		"pop_ping_latency_window_seconds{stat=max}":    0.040,
		"pop_ping_latency_window_seconds{stat=mean}":   0.025,
		"pop_ping_latency_window_seconds{stat=stddev}": math.Sqrt(125) / 1000,
		"pop_ping_drop_ratio_window_max{}":             0.5,
		"downlink_throughput_window_max_bps{}":         300,
		"uplink_throughput_window_max_bps{}":           30,
		"power_window_max_watts{}":                     38,
	})

	// A window of one is the newest sample, slot 2. Reading the last slot would give 40.
	wantMetrics(t, collectExtra(t, history, 1), map[string]float64{
		"pop_ping_latency_window_seconds{stat=min}":    0.020,
		"pop_ping_latency_window_seconds{stat=max}":    0.020,
		"pop_ping_latency_window_seconds{stat=mean}":   0.020,
		"pop_ping_latency_window_seconds{stat=stddev}": 0,
		"pop_ping_drop_ratio_window_max{}":             0,
		"downlink_throughput_window_max_bps{}":         200,
		"uplink_throughput_window_max_bps{}":           20,
		"power_window_max_watts{}":                     37,
	})

	if got := collectExtra(t, history, 0); len(got) != 0 {
		t.Fatalf("window 0 published %v", got)
	}
}

func TestEmitHistoryExtraWindowLargerThanValidSamples(t *testing.T) {
	fd := historyTestFile(t)
	history := newTestMessage(t, fd, "History", map[string]interface{}{
		"current":             uint64(3),
		"pop_ping_latency_ms": []float32{10, float32(math.NaN()), 30, 0, 0, 0},
		"power_in":            []float32{float32(math.NaN()), float32(math.Inf(1)), float32(math.NaN()), 0, 0, 0},
	})
	// The unwritten zero slots must not pull the minimum down, and NaN samples are ignored.
	wantMetrics(t, collectExtra(t, history, 15), map[string]float64{
		"pop_ping_latency_window_seconds{stat=min}":    0.010,
		"pop_ping_latency_window_seconds{stat=max}":    0.030,
		"pop_ping_latency_window_seconds{stat=mean}":   0.020,
		"pop_ping_latency_window_seconds{stat=stddev}": 0.010,
	})
}

func TestEmitHistoryExtraEventsAndOutages(t *testing.T) {
	fd := historyTestFile(t)
	event := func(severity, reason int32, startNs int64, durationNs uint64) *dynamic.Message {
		return newTestMessage(t, fd, "Event", map[string]interface{}{
			"severity": severity, "reason": reason, "start_timestamp_ns": startNs, "duration_ns": durationNs,
		})
	}
	outage := func(cause int32, startNs int64, durationNs uint64, switched bool) *dynamic.Message {
		return newTestMessage(t, fd, "Outage", map[string]interface{}{
			"cause": cause, "start_timestamp_ns": startNs, "duration_ns": durationNs, "did_switch": switched,
		})
	}
	history := newTestMessage(t, fd, "History", map[string]interface{}{
		"event_log": newTestMessage(t, fd, "EventLog", map[string]interface{}{
			"events": []*dynamic.Message{
				event(1, 1, 1796117201395633053, 48464620669),
				// Newest of the three packet loss events is listed first: order must not matter.
				event(2, 2, 1796186129140215040, 5100051712),
				event(2, 2, 1796119506540264448, 14499996416),
				event(2, 2, 1796152351640216320, 11899971072),
				// Same reason, different severity: its own label set.
				event(3, 2, 1796100000000000000, 0),
				// Nothing set at all.
				event(0, 0, 0, 0),
			},
		}),
		"outages": []*dynamic.Message{
			outage(2, 1480152490200529030, 5179916361, true),
			outage(2, 1480152400000000000, 1000000000, false),
			outage(2, 1480152300000000000, 2000000000, true),
			outage(3, 1480000000000000000, 250000000, false),
			outage(0, 0, 0, false),
		},
	})

	wantMetrics(t, collectExtra(t, history, 15), map[string]float64{
		"events{reason=OUTAGE_BOOTING,severity=ADVISORY}":                             1,
		"event_last_start_timestamp_seconds{reason=OUTAGE_BOOTING,severity=ADVISORY}": 1796117201.395633,
		"event_last_duration_seconds{reason=OUTAGE_BOOTING,severity=ADVISORY}":        48.464620669,

		"events{reason=HIGH_DOWNLINK_PACKET_LOSS,severity=CAUTION}":                             3,
		"event_last_start_timestamp_seconds{reason=HIGH_DOWNLINK_PACKET_LOSS,severity=CAUTION}": 1796186129.140215,
		"event_last_duration_seconds{reason=HIGH_DOWNLINK_PACKET_LOSS,severity=CAUTION}":        5.100051712,

		// A zero duration is unset on the wire and still reads as 0.
		"events{reason=HIGH_DOWNLINK_PACKET_LOSS,severity=WARNING}":                             1,
		"event_last_start_timestamp_seconds{reason=HIGH_DOWNLINK_PACKET_LOSS,severity=WARNING}": 1796100000,
		"event_last_duration_seconds{reason=HIGH_DOWNLINK_PACKET_LOSS,severity=WARNING}":        0,

		// No start time: counted, but no timestamp or duration.
		"events{reason=UNKNOWN,severity=UNKNOWN}": 1,

		"outages{cause=SKY_SEARCH}":                             3,
		"outage_switches{cause=SKY_SEARCH}":                     2,
		"outage_last_start_timestamp_seconds{cause=SKY_SEARCH}": 1796117272.200529,
		"outage_last_duration_seconds{cause=SKY_SEARCH}":        5.179916361,

		"outages{cause=OBSTRUCTED}":                             1,
		"outage_switches{cause=OBSTRUCTED}":                     0,
		"outage_last_start_timestamp_seconds{cause=OBSTRUCTED}": 1480000000 + 315964800 - 18,
		"outage_last_duration_seconds{cause=OBSTRUCTED}":        0.25,

		"outages{cause=UNKNOWN}":         1,
		"outage_switches{cause=UNKNOWN}": 0,
	})
}

func TestEmitHistoryExtraNothingToReport(t *testing.T) {
	fd := historyTestFile(t)
	ch := make(chan prometheus.Metric, 8)
	emitHistoryExtra(ch, nil, 15)
	close(ch)
	if len(ch) != 0 {
		t.Fatalf("nil history published %d metrics", len(ch))
	}

	if got := collectExtra(t, newTestMessage(t, fd, "History", nil), 15); len(got) != 0 {
		t.Fatalf("empty history published %v", got)
	}
	empty := newTestMessage(t, fd, "History", map[string]interface{}{
		"current":   uint64(5),
		"event_log": newTestMessage(t, fd, "EventLog", nil),
	})
	if got := collectExtra(t, empty, 15); len(got) != 0 {
		t.Fatalf("history without samples published %v", got)
	}

	// A schema this code does not understand is skipped, not fatal.
	bare := newTestMessage(t, fd, "Bare", map[string]interface{}{
		"pop_ping_latency_ms": []float32{1, 2},
		"outages":             []string{"a"},
	})
	if got := collectExtra(t, bare, 15); len(got) != 0 {
		t.Fatalf("unknown schema published %v", got)
	}
}

type historyExtraCollector struct {
	history *dynamic.Message
}

func (c historyExtraCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range historyExtraDescs {
		ch <- d
	}
}

func (c historyExtraCollector) Collect(ch chan<- prometheus.Metric) {
	emitHistoryExtra(ch, c.history, 15)
}

// A pedantic registry rejects undeclared descriptors, duplicate label sets and name clashes.
func TestHistoryExtraRegisters(t *testing.T) {
	fd := historyTestFile(t)
	history := newTestMessage(t, fd, "History", map[string]interface{}{
		"current":                 uint64(4),
		"pop_ping_latency_ms":     []float32{20, 21, 22, 23},
		"pop_ping_drop_rate":      []float32{0, 0, 0, 0},
		"downlink_throughput_bps": []float32{1, 2, 3, 4},
		"uplink_throughput_bps":   []float32{1, 2, 3, 4},
		"power_in":                []float32{36, 37, 38, 39},
		"event_log": newTestMessage(t, fd, "EventLog", map[string]interface{}{
			"events": []*dynamic.Message{
				newTestMessage(t, fd, "Event", map[string]interface{}{"severity": int32(2), "reason": int32(2), "start_timestamp_ns": int64(5e18)}),
				newTestMessage(t, fd, "Event", map[string]interface{}{"severity": int32(2), "reason": int32(2), "start_timestamp_ns": int64(6e18)}),
			},
		}),
		"outages": []*dynamic.Message{
			newTestMessage(t, fd, "Outage", map[string]interface{}{"cause": int32(2), "start_timestamp_ns": int64(1e18)}),
			newTestMessage(t, fd, "Outage", map[string]interface{}{"cause": int32(2), "start_timestamp_ns": int64(2e18)}),
		},
	})

	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(historyExtraCollector{history}); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	if len(families) != len(historyExtraDescs) {
		t.Fatalf("gathered %d metric families, want %d", len(families), len(historyExtraDescs))
	}
	for _, family := range families {
		if !strings.HasPrefix(family.GetName(), "starlink_dish_") {
			t.Errorf("unexpected metric name %s", family.GetName())
		}
	}
}

package exporter

import (
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/jhump/protoreflect/desc"
	"github.com/jhump/protoreflect/dynamic"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

// statusExtraSchema builds a cut-down copy of the dish schema: the fields the
// extra metrics read, plus a few of other types that must be ignored.
func statusExtraSchema(t *testing.T) *desc.FileDescriptor {
	t.Helper()
	const pkg = ".test."
	scalar := func(name string, num int32, typ descriptorpb.FieldDescriptorProto_Type) *descriptorpb.FieldDescriptorProto {
		return &descriptorpb.FieldDescriptorProto{
			Name:   proto.String(name),
			Number: proto.Int32(num),
			Type:   typ.Enum(),
			Label:  descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
		}
	}
	typed := func(name string, num int32, typ descriptorpb.FieldDescriptorProto_Type, typeName string) *descriptorpb.FieldDescriptorProto {
		f := scalar(name, num, typ)
		f.TypeName = proto.String(pkg + typeName)
		return f
	}
	repeated := func(f *descriptorpb.FieldDescriptorProto) *descriptorpb.FieldDescriptorProto {
		f.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
		return f
	}
	enum := func(name string, values ...string) *descriptorpb.EnumDescriptorProto {
		e := &descriptorpb.EnumDescriptorProto{Name: proto.String(name)}
		for i, v := range values {
			e.Value = append(e.Value, &descriptorpb.EnumValueDescriptorProto{Name: proto.String(v), Number: proto.Int32(int32(i))})
		}
		return e
	}
	const (
		tBool   = descriptorpb.FieldDescriptorProto_TYPE_BOOL
		tInt32  = descriptorpb.FieldDescriptorProto_TYPE_INT32
		tUint32 = descriptorpb.FieldDescriptorProto_TYPE_UINT32
		tString = descriptorpb.FieldDescriptorProto_TYPE_STRING
		tEnum   = descriptorpb.FieldDescriptorProto_TYPE_ENUM
		tMsg    = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE
	)

	fd, err := desc.CreateFileDescriptor(&descriptorpb.FileDescriptorProto{
		Name:    proto.String("status_extra_test.proto"),
		Package: proto.String("test"),
		Syntax:  proto.String("proto3"),
		EnumType: []*descriptorpb.EnumDescriptorProto{
			enum("SnowMelt", "AUTO", "ALWAYS_ON", "ALWAYS_OFF"),
			enum("Mobility", "STATIONARY", "NOMADIC", "MOBILE"),
			enum("Filter", "FILTER_UNKNOWN", "FILTER_CONVERGED"),
			enum("TestResult", "NO_RESULT", "PASSED", "FAILED"),
		},
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: proto.String("Init"), Field: []*descriptorpb.FieldDescriptorProto{
				scalar("gps_valid", 1, tInt32),
				scalar("first_pop_ping", 2, tInt32),
				scalar("stable_connection", 3, tInt32),
				scalar("note", 4, tString),
			}},
			{Name: proto.String("Config"), Field: []*descriptorpb.FieldDescriptorProto{
				typed("snow_melt_mode", 1, tEnum, "SnowMelt"),
				typed("level_dish_mode", 2, tEnum, "SnowMelt"),
				scalar("swupdate_reboot_hour", 3, tUint32),
				scalar("asset_class", 4, tUint32),
				scalar("power_save_mode", 5, tBool),
				scalar("no_burst_auto_off_enabled", 6, tBool),
				scalar("label", 7, tString),
				repeated(scalar("history", 8, tUint32)),
				scalar("apply_snow_melt_mode", 1001, tBool),
				scalar("apply_asset_class", 1002, tBool),
			}},
			{Name: proto.String("Obstruction"), Field: []*descriptorpb.FieldDescriptorProto{
				scalar("map_valid", 1, tBool),
			}},
			{Name: proto.String("Gps"), Field: []*descriptorpb.FieldDescriptorProto{
				typed("pnt_filter_convergence_state", 1, tEnum, "Filter"),
			}},
			{Name: proto.String("Status"), Field: []*descriptorpb.FieldDescriptorProto{
				typed("initialization_duration_seconds", 1, tMsg, "Init"),
				typed("config", 2, tMsg, "Config"),
				typed("mobility_class", 3, tEnum, "Mobility"),
				repeated(scalar("connected_routers", 4, tString)),
				typed("obstruction_stats", 5, tMsg, "Obstruction"),
				typed("gps_stats", 6, tMsg, "Gps"),
				scalar("has_signed_cals", 7, tBool),
			}},
			// OldStatus is a firmware that has none of the fields, or has them with another type.
			{Name: proto.String("OldStatus"), Field: []*descriptorpb.FieldDescriptorProto{
				scalar("uptime_s", 1, tUint32),
				scalar("mobility_class", 2, tString),
				scalar("connected_routers", 3, tString),
				scalar("config", 4, tUint32),
			}},
			{Name: proto.String("Diag"), Field: []*descriptorpb.FieldDescriptorProto{
				typed("hardware_self_test", 1, tEnum, "TestResult"),
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return fd
}

func statusExtraMessage(t *testing.T, fd *desc.FileDescriptor, name string, fields map[string]interface{}) *dynamic.Message {
	t.Helper()
	md := fd.FindMessage("test." + name)
	if md == nil {
		t.Fatalf("no message %s", name)
	}
	m := dynamic.NewMessage(md)
	for k, v := range fields {
		if err := m.TrySetFieldByName(k, v); err != nil {
			t.Fatalf("set %s.%s: %s", name, k, err)
		}
	}
	return m
}

// statusExtraSeries runs emitFn and returns "name{label=value,...} value" lines, sorted.
// It fails on a Desc missing from statusExtraDescs and on a repeated label set.
func statusExtraSeries(t *testing.T, emitFn func(chan<- prometheus.Metric)) []string {
	t.Helper()
	known := map[*prometheus.Desc]bool{}
	for _, d := range statusExtraDescs {
		known[d] = true
	}
	ch := make(chan prometheus.Metric, 256)
	emitFn(ch)
	close(ch)

	seen := map[string]bool{}
	var out []string
	for m := range ch {
		if !known[m.Desc()] {
			t.Fatalf("%s is not in statusExtraDescs", m.Desc())
		}
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			t.Fatal(err)
		}
		var labels []string
		for _, l := range pb.Label {
			labels = append(labels, l.GetName()+"="+l.GetValue())
		}
		id := strings.TrimPrefix(descName(t, m), "starlink_dish_") + "{" + strings.Join(labels, ",") + "}"
		if seen[id] {
			t.Fatalf("duplicate series %s", id)
		}
		seen[id] = true
		out = append(out, id+" value:"+strconv.FormatFloat(pb.GetGauge().GetValue(), 'g', -1, 64))
	}
	sort.Strings(out)
	return out
}

func assertSeries(t *testing.T, got []string, want ...string) {
	t.Helper()
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("series mismatch\n got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestEmitStatusExtra(t *testing.T) {
	fd := statusExtraSchema(t)
	status := statusExtraMessage(t, fd, "Status", map[string]interface{}{
		"initialization_duration_seconds": statusExtraMessage(t, fd, "Init", map[string]interface{}{
			"gps_valid":      int32(33),
			"first_pop_ping": int32(47),
			"note":           "ignored",
		}),
		"config": statusExtraMessage(t, fd, "Config", map[string]interface{}{
			"snow_melt_mode":            int32(2),
			"swupdate_reboot_hour":      uint32(3),
			"no_burst_auto_off_enabled": true,
			"label":                     "ignored",
			"history":                   []uint32{1, 2},
			"apply_snow_melt_mode":      true,
		}),
		"mobility_class":    int32(2),
		"connected_routers": []string{"Router-A", "Router-B"},
		"obstruction_stats": statusExtraMessage(t, fd, "Obstruction", map[string]interface{}{"map_valid": true}),
		"gps_stats":         statusExtraMessage(t, fd, "Gps", map[string]interface{}{"pnt_filter_convergence_state": int32(1)}),
		"has_signed_cals":   true,
	})

	got := statusExtraSeries(t, func(ch chan<- prometheus.Metric) { emitStatusExtra(ch, status) })
	assertSeries(t, got,
		// stable_connection is unset: the stage has not been reached.
		"initialization_duration_seconds{stage=gps_valid} value:33",
		"initialization_duration_seconds{stage=first_pop_ping} value:47",
		"config_mode{setting=snow_melt_mode,value=ALWAYS_OFF} value:1",
		// Unset proto3 settings carry their zero value.
		"config_mode{setting=level_dish_mode,value=AUTO} value:1",
		"config_value{setting=swupdate_reboot_hour} value:3",
		"config_value{setting=asset_class} value:0",
		"config_value{setting=power_save_mode} value:0",
		"config_value{setting=no_burst_auto_off_enabled} value:1",
		"mobility_class{class=MOBILE} value:1",
		"connected_routers{} value:2",
		"obstruction_map_valid{} value:1",
		"pnt_filter_state{state=FILTER_CONVERGED} value:1",
		"has_signed_cals{} value:1",
	)
}

func TestEmitStatusExtraDefaults(t *testing.T) {
	fd := statusExtraSchema(t)

	// An empty status has no submessages, so only its own proto3 zero values appear.
	empty := statusExtraMessage(t, fd, "Status", nil)
	got := statusExtraSeries(t, func(ch chan<- prometheus.Metric) { emitStatusExtra(ch, empty) })
	assertSeries(t, got,
		"mobility_class{class=STATIONARY} value:1",
		"connected_routers{} value:0",
		"has_signed_cals{} value:0",
	)

	// An enum number newer than the schema is published as the number.
	unknown := statusExtraMessage(t, fd, "Status", map[string]interface{}{"mobility_class": int32(9)})
	got = statusExtraSeries(t, func(ch chan<- prometheus.Metric) { emitStatusExtra(ch, unknown) })
	assertSeries(t, got,
		"mobility_class{class=9} value:1",
		"connected_routers{} value:0",
		"has_signed_cals{} value:0",
	)
}

func TestEmitStatusExtraMissingFields(t *testing.T) {
	fd := statusExtraSchema(t)
	old := statusExtraMessage(t, fd, "OldStatus", map[string]interface{}{
		"uptime_s":          uint32(5),
		"mobility_class":    "MOBILE",
		"connected_routers": "one",
		"config":            uint32(1),
	})
	for name, m := range map[string]*dynamic.Message{"nil": nil, "old firmware": old} {
		got := statusExtraSeries(t, func(ch chan<- prometheus.Metric) {
			emitStatusExtra(ch, m)
			emitDiagnostics(ch, m)
		})
		if len(got) != 0 {
			t.Fatalf("%s: emitted %v, want nothing", name, got)
		}
	}
}

func TestEmitDiagnostics(t *testing.T) {
	fd := statusExtraSchema(t)
	passed := statusExtraMessage(t, fd, "Diag", map[string]interface{}{"hardware_self_test": int32(1)})
	got := statusExtraSeries(t, func(ch chan<- prometheus.Metric) { emitDiagnostics(ch, passed) })
	assertSeries(t, got, "hardware_self_test{result=PASSED} value:1")

	unset := statusExtraMessage(t, fd, "Diag", nil)
	got = statusExtraSeries(t, func(ch chan<- prometheus.Metric) { emitDiagnostics(ch, unset) })
	assertSeries(t, got, "hardware_self_test{result=NO_RESULT} value:1")
}

func TestStatusExtraDescsUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, d := range statusExtraDescs {
		if seen[d.String()] {
			t.Fatalf("duplicate desc %s", d)
		}
		seen[d.String()] = true
	}
}

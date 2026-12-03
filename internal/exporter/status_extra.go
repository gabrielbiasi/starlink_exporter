package exporter

import (
	"strconv"
	"strings"

	"github.com/jhump/protoreflect/desc"
	"github.com/jhump/protoreflect/dynamic"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/types/descriptorpb"
)

var (
	dishInitializationDurationSeconds = dishDesc("initialization_duration_seconds", "Seconds after boot at which the dish reached each initialization stage. A stage the dish has not reported is absent.", "stage")
	dishConfigValue                   = dishDesc("config_value", "Numeric and boolean dish config settings. Booleans are 0 or 1.", "setting")
	dishConfigMode                    = dishDesc("config_mode", "Enum dish config settings. Value is 1 for the active value.", "setting", "value")
	dishMobilityClass                 = dishDesc("mobility_class", "Mobility class of the dish. Value is 1 for the active class.", "class")
	dishConnectedRouters              = dishDesc("connected_routers", "Number of routers the dish reports as connected.")
	dishObstructionMapValid           = dishDesc("obstruction_map_valid", "1 if the dish reports a valid obstruction map.")
	dishPntFilterState                = dishDesc("pnt_filter_state", "Convergence state of the position, navigation and timing filter. Value is 1 for the active state.", "state")
	dishHasSignedCals                 = dishDesc("has_signed_cals", "1 if the dish reports signed calibrations.")
	dishHardwareSelfTest              = dishDesc("hardware_self_test", "Hardware self test result from get_diagnostics. Value is 1 for the reported result.", "result")
)

// statusExtraDescs lists every Desc emitStatusExtra and emitDiagnostics can emit.
var statusExtraDescs = []*prometheus.Desc{
	dishInitializationDurationSeconds,
	dishConfigValue,
	dishConfigMode,
	dishMobilityClass,
	dishConnectedRouters,
	dishObstructionMapValid,
	dishPntFilterState,
	dishHasSignedCals,
	dishHardwareSelfTest,
}

// emitStatusExtra publishes the get_status fields that emitStatus does not cover.
func emitStatusExtra(ch chan<- prometheus.Metric, status *dynamic.Message) {
	if status == nil {
		return
	}
	emitInitializationDurations(ch, child(status, "initialization_duration_seconds"))
	emitConfig(ch, child(status, "config"))
	emitEnumLabel(ch, dishMobilityClass, status, "mobility_class")
	emitRepeatedLength(ch, dishConnectedRouters, status, "connected_routers")
	emitBool(ch, dishObstructionMapValid, child(status, "obstruction_stats"), "map_valid")
	emitEnumLabel(ch, dishPntFilterState, child(status, "gps_stats"), "pnt_filter_convergence_state")
	emitBool(ch, dishHasSignedCals, status, "has_signed_cals")
}

// emitDiagnostics publishes metrics from the get_diagnostics response.
func emitDiagnostics(ch chan<- prometheus.Metric, diag *dynamic.Message) {
	emitEnumLabel(ch, dishHardwareSelfTest, diag, "hardware_self_test")
}

// emitInitializationDurations publishes one series per stage the dish has reached.
// Unset stages are skipped: a zero here means "not reached yet", not "took 0 seconds".
func emitInitializationDurations(ch chan<- prometheus.Metric, durations *dynamic.Message) {
	if durations == nil {
		return
	}
	for _, fd := range durations.GetMessageDescriptor().GetFields() {
		if !isScalar(fd) || fd.GetEnumType() != nil {
			continue
		}
		if v, ok := floatField(durations, fd.GetName()); ok {
			ch <- prometheus.MustNewConstMetric(dishInitializationDurationSeconds, prometheus.GaugeValue, v, fd.GetName())
		}
	}
}

// emitConfig publishes every scalar dish setting. The apply_* fields are request
// masks for dish_set_config, not settings, so they are left out.
func emitConfig(ch chan<- prometheus.Metric, config *dynamic.Message) {
	if config == nil {
		return
	}
	for _, fd := range config.GetMessageDescriptor().GetFields() {
		name := fd.GetName()
		if strings.HasPrefix(name, "apply_") || !isScalar(fd) {
			continue
		}
		if fd.GetEnumType() != nil {
			if value := enumNameOrDefault(config, fd); value != "" {
				ch <- prometheus.MustNewConstMetric(dishConfigMode, prometheus.GaugeValue, 1, name, value)
			}
			continue
		}
		v, ok := scalarOrDefault(config, fd)
		if !ok {
			continue
		}
		if b, isBool := v.(bool); isBool {
			ch <- prometheus.MustNewConstMetric(dishConfigValue, prometheus.GaugeValue, gaugeBool(b), name)
		} else if f, isNum := asFloat(v); isNum {
			ch <- prometheus.MustNewConstMetric(dishConfigValue, prometheus.GaugeValue, f, name)
		}
	}
}

// emitEnumLabel publishes desc with the enum value name as its single label.
func emitEnumLabel(ch chan<- prometheus.Metric, desc *prometheus.Desc, m *dynamic.Message, name string) {
	if m == nil {
		return
	}
	fd := m.GetMessageDescriptor().FindFieldByName(name)
	if fd == nil || fd.IsRepeated() || fd.GetEnumType() == nil {
		return
	}
	if value := enumNameOrDefault(m, fd); value != "" {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1, value)
	}
}

// emitRepeatedLength publishes the element count of a repeated field. An empty
// list is 0; a field the dish schema does not have is skipped.
func emitRepeatedLength(ch chan<- prometheus.Metric, desc *prometheus.Desc, m *dynamic.Message, name string) {
	if m == nil {
		return
	}
	fd := m.GetMessageDescriptor().FindFieldByName(name)
	if fd == nil || !fd.IsRepeated() {
		return
	}
	n, err := m.TryFieldLength(fd)
	if err != nil {
		return
	}
	emit(ch, desc, float64(n))
}

func isScalar(fd *desc.FieldDescriptor) bool {
	return !fd.IsRepeated() && fd.GetMessageType() == nil
}

// implicitPresence reports whether an unset field means "zero value" rather than
// "absent". Proto3 does not put zero values on the wire, so AUTO, STATIONARY and 0
// all arrive as unset fields. Optional and oneof fields track presence explicitly.
func implicitPresence(fd *desc.FieldDescriptor) bool {
	return fd.GetFile().IsProto3() && fd.GetOneOf() == nil
}

// scalarOrDefault returns the field value, or its zero value when the field is
// unset and unset means zero.
func scalarOrDefault(m *dynamic.Message, fd *desc.FieldDescriptor) (interface{}, bool) {
	if m.HasField(fd) {
		v, err := m.TryGetField(fd)
		return v, err == nil
	}
	if !implicitPresence(fd) {
		return nil, false
	}
	switch fd.GetType() {
	case descriptorpb.FieldDescriptorProto_TYPE_BOOL:
		return false, true
	case descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_TYPE_BYTES:
		return nil, false
	default:
		return int32(0), true
	}
}

// enumNameOrDefault returns the enum value name, using the zero value for an unset
// field with implicit presence. Unknown numbers are returned as decimal strings,
// the same as enumName.
func enumNameOrDefault(m *dynamic.Message, fd *desc.FieldDescriptor) string {
	v, ok := scalarOrDefault(m, fd)
	if !ok {
		return ""
	}
	num, ok := asInt32(v)
	if !ok {
		return ""
	}
	if ev := fd.GetEnumType().FindValueByNumber(num); ev != nil {
		return ev.GetName()
	}
	return strconv.Itoa(int(num))
}

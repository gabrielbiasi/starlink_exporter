package exporter

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/jhump/protoreflect/desc"
	"github.com/jhump/protoreflect/dynamic"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

func TestCountSNRCells(t *testing.T) {
	// -1 is no data, 0.9 is the clear threshold itself.
	observed, clearCells := countSNRCells([]float64{-1, -1, 0, 0.5, 0.89, 0.9, 1})
	if observed != 5 || clearCells != 2 {
		t.Fatalf("countSNRCells() = %d observed, %d clear; want 5, 2", observed, clearCells)
	}
	if observed, clearCells := countSNRCells(nil); observed != 0 || clearCells != 0 {
		t.Fatalf("countSNRCells(nil) = %d, %d", observed, clearCells)
	}
}

func TestRenderSNRGridMismatch(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cells      int
		rows, cols int
	}{
		{"short", 5, 2, 3},
		{"long", 7, 2, 3},
		{"zero rows", 0, 0, 3},
		{"negative cols", 6, 2, -3},
		{"oversized", 0, obstructionMapMaxSide + 1, 1},
	} {
		if _, err := renderSNRGrid(make([]float64, tc.cells), tc.rows, tc.cols, 4); err == nil {
			t.Fatalf("%s: renderSNRGrid(%d cells, %dx%d) returned no error", tc.name, tc.cells, tc.rows, tc.cols)
		}
	}
}

func TestRenderSNRGrid(t *testing.T) {
	// 2 rows x 3 cols, row-major:
	//   -1   0   1
	//   0.5  1  -1
	img, err := renderSNRGrid([]float64{-1, 0, 1, 0.5, 1, -1}, 2, 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := img.Bounds(), image.Rect(0, 0, 12, 8); got != want {
		t.Fatalf("bounds = %v, want %v", got, want)
	}

	at := func(col, row int) color.NRGBA {
		// Sample the far corner of the cell so a wrong scale is caught.
		return color.NRGBAModel.Convert(img.At(col*4+3, row*4+3)).(color.NRGBA)
	}
	if c := at(0, 0); c.A != 0 {
		t.Fatalf("no-data cell = %v, want transparent", c)
	}
	if c := at(2, 1); c.A != 0 {
		t.Fatalf("no-data cell in row 1 = %v, want transparent", c)
	}
	obstructed, clearCell, mid := at(1, 0), at(2, 0), at(0, 1)
	if obstructed != snrRed || clearCell != snrGreen || mid != snrAmber {
		t.Fatalf("ramp = %v %v %v, want %v %v %v", obstructed, mid, clearCell, snrRed, snrAmber, snrGreen)
	}
	if obstructed == clearCell || obstructed.A != 255 || clearCell.A != 255 {
		t.Fatalf("snr 0 and 1 must be distinct opaque colours, got %v and %v", obstructed, clearCell)
	}
	if at(1, 1) != clearCell {
		t.Fatalf("row 1 col 1 = %v, want %v", at(1, 1), clearCell)
	}

	// Transparency has to survive PNG encoding.
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	decoded, err := png.Decode(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, a := decoded.At(0, 0).RGBA(); a != 0 {
		t.Fatalf("decoded no-data alpha = %d, want 0", a)
	}
	if _, _, _, a := decoded.At(4, 0).RGBA(); a != 0xffff {
		t.Fatalf("decoded observed alpha = %d, want opaque", a)
	}
}

func TestSNRColorClamps(t *testing.T) {
	if snrColor(1.5) != snrGreen || snrColor(0) != snrRed {
		t.Fatalf("snrColor does not clamp: %v %v", snrColor(1.5), snrColor(0))
	}
}

func TestEmitObstructionMap(t *testing.T) {
	m := obstructionMapMessage(t)
	m.SetFieldByName("num_rows", uint32(2))
	m.SetFieldByName("num_cols", uint32(3))
	m.SetFieldByName("min_elevation_deg", float32(10))
	m.SetFieldByName("snr", []float32{-1, 0, 1, 0.5, 1, -1})

	got := collectObstructionMap(t, m)
	want := map[string]float64{
		`starlink_dish_obstruction_map_cells{state="observed"}`:   4,
		`starlink_dish_obstruction_map_cells{state="clear"}`:      2,
		`starlink_dish_obstruction_map_cells{state="obstructed"}`: 2,
		`starlink_dish_obstruction_map_obstructed_ratio`:          0.5,
		`starlink_dish_obstruction_map_min_elevation_deg`:         10,
	}
	if len(got) != len(want) {
		t.Fatalf("metrics = %v, want %v", got, want)
	}
	for name, v := range want {
		if g, ok := got[name]; !ok || g != v {
			t.Fatalf("%s = %v (present %v), want %v; all: %v", name, g, ok, v, got)
		}
	}
}

func TestEmitObstructionMapNothingObserved(t *testing.T) {
	m := obstructionMapMessage(t)
	m.SetFieldByName("snr", []float32{-1, -1})

	got := collectObstructionMap(t, m)
	if _, ok := got["starlink_dish_obstruction_map_obstructed_ratio"]; ok {
		t.Fatalf("ratio must be absent with no observed cells: %v", got)
	}
	if v, ok := got[`starlink_dish_obstruction_map_cells{state="observed"}`]; !ok || v != 0 {
		t.Fatalf("observed = %v (present %v), want 0", v, ok)
	}

	// A nil message emits nothing and must not panic.
	if got := collectObstructionMap(t, nil); len(got) != 0 {
		t.Fatalf("nil message emitted %v", got)
	}
}

func collectObstructionMap(t *testing.T, m *dynamic.Message) map[string]float64 {
	t.Helper()
	described := map[*prometheus.Desc]bool{}
	for _, d := range obstructionMapDescs {
		described[d] = true
	}

	ch := make(chan prometheus.Metric, 16)
	emitObstructionMap(ch, m)
	close(ch)

	got := map[string]float64{}
	for metric := range ch {
		if !described[metric.Desc()] {
			t.Fatalf("%s is not listed in obstructionMapDescs", metric.Desc())
		}
		var pb dto.Metric
		if err := metric.Write(&pb); err != nil {
			t.Fatal(err)
		}
		name := descName(t, metric)
		if len(pb.Label) > 0 {
			labels := make([]string, 0, len(pb.Label))
			for _, l := range pb.Label {
				labels = append(labels, l.GetName()+`="`+l.GetValue()+`"`)
			}
			name += "{" + strings.Join(labels, ",") + "}"
		}
		got[name] = pb.GetGauge().GetValue()
	}
	return got
}

// obstructionMapMessage builds an empty message shaped like the dish's
// DishGetObstructionMapResponse, with the field types the dish uses.
func obstructionMapMessage(t *testing.T) *dynamic.Message {
	t.Helper()
	fieldProto := func(name string, num int32, typ descriptorpb.FieldDescriptorProto_Type, label descriptorpb.FieldDescriptorProto_Label) *descriptorpb.FieldDescriptorProto {
		return &descriptorpb.FieldDescriptorProto{
			Name:   proto.String(name),
			Number: proto.Int32(num),
			Type:   typ.Enum(),
			Label:  label.Enum(),
		}
	}
	optional := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL
	fd, err := desc.CreateFileDescriptor(&descriptorpb.FileDescriptorProto{
		Name:    proto.String("obstruction_map_test.proto"),
		Package: proto.String("test"),
		Syntax:  proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("DishGetObstructionMapResponse"),
			Field: []*descriptorpb.FieldDescriptorProto{
				fieldProto("num_rows", 1, descriptorpb.FieldDescriptorProto_TYPE_UINT32, optional),
				fieldProto("num_cols", 2, descriptorpb.FieldDescriptorProto_TYPE_UINT32, optional),
				fieldProto("snr", 3, descriptorpb.FieldDescriptorProto_TYPE_FLOAT, descriptorpb.FieldDescriptorProto_LABEL_REPEATED),
				fieldProto("min_elevation_deg", 4, descriptorpb.FieldDescriptorProto_TYPE_FLOAT, optional),
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return dynamic.NewMessage(fd.FindMessage("test.DishGetObstructionMapResponse"))
}

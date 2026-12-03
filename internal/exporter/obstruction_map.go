package exporter

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"

	"github.com/jhump/protoreflect/dynamic"
	"github.com/prometheus/client_golang/prometheus"
	log "github.com/sirupsen/logrus"
)

const (
	// obstructionClearSNR is the lowest snr value counted as a clear view. The dish
	// reports each observed cell as 0..1, where 1 is a clear view, and -1 for cells
	// it has no data for yet.
	obstructionClearSNR = 0.9

	// obstructionMapScale is the edge length in pixels of one map cell in the PNG.
	obstructionMapScale = 4

	// obstructionMapMaxSide bounds the grid so a malformed response cannot ask for
	// a huge image. Current firmware sends 123x123.
	obstructionMapMaxSide = 1024
)

var (
	dishObstructionMapCells = dishDesc(
		"obstruction_map_cells",
		"Cells in the dish obstruction map by state: observed has data, clear is observed with snr >= 0.9, obstructed is observed with snr < 0.9. Cells the dish has no data for are not counted.",
		"state",
	)
	dishObstructionMapObstructedRatio = dishDesc(
		"obstruction_map_obstructed_ratio",
		"Fraction of observed obstruction map cells that are obstructed (snr < 0.9). Absent until the dish has observed at least one cell.",
	)
	dishObstructionMapMinElevationDeg = dishDesc(
		"obstruction_map_min_elevation_deg",
		"Minimum elevation covered by the obstruction map, in degrees.",
	)
)

// obstructionMapDescs lists every Desc emitObstructionMap can emit.
var obstructionMapDescs = []*prometheus.Desc{
	dishObstructionMapCells,
	dishObstructionMapObstructedRatio,
	dishObstructionMapMinElevationDeg,
}

// emitObstructionMap publishes cell counts from a dish_get_obstruction_map response.
func emitObstructionMap(ch chan<- prometheus.Metric, m *dynamic.Message) {
	if m == nil {
		return
	}
	emitFloat(ch, dishObstructionMapMinElevationDeg, m, "min_elevation_deg")

	snr, err := floatList(m, "snr")
	if err != nil {
		log.Warnf("obstruction map snr: %s", err)
		return
	}
	observed, clearCells := countSNRCells(snr)
	obstructed := observed - clearCells
	for _, c := range []struct {
		state string
		n     int
	}{
		{"observed", observed},
		{"clear", clearCells},
		{"obstructed", obstructed},
	} {
		ch <- prometheus.MustNewConstMetric(dishObstructionMapCells, prometheus.GaugeValue, float64(c.n), c.state)
	}
	if observed > 0 {
		emit(ch, dishObstructionMapObstructedRatio, float64(obstructed)/float64(observed))
	}
}

// countSNRCells returns how many cells hold data and how many of those are clear.
func countSNRCells(snr []float64) (observed, clearCells int) {
	for _, v := range snr {
		if !snrObserved(v) {
			continue
		}
		observed++
		if v >= obstructionClearSNR {
			clearCells++
		}
	}
	return observed, clearCells
}

// snrObserved reports whether a cell holds data. The dish sends -1 for no data; NaN
// is treated the same way.
func snrObserved(v float64) bool {
	return v >= 0
}

// ObstructionMapPNG fetches the obstruction map from the dish and renders it as a PNG.
func (e *Exporter) ObstructionMapPNG(ctx context.Context) ([]byte, error) {
	m, err := e.obstructionMap(ctx)
	if err != nil {
		return nil, err
	}

	snr, err := floatList(m, "snr")
	if err != nil {
		return nil, fmt.Errorf("obstruction map: %w", err)
	}
	rows, _ := floatField(m, "num_rows")
	cols, _ := floatField(m, "num_cols")
	img, err := renderSNRGrid(snr, int(rows), int(cols), obstructionMapScale)
	if err != nil {
		return nil, fmt.Errorf("obstruction map: %w", err)
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("encode obstruction map: %w", err)
	}
	return buf.Bytes(), nil
}

// obstructionMap asks the dish for its map. It holds e.mu only for the dish call, so
// rendering does not delay a metrics scrape.
func (e *Exporter) obstructionMap(ctx context.Context) (*dynamic.Message, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()

	if e.method == nil {
		if err := e.resolve(ctx); err != nil {
			return nil, fmt.Errorf("dish unreachable: %w", err)
		}
	}
	m, err := e.call(ctx, "dish_get_obstruction_map")
	if err != nil {
		return nil, fmt.Errorf("dish_get_obstruction_map failed: %w", err)
	}
	return m, nil
}

// renderSNRGrid draws a row-major snr grid with each cell scale x scale pixels.
// Cells without data are fully transparent so the image sits on a dark dashboard;
// observed cells are opaque on a red (snr 0, obstructed) to amber to green (snr 1,
// clear) ramp.
//
// Row 0 is at the top and column 0 at the left, exactly as the dish sends the grid.
// That is the dish's own reference frame: the image is not rotated to compass north.
func renderSNRGrid(snr []float64, rows, cols, scale int) (image.Image, error) {
	if rows <= 0 || cols <= 0 || scale <= 0 {
		return nil, fmt.Errorf("invalid grid %dx%d at scale %d", rows, cols, scale)
	}
	if rows > obstructionMapMaxSide || cols > obstructionMapMaxSide {
		return nil, fmt.Errorf("grid %dx%d exceeds %d cells per side", rows, cols, obstructionMapMaxSide)
	}
	if len(snr) != rows*cols {
		return nil, fmt.Errorf("snr has %d cells, want %d for a %dx%d grid", len(snr), rows*cols, rows, cols)
	}

	// A new NRGBA image is all zero, which is fully transparent.
	img := image.NewNRGBA(image.Rect(0, 0, cols*scale, rows*scale))
	for i, v := range snr {
		if !snrObserved(v) {
			continue
		}
		c := snrColor(v)
		x0, y0 := (i%cols)*scale, (i/cols)*scale
		for y := y0; y < y0+scale; y++ {
			for x := x0; x < x0+scale; x++ {
				img.SetNRGBA(x, y, c)
			}
		}
	}
	return img, nil
}

var (
	snrRed   = color.NRGBA{R: 220, G: 53, B: 69, A: 255}
	snrAmber = color.NRGBA{R: 255, G: 193, B: 7, A: 255}
	snrGreen = color.NRGBA{R: 46, G: 204, B: 113, A: 255}
)

// snrColor maps an observed snr value to the ramp. Values outside 0..1 are clamped.
func snrColor(v float64) color.NRGBA {
	switch {
	case v <= 0:
		return snrRed
	case v >= 1:
		return snrGreen
	case v < 0.5:
		return mixNRGBA(snrRed, snrAmber, v*2)
	default:
		return mixNRGBA(snrAmber, snrGreen, (v-0.5)*2)
	}
}

func mixNRGBA(a, b color.NRGBA, t float64) color.NRGBA {
	mix := func(x, y uint8) uint8 {
		return uint8(float64(x) + (float64(y)-float64(x))*t + 0.5)
	}
	return color.NRGBA{R: mix(a.R, b.R), G: mix(a.G, b.G), B: mix(a.B, b.B), A: 255}
}

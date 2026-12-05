// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"math"
	"testing"
	"time"
)

var calT0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// quantizedRows builds 200 $0.10 requests 2 s apart; the pct reading rises one
// point every five requests, plus jump after index jumpAt (jumpAt 0 = none).
func quantizedRows(jumpAt int, jump float64) []calibrationRow {
	rows := make([]calibrationRow, 0, 200)
	for i := 0; i < 200; i++ {
		end := calT0.Add(time.Duration(2*i) * time.Second)
		pct := float64(i / 5)
		if jumpAt > 0 && i > jumpAt {
			pct += jump
		}
		rows = append(rows, calibrationRow{
			Start: end.Add(-time.Second), End: end, USD: 0.10, Priced: true,
			HasReading: true, Pct: pct,
		})
	}
	return rows
}

func TestCalibrateCreditReadings(t *testing.T) {
	var readings []calibrationReading
	var rows []calibrationRow
	for n := 0; n <= 10; n++ {
		at := calT0.Add(time.Duration(n) * 10 * time.Minute)
		readings = append(readings, calibrationReading{At: at, Value: float64(n)})
		if n >= 1 {
			// created exactly at the reading time: belongs to (t(n-1), t(n)]
			rows = append(rows, calibrationRow{Start: at, End: at, USD: 2, Priced: true})
		}
	}
	got := calibrateReadings(readings, rows, 0, creditCalibrationGap, false)
	if math.Abs(got.Factor()-0.5) > 1e-9 {
		t.Fatalf("factor = %v, want 0.5 (%+v)", got.Factor(), got)
	}
	if !got.Established {
		t.Fatalf("want established: %+v", got)
	}
	if got.FirstPct != 0 || got.LastPct != 10 || got.TotalUSD != 20 {
		t.Fatalf("first/last/total = %v/%v/%v", got.FirstPct, got.LastPct, got.TotalUSD)
	}
}

func TestCalibrateQuantized(t *testing.T) {
	got := calibrateWindow(quantizedRows(0, 0), 0)
	if math.Abs(got.Factor()-2.0) > 0.1 {
		t.Fatalf("factor = %v, want ~2.0 (%+v)", got.Factor(), got)
	}
	if !got.Established {
		t.Fatalf("want established: %+v", got)
	}
}

func TestCalibrateOutsideUseDropped(t *testing.T) {
	got := calibrateWindow(quantizedRows(100, 6), 2)
	if got.DroppedDeltaPct < 6 {
		t.Fatalf("dropped = %v, want >= 6", got.DroppedDeltaPct)
	}
	if math.Abs(got.Factor()-2.0) > 0.1 {
		t.Fatalf("factor = %v, want ~2.0 (%+v)", got.Factor(), got)
	}
}

func TestCalibrateGapBreaksSegment(t *testing.T) {
	rows := []calibrationRow{
		{Start: calT0, End: calT0, USD: 10, Priced: true, HasReading: true, Pct: 10},
		{Start: calT0.Add(30 * time.Minute), End: calT0.Add(30 * time.Minute), USD: 10, Priced: true, HasReading: true, Pct: 30},
	}
	got := calibrateWindow(rows, 0)
	if got.SumUSD != 0 || got.SumDeltaPct != 0 || got.DroppedDeltaPct != 0 {
		t.Fatalf("gap pair must contribute nothing: %+v", got)
	}
}

func TestCalibrateUnpricedBreaksSegment(t *testing.T) {
	rows := []calibrationRow{
		{Start: calT0, End: calT0, USD: 3, Priced: true, HasReading: true, Pct: 10},
		{Start: calT0.Add(time.Minute), End: calT0.Add(time.Minute), Priced: false},
		{Start: calT0.Add(2 * time.Minute), End: calT0.Add(2 * time.Minute), USD: 3, Priced: true, HasReading: true, Pct: 14},
	}
	got := calibrateWindow(rows, 0)
	if got.SumUSD != 0 || got.SumDeltaPct != 0 {
		t.Fatalf("unpriced row must break the segment: %+v", got)
	}
	if got.TotalUSD != 6 {
		t.Fatalf("TotalUSD = %v, want 6", got.TotalUSD)
	}
}

func TestCalibrateFallingPctNoNegative(t *testing.T) {
	var rows []calibrationRow
	for i, p := range []float64{40, 38, 39} {
		at := calT0.Add(time.Duration(i) * time.Minute)
		rows = append(rows, calibrationRow{Start: at, End: at, USD: 1, Priced: true, HasReading: true, Pct: p})
	}
	got := calibrateWindow(rows, 0)
	if got.SumDeltaPct < 0 || got.Factor() < 0 {
		t.Fatalf("negative result: %+v", got)
	}
	if got.SumDeltaPct != 1 {
		t.Fatalf("SumDeltaPct = %v, want 1 (only the 38->39 rise)", got.SumDeltaPct)
	}
}

func TestCalibrateTooLittleEvidence(t *testing.T) {
	var rows []calibrationRow
	for i := 0; i < 20; i++ {
		at := calT0.Add(time.Duration(i) * time.Minute)
		rows = append(rows, calibrationRow{Start: at, End: at, USD: 0.1, Priced: true, HasReading: true, Pct: float64(i)})
	}
	got := calibrateWindow(rows, 0)
	if got.TotalUSD < 1.99 || got.TotalUSD > 2.01 {
		t.Fatalf("TotalUSD = %v", got.TotalUSD)
	}
	if got.Established {
		t.Fatalf("$2 must not establish: %+v", got)
	}
}

func TestCalibrateStartOrdering(t *testing.T) {
	rows := []calibrationRow{
		{Start: calT0, End: calT0.Add(time.Second), USD: 0.1, Priced: true, HasReading: true, Pct: 10},
		// long request: starts before reading b, ends after it
		{Start: calT0.Add(time.Minute), End: calT0.Add(12 * time.Minute), USD: 2, Priced: true},
		{Start: calT0.Add(5 * time.Minute), End: calT0.Add(5*time.Minute + time.Second), USD: 0.1, Priced: true, HasReading: true, Pct: 14},
	}
	got := calibrateWindow(rows, 0)
	if math.Abs(got.SumUSD-2.1) > 1e-9 || got.SumDeltaPct != 4 {
		t.Fatalf("start ordering: %+v", got)
	}
}

func TestCalibrateFamilyOtherExcludedFromReadings(t *testing.T) {
	rows := []calibrationRow{
		{Start: calT0, End: calT0, USD: 1, Priced: true, HasReading: true, Pct: 10},
		{Start: calT0.Add(time.Minute), End: calT0.Add(time.Minute), USD: 1, Priced: true, HasReading: true, Pct: 99, FamilyOther: true},
		{Start: calT0.Add(2 * time.Minute), End: calT0.Add(2 * time.Minute), USD: 1, Priced: true, HasReading: true, Pct: 12},
	}
	got := calibrateWindow(rows, 0)
	if got.SumUSD != 2 || got.SumDeltaPct != 2 {
		t.Fatalf("family-other usd belongs to the segment, its pct does not: %+v", got)
	}
	if got.FirstPct != 10 || got.LastPct != 12 {
		t.Fatalf("first/last = %v/%v", got.FirstPct, got.LastPct)
	}
}

func TestCalibrateNonFiniteInputSkipped(t *testing.T) {
	clean := quantizedRows(0, 0)
	dirty := append([]calibrationRow(nil), clean...)
	dirty = append(dirty,
		calibrationRow{Start: calT0.Add(time.Second), End: calT0.Add(time.Second), USD: math.NaN(), Priced: true},
		calibrationRow{Start: calT0.Add(3 * time.Second), End: calT0.Add(3 * time.Second), USD: math.Inf(1), Priced: true},
		calibrationRow{Start: calT0.Add(5 * time.Second), End: calT0.Add(5 * time.Second), USD: 0.1, Priced: true, HasReading: true, Pct: math.NaN()},
		calibrationRow{Start: calT0.Add(7 * time.Second), End: calT0.Add(7 * time.Second), USD: 0.1, Priced: true, HasReading: true, Pct: math.Inf(1)},
	)
	want := calibrateWindow(clean, 0)
	got := calibrateWindow(dirty, 0)
	for _, v := range []float64{got.SumDeltaPct, got.SumUSD, got.DroppedDeltaPct, got.FirstPct, got.LastPct, got.TotalUSD, got.Factor()} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("non-finite result: %+v", got)
		}
	}
	if math.Abs(got.Factor()-want.Factor()) > 0.1 {
		t.Fatalf("factor drifted: got %v want %v", got.Factor(), want.Factor())
	}
}

func TestCalibrateDoesNotMutateInput(t *testing.T) {
	rows := quantizedRows(0, 0)
	rows[0], rows[5] = rows[5], rows[0]
	snapshot := append([]calibrationRow(nil), rows...)
	calibrateWindow(rows, 0)
	for i := range rows {
		if rows[i] != snapshot[i] {
			t.Fatalf("row %d mutated", i)
		}
	}
}

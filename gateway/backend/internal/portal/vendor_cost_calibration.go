// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"math"
	"sort"
	"time"
)

// Calibration learns, per subscription account and usage window, the factor
// k = window percentage points per USD of API-equivalent (spec §5.5, §5.6).
// It is pure: Task 11 feeds it rows from the store and prices rows with it.

const (
	// windowReadingAtStart says the vendor's window reading, taken from the
	// response headers, reflects the state at the request START (headers precede
	// a stream's output), so a row is ordered by its Start time.
	// VERIFY-LIVE (spec §5.4): this is an assumption until checked against a
	// live vendor; flipping it orders rows by End and flips segment membership.
	windowReadingAtStart = true
	// calibrationGap is the longest span between two readings that still forms
	// a segment; a longer one may hide unrelated use.
	calibrationGap = 10 * time.Minute
	// calibrationOutlierR drops a rise larger than R times what kPrev predicts
	// (floor of one point), treating it as use outside the gateway.
	calibrationOutlierR = 3.0
	// calibrationMinUSD and calibrationMinDelta are the evidence needed before
	// a factor counts as established. The delta is in percentage points
	// (window) or credits (credit plans).
	calibrationMinUSD   = 5.0
	calibrationMinDelta = 3.0
	// creditCalibrationGap is the segment gap for credit-plan pull readings.
	creditCalibrationGap = 20 * time.Minute
)

// calibrationReading is one vendor reading at a point in time.
type calibrationReading struct {
	At    time.Time
	Value float64
}

// calibrationRow is one usage row as the engine sees it.
type calibrationRow struct {
	Start, End time.Time // Start = End - latency
	USD        float64
	Priced     bool
	// HasReading is set by Task 11 only when the row carries a usable window
	// reading: the account is present, pct >= 0 and reset_at != nil. Mapping
	// usage events to rows is Task 11's job, not the engine's.
	HasReading  bool
	Pct         float64
	FamilyOther bool // model-specific limit family: excluded from readings, USD still counts
}

// windowCalibration is the evidence gathered from one run.
type windowCalibration struct {
	SumDeltaPct, SumUSD, DroppedDeltaPct float64
	FirstPct, LastPct, TotalUSD          float64
	Established                          bool
}

// Factor is the learned points per USD; 0 when no spend was attributed.
func (c windowCalibration) Factor() float64 {
	if c.SumUSD == 0 {
		return 0
	}
	return c.SumDeltaPct / c.SumUSD
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// calibrateWindow derives the readings from the rows (HasReading and not
// FamilyOther) and calibrates with the window gap.
func calibrateWindow(rows []calibrationRow, kPrev float64) windowCalibration {
	var readings []calibrationReading
	for _, r := range rows {
		if !r.HasReading || r.FamilyOther {
			continue
		}
		at := r.End
		if windowReadingAtStart {
			at = r.Start
		}
		readings = append(readings, calibrationReading{At: at, Value: r.Pct})
	}
	return calibrateReadings(readings, rows, kPrev, calibrationGap, windowReadingAtStart)
}

// calibrateReadings is the shared core. A reading's time is its At; a row's
// time is Start when readingAtStart, else End. Segment (a, b) holds the rows
// with t in [t(a), t(b)) at start, (t(a), t(b)] otherwise. Credit plans pass
// pull readings, creditCalibrationGap and readingAtStart false. Inputs are
// not mutated; non-finite USD counts as unpriced (breaks the segment);
// non-finite readings are skipped.
func calibrateReadings(readings []calibrationReading, rows []calibrationRow, kPrev float64, gap time.Duration, readingAtStart bool) windowCalibration {
	var out windowCalibration
	rs := newCalibrationRows(rows, readingAtStart)
	out.TotalUSD = rs.totalUSD
	rd := sortedReadings(readings)
	if len(rd) > 0 {
		out.FirstPct = rd[0].Value
		out.LastPct = rd[len(rd)-1].Value
	}
	for i := 1; i < len(rd); i++ {
		a, b := rd[i-1], rd[i]
		if b.At.Sub(a.At) > gap {
			continue
		}
		usd, priced := rs.segmentUSD(a.At, b.At)
		if !priced {
			continue
		}
		out.addSegment(math.Max(0, b.Value-a.Value), usd, kPrev)
	}
	out.Established = out.SumUSD >= calibrationMinUSD && out.SumDeltaPct >= calibrationMinDelta
	return out
}

// calibrationRows are the rows in time order with prefix sums of their spend
// and of their unpriced count, so a segment's spend is one subtraction.
type calibrationRows struct {
	rows     []calibrationRow
	usdSum   []float64
	unpriced []int
	totalUSD float64
	atStart  bool
}

// newCalibrationRows sorts a copy of rows by their time; a row without a
// finite price counts as unpriced (it breaks its segment).
func newCalibrationRows(rows []calibrationRow, atStart bool) calibrationRows {
	c := calibrationRows{rows: make([]calibrationRow, 0, len(rows)), atStart: atStart}
	for _, r := range rows {
		if !r.Priced || !finite(r.USD) {
			// a non-finite price is no price: the row breaks its segment
			r.Priced, r.USD = false, 0
		}
		c.rows = append(c.rows, r)
	}
	sort.SliceStable(c.rows, func(i, j int) bool { return c.time(c.rows[i]).Before(c.time(c.rows[j])) })
	c.usdSum = make([]float64, len(c.rows)+1)
	c.unpriced = make([]int, len(c.rows)+1)
	for i, r := range c.rows {
		c.usdSum[i+1] = c.usdSum[i] + r.USD
		c.unpriced[i+1] = c.unpriced[i]
		if !r.Priced {
			c.unpriced[i+1]++
		} else {
			c.totalUSD += r.USD
		}
	}
	return c
}

// time is a row's time: Start when readings reflect the request start, else
// End.
func (c calibrationRows) time(r calibrationRow) time.Time {
	if c.atStart {
		return r.Start
	}
	return r.End
}

// bound is the first index with t >= x (inclusive) or t > x (after).
func (c calibrationRows) bound(x time.Time, after bool) int {
	return sort.Search(len(c.rows), func(i int) bool {
		t := c.time(c.rows[i])
		if after {
			return t.After(x)
		}
		return !t.Before(x)
	})
}

// segmentUSD is the spend of the rows between readings at a and b: [a, b)
// when readings reflect the start, (a, b] otherwise. priced is false when
// one of those rows has no price.
func (c calibrationRows) segmentUSD(a, b time.Time) (usd float64, priced bool) {
	lo, hi := c.bound(a, !c.atStart), c.bound(b, !c.atStart)
	// readings are sorted by time, so lo <= hi
	if c.unpriced[hi]-c.unpriced[lo] > 0 {
		return 0, false
	}
	return c.usdSum[hi] - c.usdSum[lo], true
}

// sortedReadings drops non-finite readings and sorts the rest by time; ties
// on At break by Value so permuted input gives the same result.
func sortedReadings(readings []calibrationReading) []calibrationReading {
	rd := make([]calibrationReading, 0, len(readings))
	for _, r := range readings {
		if finite(r.Value) {
			rd = append(rd, r)
		}
	}
	sort.SliceStable(rd, func(i, j int) bool {
		if !rd[i].At.Equal(rd[j].At) {
			return rd[i].At.Before(rd[j].At)
		}
		return rd[i].Value < rd[j].Value
	})
	return rd
}

// addSegment counts one segment's rise d against its gateway spend usd, or
// drops the rise as outside use.
func (c *windowCalibration) addSegment(d, usd, kPrev float64) {
	if usd == 0 && d == 0 {
		return
	}
	// Outlier rule: a rise above max(1 point, R * kPrev * USD) is outside
	// use. With kPrev == 0 (no established factor yet) the rule is off and
	// only the zero-USD rule below drops segments; the literal reading
	// would drop every rise over one point in an account's first window.
	if kPrev > 0 && d > math.Max(1, calibrationOutlierR*kPrev*usd) {
		c.DroppedDeltaPct += d
		return
	}
	if usd == 0 { // a rise with no gateway spend is outside use
		c.DroppedDeltaPct += d
		return
	}
	c.SumDeltaPct += d
	c.SumUSD += usd
}

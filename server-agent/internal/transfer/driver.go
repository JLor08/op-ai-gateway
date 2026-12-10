// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"context"
	"encoding/json"
	"log/slog"
	"op-ai-server-agent/internal/gwapi"
	"sync"
	"unicode/utf8"
)

// Driver is the agent's one transfer-document object: Sync loads the desired
// document (a pushed one, else over HTTP) and applies it to every consumer;
// Report merges the consumers' upward state.
type Driver struct {
	src       *GatewaySource
	gate      func(context.Context) bool
	consumers []Consumer

	syncMu  sync.Mutex
	applied bool // the held document has reached the consumers at least once
}

// NewDriver builds a Driver. gate says whether the gateway declares
// GatewayFeature; while it does not, Sync fetches and applies nothing. A nil
// gate never opens.
func NewDriver(src *GatewaySource, gate func(context.Context) bool, consumers ...Consumer) *Driver {
	return &Driver{src: src, gate: gate, consumers: consumers}
}

// Sync reconciles once. pushed, when non-empty, is a WS-delivered document
// consumed without a round trip; nil means fetch over HTTP. The document is
// applied when it changed or has never been applied in this process -- the
// source seeds its etag from the disk cache, so "unchanged" alone would never
// hand a cached document to the consumers after a restart.
func (d *Driver) Sync(ctx context.Context, pushed json.RawMessage) {
	if d == nil || d.src == nil {
		return
	}
	d.syncMu.Lock()
	defer d.syncMu.Unlock()

	if d.gate == nil || !d.gate(ctx) {
		return
	}
	var (
		doc     Document
		changed bool
		err     error
	)
	if len(pushed) > 0 {
		doc, changed, err = d.src.ApplyPushed(pushed)
		if err != nil {
			slog.Warn("transfer: pushed transfer document could not be parsed; keeping current document")
		}
	} else {
		doc, changed, err = d.src.Load(ctx)
		if err != nil {
			// Load reports every fetch problem as a nil error today; this
			// keeps a future error from being mislabelled as a bad push.
			slog.Warn("transfer: transfer document could not be loaded from the gateway; keeping current document")
		}
	}
	if !d.src.Held() {
		// No document has ever been held (no cache, no 200, no valid push):
		// the zero Document is not desired state, and a consumer treating its
		// first Apply as authoritative could discard in-progress work.
		return
	}
	if !changed && d.applied {
		return
	}
	for _, c := range d.consumers {
		c.Apply(doc)
	}
	d.applied = true
}

// Applied reports whether any document has been applied to the consumers.
func (d *Driver) Applied() bool {
	if d == nil {
		return false
	}
	d.syncMu.Lock()
	defer d.syncMu.Unlock()
	return d.applied
}

// Report merges every consumer's report and marshals it; false when it is
// empty. The consumers' mirror lists are concatenated into one mirror part,
// present only when one of them holds an entry.
func (d *Driver) Report() (json.RawMessage, bool) {
	if d == nil {
		return nil, false
	}
	merged := Report{Jobs: []JobReport{}}
	var mirror MirrorReport
	for _, c := range d.consumers {
		r := c.Report()
		merged.Jobs = append(merged.Jobs, r.Jobs...)
		merged.HFLists = append(merged.HFLists, r.HFLists...)
		if m := r.Mirror; m != nil {
			mirror.Prefill = append(mirror.Prefill, m.Prefill...)
			mirror.Fills = append(mirror.Fills, m.Fills...)
			mirror.CacheDeletes = append(mirror.CacheDeletes, m.CacheDeletes...)
			mirror.CacheLists = append(mirror.CacheLists, m.CacheLists...)
		}
	}
	if len(mirror.Prefill) > 0 || len(mirror.Fills) > 0 || len(mirror.CacheDeletes) > 0 || len(mirror.CacheLists) > 0 {
		normalizeMirrorReport(&mirror)
		merged.Mirror = &mirror
	}
	if len(merged.Jobs) == 0 && len(merged.HFLists) == 0 && merged.Mirror == nil {
		return nil, false
	}
	raw, err := marshalReport(merged)
	if err != nil {
		slog.Debug("transfer: marshal report failed")
		return nil, false
	}
	return raw, true
}

// Bounds of one marshalled report. A report travels as ONE transfer_report
// frame (or POST body), which the gateway reads with a limit of
// gwapi.MaxWSFrameBytes; a frame over it fails the read and closes the
// connection every other frame rides too. A scripted job carries a script log
// of up to 16 KiB, and encoding/json writes a control byte or one of < > & as
// six bytes (\u00XX), so a report with many scripted jobs (up to
// max_concurrent_transfers, 16, plus outcomes not yet acknowledged) can pass
// the limit on its logs alone.
const (
	// reportFrameEnvelopeBytes reserves the {"type":"transfer_report",
	// "data":...} wrapper the WebSocket sender puts around a report.
	reportFrameEnvelopeBytes = 64
	maxReportBytes           = int(gwapi.MaxWSFrameBytes) - reportFrameEnvelopeBytes
	// scriptLogEscapeBytes is the most one byte of a log costs in JSON.
	scriptLogEscapeBytes = 6
	// scriptLogFieldBytes is what a non-empty log adds besides its text:
	// ,"script_log":"" with room to spare.
	scriptLogFieldBytes = 32
)

// marshalReport marshals r. A report over maxReportBytes has every script log
// cut to an equal share of the room the report leaves without them, counting
// each byte at its worst JSON cost, so the result fits whatever the logs hold
// (unless the report is too large without any log). A log is cut from the
// front: its tail, the end of the output, is kept.
func marshalReport(r Report) (json.RawMessage, error) {
	raw, err := json.Marshal(r)
	if err != nil || len(raw) <= maxReportBytes {
		return raw, err
	}
	bare := Report{Jobs: make([]JobReport, len(r.Jobs)), HFLists: r.HFLists, Mirror: r.Mirror}
	logs := 0
	for i, j := range r.Jobs {
		if j.ScriptLog != "" {
			logs++
			j.ScriptLog = ""
		}
		bare.Jobs[i] = j
	}
	if logs == 0 {
		return raw, nil
	}
	base, err := json.Marshal(bare)
	if err != nil {
		return nil, err
	}
	keep := max((maxReportBytes-len(base))/logs-scriptLogFieldBytes, 0) / scriptLogEscapeBytes
	for i := range bare.Jobs {
		bare.Jobs[i].ScriptLog = tailRunes(r.Jobs[i].ScriptLog, keep)
	}
	return json.Marshal(bare)
}

// tailRunes returns the last n bytes of s at most, starting at a rune
// boundary.
func tailRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}

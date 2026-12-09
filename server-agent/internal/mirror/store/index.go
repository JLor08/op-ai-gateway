package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"
)

// The per-source index is an append-only journal at index/<source>.jsonl:
// one JSON record per line, "put" (the full entry) or "del". Every append is
// fsynced. Replay skips (and logs) every line that is not a valid record: a
// crash tears at most the last append, and a corrupt record costs only its
// own entry. The journal is compacted to one put per
// entry at Open, at Close and when it grows well past the entry count;
// compaction writes a temp file, fsyncs it and renames it over the journal.

const (
	opPut = "put"
	opDel = "del"

	journalExt = ".jsonl"
	compactExt = ".jsonl.tmp"

	// compactSlack is how many records beyond twice the entry count a
	// journal may hold before it is compacted.
	compactSlack = 1024
	// maxRecord bounds one journal line.
	maxRecord = 1 << 20
)

var errRecordTooLarge = errors.New("mirror store: index record too large")

// sourceIndex is one source's entries and its open journal.
type sourceIndex struct {
	name    string
	entries map[string]*Entry
	journal *os.File // append handle; nil until the first append
	records int      // records in the journal file
	dirty   bool     // LastAccess changed since the journal was last written
}

type record struct {
	Op         string            `json:"op"`
	Key        string            `json:"key"`
	SHA256     string            `json:"sha256,omitempty"`
	Size       int64             `json:"size,omitempty"`
	Kind       string            `json:"kind,omitempty"`
	Origin     string            `json:"origin,omitempty"`
	FetchedAt  time.Time         `json:"fetched_at,omitzero"`
	LastAccess time.Time         `json:"last_access,omitzero"`
	Meta       map[string]string `json:"meta,omitempty"`
}

// The persisted names of Kind and Origin; the numeric values never reach disk.
var (
	kindNames   = [...]string{KindArtifact: "artifact", KindMeta: "meta"}
	originNames = [...]string{OriginOnDemand: "on_demand", OriginPrefill: "prefill", OriginSync: "sync"}
)

func putRecord(e *Entry) record {
	return record{
		Op: opPut, Key: e.Key, SHA256: e.SHA256, Size: e.Size,
		Kind: kindNames[e.Kind], Origin: originNames[e.Origin],
		FetchedAt: e.FetchedAt, LastAccess: e.LastAccess, Meta: e.Meta,
	}
}

// entry converts a put record back; ok is false for a malformed record.
func (r *record) entry(source string) (*Entry, bool) {
	kind, ok1 := indexOf(kindNames[:], r.Kind)
	origin, ok2 := indexOf(originNames[:], r.Origin)
	if !ok1 || !ok2 || r.Key == "" || !validHash(r.SHA256) || r.Size < 0 {
		return nil, false
	}
	return &Entry{
		Source: source, Key: r.Key, SHA256: r.SHA256, Size: r.Size,
		Kind: Kind(kind), Origin: Origin(origin),
		FetchedAt: r.FetchedAt, LastAccess: r.LastAccess, Meta: r.Meta,
	}, true
}

func indexOf(names []string, name string) (int, bool) {
	for i, n := range names {
		if n == name {
			return i, true
		}
	}
	return 0, false
}

func journalPath(source string) string { return indexDir + "/" + source + journalExt }

// source returns the index of name, creating an empty one. Called with s.mu
// held and name validated.
func (s *Store) source(name string) *sourceIndex {
	src := s.sources[name]
	if src == nil {
		src = &sourceIndex{name: name, entries: map[string]*Entry{}}
		s.sources[name] = src
	}
	return src
}

// loadIndexes replays every journal under index/. Anything else there (an
// interrupted compaction's temp file, a foreign file) is removed.
func (s *Store) loadIndexes() error {
	files, err := readDir(s.root, indexDir)
	if err != nil {
		return err
	}
	for _, f := range files {
		name := f.Name()
		source, isJournal := strings.CutSuffix(name, journalExt)
		if !isJournal || !validSource(source) || !f.Type().IsRegular() {
			if err := s.root.RemoveAll(indexDir + "/" + name); err != nil {
				return err
			}
			continue
		}
		if err := s.replay(s.source(source)); err != nil {
			return err
		}
	}
	return nil
}

// replay applies src's journal to src.entries, skipping lines that are not
// valid records.
func (s *Store) replay(src *sourceIndex) error {
	f, err := openRegular(s.root, journalPath(src.name))
	if err != nil {
		return err
	}
	defer f.Close()
	rd := bufio.NewReader(f)
	skipped := 0
	for {
		line, err := rd.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if applyRecord(src, line) {
				src.records++
			} else {
				skipped++
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	if skipped > 0 {
		s.skipped += skipped
		slog.Warn("mirror store: skipped corrupt index records", "source", src.name, "records", skipped)
	}
	return nil
}

// applyRecord applies one journal line to src and reports whether it was a
// valid record. A line that is not (a torn tail, a corrupt record) is skipped;
// a blob only it named becomes an orphan and is deleted, never adopted.
func applyRecord(src *sourceIndex, line []byte) bool {
	if len(line) > maxRecord {
		return false
	}
	var r record
	if err := json.Unmarshal(line, &r); err != nil {
		return false
	}
	switch r.Op {
	case opPut:
		e, ok := r.entry(src.name)
		if !ok {
			return false
		}
		src.entries[e.Key] = e
	case opDel:
		if r.Key == "" {
			return false
		}
		delete(src.entries, r.Key)
	default:
		return false
	}
	return true
}

// appendRecords appends recs to src's journal and fsyncs it. If the append
// fails, the journal is rewritten from memory (which the caller has not
// changed yet), so the half-written record is not left behind. Called with s.mu
// held.
func (s *Store) appendRecords(src *sourceIndex, recs ...record) error {
	var buf bytes.Buffer
	for i := range recs {
		if err := appendLine(&buf, &recs[i]); err != nil {
			return err
		}
	}
	err := s.writeJournal(src, buf.Bytes())
	if err != nil {
		_ = s.compact(src)
		return err
	}
	src.records += len(recs)
	if src.records > 2*len(src.entries)+compactSlack {
		// Best effort: a failed compaction leaves the valid journal in place.
		_ = s.compact(src)
	}
	return nil
}

// appendLine marshals r as one journal line. A record replay could not read
// back is refused rather than written.
func appendLine(buf *bytes.Buffer, r *record) error {
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(line) >= maxRecord {
		return errRecordTooLarge
	}
	buf.Write(line)
	buf.WriteByte('\n')
	return nil
}

func (s *Store) writeJournal(src *sourceIndex, b []byte) error {
	if src.journal == nil {
		f, err := s.root.OpenFile(journalPath(src.name), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		src.journal = f
	}
	if _, err := src.journal.Write(b); err != nil {
		return err
	}
	return src.journal.Sync()
}

// compact rewrites src's journal as one put per entry, in key order. Called
// with s.mu held.
func (s *Store) compact(src *sourceIndex) error {
	keys := make([]string, 0, len(src.entries))
	for k := range src.entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var buf bytes.Buffer
	for _, k := range keys {
		r := putRecord(src.entries[k])
		if err := appendLine(&buf, &r); err != nil {
			return err
		}
	}
	tmp := indexDir + "/" + src.name + compactExt
	if err := writeSynced(s.root, tmp, buf.Bytes()); err != nil {
		_ = s.root.Remove(tmp)
		return err
	}
	if src.journal != nil {
		_ = src.journal.Close()
		src.journal = nil
	}
	if err := s.root.Rename(tmp, journalPath(src.name)); err != nil {
		_ = s.root.Remove(tmp)
		return err
	}
	syncDir(s.root, indexDir)
	src.records = len(keys)
	src.dirty = false
	return nil
}

// writeSynced writes b to a new file name below root and fsyncs it.
func writeSynced(root *os.Root, name string, b []byte) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if serr := f.Sync(); err == nil {
		err = serr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (s *Store) closeJournals() {
	for _, src := range s.sources {
		if src.journal != nil {
			_ = src.journal.Close()
			src.journal = nil
		}
	}
}

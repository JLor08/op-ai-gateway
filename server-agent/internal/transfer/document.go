// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package transfer carries the gateway's per-agent transfer document: the
// desired state of upload sessions, Hugging Face list requests, Hugging Face
// imports and package deletes, copy grants, and a copy target's copies and
// installed-package deletes. It is delivered like
// the runtime-config document -- a WebSocket push, an HTTP poll backstop and an
// on-disk cache -- and the agent reports progress and results upward in a
// Report. This package only moves the document and the report; the consumers
// that act on it (the storage server first) implement Consumer.
//
// The JSON names below are a contract with the gateway, which mirrors them
// byte for byte. Error messages that travel in a report are short English
// diagnostics and never contain a path, URL or token.
package transfer

import (
	"encoding/json"
	"op-ai-server-agent/internal/pkgfmt"
	"time"
)

// GatewayFeature is the gateway-declared feature that says the gateway derives
// and serves the transfer document and ingests transfer reports. Nothing is
// fetched or applied while it is not declared.
const GatewayFeature = "storage_transfers"

// Job phases, as reported in JobReport.Phase.
const (
	PhaseQueued       = "queued"
	PhaseTransferring = "transferring"
	PhaseVerifying    = "verifying"
	PhaseExtracting   = "extracting"
	PhaseInstalling   = "installing"
	// PhaseScripting: a binary package's install script runs at its final
	// path (after installing, before done).
	PhaseScripting = "scripting"
	PhaseDone      = "done"
	PhaseFailed    = "failed"
	PhaseCancelled = "cancelled"
)

// Document is the whole desired state for one agent. Storage is present for a
// storage server; Target is reserved for the copy-target role.
type Document struct {
	ETag    string          `json:"etag"`
	Storage *StorageSection `json:"storage,omitempty"`
	Target  *TargetSection  `json:"target,omitempty"`
}

// StorageSection is what a storage server has to serve or do.
type StorageSection struct {
	Uploads   []UploadSession `json:"uploads"`
	HFLists   []HFListRequest `json:"hf_lists"`
	HFImports []HFImport      `json:"hf_imports"`
	Deletes   []PackageDelete `json:"deletes"`
	// Grants authorise target agents to pull package files from this server.
	Grants []CopyGrant `json:"grants"`
}

// CopyGrant lets one copy job read a package's files from a storage server.
// Only the hash of the copy secret travels; the file list (with the gateway
// manifest's size and SHA-256) is what the storage listener re-checks.
type CopyGrant struct {
	JobID          string     `json:"job_id"`
	PackageID      string     `json:"package_id"`
	Files          []FileSpec `json:"files"`
	RequesterAddrs []string   `json:"requester_addrs"`
	SecretSHA256   string     `json:"secret_sha256"`
	ExpiresAt      time.Time  `json:"expires_at"`
}

// TargetSection is what a copy target has to pull and install, and which of
// its installed packages it has to delete.
type TargetSection struct {
	Copies  []CopyJob         `json:"copies"`
	Deletes []InstalledDelete `json:"deletes"`
}

// InstalledDelete asks a copy target to delete the package it installed
// through the copy job InstallJobID: exactly the files and (then empty)
// directories its install ledger lists for that job, never while a runtime
// instance runs one of its binaries.
type InstalledDelete struct {
	JobID        string `json:"job_id"`
	InstallJobID string `json:"install_job_id"`
}

// CopyJob is one package copy a target agent performs. Package.Files is the
// gateway manifest every file is verified against. Entries is the marshalled
// []pkgfmt.Entry of an archive (binary packages only). Secret is the bearer
// the storage listener checks against the grant's secret_sha256; it is sealed
// in the on-disk cache and never logged.
type CopyJob struct {
	JobID         string          `json:"job_id"`
	Package       PackageSpec     `json:"package"`
	Entries       json.RawMessage `json:"entries,omitempty"`
	UnpackedBytes int64           `json:"unpacked_bytes,omitempty"`
	Source        SourceEndpoint  `json:"source"`
	Secret        string          `json:"secret"`
	ExpiresAt     time.Time       `json:"expires_at"`
	// Target is where the package is installed: "" or "native" on this
	// host, "wsl:<distro>" in one of its WSL install roots.
	Target string `json:"target,omitempty"`
}

// SourceEndpoint is where the storage server's listener is reached.
// ServerName is the certificate name TLS is verified against.
type SourceEndpoint struct {
	Host       string `json:"host"`
	Port       int    `json:"port"`
	TLS        bool   `json:"tls"`
	ServerName string `json:"server_name,omitempty"`
}

// PackageSpec describes one package: a binary archive or a model directory.
type PackageSpec struct {
	ID            string     `json:"id"`
	Kind          string     `json:"kind"`
	Category      string     `json:"category"`
	Name          string     `json:"name"`
	Version       string     `json:"version"`
	ArchiveFormat string     `json:"archive_format"`
	Files         []FileSpec `json:"files"`
}

// FileSpec is one file of a package. SHA256 is empty until it is known.
type FileSpec struct {
	RelPath string `json:"rel_path"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256,omitempty"`
}

// UploadSession is one browser upload the storage server accepts. Only the
// hash of the session secret travels; ExpectedSHA256 is keyed by rel_path.
type UploadSession struct {
	JobID          string            `json:"job_id"`
	SecretSHA256   string            `json:"secret_sha256"`
	Package        PackageSpec       `json:"package"`
	ExpectedSHA256 map[string]string `json:"expected_sha256,omitempty"`
}

// HFListRequest asks the storage server to list a Hugging Face repository.
type HFListRequest struct {
	RequestID string `json:"request_id"`
	Repo      string `json:"repo"`
	Revision  string `json:"revision"`
}

// HFImport is one Hugging Face import job.
type HFImport struct {
	JobID   string       `json:"job_id"`
	Package PackageSpec  `json:"package"`
	Repo    string       `json:"repo"`
	Commit  string       `json:"commit"`
	Files   []HFFileSpec `json:"files"`
}

// HFFileSpec is one repository file of an import.
type HFFileSpec struct {
	Path      string `json:"path"`
	RelPath   string `json:"rel_path"`
	Size      int64  `json:"size"`
	LFSSHA256 string `json:"lfs_sha256,omitempty"`
	BlobID    string `json:"blob_id,omitempty"`
}

// PackageDelete asks the storage server to remove an installed package.
type PackageDelete struct {
	JobID     string `json:"job_id"`
	PackageID string `json:"package_id"`
}

// Report is the agent's upward state: one entry per job still in the document
// (a terminal outcome is repeated until the job leaves it) and the results of
// Hugging Face list requests.
type Report struct {
	Jobs    []JobReport    `json:"jobs"`
	HFLists []HFListResult `json:"hf_lists,omitempty"`
}

// JobReport is one job's progress or outcome.
type JobReport struct {
	JobID        string     `json:"job_id"`
	Phase        string     `json:"phase"`
	BytesDone    int64      `json:"bytes_done"`
	BytesTotal   int64      `json:"bytes_total"`
	RateBPS      int64      `json:"rate_bps"`
	CurrentFile  string     `json:"current_file,omitempty"`
	ErrorCode    string     `json:"error_code,omitempty"`
	ErrorMessage string     `json:"error_message,omitempty"`
	Result       *JobResult `json:"result,omitempty"`
	// ScriptLog is the tail (at most 16 KiB of UTF-8) of a scripted install's
	// stdout and stderr, sent with every report while the script runs and
	// with the job's outcome. It is the one free-text field of a report.
	ScriptLog string `json:"script_log,omitempty"`
}

// JobResult is what a finished job produced. Entries is the marshalled
// []pkgfmt.Entry of an archive, carried raw (this package passes it through
// and never reads it); Descriptor is typed, so this package imports pkgfmt
// for it.
type JobResult struct {
	Files         []FileSpec      `json:"files,omitempty"`
	Entries       json.RawMessage `json:"entries,omitempty"`
	UnpackedBytes int64           `json:"unpacked_bytes,omitempty"`
	Path          string          `json:"path,omitempty"`
	// Descriptor is the op-package.json of a binary archive that has one.
	Descriptor *pkgfmt.Descriptor `json:"descriptor,omitempty"`
	// SnapshotDigest is the digest over the sealed tree of a scripted
	// install (the install ledger's snapshot of it).
	SnapshotDigest string `json:"snapshot_digest,omitempty"`
}

// HFListResult is the outcome of one HFListRequest.
type HFListResult struct {
	RequestID    string       `json:"request_id"`
	Commit       string       `json:"commit,omitempty"`
	Files        []HFFileSpec `json:"files,omitempty"`
	Truncated    bool         `json:"truncated,omitempty"`
	ErrorCode    string       `json:"error_code,omitempty"`
	ErrorMessage string       `json:"error_message,omitempty"`
}

// Consumer acts on the document and reports what it did. Apply is called with
// every document the driver adopts (and again after a restart with the cached
// one); Report is polled for the current upward state.
type Consumer interface {
	Apply(doc Document)
	Report() Report
}

// parseDocument decodes raw as a Document, tolerating unknown fields and
// normalising the storage lists to non-nil so a re-marshalled document keeps
// the contract's empty arrays.
func parseDocument(raw []byte) (Document, error) {
	var doc Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Document{}, err
	}
	if s := doc.Storage; s != nil {
		s.Uploads = orEmpty(s.Uploads)
		s.HFLists = orEmpty(s.HFLists)
		s.HFImports = orEmpty(s.HFImports)
		s.Deletes = orEmpty(s.Deletes)
		s.Grants = orEmpty(s.Grants)
	}
	if t := doc.Target; t != nil {
		t.Copies = orEmpty(t.Copies)
		t.Deletes = orEmpty(t.Deletes)
	}
	return doc, nil
}

// orEmpty returns l, or an empty non-nil slice when l is nil, so it marshals
// as [] rather than null.
func orEmpty[T any](l []T) []T {
	if l == nil {
		return []T{}
	}
	return l
}

func marshalDocument(doc Document) ([]byte, error) { return json.Marshal(doc) }

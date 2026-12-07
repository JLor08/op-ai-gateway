// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package transfer carries the gateway's per-agent transfer document: the
// desired state of upload sessions, Hugging Face list requests, Hugging Face
// imports and package deletes (and, later, copy grants). It is delivered like
// the runtime-config document -- a WebSocket push, an HTTP poll backstop and an
// on-disk cache -- and the agent reports progress and results upward in a
// Report. This package only moves the document and the report; the consumers
// that act on it (the storage server first) implement Consumer.
//
// The JSON names below are a contract with the gateway, which mirrors them
// byte for byte. Error messages that travel in a report are short English
// diagnostics and never contain a path, URL or token.
package transfer

import "encoding/json"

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
	PhaseDone         = "done"
	PhaseFailed       = "failed"
	PhaseCancelled    = "cancelled"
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
}

// TargetSection is filled by the copy-target role.
type TargetSection struct{}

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
}

// JobResult is what a finished job produced. Entries is the marshalled
// []pkgfmt.Entry of an archive, so this package stays independent of pkgfmt.
type JobResult struct {
	Files         []FileSpec      `json:"files,omitempty"`
	Entries       json.RawMessage `json:"entries,omitempty"`
	UnpackedBytes int64           `json:"unpacked_bytes,omitempty"`
	Path          string          `json:"path,omitempty"`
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
		if s.Uploads == nil {
			s.Uploads = []UploadSession{}
		}
		if s.HFLists == nil {
			s.HFLists = []HFListRequest{}
		}
		if s.HFImports == nil {
			s.HFImports = []HFImport{}
		}
		if s.Deletes == nil {
			s.Deletes = []PackageDelete{}
		}
	}
	return doc, nil
}

func marshalDocument(doc Document) ([]byte, error) { return json.Marshal(doc) }

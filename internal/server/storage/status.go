// SPDX-License-Identifier: MIT

package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// ingestStatusFile is the ingestion loop's own page of the store: not part of
// what any client is served, but written into the store because the ingest
// process and the serving process share a directory and nothing else
// (ADR 0003), and the store is the only channel they have.
const ingestStatusFile = "ingest.json"

// IngestStatus is the aggregate report of the ingestion loop: totals and
// timestamps, no per-fetch diary. Reasons are the loop's own sentences; the
// provider errors they may quote are the Open Data client's redacted ones,
// which never name a key or a signed URL (opendata's transport reason).
type IngestStatus struct {
	// PublishedTotal counts publications this store has accepted from
	// ingestion since the file's beginning. "Accepted" includes corrections:
	// a publication that moved nothing because the bytes were already
	// current is not a publish and is not counted.
	PublishedTotal int64 `json:"publishedTotal"`

	// FailuresTotal counts rounds that ended in a provider, decode, or
	// publication failure. Reconciliations that found nothing new are not
	// failures; they are the expected quiet.
	FailuresTotal int64 `json:"failuresTotal"`

	// LastPublished is when ingestion last moved a pointer (or found its
	// bytes already standing where the pointer points).
	LastPublished time.Time `json:"lastPublished,omitempty"`

	// LastFailureAt and LastFailure are the newest failure, and one sentence
	// about it.
	LastFailureAt time.Time `json:"lastFailureAt,omitempty"`
	LastFailure   string    `json:"lastFailure,omitempty"`
}

// RecordIngest writes the status. The writing is an atomic rename, so a
// reader — the serving process, an operator — never sees half an answer, and
// the writer never needs the publication lock: this file is evidence of a
// loop's own rounds, and a store whose status is momentarily stale has lost
// nothing a client can ask for.
func (s *Store) RecordIngest(status IngestStatus) error {
	raw, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := os.MkdirAll(filepath.Join(s.root, stateDir), directoryPermissions); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(s.root, stateDir, ingestStatusFile), raw, documentPermissions)
}

// IngestStatus reads what the ingestion loop last reported. The second
// result says whether it reported anything at all yet; a store that has
// never run ingestion is not a broken one.
func (s *Store) IngestStatus() (IngestStatus, bool, error) {
	raw, err := os.ReadFile(filepath.Join(s.root, stateDir, ingestStatusFile))
	if errors.Is(err, fs.ErrNotExist) {
		return IngestStatus{}, false, nil
	}
	if err != nil {
		return IngestStatus{}, false, fmt.Errorf("storage: the ingest status could not be read: %w", err)
	}
	var status IngestStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return IngestStatus{}, false, fmt.Errorf("storage: the ingest status is not readable: %w", err)
	}
	return status, true, nil
}

// Now is the store's own clock, exposed for the questions that are only
// meaningful against it — is this publication expired yet — so that the
// answer a probe gets is about this store, not about whichever process
// happens to ask.
func (s *Store) Now() time.Time { return s.now() }

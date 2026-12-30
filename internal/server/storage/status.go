// SPDX-License-Identifier: MIT

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"
)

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

	// Products reports the same numbers per product, keyed by the product key a
	// client's refresh names. The aggregate fields above are their sum and their
	// newest, so a reader that knows nothing of the products still reads a
	// cache-wide truth — which is what those fields always meant, and why a
	// status file written before there were two products needs no migration: the
	// first ingest round of the new build writes the products beside the totals
	// it just read.
	Products map[string]IngestStatus `json:"products,omitempty"`
}

// IngestLease is one acquisition of the store's ingest lease.
type IngestLease struct {
	work    context.Context
	release func()
	initial IngestStatus
	record  func(IngestStatus) error
}

const ingestLeaseName = "ingest"

// Context ends when the caller stops, the lease is released, or the lease is
// lost. In the last case, its cause matches ErrLeaseHeld and names the lease.
func (l *IngestLease) Context() context.Context { return l.work }

// Release lets the next process take the ingest lease.
func (l *IngestLease) Release() { l.release() }

// InitialStatus returns the counters the acquisition inherited from the shelf.
func (l *IngestLease) InitialStatus() IngestStatus { return l.initial }

// RecordIngest writes the status whole. A directory keeps the flock through
// the rename; a bucket claims a new status version on acquisition and writes
// against the version read, so a late PUT cannot overwrite its successor.
func (l *IngestLease) RecordIngest(status IngestStatus) error { return l.record(status) }

// The acquisition changes the bucket version even when the counters do not
// change. An empty page can be claimed before there is anything to report.
type statusDocument struct {
	*IngestStatus
	Acquisition string `json:"acquisition,omitempty"`
}

func (d statusDocument) encode() ([]byte, error) {
	raw, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func decodeStatus(raw []byte, err error) (statusDocument, error) {
	if errors.Is(err, fs.ErrNotExist) {
		return statusDocument{}, nil
	}
	if err != nil {
		return statusDocument{}, fmt.Errorf("storage: the ingest status could not be read: %w", err)
	}
	var doc statusDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return statusDocument{}, fmt.Errorf("storage: the ingest status is not readable: %w", err)
	}
	return doc, nil
}

// IngestStatus reads what the ingestion loop last reported. The second
// result says whether it reported anything at all yet; a store that has
// never run ingestion is not a broken one.
func (s *Store) IngestStatus(ctx context.Context) (IngestStatus, bool, error) {
	return readIngestStatus(ctx, s.b)
}

func readIngestStatus(ctx context.Context, shelf backend) (IngestStatus, bool, error) {
	doc, err := decodeStatus(shelf.get(ctx, statusKey()))
	if err != nil || doc.IngestStatus == nil {
		return IngestStatus{}, false, err
	}
	return *doc.IngestStatus, true, nil
}

// claimStatus inherits the report and advances its version before the new
// holder starts counting. If an old PUT lands first, the conditional write
// fails and we inherit that report instead of starting from stale totals.
func (b *bucket) claimStatus(work context.Context, verify func(context.Context) error, acquisition string) (IngestStatus, func(IngestStatus) error, error) {
	read := func() (statusDocument, string, error) {
		raw, tag, err := b.read(work, statusKey())
		if err == nil && tag == "" {
			return statusDocument{}, "", fmt.Errorf("storage: the ingest status on %s has no version tag: %w", b.shelf(), ErrCorrupt)
		}
		doc, err := decodeStatus(raw, err)
		return doc, tag, err
	}
	put := func(doc statusDocument, tag string) error {
		raw, err := doc.encode()
		if err != nil {
			return err
		}
		// Read the report tag first, then check the lease. A stale
		// acquisition must never send a PUT with its successor's tag.
		if err := verify(work); err != nil {
			return err
		}
		if tag != "" {
			return b.putMatch(work, statusKey(), raw, tag)
		}
		return b.putNew(work, statusKey(), raw)
	}
	for {
		doc, tag, err := read()
		if err != nil {
			return IngestStatus{}, nil, err
		}
		doc.Acquisition = acquisition
		if err := put(doc, tag); err != nil {
			if errors.Is(err, errVersionMoved) {
				continue
			}
			return IngestStatus{}, nil, err
		}
		var initial IngestStatus
		if doc.IngestStatus != nil {
			initial = *doc.IngestStatus
		}
		return initial, func(status IngestStatus) error {
			current, tag, err := read()
			if err != nil {
				return err
			}
			if current.Acquisition != acquisition {
				// The other writer's page is visible already. Check the
				// claim to carry the loss to the rest of the loop immediately.
				if err := verify(work); err != nil {
					return err
				}
				return fmt.Errorf("storage: the ingest status on %s belongs to a different acquisition: %w", b.shelf(), ErrCorrupt)
			}
			return put(statusDocument{IngestStatus: &status, Acquisition: acquisition}, tag)
		}, nil
	}
}

// Now is the store's own clock, exposed for the questions that are only
// meaningful against it — is this publication expired yet — so that the
// answer a probe gets is about this store, not about whichever process
// happens to ask.
func (s *Store) Now() time.Time { return s.now() }

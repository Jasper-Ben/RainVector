// SPDX-License-Identifier: MIT

package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

type observedPruneContext struct {
	context.Context
	onWait func()
}

func (ctx observedPruneContext) Done() <-chan struct{} {
	ctx.onWait()
	return ctx.Context.Done()
}

func TestDirectoryPruneCancelsAWaitForThePublicationLock(t *testing.T) {
	root := t.TempDir()
	open := func() *Store {
		t.Helper()
		store, err := Open(root, nil)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	publisher, pruner := open(), open()
	held, err := publisher.b.hold(t.Context(), publicationLockName, true)
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()

	waiting, done := make(chan struct{}), make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		// The first wait on Done is after flock has reported contention.
		_, err := pruner.Prune(observedPruneContext{ctx, sync.OnceFunc(func() { close(waiting) })})
		done <- err
	}()
	deadline := time.After(5 * time.Second)
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("prune returned before waiting for the publication lock: %v", err)
	case <-deadline:
		t.Fatal("prune did not reach the lock wait")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the cancelled prune returned %v, want context.Canceled", err)
		}
	case <-deadline:
		t.Fatal("prune is still waiting for the publication lock after cancellation")
	}

	held.release()
	next, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if _, err := open().Prune(next); err != nil {
		t.Errorf("a second store could not prune after the cancelled wait: %v", err)
	}
}

// TestObjectsAreKeptWhileTheirGracePeriodRunsOut is ADR 0005's bound turned into a
// behaviour: the span a store promises a manifest for is how long a superseded object
// can still be reached, nothing is reclaimed inside that span, and outside it the
// unreferenced object goes while the one in service stays.
//
// The clock here is fictional, so the objects' arrival is stated rather than assumed —
// which is exactly what a day of real publications would leave behind, since an object
// is written once and never rewritten.
func TestObjectsAreKeptWhileTheirGracePeriodRunsOut(t *testing.T) {
	root := t.TempDir()
	clock := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	store, err := Open(root, &Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}

	first, err := publish(t, store, tinyPayload(t, nil), clock, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	firstObject := pathOf(t, store, objectKey(first.Snapshot.SHA256))
	arrive(t, firstObject, clock)

	// A correction moves the pointer to other bytes — three hours after the first
	// forecast was published, which is longer than the grace period, and the point of
	// this test: a client that fetched the first manifest minutes ago is still
	// entitled to its object, so measuring the grace from when the bytes arrived would
	// have reclaimed it the moment it was replaced (ADR 0005).
	later := clock.Add(3 * time.Hour)
	second, err := publish(t, store, newerPayload(t), later, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	secondObject := pathOf(t, store, objectKey(second.Snapshot.SHA256))
	arrive(t, secondObject, later)
	if firstObject == secondObject {
		t.Fatal("the two payloads are the same bytes, so nothing was superseded")
	}
	grace := second.Snapshot.Expires.Sub(second.Snapshot.PublishedAt)
	if grace <= 0 {
		t.Fatalf("a manifest that promises no span of validity leaves nothing to bound: %v", grace)
	}

	if removed, err := store.Prune(t.Context()); err != nil || len(removed) != 0 {
		t.Fatalf("reclamation ran inside the grace period it is bounded by: removed=%v err=%v", removed, err)
	}
	if _, err := os.Stat(firstObject); err != nil {
		t.Errorf("the superseded object went too early, while a client holding the first manifest was still entitled to it: %v", err)
	}

	clock = later.Add(grace + time.Minute)
	removed, err := store.Prune(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Base(firstObject); !slices.Contains(removed, want) {
		t.Fatalf("the superseded object survived its grace period: removed=%v", removed)
	}
	if _, err := os.Stat(firstObject); !os.IsNotExist(err) {
		t.Errorf("the object is still on the shelf: %v", err)
	}
	if _, err := os.Stat(secondObject); err != nil {
		t.Errorf("reclamation took the object that is in service: %v", err)
	}
	if _, _, err := store.Manifest(t.Context(), "knmi", "nl"); err != nil {
		t.Errorf("the store cannot serve what it points at after reclaiming the rest: %v", err)
	}
}

// TestAnEmptyStoreReclaimsNothing is the case where the bound cannot be derived: with
// no manifest there is no promise to measure against, and a store that guessed would
// be deleting files it cannot prove are unwanted.
func TestAnEmptyStoreReclaimsNothing(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(root, objectsDir, "0000000000000000000000000000000000000000000000000000000000000000"+protocol.ObjectExt)
	if err := os.WriteFile(kept, []byte("a payload nobody's manifest names"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(kept, time.Now().Add(-365*24*time.Hour), time.Now().Add(-365*24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	removed, err := store.Prune(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 0 {
		t.Errorf("a store with nothing to measure against reclaimed %v", removed)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the file is gone anyway: %v", err)
	}
}

// newerPayload is a forecast one minute after the one tinyPayload states, which is
// what the store accepts as a correction rather than a regression.
func newerPayload(t *testing.T) []byte {
	t.Helper()
	return tinyPayload(t, func(forecast *snapshot.Forecast) {
		forecast.ReferenceTime = forecast.ReferenceTime.Add(time.Minute)
		for index := range forecast.Steps {
			forecast.Steps[index].From = forecast.Steps[index].From.Add(time.Minute)
			forecast.Steps[index].To = forecast.Steps[index].To.Add(time.Minute)
		}
	})
}

// arrive says when a file came to the shelf, which a test with a fictional clock has to
// state because the filesystem writes the real wall clock into it.
func arrive(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// TestARepublishedPayloadIsLiveAgain: the same bytes offered as a correction are the
// object a client was promised, not a superseded one, whatever the record of an earlier
// replacement says. Reclamation asks the manifests, not the note.
func TestARepublishedPayloadIsLiveAgain(t *testing.T) {
	root := t.TempDir()
	clock := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	store, err := Open(root, &Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	first, err := publish(t, store, tinyPayload(t, nil), clock, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	firstObject := pathOf(t, store, objectKey(first.Snapshot.SHA256))
	correction, err := publish(t, store, revisedPayload(t), clock.Add(time.Minute), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	correctionObject := pathOf(t, store, objectKey(correction.Snapshot.SHA256))
	if firstObject == correctionObject {
		t.Fatal("the correction is the same bytes as the forecast it corrects")
	}
	// The first forecast published again — the same reference time, so a
	// re-statement rather than a regression — which puts the pointer back on the
	// bytes the note says were replaced a minute ago.
	if _, err := publish(t, store, tinyPayload(t, nil), clock.Add(2*time.Minute), time.Time{}); err != nil {
		t.Fatal(err)
	}

	clock = clock.Add(24 * time.Hour)
	removed, err := store.Prune(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(removed, filepath.Base(firstObject)) {
		t.Errorf("the object on offer was reclaimed because a note said it had been replaced once: %v", removed)
	}
	if _, err := os.Stat(firstObject); err != nil {
		t.Errorf("the payload the store points at is gone: %v", err)
	}
	if want := filepath.Base(correctionObject); !slices.Contains(removed, want) {
		t.Errorf("the payload that really is unreachable stayed: removed=%v", removed)
	}
	if _, _, err := store.Manifest(t.Context(), "knmi", "nl"); err != nil {
		t.Errorf("and the store cannot serve what it points at: %v", err)
	}
}

// revisedPayload is the tiny forecast re-measured: same reference time, different
// samples, so a different digest, which is what a correction is.
func revisedPayload(t *testing.T) []byte {
	t.Helper()
	return tinyPayload(t, func(forecast *snapshot.Forecast) {
		forecast.Steps[1].Offset += 0.01
	})
}

// TestABackdatedPublicationDoesNotDateItsPredecessorOut: a publisher may restate a
// forecast with the publication time it was actually assembled at, which is a fact about
// the forecast. It is not a statement that the forecast before it was replaced three
// days ago, and reclamation must not read it as one, or an operator could hand a client
// a manifest for its object and then have the object removed on the same afternoon.
func TestABackdatedPublicationDoesNotDateItsPredecessorOut(t *testing.T) {
	root := t.TempDir()
	clock := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	store, err := Open(root, &Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	first, err := publish(t, store, tinyPayload(t, nil), clock, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	object := pathOf(t, store, objectKey(first.Snapshot.SHA256))
	if _, err := publish(t, store, newerPayload(t), clock.Add(-3*24*time.Hour), time.Time{}); err != nil {
		t.Fatal(err)
	}

	removed, err := store.Prune(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 0 {
		t.Errorf("an object superseded this minute was reclaimed because the new manifest claims it was superseded three days ago: %v", removed)
	}
	if _, err := os.Stat(object); err != nil {
		t.Errorf("the payload a client may still be fetching is gone: %v", err)
	}

	clock = clock.Add(21 * time.Minute)
	removed, err = store.Prune(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Base(object); !slices.Contains(removed, want) {
		t.Errorf("once the grace period has genuinely run out, the object should go: %v", removed)
	}
}

// TestTheLatestSupersessionOfAnObjectIsTheOneThatCounts: one digest can be superseded,
// published again and superseded a second time, and the note then holds two moments for
// it. The older one says nothing about when the object stopped being reachable; reading
// it as though it did would reclaim a payload that was replaced a minute ago because it
// had also been replaced that morning.
func TestTheLatestSupersessionOfAnObjectIsTheOneThatCounts(t *testing.T) {
	root := t.TempDir()
	clock := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	store, err := Open(root, &Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	first, err := publish(t, store, tinyPayload(t, nil), clock, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	firstObject := pathOf(t, store, objectKey(first.Snapshot.SHA256))
	clock = clock.Add(time.Minute)
	correction, err := publish(t, store, revisedPayload(t), clock, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	correctionObject := pathOf(t, store, objectKey(correction.Snapshot.SHA256))
	clock = clock.Add(3*time.Hour - time.Minute)
	if _, err := publish(t, store, tinyPayload(t, nil), clock, time.Time{}); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(30 * time.Minute)
	if _, err := publish(t, store, newerPayload(t), clock, time.Time{}); err != nil {
		t.Fatal(err)
	}

	clock = clock.Add(time.Minute)
	removed, err := store.Prune(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(removed, filepath.Base(firstObject)) {
		t.Errorf("an object replaced a minute ago was reclaimed because an older supersession of the same digest had aged out: %v", removed)
	}
	if _, err := os.Stat(firstObject); err != nil {
		t.Errorf("the payload replaced a minute ago is gone: %v", err)
	}
	if want := filepath.Base(correctionObject); !slices.Contains(removed, want) {
		t.Errorf("the object that really has been unreachable for over an hour stayed: %v", removed)
	}
	if _, _, err := store.Manifest(t.Context(), "knmi", "nl"); err != nil {
		t.Errorf("and the store cannot serve what it points at: %v", err)
	}
}

// TestReclamationReadsALedgerFromTheEarlierLayout is an upgrade, not a format
// preference: a directory store written before DESIGN.md 8.1's layout kept its
// ledger of replacements in one appended file, and ADR 0005 promises that the
// payloads that file names go once their grace period has run out. The store that
// took over the directory keeps notes of its own now, so the test leaves the new
// notes where an upgraded store would not have them and hands reclamation the
// file it would find instead.
func TestReclamationReadsALedgerFromTheEarlierLayout(t *testing.T) {
	root := t.TempDir()
	clock := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	store, err := Open(root, &Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	first, err := publish(t, store, tinyPayload(t, nil), clock, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	firstObject := pathOf(t, store, objectKey(first.Snapshot.SHA256))
	arrive(t, firstObject, clock)
	clock = clock.Add(3 * time.Hour)
	second, err := publish(t, store, newerPayload(t), clock, time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	// Replace the new notes with the old on-disk format, including a torn append.
	if err := os.RemoveAll(filepath.Join(root, "state", "superseded")); err != nil {
		t.Fatal(err)
	}
	record := fmt.Appendf(nil, "{\"digest\":%q,\"at\":%q}\n{\"digest\":", first.Snapshot.SHA256, clock.Format(time.RFC3339))
	ledger := filepath.Join(root, "state", "superseded.jsonl")
	if err := os.WriteFile(ledger, record, documentPermissions); err != nil {
		t.Fatal(err)
	}
	store, err = Open(root, &Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	grace := second.Snapshot.Expires.Sub(second.Snapshot.PublishedAt)
	clock = clock.Add(grace - time.Minute)
	if removed, err := store.Prune(t.Context()); err != nil || len(removed) != 0 {
		t.Fatalf("reclaimed within the grace period: removed=%v err=%v", removed, err)
	}

	clock = clock.Add(2 * time.Minute)
	removed, err := store.Prune(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Base(firstObject); !slices.Contains(removed, want) {
		t.Errorf("a payload whose only record of replacement is the earlier ledger was not reclaimed: %v", removed)
	}
	if _, err := os.Stat(firstObject); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the reclaimed payload should no longer exist: %v", err)
	}
	if _, err := os.Stat(pathOf(t, store, objectKey(second.Snapshot.SHA256))); err != nil {
		t.Errorf("the payload on offer went with it: %v", err)
	}
	if removed, err := store.Prune(t.Context()); err != nil || len(removed) != 0 {
		t.Errorf("repeated reclamation reported a removal: removed=%v err=%v", removed, err)
	}
	if raw, err := os.ReadFile(ledger); err != nil || !bytes.Equal(raw, record) {
		t.Errorf("reclamation changed the legacy ledger: %q, err=%v", raw, err)
	}
}

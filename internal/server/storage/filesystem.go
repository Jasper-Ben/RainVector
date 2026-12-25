// SPDX-License-Identifier: MIT

package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// filesystem is a store standing on a directory. It is the shelf of the
// single-host deployment (deploy/compose), of a Kubernetes installation that
// would rather hold a volume claim than a bucket, and of every test in this
// repository that has never named an endpoint (ADR 0003).
//
// Two primitives here are worth naming because the bucket has no exact answer
// to them: a rename replaces a key without ever showing a reader half of it,
// and a lock is kept by the kernel for the process that took it, so a publisher
// that dies halfway cannot wedge the shelf behind it (ADR 0005).
type filesystem struct {
	root string
}

func (f *filesystem) shelf() string { return "directory " + f.root }

func (f *filesystem) ensure(context.Context) error {
	// The directories are created when missing, because an empty cache is a
	// legitimate state and a first publish should not depend on a scaffold
	// somebody remembered to make.
	for _, dir := range []string{f.path(objectsDir), f.path(stateDir, latestDir)} {
		if err := os.MkdirAll(dir, directoryPermissions); err != nil {
			return err
		}
	}
	return nil
}

func (f *filesystem) get(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := cleanKey(key); err != nil {
		return nil, err
	}
	name := f.path(key)
	info, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("storage: %s is a directory: %w", name, ErrCorrupt)
	}
	if info.Size() > maxDocumentBytes && !strings.HasPrefix(key, objectsDir+"/") {
		return nil, fmt.Errorf("storage: %s is %d bytes, past the %d a document can need: %w",
			name, info.Size(), maxDocumentBytes, ErrCorrupt)
	}
	return os.ReadFile(name)
}

func (f *filesystem) size(_ context.Context, key string) (int64, bool, error) {
	if err := cleanKey(key); err != nil {
		return 0, false, err
	}
	info, err := os.Stat(f.path(key))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if info.IsDir() {
		return 0, false, fmt.Errorf("storage: %s is a directory: %w", f.path(key), ErrCorrupt)
	}
	return info.Size(), true, nil
}

func (f *filesystem) put(_ context.Context, key string, raw []byte) error {
	if err := cleanKey(key); err != nil {
		return err
	}
	return writeAtomic(f.path(key), raw, f.mode(key))
}

func (f *filesystem) remove(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cleanKey(key); err != nil {
		return err
	}
	return os.Remove(f.path(key))
}

func (f *filesystem) list(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	err := filepath.WalkDir(f.path(prefix), func(name string, entry fs.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return filepath.SkipAll // an empty shelf is empty, not broken
			}
			return err
		}
		if entry.IsDir() {
			return nil
		}
		key, err := filepath.Rel(f.root, name)
		if err != nil {
			return err
		}
		keys = append(keys, filepath.ToSlash(key))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return keys, nil
}

// hold takes a lock the kernel keeps: blocking for the publication lock, which
// is two publishers of one region meeting at a rename and one of them waiting a
// second, and non-blocking for a lease, which is a long-lived process asking
// whether anybody else is already here (ADR 0005).
func (f *filesystem) hold(ctx context.Context, name string, block bool) (lease, error) {
	directory := f.path(stateDir, "locks")
	if err := os.MkdirAll(directory, directoryPermissions); err != nil {
		return lease{}, err
	}
	file, err := os.OpenFile(filepath.Join(directory, name+".lock"), os.O_CREATE|os.O_RDWR, documentPermissions)
	if err != nil {
		return lease{}, err
	}
	if err := waitForFlock(ctx, int(file.Fd()), block); err != nil {
		file.Close()
		if ctx.Err() != nil {
			return lease{}, ctx.Err()
		}
		if errors.Is(err, syscall.EWOULDBLOCK) {
			// The one answer that means "someone else is here": contention,
			// stated as contention. Anything else — a read-only mount, a
			// filesystem that cannot do locks — is an error about this
			// store, and an operator needs to hear it as that rather than
			// being pointed at a competitor who does not exist.
			return lease{}, fmt.Errorf("%w: %s", ErrLeaseHeld, name)
		}
		return lease{}, fmt.Errorf("storage: the %s lock could not be taken on %s: %w", name, f.shelf(), err)
	}
	work, end := context.WithCancel(ctx)
	var once sync.Once
	lock := lease{
		work: work,
		release: func() {
			once.Do(func() {
				file.Close()
				end()
			})
		},
		verify: verifyFilesystemLease,
	}
	if name == ingestLeaseName {
		var writing sync.Mutex
		release := lock.release
		lock.release = func() {
			// The flock belongs to this descriptor. Do not close it
			// while a status rename under that flock is still in flight.
			writing.Lock()
			defer writing.Unlock()
			release()
		}
		lock.status = func() (IngestStatus, func(IngestStatus) error, error) {
			initial, _, err := readIngestStatus(work, f)
			return initial, func(status IngestStatus) error {
				raw, err := (statusDocument{IngestStatus: &status}).encode()
				if err != nil {
					return err
				}
				writing.Lock()
				defer writing.Unlock()
				if err := work.Err(); err != nil {
					return err
				}
				return f.put(work, statusKey(), raw)
			}, err
		}
	}
	return lock, nil
}

// Only cancellation can stop this work while the descriptor remains locked:
// the kernel cannot hand its lock to another publisher (ADR 0003).
func verifyFilesystemLease(ctx context.Context) error { return ctx.Err() }

// A blocking flock has no context. Keep the kernel's wait when there is
// nothing to cancel; otherwise recheck a busy lock with an interruptible wait.
func waitForFlock(ctx context.Context, fd int, block bool) error {
	var retry *time.Ticker
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if !block || !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		done := ctx.Done()
		if done == nil {
			return syscall.Flock(fd, syscall.LOCK_EX)
		}
		if retry == nil {
			retry = time.NewTicker(25 * time.Millisecond)
			defer retry.Stop()
		}
		select {
		case <-done:
			return ctx.Err()
		case <-retry.C:
		}
	}
}

// supersededFile is where this backend used to keep the ledger of replacements:
// one file, appended to, because a directory lets that. DESIGN.md 8.1's layout
// keeps the same history as one note per replacement, which is what a bucket
// needs (ADR 0003); this file is read and never written, and prune reads it so
// that a store upgraded from that layout reclaims what it promised to.
const supersededFile = "superseded.jsonl"

// legacySupersessions reads that file. A line that does not parse names nothing:
// an interrupted publication ends an append with half a record, and reclamation
// has to be able to say that about it rather than stop.
func (f *filesystem) legacySupersessions(context.Context) ([]supersession, error) {
	raw, err := os.ReadFile(f.path(stateDir, supersededFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var found []supersession
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var one supersession
		if err := json.Unmarshal(bytes.TrimSpace(line), &one); err != nil {
			continue
		}
		if one.Digest == "" || one.At.IsZero() {
			continue
		}
		found = append(found, one)
	}
	return found, nil
}

// path is a key as this shelf spells it.
func (f *filesystem) path(key ...string) string {
	return filepath.Join(append([]string{f.root}, key...)...)
}

// mode is what a key's bytes are allowed to be: payloads are redistributable,
// and the documents are too, but a temporary is nobody's to read.
func (f *filesystem) mode(key string) os.FileMode {
	if strings.HasPrefix(key, objectsDir+"/") {
		return objectPermissions
	}
	return documentPermissions
}

// writeAtomic puts a file in place through a temporary in the same directory, so
// a reader never sees a partial document, and syncs the directory so the rename
// outlives the machine.
func writeAtomic(path string, content []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), directoryPermissions); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".publish-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name()) // a no-op once the rename succeeds
	if _, err := temp.Write(content); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Chmod(mode); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil // the file is in place; a durability check cannot undo that
	}
	defer directory.Close()
	_ = directory.Sync()
	return nil
}

// SPDX-License-Identifier: MIT

// Package fsutil holds the disk mechanics two refresh paths share: reading a
// file whole within a bound, naming a staging write uniquely, hashing a file,
// and holding one directory exclusively. It is storage plumbing, not policy:
// what the bytes mean belongs to whoever asks for them.
package fsutil

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// ReadLimited reads a file whole or refuses it for being oversized; a
// silently truncated route or revision record would corrupt the answer.
func ReadLimited(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than the %d byte limit", path, limit)
	}
	return data, nil
}

// StagingName keeps two refreshes sharing a directory from publishing
// through each other's half-written files.
func StagingName(dir, name string) string {
	// The instant names each attempt uniquely: a later process that
	// reuses a crashed one's PID can neither collide with nor truncate
	// a backup the recovery sweep deliberately left standing.
	return filepath.Join(dir, "."+name+"."+strconv.Itoa(os.Getpid())+
		"-"+strconv.FormatInt(time.Now().UnixNano(), 10)+".part")
}

// LockDir holds one exclusive lock so concurrent refreshes cannot commit in
// each other's wake — without it, the older writer could still finish last
// and move the snapshot backwards.
func LockDir(dir string) (func(), error) {
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("another refresh is using %s (%w)", dir, err)
	}
	return func() {
		syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		lock.Close()
	}, nil
}

// maxDigestBytes bounds a digest read: a file beyond the bound of a real
// product cannot describe a snapshot whatever a record claims about it.
const maxDigestBytes = 64 << 20

// FileDigest hashes a file whole within the bound a real product cannot
// exceed, so hashing a hostile file cannot cost more than hashing the
// largest honest one.
func FileDigest(path string) (string, error) {
	raw, err := ReadLimited(path, maxDigestBytes)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

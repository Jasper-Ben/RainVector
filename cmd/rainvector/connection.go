// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// cacheCmd is where the questions about a cache endpoint live, kept apart from
// `refresh --cache` because asking whether an endpoint works is not the same action
// as using it: this command installs nothing, chooses nothing and leaves nothing
// behind (issue #1 stories 35 and 41).
type cacheCmd struct {
	Test cacheTestCmd `cmd:"" help:"Ask a cache whether a refresh from it would work, and what it would take."`
}

// cacheTestCmd is the connection test: one catalog request to the endpoint named,
// read as a refresh would read it. The address and the credential are spelled the
// same way `refresh --cache` spells them, so what was tested is what will be used,
// and a name that was tested by accident cannot be mistaken for the one that works.
type cacheTestCmd struct {
	Cache    string `required:"" help:"Cache endpoint to test: HTTPS, with an optional port and the path prefix it is mounted under; a private cache's credential belongs in --auth-file, never in this address."`
	AuthFile string `name:"auth-file" type:"path" help:"File holding user:password for a cache whose reverse proxy asks for Basic Auth, readable by nobody but its owner."`
}

func (cmd *cacheTestCmd) Run(host runContext) error {
	// A cache needs no provider key, and reading one here would put a secret in a
	// path that has no use for it (DESIGN.md 4.3).
	credential, err := cacheCredential(cmd.AuthFile)
	if err != nil {
		return err
	}
	client, err := protocol.NewClient(cmd.Cache, credential)
	if err != nil {
		return err
	}
	report, err := client.Test(context.Background(), snapshot.RegionKNMI)
	if err != nil {
		return err
	}
	printCacheTest(host.stdout, report)
	return nil
}

// printCacheTest is the answer: which endpoint was tested, what it speaks, and what
// it can serve. The failure half of a connection test is the error, which main
// prints with its cause; nothing here is printed for a cache that failed, because a
// half-read catalog says nothing a traveler can act on.
func printCacheTest(out io.Writer, report *protocol.Report) {
	fmt.Fprintf(out, "reachable cache=%s\n", report.Address)
	fmt.Fprintf(out, "protocol=%s\n", report.Protocol)
	for _, entry := range report.Forecasts {
		fmt.Fprintf(out, "serves %s/%s published=%s\n",
			entry.Provider, entry.Region, formatTime(entry.LatestPublication))
	}
	fmt.Fprintf(out, "catalog updated=%s etag=%s\n", formatTime(report.UpdatedAt), report.ETag)
}

// cacheCredential reads the user and password a private cache's front door asks for
// out of protected configuration: a file nobody but its owner may read, holding
// user:password on one line (DESIGN.md 4.3 — credentials come from protected
// configuration, never from a distributed binary, a command line or a log).
//
// It is given beside the address it belongs to and is offered to no other endpoint,
// which is why an operator's password cannot walk into a stranger's cache.
func cacheCredential(path string) (protocol.Credential, error) {
	if path == "" {
		return protocol.Credential{}, nil
	}
	secret, err := readSecretFile(path)
	if err != nil {
		return protocol.Credential{}, err
	}
	// One line, because that is what a credential is: a file that goes on is a note,
	// and a note read as a password is a secret sent over the wire. A break inside
	// the first line is refused the same way, and because no header can carry one.
	// Only the line ending at the very end of the file is forgiven, by the reader.
	line, more, _ := strings.Cut(secret, "\n")
	if more != "" || strings.ContainsRune(line, '\r') {
		return protocol.Credential{}, fmt.Errorf("%s holds more than the one user:password line a cache credential is", path)
	}
	user, password, ok := strings.Cut(line, ":")
	if !ok || user == "" {
		return protocol.Credential{}, fmt.Errorf("%s must hold user:password for the cache on one line, with no password at all rather than no separator", path)
	}
	return protocol.Credential{User: user, Password: password}, nil
}

// readSecretFile is the guard both kinds of secret get before a byte of them is
// read: opened by descriptor rather than by trusting the name still points where it
// did, a regular file, and readable by nobody but its owner. An unprotected file is
// refused rather than used, because a mode the system will not enforce is a mode
// this command would be pretending to rely on.
func readSecretFile(path string) (string, error) {
	// O_NONBLOCK matters: opening a FIFO blocking would hang the command before
	// the regular-file check below could refuse it.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s is readable by group or others; make it readable only by you (chmod go-rwx) before using it as a secret file", path)
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxSecretFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxSecretFileBytes {
		return "", fmt.Errorf("%s is larger than any credential", path)
	}
	// Line endings go, and nothing else: what a secret's characters are is the
	// business of whoever issued it, and a password ending in a space is a password
	// that ends in a space. Whoever reads it decides what whitespace means.
	secret := strings.TrimRight(string(raw), "\r\n")
	if secret == "" {
		return "", fmt.Errorf("%s holds nothing", path)
	}
	return secret, nil
}

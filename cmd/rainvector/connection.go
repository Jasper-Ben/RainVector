// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// maxSecretFileBytes bounds what a credential file may hold: one token or one
// user:password line, and anything larger is not a credential.
const maxSecretFileBytes = 4096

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
	Cache    string `xor:"source" help:"HTTPS address of a cache to test; a private cache's credential belongs in --auth-file."`
	Hosted   bool   `xor:"source" help:"Explicitly test RainVector's hosted cache."`
	AuthFile string `name:"auth-file" type:"path" help:"File holding user:password for the private cache named by --cache, readable by nobody but its owner."`
}

func (cmd *cacheTestCmd) Run(host runContext) error {
	if cmd.Hosted && cmd.Cache != "" {
		return errors.New("choose either --hosted or --cache, not both")
	}
	if cmd.Hosted && cmd.AuthFile != "" {
		return errors.New("--auth-file belongs to a private cache named by --cache, not --hosted")
	}
	address := cmd.Cache
	if cmd.Hosted {
		address = cacheclient.HostedBase()
	}
	if address == "" {
		return errors.New("choose --hosted or name a cache with --cache; nothing was contacted")
	}
	// A cache needs no provider key, and reading one here would put a secret in a
	// path that has no use for it (DESIGN.md 4.3).
	credential, err := cacheCredential(cmd.AuthFile)
	if err != nil {
		return err
	}
	client, err := protocol.NewClient(address, credential)
	if err != nil {
		return err
	}
	if cacheclient.NamesProviderAPI(client.Base) {
		// A test is a request with the credential beside it, so the address it
		// dials is where the password would arrive: not the provider's API,
		// which speaks no RainVector protocol and holds no cache's weather
		// (DESIGN.md 4.3; issue #52).
		return fmt.Errorf("%s is the KNMI Open Data API, not a RainVector cache: a test asks a cache, and needs no key of yours to do it", client.Base)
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
	// No break is left inside a credential. The reader forgave the file's one line
	// ending; whatever breaks remain mean the file is more than the one line a
	// credential is, and a note read as a password is a secret sent over the wire. A
	// carriage return is refused the same way, and because no header can carry one.
	if strings.ContainsAny(secret, "\r\n") {
		return protocol.Credential{}, fmt.Errorf("%s holds more than the one user:password line a cache credential is", path)
	}
	user, password, ok := strings.Cut(secret, ":")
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
	// One line ending goes, and nothing else, because that is how a text file ends.
	// Whatever follows it belongs to the file and not to the secret, and a file with
	// more lines than one is a file somebody mistook for a credential. What a
	// secret's characters are is the business of whoever issued it, so this reader
	// does not decide what whitespace means: a password ending in a space is a
	// password ending in a space.
	secret := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if secret == "" {
		return "", fmt.Errorf("%s holds nothing", path)
	}
	return secret, nil
}

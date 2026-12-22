// SPDX-License-Identifier: MIT

package protocol

import (
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"strings"
)

// Address is the one reading of the cache address an operator configures, and the
// whole of what may be configured: a host, an optional port, and the directory a
// deployment is mounted under — which is how an existing reverse proxy is reused
// rather than worked around (DESIGN.md 4.3.1, ADR 0004).
//
// Everything else an address could carry is refused rather than ignored, because
// each of them changes what a request means: credentials in an address would put
// a secret where logs and error messages keep copies; a query or a fragment would
// turn a fixed path into a question about something, which is the one thing this
// protocol never asks (DESIGN.md 5.3). A prefix that climbs out of the server's
// root says the directory on the other side of the proxy was not the one meant,
// and no path cleaning here can guess which one was.
//
// HTTPS is required, with one exception: an address spelled as this machine's own
// number, where the tests' cache and the private proxy upstream both live.
// Plaintext to a name is not that exception, since a name is whatever /etc/hosts
// says it is tonight.
//
// The answer is canonical: the path always ends in a slash, so two spellings of
// one endpoint are one key wherever an address is used to remember something
// (issue #1 story 40).
func Address(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("the cache address %q is not a URL: %v", raw, err)
	}
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && isLoopback(parsed.Hostname())) {
		return nil, fmt.Errorf("the cache address %s is not HTTPS, and only a cache at this machine's own address may answer in plaintext",
			parsed.Scheme+"://"+parsed.Host)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("the cache address %q carries credentials: name a private cache's user and password separately, never inside its address", raw)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("the cache address %q must name a host and a directory only", raw)
	}
	if parsed.Host == "" {
		return nil, fmt.Errorf("the cache address %q names no host", raw)
	}
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == ".." {
			return nil, fmt.Errorf("the cache address %q climbs above the server's root; a cache is addressed by the directory it is mounted under", raw)
		}
	}
	// Cleaning is left to do whatever the remaining dot segments and doubled
	// slashes mean, so that one spelling of a mount cannot resolve differently
	// from another.
	cleaned := path.Clean(parsed.Path)
	if cleaned == "." {
		cleaned = "/"
	}
	if !strings.HasSuffix(cleaned, "/") {
		cleaned += "/"
	}
	parsed.Path = cleaned
	parsed.RawPath = ""
	return parsed, nil
}

func isLoopback(host string) bool {
	address, err := netip.ParseAddr(host)
	return err == nil && address.IsLoopback()
}

// Credential is the user and password a private cache's front door asks for, and
// it is part of one endpoint's configuration rather than a global setting
// (ADR 0004, issue #1 story 36). A cache is chosen by its address, and the
// credential is a fact about whoever serves that address, so the two travel
// together: an operator's password turning up at some other cache would be the
// leak DESIGN.md 4.3 spends its credential rules ruling out.
//
// The zero value means the cache has no front door, which is what an open cache
// is. Credentials never arrive inside the address, which Address refuses
// outright; they are supplied beside it, from protected configuration.
type Credential struct {
	User     string
	Password string
}

// offered reports whether there is a credential to offer at all. A user with an
// empty password is still a user; nobody with neither is a credential.
func (c Credential) offered() bool { return c.User != "" || c.Password != "" }

// SPDX-License-Identifier: MIT

package protocol

import (
	"errors"
	"fmt"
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
// HTTPS is required, everywhere and without exception. The one place this protocol
// speaks plaintext is between a proxy and the cache behind it (ADR 0004), and this
// client is never on that hop: it is on the far side of the front door, which is the
// half that has a certificate to verify and a credential to keep. A local port is
// therefore refused too, rather than accepted as "probably the upstream": the
// traveler cannot tell from here which cache is behind it, and neither can the
// credential.
//
// A query or fragment separator is refused wherever it appears, including as an
// empty one: `?` alone is still a question, and the escape-free separator is the
// only sign of it in the string a person typed.
//
// The answer is canonical: the path always ends in a slash, so two spellings of
// one endpoint are one key wherever an address is used to remember something
// (issue #1 story 40).
func Address(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		// The reason, never the string: Go quotes the whole address inside its own
		// parse error, and an address that fails to parse may carry a password in
		// the middle of a typo.
		return nil, fmt.Errorf("the cache address given is not a URL: %v", bare(err))
	}
	if parsed.Scheme != "https" {
		return nil, fmt.Errorf("the cache address %s is not HTTPS: a cache is reached over TLS, whatever answers in plaintext on the machine that runs its proxy",
			parsed.Scheme+"://"+parsed.Host)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("the cache address %s carries credentials: name a private cache's user and password separately, never inside its address", quotable(parsed))
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return nil, fmt.Errorf("the cache address %s must name a host and a directory only", quotable(parsed))
	}
	if parsed.Host == "" {
		return nil, fmt.Errorf("the cache address %s names no host", quotable(parsed))
	}
	// A host is spelled in the characters a lookup can be agreed on, because a
	// name in another alphabet is one name to a resolver that applies the
	// internationalization rules and a different name to one that does not — and a
	// credential cannot travel on that disagreement. Refusing rather than folding is
	// also what leaves the guard on the provider's own host nothing left to try:
	// case, a trailing dot, a port and a mount are spellings of one host, and this
	// rule closes the rest (DESIGN.md 4.3; issue #52).
	if !isASCII(parsed.Host) {
		return nil, fmt.Errorf("the cache address %s names a host spelled in characters resolvers disagree on; spell the host in letters, digits, dots and hyphens, and use its punycode form if it has one", quotable(parsed))
	}
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == ".." {
			return nil, fmt.Errorf("the cache address %s climbs above the server's root; a cache is addressed by the directory it is mounted under", quotable(parsed))
		}
	}
	// A doubled slash is refused rather than cleaned, because cleaning is the dispute:
	// a proxy that merges slashes and one configured not to (nginx's merge_slashes, to
	// name one) serve two different locations for one spelling, and a credential would
	// follow whichever the machine happened to mean. The whole path is searched,
	// including its first two characters: an address beginning `//` names no host at
	// all to some readers, and cleaning it would move the mount before the client had
	// even chosen one.
	if strings.Contains(parsed.EscapedPath(), "//") {
		return nil, fmt.Errorf("the cache address %s holds an empty path segment, which one proxy collapses and another serves as a directory of its own", quotable(parsed))
	}
	// What is left to clean is the dot segments, and cleaning them is what makes one
	// mount one directory however it was spelled. It happens on the escaped spelling
	// deliberately: `%2F` is one character of one directory's name, and cleaning the
	// unescaped form would hand it back as a separator, sending requests — and the
	// credential beside them — to a mount nobody configured.
	escaped := path.Clean(parsed.EscapedPath())
	if escaped == "." {
		escaped = "/"
	}
	if !strings.HasSuffix(escaped, "/") {
		escaped += "/"
	}
	plain, err := url.PathUnescape(escaped)
	if err != nil {
		return nil, fmt.Errorf("the cache address %s names a directory that cannot be spelled: %v", parsed.Host, err)
	}
	parsed.RawPath, parsed.Path = escaped, plain
	return parsed, nil
}

// isASCII reports whether a host is spelled only in bytes every resolver reads
// the same way: no byte at or above 0x80 means no internationalized name left to
// normalize, one way or the other.
func isASCII(host string) bool {
	for i := range len(host) {
		if host[i] >= 0x80 {
			return false
		}
	}
	return true
}

// quotable is an address as it may be repeated back to whoever typed it: the
// password behind it is removed, because an error message is a log line that has
// not happened yet (DESIGN.md 8: redact credentials from logs), and a query is
// removed with it, since nobody needs the address of a rejected query.
func quotable(parsed *url.URL) string {
	hidden := *parsed
	hidden.RawQuery, hidden.Fragment, hidden.ForceQuery = "", "", false
	// The whole of the userinfo goes, not just the password: a user name is where a
	// device token tends to live these days.
	hidden.User = nil
	return hidden.Redacted()
}

// bare is what Go's own error says once its wrapper stops repeating the string
// that caused it.
func bare(err error) error {
	var wrapper *url.Error
	if errors.As(err, &wrapper) {
		return wrapper.Unwrap()
	}
	return err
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
//
// Nor is there a plaintext wire to offer them on, because Address admits no such
// address: every cache is reached over TLS, this machine's own port included, since
// the one plaintext hop in a deployment is between a proxy and the cache behind it
// (ADR 0004) and this program is never on it. So the wire a credential travels is a
// wire with a certificate on it, and sniffing it takes the privileges that implies —
// CAP_NET_RAW in a container sharing a host network, for one — which reading the 0600
// file this came from does not.
type Credential struct {
	User     string
	Password string
}

// offered reports whether there is a credential to offer at all. A user with an
// empty password is still a user; nobody with neither is a credential.
func (c Credential) offered() bool { return c.User != "" || c.Password != "" }

// SPDX-License-Identifier: MIT

package protocol

import (
	"strings"
	"testing"
)

// An operator's cache address is one line typed by hand into a flag, and what
// may and may not appear in it is a rule rather than a preference
// (DESIGN.md 4.3.1, ADR 0004): a port and a deployment prefix are how an existing
// reverse proxy is reused, and credentials, a query and a fragment are how a URL
// stops naming a place and starts carrying a secret.
func TestACacheAddressIsReadTheWayAnOperatorTypesIt(t *testing.T) {
	for _, test := range []struct{ gives, wants string }{
		{"https://cache.example", "https://cache.example/"},
		{"https://cache.example/", "https://cache.example/"},
		{"https://weather.example.org:8443", "https://weather.example.org:8443/"},
		{"https://weather.example.org:8443/rainvector", "https://weather.example.org:8443/rainvector/"},
		{"https://weather.example.org:8443/rainvector/", "https://weather.example.org:8443/rainvector/"},
		{"https://cache.example/deep/mount/point", "https://cache.example/deep/mount/point/"},
		// A dot segment says nothing about which directory is meant, so it is
		// cleaned rather than refused; a dot-dot segment says which other
		// directory is meant, and that is refused below.
		{"https://cache.example/./rainvector", "https://cache.example/rainvector/"},
		// An escaped slash is one character of one directory's name, not a
		// separator: cleaning the unescaped form would move the mount, and with it
		// the credential configured beside it.
		{"https://cache.example/a%2Fb", "https://cache.example/a%2Fb/"},
		// Two escapes are two characters of one name, and no empty segment: the
		// doubled slash that is refused below is a pair of separators.
		{"https://cache.example/a%2F%2Fb", "https://cache.example/a%2F%2Fb/"},
		{"https://cache.example/my%20cache", "https://cache.example/my%20cache/"},
	} {
		got, err := Address(test.gives)
		if err != nil {
			t.Errorf("Address(%q) refused an address an operator may configure: %v", test.gives, err)
			continue
		}
		if got.String() != test.wants {
			t.Errorf("Address(%q) = %s, want %s", test.gives, got, test.wants)
		}
	}

	for _, refused := range []struct {
		gives, because string
	}{
		// Not even this machine's own number is an exception: the plaintext of this
		// protocol is the hop between a proxy and the cache behind it, and a client
		// on that hop has already missed the front door it was configured to reach.
		{"http://cache.example", "plaintext to a cache reachable beyond this machine"},
		{"http://192.0.2.1:8080/cache", "plaintext to an address that is not this machine"},
		{"http://127.0.0.1:8080/cache", "plaintext to a cache at this machine's own address"},
		{"ftp://cache.example", "a scheme that cannot carry this protocol"},
		{"https://user:pass@cache.example", "credentials embedded in the address"},
		{"https://cache.example/rainvector?token=secret", "a query on a cache address"},
		{"https://cache.example/rainvector#part", "a fragment on a cache address"},
		// A separator with nothing after it is still a separator, and the only sign
		// of it in what the operator typed.
		{"https://cache.example/rainvector?", "an empty query on a cache address"},
		{"https://cache.example/rainvector#", "an empty fragment on a cache address"},
		{"cache.example/rainvector", "a directory with no host to put it under"},
		{"https://", "a scheme with nothing after it"},
		{"https://cache.example/../secrets", "a prefix that climbs out of the server's root"},
		// A proxy that merges slashes and one configured not to serve two different
		// locations for this spelling, so which one the credential reaches would
		// depend on the machine rather than on what was typed.
		{"https://cache.example/rain//vector", "a path segment of its own standing for no directory"},
		// The one shape that a leading-slash trim would have let through: cleaning
		// this one does not merely merge two separators, it moves the mount.
		{"https://cache.example//rainvector/", "a path that begins with a directory of no name"},
		{"https://cache.example//", "a path that is nothing but a doubled slash"},
		{"https://cache.example:84o3", "a port that is not a number"},
		{"not a url", "not a URL"},
	} {
		if got, err := Address(refused.gives); err == nil {
			t.Errorf("Address(%q) = %s, which is %s", refused.gives, got, refused.because)
		}
	}
}

// An address is refused by hand, one character at a time, on a terminal, and the
// refusal is what gets pasted into a bug report or a log. What was typed into it
// must not come back out (DESIGN.md 8: credentials are redacted from logs, and a
// password in an address is a credential like any other).
func TestARefusedAddressDoesNotRepeatWhatWasTypedIntoIt(t *testing.T) {
	const secret = "sunnyafternoon"
	for _, address := range []string{
		"https://traveler:" + secret + "@cache.example/rainvector",
		"https://cache.example/rainvector?token=" + secret,
		"https://cache.example/rainvector#" + secret,
		"https://cache.example/rainvector?token=" + secret + "@cache.example",
		// Unparseable, where Go's own error would otherwise quote the whole thing.
		"https://traveler:" + secret + "@cache.example:84o3",
	} {
		_, err := Address(address)
		if err == nil {
			t.Errorf("%s was accepted, and there was a secret in it", address)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("refusing %s repeated the secret in it: %v", address, err)
		}
	}
}

// There is no address this client will speak plaintext to (docs/protocol.md:
// Addresses; ADR 0004). The one hop in this deployment that is plaintext runs between
// a proxy and the cache behind it, on the machine that runs the proxy, and a client on
// that hop has already passed the front door it was configured to reach — so a local
// port is refused like any other, rather than trusted to be "probably the upstream".
func TestPlaintextIsRefusedWhereverTheAddressIs(t *testing.T) {
	for _, address := range []string{
		"http://127.0.0.1:8080",
		"http://localhost:8080",
		"http://[::1]:8080",
	} {
		if got, err := Address(address); err == nil {
			t.Errorf("Address(%q) = %s, which is a cache reached without TLS", address, got)
		}
	}
	if _, err := Address("https://127.0.0.1:8080"); err != nil {
		t.Errorf("refusing a cache on this machine over TLS: %v", err)
	}
}

// A host is spelled in the characters every resolver reads the same way. Folding an
// internationalized name instead would make one string two hosts depending on the
// machine doing the reading, and the second reading could be the provider's own API:
// the guard that refuses to carry a cache credential there compares names, and a name
// written in another alphabet is not the name it compares. A host that really needs
// non-Latin letters still has the punycode spelling, which is ASCII and works here
// like anywhere else (DESIGN.md 4.3; issue #52).
func TestAHostIsSpelledInCharactersResolversAgreeOn(t *testing.T) {
	for _, address := range []string{
		"https://ａpi.example.org/",   // a fullwidth Latin "a"
		"https://cache.example.рф/",  // Cyrillic letters, of a real registry
		"https://сache.example.org/", // a Cyrillic "с" wearing a Latin one
	} {
		if got, err := Address(address); err == nil {
			t.Errorf("Address(%q) = %s, a host only some resolvers will read this way", address, got)
		}
	}
	if got, err := Address("https://CACHE.Example.ORG/rainvector/"); err != nil {
		t.Errorf("refusing an ASCII host typed in the wrong case: %v (%s)", err, got)
	}
	if got, err := Address("https://xn--s1-ddd.example.org/"); err != nil {
		t.Errorf("refusing a punycode host, which is plain ASCII to look up: %v (%s)", err, got)
	}
}

// The directory of installed snapshots keys its record of what each cache
// installed by that cache's address, so two spellings of one endpoint must be one
// key: a trailing slash an operator happened to type cannot be what decides
// whether the ETag this machine holds is offered back to its issuer
// (issue #1 story 40).
func TestTwoSpellingsOfOneCacheAddressAreOneEndpoint(t *testing.T) {
	first, err := Address("https://weather.example.org:8443/rainvector")
	if err != nil {
		t.Fatalf("refusing a usable address: %v", err)
	}
	second, err := Address("https://weather.example.org:8443/rainvector/")
	if err != nil {
		t.Fatalf("refusing a usable address: %v", err)
	}
	if first.String() != second.String() {
		t.Errorf("one cache is two endpoints: %s and %s", first, second)
	}

	// The record of what a machine installed from where is keyed by the address the
	// client settled on and not by how the flag was typed, so the client and the
	// address book cannot hold two opinions about what one endpoint is.
	one, err := NewClient("https://weather.example.org:8443/rainvector", Credential{})
	if err != nil {
		t.Fatalf("refusing a usable address: %v", err)
	}
	two, err := NewClient("https://weather.example.org:8443/rainvector/", Credential{})
	if err != nil {
		t.Fatalf("refusing a usable address: %v", err)
	}
	if one.Base.String() != two.Base.String() {
		t.Errorf("the same cache written two ways is two endpoints to the client: %s and %s", one.Base, two.Base)
	}
	if want := "https://weather.example.org:8443/rainvector/"; one.Base.String() != want {
		t.Errorf("the client's address is %s, want %s", one.Base, want)
	}
}

// The catalog, the manifests and the payloads all resolve against the address, so
// a prefix has to survive into every one of them — which is the whole reason a
// deployment can be mounted under a path without republishing its documents
// (ADR 0004).
func TestEveryAddressOfAPrefixedCacheCarriesThePrefix(t *testing.T) {
	base, err := Address("https://weather.example.org:8443/rainvector")
	if err != nil {
		t.Fatalf("refusing a usable address: %v", err)
	}
	for _, test := range []struct{ gives, wants string }{
		{CatalogPath(), "https://weather.example.org:8443/rainvector/api/v1/catalog.json"},
		{objectPathMust(digestA), "https://weather.example.org:8443/rainvector/" + objectPathMust(digestA)},
	} {
		got, err := Resolve(base, test.gives)
		if err != nil {
			t.Errorf("Resolve(%q) under a prefixed base: %v", test.gives, err)
			continue
		}
		if got.String() != test.wants {
			t.Errorf("Resolve(%q) = %s, want %s", test.gives, got, test.wants)
		}
	}
}

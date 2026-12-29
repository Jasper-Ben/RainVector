// SPDX-License-Identifier: MIT

package cacheclient

import (
	_ "embed"
	"net/url"
	"strings"
)

//go:embed hosted-base.txt
var hostedBase string

// HostedBase is the public cache address shared by the CLI and Android app.
func HostedBase() string {
	return strings.TrimSpace(hostedBase)
}

// ProviderAPIHost is the weather provider's own API host. A RainVector client
// obtains weather from a cache and never from a provider (issue #52), so this
// name is a boundary and not an endpoint: nothing in this module dials it,
// holds a credential for it, or sends one its way.
const ProviderAPIHost = "api.dataplatform.knmi.nl"

// NamesProviderAPI reports whether an address names the provider's own API
// host under any spelling. Host case, an explicit port and a mount under the
// host are spellings of one server, and a credential guard that let one of them
// through would be a guard with a hole in it (DESIGN.md 4.3).
//
// The question belongs beside the cache client rather than beside each address
// it is asked about, because the answer is the same for a refresh, a connection
// test and a settings screen — and three call sites cannot be trusted to agree
// on it.
func NamesProviderAPI(base *url.URL) bool {
	return strings.EqualFold(strings.TrimSuffix(base.Hostname(), "."), ProviderAPIHost)
}

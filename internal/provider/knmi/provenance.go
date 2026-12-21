// SPDX-License-Identifier: MIT

package knmi

// The files carry none of this: every attribute of both products was read and
// not one of them names a provider, a licence or an author
// (testdata/knmi/PROVENANCE.md). Anything that redistributes decoded values has
// to say it itself, which is why provenance is a field of the provider adapter
// rather than something a file can be asked about.
const (
	// Provider names the organization, as its dataset records do.
	Provider = "KNMI"

	// Organization names the group that produces the radar products.
	Organization = "KNMI Radarteam"

	// Platform is where the files are published.
	Platform = "KNMI Open Data"

	// PlatformURL is the catalogue behind that platform, which is where the
	// dataset record and its licence live.
	PlatformURL = "https://dataplatform.knmi.nl"

	// Attribution is the credit a redistributor owes; License is its short name.
	Attribution = "KNMI, https://dataplatform.knmi.nl, CC BY 4.0"
	License     = "CC BY 4.0"
	LicenseURL  = "https://creativecommons.org/licenses/by/4.0/"
)

// SourceLine states one provider file and the bytes it came from, in the form
// every consumer of a normalized forecast prints.
func SourceLine(dataset, version, file, digest string) string {
	return Platform + " dataset " + dataset + " " + version + ", file " + file + " (SHA-256 " + digest + ")"
}

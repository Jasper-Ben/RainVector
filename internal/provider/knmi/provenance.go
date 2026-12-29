// SPDX-License-Identifier: MIT

package knmi

import "strings"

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
	// dataset records and their licences live.
	PlatformURL = "https://dataplatform.knmi.nl"

	// Attribution is the credit a redistributor owes; License is its short name.
	// Fair use asks for the source to be named where the data is offered, and a
	// catalogue home alone does not say which of its datasets spoke: the record
	// URLs belong beside each source, which is what DatasetRecordURL states and
	// a payload's provenance carries (#51).
	Attribution = "KNMI, https://dataplatform.knmi.nl, CC BY 4.0"
	License     = "CC BY 4.0"
	LicenseURL  = "https://creativecommons.org/licenses/by/4.0/"
)

// DatasetRecordURL is the catalogue record of one dataset version — the page
// that names the licence, the credit, and the product itself. KNMI's dataset
// identifiers are the record names with their dashes spelled as underscores,
// and the record spells the version with dashes too: radar_forecast 2.0
// lives at dataset/radar-forecast-2-0, and nl_rdr_data_rtcor_5m 1.0 lives at
// dataset/nl-rdr-data-rtcor-5m-1-0. Fair use asks a redistributor to point
// at those records, not merely at the catalogue they are filed in (#51).
func DatasetRecordURL(dataset, version string) string {
	return PlatformURL + "/dataset/" +
		strings.ReplaceAll(dataset, "_", "-") + "-" + strings.ReplaceAll(version, ".", "-")
}

// SPDX-License-Identifier: MIT

package knmi

// LongerRangeDataset and LongerRangeVersion identify the KNMI Open Data product
// RainVector distributes as its longer-range forecast: the deterministic HARMONIE
// Dutch-domain run, from which one parameter — hourly total precipitation
// accumulation over the land domain — is all a trip needs
// (docs/feasibility/knmi-longer-range-forecast.md).
//
// The catalogue describes the model as the "most recent cycle" while the files
// carry their own `model_version`, so a cycle upgrade would change what the
// numbers mean without changing either name. A snapshot therefore keeps the
// file's own cycle with its provenance, and an operator who sees it change has a
// new product rather than a newer file.
const (
	LongerRangeDataset = "uwcw-ha-det-nl-s1"
	LongerRangeVersion = "1.0"
)

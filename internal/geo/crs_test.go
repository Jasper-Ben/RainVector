// SPDX-License-Identifier: MIT

package geo

import (
	"strings"
	"testing"
)

// TestLongitudeShiftsAreWhatTheStringStates covers the two questions a
// latitude-longitude grid has to ask its projection before placing cells by their
// own coordinates: which meridian the longitudes count from, and whether the
// coordinates are shifted off the corner the grid names. A string that says nothing
// means zero in both, because that is what PROJ means by silence, and a reader that
// read the silence differently would move a whole forecast.
func TestLongitudeShiftsAreWhatTheStringStates(t *testing.T) {
	for _, test := range []struct {
		name                      string
		proj4                     string
		wantsOrigin, wantsEasting float64
		wantsNorthing             float64
		// A shift only gets checked by the function that reads it, so a string
		// that breaks one field says nothing about whether another is readable.
		wantsOriginRefusal, wantsOffsetsRefusal string
	}{
		{
			name:         "the silence that means Greenwich",
			proj4:        "+proj=longlat +a=6371229 +b=6371229",
			wantsEasting: 0,
		},
		{
			name:        "the same meridian stated out loud",
			proj4:       "+proj=longlat +a=6371229 +b=6371229 +lon_0=0",
			wantsOrigin: 0,
		},
		{
			name:        "a meridian stated in decimal degrees",
			proj4:       "+proj=longlat +a=6371229 +lon_0=-1.5",
			wantsOrigin: -1.5,
		},
		{
			name:         "a false easting, which is degrees here rather than metres",
			proj4:        "+proj=longlat +a=6371229 +x_0=500000",
			wantsEasting: 500000,
		},
		{
			name:          "a false northing",
			proj4:         "+proj=longlat +a=6371229 +y_0=0",
			wantsNorthing: 0,
		},
		{
			name:                "a shifted projection wearing a degree grid's name",
			proj4:               "+proj=tmerc +lat_0=0 +lon_0=3 +k=1 +x_0=0 +y_0=0 +a=6371229 +b=6371229 +units=m",
			wantsOriginRefusal:  "not a latitude-longitude grid mapping",
			wantsOffsetsRefusal: "not a latitude-longitude grid mapping",
		},
		{
			name:               "a meridian that is not a number",
			proj4:              "+proj=longlat +a=6371229 +lon_0=greenwich",
			wantsOriginRefusal: "+lon_0",
		},
	} {
		origin, err := LongitudeOriginInDegrees(test.proj4)
		switch {
		case test.wantsOriginRefusal != "":
			if err == nil {
				t.Errorf("%s: LongitudeOriginInDegrees answered %v with no error", test.name, origin)
				continue
			}
			if !strings.Contains(err.Error(), test.wantsOriginRefusal) {
				t.Errorf("%s: the refusal says something else: %v", test.name, err)
			}
		case err != nil:
			t.Errorf("%s: LongitudeOriginInDegrees: %v", test.name, err)
			continue
		case origin != test.wantsOrigin:
			t.Errorf("%s: the longitude of origin is %v, want %v", test.name, origin, test.wantsOrigin)
		}
		easting, northing, err := FalseOffsetsInDegrees(test.proj4)
		switch {
		case test.wantsOffsetsRefusal != "":
			if err == nil {
				t.Errorf("%s: FalseOffsetsInDegrees answered %v, %v with no error", test.name, easting, northing)
				continue
			}
			if !strings.Contains(err.Error(), test.wantsOffsetsRefusal) {
				t.Errorf("%s: the refusal says something else: %v", test.name, err)
			}
		case err != nil:
			t.Errorf("%s: FalseOffsetsInDegrees: %v", test.name, err)
			continue
		case easting != test.wantsEasting || northing != test.wantsNorthing:
			t.Errorf("%s: the false offsets are %v east and %v north, want %v and %v",
				test.name, easting, northing, test.wantsEasting, test.wantsNorthing)
		}
	}
}

// TestLatitudeLongitudeRefusesAParameterNobodyRead: a PROJ.4 string is a list of
// instructions, and several of PROJ's change what the coordinates mean without
// changing any number a reader of the grid looks at — `+pm` counts longitudes from
// another meridian, `+datum` and `+towgs84` move the earth under them, `+units` says
// the axes are in something besides degrees. The parameters a latitude-longitude grid
// is read through are therefore an allowlist, so that meeting a new one is a refusal
// that names it rather than a grid quietly placed somewhere else.
func TestLatitudeLongitudeRefusesAParameterNobodyRead(t *testing.T) {
	// `+pm` is the one that started this: PROJ counts longitudes from another
	// meridian with it, and nothing in a degree grid's own numbers would show that
	// the country had moved.
	for _, proj4 := range []string{
		"+proj=longlat +a=6371229 +pm=paris",
		"+proj=longlat +a=6371229 +datum=WGS84",
		"+proj=longlat +a=6371229 +towgs84=0,0,0",
		"+proj=longlat +a=6371229 +units=km",
		"+proj=longlat +R=6371229",
		"+proj=longlat +a=6371229 +ellps=WGS84",
		"+proj=longlat +a=6371229 +zone=31",
	} {
		if _, err := SphereRadiusInMetres(proj4); err == nil {
			t.Errorf("%s was read as a verified sphere", proj4)
		} else if !saysWhichParameter(err) {
			t.Errorf("%s refused with %q, which does not say which parameter did it", proj4, err)
		}
		if _, err := LongitudeOriginInDegrees(proj4); err == nil {
			t.Errorf("%s was read as a verified meridian", proj4)
		}
		if _, _, err := FalseOffsetsInDegrees(proj4); err == nil {
			t.Errorf("%s was read as a verified placement", proj4)
		}
	}

	// The verified set, in the spellings the verified files and payloads use.
	for _, proj4 := range []string{
		// The mapping the real HARMONIE files state, inert flag and all.
		"+proj=longlat +a=6371229 +e=0 +no_defs",
		"+proj=longlat +a=6371229 +e=0",
		"+proj=longlat +a=6371229 +b=6371229 +lon_0=0",
		"+proj=longlat +a=6371229 +es=0 +x_0=0 +y_0=0",
	} {
		if _, err := SphereRadiusInMetres(proj4); err != nil {
			t.Errorf("%s: %v", proj4, err)
		}
	}
}

// saysWhichParameter is what a refusal of an unread parameter has to do: name the
// parameter, so an operator reads which token in the mapping string to look at.
func saysWhichParameter(err error) bool {
	text := err.Error()
	return strings.Contains(text, "is not a parameter of a latitude-longitude grid mapping") ||
		strings.Contains(text, "is not verified against PROJ")
}

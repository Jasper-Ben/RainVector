// SPDX-License-Identifier: MIT

package mobile

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestInspectGPXListsEveryContinuousSegmentWithItsClock is the first thing the
// app does with a file the traveler picked: it shows what the file holds,
// side by side and joined by nothing, and says what each segment's clock did,
// so the choice of segment and of timing is the traveler's (issue #7 rules,
// issue #14 criterion 2).
func TestInspectGPXReportsActualTimingUsability(t *testing.T) {
	gpx := []byte(`<?xml version="1.0"?>
<gpx version="1.1" creator="test"><trk>
<trkseg><trkpt lat="52" lon="5"><time>2026-12-13T06:00:00Z</time></trkpt><trkpt lat="52" lon="5"><time>2026-12-13T06:00:00Z</time></trkpt></trkseg>
<trkseg><trkpt lat="52" lon="5"><time>2026-12-13T06:00:00Z</time></trkpt><trkpt lat="52" lon="5.1"><time>2026-12-13T06:00:00Z</time></trkpt></trkseg>
<trkseg><trkpt lat="52" lon="5"><time>2026-12-13T06:00:00Z</time></trkpt><trkpt lat="52" lon="5"><time>2026-12-13T06:01:00Z</time></trkpt></trkseg>
</trk></gpx>`)
	raw, err := InspectGPX(gpx)
	if err != nil {
		t.Fatal(err)
	}
	answer := answerJSON(t, raw)
	segments := answer["segments"].([]any)
	for index, want := range [][2]bool{{false, false}, {true, false}, {false, true}} {
		one := segments[index].(map[string]any)
		description := one["description"].(map[string]any)
		if description["speedUsable"] != want[0] || description["recordedUsable"] != want[1] {
			t.Errorf("segment %d timing verdicts = %v, want %v", index+1, description, want)
		}
	}
}

func TestInspectGPXListsEveryContinuousSegmentWithItsClock(t *testing.T) {
	gpx := []byte(`<?xml version="1.0"?>
<gpx version="1.1" creator="test">
  <trk><trkseg>
    <trkpt lat="52.10" lon="5.18"><time>2026-12-13T06:00:00Z</time></trkpt>
    <trkpt lat="52.10" lon="5.22"><time>2026-12-13T06:11:00Z</time></trkpt>
  </trkseg><trkseg>
    <trkpt lat="52.00" lon="4.30"/>
    <trkpt lat="52.02" lon="4.32"/>
  </trkseg></trk>
</gpx>`)

	out, err := InspectGPX(gpx)
	if err != nil {
		t.Fatalf("InspectGPX: %v", err)
	}
	var report struct {
		Segments []struct {
			Index       int64  `json:"index"`
			Summary     string `json:"summary"`
			Description struct {
				Points int    `json:"points"`
				Timing string `json:"timing"`
			} `json:"description"`
			SpeedUsable    bool `json:"speedUsable"`
			RecordedUsable bool `json:"recordedUsable"`
		} `json:"segments"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("the segment report is not the JSON the binding promises (%v):\n%s", err, out)
	}
	if len(report.Segments) != 2 {
		t.Fatalf("a file with two track segments reported %d:\n%s", len(report.Segments), out)
	}
	first, second := report.Segments[0], report.Segments[1]
	if first.Description.Points != 2 || first.Description.Timing != "recorded" ||
		second.Description.Points != 2 || second.Description.Timing != "none" {
		t.Errorf("segment facts lost their timing or point count: %+v", report.Segments)
	}
	if first.Index != 1 || second.Index != 2 {
		t.Errorf("segments are numbered from 1 for the traveler; got %d and %d", first.Index, second.Index)
	}
	if !first.RecordedUsable {
		t.Errorf("a segment whose timestamps run forward reported recordedUsable=false:\n%s", out)
	}
	if second.RecordedUsable {
		t.Errorf("a segment with no timestamps at all reported recordedUsable=true:\n%s", out)
	}
	for i, segment := range report.Segments {
		if !segment.SpeedUsable {
			t.Errorf("segment %d is two positions on the earth; speed timing cannot be refused for it", i+1)
		}
		if !strings.Contains(segment.Summary, "points") {
			t.Errorf("segment %d's summary does not say what it holds: %q", i+1, segment.Summary)
		}
	}
}

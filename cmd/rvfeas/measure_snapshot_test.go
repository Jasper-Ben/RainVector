// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The committed independent fixture is the only payload here that no Go code
// wrote, so every number the measurement prints about it can be checked against
// something outside this repository (docs/protocol.md: independent
// implementation). Issue #24 turns that payload into a measurement, and one
// that misstated its own bytes would be worthless on a phone.
func TestMeasureSnapshotNamesThePayloadItOpened(t *testing.T) {
	path := protocolFixture(t)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	run := measurePayload(t, path)
	want := protocolFixtureValues(t)
	evidence := run.summary

	if got := evidence["payload"]; got != strconv.Itoa(len(raw)) {
		t.Errorf("payload = %s bytes, want the %d bytes on disk", got, len(raw))
	}
	if got := evidence["sha256"]; got != digestOf(raw) {
		t.Errorf("sha256 = %s, want the digest of the payload it opened, %s", got, digestOf(raw))
	}
	if got := evidence["body-sha256"]; got != want.Body.SHA256 {
		t.Errorf("body-sha256 = %s, want the digest the fixture states, %s", got, want.Body.SHA256)
	}
	if got := evidence["steps"]; got != strconv.Itoa(len(want.Steps)) {
		t.Errorf("steps = %s, want the %d the fixture states", got, len(want.Steps))
	}
	if cells := want.Grid.Rows * want.Grid.Columns * len(want.Steps); evidence["cells"] != strconv.Itoa(cells) {
		t.Errorf("cells = %s, want the %d samples a sweep of every step visits", evidence["cells"], cells)
	}
	if got := evidence["reference"]; got != want.ReferenceTime.Format(time.RFC3339) {
		t.Errorf("reference = %s, want the fixture's %s", got, want.ReferenceTime.Format(time.RFC3339))
	}

	// The timings are what #26's mobile clause asks for, so they have to be in
	// the vocabulary the provider-decoder block of the harness already prints.
	for _, key := range []string{"open-ms", "sweep-ms", "peak-rss-kib", "gomaxprocs"} {
		if _, err := strconv.ParseFloat(run.timings[key], 64); err != nil {
			t.Errorf("%s = %q is not a number: %v", key, run.timings[key], err)
		}
	}
	if rss, _ := strconv.ParseInt(run.timings["peak-rss-kib"], 10, 64); rss <= 0 {
		t.Errorf("peak-rss-kib = %s, want the kernel's high-water mark", run.timings["peak-rss-kib"])
	}
}

// The harness only trusts a device timing once the two platforms agree on the
// samples behind it, so the sweep has to say what it read, position by position:
// a byte that arrived wrong in one plane shows up in the step that holds it, and
// two rates that traded places show up too, which no count or sum would (issue
// #24).
func TestMeasureSnapshotSweepsEveryStepOfThePayload(t *testing.T) {
	path := protocolFixture(t)
	run := measurePayload(t, path)
	want := protocolFixtureValues(t)

	if len(run.steps) != len(want.Steps) {
		t.Fatalf("the sweep reported %d steps, want one line for each of the %d the payload carries",
			len(run.steps), len(want.Steps))
	}
	// The sweep is a 3×3 lattice of the grid: the first, middle and last row
	// and column, so the corners the domain mask excludes are read as well as
	// the middle the mask covers.
	lattice := latticeOf(want.Grid.Rows, want.Grid.Columns)
	for step := range want.Steps {
		line := run.steps[step]
		if got := line["step"]; got != strconv.Itoa(step) {
			t.Errorf("step %d: the sweep reported step %s", step, got)
		}
		if got := line["samples"]; got != strconv.Itoa(len(lattice)) {
			t.Errorf("step %d: sampled %s positions, want the %d of the lattice", step, got, len(lattice))
		}
		rates := strings.Split(line["rates"], ":")
		if len(rates) != len(lattice) {
			t.Fatalf("step %d: reported %d rates for %d positions: %s", step, len(rates), len(lattice), line["rates"])
		}
		known := 0
		for position, one := range lattice {
			rate, listed := fixtureRate(want, step, one.row, one.column)
			switch sampled, promised := rates[position], listed; {
			case !promised && sampled != unknownRate:
				t.Errorf("step %d, cell %d,%d: the fixture states nothing and the sweep read %s",
					step, one.row, one.column, sampled)
			case promised:
				got, err := strconv.ParseFloat(sampled, 64)
				if err != nil {
					t.Fatalf("step %d, cell %d,%d: %q is not a rate: %v", step, one.row, one.column, sampled, err)
				}
				known++
				if math.Abs(got-rate) > math.Max(1e-12, math.Abs(rate)*1e-12) {
					t.Errorf("step %d, cell %d,%d: sampled %v mm/h, the fixture promises %v", step, one.row, one.column, got, rate)
				}
			}
		}
		if got := line["known"]; got != strconv.Itoa(known) {
			t.Errorf("step %d: reported %s covered positions, want the %d the fixture lists for them", step, got, known)
		}
		if got := line["unknown"]; got != strconv.Itoa(len(lattice)-known) {
			t.Errorf("step %d: reported %s unknown positions, want %d", step, got, len(lattice)-known)
		}
	}
	if knownTotal := sumField(t, run.steps, "known"); knownTotal == 0 {
		t.Error("the sweep found nothing covered, so it proved nothing about the samples")
	}
	if unknownTotal := sumField(t, run.steps, "unknown"); unknownTotal == 0 {
		t.Error("the sweep found nothing unknown, so it never read the domain mask")
	}
}

// The harness reports a device timing only once the phone's evidence lines equal
// the desktop's, which assumes those lines say the same thing twice on one
// machine too. Nothing about a payload's samples depends on when it is read, so
// this is the parity rule's own premise rather than a tautology: a map walked in
// an unlucky order, or a rate whose digits depend on a clock, would show up here
// and nowhere else. The lines are compared as text, the way the harness does,
// because a sweep that reported the same positions in another order would pass a
// comparison of their contents and fail a diff.
func TestMeasureSnapshotSaysTheSameThingTwice(t *testing.T) {
	path := protocolFixture(t)
	first, second := measurePayload(t, path), measurePayload(t, path)

	if first.evidence != second.evidence {
		t.Errorf("the evidence differs between two runs:\n%s\n----\n%s", first.evidence, second.evidence)
	}
}

// What the harness pushes may be truncated by an interrupted transfer, and a
// measurement of half a payload would be reported as a forecast that opens in
// milliseconds. The refusal has to say both what was wrong and which file it was
// wrong in, since a run handles the payload on two machines.
func TestMeasureSnapshotRefusesBytesThatAreNotAPayload(t *testing.T) {
	fixture, err := os.ReadFile(protocolFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, one := range []struct {
		name    string
		content []byte
	}{
		{name: "bytes that are not a payload", content: []byte("not a snapshot at all")},
		{name: "half a payload", content: fixture[:len(fixture)/2]},
	} {
		path := filepath.Join(t.TempDir(), "snapshot.bin.zz")
		if err := os.WriteFile(path, one.content, 0o600); err != nil {
			t.Fatal(err)
		}
		var stdout bytes.Buffer
		err := (&measureSnapshotCmd{Payload: path}).report(&stdout)
		if err == nil {
			t.Errorf("%s was measured anyway:\n%s", one.name, stdout.String())
			continue
		}
		if !strings.Contains(err.Error(), "snapshot") {
			t.Errorf("%s was refused without saying what it is not: %v", one.name, err)
		}
		if !strings.Contains(err.Error(), filepath.Base(path)) {
			t.Errorf("%s was refused without naming the file: %v", one.name, err)
		}
		if stdout.Len() != 0 {
			t.Errorf("%s printed a measurement before refusing it:\n%s", one.name, stdout.String())
		}
	}
}

// measurement is one run of the command, split the way the harness uses it: the
// payload it opened, one line per forecast step of the sweep, and the timings.
// Everything but the timings has to agree byte for byte between a desktop and a
// phone before either timing is worth reporting (issue #24).
type measurement struct {
	summary  map[string]string
	steps    []map[string]string
	evidence string
	timings  map[string]string
	output   string
}

// measurePayload runs the measurement over one payload, failing if the run
// refused it.
func measurePayload(t *testing.T, path string) *measurement {
	t.Helper()
	var stdout bytes.Buffer
	if err := (&measureSnapshotCmd{Payload: path}).report(&stdout); err != nil {
		t.Fatalf("measure the published payload: %v\n%s", err, stdout.String())
	}
	lines := strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")
	run := &measurement{output: stdout.String()}
	if len(lines) < 2 {
		t.Fatalf("the measurement printed %d lines, want a payload line and timings:\n%s", len(lines), run.output)
	}
	run.evidence = strings.Join(lines[:len(lines)-1], "\n") + "\n"
	for _, line := range lines {
		fields := map[string]string{}
		for _, field := range strings.Fields(line) {
			if name, value, ok := strings.Cut(field, "="); ok {
				fields[name] = value
			}
		}
		switch {
		case fields["open-ms"] != "":
			run.timings = fields
		case fields["step"] != "":
			run.steps = append(run.steps, fields)
		default:
			run.summary = fields
		}
	}
	if run.summary == nil || run.timings == nil {
		t.Fatalf("the measurement printed no payload line or no timings:\n%s", run.output)
	}
	for _, key := range []string{"payload", "sha256", "body-sha256", "steps", "cells", "reference"} {
		if _, ok := run.summary[key]; !ok {
			t.Fatalf("the measurement never named its %s:\n%s", key, run.output)
		}
	}
	return run
}

// The live-heap curve exists to make one claim about a snapshot read reproducible
// away from the machine that first measured it: `Open` inflates the whole body, and
// the samples assembled from it are retained step by step, so an evaluation that
// walks a horizon holds the same weather twice at once (#26). For the flag to be
// worth having, two things are true: it adds a stage for everything the sweep
// reaches, and it adds nothing to what the harness compares, because a heap is the
// one number on which two machines never agree (#24).
func TestMeasureSnapshotMemoryCurveAddsOnlyItsOwnLines(t *testing.T) {
	path := protocolFixture(t)
	want := protocolFixtureValues(t)
	withMemory := measurePayloadWithMemory(t, path)
	plain := measurePayload(t, path)

	// Every line a plain run prints before its timings has to appear, in order, in
	// a run that also reports memory: the diff the harness runs is over exactly
	// those lines.
	memoryLines := strings.Split(strings.TrimSuffix(withMemory, "\n"), "\n")
	next := 0
	for _, line := range strings.Split(strings.TrimSuffix(plain.evidence, "\n"), "\n") {
		for next < len(memoryLines) && memoryLines[next] != line {
			next++
		}
		if next == len(memoryLines) {
			t.Fatalf("--memory moved or lost a line the harness diffs, %q:\n%s", line, withMemory)
		}
		next++
	}

	stages := heapStages(t, withMemory)
	if len(stages) != len(want.Steps)+1 {
		t.Fatalf("the curve reports %d stages, want the opening one plus one for each of the %d steps",
			len(stages), len(want.Steps))
	}
	if stages[0].stage != "open" {
		t.Errorf("the curve opens at %q, want the reading taken once the payload is open", stages[0].stage)
	}
	for index, stage := range stages[1:] {
		if name := "step-" + strconv.Itoa(index+1); stage.stage != name {
			t.Errorf("stage %d is named %q, want %q", index+1, stage.stage, name)
		}
	}

	// A stage that counted the heap without collecting first, or printed some
	// counter beside it, would still print a number. What makes these lines
	// evidence is that the reader has to hold what they claim it holds: the whole
	// inflated body once `Open` returns, and the assembled samples of every step
	// once the sweep has walked them. Ten percent of slack is for the framing and
	// metadata the same heap also carries.
	const slack = 0.9
	if held := stages[0].mebibytes * (1 << 20); held < slack*float64(want.Body.Bytes) {
		t.Errorf("after Open the reader holds %.2f MiB, less than the %d byte body it inflated",
			stages[0].mebibytes, want.Body.Bytes)
	}
	codes := 2 * int64(len(want.Steps)) * int64(want.Grid.Rows*want.Grid.Columns)
	if last := stages[len(stages)-1]; last.mebibytes*(1<<20) < slack*float64(codes) {
		t.Errorf("after the sweep the reader holds %.2f MiB, less than the %d bytes of step samples it retains",
			last.mebibytes, codes)
	}
}

// measurePayloadWithMemory runs the measurement with its memory curve on and
// returns the whole output as text: the curve is the one part of this command the
// harness never parses, so there is nothing to split it into.
func measurePayloadWithMemory(t *testing.T, path string) string {
	t.Helper()
	var stdout bytes.Buffer
	if err := (&measureSnapshotCmd{Payload: path, Memory: true}).report(&stdout); err != nil {
		t.Fatalf("measure the published payload with its memory curve: %v\n%s", err, stdout.String())
	}
	return stdout.String()
}

// heapStages reads the curve back out of that output, in the order it was written.
func heapStages(t *testing.T, output string) []heapStage {
	t.Helper()
	var stages []heapStage
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "heap" {
			continue
		}
		stage, namesStage := strings.CutPrefix(fields[1], "stage=")
		value, counts := strings.CutPrefix(fields[2], "mib=")
		if !namesStage || !counts {
			t.Fatalf("a heap stage does not spell itself stage=... mib=...: %q", line)
		}
		mebibytes, err := strconv.ParseFloat(value, 64)
		if err != nil {
			t.Fatalf("heap stage %q reports %q MiB: %v", stage, value, err)
		}
		stages = append(stages, heapStage{stage: stage, mebibytes: mebibytes})
	}
	if stages == nil {
		t.Fatalf("--memory printed no heap stages at all:\n%s", output)
	}
	return stages
}

// cell is a grid cell the sweep visits.
type cell struct{ row, column int }

// latticeOf is the 3×3 lattice the sweep samples: the first, middle and last row
// crossed with the first, middle and last column, in the order it visits them.
func latticeOf(rows, columns int) []cell {
	axis := func(length int) []int {
		switch {
		case length <= 1:
			return []int{0}
		case length == 2:
			return []int{0, length - 1}
		default:
			return []int{0, length / 2, length - 1}
		}
	}
	var cells []cell
	for _, row := range axis(rows) {
		for _, column := range axis(columns) {
			cells = append(cells, cell{row: row, column: column})
		}
	}
	return cells
}

// fixtureRate is the value the independent encoder promises for one cell of one
// step, and whether it promises anything at all there.
func fixtureRate(values *fixtureValues, step, row, column int) (float64, bool) {
	for _, one := range values.Samples {
		if one.Step == step && one.Row == row && one.Column == column {
			return one.Rate, true
		}
	}
	return 0, false
}

func sumField(t *testing.T, lines []map[string]string, field string) int {
	t.Helper()
	var total int
	for _, line := range lines {
		value, err := strconv.Atoi(line[field])
		if err != nil {
			t.Fatalf("%s = %q is not a count: %v", field, line[field], err)
		}
		total += value
	}
	return total
}

// protocolFixture is the payload tools/rainvector_protocol/encode.py wrote.
func protocolFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join("..", "..", "testdata", "protocol", "rainvector-snapshot-v1.bin.zz")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the committed protocol fixture is missing: %v", err)
	}
	return path
}

type fixtureValues struct {
	Body struct {
		Bytes  int64  `json:"bytes"`
		SHA256 string `json:"sha256"`
	} `json:"body"`
	Grid struct {
		Columns int `json:"columns"`
		Rows    int `json:"rows"`
	} `json:"grid"`
	ReferenceTime time.Time `json:"referenceTime"`
	Steps         []struct {
		From   time.Time `json:"from"`
		To     time.Time `json:"to"`
		Scale  float64   `json:"scale"`
		Offset float64   `json:"offset"`
	} `json:"steps"`
	Samples []struct {
		Row    int     `json:"row"`
		Column int     `json:"column"`
		Step   int     `json:"step"`
		Rate   float64 `json:"rate"`
	} `json:"samples"`
}

// protocolFixtureValues reads the numbers the independent encoder published
// beside its payload.
func protocolFixtureValues(t *testing.T) *fixtureValues {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "rainvector-snapshot-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	values := &fixtureValues{}
	if err := json.Unmarshal(raw, values); err != nil {
		t.Fatal(err)
	}
	if values.Body.SHA256 == "" || len(values.Steps) == 0 || len(values.Samples) == 0 {
		t.Fatal("the fixture states no body digest, no steps or no samples")
	}
	return values
}

func digestOf(payload []byte) string {
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}

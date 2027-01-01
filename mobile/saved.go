// SPDX-License-Identifier: MIT

package mobile

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/fsutil"
	"golang.org/x/sync/singleflight"
)

// The saved-route store (issue #16; issue #1 stories 10 to 12). A traveler
// who chooses to keep a route keeps RainVector's own copy of the picked
// segment plus the clock that times it — never a departure, and never a
// dependency on a weather source: these four calls read and write files
// under one directory the app owns and contact nothing (DESIGN.md 7.1). An
// import that was never saved is held in the app's memory only; nothing
// here is ever written by an import, an evaluation or a comparison.

// maxSavedRouteRecord bounds a record's own JSON: a record is one identity,
// one name, one instant, one segment and one speed, and anything longer is
// not a record but whatever else landed in the store directory.
const maxSavedRouteRecord = 64 << 10

// savedRouteNameMax bounds the name as typed. It is shown to the traveler
// and never used as a path, so it needs no further shape.
const savedRouteNameMax = 200

func savedRouteName(name string) (string, string) {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return name, "empty"
	case len(name) > savedRouteNameMax:
		return name, "too-long"
	default:
		return name, ""
	}
}

// SavedRouteNameProblem reports why the store cannot use name, or an empty
// string when it can. It uses the same normalization and limit as SaveRoute.
func SavedRouteNameProblem(name string) string {
	_, problem := savedRouteName(name)
	return problem
}

// savedIdentity is the only name a store entry may have on disk, and an
// opening or a deleting may name only this shape: an identity the store
// wrote. A hostile or mistyped identity therefore cannot name a path outside
// the store directory, which is the same refuse-don't-clean rule the cache
// protocol puts on references, turned inward (DESIGN.md 4.3, #10).
var savedIdentity = regexp.MustCompile(`^[0-9a-f]{16}$`)

// savedStaging names the one directory shape a save may leave half-finished
// by a process killed mid-write: the entry is built under this name and
// published by renaming the whole directory, and the sweep that every save
// and every listing runs removes what such a kill left behind, so a copy
// that no listing shows never goes undeletable by never being listed.
var savedStaging = regexp.MustCompile(`^\.[0-9a-f]{16}\.part$`)

// savedWork serializes this process's staging writes and sweeps, so no
// sweep can name a staging directory a save is filling. Staging a save
// leaves behind because this process was killed can only be reached by the
// next process, whose saves cannot overlap it: one app process owns an
// app-private store, so under this mutex the staging that exists is either
// live — and the save filling it holds the mutex — or residue, and must go.
var savedWork sync.Mutex

// Legacy records lack structured descriptions. Cache recovery results against
// the saved GPX's identity and file metadata, and retire them with the route.
type legacyDescriptionKey struct {
	path    string
	segment int64
}

const legacyDirectoryLimit = 8

var legacyDescriptions = struct {
	sync.Mutex
	entries     map[legacyDescriptionKey]legacyDescriptionEntry
	directories []string
}{entries: make(map[legacyDescriptionKey]legacyDescriptionEntry)}

type legacyDescriptionEntry struct {
	info        os.FileInfo
	description *segmentDescription
}

var legacyRecoveries singleflight.Group

func cachedLegacyDescription(key legacyDescriptionKey, info os.FileInfo) (legacyDescriptionEntry, bool) {
	legacyDescriptions.Lock()
	cached, found := legacyDescriptions.entries[key]
	legacyDescriptions.Unlock()
	if found && os.SameFile(info, cached.info) && info.Size() == cached.info.Size() &&
		info.Mode() == cached.info.Mode() && info.ModTime().Equal(cached.info.ModTime()) {
		return cached, true
	}
	return legacyDescriptionEntry{}, false
}

func legacyDescription(dir string, record savedRoute) *segmentDescription {
	path := savedPath(dir, record.ID, "route.gpx")
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	key := legacyDescriptionKey{path: path, segment: record.Segment}
	if cached, found := cachedLegacyDescription(key, info); found {
		return cached.description
	}
	value, _, _ := legacyRecoveries.Do(path+"\x00"+strconv.FormatInt(record.Segment, 10), func() (any, error) {
		info, err := os.Stat(path)
		if err != nil {
			return nil, nil
		}
		if cached, found := cachedLegacyDescription(key, info); found {
			return cached, nil
		}
		gpx, err := fsutil.ReadLimited(path, maxGPXBytes)
		if err != nil {
			return nil, nil
		}
		var description *segmentDescription
		if segment, err := chosenSegment(gpx, record.Segment); err == nil {
			facts := describeSegment(segment)
			description = &facts
		}
		legacyDescriptions.Lock()
		after, err := os.Stat(path)
		if err != nil || !os.SameFile(info, after) || info.Size() != after.Size() ||
			info.Mode() != after.Mode() || !info.ModTime().Equal(after.ModTime()) {
			legacyDescriptions.Unlock()
			return nil, nil
		}
		entry := legacyDescriptionEntry{info: after, description: description}
		for _, held := range legacyDescriptions.directories {
			if held == filepath.Clean(dir) {
				legacyDescriptions.entries[key] = entry
				break
			}
		}
		legacyDescriptions.Unlock()
		return entry, nil
	})
	if value == nil {
		return nil
	}
	entry := value.(legacyDescriptionEntry)
	if !os.SameFile(info, entry.info) || info.Size() != entry.info.Size() ||
		info.Mode() != entry.info.Mode() || !info.ModTime().Equal(entry.info.ModTime()) {
		return nil
	}
	return entry.description
}

func touchLegacyDirectory(dir string) {
	root := filepath.Clean(dir)
	legacyDescriptions.Lock()
	defer legacyDescriptions.Unlock()
	for index, held := range legacyDescriptions.directories {
		if held == root {
			legacyDescriptions.directories = append(append(legacyDescriptions.directories[:index],
				legacyDescriptions.directories[index+1:]...), root)
			return
		}
	}
	if len(legacyDescriptions.directories) == legacyDirectoryLimit {
		oldest := legacyDescriptions.directories[0]
		for key := range legacyDescriptions.entries {
			if filepath.Dir(filepath.Dir(key.path)) == oldest {
				delete(legacyDescriptions.entries, key)
			}
		}
		legacyDescriptions.directories = legacyDescriptions.directories[1:]
	}
	legacyDescriptions.directories = append(legacyDescriptions.directories, root)
}

func pruneLegacyDescriptions(dir string, live map[string]bool) {
	root := filepath.Clean(dir)
	legacyDescriptions.Lock()
	for key := range legacyDescriptions.entries {
		if filepath.Dir(filepath.Dir(key.path)) == root && !live[key.path] {
			delete(legacyDescriptions.entries, key)
		}
	}
	if len(live) == 0 {
		for index, held := range legacyDescriptions.directories {
			if held == root {
				legacyDescriptions.directories = append(legacyDescriptions.directories[:index], legacyDescriptions.directories[index+1:]...)
				break
			}
		}
	}
	legacyDescriptions.Unlock()
}

func forgetLegacyDescription(dir, identity string) {
	path := savedPath(dir, identity, "route.gpx")
	legacyDescriptions.Lock()
	for key := range legacyDescriptions.entries {
		if key.path == path {
			delete(legacyDescriptions.entries, key)
		}
	}
	legacyDescriptions.Unlock()
}

// maxSavedGPXRequest bounds the encoded file before it is decoded: a
// traveler's largest honest route costs maxGPXBytes decoded, so a request
// longer than that encoding can describe is refused without allocating an
// oversized GPX into memory first (DESIGN.md 8's limits).
const maxSavedGPXRequest = int64((maxGPXBytes/3 + 1) * 4)

// savedRoute is RainVector's own copy of one route: the GPX as it was
// picked, held beside the record naming what to reuse from it — a segment,
// a name, and, when the traveler had chosen one, the clock: a kept route
// carries a travel-time preference optionally, never a departure and never
// a weather source (issue #1 stories 10 and 12, GLOSSARY "Saved route").
type savedRoute struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	SavedAt     string              `json:"savedAt"`
	Segment     int64               `json:"segment"`
	Travel      string              `json:"travel,omitempty"`
	SpeedKMH    *float64            `json:"speedKMH,omitempty"`
	Summary     string              `json:"summary"`
	Description *segmentDescription `json:"description,omitempty"`
}

// fields states the record the way every answer states what it holds: a
// clock appears only when one was chosen at the save, a stated speed only
// when the speed is that clock — an unchosen timing is absent, never a
// default that would read as the traveler's preference.
func (r savedRoute) fields() map[string]any {
	field := map[string]any{
		"id":      r.ID,
		"name":    r.Name,
		"savedAt": r.SavedAt,
		"segment": r.Segment,
		"summary": r.Summary,
	}
	if r.Description != nil {
		field["description"] = r.Description
	}
	if r.Travel != "" {
		field["travel"] = r.Travel
		if r.Travel == "speed" && r.SpeedKMH != nil {
			field["speedKMH"] = *r.SpeedKMH
		}
	}
	return field
}

// SaveRoute keeps the chosen segment of the picked file, and the traveler's
// timing preference if they had one, in the app-private directory the app
// names. When a clock is named it must time the segment before the save is
// accepted — the same rule BuildTimedRoute states, from the same function —
// because a route that cannot be timed under the preference it keeps could
// only come back as one that fails when reopened. Naming no preference is
// saving the route alone: the segment must exist, and the clock is then
// chosen when the route is used (issue #1 story 10, GLOSSARY "Saved
// route"). What arrives is RainVector's own copy; the traveler's original
// file is never opened for writing here, and nothing about a departure is
// kept.
func SaveRoute(request string) (string, error) {
	// Bounded before anything is parsed, at the most the encoded file can
	// arrive wearing: a JSON writer may escape a character to two bytes,
	// and base64's alphabet includes the one character ("/") writers vary
	// on escaping — doubled plus slack, so an honest request is never
	// refused for the wire it travelled on (DESIGN.md 8's limits).
	if len(request) > 2*int(maxSavedGPXRequest)+4096 {
		return "", fmt.Errorf("the request is larger than this store can hold a route in")
	}
	var ask struct {
		Dir       string   `json:"dir"`
		Name      string   `json:"name"`
		GPXBase64 string   `json:"gpxBase64"`
		Segment   int64    `json:"segment"`
		SpeedKMH  *float64 `json:"speedKMH"`
		Recorded  *bool    `json:"recorded"`
	}
	if err := decodeRequest(request, &ask); err != nil {
		return "", err
	}
	if ask.Dir == "" {
		return "", fmt.Errorf("saving names no directory to save into")
	}
	name, nameProblem := savedRouteName(ask.Name)
	switch nameProblem {
	case "empty":
		return "", fmt.Errorf("a saved route needs the name its traveler will look for it under")
	case "too-long":
		return "", fmt.Errorf("the name is %d bytes, longer than the %d byte limit", len(name), savedRouteNameMax)
	}
	if int64(len(ask.GPXBase64)) > maxSavedGPXRequest {
		return "", fmt.Errorf("the GPX file is larger than the %d byte limit", maxGPXBytes)
	}
	gpx, err := base64.StdEncoding.DecodeString(ask.GPXBase64)
	if err != nil {
		return "", fmt.Errorf("the picked file did not arrive whole: %w", err)
	}
	record := savedRoute{Segment: ask.Segment}
	switch namedSpeed, namedRecorded := ask.SpeedKMH != nil && *ask.SpeedKMH > 0,
		ask.Recorded != nil && *ask.Recorded; {
	case namedSpeed && namedRecorded:
		return "", fmt.Errorf("speed and recorded timings are one timing each: name one, not both")
	case ask.SpeedKMH != nil && *ask.SpeedKMH <= 0:
		return "", fmt.Errorf("speedKMH %v is not a speed", *ask.SpeedKMH)
	case namedSpeed || namedRecorded:
		var speed float64
		if namedSpeed {
			speed = *ask.SpeedKMH
		}
		encoded, segment, err := timeSegment(gpx, ask.Segment, speed, namedRecorded)
		if err != nil {
			return "", err
		}
		description := describeSegment(segment)
		record.Travel, record.Summary, record.Description = encoded.Travel, description.Summary(), &description
		if namedSpeed {
			kept := speed
			record.SpeedKMH = &kept
		}
	default:
		// The route alone: it must exist as a segment the traveler could
		// one day time, and nothing more is invented on their behalf.
		one, err := chosenSegment(gpx, ask.Segment)
		if err != nil {
			return "", err
		}
		// "Could one day time" means some clock must be able to run it
		// later: a keep that could never run is not a reuse but a promise
		// broken at reopening. A speed can run a segment exactly when it
		// has length; the recorded clock is asked its own way; both are
		// asked as the listing asks, so a save never keeps what its own
		// listing showed as unusable nor refuses what it showed as usable.
		if one.Length() <= 0 {
			if _, byRecorded := one.AtRecordedTimes(); byRecorded != nil {
				return "", fmt.Errorf("neither a speed nor the recorded timings can time this segment: keeping it for reuse would keep a route that can never run")
			}
		}
		description := describeSegment(one)
		record.Summary, record.Description = description.Summary(), &description
	}
	sweepSavedStaging(ask.Dir)
	if err := os.MkdirAll(ask.Dir, 0o700); err != nil {
		return "", err
	}
	identity := make([]byte, 8)
	if _, err := rand.Read(identity); err != nil {
		return "", fmt.Errorf("naming the saved route: %w", err)
	}
	id := hex.EncodeToString(identity)
	// The entry is complete behind its staging name before a rename puts it
	// where any listing can see it: an interrupted save can only leave a
	// directory the next sweep removes, never an invisible copy of someone's
	// route that no later action reaches (DESIGN.md 7.1, deleting routes).
	routeDir := filepath.Join(ask.Dir, id)
	staging := filepath.Join(ask.Dir, "."+id+".part")
	savedWork.Lock()
	defer savedWork.Unlock()
	if err := os.Mkdir(staging, 0o700); err != nil {
		return "", err
	}
	record.ID, record.Name, record.SavedAt = id, name, formatInstant(time.Now().UTC())
	raw, err := json.Marshal(record)
	if err != nil {
		os.RemoveAll(staging)
		return "", err
	}
	if err := writeSavedFile(staging, "route.gpx", gpx); err != nil {
		os.RemoveAll(staging)
		return "", fmt.Errorf("saving the route: %w", err)
	}
	if err := writeSavedFile(staging, "record.json", raw); err != nil {
		os.RemoveAll(staging)
		return "", fmt.Errorf("saving the route's record: %w", err)
	}
	if err := os.Rename(staging, routeDir); err != nil {
		os.RemoveAll(staging)
		return "", fmt.Errorf("saving the route: %w", err)
	}
	return answer(record.fields()), nil
}

// sweepSavedStaging removes the staging names a killed save left. It runs
// wherever the store is about to be read or written, best-effort, under the
// same mutex that fills staging, so it can only ever meet residue.
func sweepSavedStaging(dir string) {
	savedWork.Lock()
	defer savedWork.Unlock()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() && savedStaging.MatchString(entry.Name()) {
			os.RemoveAll(filepath.Join(dir, entry.Name()))
		}
	}
}

// writeSavedFile moves bytes into place the way the cache moves a payload:
// written whole under a private name inside the entry's staging directory,
// then renamed into the entry. A crash can therefore leave only staging —
// which the sweep removes — and never a half-written file inside an entry a
// listing already shows.
func writeSavedFile(dir, name string, data []byte) error {
	staging := fsutil.StagingName(dir, name)
	file, err := os.OpenFile(staging, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		os.Remove(staging)
		return err
	}
	if err := file.Close(); err != nil {
		os.Remove(staging)
		return err
	}
	return os.Rename(staging, filepath.Join(dir, name))
}

// ListSavedRoutes states what the store holds, newest save first. Legacy
// records need their saved GPX to recover the structured segment description.
// A directory of the store's own shape whose
// record cannot be read is not a saved route and is not shown: the listing
// states what the store can stand behind, the same rule by which a cache
// never answers about an object no manifest names.
func ListSavedRoutes(request string) (string, error) {
	var ask struct {
		Dir string `json:"dir"`
	}
	if err := decodeRequest(request, &ask); err != nil {
		return "", err
	}
	if ask.Dir == "" {
		return "", fmt.Errorf("listing names no directory to look in")
	}
	entries, err := os.ReadDir(ask.Dir)
	if err != nil {
		if os.IsNotExist(err) {
			pruneLegacyDescriptions(ask.Dir, nil)
			return answer(map[string]any{"routes": []map[string]any{}}), nil
		}
		return "", err
	}
	sweepSavedStaging(ask.Dir)
	routes := make([]savedRoute, 0, len(entries))
	legacyPaths := make(map[string]bool)
	for _, entry := range entries {
		if !entry.IsDir() || !savedIdentity.MatchString(entry.Name()) {
			continue
		}
		record, err := readSavedRecord(ask.Dir, entry.Name())
		if err != nil {
			continue
		}
		if record.Description == nil {
			if len(legacyPaths) == 0 {
				touchLegacyDirectory(ask.Dir)
			}
			legacyPaths[savedPath(ask.Dir, record.ID, "route.gpx")] = true
			record.Description = legacyDescription(ask.Dir, record)
		}
		routes = append(routes, record)
	}
	pruneLegacyDescriptions(ask.Dir, legacyPaths)
	sort.Slice(routes, func(i, j int) bool {
		// Newest save first, ordered by the instants themselves: text order
		// on RFC 3339Nano would put ":00Z" before ":00.1Z" because Go trims
		// trailing zeros from nanoseconds.
		left, leftErr := parseInstant(routes[i].SavedAt, time.Time{})
		right, rightErr := parseInstant(routes[j].SavedAt, time.Time{})
		if leftErr == nil && rightErr == nil {
			if !left.Equal(right) {
				return left.After(right)
			}
		} else if leftErr == nil || rightErr == nil {
			if leftErr != nil {
				return true
			}
			if rightErr != nil {
				return false
			}
		} else if routes[i].SavedAt != routes[j].SavedAt {
			return routes[i].SavedAt > routes[j].SavedAt
		}
		return routes[i].ID < routes[j].ID
	})
	fields := make([]map[string]any, 0, len(routes))
	for _, record := range routes {
		fields = append(fields, record.fields())
	}
	return answer(map[string]any{"routes": fields}), nil
}

// OpenSavedRoute hands back one saved route whole: its record and the bytes
// as they were picked, so reopening offers the same segments and the same
// clocks an import did, and the traveler chooses again in front of the same
// evidence. Reading one asks nobody anything.
func OpenSavedRoute(request string) (string, error) {
	var ask struct {
		Dir string `json:"dir"`
		ID  string `json:"id"`
	}
	if err := decodeRequest(request, &ask); err != nil {
		return "", err
	}
	if ask.Dir == "" {
		return "", fmt.Errorf("opening names no directory to look in")
	}
	if _, err := savedRouteDir(ask.Dir, ask.ID); err != nil {
		return "", err
	}
	record, err := readSavedRecord(ask.Dir, ask.ID)
	if err != nil {
		return "", savedGone(ask.ID, err)
	}
	gpx, err := fsutil.ReadLimited(savedPath(ask.Dir, ask.ID, "route.gpx"), maxGPXBytes)
	if err != nil {
		return "", savedGone(ask.ID, err)
	}
	field := record.fields()
	field["gpxBase64"] = base64.StdEncoding.EncodeToString(gpx)
	return answer(field), nil
}

// DeleteSavedRoute removes RainVector's copy and only RainVector's copy:
// the traveler's original GPX was opened read-only at pick time and is not
// touched here, and the weather cache lives under a different directory
// this call never names (issue #1 story 12). The deletion answers with the
// name it removed, so the app can say what it did.
func DeleteSavedRoute(request string) (string, error) {
	var ask struct {
		Dir string `json:"dir"`
		ID  string `json:"id"`
	}
	if err := decodeRequest(request, &ask); err != nil {
		return "", err
	}
	if ask.Dir == "" {
		return "", fmt.Errorf("deleting names no directory to delete from")
	}
	routeDir, err := savedRouteDir(ask.Dir, ask.ID)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(routeDir); err != nil {
		return "", savedGone(ask.ID, err)
	}
	name := ""
	if record, err := readSavedRecord(ask.Dir, ask.ID); err == nil {
		name = record.Name
	}
	if err := os.RemoveAll(routeDir); err != nil {
		return "", fmt.Errorf("deleting the saved route: %w", err)
	}
	forgetLegacyDescription(ask.Dir, ask.ID)
	return answer(map[string]any{"id": ask.ID, "name": name}), nil
}

// readSavedRecord reads one identity's record and checks it still says who
// it is: a record naming a different route than the directory holding it
// would make the listing and an opening disagree about what was saved.
func readSavedRecord(dir, identity string) (savedRoute, error) {
	raw, err := fsutil.ReadLimited(savedPath(dir, identity, "record.json"), maxSavedRouteRecord)
	if err != nil {
		return savedRoute{}, err
	}
	var record savedRoute
	if err := json.Unmarshal(raw, &record); err != nil {
		return savedRoute{}, fmt.Errorf("the saved route's record does not read: %w", err)
	}
	if record.ID != identity {
		return savedRoute{}, fmt.Errorf("the record in %s names the route %s", identity, record.ID)
	}
	return record, nil
}

func savedPath(dir, identity, name string) string {
	return filepath.Join(dir, identity, name)
}

// savedRouteDir is the one identity rule both calls that act on one route
// apply before touching the disk: refuse-don't-clean, in one place.
func savedRouteDir(dir, identity string) (string, error) {
	if !savedIdentity.MatchString(identity) {
		return "", fmt.Errorf("%q is not an identity this store writes; a saved route is named by 16 hexadecimal digits", identity)
	}
	return filepath.Join(dir, identity), nil
}

// savedGone says the only true thing when a read of an identity fails: there
// is no route under that identity to act on. A permission failure says so
// rather than pretending absence.
func savedGone(identity string, err error) error {
	if os.IsNotExist(err) {
		return fmt.Errorf("no saved route carries the identity %s", identity)
	}
	return err
}

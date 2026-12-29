// SPDX-License-Identifier: MIT

// Package mobile is the Go mobile binding surface of RainVector: the batched,
// simple-typed functions the Android app calls across the language boundary
// (DESIGN.md 6.1, 7.1). Every function here is an adapter into the same
// packages the CLI drives — route timing, the forecast core and the cache
// client — so an answer on a phone is computed by exactly the code that is
// tested on a desktop, and nothing in a route-and-evaluate path — including a
// comparison of a whole departure window — opens a socket: weather arrives
// only through RefreshFromCache, and the one question a traveler may ask the
// service itself is asked only through TestCache, each an action the traveler
// takes deliberately (DESIGN.md 4.3; issue #1 stories 29 to 31, issue #15
// criterion 4, issue #17 criterion 1).
//
// A cache is the only weather source, and a cache address the only thing a
// traveler can point this app at: no call here reaches a weather provider, and
// no provider credential ever crosses this boundary (issue #52). What the app
// can send is a cache's own optional user and password, scoped to the one
// address it was typed beside.
//
// Values that are richer than a primitive travel as JSON strings, which the
// app round-trips through the boundary unexamined. Times are RFC 3339 with
// every nanosecond the input carried; durations are whole nanoseconds, so a
// number that crosses this boundary never comes back differently from what it
// was.
//
// The ten calls whose inputs are themselves JSON — EvaluateTrip,
// CompareDepartures, SnapshotStatus, RefreshFromCache, ValidateCacheAddress,
// TestCache, and the four saved-route calls SaveRoute, ListSavedRoutes,
// OpenSavedRoute and DeleteSavedRoute — take one JSON request and return one
// whole JSON answer; a request name the function does not know is an
// immediate error, so a UI and a binding that drift apart fail at the call
// rather than evaluating with a silently defaulted field. InspectGPX takes
// the file's raw bytes, and BuildTimedRoute primitives plus the file; their
// answers are JSON strings for the app to round-trip. The saved-route calls
// are the binding's only file writes, and they touch one directory they are
// handed — the app's private store, where a kept route's segment, its bytes,
// and any clock it was saved with wait for reopening, with no departure and
// no weather source among them (issue #16). gomobile hands no
// cancellable context across this boundary: every call runs synchronously to
// completion on the caller's thread (the app calls from a worker), and no
// call waits on anything slower than local disk — RefreshFromCache and
// TestCache alone touch the network, each on an explicit traveler action and
// bounded by their own HTTP timeouts, never by a cancellation the app must
// remember to honour (issue #17; issue #18).
package mobile

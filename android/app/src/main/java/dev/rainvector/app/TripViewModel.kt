// SPDX-License-Identifier: MIT
package dev.rainvector.app

import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.flow.updateAndGet
import kotlinx.coroutines.launch
import org.json.JSONArray
import org.json.JSONObject
import java.time.Instant


/**
 * The screen's whole world: an imported file's segments, the traveler's
 * timing choice, what the machine holds of weather, one trip's answer, one
 * window's comparison of it, and the routes this device has chosen to keep.
 * The rules of what any of it means live in the Go core; this class only
 * moves state and names the ten binding calls.
 */
sealed class RefreshState {
    data object Idle : RefreshState()
    data object Running : RefreshState()
    data class Done(val status: String, val kind: String?, val message: String?, val notes: List<String>) : RefreshState()
}

data class UiState(
    val confirmed: Boolean = false,
    // Bumped by every change to what an evaluation reads. Publication of a
    // result re-reads it inside the state's own compare-and-set: gomobile
    // calls cannot be cancelled, so a superseded answer is recognised and
    // dropped rather than published, even when the inputs moved while the
    // answer was already on its way back.
    val inputGeneration: Long = 0,
    // Which snapshot comparisons were answered from, counted apart from
    // inputGeneration: has the traveler changed an input, and has the weather
    // changed underneath them, are two questions, and one counter for both
    // would let a refresh discard a file the picker is still handing over. A
    // comparison publishes only while both stand where it left them.
    val snapshotGeneration: Long = 0,
    val hostedBase: String = SettingsStore.HOSTED_BASE,
    val segments: List<SegmentInfo>? = null,
    val selectedSegment: Long = 0,
    val speedKMH: Double = 15.0,
    val useRecorded: Boolean = false,
    // Has the traveler laid a hand on the clock at all? The screen shows a
    // speed to anyone, but a screen nobody touched states no preference,
    // and a saved route keeps a preference only if it was ever one
    // (issue #16 story 10, "optionally with travel-time preferences").
    val timingChosen: Boolean = false,
    val snapshot: SnapshotInfo? = null,
    val refresh: RefreshState = RefreshState.Idle,
    val result: TripResult? = null,
    val timedRoute: String? = null,
    val departure: String = "",
    // A departure window, named by its two endpoints and the interval between
    // the candidates: blank endpoints mean the one instant the comparison is
    // asked at, never the two clock readings a screen would otherwise take.
    val earliest: String = "",
    val latest: String = "",
    val spacingMinutes: Int = 5,
    val comparison: Comparison? = null,
    val error: String? = null,
    // The bytes of the imported file travel inside the state and under the
    // same generation as the segments published for them, so an evaluation
    // and an answer can never pair newer bytes with an older file's list.
    // An import stays inside this state — the only copy that outlives the
    // screen is one the traveler explicitly saved (issue #1 story 11).
    val gpxBytes: ByteArray? = null,
    // What the store holds, newest first: names, segments and clocks, never
    // departures (GLOSSARY "Saved route").
    val saved: List<SavedRouteInfo> = emptyList(),
    val savedName: String = "",
    // Counted inside the state, like inputGeneration, so a listing's
    // publication cannot pass its check and land after a save or a delete
    // it knew nothing about: the check and the shelf ride the same
    // compare-and-set.
    val shelfGeneration: Long = 0,
)

/** One kept route as the store states it: a name, a segment and a clock. */
data class SavedRouteInfo(
    val id: String,
    val name: String,
    val savedAt: String,
    val segment: Long,
    val travel: String,
    val speedKMH: Double?,
    val summary: String,
)

data class SegmentInfo(val index: Long, val summary: String, val speedUsable: Boolean, val recordedUsable: Boolean)

data class SnapshotInfo(
    val installed: Boolean,
    val usable: Boolean,
    val reference: String?,
    val ageSeconds: Long?,
    val stale: Boolean?,
    val validFrom: String?,
    val validTo: String?,
    val measuredFrom: String?,
    val measuredTo: String?,
    val provenance: List<String>,
    // The digest names the payload the answer was read from, so an answer can
    // be said to be the same weather as another one or not.
    val digest: String?,
    val base: String?,
    val reason: String?,
    val staleAfterSeconds: Long?,
)

/**
 * What one trip measured. One trip can be evaluated on its own or weighed as
 * one candidate of a window, and the numbers mean the same thing either way,
 * so they are read and shown in one place: an answer about a trip cannot be
 * allowed two vocabularies. Metrics are absent, never zero, when the forecast
 * gave no rate anywhere along the trip.
 */
data class TripMetrics(
    val estimate: Boolean,
    val complete: Boolean,
    val rainMM: Double?,
    val wetSeconds: Long?,
    val peakMMPerHour: Double?,
    val coveredSeconds: Long,
    val totalSeconds: Long,
    val coveragePercent: Double,
    val noEstimateReason: String?,
)

/**
 * One run of a trip in one weather state: when along it and how far along the
 * route, with the depth and peak of those minutes only. The whole nanosecond
 * durations are what the binding states, so a timeline adds up to the trip it
 * describes. A state of "unknown" carries no depth and no peak, because a
 * forecast silent for those minutes cannot report what fell through it — which
 * is the difference between a short answer and a wrong one.
 */
data class Stretch(
    val fromNanos: Long,
    val toNanos: Long,
    val fromMetres: Double,
    val toMetres: Double,
    val state: String,
    val rainMM: Double?,
    val peakMMPerHour: Double?,
)

/** One candidate departure and what the one snapshot said about its trip. */
data class Candidate(
    val departure: String,
    val metrics: TripMetrics,
    val timeline: List<Stretch>,
    val timelineTruncated: Boolean,
)

/**
 * One window compared against one snapshot. The snapshot sits on the
 * comparison and not on the candidates because it is what they have in
 * common: one reference time, one age, one provenance. `covered` counts the
 * candidates the ranking could choose among, which is how a traveler sees a
 * recommendation for what it is — the best of that many, not of every instant.
 */
data class Comparison(
    // The comparison this row was rendered from, so a tap can name it (see
    // TripViewModel.inspectCandidate). Nothing on the wire states it: it is
    // the ViewModel's, stamped when the answer is published.
    val stamp: Long,
    val earliest: String,
    val latest: String,
    val spacingSeconds: Long,
    val travelSeconds: Long,
    val travel: String?,
    val covered: Int,
    val candidates: List<Candidate>,
    val recommendation: Candidate?,
    val noRecommendationReason: String?,
    val snapshot: SnapshotInfo?,
)

data class TripResult(
    val departure: String,
    val travel: String?,
    val metrics: TripMetrics,
    val timeline: List<Stretch>,
    val timelineTruncated: Boolean,
    val reference: String?,
    val ageSeconds: Long?,
    val stale: Boolean,
    val validFrom: String?,
    val validTo: String?,
    val measuredFrom: String?,
    val measuredTo: String?,
    val provenance: List<String>,
    val digest: String?,
)

class TripViewModel(
    private val backend: RainvectorBackend,
    private val gate: ConfirmationGate,
    private val weatherDir: String,
    private val routesDir: String,
    private val scope: CoroutineScope,
    private val io: CoroutineDispatcher = Dispatchers.Default,
) {
    /** One input change, counted, whatever the change was. */
    private fun mutate(block: (UiState) -> UiState) = _state.update {
        block(it).copy(inputGeneration = it.inputGeneration + 1)
    }

    /**
     * Drop the answers one change of inputs made stale: the trip that was
     * evaluated and the window that was compared both belong to the route and
     * the timings that produced them, not to the screen.
     */
    private fun UiState.superseded() = copy(result = null, comparison = null)


    // Counted apart from the state so that two comparisons of the same
    // snapshot — one after the other, both endpoints blank — are still two
    // different answers to tell a rendered row by.
    private val stamps = java.util.concurrent.atomic.AtomicLong()

    /** What starting to read another file — picked or reopened — does to the state. */
    private fun UiState.openingAnotherFile() = copy(
        gpxBytes = null, segments = null, selectedSegment = 0, useRecorded = false, timingChosen = false,
        timedRoute = null, error = null,
        inputGeneration = inputGeneration + 1,
    ).superseded()

    private val _state = MutableStateFlow(UiState(confirmed = gate.hostedConfirmed))
    val state: StateFlow<UiState> = _state

    init {
        refreshStatus()
        refreshSaved()
    }

    /**
     * A pick begins: the generation moves now, when the file is chosen, not
     * when its bytes arrive, so two quick picks cannot finish out of order.
     * The returned token hands the read result back to exactly this pick.
     */
    fun importStarted(): Long = _state.updateAndGet { it.openingAnotherFile() }.inputGeneration

    /** Import reads the picked bytes through the binding — no network. */
    fun imported(bytes: ByteArray, generation: Long) {
        scope.launch(io) {
            runCatching { backend.inspectGPX(bytes) }
                .onSuccess { raw ->
                    val segments = inspectSegments(raw)
                    _state.update {
                        if (it.inputGeneration != generation) it else it.copy(
                            gpxBytes = bytes,
                            segments = segments,
                            selectedSegment = if (segments.size == 1) 1 else 0,
                        )
                    }
                }
                .onFailure { e ->
                    _state.update {
                        if (it.inputGeneration != generation) it
                        else it.copy(error = e.message ?: e.javaClass.simpleName)
                    }
                }
        }
    }

    /** A file the picker named but the device would not hand over. */
    fun importFailed(message: String, generation: Long) {
        _state.update {
            if (it.inputGeneration != generation) it else it.copy(error = message)
        }
    }

    fun selectSegment(index: Long) {
        // Recorded timings belong to one segment; choosing another starts
        // from speed again rather than silently timing by timestamps the
        // new segment may not carry (issue #14 criterion 2) — and the
        // abandoned recorded choice takes the saved preference with it.
        // A speed the traveler typed still stands over any segment; the
        // default speed on an untouched screen never was one to begin with.
        mutate {
            it.copy(
                selectedSegment = index,
                useRecorded = false,
                timingChosen = it.timingChosen && !it.useRecorded,
                timedRoute = null,
            ).superseded()
        }
    }

    fun setSpeed(kmh: Double) {
        mutate { it.copy(speedKMH = kmh, useRecorded = false, timingChosen = true, timedRoute = null).superseded() }
    }

    fun setUseRecorded(use: Boolean) {
        mutate { it.copy(useRecorded = use, timingChosen = true, timedRoute = null).superseded() }
    }

    fun setDeparture(at: String) {
        // A result belongs to the departure it was evaluated for; editing
        // the instant supersedes it like any other input.
        mutate { it.copy(departure = at, result = null) }
    }

    fun setEarliest(at: String) {
        mutate { it.copy(earliest = at, comparison = null) }
    }

    fun setLatest(at: String) {
        mutate { it.copy(latest = at, comparison = null) }
    }

    fun setSpacing(minutes: Int) {
        // One minute is as fine an interval as the forecast resolves, and the
        // comparison would refuse anything under it: the field states the
        // interval that will actually be asked for rather than one that would
        // be turned into something else.
        mutate { it.copy(spacingMinutes = minutes.coerceAtLeast(1), comparison = null) }
    }

    /** Confirming is the only thing that makes a network call possible. */
    fun confirmHosted() {
        gate.hostedConfirmed = true
        _state.update { it.copy(confirmed = true) }
    }

    /**
     * Refresh is its own action, never part of import, timing, or evaluation
     * (issue #14 criterion 3). It is also the only path that can reach the
     * network, and it refuses before confirming even if asked.
     */
    fun refresh() {
        if (!gate.hostedConfirmed) {
            _state.update {
                it.copy(error = "Confirm the weather source before refreshing; nothing is contacted before that.")
            }
            return
        }
        _state.update { it.copy(refresh = RefreshState.Running, error = null) }
        scope.launch(io) {
            val request = JSONObject()
                .put("base", _state.value.hostedBase)
                .put("dir", weatherDir)
                .toString()
            try {
                val answer = JSONObject(backend.refreshFromCache(request))
                val notes = answer.optJSONArray("notes").stringList()
                val status = answer.optString("status")
                val replaced = status == "refreshed"
                _state.update {
                    it.copy(
                        refresh = RefreshState.Done(
                            status = status,
                            kind = answer.optString("kind").ifEmpty { null },
                            message = answer.optString("message").ifEmpty { null },
                            notes = notes,
                        ),
                        // A comparison belongs to the snapshot it was made
                        // against (GLOSSARY.md, Forecast snapshot). Asking a
                        // row of it what its trip is wet in would answer from
                        // the forecast that has just replaced that snapshot,
                        // so a refresh that installed a newer forecast
                        // supersedes the comparison — and counts the snapshot
                        // as changed, so a comparison still in flight against
                        // the superseded snapshot cannot publish afterwards.
                        // A refresh that found nothing newer changes no
                        // answer at all, and supersedes no file being read.
                        comparison = if (replaced) null else it.comparison,
                        snapshotGeneration = if (replaced) it.snapshotGeneration + 1 else it.snapshotGeneration,
                    )
                }
                refreshStatusNow()
            } catch (e: Exception) {
                fail(e)
            }
        }
    }

    /**
     * The timed route for the choice in force, built once and reused until
     * the choices that made it — the segment and its clock — change.
     */
    private fun timedRoute(current: UiState, bytes: ByteArray): String =
        current.timedRoute ?: backend.buildTimedRoute(
            bytes, current.selectedSegment,
            if (current.useRecorded) 0.0 else current.speedKMH, current.useRecorded,
        )

    fun evaluate() = evaluateAt(_state.value.departure)

    /**
     * Ask one candidate row for the trip's own timeline. It is the same call
     * the trip panel makes, at the departure the row names, with the stretches
     * asked for: one more read of the one snapshot, and no new rule anywhere.
     *
     * [from] is the comparison the row was drawn in, and a row is only ever
     * answered in the comparison that rendered it. A click from a screen the
     * state has already replaced would otherwise add a departure to a list it
     * is not part of — a candidate the traveler never compared, wearing the
     * snapshot's authority. Refused here, before any input moves.
     */
    fun inspectCandidate(at: String, from: Long) {
        if (_state.value.comparison?.stamp != from) {
            _state.update {
                it.copy(error = "That comparison was replaced. Compare the window again.")
            }
            return
        }
        evaluateAt(departure = at, fromComparison = from)
    }

    /**
     * Place the chosen segment at one instant, timing it first if that has not
     * been done. Asked for a comparison row ([fromComparison] is its stamp),
     * the call also states the trip's stretches — which is why a trip panel's
     * own evaluation and a row's inspection are one function and not two.
     */
    private fun evaluateAt(departure: String, fromComparison: Long? = null) {
        val current = _state.value
        val bytes = current.gpxBytes
        if (bytes == null || current.selectedSegment < 1) {
            _state.update { it.copy(error = "Import a GPX and select one continuous segment first.") }
            return
        }
        val mine = _state.updateAndGet { it.copy(inputGeneration = it.inputGeneration + 1) }.inputGeneration
        val weather = _state.value.snapshotGeneration
        // The one test every publication of this call makes, answered or not.
        // An answer that arrived after its inputs moved says nothing; and an
        // answer standing for a comparison row says nothing once that
        // comparison is gone, replaced, or aged into other weather — it would
        // otherwise arrive as a member of a list it was never compared in.
        val superseded = { state: UiState ->
            state.inputGeneration != mine ||
                (fromComparison != null &&
                    (state.snapshotGeneration != weather || state.comparison?.stamp != fromComparison))
        }
        scope.launch(io) {
            try {
                val timed = timedRoute(current, bytes)
                val request = JSONObject()
                    .put("timedRoute", JSONObject(timed))
                    .put("dir", weatherDir)
                    // Blank means now, resolved here: the binding takes only
                    // instants, never words (mobile.EvaluateTrip).
                    .put("departure", departure.ifBlank { Instant.now().toString() })
                if (fromComparison != null) request.put("timeline", true)
                val answer = JSONObject(backend.evaluateTrip(request.toString()))
                if (!answer.optBoolean("installed", true)) {
                    _state.update {
                        if (superseded(it)) it else it.copy(
                            result = null,
                            error = "No forecast is installed yet. Use Refresh — nothing else contacts the weather source.",
                        )
                    }
                    return@launch
                }
                val result = parseResult(answer)
                _state.update {
                    // The trip panel's own answer states which snapshot it
                    // came from, so it stands on its own. A candidate row's
                    // timeline does not: it belongs to a comparison, and the
                    // digest is what the binding read the answer from. A row
                    // whose comparison is gone, or whose answer came from a
                    // payload that comparison never described, is a click on
                    // an old screen rather than a fact about the trip.
                    val fromAnotherForecast = it.comparison?.snapshot?.digest != null &&
                        result.digest != null && it.comparison.snapshot.digest != result.digest
                    when {
                        superseded(it) -> it
                        fromComparison != null && fromAnotherForecast -> it.copy(
                            error = "The weather changed while that departure was being read. " +
                                "Compare the window again.",
                        )

                        else -> it.copy(result = result, timedRoute = timed, error = null)
                    }
                }
            } catch (e: Exception) {
                _state.update { if (superseded(it)) it else it.copy(error = e.message ?: e.javaClass.simpleName) }
            }
        }
    }

    /**
     * Compare the window: every candidate of it, both endpoints included,
     * against the one snapshot already on the machine. Like an evaluation this
     * contacts nothing — the binding reads the installed forecast and ranks
     * the candidates it could cover (issue #15 criterion 1 and 4) — and an
     * endpoint left blank is the one instant this call was asked at, so the
     * window cannot open a hairline between two readings of the clock.
     */
    fun compare() {
        val current = _state.value
        val bytes = current.gpxBytes
        if (bytes == null || current.selectedSegment < 1) {
            _state.update { it.copy(error = "Import a GPX and select one continuous segment first.") }
            return
        }
        val mine = _state.updateAndGet { it.copy(inputGeneration = it.inputGeneration + 1) }.inputGeneration
        val weather = _state.value.snapshotGeneration
        // One comparison answers from one snapshot, so both of its answers —
        // the list and its absence — and any failure of the call belong to the
        // inputs and the snapshot they were read from, and not to the screen
        // they would otherwise be published onto.
        val superseded = { state: UiState -> state.inputGeneration != mine || state.snapshotGeneration != weather }
        scope.launch(io) {
            try {
                val now = Instant.now().toString()
                val timed = timedRoute(current, bytes)
                val request = JSONObject()
                    .put("timedRoute", JSONObject(timed))
                    .put("dir", weatherDir)
                    .put("earliest", current.earliest.ifBlank { now })
                    .put("latest", current.latest.ifBlank { now })
                    .put("spacingSeconds", current.spacingMinutes * 60L)
                    .toString()
                val answer = JSONObject(backend.compareDepartures(request))
                if (!answer.optBoolean("installed", true)) {
                    _state.update {
                        if (superseded(it)) it else it.copy(
                            comparison = null,
                            error = "No forecast is installed yet. Use Refresh — nothing else contacts the weather source.",
                        )
                    }
                    return@launch
                }
                _state.update {
                    if (superseded(it)) it
                    else it.copy(
                        comparison = comparisonOf(answer).copy(stamp = stamps.incrementAndGet()),
                        timedRoute = timed,
                        error = null,
                    )
                }
            } catch (e: Exception) {
                _state.update { if (superseded(it)) it else it.copy(error = e.message ?: e.javaClass.simpleName) }
            }
        }
    }

    // --- Saved routes: the store's business, not the weather's. Saving,
    // reopening, listing and deleting are file operations inside the Go
    // core over one app-private directory; none of these paths names a
    // cache or lets a request through (issue #16 criterion 2; issue #1
    // story 30).

    fun setSavedName(name: String) {
        // A name to look for on the shelf is not an evaluation input, so it
        // moves no generation and supersedes no answer.
        _state.update { it.copy(savedName = name) }
    }

    /** Read the shelf. Like the weather status, a purely local listing. */
    fun refreshSaved() {
        scope.launch(io) {
            // Counted on this thread, as late as it can be and still
            // precede the disk read: the store may change between the
            // listing's answer and its publication, and a change counted
            // into the state retires the answer.
            val shelf = _state.value.shelfGeneration
            try {
                val answer = JSONObject(backend.listSavedRoutes(JSONObject().put("dir", routesDir).toString()))
                val list = answer.optJSONArray("routes")
                val saved = if (list == null) emptyList()
                    else (0 until list.length()).map { one -> savedRouteOf(list.getJSONObject(one)) }
                _state.update { if (it.shelfGeneration != shelf) it else it.copy(saved = saved) }
            } catch (e: Exception) {
                fail(e)
            }
        }
    }

    /**
     * Keep the chosen segment of the opened file and the clock chosen for
     * it: the traveler's one explicit act, and the only path by which
     * picked bytes outlive the screen (issue #1 story 11). What is kept is
     * the segment and the timing preference — never a departure, and the
     * store directory holds no address of any weather source.
     */
    fun saveRoute() {
        val current = _state.value
        val bytes = current.gpxBytes
        val name = current.savedName.trim()
        if (bytes == null || current.selectedSegment < 1) {
            _state.update { it.copy(error = "There is nothing to save yet: import a GPX and select one continuous segment.") }
            return
        }
        if (name.isEmpty()) {
            _state.update { it.copy(error = "Give the saved route a name you will look for it under.") }
            return
        }
        scope.launch(io) {
            try {
                val request = JSONObject()
                    .put("dir", routesDir)
                    .put("name", name)
                    .put("gpxBase64", java.util.Base64.getEncoder().encodeToString(bytes))
                    .put("segment", current.selectedSegment)
                // The preference is saved if there was one. A screen nobody
                // touched has the default speed showing and no preference
                // held: the route comes back with the clock still to be
                // chosen, not with a preference the traveler never made.
                if (current.timingChosen) {
                    if (current.useRecorded) request.put("recorded", true) else request.put("speedKMH", current.speedKMH)
                }
                val saved = savedRouteOf(JSONObject(backend.saveRoute(request.toString())))
                _state.update {
                    it.copy(
                        shelfGeneration = it.shelfGeneration + 1,
                        saved = listOf(saved) + it.saved.filterNot { one -> one.id == saved.id },
                        // The draft is cleared only if it is still the one
                        // this save was made from: a name typed while the
                        // save was on its way is a newer intent, not a copy
                        // this save may overwrite.
                        savedName = if (it.savedName.trim() == name) "" else it.savedName,
                        error = null,
                    )
                }
                // Then the whole shelf as the store now holds it: the merge
                // above shows this save immediately, and this read is what
                // makes the shelf say everything again rather than only
                // what one action touched.
                refreshSaved()
            } catch (e: Exception) {
                fail(e)
            }
        }
    }

    /**
     * Reopen a saved route: its bytes come back to the picker and its
     * segment and clock come back as the chosen ones — a saved route is a
     * route kept for reuse, not a trip half-taken, so the screen opens with
     * the choices in place and nothing evaluated (issue #1 story 10). The
     * reopening moves the store's bytes and the store's listing only: no
     * call here can reach further than this device.
     */
    fun openSaved(id: String) {
        // The same opening an import gets: everything the screen was
        // answering for retires first, so a stale answer cannot publish
        // onto the reopened route.
        val mine = _state.updateAndGet { it.openingAnotherFile() }.inputGeneration
        scope.launch(io) {
            try {
                val answer = JSONObject(
                    backend.openSavedRoute(JSONObject().put("dir", routesDir).put("id", id).toString())
                )
                val bytes = java.util.Base64.getDecoder().decode(answer.getString("gpxBase64"))
                val segments = inspectSegments(backend.inspectGPX(bytes))
                val segment = answer.getLong("segment")
                val travel = answer.optString("travel")
                val speed = answer.optDoubleOrNull("speedKMH")
                _state.update {
                    if (it.inputGeneration != mine) it
                    else it.copy(
                        gpxBytes = bytes,
                        segments = segments,
                        selectedSegment = if (segments.any { one -> one.index == segment }) segment else 0,
                        useRecorded = travel == "recorded",
                        speedKMH = if (travel == "speed" && speed != null) speed else it.speedKMH,
                        timingChosen = travel.isNotEmpty(),
                    )
                }
            } catch (e: Exception) {
                _state.update { if (it.inputGeneration != mine) it else it.copy(error = e.message ?: e.javaClass.simpleName) }
            }
        }
    }

    /**
     * Remove RainVector's copy of a saved route. The traveler's original
     * GPX was read-only at pick time and the weather cache lives under
     * another directory this call never names (issue #1 story 12); a trip
     * already open on the screen is state, not stored, and stays.
     */
    fun deleteSaved(id: String) {
        scope.launch(io) {
            try {
                backend.deleteSavedRoute(JSONObject().put("dir", routesDir).put("id", id).toString())
                // Counted into the state with the row taken away, so a
                // listing still on its way from before this deletion
                // cannot publish afterwards and put the row back.
                _state.update {
                    it.copy(
                        shelfGeneration = it.shelfGeneration + 1,
                        saved = it.saved.filterNot { one -> one.id == id },
                    )
                }
                refreshSaved()
            } catch (e: Exception) {
                fail(e)
            }
        }
    }

    fun refreshStatus() {
        scope.launch(io) { refreshStatusNow() }
    }

    private fun refreshStatusNow() {
        val request = JSONObject().put("dir", weatherDir).toString()
        try {
            _state.update { it.copy(snapshot = parseSnapshot(JSONObject(backend.snapshotStatus(request)))) }
        } catch (e: Exception) {
            fail(e)
        }
    }

    private fun fail(e: Throwable) {
        _state.update { it.copy(error = e.message ?: e.javaClass.simpleName) }
    }
}

// --- The JSON contract of the binding, read defensively: absent keys stay
// absent rather than pretending to be zero. ---

fun inspectSegments(raw: String): List<SegmentInfo> {
    val list = JSONObject(raw).getJSONArray("segments")
    return (0 until list.length()).map { i ->
        val one = list.getJSONObject(i)
        SegmentInfo(
            index = one.getLong("index"),
            summary = one.getString("summary"),
            speedUsable = one.getBoolean("speedUsable"),
            recordedUsable = one.getBoolean("recordedUsable"),
        )
    }
}

fun savedRouteOf(record: JSONObject) = SavedRouteInfo(
    id = record.getString("id"),
    name = record.getString("name"),
    savedAt = record.optString("savedAt"),
    segment = record.getLong("segment"),
    travel = record.optString("travel"),
    // A recorded route's record names no speed: absent, never zero.
    speedKMH = record.optDoubleOrNull("speedKMH"),
    summary = record.optString("summary"),
)

fun parseSnapshot(answer: JSONObject): SnapshotInfo = SnapshotInfo(
    installed = answer.optBoolean("installed", false),
    usable = answer.optBoolean("usable", true),
    reference = answer.optStringOrNull("reference"),
    ageSeconds = answer.optLongOrNull("ageSeconds"),
    stale = answer.optBooleanOrNull("stale"),
    validFrom = answer.optStringOrNull("validFrom"),
    validTo = answer.optStringOrNull("validTo"),
    measuredFrom = answer.optStringOrNull("measuredFrom"),
    measuredTo = answer.optStringOrNull("measuredTo"),
    provenance = answer.optJSONArray("provenance").stringList(),
    digest = answer.optStringOrNull("digest"),
    base = answer.optStringOrNull("base"),
    reason = answer.optStringOrNull("reason"),
    staleAfterSeconds = answer.optLongOrNull("staleAfterSeconds"),
)

fun metricsOf(answer: JSONObject) = TripMetrics(
    estimate = answer.optBoolean("estimate", false),
    complete = answer.optBoolean("complete", false),
    rainMM = answer.optDoubleOrNull("rainMM"),
    wetSeconds = answer.optLongOrNull("wetSeconds"),
    peakMMPerHour = answer.optDoubleOrNull("peakMMPerHour"),
    coveredSeconds = answer.optLong("coveredSeconds"),
    totalSeconds = answer.optLong("totalSeconds"),
    coveragePercent = answer.optDouble("coveragePercent"),
    noEstimateReason = answer.optStringOrNull("noEstimateReason"),
)

fun candidateOf(answer: JSONObject) = Candidate(
    departure = answer.optString("departure"),
    metrics = metricsOf(answer),
    timeline = answer.optJSONArray("timeline").stretches(),
    timelineTruncated = answer.optBoolean("timelineTruncated", false),
)

fun comparisonOf(answer: JSONObject) = Comparison(
    stamp = 0,
    earliest = answer.optString("earliest"),
    latest = answer.optString("latest"),
    spacingSeconds = answer.optLong("spacingSeconds"),
    travelSeconds = answer.optLong("travelSeconds"),
    travel = answer.optStringOrNull("travel"),
    covered = answer.optInt("covered"),
    candidates = answer.optJSONArray("candidates").candidateList(),
    recommendation = answer.optJSONObject("recommendation")?.let { candidateOf(it) },
    noRecommendationReason = answer.optStringOrNull("noRecommendationReason"),
    snapshot = parseSnapshot(answer),
)

fun parseResult(answer: JSONObject): TripResult = TripResult(
    departure = answer.optString("departure"),
    travel = answer.optStringOrNull("travel"),
    metrics = metricsOf(answer),
    timeline = answer.optJSONArray("timeline").stretches(),
    timelineTruncated = answer.optBoolean("timelineTruncated", false),
    reference = answer.optStringOrNull("reference"),
    ageSeconds = answer.optLongOrNull("ageSeconds"),
    stale = answer.optBoolean("stale"),
    validFrom = answer.optStringOrNull("validFrom"),
    validTo = answer.optStringOrNull("validTo"),
    measuredFrom = answer.optStringOrNull("measuredFrom"),
    measuredTo = answer.optStringOrNull("measuredTo"),
    provenance = answer.optJSONArray("provenance").stringList(),
    digest = answer.optStringOrNull("digest"),
)

private fun JSONArray?.candidateList(): List<Candidate> =
    if (this == null) emptyList() else (0 until length()).map { index -> candidateOf(getJSONObject(index)) }

private fun JSONArray?.stretches(): List<Stretch> =
    if (this == null) emptyList() else (0 until length()).map { index ->
        val one = getJSONObject(index)
        Stretch(
            fromNanos = one.optLong("fromNanos"),
            toNanos = one.optLong("toNanos"),
            fromMetres = one.optDouble("fromMetres"),
            toMetres = one.optDouble("toMetres"),
            state = one.optString("state"),
            rainMM = one.optDoubleOrNull("rainMM"),
            peakMMPerHour = one.optDoubleOrNull("peakMMPerHour"),
        )
    }

private fun JSONArray?.stringList(): List<String> =
    if (this == null) emptyList() else (0 until length()).map { get(it).toString() }

private fun JSONObject.optStringOrNull(key: String): String? =
    if (has(key) && !isNull(key)) optString(key).takeUnless { it.isEmpty() } else null

private fun JSONObject.optLongOrNull(key: String): Long? = if (has(key)) optLong(key) else null
private fun JSONObject.optDoubleOrNull(key: String): Double? = if (has(key)) optDouble(key) else null
private fun JSONObject.optBooleanOrNull(key: String): Boolean? = if (has(key)) optBoolean(key) else null

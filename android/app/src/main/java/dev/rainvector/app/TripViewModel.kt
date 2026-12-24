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
 * timing choice, what the machine holds of weather, and one trip's answer.
 * The rules of what any of it means live in the Go core; this class only
 * moves state and names the five binding calls.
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
    val hostedBase: String = SettingsStore.HOSTED_BASE,
    val segments: List<SegmentInfo>? = null,
    val selectedSegment: Long = 0,
    val speedKMH: Double = 15.0,
    val useRecorded: Boolean = false,
    val snapshot: SnapshotInfo? = null,
    val refresh: RefreshState = RefreshState.Idle,
    val result: TripResult? = null,
    val timedRoute: String? = null,
    val departure: String = "",
    val error: String? = null,
    // The bytes of the imported file travel inside the state and under the
    // same generation as the segments published for them, so an evaluation
    // and an answer can never pair newer bytes with an older file's list.
    val gpxBytes: ByteArray? = null,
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
    val base: String?,
    val reason: String?,
    val staleAfterSeconds: Long?,
)

data class TripResult(
    val estimate: Boolean,
    val complete: Boolean,
    val rainMM: Double?,
    val wetSeconds: Long?,
    val peakMMPerHour: Double?,
    val coveredSeconds: Long,
    val totalSeconds: Long,
    val coveragePercent: Double,
    val departure: String,
    val travel: String?,
    val reference: String?,
    val ageSeconds: Long?,
    val stale: Boolean,
    val validFrom: String?,
    val validTo: String?,
    val measuredFrom: String?,
    val measuredTo: String?,
    val provenance: List<String>,
    val noEstimateReason: String?,
)

class TripViewModel(
    private val backend: RainvectorBackend,
    private val gate: ConfirmationGate,
    private val weatherDir: String,
    private val scope: CoroutineScope,
    private val io: CoroutineDispatcher = Dispatchers.Default,
) {
    /** One input change, counted, whatever the change was. */
    private fun mutate(block: (UiState) -> UiState) = _state.update {
        block(it).copy(inputGeneration = it.inputGeneration + 1)
    }


    private val _state = MutableStateFlow(UiState(confirmed = gate.hostedConfirmed))
    val state: StateFlow<UiState> = _state

    init {
        refreshStatus()
    }

    /**
     * A pick begins: the generation moves now, when the file is chosen, not
     * when its bytes arrive, so two quick picks cannot finish out of order.
     * The returned token hands the read result back to exactly this pick.
     */
    fun importStarted(): Long = _state.updateAndGet {
        it.copy(
            gpxBytes = null, segments = null, selectedSegment = 0, useRecorded = false,
            timedRoute = null, result = null, error = null,
            inputGeneration = it.inputGeneration + 1,
        )
    }.inputGeneration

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
        // new segment may not carry (issue #14 criterion 2).
        mutate { it.copy(selectedSegment = index, useRecorded = false, timedRoute = null, result = null) }
    }

    fun setSpeed(kmh: Double) {
        mutate { it.copy(speedKMH = kmh, useRecorded = false, timedRoute = null, result = null) }
    }

    fun setUseRecorded(use: Boolean) {
        mutate { it.copy(useRecorded = use, timedRoute = null, result = null) }
    }

    fun setDeparture(at: String) {
        // A result belongs to the departure it was evaluated for; editing
        // the instant supersedes it like any other input.
        mutate { it.copy(departure = at, result = null) }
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
                _state.update {
                    it.copy(
                        refresh = RefreshState.Done(
                            status = answer.optString("status"),
                            kind = answer.optString("kind").ifEmpty { null },
                            message = answer.optString("message").ifEmpty { null },
                            notes = notes,
                        ),
                    )
                }
                refreshStatusNow()
            } catch (e: Exception) {
                fail(e)
            }
        }
    }

    /** Evaluate times the chosen segment if that has not been done yet. */
    fun evaluate() {
        val current = _state.value
        val bytes = current.gpxBytes
        if (bytes == null || current.selectedSegment < 1) {
            _state.update { it.copy(error = "Import a GPX and select one continuous segment first.") }
            return
        }
        val mine = _state.updateAndGet { it.copy(inputGeneration = it.inputGeneration + 1) }.inputGeneration
        scope.launch(io) {
            try {
                val timed = backend.buildTimedRoute(
                    bytes, current.selectedSegment,
                    if (current.useRecorded) 0.0 else current.speedKMH, current.useRecorded,
                )
                val request = JSONObject()
                    .put("timedRoute", JSONObject(timed))
                    .put("dir", weatherDir)
                    // Blank means now, resolved here: the binding takes only
                    // instants, never words (mobile.EvaluateTrip).
                    .put("departure", current.departure.ifBlank { Instant.now().toString() })
                    .toString()
                val answer = JSONObject(backend.evaluateTrip(request))
                if (!answer.optBoolean("installed", true)) {
                    _state.update {
                        if (it.inputGeneration != mine) it else it.copy(
                            result = null,
                            error = "No forecast is installed yet. Use Refresh — nothing else contacts the weather source.",
                        )
                    }
                    return@launch
                }
                _state.update {
                    if (it.inputGeneration != mine) it
                    else it.copy(result = parseResult(answer), timedRoute = timed, error = null)
                }
            } catch (e: Exception) {
                _state.update { if (it.inputGeneration == mine) it.copy(error = e.message ?: e.javaClass.simpleName) else it }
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
    base = answer.optStringOrNull("base"),
    reason = answer.optStringOrNull("reason"),
    staleAfterSeconds = answer.optLongOrNull("staleAfterSeconds"),
)

fun parseResult(answer: JSONObject): TripResult = TripResult(
    estimate = answer.optBoolean("estimate", false),
    complete = answer.optBoolean("complete", false),
    rainMM = answer.optDoubleOrNull("rainMM"),
    wetSeconds = answer.optLongOrNull("wetSeconds"),
    peakMMPerHour = answer.optDoubleOrNull("peakMMPerHour"),
    coveredSeconds = answer.optLong("coveredSeconds"),
    totalSeconds = answer.optLong("totalSeconds"),
    coveragePercent = answer.optDouble("coveragePercent"),
    departure = answer.optString("departure"),
    travel = answer.optStringOrNull("travel"),
    reference = answer.optStringOrNull("reference"),
    ageSeconds = answer.optLongOrNull("ageSeconds"),
    stale = answer.optBoolean("stale"),
    validFrom = answer.optStringOrNull("validFrom"),
    validTo = answer.optStringOrNull("validTo"),
    measuredFrom = answer.optStringOrNull("measuredFrom"),
    measuredTo = answer.optStringOrNull("measuredTo"),
    provenance = answer.optJSONArray("provenance").stringList(),
    noEstimateReason = answer.optStringOrNull("noEstimateReason"),
)

private fun JSONArray?.stringList(): List<String> =
    if (this == null) emptyList() else (0 until length()).map { get(it).toString() }

private fun JSONObject.optStringOrNull(key: String): String? =
    if (has(key) && !isNull(key)) optString(key).takeUnless { it.isEmpty() } else null

private fun JSONObject.optLongOrNull(key: String): Long? = if (has(key)) optLong(key) else null
private fun JSONObject.optDoubleOrNull(key: String): Double? = if (has(key)) optDouble(key) else null
private fun JSONObject.optBooleanOrNull(key: String): Boolean? = if (has(key)) optBoolean(key) else null

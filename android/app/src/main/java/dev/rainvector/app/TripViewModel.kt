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
 * timing choice, the chosen weather source and the draft of a self-hosted one,
 * what the machine holds of weather, one trip's answer, one window's
 * comparison of it, and the routes this device has chosen to keep. The
 * rules of what any of it means live in the Go core; this class only moves
 * state and names the twelve binding calls.
 */
sealed class RefreshState {
    data object Idle : RefreshState()
    data object Running : RefreshState()
    data class Done(val status: String, val kind: String?, val message: String?, val notes: List<String>) : RefreshState()
}

/**
 * The source this device is allowed to contact — the one the traveler
 * confirmed or saved, never a guess. An edited draft is not a source
 * (issue #17 criterion 1): refresh, status and evaluation name this, never
 * whatever is typed but unsaved.
 */
sealed class WeatherSource(val base: String) {
    data class Hosted(val address: String) : WeatherSource(address)
    data class SelfHosted(val address: String) : WeatherSource(address)

    /** KNMI direct access: the provider's own API, asked with the
     *  traveler's personal key and no RainVector service between (DESIGN.md
     *  4.3; issue #18). The address is the provider's canonical constant —
     *  a source chosen, never typed. */
    data class Direct(val address: String = SettingsStore.DIRECT_BASE) : WeatherSource(address)
}

/** The result of testing an endpoint, stated apart from the refresh panel's
 *  because a test changes nothing and a refresh might (issue #1 story 41). */
sealed class ConnectionState {
    data object Idle : ConnectionState()
    data object Running : ConnectionState()
    data class Done(val status: String, val kind: String?, val message: String?, val forecasts: List<String>) : ConnectionState()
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
    // The source every weather call names, and the editor's draft of a
    // private one. The draft cannot send a refresh: only saving moves the
    // source beneath it (issue #17 criterion 1). A password never rests in
    // the state: draftPassword lives only between the field and the next
    // save, and saved credentials are read from the vault only inside the
    // call that offers them (issue #1 story 42).
    val source: WeatherSource = WeatherSource.Hosted(SettingsStore.HOSTED_BASE),
    val editingSource: Boolean = false,
    val draftBase: String = "",
    val validatedDraftBase: String? = null,
    val draftProblem: String? = null,
    val draftUser: String = "",
    val draftPassword: String = "",
    val hasSavedCredential: Boolean = false,
    val connection: ConnectionState = ConnectionState.Idle,
    // Direct mode's editor, in the same image: the draft key lives only
    // between the field and the next save or test, and the saved key is
    // read from the vault only inside the call that offers it — the state
    // never holds a key, exactly as it never holds a password (issue #18
    // criterion 1). keyCheck states the verdict of testing the draft key.
    val editingDirect: Boolean = false,
    val draftKey: String = "",
    val hasSavedKey: Boolean = false,
    val keyCheck: ConnectionState = ConnectionState.Idle,
    // Counts the key questions asked, so an answer knows whose it was.
    val keyTicket: Int = 0,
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
    private val secrets: CredentialStore,
    private val apiKeys: ApiKeyStore,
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

    // The saved choice, read once: which source the traveler left this
    // device on yesterday is the source today's screen shows and today's
    // calls name (issue #1 story 40).
    private val savedSource: WeatherSource =
        if (gate.sourceKind == SettingsStore.KIND_CACHE && gate.cacheBase.isNotBlank())
            WeatherSource.SelfHosted(gate.cacheBase)
        else if (gate.sourceKind == SettingsStore.KIND_DIRECT)
            WeatherSource.Direct()
        else
            WeatherSource.Hosted(SettingsStore.HOSTED_BASE)

    private val _state = MutableStateFlow(
        UiState(
            confirmed = gate.hostedConfirmed || savedSource is WeatherSource.SelfHosted ||
                savedSource is WeatherSource.Direct,
            source = savedSource,
        ),
    )
    val state: StateFlow<UiState> = _state

    init {
        // The vault answers for the chosen source's address before the
        // editor ever opens, so "a credential is saved here" is true on
        // screen rather than remembered optimistically (issue #1 story 36),
        // and the same promise about a saved key (issue #18 criterion 1).
        if (savedSource is WeatherSource.SelfHosted) {
            scope.launch(io) {
                val held = secrets.has(savedSource.base)
                _state.update { if (it.source == savedSource) it.copy(hasSavedCredential = held) else it }
            }
        }
        if (savedSource is WeatherSource.Direct) {
            scope.launch(io) {
                val held = apiKeys.hasKey(savedSource.base)
                _state.update { if (it.source == savedSource) it.copy(hasSavedKey = held) else it }
            }
        }
    }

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

    /** Confirming the hosted source is the only thing that makes a hosted
     *  network call possible, and choosing it again is confirmation too. */
    fun confirmHosted() {
        gate.hostedConfirmed = true
        gate.sourceKind = SettingsStore.KIND_HOSTED
        switchTo(WeatherSource.Hosted(SettingsStore.HOSTED_BASE))
    }

    /** Adopt a source, and retire everything that was the previous one's
     *  weather: the shown snapshot, trip result and comparison go, and the
     *  generation they were published under moves with them, so an answer
     *  already on its way from the old source cannot publish into the new
     *  one's screen either (DESIGN.md 4.3.1; issue #1 story 39 — neither
     *  source's data answers for the other). Confirming the source that
     *  already stands is not a change and retires nothing. */
    private fun switchTo(source: WeatherSource) {
        _state.update {
            if (it.source == source) {
                it.copy(confirmed = true, editingSource = false, editingDirect = false, draftPassword = "", draftKey = "")
            } else {
                it.copy(
                    confirmed = true,
                    source = source,
                    editingSource = false,
                    editingDirect = false,
                    draftPassword = "",
                    draftKey = "",
                    snapshotGeneration = it.snapshotGeneration + 1,
                    snapshot = null,
                    result = null,
                    comparison = null,
                    refresh = RefreshState.Idle,
                )
            }
        }
        refreshStatus()
    }

    // --- The self-hosted cache: typed, tested, saved, or not at all. Editing
    // the draft validates it locally and cannot move the selected source or
    // contact the endpoint; only Save does either, and a Save that fails
    // the address check leaves both standing where they were
    // (issue #17 criterion 1; issue #1 stories 33 and 41).

    /** Open the editor. It starts from what is saved, or empty. */
    fun startCacheSetup() {
        val current = _state.value.source
        val base = (current as? WeatherSource.SelfHosted)?.base ?: ""
        _state.update {
            it.copy(
                editingSource = true,
                editingDirect = false,
                draftBase = base,
                validatedDraftBase = base.takeIf { b -> b.isNotBlank() },
                draftProblem = null,
                draftUser = "",
                draftPassword = "",
                connection = ConnectionState.Idle,
            )
        }
        if (base.isNotBlank()) {
            scope.launch(io) {
                val held = secrets.has(base)
                _state.update { if (it.validatedDraftBase == base) it.copy(hasSavedCredential = held) else it }
            }
        }
    }

    /** Leave the editor. The draft password goes with leaving; the draft
     *  address stays only as a draft — saved or discarded, never half. */
    fun cancelCacheSetup() {
        _state.update { it.copy(editingSource = false, draftPassword = "") }
    }

    fun setDraftBase(value: String) {
        // Local validation, so a typo is red before a button is pressed,
        // and the canonical form the save will use is settled before the
        // traveler returns to the field (issue #17 criterion 1).
        // A credential belongs to the address it was typed beside: change
        // the address and the typed password retires with it, before it
        // could be offered to a different front door (issue #1 story 38).
        _state.update {
            it.copy(draftBase = value, validatedDraftBase = null, draftProblem = null, draftPassword = "", connection = ConnectionState.Idle)
        }
        if (value.isBlank()) {
            _state.update { it.copy(hasSavedCredential = false) }
            return
        }
        scope.launch(io) {
            val answer = JSONObject(backend.validateCacheAddress(JSONObject().put("base", value).toString()))
            val canonical = if (answer.optBoolean("ok")) answer.optString("canonical") else null
            // The vault is consulted here, on the io thread: whether this
            // very address already holds a credential is what the password
            // field promises about being left blank (issue #1 story 36).
            val held = canonical != null && secrets.has(canonical)
            _state.update {
                if (it.draftBase != value) it
                else if (canonical != null)
                    it.copy(validatedDraftBase = canonical, draftProblem = null, hasSavedCredential = held)
                else it.copy(draftProblem = answer.optString("error"), hasSavedCredential = false)
            }
        }
    }

    fun setDraftUser(value: String) {
        _state.update { it.copy(draftUser = value) }
    }

    fun setDraftPassword(value: String) {
        _state.update { it.copy(draftPassword = value) }
    }

    /** The explicit connection test: one catalog GET of the *draft*, with a
     *  credential only if one was typed or is saved for that very address.
     *  It changes no source, installs nothing, and forgets nothing —
     *  a question, not a commitment (issue #1 stories 35 and 41). */
    fun testConnection() {
        // The whole draft is read once, here, before any suspension: what
        // is tested is one moment's address, user and password together,
        // never the address of one moment with the password of a later
        // one — a credential follows only the address it was typed beside
        // (issue #1 story 38; ADR 0004).
        val draft = _state.value
        val typed = draft.draftBase
        val typedUser = draft.draftUser
        val typedPassword = draft.draftPassword
        _state.update { it.copy(connection = ConnectionState.Running, error = null) }
        if (typed.isBlank()) {
            // The button is never disabled for an empty field; the empty
            // field itself is the answer, as the actionable kind the
            // screen explains (issue #17 criterion 1).
            _state.update {
                it.copy(connection = ConnectionState.Done("failed", "address", "No cache address was given.", emptyList()))
            }
            return
        }
        scope.launch(io) {
            val validated = try {
                JSONObject(backend.validateCacheAddress(JSONObject().put("base", typed).toString()))
            } catch (e: Exception) {
                _state.update { if (it.draftBase != typed) it else it.copy(connection = failConnection(e)) }
                return@launch
            }
            if (!validated.optBoolean("ok")) {
                _state.update {
                    if (it.draftBase != typed) it
                    else it.copy(
                        draftProblem = validated.optString("error"),
                        connection = ConnectionState.Done("failed", "address", validated.optString("error"), emptyList()),
                    )
                }
                return@launch
            }
            val canonical = validated.getString("canonical")
            if (namesHostedCache(canonical)) {
                // Asking the hosted service whether it is up is not a
                // question the self-hosted editor exists to ask — the
                // hosted cache is chosen, not tested (issue #1 story 37).
                _state.update {
                    if (it.draftBase != typed) it
                    else it.copy(
                        connection = ConnectionState.Done(
                            "failed", "address",
                            "That is the RainVector hosted cache. Leave this editor and press “Use the RainVector cache” to choose it.",
                            emptyList(),
                        ),
                    )
                }
                return@launch
            }
            if (namesKNMIEndpoint(canonical)) {
                // A cache password must never be aimed at the provider's
                // API; the question to ask KNMI is a key's question, and
                // direct mode's editor is where it gets asked (issue #18
                // criterion 3).
                _state.update {
                    if (it.draftBase != typed) it
                    else it.copy(
                        connection = ConnectionState.Done(
                            "failed", "address",
                            "That address is the KNMI Open Data API, not a RainVector cache. Ask KNMI a key's question in the direct-mode editor instead.",
                            emptyList(),
                        ),
                    )
                }
                return@launch
            }
            val request = JSONObject().put("base", typed)
            val credential = typedPassword.takeIf { it.isNotEmpty() }?.let { Credential(typedUser, it) }
                ?: secrets.credential(canonical)
            credential?.let { request.put("user", it.user).put("password", it.password) }
            val answer = try {
                JSONObject(backend.testCache(request.toString()))
            } catch (e: Exception) {
                _state.update { if (it.draftBase != typed) it else it.copy(connection = failConnection(e)) }
                return@launch
            }
            val forecasts = answer.optJSONArray("forecasts").let { list ->
                if (list == null) emptyList() else (0 until list.length()).map { one ->
                    val entry = list.getJSONObject(one)
                    "${entry.optString("provider")}/${entry.optString("region")}"
                }
            }
            val connection = ConnectionState.Done(
                status = answer.optString("status"),
                kind = answer.optString("kind").ifEmpty { null },
                // On an ok answer the message field carries the protocol
                // version the catalog stated — what the traveler wants to
                // see beside "reachable"; on a failed one it carries the
                // reason the screen explains (issue #17 criterion 1).
                message = if (answer.optString("status") == "ok") answer.optString("protocol")
                else answer.optString("message").ifEmpty { null },
                forecasts = forecasts,
            )
            _state.update { if (it.draftBase != typed) it else it.copy(connection = connection) }
        }
    }

    /** Keep this address as the source. The credential is saved only if a
     *  password was typed — an empty password field means "leave what is
     *  saved for this address alone", not "delete it"; deletion is the
     *  explicit button (issue #1 story 36). A rejected address saves
     *  nothing and disturbs nothing (issue #1 story 41). */
    fun savePrivateSource() {
        // One moment's draft, captured before any suspension, exactly as
        // for the test: the credential saved is the one typed beside this
        // address (issue #1 story 38).
        val draft = _state.value
        val typed = draft.draftBase
        val typedUser = draft.draftUser
        val typedPassword = draft.draftPassword
        scope.launch(io) {
            val validated = try {
                JSONObject(backend.validateCacheAddress(JSONObject().put("base", typed).toString()))
            } catch (e: Exception) {
                _state.update { if (it.draftBase != typed) it else it.copy(error = e.localizedMessage) }
                return@launch
            }
            if (!validated.optBoolean("ok")) {
                _state.update {
                    if (it.draftBase != typed) it
                    else it.copy(draftProblem = validated.optString("error"), error = "The cache address was not saved: ${validated.optString("error")}")
                }
                return@launch
            }
            val canonical = validated.getString("canonical")
            if (namesHostedCache(canonical)) {
                // The hosted cache is chosen, not typed. Saving it here
                // would dress a hosted source in self-hosted mode's
                // promises — issue #1 story 37 counts on those promises
                // meaning what they say, whatever port spelling the
                // address happens to use.
                _state.update {
                    if (it.draftBase != typed) it
                    else it.copy(
                        draftProblem = "That is the RainVector hosted cache.",
                        error = "That address is the RainVector hosted cache. Choose “Use the RainVector cache” instead of saving it.",
                    )
                }
                return@launch
            }
            if (namesKNMIEndpoint(canonical)) {
                // Saving the provider's address as a cache address would
                // dress direct mode in a cache's promises — and put a
                // password field where a key belongs (issue #18 criterion 3).
                _state.update {
                    if (it.draftBase != typed) it
                    else it.copy(
                        draftProblem = "That is the KNMI Open Data API.",
                        error = "That address is the KNMI Open Data API, not a RainVector cache. Enter your key under the KNMI direct source instead.",
                    )
                }
                return@launch
            }
            if (typedPassword.isNotEmpty()) {
                secrets.save(canonical, Credential(typedUser, typedPassword))
            }
            val held = if (typedPassword.isNotEmpty()) true else secrets.has(canonical)
            gate.sourceKind = SettingsStore.KIND_CACHE
            gate.cacheBase = canonical
            _state.update {
                if (it.draftBase != typed) it
                else it.copy(validatedDraftBase = canonical, draftPassword = "", hasSavedCredential = held, error = null)
            }
            switchTo(WeatherSource.SelfHosted(canonical))
        }
    }

    private fun failConnection(e: Exception): ConnectionState.Done =
        ConnectionState.Done("failed", "other", e.localizedMessage ?: e.toString(), emptyList())

    /** Whether a canonical address names the RainVector hosted cache under
     *  any spelling — the default port, a trailing slash, host case are
     *  spellings, not servers. The hosted cache is chosen from the list,
     *  never typed into the self-hosted field (issue #1 story 37). */
    private fun namesHostedCache(canonical: String): Boolean {
        val withoutScheme = canonical.substringAfter("//")
        val authority = withoutScheme.substringBefore('/')
        // The port is compared as a number, because ":0443" is one port
        // under two spellings and a guard on characters would let the
        // second one through.
        val port = authority.substringAfterLast(':', "")
        val defaultPort = port.isEmpty() || port.toIntOrNull() == 443
        val path = "/" + withoutScheme.substringAfter('/', "").trimEnd('/')
        return defaultPort && canonicalHost(canonical) == SettingsStore.HOSTED_BASE.substringAfter("//").lowercase() && path == "/"
    }

    /** The host of a canonical address, lower-cased: port and path belong
     *  to whichever service lives at the host, and a guard on the host
     *  alone — which is what these two guards are — cannot be fooled by
     *  either (issue #1 story 37; issue #18 criterion 3). */
    private fun canonicalHost(canonical: String): String {
        val authority = canonical.substringAfter("//").substringBefore('/')
        // Root-dot aside: the endpoint spelled formally is the same
        // endpoint, and no guard may let one password past what the other
        // is refused for.
        return authority.substringBeforeLast(':', authority).removeSuffix(".").lowercase()
    }

    /** Direct mode's key: entered, tested, saved, replaced or deleted, in the
     *  shape the cache editor set and the provider's answer decides (issue #18
     *  criterion 1). Nothing here is a source change: only saving the key and
     *  choosing direct mode moves the source, and testing a key is a question
     *  to KNMI, not a commitment to anything. */
    fun startDirectSetup() {
        _state.update {
            it.copy(
                editingDirect = true,
                editingSource = false,
                draftKey = "",
                keyCheck = ConnectionState.Idle,
            )
        }
        scope.launch(io) {
            val held = apiKeys.hasKey(SettingsStore.DIRECT_BASE)
            _state.update { if (it.editingDirect) it.copy(hasSavedKey = held) else it }
        }
    }

    /** Leave the editor; the typed key goes with leaving, saved or discarded,
     *  never half — the same rule the password field lives by. */
    fun cancelDirectSetup() {
        _state.update { it.copy(editingDirect = false, draftKey = "") }
    }

    fun setDraftKey(value: String) {
        _state.update { it.copy(draftKey = value, keyCheck = ConnectionState.Idle) }
    }

    /** Validate a key the only way that means anything: one bounded question
     *  to KNMI's own API, no download, no install, no source moved, and no
     *  RainVector service asked (issue #18 criterion 1). A blank field tests
     *  the saved key if one is saved — "does what this device holds still
     *  work" — and is itself the answer when nothing is. */
    fun testKey() {
        val draft = _state.value.draftKey
        // The ticket is this question's signature: only its own answers
        // speak for it, and an answer that arrives retired goes quiet
        // rather than leaving the spinner of a question nobody waits for.
        val ticket = _state.updateAndGet {
            it.copy(keyCheck = ConnectionState.Running, error = null, keyTicket = it.keyTicket + 1)
        }.keyTicket
        scope.launch(io) {
            val request = JSONObject().put("base", SettingsStore.DIRECT_BASE)
            // The question is about the key the field held at the tap,
            // however the field moved while the question was queued.
            val typed = draft
            val key = typed.ifEmpty { apiKeys.apiKey(SettingsStore.DIRECT_BASE) }
            if (key == null) {
                _state.update {
                    when {
                        it.keyTicket != ticket -> it
                        // The field holds a key now; the nothing-was-given
                        // answer describes a question nobody is asking.
                        it.draftKey != typed -> it.copy(keyCheck = ConnectionState.Idle)
                        else -> it.copy(keyCheck = ConnectionState.Done("failed", "credential", "No key was given, and none is saved.", emptyList()))
                    }
                }
                return@launch
            }
            request.put("key", key)
            val answer = try {
                JSONObject(backend.testKNMI(request.toString()))
            } catch (e: Exception) {
                _state.update {
                    when {
                        it.keyTicket != ticket -> it
                        it.draftKey != typed -> it.copy(keyCheck = ConnectionState.Idle)
                        typed.isEmpty() && apiKeys.apiKey(SettingsStore.DIRECT_BASE) != key ->
                            it.copy(keyCheck = ConnectionState.Idle)
                        else -> it.copy(keyCheck = failConnection(e))
                    }
                }
                return@launch
            }
            val check = ConnectionState.Done(
                status = answer.optString("status"),
                kind = answer.optString("kind").ifEmpty { null },
                // On an ok answer the message field names the newest forecast
                // the provider will hand out — the proof a key can reach real
                // weather; on a failed one, the reason the screen explains.
                message = if (answer.optString("status") == "ok") answer.optString("latestFile").ifEmpty { null }
                else answer.optString("message").ifEmpty { null },
                forecasts = emptyList(),
            )
            // The verdict belongs to the one key the provider actually
            // answered. Whatever became of that key meanwhile — deleted, or
            // replaced while the question was on its way — an answer about
            // a different secret states nothing (issue #18 criterion 1:
            // replacing and deleting are the last word, not the answer).
            _state.update {
                when {
                    it.keyTicket != ticket -> it
                    it.draftKey != typed -> it.copy(keyCheck = ConnectionState.Idle)
                    // The vault is asked at the moment of publication,
                    // not before: a deletion that lands even a hair
                    // earlier retires the answer itself.
                    typed.isEmpty() && apiKeys.apiKey(SettingsStore.DIRECT_BASE) != key ->
                        it.copy(keyCheck = ConnectionState.Idle)
                    else -> it.copy(keyCheck = check)
                }
            }
        }
    }

    /** Save the key and switch to direct mode. An empty field means "leave
     *  the saved key alone" — but with no key saved and none typed there is
     *  nothing to switch to, and that is said, not guessed. Deletion is the
     *  explicit button, never the blank field. */
    fun saveDirectSource() {
        val typed = _state.value.draftKey
        scope.launch(io) {
            if (typed.isNotEmpty()) {
                apiKeys.saveKey(SettingsStore.DIRECT_BASE, typed)
            }
            val held = if (typed.isNotEmpty()) true else apiKeys.hasKey(SettingsStore.DIRECT_BASE)
            if (!held) {
                _state.update {
                    it.copy(error = "Direct mode needs your KNMI Open Data key; nothing was switched.")
                }
                return@launch
            }
            gate.sourceKind = SettingsStore.KIND_DIRECT
            _state.update { it.copy(draftKey = "", hasSavedKey = true, error = null) }
            switchTo(WeatherSource.Direct())
        }
    }

    /** Delete the saved key. The source may still name direct mode; the next
     *  refresh then answers credential with no request made, and the traveler
     *  decides what comes next — no source is silently switched (issue #18
     *  criterion 2's no-switching rule, in the other direction). */
    fun clearDirectKey() {
        scope.launch(io) {
            apiKeys.clearKey(SettingsStore.DIRECT_BASE)
            _state.update {
                it.copy(
                    hasSavedKey = false,
                    // A verdict about the saved key says nothing once the
                    // saved key is gone; a verdict about a typed draft
                    // still stands as an answer about that draft.
                    keyCheck = if (it.draftKey.isEmpty()) ConnectionState.Idle else it.keyCheck,
                )
            }
        }
    }

    /** Whether a canonical address names the KNMI Open Data API under any
     *  spelling — the host is the provider's, and neither the port nor the
     *  case is a different service. The cache editor must never aim a cache
     *  password at it; direct mode is where that host is spoken to, and it
     *  takes a key (issue #18 criterion 3). */
    private fun namesKNMIEndpoint(canonical: String): Boolean =
        canonicalHost(canonical) == SettingsStore.DIRECT_BASE.substringAfter("//").substringBefore('/')

    /** Delete the saved credential for the address in the editor — replace
     *  is saving a new password over it, delete is this (issue #1 story
     *  36). The address itself and its weather stay. */
    fun clearCredential() {
        val base = _state.value.validatedDraftBase ?: return
        scope.launch(io) {
            secrets.clear(base)
            _state.update { if (it.validatedDraftBase == base) it.copy(hasSavedCredential = false) else it }
        }
    }

    /**
     * Refresh is its own action, never part of import, timing, or evaluation
     * (issue #14 criterion 3), and it asks the selected source and no
     * other. A hosted source refuses before it is ever confirmed; a
     * private one was chosen by typing and saving its own address, which
     * is the confirmation that mode has. A credential travels only here,
     * only for the address it was saved for, read from the Keystore vault
     * at the moment of the call (issue #17 criterion 2; issue #1 stories
     * 36 and 39).
     */
    fun refresh() {
        // Source and generation from one read: the answer may publish only
        // while the source it asked is still the source the screen shows.
        val current = _state.value
        val source = current.source
        val weather = current.snapshotGeneration
        if (source is WeatherSource.Hosted && !gate.hostedConfirmed) {
            _state.update {
                it.copy(error = "Confirm the weather source before refreshing; nothing is contacted before that.")
            }
            return
        }
        _state.update { it.copy(refresh = RefreshState.Running, error = null) }
        scope.launch(io) {
            val request = JSONObject()
                .put("base", source.base)
                .put("dir", weatherDir)
            if (source is WeatherSource.SelfHosted) {
                secrets.credential(source.base)?.let {
                    request.put("user", it.user).put("password", it.password)
                }
            }
            try {
                // Direct mode's key travels only here and only to the
                // provider, read at the moment of the call; with no key
                // saved the answer is credential and no request is made
                // (issue #18 criteria 1 and 3). The device names its own
                // RainVector services so the provider — or a lie told in
                // its name by a redirect — cannot make a request to them
                // on direct mode's behalf (criterion 3).
                val answer = JSONObject(
                    if (source is WeatherSource.Direct) {
                        apiKeys.apiKey(source.base)?.let { request.put("key", it) }
                        request.put(
                            "blockHosts",
                            JSONArray().apply {
                                listOf(SettingsStore.HOSTED_BASE, gate.cacheBase)
                                    .filter { it.isNotBlank() }
                                    .forEach { put(java.net.URI(it).host?.removePrefix("[")?.removeSuffix("]") ?: it) }
                            },
                        )
                        backend.refreshDirect(request.toString())
                    } else {
                        backend.refreshFromCache(request.toString())
                    },
                )
                val notes = answer.optJSONArray("notes").stringList()
                val status = answer.optString("status")
                val replaced = status == "refreshed"
                _state.update {
                    // A source switch while this refresh was in flight moved
                    // the weather generation: what the old source said is
                    // then no answer for the new one (issue #1 story 39).
                    if (it.snapshotGeneration != weather) it
                    else it.copy(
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
                // An error says the same kind of thing an answer would: an
                // old source's failure is no news after a switch.
                _state.update { if (it.snapshotGeneration != weather) it else it.copy(error = e.message ?: e.javaClass.simpleName) }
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
        // The snapshot generation rides in the same read as the source the
        // request will name: one answer, one moment behind it, never an
        // older source paired with a newer guard.
        val weather = current.snapshotGeneration
        // The one test every publication of this call makes, answered or not.
        // An answer that arrived after its inputs moved says nothing — and
        // the weather it read counts as an input: a source switch moves the
        // weather generation, so an evaluation of the old source's record
        // cannot land under the new one (issue #1 story 39; issue #17
        // criterion 3). An answer standing for a comparison row says nothing
        // once that comparison is gone or replaced — it would otherwise
        // arrive as a member of a list it was never compared in.
        val superseded = { state: UiState ->
            state.inputGeneration != mine || state.snapshotGeneration != weather ||
                (fromComparison != null && state.comparison?.stamp != fromComparison)
        }
        scope.launch(io) {
            try {
                val timed = timedRoute(current, bytes)
                val request = JSONObject()
                    .put("timedRoute", JSONObject(timed))
                    .put("dir", weatherDir)
                    // The evaluation reads the selected source's record and
                    // no other's: after a switch this trip is either
                    // answered from the new cache's weather or it says
                    // there is none (issue #17 criterion 3).
                    .put("base", current.source.base)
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
        val weather = current.snapshotGeneration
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
                    .put("base", current.source.base)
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
        // The status is asked per source: what the hosted cache left in the
        // directory is not what the self-hosted source has, and the panel says
        // so by showing nothing installed rather than someone else's
        // forecast (issue #17 criterion 3). The generation rides along as the
        // source it was asked for: an answer about the old source after a
        // switch says nothing about the new one.
        val current = _state.value
        val weather = current.snapshotGeneration
        val request = JSONObject()
            .put("dir", weatherDir)
            .put("base", current.source.base)
            .toString()
        try {
            val status = parseSnapshot(JSONObject(backend.snapshotStatus(request)))
            _state.update { if (it.snapshotGeneration != weather) it else it.copy(snapshot = status) }
        } catch (e: Exception) {
            _state.update { if (it.snapshotGeneration != weather) it else it.copy(error = e.message ?: e.javaClass.simpleName) }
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

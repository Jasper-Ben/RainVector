// SPDX-License-Identifier: MIT
package dev.rainvector.app

import androidx.lifecycle.ViewModel
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.cancel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.flow.updateAndGet
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.launch
import org.json.JSONArray
import org.json.JSONObject
import java.math.BigDecimal
import java.math.RoundingMode
import java.text.DecimalFormatSymbols
import java.time.Clock
import java.time.Instant
import java.time.LocalDate
import java.time.LocalDateTime
import java.time.ZoneId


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

    /**
     * One refresh's whole account: the aggregate verdict over every product
     * the cache was asked for, and what each product itself did — refreshed,
     * current, keeping, absent for an optional product the cache publishes
     * nothing of, or failed with its own kind. A single product's failure
     * never stands for the other's success, and one success never hides the
     * other's failure (issue #50 criterion 2). [products] is empty only for
     * an address-level failure, where no request went out at all.
     */
    data class Done(
        val status: String,
        val kind: String?,
        val message: String?,
        val notes: List<CacheNotice>,
        val products: List<RefreshOutcome> = emptyList(),
    ) : RefreshState()
}

/** What one refresh attempt did for one product. */
data class CacheNotice(val code: String, val args: List<String> = emptyList())
data class ProvenancePart(val code: String, val args: List<String> = emptyList())

data class RefreshOutcome(
    val product: String,
    val status: String,
    val kind: String?,
    val message: String?,
    val notes: List<CacheNotice>,
)

/**
 * The source this device is allowed to contact — the one the traveler
 * confirmed or saved, never a guess. An edited draft is not a source
 * (issue #17 criterion 1): refresh, status and evaluation name this, never
 * whatever is typed but unsaved.
 */
sealed class WeatherSource(val base: String) {
    data class Hosted(val address: String) : WeatherSource(address)
    data class SelfHosted(val address: String) : WeatherSource(address)
}
/**
 * A picker choice stays a local date and clock time until the binding
 * boundary. `Now` is resolved once against the answer time; a picked moment
 * already passed rolls to the same clock time tomorrow.
 */
sealed interface DepartureTime {
    data object Now : DepartureTime
    data class Picked(val localDateTime: LocalDateTime) : DepartureTime

    fun resolvedLocalDateTime(answerTime: Instant, zone: ZoneId): LocalDateTime =
        when (this) {
            Now -> LocalDateTime.ofInstant(answerTime, zone)
            is Picked -> resolvePickedDeparture(localDateTime, answerTime, zone).localDateTime
        }

    fun resolvedInstant(answerTime: Instant, zone: ZoneId): Instant =
        when (this) {
            Now -> answerTime
            is Picked -> resolvePickedDeparture(localDateTime, answerTime, zone).instant
        }

    fun bindingTimestamp(answerTime: Instant, zone: ZoneId): String =
        resolvedInstant(answerTime, zone).toString()
}

private data class ResolvedDeparture(val localDateTime: LocalDateTime, val instant: Instant)

private fun resolvePickedDeparture(
    picked: LocalDateTime,
    answerTime: Instant,
    zone: ZoneId,
): ResolvedDeparture {
    val today = answerTime.atZone(zone).toLocalDate()
    val requestedDate = maxOf(picked.toLocalDate(), today)

    fun candidates(date: LocalDate): List<ResolvedDeparture> {
        val local = LocalDateTime.of(date, picked.toLocalTime())
        val offsets = zone.rules.getValidOffsets(local)
        return if (offsets.isEmpty()) {
            val adjusted = local.atZone(zone)
            listOf(ResolvedDeparture(adjusted.toLocalDateTime(), adjusted.toInstant()))
        } else {
            offsets.map { offset -> ResolvedDeparture(local, local.atOffset(offset).toInstant()) }
        }
    }

    val requested = candidates(requestedDate)
    val selected = if (requestedDate == today) {
        requested.filter { it.instant.isAfter(answerTime) }.minByOrNull { it.instant }
    } else {
        requested.minByOrNull { it.instant }
    }
    return selected ?: candidates(today.plusDays(1)).minBy { it.instant }
}

/** The traveler's day-or-night choice (issue #43 criterion 6): the device's
 *  own schedule, or a light or dark screen picked over it. The choice moves
 *  no input and asks nothing of any network; it is applied the moment it is
 *  made and read again from the store on the next launch. */
enum class Appearance {
    System,
    Light,
    Dark,
    ;

    /** The stored spelling, named by the store itself so the way a choice
     *  is written and the way it is read back are one mapping, not two
     *  that must agree (issue #43 criterion 6). */
    val raw: String
        get() = when (this) {
            System -> SettingsStore.APPEARANCE_SYSTEM
            Light -> SettingsStore.APPEARANCE_LIGHT
            Dark -> SettingsStore.APPEARANCE_DARK
        }

    companion object {
        /** The stored spelling answers; anything it does not know is the
         *  absence of a choice, so a store written by a future build can
         *  never invent an appearance this one cannot draw. */
        fun parse(raw: String): Appearance =
            entries.firstOrNull { one -> one.raw == raw } ?: System
    }
}

/** Which half of the day the screen draws in: the picked appearance wins,
 *  and `System` leaves the verdict to the device (issue #43 criterion 6). */
internal fun isDark(appearance: Appearance, systemDark: Boolean): Boolean = when (appearance) {
    Appearance.System -> systemDark
    Appearance.Light -> false
    Appearance.Dark -> true
}

/** The result of testing an endpoint, stated apart from the refresh panel's
 *  because a test changes nothing and a refresh might (issue #1 story 41). */
sealed class ConnectionState {
    data object Idle : ConnectionState()
    data object Running : ConnectionState()

    /** [key] names the answer's own sentence in resources when one fits
     *  (the editor's guards); otherwise the screen reads [kind] and
     *  [message], which are what the endpoint itself said (issue #42
     *  criterion 4). */
    data class Done(
        val status: String,
        val kind: String?,
        val message: String?,
        val forecasts: List<String>,
        val key: Int = 0,
    ) : ConnectionState() {
        /** The sentence of the editor guard that refused this Save, if any
         *  — named, so the screen never has to read 0 as "none" (issue #42
         *  criterion 4). */
        val guardKey: Int? get() = key.takeIf { it != 0 }
    }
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
    val selectedCredentialReadFailed: Boolean = false,
    val credentialRevisions: Map<String, Long> = emptyMap(),
    val connection: ConnectionState = ConnectionState.Idle,
    val connectionGeneration: Long = 0,
    // Which screen the bar frames: the trip screen, or Settings. Opening
    // and closing it changes no input, moves no generation and asks
    // nothing of any network — Settings is a place, not an action
    // (issue #43 criteria 1 and 7).
    val settingsOpen: Boolean = false,
    // The day-or-night choice, read from the store when this state is
    // first built so a relaunch opens in the same half of the day the
    // traveler left it in (issue #43 criterion 6).
    val appearance: Appearance = Appearance.System,
    val segments: List<SegmentInfo>? = null,
    val selectedSegment: Long = 0,
    val speedKMH: Double = 15.0,
    // The speed field's raw text: an unfinished number stays on the field
    // where it was typed, and the last valid speed keeps its meaning until
    // a valid one replaces it (issue #38, timing controls).
    val speedText: String = "15.0",
    val useRecorded: Boolean = false,
    // Has the traveler laid a hand on the clock at all? The screen shows a
    // speed to anyone, but a screen nobody touched states no preference,
    // and a saved route keeps a preference only if it was ever one
    // (issue #16 story 10, "optionally with travel-time preferences").
    val timingChosen: Boolean = false,
    val snapshot: SnapshotInfo? = null,
    val snapshotLoading: Boolean = true,
    val snapshotStatusFailed: Boolean = false,
    val refresh: RefreshState = RefreshState.Idle,
    val result: TripResult? = null,
    val timedRoute: String? = null,
    val departure: DepartureTime = DepartureTime.Now,
    // Both endpoints begin at the comparison's one answer time. A picked
    // local date and clock time stays structured until the binding boundary.
    val earliest: DepartureTime = DepartureTime.Now,
    val latest: DepartureTime = DepartureTime.Now,
    val spacingSeconds: Long = 300,
    // Keep an unfinished numeric edit visible; spacingSeconds retains the
    // last positive value until the traveler finishes a valid replacement.
    val spacingText: String = "5",
    val comparison: Comparison? = null,
    // The last action that failed, stated by the section it failed in and
    // the sentence that names it (issue #42 criterion 6): the screen says
    // it near the thing that failed, not at the top of a scroll the
    // traveler has already left behind. The words themselves live in
    // resources; the ViewModel can hold an id and one detail value, and
    // nothing else (issue #42 criterion 4).
    val error: ScreenError? = null,
    // An answer on its way says so (issue #42 criterion 6): the section
    // that asked shows it is working while the binding is reading.
    val evaluating: Boolean = false,
    val comparing: Boolean = false,
    // Reading and parsing a picked file is the route card's work, and it
    // says so (issue #42 criterion 6): the pick is not an empty route
    // waiting for its bytes to appear out of nowhere.
    val importing: Boolean = false,
    // A tapped comparison row says on the row itself that its re-answer is
    // on its way: the question was asked about that departure, so the sign
    // belongs there, where the traveler's finger still is (issue #42
    // criterion 6).
    val inspecting: String? = null,
    val openingSavedId: String? = null,
    // The bytes of the imported file travel inside the state and under the
    // same generation as the segments published for them, so an evaluation
    // and an answer can never pair newer bytes with an older file's list.
    // An import stays inside this state — the only copy that outlives the
    // screen is one the traveler explicitly saved (issue #1 story 11).
    val gpxBytes: ByteArray? = null,
    // Where a handed-in route came from: the name the sender's provider
    // gave it, and which door it came through — the share sheet or an
    // open-with. The bytes ride under the same generation as every other
    // import; this value only lets the card say where the route came
    // from (issue #45 criteria 2 and 5). A picked file carries none.
    val routeOrigin: RouteOrigin? = null,
    // What the store holds, newest first: names, segments and clocks, never
    // departures (GLOSSARY "Saved route").
    val saved: List<SavedRouteInfo> = emptyList(),
    val savedLoading: Boolean = true,
    val savedListFailed: Boolean = false,
    val savedName: String = "",
    val savingRoute: Boolean = false,
    val deletingSavedIds: Set<String> = emptySet(),
    // Counted inside the state, like inputGeneration, so a listing's
    // publication cannot pass its check and land after a save or a delete
    // it knew nothing about: the check and the shelf ride the same
    // compare-and-set.
    val shelfGeneration: Long = 0,
)

/** The part of the screen an action belongs to, and a failure of it is
 *  stated in (issue #42 criterion 6). */
enum class ErrorAt { Weather, Source, Route, Saved, Timing, Window }

/**
 * A failure as the state carries it: the section it happened in, the
 * resource that names it, and one detail the action learned (issue #42
 * criterion 4 — the sentence itself never lives in interface code).
 */
data class ScreenError(
    val at: ErrorAt,
    val key: Int,
    val detail: String? = null,
    val products: List<String> = emptyList(),
    /** The comparison row this failure belongs to, when it belongs to one:
     *  an answer asked about one departure states itself on that row, not
     *  beside a button the traveler may not even be looking at (issue #42
     *  criterion 6). */
    val row: String? = null,
)

/** Whether typed text is a speed a trip can be timed with: a number that
 *  is finite and above zero. One rule, read the same by the field's own
 *  warning and by the timing that consumes it. */
internal fun parseSpeed(raw: String): Double? =
    raw.toDoubleOrNull()?.takeIf { one -> one.isFinite() && one > 0.0 }

private const val MAX_SPACING_SECONDS = Long.MAX_VALUE / 1_000_000_000L

/**
 * Parse minutes into the positive, whole-second interval the binding accepts.
 * A fractional second rounds up so every positive value remains usable.
 */
internal fun parseSpacingSeconds(raw: String): Long? {
    val decimal = DecimalFormatSymbols.getInstance().decimalSeparator
    val normalized = if (decimal == '.') raw else raw.replace(decimal, '.')
    val minutes = normalized.toBigDecimalOrNull()?.takeIf { it.signum() > 0 } ?: return null
    return try {
        val seconds = minutes.multiply(BigDecimal.valueOf(60))
        if (seconds <= BigDecimal.ONE) return 1L
        if (seconds > BigDecimal.valueOf(MAX_SPACING_SECONDS)) return null
        seconds.setScale(0, RoundingMode.CEILING).longValueExact()
    } catch (_: ArithmeticException) {
        null
    }
}

/** One kept route as the store states it: a name, a segment and a clock. */
data class SavedRouteInfo(
    val id: String,
    val name: String,
    val savedAt: String,
    val segment: Long,
    val travel: String,
    val speedKMH: Double?,
    val description: SegmentDescription?,
)

data class SegmentDescription(
    val points: Int,
    val metres: Double,
    val timing: String,
    val timed: Int,
    val unreadable: Int,
    val durationNanos: Long,
    val speedUsable: Boolean,
    val recordedUsable: Boolean,
)

data class SegmentInfo(
    val index: Long,
    val description: SegmentDescription?,
    val speedUsable: Boolean,
    val recordedUsable: Boolean,
)

/**
 * How a route arrived from outside this app. The picked file needs no
 * entry: the traveler hunted the picker themselves, and an arrival names
 * a journey the card has to state (issue #45 criterion 2). A received
 * route is timed, chosen and evaluated through the very same import
 * path a picked one takes; only this annotation and the file's name are
 * new (issue #45 criterion 2).
 */
enum class RouteArrival { Shared, Opened }

/**
 * What an arrival states on the card: the file's own name — null when
 * the sender's provider would not say it — and the door it came
 * through. One value, so an arrival cannot half-name itself and a pick
 * cannot accidentally carry arrival metadata (issue #45 criterion 2).
 */
data class RouteOrigin(val name: String?, val via: RouteArrival)

/**
 * What this machine holds of the combined forecast: every product the build
 * knows, each with its own record, age and freshness verdict — or its
 * absence. There is no single "installed snapshot" any more: a cache may
 * hold the nowcast and publish no model, and the panel says exactly that
 * per product rather than blending the two into one verdict (issue #50
 * criterion 1). [usable] is the machine's own verdict: installed weather
 * that can no longer be read is named per product, never as if it were
 * absent.
 */
data class SnapshotInfo(
    val installed: Boolean,
    val usable: Boolean,
    val products: List<ProductInfo>,
    val notices: List<CacheNotice> = emptyList(),
    val provenanceParts: List<ProvenancePart> = emptyList(),
)

/**
 * One product as one answer describes it. Every fact here belongs to this
 * product alone: its own reference time, its own freshness limit, its own
 * interval and cell size — because the nowcast's fifteen minutes and five
 * kilometres are not the model's five hours and two degrees, and quoting one
 * for the other would claim a precision the forecast does not have
 * (issue #48 criterion 5, issue #50 criterion 4).
 *
 * [coveredSeconds] and [measuredSeconds] appear only on an answer about a
 * trip: the minutes of that trip this product spoke for. [absent] marks a
 * product that is installed at a trip-answer level but named nothing on this
 * particular trip; a product the cache never delivered says `installed:
 * false` instead.
 */
data class ProductInfo(
    val product: String,
    val installed: Boolean = true,
    val usable: Boolean = true,
    val reference: String? = null,
    val ageSeconds: Long? = null,
    val stale: Boolean? = null,
    val staleAfterSeconds: Long? = null,
    val validFrom: String? = null,
    val validTo: String? = null,
    val measuredFrom: String? = null,
    val measuredTo: String? = null,
    val intervalSeconds: Long? = null,
    val cellSize: List<Double>? = null,
    val cellUnits: String? = null,
    val coveredSeconds: Long? = null,
    val digest: String? = null,
    val base: String? = null,
    val reason: String? = null,
    val failure: String? = null,
) {
    /** Whether this product spoke any minute of the trip being answered. */
    val spoke: Boolean get() = installed && usable && (coveredSeconds ?: 0L) > 0L
}

/**
 * The weather block an answer carries: the products it was built from with
 * their own verdicts, under the aggregate headline the CLI states too — the
 * newest reference, its age, and whether any minute that spoke for the trip
 * leaned on weather past its limit. The aggregate `stale` is a warning to
 * read the per-product ages, not a replacement for them (ADR 0014).
 */
data class ForecastWeather(
    val products: List<ProductInfo>,
    val reference: String?,
    val ageSeconds: Long?,
    val stale: Boolean,
    // The joined digests of the payloads the answer was read from, so an
    // answer can be said to be the same weather as another one or not.
    val digest: String?,
    val notices: List<CacheNotice> = emptyList(),
    val provenanceParts: List<ProvenancePart> = emptyList(),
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
    // Which product answered these minutes — the nowcast or the longer-range
    // model — so a traveler can see where one product's horizon ends and the
    // other's hour begins (issue #50 criterion 4). Absent when the answer
    // came from a single product the whole trip over.
    val product: String? = null,
)

/**
 * One candidate departure and what the combined forecast said about its
 * trip. [products] credits the trip's minutes per product, so a row can say
 * whether it was answered wholly inside the radar's horizon or only because
 * the model reached further (issue #50 criterion 4).
 */
data class Candidate(
    val departure: String,
    val metrics: TripMetrics,
    val products: List<ProductInfo> = emptyList(),
    val timeline: List<Stretch> = emptyList(),
    val timelineTruncated: Boolean = false,
)

/**
 * One window compared against one bound set of products at one answer time.
 * The weather block sits on the comparison and not on the candidates because
 * it is what they have in common: one snapshot set, one answer time, and no
 * candidate able to move to newer weather between one row and the next
 * (issue #50 criterion 5). `covered` counts the candidates the ranking
 * could choose among, which is how a traveler sees a recommendation for
 * what it is — the best of that many, not of every instant.
 */
data class Comparison(
    // The comparison this row was rendered from, so a tap can name it (see
    // TripViewModel.inspectCandidate). Nothing on the wire states it: it is
    // the ViewModel's, stamped when the answer is published.
    val stamp: Long,
    // The instant this comparison answered as of — the "now" its ranking
    // and freshness verdicts were computed at, stamped by the ViewModel for
    // the same reason as the stamp: a row opened later must be answered at
    // the instant the list was, not whenever the traveler taps it (issue
    // #50 criterion 5; GLOSSARY.md, Answer time).
    val answerTime: String? = null,
    val earliest: String,
    val latest: String,
    val spacingSeconds: Long,
    val travelSeconds: Long,
    val travel: String?,
    val covered: Int,
    val candidates: List<Candidate>,
    val recommendation: Candidate?,
    val noRecommendationReason: String?,
    val weather: ForecastWeather,
)

data class TripResult(
    val departure: String,
    val travel: String?,
    val metrics: TripMetrics,
    val products: List<ProductInfo>,
    val timeline: List<Stretch>,
    val timelineTruncated: Boolean,
    val weather: ForecastWeather,
    // Set for a candidate row's timeline: this answer belongs to a frozen
    // comparison and ages at its answer time, not with the open screen's
    // clock (issue #50 criterion 5).
    val fromComparison: Boolean = false,
)

/**
 * The screen's view model, and — since issue #42 — a retained one: the
 * activity holds it through the viewModels() delegate, so a rotation costs
 * the traveler nothing. The imported route, the chosen segment and timing,
 * the departure window and any answer already published ride out the
 * configuration change inside this state alone; nothing is written to app
 * storage to achieve it.
 */
class TripViewModel(
    private val backend: RainvectorBackend,
    private val gate: ConfirmationGate,
    private val secrets: CredentialStore,
    private val weatherDir: String,
    private val routesDir: String,
    private val scope: CoroutineScope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate),
    private val io: CoroutineDispatcher = Dispatchers.Default,
    private val clock: Clock = Clock.systemDefaultZone(),
    private val zone: ZoneId? = null,
) : ViewModel() {

    override fun onCleared() {
        scope.cancel()
    }

    internal fun answerInstant(): Instant = clock.instant()

    internal fun localZone(): ZoneId = zone ?: ZoneId.systemDefault()

    /**
     * One input change, counted, whatever the change was. Counting retires
     * the answers the change made stale — and the work signs of calls in
     * flight under the old count: they publish under a superseded
     * generation and are discarded, so a sign left standing would outlive
     * the work. Invalidation and progress retirement are one rule, read
     * the same by every input field (issue #42 criterion 6).
     */
    private fun mutate(block: (UiState) -> UiState) = _state.update {
        block(it).copy(
            inputGeneration = it.inputGeneration + 1,
            evaluating = false, comparing = false, inspecting = null,
        )
    }

    /**
     * Drop the answers one change of inputs made stale: the trip that was
     * evaluated and the window that was compared both belong to the route and
     * the timings that produced them, not to the screen.
     */
    private fun UiState.superseded() =
        copy(result = null, comparison = null, evaluating = false, comparing = false, inspecting = null)


    // Counted apart from the state so that two comparisons of the same
    // snapshot — one after the other, both endpoints blank — are still two
    // different answers to tell a rendered row by.
    private val stamps = java.util.concurrent.atomic.AtomicLong()

    /** What starting to read another file — picked or reopened — does to the state. */
    private fun UiState.openingAnotherFile() = copy(
        gpxBytes = null, segments = null, selectedSegment = 0, useRecorded = false, timingChosen = false,
        timedRoute = null, error = null, importing = false, openingSavedId = null,
        // The arriving file replaces the loaded one whole — origin and
        // all, so no trace of the last route's name can outlive it on
        // the card (issue #45 criterion 5).
        routeOrigin = null,
        inputGeneration = inputGeneration + 1,
    ).superseded()

    // The saved choice, read once: which source the traveler left this
    // device on yesterday is the source today's screen shows and today's
    // calls name (issue #1 story 40).
    private val savedSource: WeatherSource =
        if (gate.sourceKind == SettingsStore.KIND_CACHE && gate.cacheBase.isNotBlank())
            WeatherSource.SelfHosted(gate.cacheBase)
        else
            WeatherSource.Hosted(SettingsStore.HOSTED_BASE)

    // A stored kind this build does not know names no source: the value a
    // retired release wrote (the direct provider source, removed by issue #52)
    // is not a choice this build can honour, and above all it must not borrow
    // the consent once given to some other choice. Unknown means unconfirmed,
    // so the screen asks and nothing is contacted (issue #52).
    private val savedKindIsKnown =
        gate.sourceKind == SettingsStore.KIND_HOSTED || gate.sourceKind == SettingsStore.KIND_CACHE

    private val credentialMutationLock = Any()

    private val _state = MutableStateFlow(
        UiState(
            confirmed = savedKindIsKnown && (gate.hostedConfirmed || savedSource is WeatherSource.SelfHosted),
            source = savedSource,
            appearance = Appearance.parse(gate.appearance),
        ),
    )
    val state: StateFlow<UiState> = _state

    init {
        // The vault answers for the chosen source's address before the
        // editor ever opens, so "a credential is saved here" is true on
        // screen rather than remembered optimistically (issue #1 story 36).
        if (savedSource is WeatherSource.SelfHosted) {
            scope.launch(io) {
                val revision = _state.value.credentialRevision(savedSource.base)
                val held = readCredentialStatus(savedSource.base)
                _state.update {
                    if (it.source == savedSource && it.credentialRevision(savedSource.base) == revision)
                        it.withCredentialStatus(savedSource.base, held)
                    else it
                }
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
    fun importStarted(): Long =
        _state.updateAndGet { it.openingAnotherFile().copy(importing = true) }.inputGeneration

    /** A read the device dropped — a rotation, a cancel — without the file
     *  failing: the sign retires, and nothing else moves (issue #42
     *  criterion 6). */
    fun importCancelled(generation: Long) {
        _state.update { if (it.inputGeneration != generation) it else it.copy(importing = false) }
    }

    /**
     * Import reads the bytes through the binding — no network — whether a
     * file was picked, shared in or opened; the [origin] is only what the
     * card will say afterwards, published or dropped by the very same
     * generation the bytes ride on (issue #45 criterion 2).
     */
    fun imported(bytes: ByteArray, generation: Long, origin: RouteOrigin? = null) {
        scope.launch(io) {
            runCatching { backend.inspectGPX(bytes) }
                .onSuccess { raw ->
                    val segments = inspectSegments(raw)
                    _state.update {
                        if (it.inputGeneration != generation) it else it.copy(
                            gpxBytes = bytes,
                            segments = segments,
                            selectedSegment = if (segments.size == 1) 1 else 0,
                            importing = false,
                            routeOrigin = origin,
                        )
                    }
                }
                .onFailure { e ->
                    _state.update {
                        if (it.inputGeneration != generation) it
                        else it.copy(
                            importing = false,
                            error = ScreenError(ErrorAt.Route, R.string.err_detail, e.message ?: e.javaClass.simpleName),
                        )
                    }
                }
        }
    }

    /** A picked file the device would not open at all. */
    fun importEmpty(generation: Long) {
        _state.update {
            if (it.inputGeneration != generation) it
            else it.copy(importing = false, error = ScreenError(ErrorAt.Route, R.string.err_import_empty))
        }
    }

    /** A share that carried several files at once. Routes arrive one at
     *  a time and the screen chooses none of them for the traveler; the
     *  card states that plainly instead of one file arriving in secret
     *  (issue #45 criteria 2 and 6). No input moves and no network asks. */
    fun importTooMany() {
        _state.update { it.copy(error = ScreenError(ErrorAt.Route, R.string.err_import_many)) }
    }

    /** A file the picker named but the device would not hand over. */
    fun importFailed(detail: String?, generation: Long) {
        _state.update {
            if (it.inputGeneration != generation) it
            else it.copy(
                importing = false,
                error = if (detail != null) ScreenError(ErrorAt.Route, R.string.err_detail, detail)
                else ScreenError(ErrorAt.Route, R.string.err_import_unreadable),
            )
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

    /** The speed field's raw text. Text that is not yet a number stays on
     *  the field and changes no timing; the emptiness is stated beside the
     *  field by the screen, never as a silent return to the default
     *  (issue #38, timing controls). */
    fun setSpeedText(raw: String) {
        val parsed = parseSpeed(raw)
        if (parsed == null) {
            // Text that is not a speed changes no timing and invalidates
            // no answer: it stays where it was typed, and calls already in
            // flight are about the speed the trip was timed with.
            _state.update { it.copy(speedText = raw) }
        } else {
            mutate {
                it.copy(
                    speedText = raw, speedKMH = parsed,
                    useRecorded = false, timingChosen = true, timedRoute = null,
                ).superseded()
            }
        }
    }

    fun setUseRecorded(use: Boolean) {
        mutate { it.copy(useRecorded = use, timingChosen = true, timedRoute = null).superseded() }
    }

    fun setDeparture(time: DepartureTime) {
        mutate { it.copy(departure = time, result = null, evaluating = false) }
    }

    fun setEarliest(time: DepartureTime) {
        mutate { it.copy(earliest = time, comparison = null, comparing = false) }
    }

    fun setLatest(time: DepartureTime) {
        mutate { it.copy(latest = time, comparison = null, comparing = false) }
    }

    fun setSpacingText(raw: String) {
        val seconds = parseSpacingSeconds(raw)
        if (seconds == null) {
            // An empty or unfinished number is still the field's value. It
            // does not change the last valid spacing or lose the screen.
            _state.update { it.copy(spacingText = raw) }
        } else {
            mutate {
                it.copy(
                    spacingText = raw,
                    spacingSeconds = seconds,
                    comparison = null,
                    comparing = false,
                )
            }
        }
    }

    fun setSpacing(minutes: Int) {
        if (minutes <= 0) return
        mutate {
            it.copy(
                spacingText = minutes.toString(),
                spacingSeconds = minutes * 60L,
                comparison = null,
                comparing = false,
            )
        }
    }

    /** Confirming the hosted source is the only thing that makes a hosted
     *  network call possible, and choosing it again is confirmation too. */
    fun confirmHosted() {
        gate.hostedConfirmed = true
        gate.sourceKind = SettingsStore.KIND_HOSTED
        switchTo(WeatherSource.Hosted(SettingsStore.HOSTED_BASE))
    }

    /** Adopt a source without contacting or deleting anything: no request
     *  goes out here, and no file is touched — the weather already
     *  installed keeps answering offline, aged and attributed, until an
     *  explicit refresh brings the new source's own (issue #43 criterion
     *  5). What retires is everything published as the previous source's
     *  answer: the shown snapshot, trip result and comparison go, and the
     *  generation they were published under moves with them, so an answer
     *  already on its way from the old source cannot publish into the new
     *  one's screen either (DESIGN.md 4.3.1; issue #1 story 39). The
     *  status re-read that follows names the new source; the installed
     *  snapshot answers it, disclosing whose cache its bytes came from.
     *  Confirming the source that already stands is not a change and
     *  retires nothing. */
    private fun switchTo(source: WeatherSource) {
        _state.update {
            if (it.source == source) {
                // Saving what already stands — a refreshed login for the
                // same address, most often — moves no source, so the
                // picker keeps naming it: a credential save must not
                // slide the traveler back to the hosted draft.
                it.copy(
                    confirmed = true,
                    selectedCredentialReadFailed = false,
                    editingSource = source is WeatherSource.SelfHosted,
                    draftBase = (source as? WeatherSource.SelfHosted)?.address ?: it.draftBase,
                    validatedDraftBase =
                        (source as? WeatherSource.SelfHosted)?.address ?: it.validatedDraftBase,
                    draftPassword = "",
                )
            } else {
                it.copy(
                    confirmed = true,
                    source = source,
                    selectedCredentialReadFailed = false,
                    // The picker, if it is standing open, follows what was
                    // saved: a Save of one's own cache leaves the draft
                    // naming that cache, not the hosted choice beside it
                    // (issue #43 criterion 2).
                    editingSource = source is WeatherSource.SelfHosted,
                    draftBase = (source as? WeatherSource.SelfHosted)?.address ?: "",
                    validatedDraftBase = (source as? WeatherSource.SelfHosted)?.address,
                    draftPassword = "",
                    snapshotGeneration = it.snapshotGeneration + 1,
                    snapshot = null,
                    result = null,
                    comparison = null,
                    // A call in flight for the old source publishes under
                    // the old generation and is discarded; its work signs
                    // retire with it, or "working…" would outlive the work.
                    evaluating = false,
                    comparing = false,
                    inspecting = null,
                    refresh = RefreshState.Idle,
                )
            }
        }
        refreshStatus()
    }

    // --- Settings: the screen the first run also uses. Opening it, editing
    // inside it and leaving it run no network call — the only acts in it
    // that can contact anything are Test and Save, both explicit
    // (issue #43 criteria 2 and 7).

    /** Show Settings. Not an input: no answer retires over a screen change. */
    fun openSettings() {
        // The picker opens on the kind of cache that stands selected, its
        // draft prefilled — a choice, not a move; nothing here clears an
        // error that belongs to another part of the screen, which shows
        // again beside the thing it concerns when Settings closes.
        val ownBase = (_state.value.source as? WeatherSource.SelfHosted)?.base
        _state.update {
            it.copy(
                settingsOpen = true,
                editingSource = ownBase != null,
                draftBase = ownBase ?: "",
                validatedDraftBase = ownBase,
                draftProblem = null,
                draftUser = "",
                draftPassword = "",
                connection = ConnectionState.Idle,
                // A rejection spoke about the draft it was met by; that
                // draft is gone the moment Settings reopens. Failures of
                // other parts of the screen keep their place (issue #38:
                // a failure is shown beside the thing it concerns).
                error = it.error?.takeIf { one -> one.at != ErrorAt.Source },
            )
        }
        if (ownBase != null) {
            // Whether this address itself already holds a credential is a
            // fact of the vault, asked again on every opening — a stale
            // answer from another address's draft must not stand here
            // (issue #1 story 36; issue #43).
            scope.launch(io) {
                val revision = _state.value.credentialRevision(ownBase)
                val held = readCredentialStatus(ownBase)
                _state.update {
                    if (it.validatedDraftBase == ownBase && it.credentialRevision(ownBase) == revision)
                        it.withCredentialStatus(ownBase, held)
                    else it
                }
            }
        } else {
            _state.update { it.copy(hasSavedCredential = false) }
        }
    }

    /** Leave Settings. The editor's typed password retires with leaving,
     *  the draft address stands only as a draft — the same rule the editor
     *  has always followed for Cancel (issue #1 story 41). */
    fun closeSettings() {
        _state.update { it.copy(settingsOpen = false, editingSource = false, draftPassword = "") }
    }

    /** Choose the day-or-night appearance: applied to the running screen
     *  from this state, and stored so the next launch opens the same way
     *  (issue #43 criterion 6). It is not an evaluation input: no answer
     *  retires over it and nothing is contacted. */
    fun setAppearance(choice: Appearance) {
        gate.appearance = choice.raw
        _state.update { it.copy(appearance = choice) }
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
                val revision = _state.value.credentialRevision(base)
                val held = readCredentialStatus(base)
                _state.update {
                    if (it.validatedDraftBase == base && it.credentialRevision(base) == revision)
                        it.withCredentialStatus(base, held)
                    else it
                }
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
            it.copy(
                draftBase = value,
                validatedDraftBase = null,
                draftProblem = null,
                draftPassword = "",
                hasSavedCredential = false,
                connection = ConnectionState.Idle,
                error = it.error?.takeUnless { error -> error.key == R.string.err_credential_read },
            )
        }
        if (value.isBlank()) return
        scope.launch(io) {
            val answer = JSONObject(backend.validateCacheAddress(JSONObject().put("base", value).toString()))
            val canonical = if (answer.optBoolean("ok")) answer.optString("canonical") else null
            // The vault is consulted here, on the io thread: whether this
            // very address already holds a credential is what the password
            // field promises about being left blank (issue #1 story 36).
            val revision = canonical?.let { _state.value.credentialRevision(it) }
            val held = if (canonical != null) readCredentialStatus(canonical) else false
            _state.update {
                if (it.draftBase != value) it
                else if (canonical != null) {
                    val validated = it.copy(validatedDraftBase = canonical, draftProblem = null)
                    if (it.credentialRevision(canonical) == revision) validated.withCredentialStatus(canonical, held) else validated
                } else it.copy(draftProblem = answer.optString("error"), hasSavedCredential = false)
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
        val mine = _state.updateAndGet {
            it.copy(connection = ConnectionState.Running, error = null, connectionGeneration = it.connectionGeneration + 1)
        }.connectionGeneration
        fun UiState.isCurrentTest(): Boolean = draftBase == typed && connectionGeneration == mine
        fun UiState.changedTest(): UiState = copy(
            connection = ConnectionState.Done("failed", null, null, emptyList(), R.string.err_test_credential_changed),
        )
        if (typed.isBlank()) {
            // The button is never disabled for an empty field; the empty
            // field itself is the answer, as the actionable kind the
            // screen explains (issue #17 criterion 1). The sentence
            // belongs to the screen's resources, so the state states the
            // kind and no detail, and the editor names it (issue #42
            // criterion 4).
            _state.update {
                it.copy(connection = ConnectionState.Done("failed", "address", null, emptyList()))
            }
            return
        }
        scope.launch(io) {
            val validated = try {
                JSONObject(backend.validateCacheAddress(JSONObject().put("base", typed).toString()))
            } catch (e: Exception) {
                _state.update { if (!it.isCurrentTest()) it else it.copy(connection = failConnection(e)) }
                return@launch
            }
            if (!validated.optBoolean("ok")) {
                _state.update {
                    if (!it.isCurrentTest()) it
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
                    if (!it.isCurrentTest()) it
                    else it.copy(
                        connection = ConnectionState.Done(
                            "failed", "address", null, emptyList(), R.string.conn_hosted_guard,
                        ),
                    )
                }
                return@launch
            }
            if (namesKNMIEndpoint(canonical)) {
                // A cache password must never be aimed at the provider's
                // own API, which speaks no RainVector protocol and holds no
                // cache's weather (issue #18 criterion 3, kept by issue
                // #52).
                _state.update {
                    if (!it.isCurrentTest()) it
                    else it.copy(
                        connection = ConnectionState.Done(
                            "failed", "address", null, emptyList(), R.string.conn_knmi_guard,
                        ),
                    )
                }
                return@launch
            }
            val request = JSONObject().put("base", typed)
            val credential = try {
                typedPassword.takeIf { it.isNotEmpty() }?.let { Credential(typedUser, it) }
                    ?: secrets.credential(canonical)
            } catch (e: Exception) {
                _state.update {
                    if (!it.isCurrentTest()) it
                    else if (typedPassword.isEmpty() &&
                        it.credentialRevision(canonical) != draft.credentialRevision(canonical))
                        it.changedTest()
                    else it.copy(
                        connection = ConnectionState.Done("failed", null, null, emptyList(), R.string.err_credential_read),
                        selectedCredentialReadFailed = it.selectedCredentialReadFailed ||
                            (it.credentialRevision(canonical) == draft.credentialRevision(canonical) &&
                                (it.source as? WeatherSource.SelfHosted)?.base == canonical),
                    )
                }
                return@launch
            }
            if (typedPassword.isEmpty()) {
                _state.update {
                    if (!it.isCurrentTest() || it.credentialRevision(canonical) != draft.credentialRevision(canonical)) it
                    else it.copy(
                        hasSavedCredential = credential != null,
                        selectedCredentialReadFailed =
                            if ((it.source as? WeatherSource.SelfHosted)?.base == canonical) false
                            else it.selectedCredentialReadFailed,
                        error = it.error?.takeUnless { error -> error.key == R.string.err_credential_read },
                    )
                }
            }
            if (!_state.value.isCurrentTest()) return@launch
            if (typedPassword.isEmpty() &&
                _state.value.credentialRevision(canonical) != draft.credentialRevision(canonical)) {
                _state.update { if (it.isCurrentTest()) it.changedTest() else it }
                return@launch
            }
            credential?.let { request.put("user", it.user).put("password", it.password) }
            val answer = try {
                JSONObject(backend.testCache(request.toString()))
            } catch (e: Exception) {
                _state.update {
                    when {
                        !it.isCurrentTest() -> it
                        typedPassword.isEmpty() &&
                            it.credentialRevision(canonical) != draft.credentialRevision(canonical) ->
                            it.changedTest()
                        else -> it.copy(connection = failConnection(e))
                    }
                }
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
            _state.update {
                when {
                    !it.isCurrentTest() -> it
                    typedPassword.isEmpty() &&
                        it.credentialRevision(canonical) != draft.credentialRevision(canonical) ->
                        it.changedTest()
                    else -> it.copy(connection = connection)
                }
            }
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
                _state.update {
                    if (it.draftBase != typed) it
                    else it.copy(
                        error = ScreenError(
                            ErrorAt.Source, R.string.err_detail,
                            e.localizedMessage ?: e.javaClass.simpleName,
                        ),
                    )
                }
                return@launch
            }
            if (!validated.optBoolean("ok")) {
                _state.update {
                    if (it.draftBase != typed) it
                    else it.copy(
                        draftProblem = validated.optString("error"),
                        error = ScreenError(ErrorAt.Source, R.string.err_save_rejected, validated.optString("error")),
                    )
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
                    else it.copy(error = ScreenError(ErrorAt.Source, R.string.err_save_is_hosted))
                }
                return@launch
            }
            if (namesKNMIEndpoint(canonical)) {
                // Saving the provider's address as a cache address would
                // put a cache's promises, and a cache's password field, on
                // an endpoint that speaks neither (issue #18 criterion 3,
                // kept by issue #52).
                _state.update {
                    if (it.draftBase != typed) it
                    else it.copy(error = ScreenError(ErrorAt.Source, R.string.err_save_is_knmi))
                }
                return@launch
            }
            val (held, credentialRevision) = try {
                if (typedPassword.isNotEmpty()) {
                    synchronized(credentialMutationLock) {
                        secrets.save(canonical, Credential(typedUser, typedPassword))
                        val updated = _state.updateAndGet {
                            it.copy(
                                credentialRevisions = it.credentialRevisions +
                                    (canonical to (it.credentialRevision(canonical) + 1)),
                                hasSavedCredential = if (it.draftBase == typed) true else it.hasSavedCredential,
                            )
                        }
                        true to updated.credentialRevision(canonical)
                    }
                } else {
                    val revision = _state.value.credentialRevision(canonical)
                    secrets.has(canonical) to revision
                }
            } catch (e: Exception) {
                _state.update {
                    if (it.draftBase != typed) it
                    else it.copy(error = ScreenError(ErrorAt.Source, R.string.err_credential_save))
                }
                return@launch
            }
            gate.sourceKind = SettingsStore.KIND_CACHE
            gate.cacheBase = canonical
            _state.update {
                if (it.draftBase != typed) it
                else it.copy(
                    validatedDraftBase = canonical,
                    draftPassword = "",
                    hasSavedCredential =
                        if (it.credentialRevision(canonical) == credentialRevision) held else it.hasSavedCredential,
                    error = null,
                )
            }
            switchTo(WeatherSource.SelfHosted(canonical))
        }
    }

    private fun failConnection(e: Exception): ConnectionState.Done =
        ConnectionState.Done("failed", "other", e.localizedMessage ?: e.toString(), emptyList())

    private fun UiState.credentialRevision(base: String): Long = credentialRevisions[base] ?: 0

    private fun readCredentialStatus(base: String): Boolean? = try {
        secrets.has(base)
    } catch (e: Exception) {
        null
    }

    private fun UiState.withCredentialStatus(base: String, held: Boolean?): UiState = copy(
        hasSavedCredential = held == true,
        selectedCredentialReadFailed =
            if ((source as? WeatherSource.SelfHosted)?.base == base) held == null else selectedCredentialReadFailed,
        error = when {
            held == null && (settingsOpen || editingSource) -> ScreenError(ErrorAt.Source, R.string.err_credential_read)
            held != null -> error?.takeUnless { it.key == R.string.err_credential_read }
            else -> error
        },
    )

    /** Self-hosted mode must not contact the hosted server, even on another
     *  port or path. The hosted source is selected only through confirmation. */
    private fun namesHostedCache(canonical: String): Boolean =
        canonicalHost(canonical) == canonicalHost(SettingsStore.HOSTED_BASE)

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

    /** Whether a canonical address names the KNMI Open Data API under any
     *  spelling — the host is the provider's, and neither the port nor the
     *  case is a different service. The cache editor must never aim a cache
     *  password at it: that API speaks no RainVector protocol and holds no
     *  cache's weather, and this app contacts no provider API at all, only
     *  the cache the traveler chose (issue #18 criterion 3, kept by issue
     *  #52). */
    private fun namesKNMIEndpoint(canonical: String): Boolean =
        canonicalHost(canonical) == SettingsStore.PROVIDER_API_HOST

    /** Delete the saved credential for the address in the editor — replace
     *  is saving a new password over it, delete is this (issue #1 story
     *  36). The address itself and its weather stay. */
    fun clearCredential() {
        val base = _state.value.validatedDraftBase ?: return
        scope.launch(io) {
            try {
                synchronized(credentialMutationLock) {
                    secrets.clear(base)
                    _state.update {
                        val draftMatches = it.validatedDraftBase == base
                        it.copy(
                            credentialRevisions = it.credentialRevisions + (base to (it.credentialRevision(base) + 1)),
                            hasSavedCredential = if (draftMatches) false else it.hasSavedCredential,
                            selectedCredentialReadFailed =
                                if ((it.source as? WeatherSource.SelfHosted)?.base == base) false else it.selectedCredentialReadFailed,
                            error = if (draftMatches) it.error?.takeUnless { error ->
                                error.key == R.string.err_credential_delete || error.key == R.string.err_credential_read
                            } else it.error,
                        )
                    }
                }
            } catch (e: Exception) {
                _state.update {
                    if (it.validatedDraftBase == base) it.copy(error = ScreenError(ErrorAt.Source, R.string.err_credential_delete)) else it
                }
            }
        }
    }

    /**
     * Refresh is its own action, never part of import, timing, or evaluation
     * (issue #14 criterion 3), and it asks the selected source and no other:
     * one call to that source's cache, and no request anywhere else (issue
     * #52). The screen's consent is the gate, so a hosted source refuses
     * before it is ever confirmed and a private one, chosen by typing and
     * saving its own address, carries the confirmation that mode has — and a
     * stored choice this build retired confirms neither, however much consent
     * some other choice once earned it. A credential travels only here, only
     * for the address it was saved for, read from the Keystore vault at the
     * moment of the call (issue #17 criterion 2; issue #1 stories 36 and 39).
     */
    fun refresh() {
        // Source and generation from one read: the answer may publish only
        // while the source it asked is still the source the screen shows.
        val current = _state.value
        val source = current.source
        val weather = current.snapshotGeneration
        if (!current.confirmed) {
            _state.update {
                it.copy(error = ScreenError(ErrorAt.Weather, R.string.err_refresh_confirm))
            }
            return
        }
        // Older versions could save the hosted host under another path or port.
        // That is not consent to use the hosted server as a private source.
        if (source is WeatherSource.SelfHosted && namesHostedCache(source.base)) {
            _state.update { it.copy(error = ScreenError(ErrorAt.Weather, R.string.err_refresh_hosted_address)) }
            return
        }
        _state.update { it.copy(refresh = RefreshState.Running, error = null) }
        scope.launch(io) {
            try {
                val request = JSONObject()
                    .put("base", source.base)
                    .put("dir", weatherDir)
                if (source is WeatherSource.SelfHosted) {
                    val credentialRevision = _state.value.credentialRevision(source.base)
                    val credential = try {
                        secrets.credential(source.base)
                    } catch (e: Exception) {
                        _state.update {
                            if (it.snapshotGeneration != weather) it
                            else it.copy(
                                refresh = RefreshState.Idle,
                                selectedCredentialReadFailed =
                                    it.selectedCredentialReadFailed || it.credentialRevision(source.base) == credentialRevision,
                                error = if (it.credentialRevision(source.base) != credentialRevision)
                                    ScreenError(ErrorAt.Weather, R.string.err_credential_changed) else it.error,
                            )
                        }
                        return@launch
                    }
                    _state.update {
                        if (it.snapshotGeneration != weather || it.credentialRevision(source.base) != credentialRevision) it
                        else it.copy(selectedCredentialReadFailed = false)
                    }
                    credential?.let { request.put("user", it.user).put("password", it.password) }
                }
                // Compare the installed set before and after the refresh.
                val statusRequest = JSONObject()
                    .put("dir", weatherDir)
                    .put("base", source.base)
                    .toString()
                val held = runCatching { diskDigests(statusRequest) }.getOrNull()
                // One binding call per product, not one call for both: a
                // gomobile call already under way cannot be recalled, but
                // the next one can still be declined — which is the whole
                // difference between "the switch discards the answer" and
                // "the switch also stops asking the source it left behind"
                // (issue #50 criterion 1).
                val outcomes = mutableListOf<RefreshOutcome>()
                var status = "ok"
                var kind: String? = null
                var message: String? = null
                var notes: List<CacheNotice> = emptyList()
                for (product in listOf("nowcast", "longer-range")) {
                    if (_state.value.snapshotGeneration != weather) break
                    val answer = JSONObject(
                        backend.refreshFromCache(request.put("product", product).toString()),
                    )
                    outcomes += refreshOutcomes(answer).filter { it.product == product }
                    if (outcomes.isEmpty()) {
                        status = answer.optString("status")
                        if (status == "failed") {
                            // An address-level refusal: the cache turned
                            // down the request itself, so the second
                            // product would only ask the same closed door.
                            kind = answer.optString("kind").ifEmpty { null }
                            message = answer.optString("message").ifEmpty { null }
                            notes = answer.optJSONArray("notices").notices()
                            break
                        }
                    }
                }
                if (kind == null && outcomes.isNotEmpty()) {
                    val failed = outcomes.count { it.status == "failed" }
                    status = when {
                        failed == outcomes.size -> "failed"
                        failed > 0 -> "partial"
                        else -> "ok"
                    }
                }
                // Newer weather arrived for at least one product — which is
                // enough: a comparison was made against the weather that
                // stood before, and no part of it survives being half-new.
                val replaced = outcomes.any { it.status == "refreshed" }
                // The shelf is re-read before the verdict is committed, so
                // the quiet case retires in the same instant the answer
                // appears: publishing Done first would re-arm the Refresh
                // button in the window before the retirement and the
                // generation bump land, and a second refresh started there
                // would be killed by the first one's late bump.
                // A refresh can change what this machine holds without any
                // product calling it "refreshed": bytes already installed
                // from one cache, offered again by another, arrive as
                // "current" — yet the model that was absent from the answer
                // now answers. Nothing newer was installed; something new
                // began, and a comparison made without it is a comparison
                // about different weather (issue #50 criterion 5).
                val after = runCatching { diskDigests(statusRequest) }.getOrNull()
                val quietlyChanged = !replaced && held != null && after != null && after != held
                _state.update {
                    // A source switch while this refresh was in flight moved
                    // the weather generation: what the old source said is
                    // then no answer for the new one (issue #1 story 39).
                    if (it.snapshotGeneration != weather) it
                    else it.copy(
                        refresh = RefreshState.Done(
                            status = status,
                            kind = kind,
                            message = message,
                            notes = notes,
                            products = outcomes,
                        ),
                        // A comparison belongs to the forecast set it was
                        // made against (GLOSSARY.md, Forecast snapshot).
                        // Asking a row of it what its trip is wet in would
                        // answer from the weather that has just replaced
                        // that set — in part is enough: a window where only
                        // the model's half got newer would rank its
                        // candidates against a forecast that no longer
                        // exists. So a refresh that installed newer weather
                        // for any product supersedes the comparison — and
                        // counts the weather as changed, so a comparison
                        // still in flight against the superseded set cannot
                        // publish afterwards. A refresh that found nothing
                        // newer changes no answer at all, and supersedes no
                        // file being read.
                        comparison = if (replaced || quietlyChanged) null else it.comparison,
                        snapshotGeneration =
                            if (replaced || quietlyChanged) it.snapshotGeneration + 1 else it.snapshotGeneration,
                        // Newer weather retires the answer an in-flight
                        // call was going to publish under the old snapshot
                        // — and its work sign with it, so "working…" never
                        // outlives a call whose result will be discarded.
                        evaluating = if (replaced || quietlyChanged) false else it.evaluating,
                        comparing = if (replaced || quietlyChanged) false else it.comparing,
                        inspecting = if (replaced || quietlyChanged) null else it.inspecting,
                    )
                }
                refreshStatusNow()
            } catch (e: Exception) {
                // An error says the same kind of thing an answer would: an
                // old source's failure is no news after a switch.
                _state.update {
                    if (it.snapshotGeneration != weather) it
                    else it.copy(
                        refresh = RefreshState.Idle,
                        error = ScreenError(ErrorAt.Weather, R.string.err_detail, e.message ?: e.javaClass.simpleName),
                    )
                }
            }
        }
    }

    /**
     * The installed payloads a snapshot answer names, joined: an identity
     * for the exact weather a comparison was answered from, independent of
     * which cache a refresh happened to ask (issue #50 criterion 5).
     */
    /**
     * The installed payloads this directory holds for the named source,
     * read here and now rather than from whatever status answer happens to
     * stand on screen (see [refresh]).
     */
    private fun diskDigests(statusRequest: String): String =
        installedDigests(parseSnapshot(JSONObject(backend.snapshotStatus(statusRequest)))) ?: ""

    private fun installedDigests(snapshot: SnapshotInfo?): String? =
        snapshot?.products
            ?.takeIf { it.isNotEmpty() }
            // Only readable payloads answer: a record whose bytes broke
            // contributes no weather, and its arrival or loss must read as
            // the change of identity it is (mobile.installedSet.digests).
            ?.filter { it.installed && it.usable }
            ?.joinToString("+") { it.digest ?: "-" }

    /**
     * The timed route for the choice in force, built once and reused until
     * the choices that made it — the segment and its clock — change.
     */
    private fun timedRoute(current: UiState, bytes: ByteArray): String =
        current.timedRoute ?: backend.buildTimedRoute(
            bytes, current.selectedSegment,
            if (current.useRecorded) 0.0 else current.speedKMH, current.useRecorded,
        )

    fun evaluate() {
        val answerTime = clock.instant()
        val departure = _state.value.departure.bindingTimestamp(answerTime, localZone())
        evaluateAt(departure, answerTime.toString())
    }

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
                it.copy(error = ScreenError(ErrorAt.Window, R.string.err_comparison_replaced))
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
    private fun evaluateAt(
        departure: String,
        answerTime: String? = null,
        fromComparison: Long? = null,
    ) {
        val current = _state.value
        val bytes = current.gpxBytes
        if (bytes == null || current.selectedSegment < 1) {
            _state.update { it.copy(error = ScreenError(ErrorAt.Timing, R.string.err_import_first)) }
            return
        }
        val registration = _state.updateAndGet {
            // Asking evaluates the same inputs a comparison would rank: an
            // evaluation asked for supersedes — and silences — a compare
            // still in flight, and the other way round. Everything the
            // request will carry — source, snapshot, window, the candidate
            // it was asked for — is read in this same update: a save that
            // switched the source, or a refresh that replaced the
            // comparison, between the first read above and this
            // registration has already moved the state, and an answer
            // must never travel from one source's record into the other's
            // screen (DESIGN.md 4.3.1; issue #1 story 39).
            if (fromComparison != null && it.comparison?.stamp != fromComparison) it
            else it.copy(
                inputGeneration = it.inputGeneration + 1,
                // An inspection is not the trip panel's own evaluate, and
                // says so on its own row rather than beside Evaluate (issue
                // #42 criterion 6).
                evaluating = fromComparison == null, comparing = false,
                inspecting = if (fromComparison != null) departure else null,
            )
        }
        if (fromComparison != null && registration.comparison?.stamp != fromComparison) {
            // The comparison this row belongs to retired between the tap's
            // check and the registration; say so the way a replaced
            // comparison is said, and ask nothing of the cache.
            _state.update {
                it.copy(error = ScreenError(ErrorAt.Window, R.string.err_comparison_replaced))
            }
            return
        }
        val mine = registration.inputGeneration
        val weather = registration.snapshotGeneration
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
                val bytesForCall = registration.gpxBytes ?: return@launch
                val timed = timedRoute(registration, bytesForCall)
                val request = JSONObject()
                    .put("timedRoute", JSONObject(timed))
                    .put("dir", weatherDir)
                    // The evaluation reads the source selected when the
                    // call was asked — the one this registration names —
                    // and no other's: after a switch this trip is either
                    // answered from the new cache's weather or it says
                    // there is none (issue #17 criterion 3).
                    .put("base", registration.source.base)
                    // The departure and answer time travel together so the
                    // Go evaluator ages the forecast against the exact
                    // instant the picker was resolved at.
                    .put("departure", departure)
                    .put("now", answerTime ?: registration.comparison?.answerTime ?: clock.instant().toString())
                if (fromComparison != null) {
                    request.put("timeline", true)
                }
                val answer = JSONObject(backend.evaluateTrip(request.toString()))
                if (answer.optString("error") == "unreadable-payload") {
                    _state.update {
                        if (superseded(it)) it else it.copy(
                            evaluating = false,
                            inspecting = null,
                            error = ScreenError(
                                if (fromComparison != null) ErrorAt.Window else ErrorAt.Timing,
                                R.string.err_weather_products,
                                products = answer.optJSONArray("products").stringList(),
                                row = if (fromComparison != null) departure else null,
                            ),
                        )
                    }
                    return@launch
                }
                if (!answer.optBoolean("installed", true)) {
                    _state.update {
                        if (superseded(it)) it else it.copy(
                            result = null,
                            evaluating = false,
                            inspecting = null,
                            error = ScreenError(
                                if (fromComparison != null) ErrorAt.Window else ErrorAt.Timing,
                                if (answer.optJSONArray("notices").notices().any { it.code == "status-record-unreadable" })
                                    R.string.err_weather_status else R.string.err_no_forecast,
                                row = if (fromComparison != null) departure else null,
                            ),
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
                    val fromAnotherForecast = it.comparison?.weather?.digest != null &&
                        result.weather.digest != null && it.comparison.weather.digest != result.weather.digest
                    when {
                        superseded(it) -> it
                        fromComparison != null && fromAnotherForecast -> it.copy(
                            evaluating = false,
                            inspecting = null,
                            error = ScreenError(ErrorAt.Window, R.string.err_weather_changed, row = departure),
                        )

                        else -> it.copy(
                            result = result.copy(fromComparison = fromComparison != null),
                            timedRoute = timed,
                            evaluating = false,
                            inspecting = null,
                            error = null,
                        )
                    }
                }
            } catch (e: Exception) {
                _state.update {
                    if (superseded(it)) it
                    else it.copy(
                        evaluating = false,
                        inspecting = null,
                        error = ScreenError(
                            if (fromComparison != null) ErrorAt.Window else ErrorAt.Timing,
                            R.string.err_detail, e.message ?: e.javaClass.simpleName,
                            row = if (fromComparison != null) departure else null,
                        ),
                    )
                }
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
        val answerTime = clock.instant()
        val zone = localZone()
        val current = _state.value
        val bytes = current.gpxBytes
        if (bytes == null || current.selectedSegment < 1) {
            _state.update { it.copy(error = ScreenError(ErrorAt.Window, R.string.err_import_first)) }
            return
        }
        val registration = _state.updateAndGet {
            // Everything the request will carry — source, snapshot, window
            // — is registered in one update, as in evaluateAt: a window
            // compared against one source's weather cannot publish into
            // another's screen (DESIGN.md 4.3.1).
            it.copy(
                inputGeneration = it.inputGeneration + 1,
                comparing = true, evaluating = false, inspecting = null,
            )
        }
        val mine = registration.inputGeneration
        val weather = registration.snapshotGeneration
        // One comparison answers from one snapshot, so both of its answers —
        // the list and its absence — and any failure of the call belong to the
        // inputs and the snapshot they were read from, and not to the screen
        // they would otherwise be published onto.
        val superseded = { state: UiState -> state.inputGeneration != mine || state.snapshotGeneration != weather }
        scope.launch(io) {
            try {
                val bytesForCall = registration.gpxBytes ?: return@launch
                val timed = timedRoute(registration, bytesForCall)
                val earliest = registration.earliest.resolvedInstant(answerTime, zone)
                val latest = registration.latest.resolvedInstant(answerTime, zone)
                if (latest.isBefore(earliest)) {
                    _state.update {
                        if (superseded(it)) it
                        else it.copy(
                            comparing = false,
                            error = ScreenError(ErrorAt.Window, R.string.err_window_order),
                        )
                    }
                    return@launch
                }
                val request = JSONObject()
                    .put("timedRoute", JSONObject(timed))
                    .put("dir", weatherDir)
                    .put("base", registration.source.base)
                    .put("earliest", earliest.toString())
                    .put("latest", latest.toString())
                    .put("spacingSeconds", registration.spacingSeconds)
                    // The answer instant travels with the window: the rows
                    // a tap inspects later are re-answered at this very
                    // instant, and the ranking must be the one those verdicts
                    // were computed beside — not the binding's own reading of
                    // a clock a heartbeat later (issue #50 criterion 5).
                    .put("now", answerTime.toString())
                    .toString()
                val answer = JSONObject(backend.compareDepartures(request))
                if (answer.optString("error") == "unreadable-payload") {
                    _state.update {
                        if (superseded(it)) it else it.copy(
                            comparing = false,
                            error = ScreenError(
                                ErrorAt.Window, R.string.err_weather_products,
                                products = answer.optJSONArray("products").stringList(),
                            ),
                        )
                    }
                    return@launch
                }
                if (answer.optString("error") == "candidate-limit") {
                    _state.update {
                        if (superseded(it)) it else it.copy(
                            comparing = false,
                            error = ScreenError(
                                ErrorAt.Window, R.string.err_candidate_limit,
                                BigDecimal.valueOf(answer.getLong("suggestedSpacingSeconds"))
                                    .divide(BigDecimal.valueOf(60), 3, RoundingMode.DOWN)
                                    .stripTrailingZeros().toPlainString(),
                            ),
                        )
                    }
                    return@launch
                }
                if (!answer.optBoolean("installed", true)) {
                    _state.update {
                        if (superseded(it)) it else it.copy(
                            comparison = null,
                            comparing = false,
                            error = ScreenError(
                                ErrorAt.Window,
                                if (answer.optJSONArray("notices").notices().any { it.code == "status-record-unreadable" })
                                    R.string.err_weather_status else R.string.err_no_forecast,
                            ),
                        )
                    }
                    return@launch
                }
                _state.update {
                    if (superseded(it)) it
                    else it.copy(
                        comparison = comparisonOf(answer).copy(
                            stamp = stamps.incrementAndGet(),
                            answerTime = answerTime.toString(),
                        ),
                        timedRoute = timed,
                        comparing = false,
                        error = null,
                    )
                }
            } catch (e: Exception) {
                _state.update {
                    if (superseded(it)) it
                    else it.copy(
                        comparing = false,
                        error = ScreenError(ErrorAt.Window, R.string.err_detail, e.message ?: e.javaClass.simpleName),
                    )
                }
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
        _state.update { it.copy(savedLoading = true) }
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
                _state.update {
                    if (it.shelfGeneration != shelf) it else it.copy(
                        saved = saved,
                        savedLoading = false,
                        savedListFailed = false,
                    )
                }
            } catch (e: Exception) {
                _state.update {
                    if (it.shelfGeneration != shelf) it else it.copy(
                        savedLoading = false,
                        savedListFailed = true,
                    )
                }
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
        if (current.savingRoute) return
        val bytes = current.gpxBytes
        val name = current.savedName
        if (bytes == null || current.selectedSegment < 1) {
            _state.update { it.copy(error = ScreenError(ErrorAt.Saved, R.string.err_saved_nothing)) }
            return
        }
        when (backend.savedRouteNameProblem(name)) {
            "empty" -> {
                _state.update { it.copy(error = ScreenError(ErrorAt.Saved, R.string.err_saved_name)) }
                return
            }
            "too-long" -> {
                _state.update { it.copy(error = ScreenError(ErrorAt.Saved, R.string.err_saved_name_long)) }
                return
            }
        }
        _state.update { it.copy(savingRoute = true, error = it.error?.takeUnless { error -> error.at == ErrorAt.Saved }) }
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
                        savedName = if (it.savedName == name) "" else it.savedName,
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
            } finally {
                _state.update { it.copy(savingRoute = false) }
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
        val mine = _state.updateAndGet { it.openingAnotherFile().copy(openingSavedId = id) }.inputGeneration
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
                        importing = false,
                        openingSavedId = null,
                        useRecorded = travel == "recorded",
                        speedKMH = if (travel == "speed" && speed != null) speed else it.speedKMH,
                        speedText = if (travel == "speed" && speed != null) speed.toString() else it.speedText,
                        timingChosen = travel.isNotEmpty(),
                    )
                }
            } catch (e: Exception) {
                _state.update {
                    if (it.inputGeneration != mine) it
                    else it.copy(importing = false, openingSavedId = null, error = ScreenError(ErrorAt.Saved, R.string.err_saved_open))
                }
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
        if (id in _state.value.deletingSavedIds) return
        _state.update {
            it.copy(deletingSavedIds = it.deletingSavedIds + id, error = it.error?.takeUnless { error -> error.at == ErrorAt.Saved })
        }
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
            } finally {
                _state.update { it.copy(deletingSavedIds = it.deletingSavedIds - id) }
            }
        }
    }

    fun refreshStatus() {
        _state.update { it.copy(snapshotLoading = true) }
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
        _state.update { if (it.snapshotGeneration == weather) it.copy(snapshotLoading = true) else it }
        val request = JSONObject()
            .put("dir", weatherDir)
            .put("base", current.source.base)
            .toString()
        try {
            val status = parseSnapshot(JSONObject(backend.snapshotStatus(request)))
            _state.update {
                if (it.snapshotGeneration != weather) it else it.copy(
                    snapshot = status,
                    snapshotLoading = false,
                    snapshotStatusFailed = false,
                )
            }
        } catch (e: Exception) {
            _state.update {
                if (it.snapshotGeneration != weather) it
                else it.copy(snapshotLoading = false, snapshotStatusFailed = true)
            }
        }
    }

    private fun fail(e: Throwable) {
        _state.update { it.copy(error = ScreenError(ErrorAt.Saved, R.string.err_detail, e.message ?: e.javaClass.simpleName)) }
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
            description = one.optJSONObject("description")?.let(::segmentDescriptionOf),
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
    description = record.optJSONObject("description")?.let(::segmentDescriptionOf),
)

private fun segmentDescriptionOf(one: JSONObject) = SegmentDescription(
    points = one.getInt("points"),
    metres = one.getDouble("metres"),
    timing = one.getString("timing"),
    timed = one.getInt("timed"),
    unreadable = one.getInt("unreadable"),
    durationNanos = one.getLong("durationNanos"),
    speedUsable = one.getBoolean("speedUsable"),
    recordedUsable = one.getBoolean("recordedUsable"),
)

fun parseSnapshot(answer: JSONObject): SnapshotInfo {
    val products = productsOf(answer)
    return SnapshotInfo(
        installed = answer.optBoolean("installed", products.any { it.installed }),
        // "Unreadable" is a product's property, not the directory's: the
        // panel shows each product's own verdict; this aggregate only says
        // whether anything installed is broken.
        usable = products.filter { it.installed }.all { it.usable },
        products = products,
        notices = answer.optJSONArray("notices").notices(),
        provenanceParts = answer.optJSONArray("provenanceParts").provenanceParts(),
    )
}

/** One refresh answer's per-product outcomes; empty for an address-level
 *  failure, where the refusal came before any product was asked. */
fun refreshOutcomes(answer: JSONObject): List<RefreshOutcome> =
    answer.optJSONArray("products").let { list ->
        if (list == null) emptyList() else (0 until list.length()).map { index ->
            val one = list.getJSONObject(index)
            RefreshOutcome(
                product = one.optString("product"),
                status = one.optString("status"),
                kind = one.optStringOrNull("kind"),
                message = one.optStringOrNull("message"),
                notes = one.optJSONArray("notices").notices(),
            )
        }
    }

/** One product's block, as a status, trip or comparison answer states it. */
fun productOf(one: JSONObject): ProductInfo = ProductInfo(
    product = one.optString("product"),
    installed = one.optBoolean("installed", false),
    usable = one.optBoolean("usable", true),
    reference = one.optStringOrNull("reference"),
    ageSeconds = one.optLongOrNull("ageSeconds"),
    stale = one.optBooleanOrNull("stale"),
    staleAfterSeconds = one.optLongOrNull("staleAfterSeconds"),
    validFrom = one.optStringOrNull("validFrom"),
    validTo = one.optStringOrNull("validTo"),
    measuredFrom = one.optStringOrNull("measuredFrom"),
    measuredTo = one.optStringOrNull("measuredTo"),
    intervalSeconds = one.optLongOrNull("intervalSeconds"),
    cellSize = one.optJSONArray("cellSize")?.let { list ->
        if (list.length() < 2) null else listOf(list.optDouble(0), list.optDouble(1))
    },
    cellUnits = one.optStringOrNull("cellUnits"),
    coveredSeconds = one.optLongOrNull("coveredSeconds"),
    digest = one.optStringOrNull("digest"),
    base = one.optStringOrNull("base"),
    reason = one.optStringOrNull("reason"),
    failure = one.optStringOrNull("failure"),
)

fun productsOf(answer: JSONObject): List<ProductInfo> =
    answer.optJSONArray("products").let { list ->
        if (list == null) emptyList() else (0 until list.length()).map { index -> productOf(list.getJSONObject(index)) }
    }

/** The weather block of a trip or comparison answer: the products, under
 *  the aggregate headline the binding states beside them. */
fun weatherOf(answer: JSONObject): ForecastWeather = ForecastWeather(
    products = productsOf(answer),
    reference = answer.optStringOrNull("reference"),
    ageSeconds = answer.optLongOrNull("ageSeconds"),
    stale = answer.optBoolean("stale", false),
    digest = answer.optStringOrNull("digest"),
    notices = answer.optJSONArray("notices").notices(),
    provenanceParts = answer.optJSONArray("provenanceParts").provenanceParts(),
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
    products = productsOf(answer),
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
    weather = weatherOf(answer),
)

fun parseResult(answer: JSONObject): TripResult = TripResult(
    departure = answer.optString("departure"),
    travel = answer.optStringOrNull("travel"),
    metrics = metricsOf(answer),
    products = productsOf(answer),
    timeline = answer.optJSONArray("timeline").stretches(),
    timelineTruncated = answer.optBoolean("timelineTruncated", false),
    weather = weatherOf(answer),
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
            product = one.optStringOrNull("product"),
        )
    }

private fun JSONArray?.provenanceParts(): List<ProvenancePart> =
    if (this == null) emptyList() else (0 until length()).map { index ->
        val item = getJSONObject(index)
        ProvenancePart(item.getString("code"), item.optJSONArray("args").stringList())
    }

private fun JSONArray?.notices(): List<CacheNotice> =
    if (this == null) emptyList() else (0 until length()).map { index ->
        val item = getJSONObject(index)
        CacheNotice(item.getString("code"), item.optJSONArray("args").stringList())
    }

private fun JSONArray?.stringList(): List<String> =
    if (this == null) emptyList() else (0 until length()).map { get(it).toString() }

private fun JSONObject.optStringOrNull(key: String): String? =
    if (has(key) && !isNull(key)) optString(key).takeUnless { it.isEmpty() } else null

private fun JSONObject.optLongOrNull(key: String): Long? = if (has(key)) optLong(key) else null
private fun JSONObject.optDoubleOrNull(key: String): Double? = if (has(key)) optDouble(key) else null
private fun JSONObject.optBooleanOrNull(key: String): Boolean? = if (has(key)) optBoolean(key) else null

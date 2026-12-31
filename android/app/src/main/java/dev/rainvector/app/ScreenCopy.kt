// SPDX-License-Identifier: MIT
package dev.rainvector.app

import android.content.Context
import android.text.format.DateFormat
import androidx.compose.runtime.Composable
import androidx.compose.runtime.remember
import androidx.compose.ui.platform.LocalContext
import java.text.SimpleDateFormat
import java.time.Duration
import java.time.Instant
import java.time.LocalDateTime
import java.time.ZoneId
import java.util.Date
import java.util.Locale
import kotlin.math.floor

/**
 * The screen's sentences (issue #42 criterion 4). Every wording lives in
 * `res/values/strings.xml`, and nothing here formats a number in the
 * device's ambient locale: the formats that matter (a rain depth, a share
 * of a trip) state their decimals through [Locale.ROOT], so the same answer
 * reads the same on every device, and the sentences that carry those numbers
 * pass them in pre-formatted.
 */
class ScreenCopy(private val context: Context) {

    private fun str(id: Int, vararg args: Any): String =
        if (args.isEmpty()) context.getString(id) else context.getString(id, *args)

    /** A sentence with a count in it is a [plurals] entry, chosen by the
     *  count a traveler reads (issue #42 criterion 4): a translation gets
     *  every form of the sentence whole, never half of one. */
    private fun plural(id: Int, quantity: Int, vararg args: Any): String =
        context.resources.getQuantityString(id, quantity, *args)

    fun fixed2(value: Double): String = String.format(Locale.ROOT, "%.2f", value)
    fun fixed1(value: Double): String = String.format(Locale.ROOT, "%.1f", value)

    /** A timestamp from the binding, shown in the device's ordinary local
     *  date and time format rather than the machine format used at the seam. */
    fun dateTime(timestamp: String?, includeSeconds: Boolean = false): String {
        if (timestamp == null) return "?"
        val instant = Instant.parse(timestamp)
        val date = Date.from(instant)
        val hasSecondPrecision = includeSeconds || instant.nano != 0 || instant.epochSecond % 60L != 0L
        return str(
            R.string.date_time,
            DateFormat.getDateFormat(context).format(date),
            formatClockTime(date, hasSecondPrecision),
        )
    }

    fun time(localDateTime: LocalDateTime, zone: ZoneId): String =
        formatClockTime(Date.from(localDateTime.atZone(zone).toInstant()))

    private fun formatClockTime(date: Date, includeSeconds: Boolean = false): String {
        if (!includeSeconds) return DateFormat.getTimeFormat(context).format(date)
        val locale = context.resources.configuration.locales[0]
        val skeleton = if (DateFormat.is24HourFormat(context)) "Hms" else "hms"
        val pattern = DateFormat.getBestDateTimePattern(locale, skeleton)
        return SimpleDateFormat(pattern, locale).format(date)
    }


    /** A name lower-cased into a sentence, whatever language the device
     *  believes it is writing in: a dotted capital must not gain a dot. */
    private fun lower(value: String): String = value.lowercase(Locale.ROOT)

    /** The product's own name, as the panel and every answer row spell it. */
    fun productName(key: String): String = when (key) {
        "nowcast" -> str(R.string.prod_nowcast)
        "longer-range" -> str(R.string.prod_longer_range)
        else -> key
    }

    fun formatDuration(seconds: Long?): String = when {
        seconds == null -> "?"
        seconds < 60 -> str(R.string.dur_seconds, seconds.toString())
        seconds % 60 == 0L -> str(R.string.dur_minutes, (seconds / 60).toString())
        // The odd seconds stay on the duration: a wet stretch of 10 min 40 s
        // and one of 11 min are different answers, and both print "10 min"
        // the moment the seconds are dropped.
        else -> str(R.string.dur_min_sec, (seconds / 60).toString(), (seconds % 60).toString())
    }

    /** How finely this product answers, in its own units — never another
     *  product's: quoting the radar's five minutes for the model's hour would
     *  claim a precision the forecast does not have (issue #48 criterion 5). */
    fun resolutionLine(product: ProductInfo): String =
        when (product.intervalSeconds) {
            null -> str(R.string.resolution_unstated)
            300L -> str(R.string.resolution_5min)
            3600L -> str(R.string.resolution_hourly)
            else -> str(R.string.resolution_every, formatDuration(product.intervalSeconds))
        } + (product.cellSize?.let {
            str(R.string.resolution_cells, it[0].toString(), it[1].toString(), product.cellUnits ?: "")
        } ?: "")

    /**
     * The forecast an answer came from: which one, how old, and whether its
     * age passed the freshness limit. A snapshot older than that limit but
     * still covering the trip keeps its recommendation (DESIGN.md 6.4), so
     * the age is stated beside the answer rather than replacing it — and
     * named, because "stale" without the limit it staled against is a
     * warning nobody can check.
     */
    fun snapshotLine(reference: String?, ageSeconds: Long?, stale: Boolean, staleAfterSeconds: Long? = null): String =
        when {
            !stale -> str(R.string.snapshot_fresh, dateTime(reference), formatDuration(ageSeconds))
            staleAfterSeconds == null ->
                str(R.string.snapshot_stale, dateTime(reference), formatDuration(ageSeconds))
            else -> str(
                R.string.snapshot_stale_limit,
                dateTime(reference), formatDuration(ageSeconds), formatDuration(staleAfterSeconds),
            )
        }

    /**
     * How much of a trip an answer speaks for, led by the share: that is the
     * number which survives the durations arriving in whole seconds, and it
     * is only ever rounded down, because a partial answer whose fractions
     * rounded its percentage up to 100% would state a covered trip
     * (DESIGN.md 6.3) — the one thing coverage exists to keep apart.
     */
    /** The share, floored to a tenth of a percent: the number which
     *  survives the durations arriving in whole seconds, and only ever
     *  rounded down (DESIGN.md 6.3). */
    private fun shareOf(coveragePercent: Double): String =
        String.format(Locale.ROOT, "%.1f", floor(coveragePercent * 10.0) / 10.0)

    fun coveragePhrase(metrics: TripMetrics): String {
        if (metrics.complete) return str(R.string.cov_complete)
        val share = shareOf(metrics.coveragePercent)
        val covered = formatDuration(metrics.coveredSeconds)
        val total = formatDuration(metrics.totalSeconds)
        // Where the truncated durations do differ they are worth setting out,
        // and named as what they are: the binding floors each duration at a
        // whole second, so 0.9 s of answered travel arrives as 0 s and never
        // as the second nearest to it.
        val where = if (covered == total) "" else str(R.string.cov_durations, covered, total)
        return str(R.string.cov_partial, share, where)
    }

    /** The trip panel's coverage line, complete or not: one whole sentence
     *  either way, never a sentence half built in code (issue #42
     *  criterion 4). */
    fun resultCoverage(metrics: TripMetrics): String =
        if (metrics.complete) str(R.string.result_coverage_complete)
        else str(R.string.result_coverage, coveragePhrase(metrics))

    /**
     * The coarse product the installed forecast contains, if any: a name for
     * the note that departures are weighed finer than that product answers.
     * The weighing stated is the chosen interval in seconds, not some
     * product's interval — with only the model installed, five-minute spacing
     * is still five-minute spacing, answered against hourly totals (issue #50
     * criterion 3).
     */
    fun coarseAnsweredNote(snapshot: SnapshotInfo?, spacingSeconds: Long): String? {
        val coarse = snapshot?.products?.firstOrNull { (it.intervalSeconds ?: 0L) > 300L && it.installed }
            ?: return null
        val interval = when (coarse.intervalSeconds) {
            3600L -> str(R.string.res_word_hourly)
            else -> str(R.string.res_word_every, formatDuration(coarse.intervalSeconds))
        }
        return str(
            R.string.coarse_note,
            formatDuration(spacingSeconds), lower(productName(coarse.product)), interval,
        )
    }

    /** How many candidates the ranking could choose among, of how many
     *  were tested — the count that makes a recommendation what it is. */
    fun comparisonCovered(comparison: Comparison): String =
        plural(
            R.plurals.comparison_covered, comparison.candidates.size,
            comparison.covered.toString(), comparison.candidates.size.toString(),
        )

    /** What a comparison never can say, stated once for the whole panel
     *  and not per row (issue #50 criterion 4). */
    fun comparisonNote(comparison: Comparison): String =
        plural(R.plurals.comparison_note, comparison.candidates.size, comparison.candidates.size.toString())

    /** The window as the instants it was asked with, dates and all: two
     *  endpoints on either side of midnight are not the same window their
     *  clock times would describe. */
    fun comparisonLine(comparison: Comparison): String {
        val includeSeconds = comparison.spacingSeconds % 60L != 0L
        val from = dateTime(comparison.earliest, includeSeconds)
        val to = dateTime(comparison.latest, includeSeconds)
        val every = formatDuration(comparison.spacingSeconds)
        val perTrip = formatDuration(comparison.travelSeconds)
        return when (comparison.travel) {
            "speed" -> str(R.string.comparison_line_by_speed, from, to, every, perTrip)
            "recorded" -> str(R.string.comparison_line_by_recorded, from, to, every, perTrip)
            else -> str(R.string.comparison_line, from, to, every, perTrip)
        }
    }

    /**
     * The recommendation's one sentence: how many it was chosen among,
     * stated as what that number is. A single covered candidate is not
     * "best of" anything — it is the only candidate the forecast could
     * answer for at all, and saying "best" there would imply a comparison
     * that never happened.
     */
    fun recommendationLine(comparison: Comparison): String {
        val departure = dateTime(
            comparison.recommendation?.departure,
            comparison.spacingSeconds % 60L != 0L,
        )
        return when {
            comparison.covered == 1 -> plural(
                R.plurals.rec_sole, comparison.candidates.size,
                departure, comparison.candidates.size.toString(),
            )
            else -> str(R.string.rec_best, departure, comparison.covered.toString())
        }
    }

    /**
     * The ranking sentence's other half: what the comparison did not do. A
     * sole fully covered candidate was not beaten by anyone — the others
     * were never eligible to be ranked at all — and no sentence here may
     * imply the ranking saw the instants between the ones it tested
     * (issue #50 criterion 4).
     */
    fun rankingScopeNote(comparison: Comparison): String {
        if (comparison.covered == 1) {
            val others = comparison.candidates.size - 1
            return if (others <= 0) {
                str(R.string.rank_sole_none)
            } else {
                plural(R.plurals.rank_sole_others, others, others.toString())
            }
        }
        return str(R.string.rank_scope, comparison.candidates.size.toString())
    }

    /**
     * The fallback disclosure of an answer (issue #43 criterion 5; ADR 0012
     * as amended): every cache named by a product's own record that
     * actually answered — spoke some minute where it was asked, or belongs
     * to a block that describes weather rather than one trip — and is not
     * the cache the traveler stands on, stated once beside the selected
     * one. A product installed and readable but silent on this trip
     * delivered none of it and is named by its block, not by this line
     * (ADR 0014). No such name, no sentence.
     */
    fun fallbackNotes(products: List<ProductInfo>, selectedBase: String): List<String> =
        products.filter { one ->
            one.coveredSeconds?.let { one.installed && one.usable && it > 0L } ?: (one.installed && one.usable)
        }
            .mapNotNull { it.base }
            .distinct()
            .filter { it.trimEnd('/') != selectedBase.trimEnd('/') }
            .map { str(R.string.answer_from_other, it, selectedBase) }

    /**
     * When a trip's minutes were answered by more than one product, say so
     * and name how much each answered — a recommendation that rests half on
     * the model must not read like a radar nowcast (issue #50 criterion 4).
     * Null when one product spoke for every minute. Products may speak in
     * any order or interleave, so nothing here assumes which filled which
     * gap.
     */
    fun mixedSourceNote(products: List<ProductInfo>): String? {
        val spoke = products.filter { it.spoke }
        if (spoke.size < 2) return null
        val parts = spoke.joinToString(", ") {
            str(R.string.mixed_part, lower(productName(it.product)), formatDuration(it.coveredSeconds))
        }
        return str(R.string.mixed_note, parts)
    }

    /**
     * What the products of one trip's answer contributed, in order: named
     * with their own verdict — fresh or stale at their own limit when they
     * spoke, unused when the trip never reached past another product's
     * horizon, and absent when this machine holds no such forecast at all
     * (issue #50 criterion 4 — a row that leaned on the model must not read
     * as a nowcast).
     */
    fun productSuffix(products: List<ProductInfo>): String = products.joinToString(" + ") { product ->
        val name = lower(productName(product.product))
        when {
            !product.installed -> str(R.string.suffix_absent, name)
            !product.spoke -> str(R.string.suffix_unused, name)
            product.stale == true -> str(R.string.suffix_stale, name)
            else -> str(R.string.suffix_fresh, name)
        }
    }

    /** One candidate row, as it is read: the numbers, and how much of the trip they describe. */
    fun candidateLine(candidate: Candidate, includeSeconds: Boolean = false): String {
        val metrics = candidate.metrics
        val suffix = if (candidate.products.size > 1) {
            str(R.string.cand_suffix, productSuffix(candidate.products))
        } else {
            ""
        }
        if (!metrics.estimate) {
            return str(
                R.string.cand_no_estimate,
                dateTime(candidate.departure, includeSeconds),
                metrics.noEstimateReason ?: str(R.string.cand_no_estimate_default),
                suffix,
            )
        }
        return str(
            R.string.cand_line,
            dateTime(candidate.departure, includeSeconds),
            metrics.rainMM?.let { fixed2(it) } ?: "?",
            formatDuration(metrics.wetSeconds),
            metrics.peakMMPerHour?.let { fixed1(it) } ?: "?",
            coveragePhrase(metrics),
            suffix,
        )
    }

    /** One stretch of a trip, said by when and by where at once. */
    fun stretchLine(stretch: Stretch): String {
        val whenAlong = str(
            R.string.stretch_when,
            formatDuration(stretch.fromNanos / 1_000_000_000),
            formatDuration(stretch.toNanos / 1_000_000_000),
        )
        val where = str(
            R.string.stretch_where,
            fixed1(stretch.fromMetres / 1000), fixed1(stretch.toMetres / 1000),
        )
        // Whichever product was asked about these minutes is named whatever
        // its answer, so a stretch the forecast could not speak for still
        // says whose silence it is (issue #50 criterion 4).
        val answered = stretch.product?.let { str(R.string.stretch_answered, lower(productName(it))) }
        if (stretch.state == "unknown") {
            // One sentence per template: the silence, its place, and whose
            // silence it is, stated by the resource and not joined in code.
            return if (answered != null) {
                str(R.string.stretch_unknown_line_answered, whenAlong, where, lower(productName(stretch.product!!)))
            } else {
                str(R.string.stretch_unknown_line, whenAlong, where)
            }
        }
        // Minutes that recorded no rain at all are named by their state
        // alone: a zero is an answer of its own, and printing one beside
        // "dry" would make the state look like an inference from it.
        val measured = listOfNotNull(
            stretch.rainMM?.takeIf { it > 0.0 }?.let { str(R.string.stretch_depth, fixed2(it)) },
            stretch.peakMMPerHour?.takeIf { it > 0.0 }?.let { str(R.string.stretch_peak, fixed1(it)) },
        ).joinToString(", ")
        return listOfNotNull(
            "${stretchStateLabel(stretch.state)} · $whenAlong · $where",
            measured.takeIf { it.isNotEmpty() },
            answered,
        ).joinToString(" · ")
    }

    /** The shelf's row: a name, a segment, and the clock the store kept. */
    fun savedTravel(route: SavedRouteInfo): String = when (route.travel) {
        "recorded" -> str(R.string.saved_travel_recorded)
        "speed" -> str(R.string.saved_travel_speed, route.speedKMH?.toString() ?: "?")
        // A route saved without a preference says so, rather than wearing
        // the screen's default.
        else -> str(R.string.saved_travel_none)
    }

    fun savedRow(route: SavedRouteInfo): String =
        str(R.string.saved_row, route.summary, route.segment.toString(), savedTravel(route))

    /** What a failed cache request of some kind means in the screen's words. */
    private fun failureSentences(kind: String?, message: String?): List<String> = when (kind) {
        "unavailable" -> listOf(str(R.string.fail_unavailable))
        "unknown-host" -> listOf(str(R.string.fail_unknown_host))
        "untrusted" -> listOf(str(R.string.fail_untrusted))
        "unauthorized" -> listOf(str(R.string.fail_unauthorized))
        "incompatible" -> listOf(str(R.string.fail_incompatible))
        "digest", "too-large" -> listOf(str(R.string.fail_bytes))
        "address" -> listOf(str(R.string.fail_address))
        else -> listOf(message?.let { str(R.string.said_line, it) } ?: str(R.string.fail_default))
    }

    /** What one product's refresh attempt did, in the panel's words. */
    private fun outcomeSentence(outcome: RefreshOutcome): String {
        // Neutral about whose file is kept: the binding suppresses a snapshot
        // belonging to another cache and says so in a note, so this line must
        // not promise one the chosen cache has (issue #17 criterion 3). A
        // cache that publishes no longer-range model is not failing to
        // deliver one: an absence is said as an absence (issue #49 criterion
        // 3), and it is the whole reason this line exists. Each product's
        // account is one sentence, not a fragment joined into a line (issue
        // #42 criterion 4); the binding's note is data, stated on its own.
        val product = lower(productName(outcome.product))
        val sentence = when (outcome.status) {
            "refreshed" -> str(R.string.outcome_refreshed, product)
            "current" -> str(R.string.outcome_current, product)
            "keeping" -> str(R.string.outcome_keeping, product)
            "absent" -> str(R.string.outcome_absent, product)
            "failed" -> return ((
                listOf(str(R.string.outcome_failed, product)) +
                    failureSentences(outcome.kind, outcome.message) +
                    outcome.notes.map { str(R.string.outcome_note_line, it) }
                ).joinToString("\n")
            )
            else -> str(R.string.outcome_status, product, outcome.status)
        }
        return (listOf(sentence) + outcome.notes.map { str(R.string.outcome_note_line, it) }).joinToString("\n")
    }

    /**
     * The refresh panel's line: the aggregate verdict, then what each product
     * itself did. One product's failure never stands for the other's success,
     * and the aggregate never smooths the two into one word (issue #50
     * criterion 2).
     */
    fun refreshLine(done: RefreshState.Done): String {
        if (done.products.isEmpty()) {
            // An address-level failure: nothing was asked of any product.
            return (
                listOf(str(R.string.refresh_headline_failed)) +
                    failureSentences(done.kind, done.message) +
                    done.notes.map { str(R.string.outcome_note_line, it) }
                ).joinToString("\n")
        }
        val headline = when (done.status) {
            "ok" -> str(R.string.refresh_headline_ok)
            "partial" -> str(R.string.refresh_headline_partial)
            "failed" -> str(R.string.refresh_headline_failed)
            else -> done.status
        }
        return (listOf(headline) + done.products.map { outcomeSentence(it) }).joinToString("\n")
    }

    /** The timeline state's own word, so a protocol token never prints as
     *  interface text (issue #42 criterion 4); an unknown token prints as
     *  the data it is. */
    private fun stretchStateLabel(state: String): String = when (state) {
        "dry" -> str(R.string.stretch_state_dry)
        "wet" -> str(R.string.stretch_state_wet)
        "below-wet-threshold" -> str(R.string.stretch_state_below)
        else -> state
    }

    /** What the screen states for a failure [ScreenError] the ViewModel named. */
    fun errorText(error: ScreenError): String =
        error.detail?.let { str(error.key, it) } ?: str(error.key)
}

/** The screen's sentences, as this configuration's resources speak them. */
@Composable
fun rememberCopy(): ScreenCopy {
    val context = LocalContext.current
    return remember(context) { ScreenCopy(context) }
}

/**
 * The age as of *now*, not as of the last status call, judged against this
 * product's own limit — the nowcast stales at fifteen minutes and the
 * model's hours of validity age at their own, and judging either by the
 * other's clock would be a verdict the forecast never gave (ADR 0014).
 */
fun liveAge(product: ProductInfo, now: Instant): Pair<Long?, Boolean> {
    val reference = product.reference?.let { runCatching { Instant.parse(it) }.getOrNull() }
        ?: return product.ageSeconds to (product.stale == true)
    val age = maxOf(product.ageSeconds ?: 0L, Duration.between(reference, now).seconds)
    return age to (age > (product.staleAfterSeconds ?: 15L * 60))
}

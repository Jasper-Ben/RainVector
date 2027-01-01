// SPDX-License-Identifier: MIT
package dev.rainvector.app

import android.content.Context
import android.provider.Settings
import androidx.test.core.app.ApplicationProvider
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.annotation.Config
import java.time.LocalDateTime
import java.time.ZoneId
import java.util.Locale
import java.util.TimeZone

/**
 * The sentences a comparison is read through. They are here because what a
 * traveler must not be able to misread — that an unanswered minute is not a
 * dry one, and that a partial number describes only part of a trip — is
 * decided by the wording, not by the numbers. Since issue #42 the wording
 * lives in the app's resources, so these tests read the same resource file
 * the screen reads: a sentence cannot be reworded in one place without
 * failing here.
 */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
class ComparisonTextTest {
    private val copy = ScreenCopy(ApplicationProvider.getApplicationContext())

    private fun candidate(
        departure: String,
        estimate: Boolean = true,
        complete: Boolean = true,
        rainMM: Double? = 0.4,
        wetSeconds: Long? = 120,
        peak: Double? = 2.5,
        coveragePercent: Double = 100.0,
        coveredSeconds: Long = 300,
        totalSeconds: Long = 655,
        noEstimateReason: String? = null,
        products: List<ProductInfo> = emptyList(),
    ) = Candidate(
        departure = departure,
        metrics = TripMetrics(
            estimate = estimate, complete = complete, rainMM = rainMM, wetSeconds = wetSeconds,
            peakMMPerHour = peak, coveredSeconds = if (complete) 655 else coveredSeconds, totalSeconds = totalSeconds,
            coveragePercent = coveragePercent, noEstimateReason = noEstimateReason,
        ),
        products = products,
    )

    /** A product row as a trip answer states it: the nowcast spoke over
     *  [nowcastSeconds] of the trip (all of it by default) and the model
     *  installed itself over the rest — or nowhere, when installed is false. */
    private fun pair(
        nowcastSeconds: Long = 655,
        modelSeconds: Long = 0,
        modelInstalled: Boolean = true,
        nowcastStale: Boolean = false,
    ) = listOf(
        ProductInfo("nowcast", stale = nowcastStale, intervalSeconds = 300, coveredSeconds = nowcastSeconds),
        ProductInfo("longer-range", installed = modelInstalled, intervalSeconds = 3600,
            coveredSeconds = modelSeconds),
    )

    private fun comparison(
        covered: Int,
        tested: Int,
        recommendation: Candidate? = candidate("2026-12-13T06:05:00Z"),
    ) = Comparison(
        stamp = 1,
        earliest = "2026-12-13T06:00:00Z", latest = "2026-12-13T06:20:00Z",
        spacingSeconds = 300, travelSeconds = 655, travel = "speed",
        covered = covered,
        candidates = (0 until tested).map { candidate("2026-12-13T06:0${it}:00Z") },
        recommendation = recommendation,
        noRecommendationReason = null,
        weather = ForecastWeather(products = pair(), reference = null, ageSeconds = 0, stale = false,
            digest = null),
    )

    // The count in the caveat enters its sentence as preformatted text like
    // every other number — and both plural branches must read, since a
    // one-candidate window is exactly where a %d left to the resource's
    // locale would crash instead of speaking (issue #42 criterion 4).
    @Test
    fun `the comparison caveat counts in preformatted words`() {
        val one = copy.comparisonNote(comparison(covered = 1, tested = 1))
        assertTrue(one, one.contains("1 departure"))
        val four = copy.comparisonNote(comparison(covered = 4, tested = 4))
        assertTrue(four, four.contains("4 departures"))
    }

    @Test
    fun `reason tokens become actionable screen copy`() {
        val noEstimate = copy.noEstimateReason("no-trip-coverage")
        assertTrue(noEstimate, noEstimate.contains("does not mean") && noEstimate.contains("refresh"))
        val noRecommendation = copy.noRecommendationReason("no-fully-covered-candidate")
        assertTrue(noRecommendation, noRecommendation.contains("Shorten the window") && noRecommendation.contains("refresh"))
        assertFalse(noEstimate, noEstimate.contains("no-trip-coverage"))
        assertFalse(noRecommendation, noRecommendation.contains("no-fully-covered-candidate"))
        assertTrue(copy.noEstimateReason("unknown").contains("could not explain"))
        assertTrue(copy.noRecommendationReason("unknown").contains("could not explain"))
    }

    @Test
    fun `refresh failures distinguish an absent forecast from a missing advertised payload`() {
        val missing = copy.refreshLine(RefreshState.Done(
            status = "failed", kind = "missing-product", message = null, notes = emptyList(),
        ))
        val broken = copy.refreshLine(RefreshState.Done(
            status = "failed", kind = "broken-promise", message = null, notes = emptyList(),
        ))
        assertTrue(missing, missing.contains("does not provide"))
        assertTrue(broken, broken.contains("advertised a forecast"))
        assertTrue(missing, missing.contains("cache operator"))
        assertTrue(broken, broken.contains("cache operator"))
    }

    @Test
    fun `unreadable weather names each affected product`() {
        val line = copy.errorText(ScreenError(
            ErrorAt.Timing, R.string.err_weather_products,
            products = listOf("nowcast", "longer-range"),
        ))
        assertTrue(line, line.contains("nowcast") && line.contains("longer-range model"))
        assertTrue(line, line.contains("Refresh"))
    }

    @Test
    fun `model quantization provenance uses resource copy`() {
        val line = copy.provenanceText(ProvenancePart("model-quantization", listOf("0.01")))
        assertTrue(line, line.contains("0.01 mm/h"))
        assertTrue(line, line.contains("unknown, not zero"))
        assertFalse(line, line.contains(";") || line.contains("—"))
    }

    @Test
    fun `an untimable stationary segment asks for another segment`() {
        val line = copy.segmentDescription(SegmentDescription(
            points = 2, metres = 0.0, timing = "backwards", timed = 2,
            unreadable = 0, durationNanos = -1_000_000_000L, speedUsable = false, recordedUsable = false,
        ))
        assertTrue(line, line.contains("Choose another continuous segment"))
        assertFalse(line, line.contains("Time this segment by speed"))
    }

    @Test
    fun `zero elapsed time does not imply a usable recording`() {
        val line = copy.segmentDescription(SegmentDescription(
            points = 2, metres = 0.0, timing = "recorded", timed = 2,
            unreadable = 0, durationNanos = 0L, speedUsable = false, recordedUsable = false,
        ))
        assertTrue(line, line.contains("Choose another continuous segment"))
    }

    @Test
    fun `segment details use resource sentences and preserve fractional timing`() {
        val line = copy.segmentDescription(SegmentDescription(
            points = 2, metres = 2732.0, timing = "partial", timed = 1,
            unreadable = 1, durationNanos = 61_500_000_000L, speedUsable = true, recordedUsable = false,
        ))
        assertTrue(line, line.contains("2 points") && line.contains("2.73 km"))
        assertTrue(line, line.contains("1 of 2 points") && line.contains("61.5 s"))
        assertTrue(line, line.contains("could not read 1 timestamp"))
    }

    @Test
    fun `a missing catalog directs the traveler to its address`() {
        val line = copy.connectionFailure("missing-catalog")
        assertTrue(line, line.contains("catalog could not be found"))
        assertTrue(line, line.contains("address and deployment path"))
    }

    @Test
    fun `a missing region is not described as an unsupported protocol`() {
        val line = copy.connectionFailure("missing-region")
        assertTrue(line, line.contains("forecast region"))
        assertFalse(line, line.contains("protocol"))
    }

    @Test
    fun `an oversized catalog suggests retrying the tested cache`() {
        val line = copy.connectionFailure("too-large")
        assertTrue(line, line.contains("cache operator"))
        assertFalse(line, line.contains("refresh"))
    }

    @Test
    fun `a rejected test login refers to the current editor`() {
        val line = copy.connectionFailure("unauthorized")
        assertTrue(line, line.contains("user and password here"))
        assertFalse(line, line.contains("saved credential"))
    }

    @Test
    fun `an unreadable record is explained in screen wording`() {
        val line = copy.refreshLine(RefreshState.Done(
            status = "ok", kind = null, message = null, notes = emptyList(),
            products = listOf(RefreshOutcome("nowcast", "refreshed", null, null,
                listOf(CacheNotice("record-unreadable")))),
        ))
        assertTrue(line, line.contains("record could not be read"))
        assertTrue(line, line.contains("as if no forecast were installed"))
        assertFalse(line, line.contains(";"))
    }

    @Test
    fun `an unexpected refresh failure includes a next step`() {
        val line = copy.refreshLine(RefreshState.Done(
            status = "failed", kind = "other", message = "unexpected reply", notes = emptyList(),
        ))
        assertTrue(line, line.contains("could not be completed"))
        assertTrue(line, line.contains("try again"))
    }

    @Test
    fun `clock summaries do not change with the locale default`() {
        val context = ApplicationProvider.getApplicationContext<Context>()
        val previousLocale = Locale.getDefault()
        val previousZone = TimeZone.getDefault()
        val previousClock = Settings.System.getString(context.contentResolver, Settings.System.TIME_12_24)
        try {
            Settings.System.putString(context.contentResolver, Settings.System.TIME_12_24, null)
            val time = LocalDateTime.of(2026, 12, 13, 18, 5)
            TimeZone.setDefault(TimeZone.getTimeZone("Europe/Amsterdam"))
            Locale.setDefault(Locale.US)
            val first = copy.time(time, ZoneId.of("UTC"))
            Locale.setDefault(Locale.forLanguageTag("ar"))
            assertTrue(first, first == copy.time(time, ZoneId.of("UTC")))
            assertTrue(first, first.contains("18") && first.contains("05"))
        } finally {
            Settings.System.putString(context.contentResolver, Settings.System.TIME_12_24, previousClock)
            Locale.setDefault(previousLocale)
            TimeZone.setDefault(previousZone)
        }
    }

    @Test
    fun `decimal numbers use the same digits and separator across locales`() {
        val previous = Locale.getDefault()
        try {
            Locale.setDefault(Locale.GERMANY)
            assertTrue(copy.fixed2(12.5) == "12.50")
            Locale.setDefault(Locale.forLanguageTag("ar"))
            assertTrue(copy.fixed2(12.5) == "12.50")
        } finally {
            Locale.setDefault(previous)
        }
    }

    @Test
    fun `a candidate row uses a readable local departure time`() {
        val line = copy.candidateLine(candidate("2026-12-13T06:00:00Z"))
        assertTrue(line, line.contains(copy.dateTime("2026-12-13T06:00:00Z")))
        assertFalse("the interface must not show binding timestamps", line.contains("2026-12-13T"))
        assertTrue(line, line.contains("0.40 mm"))
        assertTrue(line, line.contains("2 min of wet time"))
        assertTrue(line, line.contains("2.5 mm/h"))
        assertTrue("full coverage has to be said, not assumed: $line", line.contains("covers all of your trip"))
    }

    /** The share as the screen's own formatter writes it: no ambient
     *  locale, whatever the device believes it is (issue #42 criterion 4). */
    private fun shareOf(percent: Double) = String.format(Locale.ROOT, "%.1f", percent)

    @Test
    fun `a stale snapshot names the age and the limit it staled against`() {
        val fresh = copy.snapshotLine("2026-12-13T06:00:00Z", 120, stale = false, staleAfterSeconds = 900)
        assertFalse(fresh, fresh.contains("stale"))
        val stale = copy.snapshotLine("2026-12-13T04:00:00Z", 7200, stale = true, staleAfterSeconds = 900)
        assertTrue(stale, stale.contains("stale"))
        assertTrue("the limit is what makes the age mean something: $stale", stale.contains("15 min"))
        assertTrue(stale, stale.contains("120 min"))
    }

    @Test
    fun `a partial row qualifies every number on it`() {
        val line = copy.candidateLine(candidate("2026-12-13T06:10:00Z", complete = false, rainMM = 0.2, coveragePercent = 45.8))
        assertTrue("the share, as this locale writes it: $line",
            line.contains("covers " + shareOf(45.8) + "% of the trip"))
        assertTrue("the durations are truncated, and are named as such: $line",
            line.contains("5 min of 10 min 55 s, whole seconds rounded down"))
        assertTrue("a partial depth must not read as a whole trip's: $line", line.contains("only"))
    }

    @Test
    fun `a partial row that almost covers the trip still says it does not`() {
        val line = copy.candidateLine(
            candidate("2026-12-13T06:10:00Z", complete = false, rainMM = 0.2, coveredSeconds = 654,
                coveragePercent = 99.96),
        )
        assertFalse("a partial answer cannot claim a covered trip: $line",
            line.contains("covers all of your trip"))
        assertFalse("rounding a partial up to a whole trip is the one mistake: $line",
            line.contains(shareOf(100.0)))
        assertTrue("the share is floored, whatever the locale writes after it: $line",
            line.contains(shareOf(99.9)))
    }

    @Test
    fun `an uncovered row says nothing was measured rather than measuring nothing`() {
        val line = copy.candidateLine(
            candidate(
                "2026-12-13T06:15:00Z", estimate = false, complete = false, rainMM = null,
                wetSeconds = null, peak = null, coveragePercent = 0.0,
                noEstimateReason = "no-trip-coverage",
            ),
        )
        assertTrue(line, line.contains("no estimate"))
        assertFalse("missing weather must not print as dry weather: $line", line.contains("0.00 mm"))
    }

    @Test
    fun `two minute-separated departures remain readable rows`() {
        val firstTime = copy.dateTime("2026-12-13T06:00:00Z")
        val secondTime = copy.dateTime("2026-12-13T06:01:00Z")
        val first = copy.candidateLine(candidate("2026-12-13T06:00:00Z"))
        val second = copy.candidateLine(candidate("2026-12-13T06:01:00Z"))
        assertTrue(first, first.contains(firstTime))
        assertTrue("the next minute stays distinguishable: $second", second.contains(secondTime))
        assertFalse("the interface must not show binding timestamps", first.contains("2026-12-13T"))
        assertFalse(firstTime, firstTime == secondTime)
    }

    @Test
    fun `non-minute candidate spacing and recommendation retain seconds`() {
        val departure = "2026-12-13T06:01:30Z"
        val answer = comparison(covered = 2, tested = 2).copy(
            latest = departure,
            spacingSeconds = 90,
            candidates = listOf(
                candidate("2026-12-13T06:00:00Z"),
                candidate(departure),
            ),
            recommendation = candidate(departure),
        )
        val includeSeconds = answer.spacingSeconds % 60L != 0L
        val first = copy.candidateLine(answer.candidates[0], includeSeconds = includeSeconds)
        val second = copy.candidateLine(answer.candidates[1], includeSeconds = includeSeconds)
        val localDeparture = copy.dateTime(departure)

        assertFalse("non-minute departures must remain distinguishable: $first / $second", first == second)
        assertTrue(second, second.contains(localDeparture))
        assertTrue(copy.comparisonLine(answer), copy.comparisonLine(answer).contains(localDeparture))
        assertFalse("a second component must appear in trip date formatting",
            localDeparture == copy.dateTime("2026-12-13T06:01:00Z"))
        assertTrue(copy.recommendationLine(answer), copy.recommendationLine(answer).contains(localDeparture))
    }

    @Test
    fun `a partial answer whose durations read alike still says how little it covers`() {
        val line = copy.candidateLine(
            candidate("2026-12-13T06:10:00Z", complete = false, rainMM = 0.2, coveredSeconds = 600,
                totalSeconds = 600, coveragePercent = 99.96),
        )
        assertFalse("0 s of 1 s, or 10 min of 10 min, proves nothing: $line", line.contains("10 min of 10 min"))
        assertFalse(line, line.contains(shareOf(100.0)))
        assertTrue("the share alone must carry the claim: $line",
            line.contains(shareOf(99.9) + "% of the trip"))
    }

    @Test
    fun `a stretch says when and where its rain is`() {
        val line = copy.stretchLine(
            Stretch(
                fromNanos = 720_000_000_000, toNanos = 1_860_000_000_000,
                fromMetres = 6_400.0, toMetres = 14_900.0,
                state = "wet", rainMM = 0.5, peakMMPerHour = 2.0,
            ),
        )
        assertTrue(line, line.contains("wet"))
        assertTrue("when belongs to the row: $line", line.contains("12 min") && line.contains("31 min"))
        assertTrue("where belongs to the row: $line", line.contains("6.4 km") && line.contains("14.9 km"))
        assertTrue(line, line.contains("0.50 mm"))
        assertTrue(line, line.contains("2.0 mm/h"))
    }

    @Test
    fun `an unknown stretch says nothing is known there`() {
        val line = copy.stretchLine(
            Stretch(
                fromNanos = 600_000_000_000, toNanos = 1_200_000_000_000,
                fromMetres = 0.0, toMetres = 0.0, state = "unknown", rainMM = null, peakMMPerHour = null,
            ),
        )
        assertTrue(line, line.contains("no forecast"))
        assertFalse("silence is not dryness: $line", line.contains("dry"))
    }

    @Test
    fun `a stretch says which product was asked about it`() {
        val answered = copy.stretchLine(
            Stretch(
                fromNanos = 900_000_000_000, toNanos = 1_860_000_000_000,
                fromMetres = 1_000.0, toMetres = 2_732.0, state = "dry", rainMM = 0.0, peakMMPerHour = 0.0,
                product = "longer-range",
            ),
        )
        assertTrue("past the radar's horizon the model answered, and says so: $answered",
            answered.contains("longer-range model") && answered.contains("answered"))

        val silent = copy.stretchLine(
            Stretch(
                fromNanos = 900_000_000_000, toNanos = 1_860_000_000_000,
                fromMetres = 1_000.0, toMetres = 2_732.0, state = "unknown", rainMM = null, peakMMPerHour = null,
                product = "longer-range",
            ),
        )
        assertTrue("even a gap names whose silence it is: $silent",
            silent.contains("longer-range model") && silent.contains("no forecast"))
    }

    // Issue #50 criterion 4: a row answered partly by the model must not
    // read like a nowcast, and a row that could not be answered for lack of
    // a model must not read like the model was asked and refused.
    @Test
    fun `a candidate row credits its minutes to the products that spoke`() {
        val line = copy.candidateLine(
            candidate("2026-12-13T06:05:00Z", products = pair(nowcastSeconds = 655)),
        )
        assertTrue(line, line.contains("nowcast is current"))
        assertTrue("an installed model that spoke nothing of this trip is said unused: $line",
            line.contains("longer-range model was not used"))

        val beyond = copy.candidateLine(
            candidate("2026-12-13T06:05:00Z", products = pair(nowcastSeconds = 600, modelSeconds = 55)),
        )
        assertTrue("both products spoke, each named: $beyond",
            beyond.contains("nowcast is current") && beyond.contains("longer-range model is current"))

        val missing = copy.candidateLine(
            candidate("2026-12-13T06:05:00Z", products = pair(modelInstalled = false)),
        )
        assertTrue("a machine with no model says the model is absent, not unused: $missing",
            missing.contains("longer-range model is not installed"))

        val aging = copy.candidateLine(
            candidate("2026-12-13T06:05:00Z", products = pair(nowcastStale = true)),
        )
        assertTrue("a stale product speaks as itself: $aging", aging.contains("nowcast is stale"))
    }

    @Test
    fun `the only covered candidate is not called the best of many`() {
        val alone = copy.recommendationLine(comparison(covered = 1, tested = 4))
        assertTrue(alone, alone.contains("the only fully covered candidate of the 4 tested"))
        assertFalse("one candidate is not a ranking: $alone", alone.contains("best of"))

        val among = copy.recommendationLine(comparison(covered = 2, tested = 4))
        assertTrue(among, among.contains("best of the 2 fully covered candidates"))
    }

    @Test
    fun `the sentence beside the recommendation never claims a ranking that did not happen`() {
        val alone = copy.rankingScopeNote(comparison(covered = 1, tested = 4))
        assertTrue("the ineligible candidates are said to be ineligible, not beaten: $alone",
            alone.contains("no complete trip to rank"))
        assertFalse("one covered candidate is not 'best among' anything: $alone",
            alone.contains("best among"))

        val among = copy.rankingScopeNote(comparison(covered = 2, tested = 4))
        assertTrue(among, among.contains("best among the 4 departures tested"))
    }

    @Test
    fun `a recommendation resting on both forecasts says so`() {
        val mixed = copy.mixedSourceNote(pair(nowcastSeconds = 600, modelSeconds = 55))
        assertTrue("the note exists when both spoke: $mixed", mixed != null)
        assertTrue("each product is credited with the minutes it answered: $mixed",
            mixed!!.contains("nowcast answering 10 min") &&
                mixed.contains("longer-range model answering 55 s"))
        assertTrue("the coarse answers are said to stand for their whole span: $mixed",
            mixed.contains("coarser than a minute speaks for its whole span"))
        assertFalse("the note states no spacing it did not learn: $mixed",
            mixed.contains("5 min"))

        assertNull("a wholly-nowcast answer needs no such note", copy.mixedSourceNote(pair()))
        assertNull("and neither does one with no model installed",
            copy.mixedSourceNote(pair(modelInstalled = false)))
    }

    @Test
    fun `the refresh line says what each product did`() {
        val done = RefreshState.Done(
            status = "partial", kind = null, message = null, notes = emptyList(),
            products = listOf(
                RefreshOutcome("nowcast", "refreshed", null, null, emptyList()),
                RefreshOutcome("longer-range", "failed", "unavailable", null, emptyList()),
            ),
        )
        val line = copy.refreshLine(done)
        assertTrue(line, line.contains("The nowcast installed a newer forecast."))
        assertTrue("one failure stands out and does not swallow the success: $line",
            line.contains("The longer-range model failed.") &&
                line.contains("Nothing answered at the cache address."))
        assertTrue("the aggregate verdict is there too: $line", line.startsWith("The cache answered"))

        val quiet = copy.refreshLine(RefreshState.Done(
            status = "ok", kind = null, message = null, notes = emptyList(),
            products = listOf(
                RefreshOutcome("nowcast", "current", null, null, emptyList()),
                RefreshOutcome("longer-range", "absent", null, null, listOf(CacheNotice("product-not-published"))),
            ),
        ))
        assertTrue("an absence must be said as an absence: $quiet",
            quiet.contains("This cache publishes nothing of the longer-range model.") &&
                quiet.contains("This cache does not publish this forecast."))
        assertTrue("a current product says so plainly: $quiet",
            quiet.contains("The nowcast was already current"))
    }

    @Test
    fun `a window with an hourly product warns beside the spacing field`() {
        val withModel = SnapshotInfo(
            installed = true, usable = true,
            products = listOf(
                ProductInfo("nowcast", intervalSeconds = 300),
                ProductInfo("longer-range", intervalSeconds = 3600),
            ),
        )
        val note = copy.coarseAnsweredNote(withModel, 300L)
        assertTrue("the hourly limit is stated beside the 5-minute spacing: $note",
            note != null && note.contains("hourly") && note.contains("compares departures every 5 min"))

        val radarOnly = SnapshotInfo(
            installed = true, usable = true,
            products = listOf(ProductInfo("nowcast", intervalSeconds = 300)),
        )
        assertNull("a purely five-minute forecast needs no such warning", copy.coarseAnsweredNote(radarOnly, 300L))

        // The weighing named is the spacing chosen, never a product's own
        // interval: with only the model installed, five-minute spacing is
        // still five-minute spacing — answered against hourly totals.
        val modelOnly = SnapshotInfo(
            installed = true, usable = true,
            products = listOf(ProductInfo("longer-range", intervalSeconds = 3600)),
        )
        val coarse = copy.coarseAnsweredNote(modelOnly, 300L)
        assertTrue("the chosen spacing stands even with no radar: $coarse",
            coarse != null && coarse.contains("compares departures every 5 min") && !coarse.contains("compares departures every 1 h"))
    }
}

// SPDX-License-Identifier: MIT
package dev.rainvector.app

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * The sentences a comparison is read through. They are here because what a
 * traveler must not be able to misread — that an unanswered minute is not a
 * dry one, and that a partial number describes only part of a trip — is
 * decided by the wording, not by the numbers.
 */
class ComparisonTextTest {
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
    ) = Candidate(
        departure = departure,
        metrics = TripMetrics(
            estimate = estimate, complete = complete, rainMM = rainMM, wetSeconds = wetSeconds,
            peakMMPerHour = peak, coveredSeconds = if (complete) 655 else coveredSeconds, totalSeconds = totalSeconds,
            coveragePercent = coveragePercent, noEstimateReason = noEstimateReason,
        ),
        timeline = emptyList(),
        timelineTruncated = false,
    )

    @Test
    fun `a candidate row says what was measured and how much of the trip it measured`() {
        val line = candidateLine(candidate("2026-12-13T06:00:00Z"))
        assertTrue(line, line.contains("06:00"))
        assertTrue(line, line.contains("0.40 mm"))
        assertTrue(line, line.contains("2 min wet"))
        assertTrue(line, line.contains("2.5 mm/h"))
        assertTrue("full coverage has to be said, not assumed: $line", line.contains("all of the trip covered"))
    }

    /** The share as the screen's own formatter would write it, in this locale. */
    private fun shareOf(percent: Double) = String.format("%.1f", percent)

    @Test
    fun `a stale snapshot names the age and the limit it staled against`() {
        val fresh = snapshotLine("2026-12-13T06:00:00Z", 120, stale = false, staleAfterSeconds = 900)
        assertFalse(fresh, fresh.contains("stale"))
        val stale = snapshotLine("2026-12-13T04:00:00Z", 7200, stale = true, staleAfterSeconds = 900)
        assertTrue(stale, stale.contains("stale"))
        assertTrue("the limit is what makes the age mean something: $stale", stale.contains("15 min"))
        assertTrue(stale, stale.contains("120 min"))
    }

    @Test
    fun `a partial row qualifies every number on it`() {
        val line = candidateLine(candidate("2026-12-13T06:10:00Z", complete = false, rainMM = 0.2, coveragePercent = 45.8))
        assertTrue("the share, as this locale writes it: $line",
            line.contains(shareOf(45.8) + "% of the trip covered"))
        assertTrue("the durations are truncated, and are named as such: $line",
            line.contains("5 min of 10 min 55 s, whole seconds rounded down"))
        assertTrue("a partial depth must not read as a whole trip's: $line", line.contains("only"))
    }

    @Test
    fun `a partial row that almost covers the trip still says it does not`() {
        val line = candidateLine(
            candidate("2026-12-13T06:10:00Z", complete = false, rainMM = 0.2, coveredSeconds = 654,
                coveragePercent = 99.96),
        )
        assertFalse("a partial answer cannot claim a covered trip: $line",
            line.contains("all of the trip covered"))
        assertFalse("rounding a partial up to a whole trip is the one mistake: $line",
            line.contains(shareOf(100.0)))
        assertTrue("the share is floored, whatever the locale writes after it: $line",
            line.contains(shareOf(99.9)))
    }

    @Test
    fun `an uncovered row says nothing was measured rather than measuring nothing`() {
        val line = candidateLine(
            candidate(
                "2026-12-13T06:15:00Z", estimate = false, complete = false, rainMM = null,
                wetSeconds = null, peak = null, coveragePercent = 0.0,
                noEstimateReason = "the forecast gives no rate anywhere on this trip; that is not evidence of a dry ride",
            ),
        )
        assertTrue(line, line.contains("no estimate"))
        assertFalse("missing weather must not print as dry weather: $line", line.contains("0.00 mm"))
    }

    @Test
    fun `two departures half a second apart are two rows`() {
        val first = candidateLine(candidate("2026-12-13T06:00:00Z"))
        val second = candidateLine(candidate("2026-12-13T06:00:00.5Z"))
        assertTrue(first, first.contains("2026-12-13T06:00:00Z"))
        assertTrue("both endpoints of a window must stay two rows: $second",
            second.contains("2026-12-13T06:00:00.5Z"))
    }

    @Test
    fun `a partial answer whose durations read alike still says how little it covers`() {
        val line = candidateLine(
            candidate("2026-12-13T06:10:00Z", complete = false, rainMM = 0.2, coveredSeconds = 600,
                totalSeconds = 600, coveragePercent = 99.96),
        )
        assertFalse("0 s of 1 s, or 10 min of 10 min, proves nothing: $line", line.contains("min of"))
        assertFalse(line, line.contains(shareOf(100.0)))
        assertTrue("the share alone must carry the claim: $line",
            line.contains(shareOf(99.9) + "% of the trip"))
    }

    @Test
    fun `a stretch says when and where its rain is`() {
        val line = stretchLine(
            Stretch(
                fromNanos = 720_000_000_000, toNanos = 1_860_000_000_000,
                fromMetres = 6_400.0, toMetres = 14_900.0,
                state = "wet", rainMM = 0.5, peakMMPerHour = 2.0,
            ),
        )
        assertTrue(line, line.contains("wet"))
        assertTrue("when belongs to the row: $line", line.contains("from 12 min") && line.contains("to 31 min"))
        assertTrue("where belongs to the row: $line", line.contains("6.4 km") && line.contains("14.9 km"))
        assertTrue(line, line.contains("0.50 mm"))
        assertTrue(line, line.contains("2.0 mm/h"))
    }

    @Test
    fun `an unknown stretch says nothing is known there`() {
        val line = stretchLine(
            Stretch(
                fromNanos = 600_000_000_000, toNanos = 1_200_000_000_000,
                fromMetres = 0.0, toMetres = 0.0, state = "unknown", rainMM = null, peakMMPerHour = null,
            ),
        )
        assertTrue(line, line.contains("no forecast"))
        assertFalse("silence is not dryness: $line", line.contains("dry"))
    }
}

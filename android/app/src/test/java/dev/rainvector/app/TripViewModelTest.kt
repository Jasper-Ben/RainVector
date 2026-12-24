// SPDX-License-Identifier: MIT
package dev.rainvector.app

import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.test.runCurrent
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.test.StandardTestDispatcher
import org.junit.Assert.*
import org.junit.Test

@OptIn(ExperimentalCoroutinesApi::class)
class TripViewModelTest {
    class Fake : RainvectorBackend {
        val calls = mutableListOf<String>()
        var inspect = """{"segments":[{"index":1,"summary":"2 points, recorded 11m0s","speedUsable":true,"recordedUsable":true},
            {"index":2,"summary":"2 points, no timestamps","speedUsable":true,"recordedUsable":false}]}"""
        var timed = """{"travel":"speed","speedKMH":15,"durationNanos":655000000000,
            "points":[{"lat":52.1,"lon":5.18,"elapsedNanos":0},{"lat":52.1,"lon":5.22,"elapsedNanos":655000000000}]}"""
        var evaluate = """{"installed":true,"estimate":true,"complete":true,"rainMM":0.25,"wetSeconds":60,
            "peakMMPerHour":1.5,"coveredSeconds":655,"totalSeconds":655,"coveragePercent":100.0,
            "departure":"2026-12-13T06:00:00Z","travel":"speed","reference":"2026-12-13T06:00:00Z","ageSeconds":0,
            "stale":false,"validFrom":"2026-12-13T06:00:00Z","validTo":"2026-12-13T08:00:00Z",
            "measuredFrom":"2026-12-13T05:55:00Z","measuredTo":"2026-12-13T06:00:00Z","provenance":["forecast: KNMI"]}"""
        var status = """{"installed":false}"""
        var refresh = """{"status":"refreshed"}"""

        override fun inspectGPX(gpx: ByteArray): String { calls += "inspect"; return inspect }
        override fun buildTimedRoute(gpx: ByteArray, segment: Long, speedKMH: Double, recorded: Boolean): String {
            calls += "timed(segment=$segment,speed=$speedKMH,recorded=$recorded)"; return timed
        }
        override fun evaluateTrip(request: String): String { calls += "evaluate($request)"; return evaluate }
        override fun snapshotStatus(request: String): String { calls += "status"; return status }
        override fun refreshFromCache(request: String): String { calls += "refresh($request)"; return refresh }
    }

    class Gate(override var hostedConfirmed: Boolean = false) : ConfirmationGate

    private fun viewModel(fake: Fake, gate: Gate, body: suspend kotlinx.coroutines.test.TestScope.(TripViewModel, Fake) -> Unit) {
        val dispatcher = StandardTestDispatcher()
        runTest(dispatcher) {
            val model = TripViewModel(fake, gate, "/data/weather", backgroundScope, dispatcher)
            runCurrent()
            body(model, fake)
        }
    }

    @Test
    fun `refresh before confirmation contacts nothing`() {
        val fake = Fake()
        viewModel(fake, Gate(hostedConfirmed = false)) { model, _ ->
            model.refresh()
            runCurrent()
            assertTrue("a refresh before confirming must not reach the backend", fake.calls.none { it.startsWith("refresh") })
            assertNotNull(model.state.value.error)
        }
    }

    @Test
    fun `import timing and evaluation name no cache at all`() {
        val fake = Fake()
        viewModel(fake, Gate(hostedConfirmed = false)) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            assertEquals(listOf(2L, 1L).sorted(), model.state.value.segments?.map { it.index }?.sorted())
            model.selectSegment(2)
            model.setSpeed(20.0)
            model.evaluate()
            runCurrent()
            val evaluated = fake.calls.filter { it.startsWith("evaluate") }
            assertEquals(1, evaluated.size)
            assertFalse("the evaluate request must not name a cache", evaluated[0].contains("base"))
            assertFalse("route actions must never call refresh", fake.calls.any { it.startsWith("refresh") })
            assertTrue("the chosen speed must reach the timing call",
                fake.calls.any { it.startsWith("timed") && it.contains("segment=2") && it.contains("speed=20.0") })
        }
    }

    @Test
    fun `recorded timings are asked for explicitly`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.setUseRecorded(true)
            model.evaluate()
            runCurrent()
            assertTrue(fake.calls.any { it.contains("recorded=true") })
        }
    }

    @Test
    fun `an evaluation for superseded inputs never publishes`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.evaluate()
            // The traveler changes the choice while the call is in flight;
            // gomobile cannot cancel, so the old answer must be discarded.
            model.selectSegment(2)
            runCurrent()
            assertNull("a result for the segment that was unselected must not appear", model.state.value.result)
            assertTrue(fake.calls.any { it.startsWith("evaluate") })
        }
    }

    @Test
    fun `picks finish in order no matter when their bytes arrive`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            val first = model.importStarted()
            val second = model.importStarted()
            // The first pick's bytes are the late ones; only the second
            // pick may publish, and the first pick's failure too may not.
            model.imported("a".toByteArray(), first)
            model.imported("b".toByteArray(), second)
            runCurrent()
            assertNotNull(model.state.value.segments)
            model.importFailed("the first file could not be read", first)
            runCurrent()
            assertNull("a superseded pick cannot publish an error either", model.state.value.error)
        }
    }

    @Test
    fun `a confirmed refresh says what arrived or why it failed`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.confirmHosted()
            fake.refresh = """{"status":"failed","kind":"unavailable","message":"x","notes":["keeping y"]}"""
            model.refresh()
            runCurrent()
            val done = model.state.value.refresh as RefreshState.Done
            assertEquals("failed", done.status)
            assertTrue(refreshLine(done).contains("nothing answered"))
            assertTrue(fake.calls.any { it.startsWith("refresh") && it.contains("https://cache.rainvector.org") })
        }
    }

    @Test
    fun `no estimate and no installed forecast are different absences`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            fake.evaluate = """{"installed":true,"estimate":false,"complete":false,"coveredSeconds":0,
                "totalSeconds":655,"coveragePercent":0.0,"departure":"2026-12-13T09:00:00Z","ageSeconds":0,
                "stale":false,"noEstimateReason":"the forecast gives no rate anywhere on this trip; that is not evidence of a dry ride"}"""
            model.evaluate()
            runCurrent()
            val result = model.state.value.result!!
            assertFalse(result.estimate)
            assertNull(result.rainMM)
            assertTrue(result.noEstimateReason!!.contains("dry"))

            fake.evaluate = """{"installed":false}"""
            model.evaluate()
            runCurrent()
            assertNull(model.state.value.result)
            assertTrue(model.state.value.error!!.contains("Refresh"))
        }
    }
}

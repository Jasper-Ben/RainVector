// SPDX-License-Identifier: MIT
package dev.rainvector.app

import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.test.runCurrent
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.test.StandardTestDispatcher
import org.json.JSONArray
import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Test
import java.time.Clock
import java.time.Instant
import java.time.LocalDateTime
import java.time.ZoneId
import java.util.TimeZone

    // One comparison as the binding states it: two wholly covered
// candidates, one whose trip outlived the forecast, one the forecast
// never spoke for, and the second of the covered pair as the winner —
// so a test can tell a row apart from its neighbour by the numbers a
// traveler would decide on, not by position.
private val comparisonAnswer = """
    {"installed":true,"earliest":"2026-12-13T06:00:00Z","latest":"2026-12-13T06:20:00Z",
     "spacingSeconds":300,"travelSeconds":655,"travel":"speed","covered":2,
     "reference":"2026-12-13T06:00:00Z","ageSeconds":0,"stale":false,
     "products":[
        {"product":"nowcast","installed":true,"usable":true,
         "reference":"2026-12-13T06:00:00Z","ageSeconds":0,"staleAfterSeconds":900,"stale":false,
         "validFrom":"2026-12-13T06:00:00Z","validTo":"2026-12-13T08:00:00Z",
         "measuredFrom":"2026-12-13T05:55:00Z","measuredTo":"2026-12-13T06:00:00Z",
         "intervalSeconds":300,"cellSize":[1,1],"cellUnits":"KM,KM",
         "digest":"aaaa","base":"https://cache.example/","provenance":["forecast: KNMI"]},
        {"product":"longer-range","installed":false}],
     "provenance":["forecast: KNMI"],
     "candidates":[
        {"departure":"2026-12-13T06:00:00Z","estimate":true,"complete":true,"rainMM":0.4,
         "wetSeconds":120,"peakMMPerHour":2.5,"coveredSeconds":655,"totalSeconds":655,"coveragePercent":100.0,
         "products":[{"product":"nowcast","installed":true,"usable":true,"stale":false,"ageSeconds":0,
                      "coveredSeconds":655},{"product":"longer-range","installed":false}]},
        {"departure":"2026-12-13T06:05:00Z","estimate":true,"complete":true,"rainMM":0.1,
         "wetSeconds":60,"peakMMPerHour":1.0,"coveredSeconds":655,"totalSeconds":655,"coveragePercent":100.0,
         "products":[{"product":"nowcast","installed":true,"usable":true,"stale":false,"ageSeconds":0,
                      "coveredSeconds":655},{"product":"longer-range","installed":false}]},
        {"departure":"2026-12-13T06:10:00Z","estimate":true,"complete":false,"rainMM":0.2,
         "wetSeconds":30,"peakMMPerHour":0.8,"coveredSeconds":300,"totalSeconds":655,"coveragePercent":45.8,
         "products":[{"product":"nowcast","installed":true,"usable":true,"stale":false,"ageSeconds":0,
                      "coveredSeconds":300},{"product":"longer-range","installed":false}]},
        {"departure":"2026-12-13T06:15:00Z","estimate":false,"complete":false,
         "coveredSeconds":0,"totalSeconds":655,"coveragePercent":0.0,
         "noEstimateReason":"no-trip-coverage",
         "products":[{"product":"nowcast","installed":true,"usable":true,"stale":false,"ageSeconds":0,
                      "coveredSeconds":0},{"product":"longer-range","installed":false}]}],
     "recommendation":{"departure":"2026-12-13T06:05:00Z","estimate":true,"complete":true,"rainMM":0.1,
         "wetSeconds":60,"peakMMPerHour":1.0,"coveredSeconds":655,"totalSeconds":655,"coveragePercent":100.0,
         "products":[{"product":"nowcast","installed":true,"usable":true,"stale":false,"ageSeconds":0,
                      "coveredSeconds":655},{"product":"longer-range","installed":false}],
         "timeline":[
            {"fromNanos":0,"toNanos":600000000000,"fromMetres":0.0,"toMetres":2500.0,
             "state":"dry","rainMM":0.0,"peakMMPerHour":0.0,"product":"nowcast"},
            {"fromNanos":600000000000,"toNanos":655000000000,"fromMetres":2500.0,"toMetres":2732.0,
             "state":"wet","rainMM":0.1,"peakMMPerHour":1.0,"product":"nowcast"}]}}
""".trimIndent()

@OptIn(ExperimentalCoroutinesApi::class)
class TripViewModelTest {
    class Fake : RainvectorBackend {
        val calls = mutableListOf<String>()
        var inspect = """{"segments":[{"index":1,"summary":"2 points, recorded 11m0s","speedUsable":true,"recordedUsable":true,
             "description":{"points":2,"metres":2732.0,"timing":"recorded","timed":2,"unreadable":0,"durationNanos":660000000000,"speedUsable":true,"recordedUsable":true}},
            {"index":2,"summary":"2 points, no timestamps","speedUsable":true,"recordedUsable":false,
             "description":{"points":2,"metres":2732.0,"timing":"none","timed":0,"unreadable":0,"durationNanos":0,"speedUsable":true,"recordedUsable":false}}]}"""
        var timed = """{"travel":"speed","speedKMH":15,"durationNanos":655000000000,
            "points":[{"lat":52.1,"lon":5.18,"elapsedNanos":0},{"lat":52.1,"lon":5.22,"elapsedNanos":655000000000}]}"""
        var evaluate = """{"installed":true,"estimate":true,"complete":true,"rainMM":0.25,"wetSeconds":60,
            "peakMMPerHour":1.5,"coveredSeconds":655,"totalSeconds":655,"coveragePercent":100.0,
            "departure":"2026-12-13T06:00:00Z","travel":"speed","reference":"2026-12-13T06:00:00Z","ageSeconds":0,
            "stale":false,
            "products":[{"product":"nowcast","installed":true,"usable":true,
                "reference":"2026-12-13T06:00:00Z","ageSeconds":0,"staleAfterSeconds":900,"stale":false,
                "validFrom":"2026-12-13T06:00:00Z","validTo":"2026-12-13T08:00:00Z",
                "measuredFrom":"2026-12-13T05:55:00Z","measuredTo":"2026-12-13T06:00:00Z",
                "intervalSeconds":300,"coveredSeconds":655,"provenance":["forecast: KNMI"]},
                {"product":"longer-range","installed":false}],
            "provenance":["forecast: KNMI"]}"""
        var status = """{"installed":false}"""
        var refresh = """{"status":"ok","products":[{"product":"nowcast","status":"current"},
            {"product":"longer-range","status":"absent"}]}"""
        // The address-validation and connection-test answers, swapped per
        // test; the fake validates nothing itself, because the rule under
        // test is what the ViewModel does with the answer (issue #17).
        var validate = """{"ok":true,"canonical":"https://private.example/rainvector/"}"""
        var test = """{"status":"ok","base":"https://private.example/rainvector/","protocol":"1.0",
            "forecasts":[{"provider":"knmi","region":"nl","schemaVersion":1}]}"""
        var compare = comparisonAnswer
        // Makes a comparison call fail the way one does when the cache it was
        // reading was replaced underneath it.
        var failCompare = false
        var failRefresh = false
        var failStatus = false
        var failList = false
        var failOpen = false
        // The store's shelf, one record, and an opening whose bytes are the
        // bytes an import would have carried ("gpx", base64'd). The hooks
        // fire while a call is on its way, which is how the shelf races the
        // screen: the store changes after the read, before the publication.
        var afterRefresh: ((String) -> Unit)? = null
        var onList: (() -> Unit)? = null
        var onSave: (() -> Unit)? = null
        var onDelete: (() -> Unit)? = null
        var onTest: (() -> Unit)? = null
        var savedList = """{"routes":[]}"""
        var savedRecord = """{"id":"0123456789abcdef","name":"Commute","savedAt":"2026-12-24T00:00:00Z",
            "segment":2,"travel":"recorded","summary":"2 points, recorded 11m0s"}"""
        var openResult = """{"id":"0123456789abcdef","name":"Commute","savedAt":"2026-12-24T00:00:00Z",
            "segment":2,"travel":"recorded","summary":"2 points, recorded 11m0s","gpxBase64":"Z3B4"}"""

        override fun inspectGPX(gpx: ByteArray): String { calls += "inspect"; return inspect }
        override fun buildTimedRoute(gpx: ByteArray, segment: Long, speedKMH: Double, recorded: Boolean): String {
            calls += "timed(segment=$segment,speed=$speedKMH,recorded=$recorded)"; return timed }
        override fun evaluateTrip(request: String): String { calls += "evaluate($request)"; return evaluate }
        override fun compareDepartures(request: String): String {
            calls += "compare($request)"
            if (failCompare) throw IllegalStateException("the cache was replaced while the answer was on its way")
            return compare
        }
        override fun snapshotStatus(request: String): String {
            calls += "status($request)"
            if (failStatus) throw IllegalStateException("read failed")
            // The binding's real status call fails loudly on fields it
            // never learned; the fake refuses them too, so a test cannot
            // bless a request the binding would reject (issue #50).
            val keys = JSONObject(request).keys().asSequence().toSet()
            if (!keys.all { it in setOf("dir", "base", "now") }) {
                throw IllegalArgumentException("a status request names a directory and a source only: $keys")
            }
            return status
        }
        override fun refreshFromCache(request: String): String {
            calls += "refresh($request)"
            if (failRefresh) throw IllegalStateException("connection failed")
            val answer = refresh
            // Fires after this call has returned but before the ViewModel
            // decides whether another request may still be made: the screen
            // races the refresh, which is how a switch between the two
            // product calls is staged (issue #50 criterion 1).
            afterRefresh?.invoke(request)
            return answer
        }
        override fun testCache(request: String): String { calls += "test($request)"; onTest?.invoke(); return test }
        override fun validateCacheAddress(request: String): String {
            calls += "validate($request)"; return validate
        }
        override fun savedRouteNameProblem(name: String): String {
            val trimmed = name.trim { it.isWhitespace() || it == '\u0085' }
            return when {
                trimmed.isEmpty() -> "empty"
                trimmed.toByteArray(Charsets.UTF_8).size > 200 -> "too-long"
                else -> ""
            }
        }
        override fun saveRoute(request: String): String {
            calls += "save($request)"; onSave?.invoke()
            // The fake is a store, not a script: the record it answers
            // with says what the save asked to keep — including no clock —
            // and a delete takes the row off, so a listing that reads
            // "after" an action says what really holds then.
            val asked = JSONObject(request)
            val reply = JSONObject()
                .put("id", "0123456789abcdef")
                .put("name", asked.getString("name"))
                .put("savedAt", "2026-12-24T00:00:00Z")
                .put("segment", asked.getLong("segment"))
                .put("summary", "2 points, 2.73 km")
            if (asked.has("speedKMH")) reply.put("travel", "speed").put("speedKMH", asked.get("speedKMH"))
            if (asked.optBoolean("recorded")) reply.put("travel", "recorded")
            savedRecord = reply.toString()
            editListed { next, kept -> next.put(JSONObject(savedRecord)); kept.forEach { if (it.getString("id") != "0123456789abcdef") next.put(it) } }
            return savedRecord
        }
        override fun listSavedRoutes(request: String): String {
            calls += "listSaved"
            if (failList) throw IllegalStateException("listing failed")
            // What the store held when the read began — the hook that
            // races the read must not silently improve the answer it
            // carries back.
            val read = savedList
            onList?.invoke()
            return read
        }
        override fun openSavedRoute(request: String): String {
            calls += "openSaved($request)"
            if (failOpen) throw IllegalStateException("opening failed")
            return openResult
        }
        override fun deleteSavedRoute(request: String): String {
            calls += "deleteSaved($request)"
            onDelete?.invoke()
            val id = JSONObject(request).getString("id")
            var removed = ""
            editListed { next, kept ->
                kept.forEach { row ->
                    if (row.getString("id") != id) next.put(row) else removed = row.getString("name")
                }
            }
            return JSONObject().put("id", id).put("name", removed).toString()
        }

        private fun editListed(edit: (JSONArray, List<JSONObject>) -> Unit) {
            val held = (0 until JSONObject(savedList).getJSONArray("routes").length())
                .map { JSONObject(savedList).getJSONArray("routes").getJSONObject(it) }
            val next = JSONArray()
            edit(next, held)
            savedList = JSONObject().put("routes", next).toString()
        }
    }

    class Gate(
        override var hostedConfirmed: Boolean = false,
        override var sourceKind: String = SettingsStore.KIND_HOSTED,
        override var cacheBase: String = "",
        override var appearance: String = SettingsStore.APPEARANCE_SYSTEM,
    ) : ConfirmationGate, SourceChoice

    /** The Keystore vault as a map, with the lookups recorded: which
     *  address a credential was fetched for is a fact a test can see
     *  (issue #17 criterion 2). */
    class Secrets : CredentialStore {
        val saved = mutableMapOf<String, Credential>()
        val calls = mutableListOf<String>()
        var failSave = false
        var failClear = false
        var failRead = false
        var onCredential: (() -> Unit)? = null
        override fun credential(base: String): Credential? {
            calls += "credential($base)"
            if (failRead) throw IllegalStateException("read failed")
            val result = saved[base]
            onCredential?.invoke()
            return result
        }
        override fun has(base: String): Boolean {
            if (failRead) throw IllegalStateException("read failed")
            return saved.containsKey(base)
        }
        override fun save(base: String, credential: Credential) {
            calls += "save-credential($base)"
            if (failSave) throw IllegalStateException("write failed")
            saved[base] = credential
        }
        override fun clear(base: String) {
            calls += "clear-credential($base)"
            if (failClear) throw IllegalStateException("delete failed")
            saved.remove(base)
        }
    }

    private fun viewModel(
        fake: Fake,
        gate: Gate,
        secrets: Secrets = Secrets(),
        clock: Clock = Clock.systemDefaultZone(),
        zone: ZoneId? = ZoneId.systemDefault(),
        body: suspend kotlinx.coroutines.test.TestScope.(TripViewModel, Fake) -> Unit,
    ) {
        val dispatcher = StandardTestDispatcher()
        runTest(dispatcher) {
            val model = TripViewModel(
                fake, gate, secrets, "/data/weather", "/data/routes", backgroundScope, dispatcher, clock, zone,
            )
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
    fun `a stored source kind this build retired asks for a choice and dials nothing`() {
        val fake = Fake()
        // "direct" is the value an older release stored for provider access
        // with a personal key, which this build removed outright (issue #52).
        // It is not a source here, and a hosted confirmation left over from
        // before it was chosen is not consent to use the hosted cache now.
        viewModel(fake, Gate(hostedConfirmed = true, sourceKind = "direct")) { model, _ ->
            assertFalse("a retired kind read as a chosen source", model.state.value.confirmed)
            model.refresh()
            runCurrent()
            assertTrue("a retired kind dialled the hosted cache", fake.calls.none { it.startsWith("refresh") })
            assertNotNull(model.state.value.error)
        }
    }

    @Test
    fun `import timing and evaluation contact no network but name their source`() {
        val fake = Fake()
        viewModel(fake, Gate(hostedConfirmed = false)) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            assertEquals(listOf(2L, 1L).sorted(), model.state.value.segments?.map { it.index }?.sorted())
            model.selectSegment(2)
            model.setSpeedText("20")
            model.evaluate()
            runCurrent()
            val evaluated = fake.calls.filter { it.startsWith("evaluate") }
            assertEquals(1, evaluated.size)
            // An evaluation reads the selected source's record — a name it
            // can read offline, never an address it may dial (#17 #3).
            assertTrue("the evaluate request names the selected source", evaluated[0].contains("base"))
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
    fun `a route shared in replaces the loaded one, names its file and dials nothing`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            // The share sheet's bytes arrive while the picked route stands
            // on the screen: the arrival replaces it whole, through the
            // same inspect call a pick gets and nothing else (issue #45
            // criteria 2, 4 and 5).
            val arrival = model.importStarted()
            model.imported("shared".toByteArray(), arrival, RouteOrigin("commute to work.gpx", RouteArrival.Shared))
            runCurrent()
            assertArrayEquals("the shared route's bytes must stand", "shared".toByteArray(), model.state.value.gpxBytes)
            assertEquals("commute to work.gpx", model.state.value.routeOrigin?.name)
            assertEquals(RouteArrival.Shared, model.state.value.routeOrigin?.via)
            // The standing refusal to choose a segment for the traveler
            // applies to an arrival exactly as to a pick: two segments,
            // none chosen (issue #45 criterion 6).
            assertEquals(0L, model.state.value.selectedSegment)
            assertEquals(listOf(2L, 1L).sorted(), model.state.value.segments?.map { it.index }?.sorted())
            assertTrue("an arrival reads the file through the binding", fake.calls.any { it == "inspect" })
            assertTrue(
                "receiving a route must never reach the network",
                fake.calls.none { it.startsWith("refresh") || it.startsWith("test") },
            )
        }
    }

    @Test
    fun `a route opened from a file states the door it came through`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            val arrival = model.importStarted()
            model.imported("gpx".toByteArray(), arrival, RouteOrigin("weekend loop.gpx", RouteArrival.Opened))
            runCurrent()
            assertEquals("weekend loop.gpx", model.state.value.routeOrigin?.name)
            assertEquals(RouteArrival.Opened, model.state.value.routeOrigin?.via)
            assertTrue(fake.calls.any { it == "inspect" })
            assertTrue(
                "opening a route file must never reach the network",
                fake.calls.none { it.startsWith("refresh") || it.startsWith("test") },
            )
        }
    }

    @Test
    fun `a share of several files is refused in words and changes nothing else`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.importTooMany()
            runCurrent()
            assertEquals(R.string.err_import_many, model.state.value.error?.key)
            assertEquals(ErrorAt.Route, model.state.value.error?.at)
            assertNotNull("the loaded route stands", model.state.value.segments)
            assertArrayEquals("its bytes stand", "gpx".toByteArray(), model.state.value.gpxBytes)
            assertTrue(
                "a refused share asked nothing of the network",
                fake.calls.none { it.startsWith("refresh") || it.startsWith("test") },
            )
        }
    }

    @Test
    fun `a route that arrives states no name until its bytes answer`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            // An arrival's name waits on the same generation as its bytes:
            // while the read is on its way the card still shows the route
            // it was answering for, not the arriving file's name.
            val arrival = model.importStarted()
            assertNull(model.state.value.routeOrigin)
            val later = model.importStarted()
            model.imported("gpx".toByteArray(), later, RouteOrigin("newer.gpx", RouteArrival.Shared))
            runCurrent()
            model.imported("gpx".toByteArray(), arrival, RouteOrigin("stale.gpx", RouteArrival.Opened))
            runCurrent()
            assertEquals(
                "the superseded arrival must not rename the card",
                "newer.gpx", model.state.value.routeOrigin?.name,
            )
            assertEquals(RouteArrival.Shared, model.state.value.routeOrigin?.via)
        }
    }

    @Test
    fun `an unexpected refresh failure stops working and can be retried`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.confirmHosted()
            runCurrent()
            fake.failRefresh = true
            model.refresh()
            runCurrent()
            assertEquals(RefreshState.Idle, model.state.value.refresh)
            assertEquals(ErrorAt.Weather, model.state.value.error?.at)
            fake.failRefresh = false
            model.refresh()
            runCurrent()
            assertTrue(model.state.value.refresh is RefreshState.Done)
        }
    }

    @Test
    fun `a confirmed refresh says what arrived or why it failed`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.confirmHosted()
            fake.refresh = """{"status":"failed","products":[
                {"product":"nowcast","status":"failed","kind":"unavailable","message":"x","notes":["keeping y"]},
                {"product":"longer-range","status":"failed","kind":"unavailable","message":"x"}]}"""
            model.refresh()
            runCurrent()
            val done = model.state.value.refresh as RefreshState.Done
            assertEquals("failed", done.status)
            assertEquals("unavailable", done.products[0].kind)
            assertTrue(fake.calls.any { it.startsWith("refresh") && it.contains("https://cache.rainvector.fancydomain.eu") })
        }
    }

    // Issue #50 criterion 2: one refresh answers for two products, and the
    // answer says what each of them did — a cache that delivers only the
    // radar is not a failed refresh, and its absence must be stated where a
    // traveler will read it.
    @Test
    fun `a refresh states what each product did`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.confirmHosted()
            fake.refresh = """{"status":"ok","products":[
                {"product":"nowcast","status":"refreshed"},
                {"product":"longer-range","status":"absent","notes":["the cache publishes no longer-range"]}]}"""
            model.refresh()
            runCurrent()
            val done = model.state.value.refresh as RefreshState.Done
            assertEquals("ok", done.status)
            assertEquals(listOf("nowcast", "longer-range"), done.products.map { it.product })
            assertEquals("refreshed", done.products[0].status)
            assertEquals("absent", done.products[1].status)
            // The sentence itself — the absence said as an absence — is
            // the refresh line's test in ComparisonTextTest, where the
            // wording lives in resources; the state's own account is what
            // is under test here.
        }
    }

    @Test
    fun `a refresh that brings only the nowcast still retires the comparison`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.compare()
            runCurrent()
            assertNotNull(model.state.value.comparison)
            model.confirmHosted()
            // The model was absent and stays absent; the radar got newer.
            fake.refresh = """{"status":"ok","products":[
                {"product":"nowcast","status":"refreshed"},
                {"product":"longer-range","status":"absent"}]}"""
            model.refresh()
            runCurrent()
            assertNull("a window compared against the older radar cannot answer rows from the newer one",
                model.state.value.comparison)
        }
    }

    // Issue #50 criterion 1: a gomobile call already under way cannot be
    // recalled, but the request after it can still be refused — which is why
    // the refresh asks one product at a time and re-reads the guard in
    // between.
    @Test
    fun `a source switch between the two product calls stops the second request`() {
        val (gate, secrets) = privateGate("rain-gates")
        val fake = Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            fake.afterRefresh = { model.confirmHosted() }
            model.refresh()
            runCurrent()
            val asked = fake.calls.filter { it.startsWith("refresh(") }
            assertEquals("the second product was never asked of the abandoned source", 1, asked.size)
            assertTrue("the abandoned call named the private address", asked[0].contains(privateCanonical))
            assertTrue("the stopped request was the one after the first product's answer",
                asked[0].contains("\"product\":\"nowcast\""))
            assertFalse("the hosted address answered no part of a refresh made against the private cache",
                asked.any { it.contains(SettingsStore.HOSTED_BASE) })
        }
    }

    @Test
    fun `a refresh that quietly completes the installed set retires the comparison`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            // Confirmed first: confirming re-reads the status, and that read
            // must happen while the shelf still shows the before state.
            model.confirmHosted()
            fake.status = """{"installed":true,"products":[
                {"product":"nowcast","installed":true,"usable":true,"digest":"aaa"},
                {"product":"longer-range","installed":false}]}"""
            model.refreshStatus()
            runCurrent()
            withWindow(model)
            model.compare()
            runCurrent()
            assertNotNull(model.state.value.comparison)
            // The bytes were already here, installed once from elsewhere, and
            // this cache calls them "current": nothing was refreshed, yet
            // the model that answered nothing now answers — and a window
            // ranked without it speaks about weather that no longer stands
            // (issue #50 criterion 5). The shelf appears in its new shape
            // mid-action, which is the shape of a real install.
            fake.refresh = """{"status":"ok","products":[
                {"product":"nowcast","status":"current"},
                {"product":"longer-range","status":"current"}]}"""
            fake.afterRefresh = {
                fake.status = """{"installed":true,"products":[
                    {"product":"nowcast","installed":true,"usable":true,"digest":"aaa"},
                    {"product":"longer-range","installed":true,"usable":true,"digest":"bbb"}]}"""
            }
            val before = model.state.value.snapshotGeneration
            model.refresh()
            runCurrent()
            assertNull("the window was ranked without the model that now answers",
                model.state.value.comparison)
            assertTrue("the weather counts as changed, so a comparison in flight cannot publish onto it",
                model.state.value.snapshotGeneration > before)
        }
    }

    @Test
    fun `a refresh retires quietly-changed weather even on a panel that never read its status`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            // Nothing has loaded the weather panel: the state knows no
            // snapshot at all. The comparison is made straight from disk,
            // so the baseline cannot be left unknown (issue #50 criterion 5).
            fake.status = """{"installed":false,"products":[
                {"product":"nowcast","installed":false},
                {"product":"longer-range","installed":false}]}"""
            withWindow(model)
            model.compare()
            runCurrent()
            assertNotNull(model.state.value.comparison)
            fake.refresh = """{"status":"ok","products":[
                {"product":"nowcast","status":"current"},
                {"product":"longer-range","status":"current"}]}"""
            fake.afterRefresh = {
                fake.status = """{"installed":true,"products":[
                    {"product":"nowcast","installed":true,"usable":true,"digest":"aaa"},
                    {"product":"longer-range","installed":true,"usable":true,"digest":"bbb"}]}"""
            }
            model.confirmHosted()
            runCurrent()
            model.refresh()
            runCurrent()
            assertNull("the panel's silence cannot be a reason to keep a stale ranking",
                model.state.value.comparison)
        }
    }

    @Test
    fun `inspecting a candidate answers at the comparison's own instant`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.compare()
            runCurrent()
            val comparison = model.state.value.comparison!!
            assertNotNull("the comparison states the instant it answered at", comparison.answerTime)
            val listed = fake.calls.last { it.startsWith("compare(") }
            assertTrue("the ranking was asked at the instant the comparison stands for",
                listed.contains("\"now\":\"${comparison.answerTime}\""))
            model.inspectCandidate(comparison.candidates.first().departure, comparison.stamp)
            runCurrent()
            val asked = fake.calls.last { it.startsWith("evaluate(") }
            assertTrue("the row is answered at the comparison's answer time, not at tapping time",
                asked.contains("\"now\":\"${comparison.answerTime}\""))
        }
    }

    @Test
    fun `the weather status lists each product with its own verdict`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            fake.status = """{"installed":true,"products":[
                {"product":"nowcast","installed":true,"usable":true,"reference":"2026-12-13T06:00:00Z",
                 "ageSeconds":60,"staleAfterSeconds":900,"stale":false,"intervalSeconds":300,
                 "validFrom":"2026-12-13T06:00:00Z","validTo":"2026-12-13T08:00:00Z"},
                {"product":"longer-range","installed":true,"usable":false,
                 "failure":"the file could not be read"}]}"""
            model.refreshStatus()
            runCurrent()
            val snapshot = model.state.value.snapshot!!
            assertTrue(snapshot.installed)
            assertFalse("an unreadable product makes the machine's forecast partly broken", snapshot.usable)
            assertEquals(2, snapshot.products.size)
            val nowcast = snapshot.products[0]
            assertEquals("nowcast", nowcast.product)
            assertEquals(900L, nowcast.staleAfterSeconds)
            assertEquals(300L, nowcast.intervalSeconds)
            val held = snapshot.products[1]
            assertEquals("longer-range", held.product)
            assertFalse(held.usable)
            assertTrue(held.failure!!.contains("could not be read"))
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
                "stale":false,"noEstimateReason":"no-trip-coverage"}"""
            model.evaluate()
            runCurrent()
            val result = model.state.value.result!!
            assertFalse(result.metrics.estimate)
            assertNull(result.metrics.rainMM)
            assertEquals("no-trip-coverage", result.metrics.noEstimateReason)

            fake.evaluate = """{"installed":false}"""
            model.evaluate()
            runCurrent()
            assertNull(model.state.value.result)
            assertEquals(R.string.err_no_forecast, model.state.value.error?.key)
        }
    }

    private fun picked(timestamp: String): DepartureTime.Picked =
        DepartureTime.Picked(Instant.parse(timestamp).atZone(ZoneId.systemDefault()).toLocalDateTime())

    /** Import, choose the segment and name a window, in that order. */
    private suspend fun kotlinx.coroutines.test.TestScope.withWindow(model: TripViewModel) {
        model.imported("gpx".toByteArray(), model.importStarted())
        runCurrent()
        model.selectSegment(1)
        model.setEarliest(picked("2032-12-13T06:00:00Z"))
        model.setLatest(picked("2032-12-13T06:20:00Z"))
    }

    @Test
    fun `picker selection reaches binding as an independently known instant`() {
        val fake = Fake()
        val zone = ZoneId.of("UTC")
        val clock = Clock.fixed(Instant.parse("2026-12-13T06:00:00Z"), zone)
        viewModel(fake, Gate(), clock = clock, zone = zone) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.setDeparture(DepartureTime.Picked(LocalDateTime.of(2026, 12, 13, 6, 1)))
            model.evaluate()
            runCurrent()

            val request = JSONObject(fake.calls.last { it.startsWith("evaluate(") }
                .removePrefix("evaluate(").removeSuffix(")"))
            assertEquals("2026-12-13T06:01:00Z", request.getString("departure"))
            assertEquals("2026-12-13T06:00:00Z", request.getString("now"))
        }
    }

    @Test
    fun `a passed picked time reaches the binding as tomorrow at the same answer time`() {
        val fake = Fake()
        val zone = ZoneId.of("UTC")
        val clock = Clock.fixed(Instant.parse("2032-12-13T06:00:01Z"), zone)
        viewModel(fake, Gate(), clock = clock, zone = zone) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.setDeparture(DepartureTime.Picked(LocalDateTime.of(2032, 12, 13, 6, 0)))
            model.evaluate()
            runCurrent()

            val request = JSONObject(fake.calls.last { it.startsWith("evaluate(") }
                .removePrefix("evaluate(").removeSuffix(")"))
            assertEquals("2032-12-14T06:00:00Z", request.getString("departure"))
            assertEquals("2032-12-13T06:00:01Z", request.getString("now"))
        }
    }

    @Test
    fun `a repeated wall time in the second overlap hour picks its future occurrence`() {
        val fake = Fake()
        val zone = ZoneId.of("Europe/Amsterdam")
        val clock = Clock.fixed(Instant.parse("2026-10-25T01:10:00Z"), zone)
        viewModel(fake, Gate(), clock = clock, zone = zone) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.setDeparture(DepartureTime.Picked(LocalDateTime.of(2026, 10, 25, 2, 15)))
            model.evaluate()
            runCurrent()

            val request = JSONObject(fake.calls.last { it.startsWith("evaluate(") }
                .removePrefix("evaluate(").removeSuffix(")"))
            assertEquals("2026-10-25T01:15:00Z", request.getString("departure"))
        }
    }

    @Test
    fun `picked times follow the current device zone`() {
        val originalZone = TimeZone.getDefault()
        try {
            TimeZone.setDefault(TimeZone.getTimeZone("Europe/Amsterdam"))
            val fake = Fake()
            val clock = Clock.fixed(Instant.parse("2026-10-25T01:10:00Z"), ZoneId.of("UTC"))
            viewModel(fake, Gate(), clock = clock, zone = null) { model, _ ->
                model.imported("gpx".toByteArray(), model.importStarted())
                runCurrent()
                model.selectSegment(1)
                model.setDeparture(DepartureTime.Picked(LocalDateTime.of(2026, 10, 25, 2, 15)))
                model.evaluate()
                runCurrent()
                var request = JSONObject(fake.calls.last { it.startsWith("evaluate(") }
                    .removePrefix("evaluate(").removeSuffix(")"))
                assertEquals("2026-10-25T01:15:00Z", request.getString("departure"))

                TimeZone.setDefault(TimeZone.getTimeZone("UTC"))
                model.evaluate()
                runCurrent()
                request = JSONObject(fake.calls.last { it.startsWith("evaluate(") }
                    .removePrefix("evaluate(").removeSuffix(")"))
                assertEquals("2026-10-25T02:15:00Z", request.getString("departure"))
            }
        } finally {
            TimeZone.setDefault(originalZone)
        }
    }

    @Test
    fun `time fields start at now until a picker choice is made`() {
        viewModel(Fake(), Gate()) { model, _ ->
            assertEquals(DepartureTime.Now, model.state.value.departure)
            assertEquals(DepartureTime.Now, model.state.value.earliest)
            assertEquals(DepartureTime.Now, model.state.value.latest)
        }
    }

    @Test
    fun `spacing keeps cleared text and accepts positive decimal minutes`() {
        viewModel(Fake(), Gate()) { model, _ ->
            model.setSpacingText("")
            assertEquals("", model.state.value.spacingText)
            assertEquals(300L, model.state.value.spacingSeconds)

            model.setSpacingText("1.5")
            assertEquals("1.5", model.state.value.spacingText)
            assertEquals(90L, model.state.value.spacingSeconds)

            model.setSpacingText("0.001")
            assertEquals(1L, model.state.value.spacingSeconds)

            model.setSpacingText("0.5")
            assertEquals(30L, model.state.value.spacingSeconds)

            model.setSpacingText("153722867.3")
            assertEquals("153722867.3", model.state.value.spacingText)
            assertEquals(30L, model.state.value.spacingSeconds)

            model.setSpacingText("1E+1000000")
            assertEquals("1E+1000000", model.state.value.spacingText)
            assertEquals(30L, model.state.value.spacingSeconds)

            model.setSpacingText("1E-1000000")
            assertEquals("1E-1000000", model.state.value.spacingText)
            assertEquals(1L, model.state.value.spacingSeconds)

            model.setSpacingText("0")
            assertEquals("0", model.state.value.spacingText)
            assertEquals(1L, model.state.value.spacingSeconds)

            model.setSpacing(10)
            assertEquals("10", model.state.value.spacingText)
            assertEquals(600L, model.state.value.spacingSeconds)
        }
    }

    @Test
    fun `decimal spacing reaches the comparison binding as exact seconds`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.setSpacingText("1.5")
            model.compare()
            runCurrent()

            val request = JSONObject(fake.calls.last { it.startsWith("compare(") }
                .removePrefix("compare(").removeSuffix(")"))
            assertEquals(90L, request.getLong("spacingSeconds"))
        }
    }

    @Test
    fun `a reversed picked window is refused without sending timestamps to an error`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.setEarliest(picked("2032-12-13T06:20:00Z"))
            model.setLatest(picked("2032-12-13T06:00:00Z"))
            model.compare()
            runCurrent()

            assertTrue(fake.calls.none { it.startsWith("compare(") })
            assertEquals(R.string.err_window_order, model.state.value.error?.key)
        }
    }

    @Test
    fun `the window and its spacing are what the comparison is asked about`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.setSpacing(15)
            model.compare()
            runCurrent()
            val asked = fake.calls.filter { it.startsWith("compare") }
            assertEquals(1, asked.size)
            assertTrue("both endpoints must reach the comparison",
                asked[0].contains("2032-12-13T06:00:00Z") && asked[0].contains("2032-12-13T06:20:00Z"))
            assertTrue("the spacing the traveler named must be the spacing asked for",
                asked[0].contains("\"spacingSeconds\":900"))
            assertTrue("a comparison names the selected source it reads", asked[0].contains("base"))
            assertFalse("comparing departures never refreshes", fake.calls.any { it.startsWith("refresh") })
        }
    }

    @Test
    fun `a comparison lists every candidate with its own coverage`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.compare()
            runCurrent()
            val comparison = model.state.value.comparison!!
            assertEquals(4, comparison.candidates.size)
            assertEquals(2, comparison.covered)
            // Each row credits its minutes to a product, and the machine
            // that holds no model says so as an absence (issue #50
            // criterion 4).
            assertEquals(listOf("nowcast", "longer-range"), comparison.candidates[0].products.map { it.product })
            assertTrue(comparison.candidates[0].products[0].spoke)
            assertFalse("a cache that publishes no model holds no model",
                comparison.candidates[0].products[1].installed)
            assertEquals("2026-12-13T06:05:00Z", comparison.recommendation?.departure)
            assertTrue(comparison.candidates[0].metrics.complete)
            assertFalse("a candidate whose trip outlived the forecast is not fully covered",
                comparison.candidates[2].metrics.complete)
            assertTrue(comparison.candidates[2].metrics.coveragePercent < 100.0)
            assertFalse("a candidate the forecast never spoke for has no estimate",
                comparison.candidates[3].metrics.estimate)
            assertNull("missing weather is not zero rain", comparison.candidates[3].metrics.rainMM)
            assertEquals("2026-12-13T06:00:00Z", comparison.earliest)
            assertEquals("2026-12-13T06:20:00Z", comparison.latest)
            assertEquals(655L, comparison.travelSeconds)
        }
    }

    @Test
    fun `the recommendation says where its trip is wet`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.compare()
            runCurrent()
            val timeline = model.state.value.comparison!!.recommendation!!.timeline
            assertEquals(listOf("dry", "wet"), timeline.map { it.state })
            assertEquals(655_000_000_000L, timeline.last().toNanos)
            assertEquals(0L, timeline.first().fromNanos)
            assertTrue(timeline[1].toMetres > timeline[1].fromMetres)
        }
    }

    @Test
    fun `trip and comparison retain structured provenance`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            val parts = JSONArray().put(JSONObject().put("code", "model-quantization")
                .put("args", JSONArray().put("0.01")))
            fake.evaluate = JSONObject(fake.evaluate).put("provenanceParts", parts).toString()
            model.evaluate()
            runCurrent()
            assertEquals("model-quantization", model.state.value.result?.weather?.provenanceParts?.first()?.code)

            fake.compare = JSONObject(fake.compare).put("provenanceParts", parts).toString()
            model.compare()
            runCurrent()
            assertEquals("model-quantization", model.state.value.comparison?.weather?.provenanceParts?.first()?.code)
        }
    }

    @Test
    fun `an unreadable weather record is not reported as an empty install`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            val answer = """{"installed":false,"notices":[{"code":"status-record-unreadable"}]}"""
            fake.evaluate = answer
            model.evaluate()
            runCurrent()
            assertEquals(R.string.err_weather_status, model.state.value.error?.key)

            fake.compare = answer
            model.compare()
            runCurrent()
            assertEquals(R.string.err_weather_status, model.state.value.error?.key)

            fake.evaluate = """{"error":"unreadable-payload","products":["nowcast"]}"""
            model.evaluate()
            runCurrent()
            assertEquals(R.string.err_weather_products, model.state.value.error?.key)
            assertEquals(listOf("nowcast"), model.state.value.error?.products)
            fake.compare = """{"error":"unreadable-payload","products":["nowcast"]}"""
            model.compare()
            runCurrent()
            assertEquals(R.string.err_weather_products, model.state.value.error?.key)
            assertEquals(listOf("nowcast"), model.state.value.error?.products)
        }
    }

    @Test
    fun `a comparison limit gives the usable spacing`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            fake.compare = """{"error":"candidate-limit","suggestedSpacingSeconds":60}"""
            model.compare()
            runCurrent()
            assertEquals(R.string.err_candidate_limit, model.state.value.error?.key)
            assertEquals("1", model.state.value.error?.detail)
            assertFalse(model.state.value.comparing)

            fake.compare = """{"error":"candidate-limit","suggestedSpacingSeconds":61}"""
            model.compare()
            runCurrent()
            assertEquals("1.016", model.state.value.error?.detail)
            assertEquals(61L, parseSpacingSeconds(model.state.value.error!!.detail!!))
        }
    }

    @Test
    fun `nothing fully covered is explained rather than ranked`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            fake.compare = fake.compare
                .replace("\"covered\":2", "\"covered\":0")
                .replace("\"recommendation\":", "\"noRecommendationReason\":\"no-fully-covered-candidate\",\"unused\":")
            model.compare()
            runCurrent()
            val comparison = model.state.value.comparison!!
            assertNull("a window with no covered candidate recommended one", comparison.recommendation)
            assertEquals("no-fully-covered-candidate", comparison.noRecommendationReason)
            assertEquals(0, comparison.covered)
        }
    }

    @Test
    fun `a stale comparison keeps its recommendation and shows its age`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            fake.compare = fake.compare
                .replace("\"ageSeconds\":0", "\"ageSeconds\":7200")
                .replace("\"stale\":false", "\"stale\":true")
            model.compare()
            runCurrent()
            val comparison = model.state.value.comparison!!
            assertEquals(7200L, comparison.weather.ageSeconds)
            assertTrue(comparison.weather.stale)
            assertNotNull("a stale snapshot that covers the trip keeps its recommendation",
                comparison.recommendation)
        }
    }

    @Test
    fun `a comparison for superseded inputs never publishes`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.compare()
            // The traveler edits the window while the call is in flight.
            model.setLatest(picked("2032-12-13T07:00:00Z"))
            runCurrent()
            assertNull("an answer for the window that was replaced must not appear",
                model.state.value.comparison)
            assertTrue(fake.calls.any { it.startsWith("compare") })
        }
    }

    @Test
    fun `blank window endpoints are one instant, not two`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.compare()
            runCurrent()
            val asked = fake.calls.first { it.startsWith("compare") }
            val earliest = Regex("\"earliest\":\"([^\"]+)\"").find(asked)!!.groupValues[1]
            val latest = Regex("\"latest\":\"([^\"]+)\"").find(asked)!!.groupValues[1]
            assertEquals("two clock readings opened the window by a hair", earliest, latest)
        }
    }

    @Test
    fun `a candidate row can be asked for its own timeline`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.compare()
            runCurrent()
            fake.evaluate = """{"installed":true,"estimate":true,"complete":false,"rainMM":0.2,"wetSeconds":30,
                "peakMMPerHour":0.8,"coveredSeconds":300,"totalSeconds":655,"coveragePercent":45.8,
                "departure":"2026-12-13T06:10:00Z","ageSeconds":0,"stale":false,
                "timeline":[{"fromNanos":0,"toNanos":300000000000,"fromMetres":0.0,"toMetres":1250.0,
                    "state":"wet","rainMM":0.2,"peakMMPerHour":0.8},
                    {"fromNanos":300000000000,"toNanos":655000000000,"fromMetres":1250.0,"toMetres":2732.0,
                     "state":"unknown"}]}"""
            model.inspectCandidate("2026-12-13T06:10:00Z", model.state.value.comparison!!.stamp)
            runCurrent()
            val asked = fake.calls.last { it.startsWith("evaluate") }
            assertTrue("the timeline must be asked for, not assumed", asked.contains("\"timeline\":true"))
            assertTrue(asked.contains("2026-12-13T06:10:00Z"))
            val result = model.state.value.result!!
            assertEquals(listOf("wet", "unknown"), result.timeline.map { it.state })
            assertNull(result.timeline[1].rainMM)
        }
    }

    @Test
    fun `an absent forecast is an absence in a comparison too`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            fake.compare = """{"installed":false}"""
            model.compare()
            runCurrent()
            assertNull(model.state.value.comparison)
            assertEquals(R.string.err_no_forecast, model.state.value.error?.key)
        }
    }

    @Test
    fun `only a newer forecast supersedes the comparison it was made against`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.compare()
            runCurrent()
            assertNotNull(model.state.value.comparison)
            model.confirmHosted()
            fake.refresh = """{"status":"ok","products":[{"product":"nowcast","status":"current"},
                {"product":"longer-range","status":"current"}]}"""
            model.refresh()
            runCurrent()
            assertNotNull("a refresh that installed nothing new changes no answer",
                model.state.value.comparison)
            val weather = model.state.value.snapshotGeneration
            fake.refresh = """{"status":"ok","products":[{"product":"nowcast","status":"current"},
                {"product":"longer-range","status":"refreshed"}]}"""
            model.refresh()
            runCurrent()
            assertNull("a row of that comparison would be answered from the newer forecast",
                model.state.value.comparison)
            assertTrue(
                "a comparison still in flight against the superseded snapshot would otherwise publish after it",
                model.state.value.snapshotGeneration > weather,
            )
        }
    }

    @Test
    fun `a newer forecast supersedes answers without discarding a file being picked`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.compare()
            runCurrent()
            // The picker named a file; its bytes have not been read yet.
            val token = model.importStarted()
            model.confirmHosted()
            fake.refresh = """{"status":"ok","products":[{"product":"nowcast","status":"refreshed"},
                {"product":"longer-range","status":"current"}]}"""
            model.refresh()
            runCurrent()
            assertNull(model.state.value.comparison)
            model.imported("gpx".toByteArray(), token)
            runCurrent()
            assertEquals("weather is no reason to drop the file the traveler picked",
                2, model.state.value.segments?.size)
        }
    }

    @Test
    fun `a row answered from another forecast than its comparison never publishes`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            fake.compare = fake.compare.replaceFirst("\"installed\":true,", "\"installed\":true,\"digest\":\"aaaa\",")
            model.compare()
            runCurrent()
            assertNotNull(model.state.value.comparison)
            fake.evaluate = """{"installed":true,"estimate":true,"complete":true,"rainMM":0.1,"wetSeconds":60,
                "peakMMPerHour":1.0,"coveredSeconds":655,"totalSeconds":655,"coveragePercent":100.0,
                "departure":"2026-12-13T06:05:00Z","digest":"bbbb","ageSeconds":0,"stale":false,
                "timeline":[{"fromNanos":0,"toNanos":655000000000,"fromMetres":0.0,"toMetres":2732.0,
                    "state":"dry","rainMM":0.0,"peakMMPerHour":0.0}]}"""
            model.inspectCandidate("2026-12-13T06:05:00Z", model.state.value.comparison!!.stamp)
            runCurrent()
            assertNull("the timeline came from a snapshot the comparison never described",
                model.state.value.result)
            assertEquals(R.string.err_weather_changed, model.state.value.error?.key)
        }
    }

    @Test
    fun `a click on a comparison the state no longer holds never publishes`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.compare()
            runCurrent()
            val rendered = model.state.value.comparison!!.stamp
            model.confirmHosted()
            fake.refresh = """{"status":"ok","products":[{"product":"nowcast","status":"refreshed"},
                {"product":"longer-range","status":"current"}]}"""
            model.refresh()
            runCurrent()
            assertNull(model.state.value.comparison)
            // The screen a click came from still had the old rows on it.
            fake.evaluate = """{"installed":true,"estimate":true,"complete":true,"rainMM":0.1,"wetSeconds":60,
                "peakMMPerHour":1.0,"coveredSeconds":655,"totalSeconds":655,"coveragePercent":100.0,
                "departure":"2026-12-13T06:05:00Z","digest":"bbbb","ageSeconds":0,"stale":false,
                "timeline":[{"fromNanos":0,"toNanos":655000000000,"fromMetres":0.0,"toMetres":2732.0,
                    "state":"dry","rainMM":0.0,"peakMMPerHour":0.0}]}"""
            model.inspectCandidate("2026-12-13T06:05:00Z", rendered)
            runCurrent()
            assertNull("rows that were superseded cannot put a timeline on the screen",
                model.state.value.result)
        }
    }

    // The refresh is queued ahead of the comparison, which is the ordering the
    // comparison cannot see coming: its answer is read from the forecast the
    // refresh has already replaced.
    @Test
    fun `a row is only answered in the comparison that rendered it`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.compare()
            runCurrent()
            val rendered = model.state.value.comparison!!.stamp
            model.inspectCandidate("2026-12-13T06:05:00Z", rendered)
            runCurrent()
            assertNotNull("a row answers in its own comparison", model.state.value.result)
            // The traveler compares the window again; the screen now shows the
            // newer list, and the row it drew for 06:05 is gone with it.
            model.compare()
            runCurrent()
            val replaced = model.state.value.comparison!!.stamp
            assertNotEquals("a new comparison must be tellable from the one it replaced", rendered, replaced)
            val asked = fake.calls.count { it.startsWith("evaluate") }
            model.inspectCandidate("2026-12-13T06:05:00Z", rendered)
            runCurrent()
            assertEquals("a stale row is refused before anything is read", asked,
                fake.calls.count { it.startsWith("evaluate") })
            assertEquals(R.string.err_comparison_replaced, model.state.value.error?.key)
        }
    }

    @Test
    fun `an absence or a failure for a replaced snapshot says nothing`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.confirmHosted()
            fake.refresh = """{"status":"ok","products":[{"product":"nowcast","status":"refreshed"},
                {"product":"longer-range","status":"current"}]}"""
            model.refresh()
            fake.compare = """{"installed":false}"""
            model.compare()
            runCurrent()
            assertNull(model.state.value.comparison)
            assertNull("the forecast it read was replaced, so its absence is not news",
                model.state.value.error)
            fake.failCompare = true
            model.refresh()
            model.compare()
            runCurrent()
            assertNull("nor is a failure of a call into the replaced cache", model.state.value.error)
        }
    }

    // --- Saved routes (issue #16): the shelf reads and writes this device's
    // own store, and none of its paths may let a request through. ---

    @Test
    fun `saving a chosen route names the store and no cache`() {
        val fake = Fake()
        viewModel(fake, Gate(hostedConfirmed = true)) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.setSpeedText("20")
            model.setSavedName("Commute")
            model.saveRoute()
            assertTrue("the save is visible while disk work is pending", model.state.value.savingRoute)
            runCurrent()
            assertFalse(model.state.value.savingRoute)
            val saved = fake.calls.filter { it.startsWith("save(") }
            assertEquals(1, saved.size)
            assertTrue("the save names the directory it writes into", saved[0].contains("/data/routes"))
            assertTrue("the save carries the chosen segment", saved[0].contains("\"segment\":1"))
            assertTrue("the save carries the chosen speed", saved[0].contains("20"))
            assertFalse("a save names no cache to contact", saved[0].contains("base"))
            assertFalse("a save contacts nothing", fake.calls.any { it.startsWith("refresh") })
            assertNull(model.state.value.error)
            assertEquals(listOf("Commute"), model.state.value.saved.map { it.name })
        }
    }

    @Test
    fun `route saves reject names over the store's UTF-8 limit`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.setSavedName("é".repeat(101))
            model.saveRoute()
            assertEquals(R.string.err_saved_name_long, model.state.value.error?.key)
            assertFalse(fake.calls.any { it.startsWith("save(") })
            model.setSavedName("é".repeat(100))
            model.saveRoute()
            runCurrent()
            assertNull(model.state.value.error)
            assertTrue(fake.calls.any { it.startsWith("save(") })
            model.setSavedName("a".repeat(200) + "\u0085")
            model.saveRoute()
            runCurrent()
            assertNull("the store trims U+0085 before applying the byte limit", model.state.value.error)
        }
    }

    @Test
    fun `failed route writes stop their working indicators`() {
        val fake = Fake()
        fake.savedList = """{"routes":[{"id":"0123456789abcdef","name":"Commute","savedAt":"2026-12-24T00:00:00Z",
            "segment":1,"summary":"2 points"}]}"""
        viewModel(fake, Gate()) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.setSavedName("Commute")
            fake.onSave = { throw IllegalStateException("write failed") }
            model.saveRoute()
            assertTrue(model.state.value.savingRoute)
            runCurrent()
            assertFalse(model.state.value.savingRoute)
            assertEquals(ErrorAt.Saved, model.state.value.error?.at)

            fake.onDelete = { throw IllegalStateException("delete failed") }
            model.deleteSaved("0123456789abcdef")
            assertTrue("0123456789abcdef" in model.state.value.deletingSavedIds)
            runCurrent()
            assertFalse("0123456789abcdef" in model.state.value.deletingSavedIds)
            assertEquals(ErrorAt.Saved, model.state.value.error?.at)
            assertEquals("Commute", model.state.value.saved.single().name)
        }
    }

    @Test
    fun `a save with a clock nobody touched keeps the route without a preference`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            // The speed field and the recorded switch stand as the screen
            // left them. A preference that was never made cannot be one the
            // route comes back wearing (issue #16 story 10, "optionally").
            model.setSavedName("Someday")
            model.saveRoute()
            runCurrent()
            val saved = fake.calls.filter { it.startsWith("save(") }
            assertEquals(1, saved.size)
            assertFalse("a screen nobody touched names no speed", saved[0].contains("speedKMH"))
            assertFalse("a screen nobody touched names no recorded clock", saved[0].contains("recorded"))
            assertEquals(listOf("Someday"), model.state.value.saved.map { it.name })
            assertNull(model.state.value.error)
        }
    }

    @Test
    fun `a reopened route without a preference leaves the screen clock alone`() {
        val fake = Fake()
        fake.openResult = """{"id":"0123456789abcdef","name":"Someday","savedAt":"2026-12-24T00:00:00Z",
            "segment":1,"summary":"2 points, 2.73 km","gpxBase64":"Z3B4"}"""
        viewModel(fake, Gate()) { model, _ ->
            model.setSpeedText("9")
            model.openSaved("0123456789abcdef")
            runCurrent()
            assertNull(model.state.value.error)
            assertEquals(9.0, model.state.value.speedKMH, 0.0)
            assertFalse("a route with no stored preference chooses no clock for the traveler",
                model.state.value.useRecorded)
            // Saving from that screen is again a save without a preference.
            model.setSavedName("Someday")
            model.saveRoute()
            runCurrent()
            val second = fake.calls.filter { it.startsWith("save(") }.last()
            assertFalse("reopening a preference-less route made the shown speed a preference",
                second.contains("speedKMH"))
        }
    }

    @Test
    fun `choosing recorded and then another segment saves neither clock`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.setUseRecorded(true)
            model.selectSegment(2)
            model.setSavedName("Shifted")
            model.saveRoute()
            runCurrent()
            val saved = fake.calls.filter { it.startsWith("save(") }
            assertEquals(1, saved.size)
            assertFalse("the abandoned recorded choice is not a preference",
                saved[0].contains("recorded"))
            assertFalse("the speed the screen still shows was never typed as one",
                saved[0].contains("speedKMH"))
            assertEquals(listOf("Shifted"), model.state.value.saved.map { it.name })
        }
    }

    @Test
    fun `an unsaved import is never written to the store`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.evaluate()
            runCurrent()
            assertTrue("importing and evaluating saved nothing",
                fake.calls.none { it.startsWith("save(") })
            assertEquals(emptyList<String>(), model.state.value.saved.map { it.name })
        }
    }

    @Test
    fun `opening a saved route reports work and failure`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            fake.failOpen = true
            model.openSaved("0123456789abcdef")
            assertFalse(model.state.value.importing)
            assertEquals("0123456789abcdef", model.state.value.openingSavedId)
            runCurrent()
            assertFalse(model.state.value.importing)
            assertNull(model.state.value.openingSavedId)
            assertEquals(R.string.err_saved_open, model.state.value.error?.key)
            fake.failOpen = false
            model.openSaved("0123456789abcdef")
            assertEquals("0123456789abcdef", model.state.value.openingSavedId)
            runCurrent()
            assertFalse(model.state.value.importing)
            assertNotNull(model.state.value.segments)
        }
    }

    @Test
    fun `reopening a saved route restores its segment and clock and asks nobody anything`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.setSpeedText("9")
            model.openSaved("0123456789abcdef")
            runCurrent()
            assertEquals(listOf(1L, 2L), model.state.value.segments?.map { it.index })
            assertEquals("the saved segment comes back chosen", 2L, model.state.value.selectedSegment)
            assertTrue("the saved clock comes back chosen", model.state.value.useRecorded)
            // A recorded route's record names no speed, so none overrides this one.
            assertEquals(9.0, model.state.value.speedKMH, 0.0)
            assertNull(model.state.value.error)
            assertFalse(fake.calls.any { it.startsWith("refresh") })
            assertFalse("reopening reads, it does not write", fake.calls.any { it.startsWith("save(") })
        }
    }

    @Test
    fun `deleting a saved route empties the shelf and sends no request`() {
        val fake = Fake()
        fake.savedList = """{"routes":[{"id":"0123456789abcdef","name":"Commute","savedAt":"2026-12-24T00:00:00Z",
            "segment":1,"travel":"speed","speedKMH":15.0,"summary":"2 points, 2.73 km"}]}"""
        viewModel(fake, Gate()) { model, _ ->
            // The listing the opening screen reads is the whole of what a
            // restart has to show: one record, before any action.
            assertEquals(1, model.state.value.saved.size)
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.evaluate()
            runCurrent()
            assertNotNull(model.state.value.result)
            model.deleteSaved("0123456789abcdef")
            assertTrue("the row shows that deletion is pending", "0123456789abcdef" in model.state.value.deletingSavedIds)
            runCurrent()
            assertFalse("0123456789abcdef" in model.state.value.deletingSavedIds)
            assertEquals(0, model.state.value.saved.size)
            assertNotNull("the trip open on the screen is state, not the store, and deleting does not touch it",
                model.state.value.result)
            assertFalse("a deletion contacts nothing", fake.calls.any { it.startsWith("refresh") })
            assertFalse(fake.calls.any { it.startsWith("save(") })
        }
    }

    @Test
    fun `a stale shelf read cannot resurrect a deleted route`() {
        val fake = Fake()
        fake.savedList = """{"routes":[{"id":"0123456789abcdef","name":"Commute","savedAt":"2026-12-24T00:00:00Z",
            "segment":1,"travel":"speed","speedKMH":15.0,"summary":"2 points, 2.73 km"}]}"""
        viewModel(fake, Gate()) { model, _ ->
            var fired = false
            fake.onList = {
                // The deletion lands after the listing's bytes were read
                // and before they publish — the ordering the shelf cannot
                // see coming, on a shelf that has no snapshot counter.
                if (!fired) {
                    fired = true
                    model.deleteSaved("0123456789abcdef")
                    // Running the deletion to its end here leaves the
                    // stale read holding a row the store no longer has,
                    // free to publish last — after the delete's answer
                    // and after the corrective read it queued. Without
                    // the version check the final shelf would carry that
                    // row, which is exactly what this test is for.
                    runCurrent()
                }
            }
            model.refreshSaved()
            runCurrent()
            assertEquals("a stale listing must not leave a deleted row on the shelf",
                0, model.state.value.saved.size)
        }
    }

    @Test
    fun `a completed save clears only the name it was made from`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.setSavedName("First")
            var fired = false
            fake.onSave = {
                if (!fired) {
                    fired = true
                    model.setSavedName("Second")
                }
            }
            model.saveRoute()
            runCurrent()
            assertEquals(1, model.state.value.saved.size)
            assertEquals("a name typed while the save was on its way is the traveler's, not this save's to clear",
                "Second", model.state.value.savedName)
        }
    }

    @Test
    fun `a new file supersedes the comparison of the old one`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            withWindow(model)
            model.compare()
            runCurrent()
            assertNotNull(model.state.value.comparison)
            model.imported("other".toByteArray(), model.importStarted())
            runCurrent()
            assertNull("a row of the old window must not end up evaluating the new route",
                model.state.value.comparison)
        }
    }

    // --- A cache of one's own (issue #17): the typed address is the source,
    // the vault holds its credential, and the hosted URL is a string the
    // self-hosted paths never send anywhere. ---

    private val privateCanonical = "https://private.example/rainvector/"

    private fun privateGate(password: String? = null): Pair<Gate, Secrets> {
        val secrets = Secrets()
        if (password != null) secrets.saved[privateCanonical] = Credential("cyclist", password)
        return Gate(sourceKind = SettingsStore.KIND_CACHE, cacheBase = privateCanonical) to secrets
    }

    @Test
    fun `credential failures leave the source and login unchanged`() {
        val fake = Fake()
        val gate = Gate(hostedConfirmed = true)
        val secrets = Secrets()
        viewModel(fake, gate, secrets) { model, _ ->
            model.startCacheSetup()
            model.setDraftBase("https://private.example/rainvector")
            runCurrent()
            model.setDraftPassword("password")
            secrets.failSave = true
            model.savePrivateSource()
            runCurrent()
            assertEquals(R.string.err_credential_save, model.state.value.error?.key)
            assertTrue(model.state.value.source is WeatherSource.Hosted)

            secrets.failSave = false
            model.savePrivateSource()
            runCurrent()
            secrets.failClear = true
            model.clearCredential()
            runCurrent()
            assertEquals(R.string.err_credential_delete, model.state.value.error?.key)
            assertTrue(secrets.saved.containsKey(privateCanonical))
            secrets.failClear = false
            model.clearCredential()
            runCurrent()
            assertNull(model.state.value.error)
            assertFalse(secrets.saved.containsKey(privateCanonical))
        }
    }

    @Test
    fun `failed local reads do not masquerade as empty and can recover`() {
        val fake = Fake()
        viewModel(fake, Gate(hostedConfirmed = true)) { model, _ ->
            fake.failStatus = true
            model.refreshStatus()
            runCurrent()
            assertTrue(model.state.value.snapshotStatusFailed)
            assertFalse(model.state.value.snapshotLoading)
            model.importStarted()
            assertTrue(model.state.value.snapshotStatusFailed)
            fake.failStatus = false
            model.refreshStatus()
            assertTrue(model.state.value.snapshotLoading)
            runCurrent()
            assertFalse(model.state.value.snapshotStatusFailed)
            assertFalse(model.state.value.snapshotLoading)

            fake.failList = true
            model.refreshSaved()
            assertTrue(model.state.value.savedLoading)
            runCurrent()
            assertTrue(model.state.value.savedListFailed)
            assertFalse(model.state.value.savedLoading)
            model.refresh()
            runCurrent()
            assertTrue(model.state.value.savedListFailed)
            fake.failList = false
            model.refreshSaved()
            runCurrent()
            assertFalse(model.state.value.savedListFailed)
            assertFalse(model.state.value.savedLoading)
        }
    }

    @Test
    fun `a self-hosted refresh names its own address and its own credential`() {
        val (gate, secrets) = privateGate("rain-gates")
        val fake = Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            model.refresh()
            runCurrent()
            val asked = fake.calls.filter { it.startsWith("refresh(") }
            assertEquals("one call per product", 2, asked.size)
            assertTrue("the refresh goes to the saved address",
                asked.all { it.contains(privateCanonical) })
            assertTrue("the vault credential is offered with every call",
                asked.all { it.contains("\"user\":\"cyclist\"") && it.contains("\"password\":\"rain-gates\"") })
            assertTrue("each product is asked in its own call",
                asked.map { Regex("\"product\":\"([a-z-]+)\"").find(it)!!.groupValues[1] }.sorted() ==
                    listOf("longer-range", "nowcast"))
            assertFalse("the hosted address appears in no call of a self-hosted session",
                fake.calls.any { it.contains(SettingsStore.HOSTED_BASE) })
        }
    }

    @Test
    fun `a failing self-hosted refresh changes neither source nor status`() {
        val (gate, secrets) = privateGate("rain-gates")
        val fake = Fake()
        fake.refresh = """{"status":"failed","products":[
            {"product":"nowcast","status":"failed","kind":"unavailable","message":"nothing listening"},
            {"product":"longer-range","status":"failed","kind":"unavailable","message":"nothing listening"}]}"""
        viewModel(fake, gate, secrets) { model, _ ->
            model.refresh()
            runCurrent()
            val done = model.state.value.refresh as RefreshState.Done
            assertEquals("failed", done.status)
            assertEquals("unavailable", done.products.first().kind)
            assertTrue("the source of the failure stands unchanged",
                model.state.value.source == WeatherSource.SelfHosted(privateCanonical))
            assertTrue("the status after the failure asks the same source",
                fake.calls.filter { it.startsWith("status(") }.all { it.contains(privateCanonical) })
            assertFalse(fake.calls.any { it.contains(SettingsStore.HOSTED_BASE) })
        }
    }

    @Test
    fun `an unreadable selected login is visible on weather and refresh can recover`() {
        val fake = Fake()
        val (gate, secrets) = privateGate("password")
        secrets.failRead = true
        viewModel(fake, gate, secrets) { model, _ ->
            assertTrue(model.state.value.selectedCredentialReadFailed)
            model.openSettings()
            runCurrent()
            assertEquals(R.string.err_credential_read, model.state.value.error?.key)
            secrets.failRead = false
            model.testConnection()
            runCurrent()
            assertTrue("a successful saved-login read restores its controls", model.state.value.hasSavedCredential)
            assertFalse(model.state.value.selectedCredentialReadFailed)
            assertNull(model.state.value.error)
            secrets.failRead = true
            model.openSettings()
            runCurrent()
            model.closeSettings()
            assertTrue("closing settings keeps the selected source warning", model.state.value.selectedCredentialReadFailed)
            model.refresh()
            runCurrent()
            assertTrue(model.state.value.selectedCredentialReadFailed)
            assertTrue(model.state.value.refresh is RefreshState.Idle)
            assertFalse(fake.calls.any { it.startsWith("refresh(") })
            secrets.failRead = false
            model.refresh()
            runCurrent()
            assertNull(model.state.value.error)
            assertFalse(model.state.value.selectedCredentialReadFailed)
            assertTrue(fake.calls.any { it.startsWith("refresh(") })
        }
    }

    @Test
    fun `changing an invalid draft clears its old login warning but keeps the selected source warning`() {
        val fake = Fake()
        val (gate, secrets) = privateGate("password")
        secrets.failRead = true
        viewModel(fake, gate, secrets) { model, _ ->
            model.openSettings()
            runCurrent()
            assertEquals(R.string.err_credential_read, model.state.value.error?.key)
            assertTrue(model.state.value.selectedCredentialReadFailed)
            fake.validate = """{"ok":false,"error":"invalid address"}"""
            model.setDraftBase("not a cache")
            runCurrent()
            assertNull(model.state.value.error)
            assertNotNull(model.state.value.draftProblem)
            assertTrue("the selected cache still has an unreadable login", model.state.value.selectedCredentialReadFailed)
            assertFalse(model.state.value.hasSavedCredential)
        }
    }

    @Test
    fun `a connection test cannot restore a login deleted while it was reading`() {
        val fake = Fake()
        val (gate, secrets) = privateGate("password")
        viewModel(fake, gate, secrets) { model, _ ->
            model.openSettings()
            runCurrent()
            assertTrue(model.state.value.hasSavedCredential)
            secrets.onCredential = {
                secrets.onCredential = null
                model.clearCredential()
                runCurrent()
            }
            model.testConnection()
            runCurrent()
            assertFalse(secrets.saved.containsKey(privateCanonical))
            assertFalse("a stale read must not restore the delete control", model.state.value.hasSavedCredential)
            assertFalse("the deleted login must not be sent", fake.calls.any { it.startsWith("test(") })
            assertEquals(R.string.err_test_credential_changed, (model.state.value.connection as ConnectionState.Done).guardKey)
        }
    }

    @Test
    fun `a connection test discards a late failure after its login was deleted`() {
        val fake = Fake()
        val (gate, secrets) = privateGate("password")
        viewModel(fake, gate, secrets) { model, _ ->
            model.openSettings()
            runCurrent()
            fake.onTest = {
                model.clearCredential()
                runCurrent()
                throw IllegalStateException("old test failed")
            }
            model.testConnection()
            runCurrent()
            assertFalse(secrets.saved.containsKey(privateCanonical))
            assertFalse(model.state.value.hasSavedCredential)
            assertEquals("the old result must stop the indicator without replacing the deletion",
                R.string.err_test_credential_changed, (model.state.value.connection as ConnectionState.Done).guardKey)
        }
    }

    @Test
    fun `a saved login read failure is actionable and does not send a request`() {
        val fake = Fake()
        val secrets = Secrets()
        viewModel(fake, Gate(hostedConfirmed = true), secrets) { model, _ ->
            model.startCacheSetup()
            secrets.failRead = true
            model.setDraftBase("https://private.example/rainvector")
            runCurrent()
            assertEquals(R.string.err_credential_read, model.state.value.error?.key)
            model.testConnection()
            runCurrent()
            val failed = model.state.value.connection as ConnectionState.Done
            assertEquals(R.string.err_credential_read, failed.guardKey)
            assertFalse(fake.calls.any { it.startsWith("test(") })
            model.setDraftUser("cyclist")
            model.setDraftPassword("replacement")
            model.testConnection()
            runCurrent()
            val tested = model.state.value.connection as ConnectionState.Done
            assertEquals("ok", tested.status)
            assertFalse("a typed test password is not saved", model.state.value.hasSavedCredential)
            assertTrue(fake.calls.any { it.startsWith("test(") && it.contains("replacement") })
        }
    }

    @Test
    fun `testing a draft reports failure without moving the source`() {
        val fake = Fake()
        fake.test = """{"status":"failed","kind":"unauthorized","message":"the front door refused"}"""
        val gate = Gate(hostedConfirmed = true)
        viewModel(fake, gate, Secrets()) { model, _ ->
            model.startCacheSetup()
            model.setDraftBase("https://private.example/rainvector")
            runCurrent()
            assertEquals("the draft validates to its canonical spelling", privateCanonical, model.state.value.validatedDraftBase)
            model.testConnection()
            runCurrent()
            val done = model.state.value.connection as ConnectionState.Done
            assertEquals("failed", done.status)
            assertEquals("unauthorized", done.kind)
            assertTrue("a test is a question, not a choice",
                model.state.value.source is WeatherSource.Hosted)
            assertEquals(SettingsStore.KIND_HOSTED, gate.sourceKind)
            assertEquals("", gate.cacheBase)
        }
    }

    @Test
    fun `saving a valid draft chooses it and vaults the typed credential`() {
        val fake = Fake()
        val gate = Gate(hostedConfirmed = true)
        val secrets = Secrets()
        viewModel(fake, gate, secrets) { model, _ ->
            model.startCacheSetup()
            model.setDraftBase("https://private.example/rainvector")
            model.setDraftUser("cyclist")
            model.setDraftPassword("rain-gates")
            runCurrent()
            model.savePrivateSource()
            runCurrent()
            assertEquals(SettingsStore.KIND_CACHE, gate.sourceKind)
            assertEquals(privateCanonical, gate.cacheBase)
            assertEquals(WeatherSource.SelfHosted(privateCanonical), model.state.value.source)
            assertEquals(Credential("cyclist", "rain-gates"), secrets.saved[privateCanonical])
            assertEquals("the typed password does not stay on screen", "", model.state.value.draftPassword)
            assertTrue("the status is re-read for the new source",
                fake.calls.last { it.startsWith("status(") }.contains(privateCanonical))
        }
    }

    @Test
    fun `saving an address that is not one disturbs nothing`() {
        val fake = Fake()
        fake.validate = """{"ok":false,"error":"the cache address http://x/ is not HTTPS"}"""
        val gate = Gate(hostedConfirmed = true)
        val secrets = Secrets()
        viewModel(fake, gate, secrets) { model, _ ->
            model.startCacheSetup()
            model.setDraftBase("http://x/")
            runCurrent()
            assertNotNull("the field says why it is red", model.state.value.draftProblem)
            model.savePrivateSource()
            runCurrent()
            assertTrue("the selected source is where it was",
                model.state.value.source is WeatherSource.Hosted)
            assertEquals(SettingsStore.KIND_HOSTED, gate.sourceKind)
            assertEquals("", gate.cacheBase)
            assertTrue("nothing was dialed", fake.calls.none { it.startsWith("refresh") || it.startsWith("test") })
        }
    }

    @Test
    fun `a credential is looked up for the address being asked and no other`() {
        val (gate, secrets) = privateGate()
        secrets.saved["https://someone-else.example/"] = Credential("other", "not-for-you")
        val fake = Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            model.refresh()
            runCurrent()
            assertEquals("the vault was asked only about the address being refreshed",
                listOf("credential($privateCanonical)"), secrets.calls)
            assertFalse("no stranger's credential travelled", fake.calls.any { it.contains("not-for-you") })
        }
    }

    @Test
    fun `an empty password field keeps the saved credential, the button deletes it`() {
        val (gate, secrets) = privateGate("rain-gates")
        val fake = Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            model.startCacheSetup()
            runCurrent()
            assertTrue(model.state.value.hasSavedCredential)
            model.savePrivateSource()
            runCurrent()
            assertEquals("saving the same address with no password typed keeps the credential",
                "rain-gates", secrets.saved[privateCanonical]?.password)
            model.startCacheSetup()
            runCurrent()
            model.clearCredential()
            runCurrent()
            assertNull(secrets.saved[privateCanonical])
            assertFalse(model.state.value.hasSavedCredential)
        }
    }

    @Test
    fun `switching back to the hosted source retires the private source's weather`() {
        val (gate, secrets) = privateGate("rain-gates")
        val fake = Fake()
        fake.status = """{"installed":true,"products":[{"product":"nowcast","installed":true,"usable":true,
            "ageSeconds":60,"base":"$privateCanonical"}]}"""
        viewModel(fake, gate, secrets) { model, _ ->
            runCurrent()
            assertNotNull("the saved source reports its own snapshot", model.state.value.snapshot)
            withWindow(model)
            model.evaluate()
            runCurrent()
            assertNotNull(model.state.value.result)
            val weather = model.state.value.snapshotGeneration
            fake.status = """{"installed":false}"""
            model.confirmHosted()
            runCurrent()
            assertEquals(SettingsStore.KIND_HOSTED, gate.sourceKind)
            assertEquals(WeatherSource.Hosted(SettingsStore.HOSTED_BASE), model.state.value.source)
            assertNull("the private source's evaluation does not stand under the hosted one",
                model.state.value.result)
            assertTrue("the generation the private weather published under has moved",
                model.state.value.snapshotGeneration > weather)
            assertTrue("the hosted source is asked for its own status",
                fake.calls.last { it.startsWith("status(") }.contains(SettingsStore.HOSTED_BASE))
        }
    }

    @Test
    fun `the hosted address cannot be saved as a private source under any spelling`() {
        val fake = Fake()
        val gate = Gate(hostedConfirmed = true)
        viewModel(fake, gate, Secrets()) { model, _ ->
            model.startCacheSetup()
            for (spelling in listOf(
                "https://cache.rainvector.fancydomain.eu/",
                "https://cache.rainvector.fancydomain.eu:443/",
                "https://cache.rainvector.fancydomain.eu:0443/",
                "https://cache.rainvector.fancydomain.eu:8443/private/",
                "https://cache.rainvector.fancydomain.eu/other/",
            )) {
                fake.validate = """{"ok":true,"canonical":"$spelling"}"""
                model.savePrivateSource()
                runCurrent()
                assertEquals("the screen says what to press instead, for $spelling",
                    R.string.err_save_is_hosted, model.state.value.error?.key)
            }
            assertEquals(SettingsStore.KIND_HOSTED, gate.sourceKind)
            assertEquals("", gate.cacheBase)
            assertTrue(model.state.value.source is WeatherSource.Hosted)
            assertFalse("nothing was dialed for it", fake.calls.any { it.startsWith("test(") })
        }
    }

    @Test
    fun `testing the hosted address from the editor asks nothing of it`() {
        val fake = Fake()
        viewModel(fake, Gate(hostedConfirmed = true), Secrets()) { model, _ ->
            model.startCacheSetup()
            for (suffix in listOf(":0443/", ":8443/private/", "/other/")) {
                val address = SettingsStore.HOSTED_BASE + suffix
                fake.validate = """{"ok":true,"canonical":"$address"}"""
                model.setDraftBase(address)
                runCurrent()
                model.testConnection()
                runCurrent()
                val done = model.state.value.connection as ConnectionState.Done
                assertEquals("failed", done.status)
                assertEquals("address", done.kind)
                assertEquals(R.string.conn_hosted_guard, done.key)
            }
            assertFalse("the hosted service received no test", fake.calls.any { it.startsWith("test(") })
        }
    }

    @Test
    fun `a previously saved private address on the hosted host contacts nothing`() {
        val hostedHost = SettingsStore.HOSTED_BASE.removePrefix("https://")
        val gate = Gate(sourceKind = SettingsStore.KIND_CACHE, cacheBase = "https://$hostedHost:8443/private/")
        val fake = Fake()
        viewModel(fake, gate, Secrets()) { model, _ ->
            model.refresh()
            runCurrent()
            assertNotNull(model.state.value.error)
            assertTrue(fake.calls.none { it.startsWith("refresh(") || it.startsWith("test(") })
        }
    }

    @Test
    fun `the cache editor refuses the provider API host in both of its actions`() {
        val fake = Fake()
        val provider = "https://${SettingsStore.PROVIDER_API_HOST}/"
        fake.validate = """{"ok":true,"canonical":"$provider"}"""
        val secrets = Secrets()
        val gate = Gate(hostedConfirmed = true)
        viewModel(fake, gate, secrets) { model, _ ->
            model.startCacheSetup()
            model.setDraftBase("https://${SettingsStore.PROVIDER_API_HOST}")
            runCurrent()
            assertEquals(provider, model.state.value.validatedDraftBase)
            model.testConnection()
            runCurrent()
            val done = model.state.value.connection as ConnectionState.Done
            assertEquals("failed", done.status)
            assertEquals("address", done.kind)
            assertEquals("the answer says why the address is refused",
                R.string.conn_knmi_guard, done.key)
            assertTrue("the password never goes there", fake.calls.none { it.startsWith("test(") })
            model.savePrivateSource()
            runCurrent()
            assertNotNull(model.state.value.error)
            assertEquals(SettingsStore.KIND_HOSTED, gate.sourceKind)
            assertTrue("no credential was saved for the provider's address", secrets.saved.isEmpty())
            // The formal spelling is the same endpoint: a host guard that
            // stopped one must stop the other (issue #18 criterion 3).
            fake.validate = """{"ok":true,"canonical":"https://${SettingsStore.PROVIDER_API_HOST}."}"""
            model.setDraftBase("https://mirror.example/")
            runCurrent()
            model.testConnection()
            runCurrent()
            val dotted = model.state.value.connection as ConnectionState.Done
            assertEquals("failed", dotted.status)
            assertEquals("address", dotted.kind)
            assertTrue("the password never goes there either", fake.calls.none { it.startsWith("test(") })
        }
    }

    @Test
    fun `changing the address retires the password typed for the old one`() {
        val fake = Fake()
        viewModel(fake, Gate(hostedConfirmed = true), Secrets()) { model, _ ->
            model.startCacheSetup()
            model.setDraftBase("https://first.example/")
            model.setDraftUser("cyclist")
            model.setDraftPassword("secret-one")
            runCurrent()
            model.setDraftBase("https://second.example/")
            runCurrent()
            model.testConnection()
            runCurrent()
            val asked = fake.calls.last { it.startsWith("test(") }
            assertTrue("the test asks the address on screen", asked.contains("second.example"))
            assertFalse("a password typed for another address never travels", asked.contains("secret-one"))
        }
    }

    @Test
    fun `testing an empty address answers its kind without dialing`() {
        val fake = Fake()
        viewModel(fake, Gate(hostedConfirmed = true), Secrets()) { model, _ ->
            model.startCacheSetup()
            runCurrent()
            model.testConnection()
            runCurrent()
            val done = model.state.value.connection as ConnectionState.Done
            assertEquals("failed", done.status)
            assertEquals("address", done.kind)
            assertTrue("an empty field reaches neither the validator nor the network",
                fake.calls.none { it.startsWith("test(") || it.startsWith("validate(") })
        }
    }

    /**
     * A rotation is a ViewModelStore outliving its activities (issue #42
     * criterion 3): the recreated activity asks the same store for the
     * screen's model and is answered by this instance, with the imported
     * route, the chosen segment and timing, the window and the published
     * comparison still standing in its state. The retention is the
     * framework's own — the directories the model was pointed at stay
     * empty, because nothing on disk may stand behind a rotation.
     */
    @Test
    fun `a rotation keeps route timing window and answer with nothing written to disk`() = runTest {
        val fake = Fake()
        val dirs = kotlin.io.path.createTempDirectory("rainvector-rotation").toFile()
        val dispatcher = StandardTestDispatcher(testScheduler)
        // The store is what outlives the activity; the factory is not. A
        // recreation arrives with a freshly built one, exactly as the
        // recreated activity's own delegate does, and retention must not
        // depend on the factory's identity.
        val store = androidx.lifecycle.ViewModelStore()
        // Built anew on every call: the recreated activity's factory is a
        // fresh object, not the old one handed back.
        val newFactory = {
            object : androidx.lifecycle.ViewModelProvider.Factory {
                @Suppress("UNCHECKED_CAST")
                override fun <T : androidx.lifecycle.ViewModel> create(modelClass: Class<T>): T = TripViewModel(
                    fake, Gate(hostedConfirmed = true), Secrets(),
                    java.io.File(dirs, "weather").also { it.mkdirs() }.absolutePath,
                    java.io.File(dirs, "routes").also { it.mkdirs() }.absolutePath,
                    backgroundScope, dispatcher,
                ) as T
            }
        }
        val provider = androidx.lifecycle.ViewModelProvider(store, newFactory())
        val model = provider.get(TripViewModel::class.java)
        withWindow(model)
        runCurrent()
        model.setSpacing(7)
        val departure = picked("2032-12-13T06:00:00Z")
        model.setDeparture(departure)
        model.compare()
        runCurrent()
        assertNotNull(model.state.value.comparison)
        assertFalse(model.state.value.comparing)

        // The activity a rotation brings back is a different object with a
        // different delegate and a new factory of its own, asking the same
        // store — and is answered by this very model, not a new empty one.
        val recreated = androidx.lifecycle.ViewModelProvider(store, newFactory())
        val again = recreated.get(TripViewModel::class.java)
        assertSame(model, again)
        assertNotNull("the compared window survives the re-obtain", again.state.value.comparison)
        assertEquals(420L, again.state.value.spacingSeconds)
        assertEquals(departure, again.state.value.departure)
        assertEquals(1, again.state.value.selectedSegment)
        assertNotNull("the imported bytes ride along", again.state.value.gpxBytes)
            assertFalse(
                "retention reached for app storage, which criterion 3 forbids",
                dirs.walkTopDown().any { it.isFile },
            )
        dirs.deleteRecursively()
    }

    @Test
    fun `opening a saved route retires the import sign of a pick it replaced`() {
        val fake = Fake()
        viewModel(fake, Gate()) { model, _ ->
            model.importStarted()
            assertTrue("a pick being read is the route card working", model.state.value.importing)
            model.openSaved("0123456789abcdef")
            runCurrent()
            assertFalse(
                "the saved route replaced the pick, so the pick's sign must retire with it",
                model.state.value.importing,
            )
            assertNull(model.state.value.error)
        }
    }

    // --- Settings: the screen the first run also uses (issue #43). Opening
    // it, editing inside it and leaving it are local acts; the only paths
    // in it that can contact anything are Test and Save, both explicit.

    @Test
    fun `opening settings, editing inside it and leaving contacts no network`() {
        val fake = Fake()
        viewModel(fake, Gate(hostedConfirmed = true)) { model, _ ->
            model.openSettings()
            runCurrent()
            assertTrue(model.state.value.settingsOpen)
            model.startCacheSetup()
            model.setDraftBase("https://private.example/rainvector")
            model.setDraftUser("cyclist")
            model.setDraftPassword("rain-gates")
            runCurrent()
            model.closeSettings()
            runCurrent()
            assertFalse(model.state.value.settingsOpen)
            assertFalse("a settings visit dialed nothing",
                fake.calls.any { it.startsWith("refresh(") || it.startsWith("test(") })
            assertTrue(
                "the only calls a settings visit makes are reads of this machine — the weather " +
                    "book and the route shelf — and its local address check, saw: " +
                    fake.calls.map { it.substringBefore("(") },
                fake.calls.all {
                    it.startsWith("status(") || it.startsWith("validate(") || it.startsWith("listSaved")
                },
            )
            assertEquals("the typed password retires with leaving the screen",
                "", model.state.value.draftPassword)
        }
    }

    @Test
    fun `opening settings leaves an unrelated failure standing where it belongs`() {
        val fake = Fake()
        fake.refresh = "{not even json"
        viewModel(fake, Gate(hostedConfirmed = true)) { model, _ ->
            model.refresh()
            runCurrent()
            val failure = model.state.value.error
            assertEquals("the weather card states its own failure first",
                ErrorAt.Weather, failure?.at)
            model.openSettings()
            runCurrent()
            assertEquals("a Settings visit does not swallow it: it shows again when the screen it concerns returns",
                failure, model.state.value.error)
        }
    }

    @Test
    fun `saving a login for the address already selected keeps the picker on it`() {
        val (gate, secrets) = privateGate("rain-gates")
        val fake = Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            model.openSettings()
            runCurrent()
            assertTrue(model.state.value.editingSource)
            model.setDraftPassword("new-gates")
            model.savePrivateSource()
            runCurrent()
            assertEquals("the source stands where it was",
                WeatherSource.SelfHosted(privateCanonical), model.state.value.source)
            assertTrue("a credential save does not slide the picker to the hosted draft",
                model.state.value.editingSource)
            assertTrue("the typed login was written for that address",
                secrets.calls.any { it.startsWith("save-credential") })
        }
    }

    @Test
    fun `reopening settings drops a rejection that belonged to the abandoned draft`() {
        val fake = Fake()
        viewModel(fake, Gate(hostedConfirmed = true)) { model, _ ->
            fake.refresh = "{not even json"
            model.refresh()
            runCurrent()
            assertEquals(ErrorAt.Weather, model.state.value.error?.at)
            model.openSettings()
            runCurrent()
            assertEquals("the weather failure stands through a settings visit",
                ErrorAt.Weather, model.state.value.error?.at)
            model.startCacheSetup()
            model.setDraftBase("https://half.a.url/")
            runCurrent()
            fake.validate = """{"ok":false,"error":"that address cannot be parsed"}"""
            model.savePrivateSource()
            runCurrent()
            assertEquals("the save states its own rejection",
                ErrorAt.Source, model.state.value.error?.at)
            model.closeSettings()
            model.openSettings()
            runCurrent()
            assertNull("the reopened screen says nothing about a draft it abandoned",
                model.state.value.error?.at)
        }
    }

    @Test
    fun `choosing in the picker is a draft and only Save moves the source`() {
        val (gate, secrets) = privateGate()
        val fake = Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            model.openSettings()
            runCurrent()
            assertTrue("settings opens on the kind of cache that stands selected",
                model.state.value.editingSource)
            assertEquals("with its address prefilled",
                privateCanonical, model.state.value.draftBase)
            model.cancelCacheSetup()
            runCurrent()
            assertFalse(model.state.value.editingSource)
            assertTrue("selecting the hosted draft moved nothing",
                model.state.value.source is WeatherSource.SelfHosted)
            assertFalse("and contacted nothing",
                fake.calls.any { it.startsWith("refresh(") || it.startsWith("test(") })
            model.confirmHosted()
            runCurrent()
            assertEquals("Save moves it", WeatherSource.Hosted(SettingsStore.HOSTED_BASE), model.state.value.source)
        }
    }

    @Test
    fun `a source change contacts nothing and the status names the new source`() {
        val (gate, secrets) = privateGate("rain-gates")
        val fake = Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            model.confirmHosted()
            runCurrent()
            assertEquals(WeatherSource.Hosted(SettingsStore.HOSTED_BASE), model.state.value.source)
            assertFalse("the switch itself dialed nothing",
                fake.calls.any { it.startsWith("refresh(") || it.startsWith("test(") })
            assertFalse("a source change deletes no credential",
                secrets.calls.any { it.startsWith("clear") })
            val asked = fake.calls.last { it.startsWith("status(") }
            assertTrue("the weather is re-read naming the new source",
                asked.contains(SettingsStore.HOSTED_BASE))
            assertFalse("and naming it alone, not the source the traveler left",
                asked.contains(privateCanonical))
        }
    }

    @Test
    fun `after a source change the evaluation names the new source and weather answers`() {
        val (gate, secrets) = privateGate()
        val fake = Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            model.confirmHosted()
            runCurrent()
            model.imported("gpx".toByteArray(), model.importStarted())
            runCurrent()
            model.selectSegment(1)
            model.evaluate()
            runCurrent()
            val asked = fake.calls.last { it.startsWith("evaluate") }
            assertTrue("the trip names the source the traveler now stands on",
                asked.contains(SettingsStore.HOSTED_BASE))
            assertFalse("answering after a switch dialed nothing",
                fake.calls.any { it.startsWith("refresh(") || it.startsWith("test(") })
            assertNotNull("the installed weather answers the trip offline", model.state.value.result)
        }
    }

    @Test
    fun `an appearance choice applies at once and survives a relaunch`() {
        val gate = Gate(hostedConfirmed = true)
        viewModel(Fake(), gate) { model, _ ->
            val before = model.state.value.inputGeneration
            assertEquals(Appearance.System, model.state.value.appearance)
            model.setAppearance(Appearance.Dark)
            runCurrent()
            assertEquals("the choice is not an input: no answer retires over it",
                before, model.state.value.inputGeneration)
            assertEquals("the running screen moves with the press", Appearance.Dark, model.state.value.appearance)
            assertEquals(SettingsStore.APPEARANCE_DARK, gate.appearance)
        }
        // The relaunch reads the same store, before any action of its own.
        viewModel(Fake(), gate) { model, _ ->
            assertEquals("the next launch opens the way the last one closed",
                Appearance.Dark, model.state.value.appearance)
        }
    }

    @Test
    fun `a forced appearance wins over the device and system defers to it`() {
        assertFalse(isDark(Appearance.System, systemDark = false))
        assertTrue(isDark(Appearance.System, systemDark = true))
        assertFalse("a light choice stands over a dark device", isDark(Appearance.Light, systemDark = true))
        assertTrue("a dark choice stands over a light device", isDark(Appearance.Dark, systemDark = false))
        assertEquals(Appearance.System, Appearance.parse("sepia"))
        assertEquals(Appearance.Dark, Appearance.parse("dark"))
    }

    @Test
    fun `a failed row inspection states itself on its row and nowhere else`() {
        val fake = Fake()
        viewModel(fake, Gate(hostedConfirmed = true)) { model, _ ->
            withWindow(model)
            model.compare()
            runCurrent()
            val comparison = model.state.value.comparison!!
            fake.evaluate = """{"installed":false}"""
            model.inspectCandidate("2026-12-13T06:05:00Z", comparison.stamp)
            runCurrent()
            val error = model.state.value.error
            assertNotNull("the inspection answered with a failure", error)
            assertEquals("2026-12-13T06:05:00Z", error!!.row)
            assertEquals(ErrorAt.Window, error.at)
            assertFalse("the inspection is not the Evaluate button's work", model.state.value.evaluating)
            assertNull("its own sign retired with its answer", model.state.value.inspecting)
        }
    }
}

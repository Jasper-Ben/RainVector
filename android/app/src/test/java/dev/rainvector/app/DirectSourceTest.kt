// SPDX-License-Identifier: MIT
package dev.rainvector.app

import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.test.runCurrent
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.test.StandardTestDispatcher
import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Test

/**
 * Direct mode at the ViewModel seam (issue #18): a key is entered, tested,
 * saved, replaced or deleted; the source moves only when a save says so;
 * and a failure of any kind leaves source, status and vault standing where
 * they stood. The provider itself is faked one layer down, in Go — these
 * tests state what the screen and the vault do with its answers.
 */
@OptIn(ExperimentalCoroutinesApi::class)
class DirectSourceTest {
    private val direct = WeatherSource.Direct()

    private fun viewModel(
        fake: TripViewModelTest.Fake,
        gate: TripViewModelTest.Gate,
        secrets: TripViewModelTest.Secrets,
        body: suspend kotlinx.coroutines.test.TestScope.(TripViewModel, TripViewModelTest.Fake) -> Unit,
    ) {
        val dispatcher = StandardTestDispatcher()
        runTest(dispatcher) {
            val model = TripViewModel(fake, gate, secrets, secrets, "/data/weather", "/data/routes", backgroundScope, dispatcher)
            runCurrent()
            body(model, fake)
        }
    }

    private fun directGate(key: String? = null): Pair<TripViewModelTest.Gate, TripViewModelTest.Secrets> {
        val secrets = TripViewModelTest.Secrets()
        if (key != null) secrets.keys[SettingsStore.DIRECT_BASE] = key
        return TripViewModelTest.Gate(sourceKind = SettingsStore.KIND_DIRECT) to secrets
    }

    @Test
    fun `a saved direct source is confirmed, named, and its refresh carries the saved key`() {
        val (gate, secrets) = directGate("knmi-key-1")
        val fake = TripViewModelTest.Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            assertTrue("choosing direct mode was itself the confirmation", model.state.value.confirmed)
            assertEquals(direct, model.state.value.source)
            model.refresh()
            runCurrent()
            val asked = fake.calls.filter { it.startsWith("refreshDirect(") }
            assertEquals("direct mode refreshes directly and never through the cache call", 1, asked.size)
            assertTrue(fake.calls.none { it.startsWith("refresh(") })
            val request = JSONObject(asked[0].removePrefix("refreshDirect(").removeSuffix(")"))
            assertEquals(SettingsStore.DIRECT_BASE, request.getString("base"))
            assertEquals("knmi-key-1", request.getString("key"))
            assertFalse("a provider refresh carries no cache credential", request.has("password"))
            val blocked = request.getJSONArray("blockHosts")
            assertTrue("the refresh names the device's own RainVector service as unreachable",
                (0 until blocked.length()).any { blocked.getString(it) == "cache.rainvector.fancydomain.eu" })
            assertTrue("the vault was asked for the key at the moment of the call",
                secrets.calls.contains("apiKey(${SettingsStore.DIRECT_BASE})"))
        }
    }

    @Test
    fun `the saved key is known to the screen before the editor opens`() {
        val (gate, secrets) = directGate("knmi-key-1")
        viewModel(TripViewModelTest.Fake(), gate, secrets) { model, _ ->
            assertTrue(model.state.value.hasSavedKey)
        }
    }

    @Test
    fun `drafting a key moves nothing and testing it asks the provider once`() {
        val fake = TripViewModelTest.Fake()
        viewModel(fake, TripViewModelTest.Gate(hostedConfirmed = true), TripViewModelTest.Secrets()) { model, _ ->
            model.startDirectSetup()
            model.setDraftKey("typed-key")
            runCurrent()
            assertEquals("the draft is not the source", WeatherSource.Hosted(SettingsStore.HOSTED_BASE), model.state.value.source)
            assertTrue(fake.calls.none { it.startsWith("refresh") })
            model.testKey()
            runCurrent()
            val asked = fake.calls.filter { it.startsWith("testKNMI(") }
            assertEquals("one bounded question to the provider", 1, asked.size)
            val request = JSONObject(asked[0].removePrefix("testKNMI(").removeSuffix(")"))
            assertEquals("typed-key", request.getString("key"))
            val check = model.state.value.keyCheck as ConnectionState.Done
            assertEquals("ok", check.status)
            assertTrue("the ok answer names the newest forecast file",
                check.message?.startsWith("RAD_NL25_RAC_FM_") == true)
            assertTrue("a test installed nothing", fake.calls.none { it.startsWith("refresh") })
        }
    }

    @Test
    fun `testing an empty field with nothing saved answers credential without asking`() {
        val fake = TripViewModelTest.Fake()
        viewModel(fake, TripViewModelTest.Gate(hostedConfirmed = true), TripViewModelTest.Secrets()) { model, _ ->
            model.startDirectSetup()
            model.testKey()
            runCurrent()
            val check = model.state.value.keyCheck as ConnectionState.Done
            assertEquals("failed", check.status)
            assertEquals("credential", check.kind)
            assertTrue(fake.calls.none { it.startsWith("testKNMI(") })
        }
    }

    @Test
    fun `saving a typed key stores it in the vault alone and switches the source`() {
        val fake = TripViewModelTest.Fake()
        val secrets = TripViewModelTest.Secrets()
        val gate = TripViewModelTest.Gate(hostedConfirmed = true)
        viewModel(fake, gate, secrets) { model, _ ->
            model.startDirectSetup()
            model.setDraftKey("typed-key")
            model.saveDirectSource()
            runCurrent()
            assertEquals("typed-key", secrets.keys[SettingsStore.DIRECT_BASE])
            assertEquals("save-key(${SettingsStore.DIRECT_BASE})", secrets.calls.last())
            assertEquals(SettingsStore.KIND_DIRECT, gate.sourceKind)
            assertEquals(direct, model.state.value.source)
            assertEquals("the typed key leaves the state as the save completes", "", model.state.value.draftKey)
            assertTrue("saving is not refreshing", fake.calls.none { it.startsWith("refreshDirect(") })
        }
    }

    @Test
    fun `saving a blank field keeps the saved key and a keyless save switches nothing`() {
        val (gate, secrets) = directGate("knmi-key-1")
        viewModel(TripViewModelTest.Fake(), gate, secrets) { model, _ ->
            model.setDraftKey("")
            model.saveDirectSource()
            runCurrent()
            assertEquals("the saved key stands untouched", "knmi-key-1", secrets.keys[SettingsStore.DIRECT_BASE])
            assertEquals(direct, model.state.value.source)
            assertTrue(secrets.calls.none { it.startsWith("clear-key") })
        }
        val fake = TripViewModelTest.Fake()
        val bare = TripViewModelTest.Secrets()
        val hosted = TripViewModelTest.Gate(hostedConfirmed = true)
        viewModel(fake, hosted, bare) { model, _ ->
            model.startDirectSetup()
            model.saveDirectSource()
            runCurrent()
            assertNotNull("a source with no key behind it is refused in words", model.state.value.error)
            assertEquals("nothing was switched", WeatherSource.Hosted(SettingsStore.HOSTED_BASE), model.state.value.source)
            assertEquals(SettingsStore.KIND_HOSTED, hosted.sourceKind)
            assertTrue(bare.keys.isEmpty())
        }
    }

    @Test
    fun `replacing a key saves over it and deleting is the explicit button`() {
        val (gate, secrets) = directGate("knmi-key-1")
        viewModel(TripViewModelTest.Fake(), gate, secrets) { model, _ ->
            model.startDirectSetup()
            model.setDraftKey("knmi-key-2")
            model.saveDirectSource()
            runCurrent()
            assertEquals("knmi-key-2", secrets.keys[SettingsStore.DIRECT_BASE])
            assertTrue("replacement is a save, not a delete and a save", secrets.calls.none { it.startsWith("clear-key") })
            model.clearDirectKey()
            runCurrent()
            assertTrue(secrets.keys.isEmpty())
            assertFalse(model.state.value.hasSavedKey)
            assertEquals("deleting a key moves no source", direct, model.state.value.source)
        }
    }

    @Test
    fun `a deleted key makes the next refresh answer credential with the source still direct`() {
        val (gate, secrets) = directGate("knmi-key-1")
        val fake = TripViewModelTest.Fake()
        fake.refreshDirect = """{"status":"failed","kind":"credential","message":"Direct refresh needs your KNMI Open Data key, which this device no longer holds."}"""
        viewModel(fake, gate, secrets) { model, _ ->
            model.clearDirectKey()
            runCurrent()
            model.refresh()
            runCurrent()
            val asked = fake.calls.filter { it.startsWith("refreshDirect(") }
            assertEquals(1, asked.size)
            val request = JSONObject(asked[0].removePrefix("refreshDirect(").removeSuffix(")"))
            assertFalse("with the vault empty no key field is sent", request.has("key"))
            val done = model.state.value.refresh as RefreshState.Done
            assertEquals("credential", done.kind)
            assertEquals("no failure, of any kind, moves the source", direct, model.state.value.source)
            assertTrue("the status after the failure asks the same source",
                fake.calls.filter { it.startsWith("status(") }.all { it.contains(SettingsStore.DIRECT_BASE) })
            assertTrue("the hosted service appears only as a host to refuse, never as an address dialed",
                fake.calls.none { Regex("\"base\":\"[^\"]*cache\\.rainvector\\.org").containsMatchIn(it) })
        }
    }

    @Test
    fun `deleting the key retires the saved key verdict`() {
        val (gate, secrets) = directGate("knmi-key-1")
        val fake = TripViewModelTest.Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            model.startDirectSetup()
            model.testKey()
            runCurrent()
            assertTrue(model.state.value.keyCheck is ConnectionState.Done)
            model.clearDirectKey()
            runCurrent()
            assertEquals("a verdict about a deleted key states nothing",
                ConnectionState.Idle, model.state.value.keyCheck)
            assertFalse(model.state.value.hasSavedKey)
        }
    }

    @Test
    fun `a deletion while a key test is in flight retires its answer`() {
        val (gate, secrets) = directGate("knmi-key-1")
        val fake = TripViewModelTest.Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            model.startDirectSetup()
            runCurrent()
            // The vault empties while the provider is still answering the
            // blank-field question about it: the answer arrives for a key
            // that no longer exists, and states nothing.
            fake.onKNMITest = { secrets.keys.remove(SettingsStore.DIRECT_BASE) }
            model.testKey()
            runCurrent()
            assertEquals(ConnectionState.Idle, model.state.value.keyCheck)
            assertTrue(fake.calls.any { it.startsWith("testKNMI(") })
        }
    }

    @Test
    fun `typing a draft after an empty tap retires the nothing-was-given answer`() {
        val (gate, secrets) = directGate()
        val fake = TripViewModelTest.Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            model.startDirectSetup()
            runCurrent()
            model.testKey()
            model.setDraftKey("knmi-typed")
            runCurrent()
            assertEquals("the field holds a key now, so the nothing-was-given answer is stale",
                ConnectionState.Idle, model.state.value.keyCheck)
            assertTrue("with no key anywhere the provider was asked nothing",
                fake.calls.none { it.startsWith("testKNMI(") })
        }
    }

    @Test
    fun `a queued key test answers the draft that was tapped, not one typed after`() {
        val (gate, secrets) = directGate()
        val fake = TripViewModelTest.Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            model.startDirectSetup()
            model.setDraftKey("knmi-draft")
            model.testKey()
            model.setDraftKey("knmi-draft-2")
            runCurrent()
            val asked = fake.calls.filter { it.startsWith("testKNMI(") }
            assertEquals(1, asked.size)
            val request = JSONObject(asked[0].removePrefix("testKNMI(").removeSuffix(")"))
            assertEquals("the provider is asked about the tapped draft", "knmi-draft", request.getString("key"))
            assertEquals("the field moved before the question ran, so the answer states nothing",
                ConnectionState.Idle, model.state.value.keyCheck)
        }
    }

    @Test
    fun `a deletion while a failing key test is in flight retires its failure too`() {
        val (gate, secrets) = directGate("knmi-key-1")
        val fake = TripViewModelTest.Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            model.startDirectSetup()
            runCurrent()
            fake.knmiDown = { secrets.keys.remove(SettingsStore.DIRECT_BASE) }
            model.testKey()
            runCurrent()
            assertEquals("an error about a key the vault no longer holds states nothing",
                ConnectionState.Idle, model.state.value.keyCheck)
        }
    }

    @Test
    fun `a replaced key retires the old key verdict that is still in flight`() {
        val (gate, secrets) = directGate("knmi-key-1")
        val fake = TripViewModelTest.Fake()
        viewModel(fake, gate, secrets) { model, _ ->
            model.startDirectSetup()
            runCurrent()
            // An "accepted" verdict belongs to the one secret the provider
            // answered: a different key saved mid-flight cannot inherit
            // the old key's stamp of approval.
            fake.onKNMITest = { secrets.keys[SettingsStore.DIRECT_BASE] = "knmi-key-2" }
            model.testKey()
            runCurrent()
            assertEquals(ConnectionState.Idle, model.state.value.keyCheck)
        }
    }

    @Test
    fun `the self-hosted editor refuses the KNMI endpoint in both of its actions`() {
        val fake = TripViewModelTest.Fake()
        fake.validate = """{"ok":true,"canonical":"${SettingsStore.DIRECT_BASE}"}"""
        val secrets = TripViewModelTest.Secrets()
        val gate = TripViewModelTest.Gate(hostedConfirmed = true)
        viewModel(fake, gate, secrets) { model, _ ->
            model.startCacheSetup()
            model.setDraftBase("https://api.dataplatform.knmi.nl")
            runCurrent()
            assertEquals(SettingsStore.DIRECT_BASE, model.state.value.validatedDraftBase)
            model.testConnection()
            runCurrent()
            val done = model.state.value.connection as ConnectionState.Done
            assertEquals("failed", done.status)
            assertEquals("address", done.kind)
            assertTrue("the password never goes there", fake.calls.none { it.startsWith("test(") })
            model.savePrivateSource()
            runCurrent()
            assertNotNull(model.state.value.error)
            assertEquals(SettingsStore.KIND_HOSTED, gate.sourceKind)
            assertTrue("no credential was saved for the provider's address", secrets.saved.isEmpty())
            // The formal spelling is the same endpoint: a host guard that
            // stopped one must stop the other (issue #18 criterion 3).
            fake.validate = """{"ok":true,"canonical":"https://api.dataplatform.knmi.nl."}"""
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
}

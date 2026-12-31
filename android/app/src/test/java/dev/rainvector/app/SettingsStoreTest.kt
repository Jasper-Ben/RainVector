// SPDX-License-Identifier: MIT
package dev.rainvector.app

import android.content.SharedPreferences
import java.lang.reflect.Proxy
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.test.StandardTestDispatcher
import kotlinx.coroutines.test.runCurrent
import kotlinx.coroutines.test.runTest
import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Test

@OptIn(ExperimentalCoroutinesApi::class)
class SettingsStoreTest {
    // A preference file shared by store instances, without an Android device.
    private fun preferences(vararg initial: Pair<String, Any>): SharedPreferences {
        val values = initial.toMap().toMutableMap()
        val editor = Proxy.newProxyInstance(
            SharedPreferences.Editor::class.java.classLoader,
            arrayOf(SharedPreferences.Editor::class.java),
        ) { proxy, method, args ->
            when (method.name) {
                "putString" -> { values[args!![0] as String] = args[1] as String; proxy }
                "remove" -> { values.remove(args!![0] as String); proxy }
                "apply" -> null
                else -> error("unexpected editor operation: ${method.name}")
            }
        } as SharedPreferences.Editor
        return Proxy.newProxyInstance(
            SharedPreferences::class.java.classLoader,
            arrayOf(SharedPreferences::class.java),
        ) { _, method, args ->
            when (method.name) {
                "contains" -> values.containsKey(args!![0] as String)
                "getString", "getBoolean" -> values[args!![0] as String] ?: args[1]
                "edit" -> editor
                else -> error("unexpected preference operation: ${method.name}")
            }
        } as SharedPreferences
    }

    @Test
    fun `old confirmation cannot authorize the new address`() = runTest {
        val prefs = preferences("hosted_confirmed" to true)
        val gate = SettingsStore(prefs)
        val fake = TripViewModelTest.Fake()
        val secrets = TripViewModelTest.Secrets()
        val dispatcher = StandardTestDispatcher(testScheduler)
        val model = TripViewModel(fake, gate, secrets, "/data/weather", "/data/routes", backgroundScope, dispatcher)
        runCurrent()

        assertEquals("https://cache.rainvector.fancydomain.eu", model.state.value.hostedBase)
        assertFalse("old consent must not carry over", model.state.value.confirmed)
        model.refresh()
        runCurrent()
        assertTrue("nothing is contacted before reconfirmation", fake.calls.none { it.startsWith("refresh(") })

        model.confirmHosted()
        model.refresh()
        runCurrent()
        val request = fake.calls.last { it.startsWith("refresh(") }.removePrefix("refresh(").removeSuffix(")")
        assertEquals("https://cache.rainvector.fancydomain.eu", JSONObject(request).getString("base"))
        assertTrue("confirmation survives reopening", SettingsStore(prefs).hostedConfirmed)
    }

    @Test
    fun `confirmation applies only to the address that was accepted`() {
        val other = preferences("hosted_confirmed_base" to "https://cache.rainvector.org")
        assertFalse(SettingsStore(other).hostedConfirmed)

        val current = preferences("hosted_confirmed_base" to "https://cache.rainvector.fancydomain.eu")
        val gate = SettingsStore(current)
        assertTrue(gate.hostedConfirmed)
        gate.hostedConfirmed = false
        assertFalse(SettingsStore(current).hostedConfirmed)
    }

    @Test
    fun `the appearance choice survives a reopening and unknown spellings follow the system`() {
        val prefs = preferences()
        assertEquals(SettingsStore.APPEARANCE_SYSTEM, SettingsStore(prefs).appearance)
        SettingsStore(prefs).appearance = SettingsStore.APPEARANCE_DARK
        assertEquals(SettingsStore.APPEARANCE_DARK, SettingsStore(prefs).appearance)
        assertEquals(Appearance.Dark, Appearance.parse(SettingsStore(prefs).appearance))
        // A value this build does not know names no appearance: the device's
        // own schedule answers, as it did before anyone chose (issue #43 criterion 6).
        assertEquals(Appearance.System, Appearance.parse("sepia"))
    }

    @Test
    fun `legacy confirmation migration preserves a private source`() = runTest {
        val dispatcher = StandardTestDispatcher(testScheduler)
        val gate = SettingsStore(preferences(
            "hosted_confirmed" to true,
            "source_kind" to SettingsStore.KIND_CACHE,
            "cache_base" to "https://private.example/",
        ))
        val fake = TripViewModelTest.Fake()
        val secrets = TripViewModelTest.Secrets()
        val model = TripViewModel(fake, gate, secrets, "/data/weather", "/data/routes", backgroundScope, dispatcher)
        runCurrent()
        assertTrue("the saved private choice remains confirmed", model.state.value.confirmed)
        assertEquals(WeatherSource.SelfHosted("https://private.example/"), model.state.value.source)
        assertTrue("starting the app contacts no weather source", fake.calls.none { it.startsWith("refresh") })
    }
}

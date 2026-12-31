// SPDX-License-Identifier: MIT
package dev.rainvector.app

import org.junit.Assert.*
import org.junit.Test
import java.io.File

/**
 * The manifest is the privacy claim a reviewer can check without running
 * anything: a Google-free build with no location permission, nothing
 * proprietary, and no cleartext. This test reads the file that ships, so a
 * regression fails CI rather than a user's expectations.
 */
class ManifestPolicyTest {
    private val manifest = File("src/main/AndroidManifest.xml").readText()

    @Test
    fun `no location permission is even requested`() {
        assertFalse(manifest.contains("ACCESS_FINE_LOCATION"))
        assertFalse(manifest.contains("ACCESS_COARSE_LOCATION"))
        assertFalse(manifest.contains("ACCESS_BACKGROUND_LOCATION"))
    }

    @Test
    fun `no proprietary Google libraries appear anywhere`() {
        assertFalse(manifest.contains("com.google.android.gms"))
        assertFalse(manifest.contains("play-services"))
    }

    @Test
    fun `the theme follows the device day or night and keeps bar-icon contrast`() {
        // The screen consumes the system bars through a scaffold, and the
        // bars' icons must follow whichever half of the day the device is
        // in (issue #42 criterion 5). The first-frame theme is where that
        // promise starts, before Compose settles, so it is checked as
        // strictly as the manifest.
        assertTrue(manifest.contains("android:theme=\"@style/Theme.RainVector\""))
        val day = File("src/main/res/values/themes.xml").readText()
        val night = File("src/main/res/values-night/themes.xml").readText()
        assertTrue("day is a light Material theme", day.contains("Theme.Material.Light.NoActionBar"))
        assertTrue("day puts dark icons on the light bars", day.contains("windowLightStatusBar\">true"))
        assertTrue("night is a dark Material theme", night.contains("\"@android:style/Theme.Material.NoActionBar\""))
        assertFalse("night must not claim light bars", night.contains("windowLightStatusBar\">true"))
        assertTrue("night puts light icons on the dark bars", night.contains("windowLightStatusBar\">false"))
    }

    @Test
    fun `no interface string is composed in interface code`() {
        // The screen's sentences live in res/values/strings.xml (issue #42
        // criterion 4); what remains in the UI sources is names of data,
        // parameters, and layout — never a sentence typed at a Text call.
        for (source in listOf("TripScreen.kt", "ScreenCopy.kt")) {
            val text = File("src/main/java/dev/rainvector/app/$source").readText()
            assertFalse(
                "$source composes an interface string in code",
                Regex("Text\\s*\\(\\s*\"").containsMatchIn(text),
            )
        }
    }

    @Test
    fun `the only network surface is an explicit one`() {
        assertTrue(manifest.contains("android.permission.INTERNET"))
        assertFalse(manifest.contains("usesCleartextTraffic=\"true\""))
        // Presence, not absence: allowBackup defaults to true, so a manifest
        // that merely stops mentioning it would ship saved routes and the
        // hosted choice off-device through cloud backup (DESIGN.md 7.1,
        // issue #16 criterion 2, issue #1 story 42).
        assertTrue("cloud backup would ship weather, routes and settings off-device",
            manifest.contains("android:allowBackup=\"false\""))
    }
}

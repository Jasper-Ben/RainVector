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

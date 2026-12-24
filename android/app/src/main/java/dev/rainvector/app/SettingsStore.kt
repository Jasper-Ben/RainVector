// SPDX-License-Identifier: MIT
package dev.rainvector.app

import android.content.Context

/**
 * The one decision that unlocks the network. Nothing is contacted until the
 * traveler confirms this screen: the address is shown and stored, but no
 * request path reads it on its own initiative (DESIGN.md 4.3; issue #14
 * criterion 1). This preview ships no account and no telemetry, so the
 * hosted choice is a plain, app-private preference — the only credential
 * paths (Keystore-backed) arrive with self-hosted and direct modes (#17, #18).
 */
class SettingsStore(context: Context) : ConfirmationGate {
    private val prefs = context.getSharedPreferences("rainvector", Context.MODE_PRIVATE)

    override var hostedConfirmed: Boolean
        get() = prefs.getBoolean("hosted_confirmed", false)
        set(value) = prefs.edit().putBoolean("hosted_confirmed", value).apply()

    companion object {
        // The address the hosted cache will have. It is a constant in a
        // cache-only preview (a self-hosted URL that can be typed in is #17);
        // the confirmation screen shows exactly this string, so what the app
        // may contact is what the traveler was shown.
        const val HOSTED_BASE = "https://cache.rainvector.org"
    }
}

/**
 * The gate as the ViewModel sees it: the store on a device, a remembered
 * boolean in a JVM test. The rule under test is the ViewModel's refusal, not
 * SharedPreferences'.
 */
interface ConfirmationGate {
    var hostedConfirmed: Boolean
}

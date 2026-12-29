// SPDX-License-Identifier: MIT
package dev.rainvector.app

import android.content.Context
import android.content.SharedPreferences

/**
 * The decisions that say which weather source this device may speak to.
 * Nothing is contacted until the traveler has made one: the hosted address
 * is a constant shown on a confirmation screen, and a self-hosted address is a
 * string the traveler typed and saved — no request path reads either on its
 * own initiative (DESIGN.md 4.3; issue #14 criterion 1). What the traveler
 * is *shown* is never what is contacted: an edited draft changes nothing
 * until it is saved (issue #17 criterion 1).
 *
 * The credentials never live here: they belong to the Keystore-backed
 * store in SecretStore.kt, and what this file can say about them is only
 * which address they belong to (issue #1 story 42).
 */
class SettingsStore internal constructor(private val prefs: SharedPreferences) : ConfirmationGate {
    constructor(context: Context) : this(context.getSharedPreferences("rainvector", Context.MODE_PRIVATE))

    init {
        // The old boolean did not record which address was confirmed. It
        // cannot authorize this address, or any future replacement.
        if (prefs.contains("hosted_confirmed")) prefs.edit().remove("hosted_confirmed").apply()
    }

    override var hostedConfirmed: Boolean
        get() = prefs.getString("hosted_confirmed_base", null) == HOSTED_BASE
        set(value) {
            val edit = prefs.edit()
            if (value) edit.putString("hosted_confirmed_base", HOSTED_BASE)
            else edit.remove("hosted_confirmed_base")
            edit.apply()
        }

    override var sourceKind: String
        get() = prefs.getString("source_kind", KIND_HOSTED) ?: KIND_HOSTED
        set(value) = prefs.edit().putString("source_kind", value).apply()

    // The canonical spelling ValidateCacheAddress returned, so the saved
    // source and the directory's records and the credential's scope all
    // name one mount rather than three spellings of it (issue #1 story 40).
    override var cacheBase: String
        get() = prefs.getString("cache_base", "") ?: ""
        set(value) = prefs.edit().putString("cache_base", value).apply()

    companion object {
        const val KIND_HOSTED = "hosted"
        const val KIND_CACHE = "cache"

        /** The provider's own API host, named here for one purpose only: so
         *  the cache editor can refuse to aim a cache password at it (issue
         *  #18 criterion 3, kept by issue #52). Nothing else in the app
         *  speaks to it — the phone contacts no provider API at all, only
         *  the RainVector cache it was pointed at. */
        const val PROVIDER_API_HOST = "api.dataplatform.knmi.nl"

        // The address the hosted cache will have. It is a constant in a
        // preview whose hosted mode is the only source a traveler has
        // confirmed; a self-hosted cache is configured, not built in (#17) —
        // the confirmation screen shows exactly this string, so what the
        // app may contact is what the traveler was shown.
        const val HOSTED_BASE = "https://cache.rainvector.fancydomain.eu"
    }
}

/** Which of the two caches the traveler last chose, and the saved private
 *  address: KIND_HOSTED the confirmation screen's constant, KIND_CACHE an
 *  address typed and saved, which is what cacheBase records. A device
 *  remembers the choice; it never decides one by itself. */
interface SourceChoice {
    var sourceKind: String
    var cacheBase: String
}

/**
 * The gate as the ViewModel sees it: the store on a device, two remembered
 * values in a JVM test. The rule under test is the ViewModel's refusal, not
 * SharedPreferences'. Which source was chosen travels with the hosted
 * confirmation: the gate knows both what was confirmed and what was last
 * chosen (issue #17 criterion 1).
 */
interface ConfirmationGate : SourceChoice {
    var hostedConfirmed: Boolean
}

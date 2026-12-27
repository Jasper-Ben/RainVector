// SPDX-License-Identifier: MIT
package dev.rainvector.app

import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import java.io.File
import java.security.KeyStore
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec
import org.json.JSONObject

/** The Basic Auth user and password a self-hosted cache's front door asks for
 *  (DESIGN.md 4.3; issue #1 story 36). It travels only inside the process
 *  that offers it, and only to the address it was saved for. */
data class Credential(val user: String, val password: String)

/**
 * What the app can do with private-cache credentials: look one up by the
 * address it belongs to, save it against that address, and delete it.
 * Credentials are scoped to a base because a password for one operator's
 * front door has no business being offered at another's
 * (issue #1 stories 36 and 38; ADR 0004).
 */
interface CredentialStore {
    fun credential(base: String): Credential?
    fun has(base: String): Boolean
    fun save(base: String, credential: Credential)
    fun clear(base: String)
}

/** What the app can do with a personal provider key — direct mode's KNMI
 *  Open Data key (DESIGN.md 4.3; issue #18 criterion 1). A key is one
 *  token, not a user and a password, and it is offered to one named host,
 *  so it is its own kind of secret on the vault rather than a password
 *  wearing a user name it will never be sent with. Like every secret here
 *  it belongs to an address and leaves no trace of its own in backups,
 *  logs or exports. */
interface ApiKeyStore {
    fun apiKey(base: String): String?
    fun hasKey(base: String): Boolean
    fun saveKey(base: String, key: String)
    fun clearKey(base: String)
}

/** The encryption the vault trusts for its whole content; the vault itself
 *  knows no crypto, which is what lets a JVM test drive it with a software
 *  key over the same code. */
interface CipherBox {
    fun encrypt(plain: ByteArray): ByteArray
    fun decrypt(blob: ByteArray): ByteArray
}

/**
 * The vault: one file holding the map from address to secret — a cache's
 * user and password, or direct mode's personal provider key, keyed by that
 * source's canonical base — encrypted as a whole and written atomically.
 * The file lives under noBackupFilesDir and the key under the Android
 * Keystore, so neither cloud backup nor a device-to-device export can carry
 * a password or a key off the device that learned it (issue #1 story 42,
 * issue #17 criterion 2, issue #18 criterion 1).
 *
 * A blob that will not decrypt — a factory-reset key, an edited byte — is
 * treated as the absence of credentials rather than as a crash: what the
 * device can no longer read it can no longer send to anyone either, and the
 * traveler is asked again. The file is removed with that verdict so the
 * question is not asked of a broken file forever.
 */
class SecretVault(private val file: File, private val box: CipherBox) : CredentialStore, ApiKeyStore {
    private companion object {
        // The same 12-byte IV every blob begins with; see KeystoreCipherBox.
        const val IV_BYTES = 12
    }

    override fun credential(base: String): Credential? = synchronized(this) {
        val one = read().optJSONObject(base) ?: return@synchronized null
        if (!one.has("password")) null
        else Credential(one.optString("user"), one.getString("password"))
    }

    // "A credential is saved here" means a user-password credential, and
    // says nothing about a key: the two are different secrets with
    // different editors, and the screens ask about each only its own way.
    override fun has(base: String): Boolean = credential(base) != null

    override fun save(base: String, credential: Credential) = synchronized(this) {
        val all = read()
        entry(all, base).put("user", credential.user).put("password", credential.password)
        write(all)
    }

    // Delete removes the credential and, with it, an entry that now states
    // nothing; a different kind of secret kept under the same address — a
    // key, say — is not this button's to touch.
    override fun clear(base: String) = synchronized(this) {
        val all = read()
        val one = all.optJSONObject(base) ?: return@synchronized
        one.remove("user")
        one.remove("password")
        if (one.length() == 0) all.remove(base)
        write(all)
    }

    override fun apiKey(base: String): String? = synchronized(this) {
        read().optJSONObject(base)?.optString("key")?.takeIf { it.isNotEmpty() }
    }

    override fun hasKey(base: String): Boolean = apiKey(base) != null

    override fun saveKey(base: String, key: String) = synchronized(this) {
        val all = read()
        entry(all, base).put("key", key)
        write(all)
    }

    // Delete removes the key and, with it, an entry that now states
    // nothing; whatever some other address's secrets hold is untouched.
    override fun clearKey(base: String) = synchronized(this) {
        val all = read()
        val one = all.optJSONObject(base) ?: return@synchronized
        one.remove("key")
        if (one.length() == 0) all.remove(base)
        write(all)
    }

    private fun entry(all: JSONObject, base: String): JSONObject {
        all.optJSONObject(base)?.let { return it }
        val one = JSONObject()
        all.put(base, one)
        return one
    }

    private fun read(): JSONObject {
        if (!file.exists()) return JSONObject()
        val blob = file.readBytes()
        // A blob shorter than the IV it must begin with cannot be one of
        // our ciphertexts — a truncated write, a zeroed page. It gets the
        // same verdict as one that fails the tag check, not a crash on the
        // way there.
        if (blob.size <= IV_BYTES) {
            if (blob.isNotEmpty()) file.delete()
            return JSONObject()
        }
        val plain = try {
            box.decrypt(blob)
        } catch (e: java.security.GeneralSecurityException) {
            file.delete()
            return JSONObject()
        }
        return try {
            val all = JSONObject(String(plain, Charsets.UTF_8))
            // Every value must be an entry-object; one that is not means
            // the bytes are not a vault we wrote, and a vault we cannot
            // read whole gets the one verdict: gone, not half-trusted.
            for (base in all.keys()) {
                if (all.optJSONObject(base) == null) throw org.json.JSONException("stored value is not an entry")
            }
            all
        } catch (e: org.json.JSONException) {
            file.delete()
            JSONObject()
        }
    }

    private fun write(all: JSONObject) {
        val staged = File(file.parentFile, file.name + ".part")
        staged.writeBytes(box.encrypt(all.toString().toByteArray(Charsets.UTF_8)))
        if (!staged.renameTo(file)) {
            staged.delete()
            throw java.io.IOException("the credential vault could not be replaced")
        }
    }
}

/**
 * The Keystore-backed box: a 256-bit AES key that never leaves the device's
 * Keystore (non-exportable, no authentication requirement, GCM), used with
 * a fresh random IV per write. This is the "app-private Keystore-backed
 * storage" of issue #17 criterion 2, built from the platform's own crypto
 * so the dependency graph grows nothing proprietary (issue #1 story 61).
 */
class KeystoreCipherBox(private val alias: String = "rainvector-cache-credentials") : CipherBox {
    private fun key(): SecretKey {
        val store = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        (store.getEntry(alias, null) as? KeyStore.SecretKeyEntry)?.let { return it.secretKey }
        val generator = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore")
        generator.init(
            KeyGenParameterSpec.Builder(
                alias,
                KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT,
            )
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setKeySize(256)
                .setRandomizedEncryptionRequired(true)
                .build(),
        )
        return generator.generateKey()
    }

    override fun encrypt(plain: ByteArray): ByteArray {
        val cipher = Cipher.getInstance(TRANSFORMATION)
        cipher.init(Cipher.ENCRYPT_MODE, key())
        // The Keystore hands back the IV it chose; randomized encryption is
        // the platform's own requirement, not this box's arrangement.
        return cipher.iv + cipher.doFinal(plain)
    }

    override fun decrypt(blob: ByteArray): ByteArray {
        val cipher = Cipher.getInstance(TRANSFORMATION)
        cipher.init(
            Cipher.DECRYPT_MODE,
            key(),
            GCMParameterSpec(TAG_BITS, blob, 0, IV_BYTES),
        )
        return cipher.doFinal(blob, IV_BYTES, blob.size - IV_BYTES)
    }

    private companion object {
        const val TRANSFORMATION = "AES/GCM/NoPadding"
        const val IV_BYTES = 12
        const val TAG_BITS = 128
    }
}

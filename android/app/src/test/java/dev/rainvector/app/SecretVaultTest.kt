// SPDX-License-Identifier: MIT
package dev.rainvector.app

import org.junit.Assert.*
import org.junit.Test
import java.io.File
import javax.crypto.AEADBadTagException
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.spec.GCMParameterSpec

/**
 * The vault's rules, driven over the same code the device runs, with a
 * software AES key standing in for the Keystore one: what is stored stays
 * stored per address, what is written is never readable as plaintext, and a
 * blob that no longer proves itself reads as no credentials at all — never
 * as somebody else's (issue #17 criterion 2; issue #1 story 42). The
 * Keystore wiring itself is the one-line box in SecretStore.kt, whose
 * properties — non-exportable, app-private, outside every backup set —
 * belong to the platform and are stated there.
 */
private class SoftwareAesBox : CipherBox {
    private val key = KeyGenerator.getInstance("AES").apply { init(256) }.generateKey()

    override fun encrypt(plain: ByteArray): ByteArray {
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.ENCRYPT_MODE, key)
        return cipher.iv + cipher.doFinal(plain)
    }

    override fun decrypt(blob: ByteArray): ByteArray {
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.DECRYPT_MODE, key, GCMParameterSpec(128, blob, 0, 12))
        return cipher.doFinal(blob, 12, blob.size - 12)
    }
}

class SecretVaultTest {
    // A device has one Keystore key for the app's lifetime; a fixture holds
    // its one software key for the test's lifetime, and every vault opened
    // in the test reads through that same key.
    private class Device {
        val dir: File = kotlin.io.path.createTempDirectory("rvault").toFile().also { it.deleteOnExit() }
        val box = SoftwareAesBox()
        val file = File(dir, "cache-credentials.bin")
        fun vault(): SecretVault = SecretVault(file, box)
    }

    private fun device(): Device = Device()

    @Test
    fun `credentials survive a save and a fresh vault over the same file`() {
        val device = device()
        val vault = device.vault()
        vault.save("https://a.example/", Credential("cyclist", "rain-gates"))
        assertEquals(Credential("cyclist", "rain-gates"), vault.credential("https://a.example/"))
        assertTrue(vault.has("https://a.example/"))

        // A second vault over the same file and key is what reopening the
        // app is: the save outlives the session that made it.
        val reopened = device.vault()
        assertEquals(Credential("cyclist", "rain-gates"), reopened.credential("https://a.example/"))
    }

    @Test
    fun `the file never holds the password it stores`() {
        val device = device()
        val vault = device.vault()
        vault.save("https://a.example/", Credential("cyclist", "rain-gates-hunter2"))
        val bytes = device.file.readBytes()
        val asText = String(bytes, Charsets.ISO_8859_1)
        assertFalse("the vault file carries the plaintext password", asText.contains("rain-gates-hunter2"))
        assertFalse("the vault file carries the user name in the clear", asText.contains("cyclist"))
    }

    @Test
    fun `a tampered vault reads as no credentials, not as anyone's`() {
        val device = device()
        val vault = device.vault()
        vault.save("https://a.example/", Credential("cyclist", "rain-gates"))
        val file = device.file
        val blob = file.readBytes()
        // One bit out of the ciphertext and the authentication tag fails —
        // the same failure a factory-reset Keystore key produces.
        blob[blob.size - 1] = (blob[blob.size - 1] + 1).toByte()
        file.writeBytes(blob)

        val reopened = device.vault()
        assertFalse(reopened.has("https://a.example/"))
        assertNull(reopened.credential("https://a.example/"))
        assertFalse("the unreadable file is not kept around", file.exists())
    }

    @Test
    fun `credentials are scoped to the address they were saved for`() {
        val vault = device().vault()
        vault.save("https://a.example/", Credential("cyclist", "rain-gates"))
        assertNull(vault.credential("https://b.example/"))
        assertFalse(vault.has("https://b.example/"))
    }

    @Test
    fun `replace overwrites and delete removes, for that address alone`() {
        val vault = device().vault()
        vault.save("https://a.example/", Credential("cyclist", "old"))
        vault.save("https://b.example/", Credential("other", "kept"))
        vault.save("https://a.example/", Credential("cyclist", "new"))
        assertEquals("new", vault.credential("https://a.example/")?.password)
        assertEquals("kept", vault.credential("https://b.example/")?.password)
        vault.clear("https://a.example/")
        assertFalse(vault.has("https://a.example/"))
        assertTrue(vault.has("https://b.example/"))
    }

    @Test
    fun `a file too short to hold an IV reads as no credentials`() {
        val device = device()
        device.vault().save("https://a.example/", Credential("cyclist", "rain-gates"))
        val bytes = device.file.readBytes()
        // A write that died halfway leaves fewer bytes than every honest
        // blob begins with; that is unreadable, not an IllegalArgumentException.
        device.file.writeBytes(bytes.copyOf(8))
        val reopened = device.vault()
        assertFalse(reopened.has("https://a.example/"))
        assertFalse("the unreadable file is not kept around", device.file.exists())
    }

    @Test
    fun `a box that cannot open its own output keeps the vault empty`() {
        // A CipherBox whose key rotated — the Keystore after a factory
        // reset — fails with a GeneralSecurityException; the vault must
        // treat that exactly like a tampered blob.
        val device = device()
        device.vault().save("https://a.example/", Credential("cyclist", "rain-gates"))
        val reopened = SecretVault(device.file, object : CipherBox {
            override fun encrypt(plain: ByteArray) = plain
            override fun decrypt(blob: ByteArray): ByteArray = throw AEADBadTagException("the key is gone")
        })
        assertFalse(reopened.has("https://a.example/"))
    }
}

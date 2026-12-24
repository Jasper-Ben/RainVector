// SPDX-License-Identifier: MIT
package dev.rainvector.app

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import java.io.ByteArrayInputStream

/** The picker's bounded read, on the plain JVM as on the device. */
class ReadBoundedTest {
    @Test
    fun `a small stream arrives whole`() {
        val bytes = ByteArray(200_000) { (it % 251).toByte() }
        assertArrayEquals(bytes, readBounded(ByteArrayInputStream(bytes), 1L shl 30))
    }

    @Test
    fun `an oversized stream is rejected by name`() {
        val big = ByteArray(2 shl 20)
        try {
            readBounded(ByteArrayInputStream(big), 1L shl 20)
            fail("a file over the limit must not be accepted")
        } catch (e: IllegalArgumentException) {
            assertTrue(e.message!!.contains("MiB"))
        }
    }
}

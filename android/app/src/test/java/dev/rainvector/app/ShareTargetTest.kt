// SPDX-License-Identifier: MIT
package dev.rainvector.app

import android.content.ContentProvider
import android.content.Intent
import android.database.Cursor
import android.database.MatrixCursor
import android.net.Uri
import android.os.Bundle
import android.os.ParcelFileDescriptor
import android.os.Parcelable
import android.provider.OpenableColumns
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.Assert.assertThrows
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.annotation.Config
import java.io.File

/**
 * "RainVector appears in the share sheet for a GPX file and in the list of
 * apps that can open a route file" is a fact about the manifest's filters
 * exactly as a device's package manager reads them (issue #45 criterion 1),
 * so it is checked here against the merged manifest Robolectric loads — the
 * same one a device would compile. The match is the platform's own intent
 * matching; a file's name enters it nowhere.
 */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
class ShareTargetTest {
    /** The sending app's half of the exchange: a provider that names its
     *  file and hands over its bytes. */
    class ArrivingFilesProvider : ContentProvider() {
        override fun onCreate() = true
        override fun openFile(uri: Uri, mode: String) =
            ParcelFileDescriptor.open(backingFile!!, ParcelFileDescriptor.MODE_READ_ONLY)
        override fun getType(uri: Uri) = "application/gpx+xml"
        override fun query(
            uri: Uri,
            projection: Array<String>?,
            selection: String?,
            selectionArgs: Array<String>?,
            sortOrder: String?,
        ): Cursor =
            MatrixCursor(arrayOf(OpenableColumns.DISPLAY_NAME), 1)
                .apply { addRow(arrayOf("named by its provider.gpx")) }
        override fun insert(uri: Uri, values: android.content.ContentValues?) =
            throw UnsupportedOperationException()
        override fun delete(uri: Uri, selection: String?, selectionArgs: Array<String>?) = 0
        override fun update(
            uri: Uri,
            values: android.content.ContentValues?,
            selection: String?,
            selectionArgs: Array<String>?,
        ) = 0
    }
    companion object {
        // Stands in for the sender's own storage, named to the provider
        // the way a real provider is handed the file it serves.
        var backingFile: File? = null
    }

    private val app get() = RuntimeEnvironment.getApplication()

    private fun resolves(intent: Intent): Boolean =
        app.packageManager.queryIntentActivities(intent, 0)
            .any { it.activityInfo.packageName == app.packageName }

    @Test
    fun `a shared GPX finds this app by every type a sender may state`() {
        for (type in listOf("application/gpx+xml", "application/xml", "text/xml", "application/octet-stream")) {
            val share = Intent(Intent.ACTION_SEND).apply {
                this.type = type
                addCategory(Intent.CATEGORY_DEFAULT)
            }
            assertTrue("the share sheet must offer the app for $type", resolves(share))
        }
    }

    @Test
    fun `one file bundled as a multiple share still finds this app`() {
        val share = Intent(Intent.ACTION_SEND_MULTIPLE).apply {
            type = "application/gpx+xml"
            addCategory(Intent.CATEGORY_DEFAULT)
        }
        assertTrue(resolves(share))
    }

    @Test
    fun `opening a content file of the route types finds this app`() {
        val open = Intent(Intent.ACTION_VIEW).apply {
            setDataAndType(Uri.parse("content://sender.storage/files/1"), "application/gpx+xml")
            addCategory(Intent.CATEGORY_DEFAULT)
        }
        assertTrue(resolves(open))
    }

    /** The intent half of intake, classified the way the activity reads
     *  it (issue #45 criteria 1, 2 and 6): which door, which file, and the
     *  words a many-file share earns instead of one arriving in secret. The
     *  bytes and their reading belong to the view model's seam, where the
     *  no-network proof of issue #14 already lives. */
    @Test
    fun `every arriving intent shape is classified into one door and one file`() {
        val tooMany = intArrayOf(0)
        fun intake(intent: Intent) = MainActivity.arrivalOf(intent) { tooMany[0] += 1 }

        val share = Intent(Intent.ACTION_SEND).apply {
            type = "application/octet-stream"
            putExtra(Intent.EXTRA_STREAM, Uri.parse("content://osmand/route.gpx"))
        }
        val shared = intake(share)!!
        assertEquals(RouteArrival.Shared, shared.via)
        assertEquals("content://osmand/route.gpx", shared.uri.toString())

        val bundled = Intent(Intent.ACTION_SEND_MULTIPLE).apply {
            type = "application/gpx+xml"
            putParcelableArrayListExtra(
                Intent.EXTRA_STREAM,
                arrayListOf(Uri.parse("content://opentracks/tracks/GPX/1/track.gpx")),
            )
        }
        assertEquals(RouteArrival.Shared, intake(bundled)!!.via)

        val many = Intent(Intent.ACTION_SEND_MULTIPLE).apply {
            type = "application/gpx+xml"
            putParcelableArrayListExtra(
                Intent.EXTRA_STREAM,
                arrayListOf(Uri.parse("content://a/1.gpx"), Uri.parse("content://a/2.gpx")),
            )
        }
        assertNull("no file of many arrives in secret", intake(many))
        assertEquals("the share is stated as too many once", 1, tooMany[0])

        val open = Intent(Intent.ACTION_VIEW).apply {
            setDataAndType(Uri.parse("content://files/7"), "application/gpx+xml")
        }
        assertEquals(RouteArrival.Opened, intake(open)!!.via)

        assertNull("a launch is not an arrival", intake(Intent(Intent.ACTION_MAIN)))
    }

    /** An exported entry reads a sender's extras as data, not as casts:
     *  parcelables of the wrong kind are no arrival, never a crash
     *  (issue #45 criterion 3). */
    @Test
    fun `a parcelable that is not a file reads as no arrival`() {
        fun intake(intent: Intent) = MainActivity.arrivalOf(intent) { }

        val junk = Intent(Intent.ACTION_SEND).apply {
            type = "application/octet-stream"
            putExtra(Intent.EXTRA_STREAM, Bundle())
        }
        assertNull(intake(junk))

        val junkBundle = Intent(Intent.ACTION_SEND_MULTIPLE).apply {
            type = "application/gpx+xml"
            putExtra(Intent.EXTRA_STREAM, Bundle())
        }
        assertNull(intake(junkBundle))

        val junkItem = Intent(Intent.ACTION_SEND_MULTIPLE).apply {
            type = "application/gpx+xml"
            putParcelableArrayListExtra(Intent.EXTRA_STREAM, arrayListOf<Parcelable>(Bundle()))
        }
        assertNull(intake(junkItem))
    }

    /** The byte path of receiving, with nothing but the arriving URI as
     *  input: a real ContentResolver, a real provider, a real bounded
     *  read — the exchange the no-network claim rests on, run wherever
     *  the app's other offline claims are checked (issue #45 criteria 3
     *  and 4). */
    @Test
    fun `an arriving uri is read through the provider that names it, bounded while reading`() {
        val payload = "<gpx>the sender's own bytes</gpx>".toByteArray()
        val backing = File.createTempFile("arriving", ".gpx", app.cacheDir)
        backing.writeBytes(payload)
        backingFile = backing
        Robolectric.setupContentProvider(ArrivingFilesProvider::class.java, "share.test")
        val uri = Uri.parse("content://share.test/1")

        assertArrayEquals(payload, readReceivedRoute(app.contentResolver, uri, 32L shl 20))
        assertEquals("named by its provider.gpx", receivedRouteName(app.contentResolver, uri))
        assertThrows(IllegalArgumentException::class.java) {
            readReceivedRoute(app.contentResolver, uri, payload.size - 1L)
        }
    }

    @Test
    fun `a type no route travels as does not ask this app in`() {
        val share = Intent(Intent.ACTION_SEND).apply {
            type = "video/mp4"
            addCategory(Intent.CATEGORY_DEFAULT)
        }
        assertFalse("the app must not pose as a receiver of everything", resolves(share))
    }
}

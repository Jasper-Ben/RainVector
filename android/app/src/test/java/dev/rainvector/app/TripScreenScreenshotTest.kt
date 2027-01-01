// SPDX-License-Identifier: MIT
package dev.rainvector.app

import android.app.Application
import android.content.ComponentName
import android.graphics.Bitmap
import android.graphics.Canvas
import android.view.View
import androidx.activity.ComponentActivity
import androidx.compose.foundation.layout.Column
import androidx.compose.material3.MaterialTheme
import androidx.compose.ui.test.assertCountEquals
import androidx.compose.ui.test.assertIsDisplayed
import androidx.compose.ui.test.assertIsNotEnabled
import androidx.compose.ui.test.assertIsSelected
import androidx.compose.ui.test.assertTextEquals
import androidx.compose.ui.test.hasSetTextAction
import androidx.compose.ui.test.hasText
import androidx.compose.ui.test.onAllNodesWithText
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.test.junit4.createAndroidComposeRule
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performScrollTo
import androidx.compose.ui.test.performTextClearance
import androidx.compose.ui.test.performTextInput
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import org.junit.After
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.Shadows
import org.robolectric.annotation.Config
import org.robolectric.annotation.GraphicsMode
import java.io.File
import java.time.Clock
import java.time.Instant
import java.time.LocalDate
import java.time.LocalDateTime
import java.time.ZoneId
import org.junit.Assert.assertEquals
import java.time.temporal.ChronoUnit
import kotlin.io.path.createTempDirectory
import org.junit.Assert.assertTrue

/**
 * The screenshot harness (issue #39): compose the app's real screen on a
 * development machine with no emulator and no device, drive a tap through
 * it, and write a picture of the resulting frame where a reviewer can open
 * it. The seam is the highest one available — the screen composable itself,
 * driven through the same view-model and binding seam the whole Android
 * suite uses (a fake [RainvectorBackend] answers, so the screen renders the
 * app's own words and the harness renders nothing of its own).
 *
 * The assertion an image cannot make is made here: the frame that a tap
 * produced is the screen with its weather card, stated in the screen's own
 * words. The picture is for the human verdict; the pixel check below only
 * proves the harness drew a frame at all — a uniform image means nothing
 * rendered, which is the failure mode this prototype exists to catch.
 */
@RunWith(RobolectricTestRunner::class)
@GraphicsMode(GraphicsMode.Mode.NATIVE)
@Config(sdk = [35], qualifiers = "w411dp-h891dp-xhdpi", application = TripScreenScreenshotTest.HarnessApplication::class)
class TripScreenScreenshotTest {
    /**
     * The application the harness runs the screen in. Compose's test rule
     * launches its host activity by intent, and that intent resolves
     * against the manifest Robolectric reads — the app's merged manifest,
     * because AGP merges no test-only dependency's manifest
     * (robolectric/robolectric#4736). So instead of shipping
     * `ui-test-manifest`'s activity into a debug build, the harness
     * registers the host with the package manager when the application
     * starts, and no APK ever carries it.
     */
    class HarnessApplication : Application() {
        override fun onCreate() {
            super.onCreate()
            Shadows.shadowOf(packageManager)
                .addActivityIfNotPresent(ComponentName(packageName, ComponentActivity::class.java.name))
        }
    }

    @get:Rule
    val compose = createAndroidComposeRule<ComponentActivity>()

    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)

    private class MutableClock(
        var current: Instant,
        private val clockZone: ZoneId,
    ) : Clock() {
        override fun getZone(): ZoneId = clockZone
        override fun withZone(zone: ZoneId): Clock = MutableClock(current, zone)
        override fun instant(): Instant = current
    }

    @After
    fun tearDown() {
        scope.cancel()
    }

    @Test
    fun `forecast rows omit measured times when the model has none`() {
        val copy = ScreenCopy(compose.activity)
        val from = "2026-12-13T05:55:00Z"
        val to = "2026-12-13T06:00:00Z"
        compose.setContent {
            MaterialTheme {
                Column {
                    ProductBlock(copy, ProductInfo("nowcast", measuredFrom = from, measuredTo = to), live = false)
                    ProductBlock(copy, ProductInfo("longer-range"), live = false)
                }
            }
        }
        compose.onNodeWithText(compose.activity.getString(
            R.string.product_measured, copy.dateTime(from), copy.dateTime(to),
        )).assertExists()
        compose.onNodeWithText(compose.activity.getString(R.string.product_measured, "?", "?")).assertDoesNotExist()
    }

    @Test
    fun `weather shows a saved login read failure`() {
        val state = UiState(
            source = WeatherSource.SelfHosted("https://private.example/"),
            snapshotLoading = false,
            selectedCredentialReadFailed = true,
        )
        compose.setContent {
            MaterialTheme { SnapshotCard(state, onRefresh = {}, onSettings = {}) }
        }
        compose.onNodeWithText(compose.activity.getString(R.string.err_credential_read)).assertExists()
    }

    @Test
    fun `saved route actions show progress at their controls`() {
        val route = SavedRouteInfo("id", "Commute", "2026-12-24T00:00:00Z", 1, "", null, null)
        val state = UiState(
            saved = listOf(route), savedLoading = false, savingRoute = true,
            deletingSavedIds = setOf(route.id), gpxBytes = byteArrayOf(1), selectedSegment = 1,
        )
        compose.setContent {
            MaterialTheme {
                SavedRoutesCard(state, onName = {}, onSave = {}, onOpen = {}, onDelete = {})
            }
        }
        compose.onNodeWithText(compose.activity.getString(R.string.saved_saving)).assertExists()
        compose.onNodeWithText(compose.activity.getString(R.string.saved_deleting)).assertExists()
        compose.onNodeWithText(compose.activity.getString(R.string.saved_button)).assertIsNotEnabled()
        compose.onNodeWithText(compose.activity.getString(R.string.saved_delete)).assertIsNotEnabled()
    }

    @Test
    fun `the real screen renders a tapped frame and leaves a picture on disk`() {
        val fake = TripViewModelTest.Fake()
        // Weather that reads as just refreshed: one installed nowcast,
        // aged against its own fifteen-minute limit, and a cache that
        // publishes no longer-range model at all.
        val reference = Instant.now().truncatedTo(ChronoUnit.SECONDS).minusSeconds(60)
        fake.status = """
            {"installed":true,"products":[
                {"product":"nowcast","installed":true,"usable":true,
                 "reference":"${reference}",
                 "ageSeconds":60,"staleAfterSeconds":900,"stale":false,
                 "validFrom":"${reference}",
                 "validTo":"${reference.plusSeconds(7200)}",
                 "measuredFrom":"${reference.minusSeconds(300)}",
                 "measuredTo":"${reference}",
                 "intervalSeconds":300,"cellSize":[1,1],"cellUnits":"KM,KM",
                 "digest":"aaaa","base":"https://cache.example/",
                 "provenance":["forecast: KNMI"]},
                {"product":"longer-range","installed":false}],
             "provenanceParts":[{"code":"attribution","args":["KNMI","KNMI forecasts","CC BY 4.0","https://creativecommons.org/licenses/by/4.0/"]}]}
        """.trimIndent()
        val dirs = createTempDirectory("rainvector-screenshot-harness").toFile()
        val model = TripViewModel(
            backend = fake,
            gate = TripViewModelTest.Gate(hostedConfirmed = false),
            secrets = TripViewModelTest.Secrets(),
            weatherDir = File(dirs, "weather/knmi").also { it.mkdirs() }.absolutePath,
            routesDir = File(dirs, "saved-routes").also { it.mkdirs() }.absolutePath,
            scope = scope,
            io = Dispatchers.Unconfined,
        )

        lateinit var scene: View
        compose.setContent {
            // The activity's own tree, harness and device photographing
            // the same composable the window installs (issue #42 criterion 1).
            RainVectorApp(model) { }
            val view = LocalView.current
            LaunchedEffect(view) { scene = view }
        }
        compose.waitForIdle()

        // A word on screen is a word in the resources (issue #42 criterion
        // 4), so the harness asks the resources what to look for rather
        // than repeating a sentence of its own.
        fun text(id: Int, vararg args: Any): String =
            if (args.isEmpty()) compose.activity.getString(id) else compose.activity.getString(id, *args)

        // The screen carries its name in a top app bar (issue #42 criterion
        // 2); on a machine that has never chosen a source the bar already
        // says Settings, because the first run is the Settings content
        // doing its work (issue #43 criterion 3).
        compose.onNodeWithText(text(R.string.settings_title)).assertIsDisplayed()
        compose.onNodeWithText(text(R.string.confirm_title)).assertIsDisplayed()
        // Pressing a choice is not Save: choosing your own cache opens the
        // editor, and choosing the hosted cache back closes it again, with
        // the source unmoved and the bar unchanged throughout — the same
        // picker Settings will use, proved here on the first run itself
        // (issue #43 criterion 2).
        compose.onNodeWithText(text(R.string.confirm_use_own)).performClick()
        compose.waitForIdle()
        compose.onNodeWithText(text(R.string.source_address)).assertExists()
        compose.onNodeWithText(text(R.string.app_name)).assertDoesNotExist()
        compose.onNodeWithText(text(R.string.confirm_use_hosted)).performClick()
        compose.waitForIdle()
        compose.onNodeWithText(text(R.string.source_address)).assertDoesNotExist()
        // One act moves the source: Save beside the hosted choice lands on
        // the main screen the traveler lives on.
        compose.onNodeWithText(text(R.string.source_save)).performClick()
        compose.waitForIdle()
        compose.onNodeWithText(text(R.string.confirm_title)).assertDoesNotExist()
        compose.onNodeWithText(text(R.string.app_name)).assertIsDisplayed()
        compose.onNodeWithText(text(R.string.prod_nowcast)).assertExists()
        // The card states where the installed weather came from, in its
        // own words beside the product (issue #43 criterion 4).
        compose.onNodeWithText(text(R.string.product_from, "https://cache.example/"))
            .performScrollTo().assertExists()

        // The way into Settings stands in the bar after the first run, and
        // the card the source left behind offers that same one way; the
        // inline source editor is gone from the card (issue #43 criterion
        // 4). Opening Settings shows the bar naming the screen it opened
        // (issue #43 criterion 1), holding the same source choice the
        // first run used (issue #43 criterion 3) plus the appearance
        // choice (issue #43 criterion 6).
        compose.onNodeWithText(text(R.string.source_address)).assertDoesNotExist()
        compose.onAllNodesWithText(text(R.string.settings_entry)).assertCountEquals(2)
        compose.onAllNodesWithText(text(R.string.settings_entry))[0].performClick()
        compose.waitForIdle()
        compose.onNodeWithText(text(R.string.settings_back)).assertIsDisplayed()
        compose.onNodeWithText(text(R.string.confirm_use_hosted)).performScrollTo().assertExists()
        compose.onNodeWithText(text(R.string.confirm_use_own)).assertExists()
        compose.onNodeWithText(text(R.string.appearance_follow_system)).performScrollTo().assertExists()
        compose.onNodeWithText(text(R.string.appearance_dark)).assertExists()
        compose.onNodeWithText(text(R.string.settings_title)).assertIsDisplayed()
        compose.onNodeWithText(text(R.string.settings_back)).performClick()
        compose.waitForIdle()
        compose.onNodeWithText(text(R.string.weather_refresh)).performScrollTo().assertExists()
        // The device's own Back leaves Settings the same way the bar's
        // does: reopened, pressed, and the trip screen stands again
        // (issue #43, #38's swapped-content decision).
        compose.onAllNodesWithText(text(R.string.settings_entry))[0].performClick()
        compose.waitForIdle()
        compose.onNodeWithText(text(R.string.appearance_title)).assertExists()
        compose.activity.onBackPressedDispatcher.onBackPressed()
        compose.waitForIdle()
        compose.onNodeWithText(text(R.string.weather_refresh)).performScrollTo().assertExists()
        // The cell sizes render as the binding carries them — decimal
        // doubles — which is exactly the wording on screen today.
        compose.onNodeWithText(
            text(R.string.resolution_5min) + " " + text(R.string.resolution_cells, "1.0", "1.0", "KM,KM"),
        ).assertExists()

        // A second interaction: a refresh through the fake binding, so the
        // frame captured is a frame after an acted-on answer, not just
        // after a state switch.
        compose.onNodeWithText(text(R.string.weather_refresh)).performScrollTo().performClick()
        compose.waitForIdle()
        compose.onNode(hasText(text(R.string.refresh_headline_ok), substring = true)).assertIsDisplayed()

        // A route imported and a segment chosen — the state behind the
        // screen's deepest card stack — so the captured frame holds the
        // departure window too: every section of content sits inside the
        // scaffold, the comparison included (issue #42 criterion 2).
        model.imported("gpx".toByteArray(), model.importStarted())
        model.selectSegment(1)
        compose.waitForIdle()
        fun enterPickerTime(hour: Int, minute: Int) {
            val fieldsBeforeKeyboard = compose.onAllNodes(hasSetTextAction()).fetchSemanticsNodes().size
            compose.onNodeWithText(text(R.string.time_mode_keyboard)).performClick()
            compose.mainClock.advanceTimeByFrame()
            compose.waitForIdle()
            compose.onNodeWithText(text(R.string.time_mode_keyboard)).assertIsSelected()
            val fields = compose.onAllNodes(hasSetTextAction())
            assertTrue(
                "keyboard mode exposes editable time fields",
                fields.fetchSemanticsNodes().size >= fieldsBeforeKeyboard + 2,
            )
            fields[fieldsBeforeKeyboard].performTextClearance()
            fields[fieldsBeforeKeyboard].performTextInput(hour.toString())
            fields[fieldsBeforeKeyboard + 1].performTextClearance()
            fields[fieldsBeforeKeyboard + 1].performTextInput(minute.toString())
            compose.mainClock.advanceTimeByFrame()
            compose.waitForIdle()
        }

        val departureChoice = text(
            R.string.time_choice,
            text(R.string.departure_label),
            text(R.string.time_now),
        )
        val departurePicker = compose.onNodeWithText(departureChoice).performScrollTo().assertIsDisplayed()
        compose.mainClock.autoAdvance = false
        departurePicker.performClick()
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()
        compose.onNodeWithText(text(R.string.time_today)).assertIsDisplayed()
        compose.onNodeWithText(text(R.string.time_tomorrow)).assertIsDisplayed()
        compose.onNodeWithText(text(R.string.time_mode_clock)).assertIsSelected()
        enterPickerTime(6, 15)
        compose.onNodeWithText(text(R.string.time_tomorrow)).performClick()
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()
        compose.onNodeWithText(text(R.string.time_picker_set)).performClick()
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()
        compose.onNode(hasText("Departure: Tomorrow at", substring = true)).assertIsDisplayed()
        val departureTime = (model.state.value.departure as DepartureTime.Picked).localDateTime.toLocalTime()
        assertEquals(6, departureTime.hour % 12)
        assertEquals(15, departureTime.minute)

        val earliestChoice = text(
            R.string.time_choice,
            text(R.string.window_earliest_label),
            text(R.string.time_now),
        )
        compose.mainClock.autoAdvance = true
        val earliestPicker = compose.onNodeWithText(earliestChoice).performScrollTo().assertIsDisplayed()
        compose.mainClock.autoAdvance = false
        earliestPicker.performClick()
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()
        enterPickerTime(7, 10)
        compose.onNodeWithText(text(R.string.time_today)).performClick()
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()
        compose.onNodeWithText(text(R.string.time_picker_set)).performClick()
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()
        val earliestTime = (model.state.value.earliest as DepartureTime.Picked).localDateTime.toLocalTime()
        assertEquals(7, earliestTime.hour % 12)
        assertEquals(10, earliestTime.minute)

        val latestChoice = text(
            R.string.time_choice,
            text(R.string.window_latest_label),
            text(R.string.time_now),
        )
        compose.mainClock.autoAdvance = true
        val latestPicker = compose.onNodeWithText(latestChoice).performScrollTo().assertIsDisplayed()
        compose.mainClock.autoAdvance = false
        latestPicker.performClick()
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()
        enterPickerTime(7, 20)
        compose.onNodeWithText(text(R.string.time_tomorrow)).performClick()
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()
        compose.onNodeWithText(text(R.string.time_picker_set)).performClick()
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()
        val latestTime = (model.state.value.latest as DepartureTime.Picked).localDateTime.toLocalTime()
        assertEquals(7, latestTime.hour % 12)
        assertEquals(20, latestTime.minute)

        compose.mainClock.autoAdvance = true
        compose.onNodeWithText(text(R.string.spacing_quick_picks)).performScrollTo().assertIsDisplayed()
        val spacingField = compose.onNode(hasText("5") and hasSetTextAction())
        spacingField.performScrollTo()
        compose.mainClock.autoAdvance = false
        spacingField.performTextClearance()
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()
        compose.onAllNodes(hasText("") and hasSetTextAction())[1].performTextInput("1.5")
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()
        compose.onNode(hasText("1.5") and hasSetTextAction()).assertTextEquals("1.5")
        assertEquals("1.5", model.state.value.spacingText)
        assertEquals(90L, model.state.value.spacingSeconds)
        compose.mainClock.autoAdvance = true
        compose.onNodeWithText("RFC 3339").assertDoesNotExist()
        compose.onNodeWithText(text(R.string.route_timing)).performScrollTo().assertExists()
        compose.onNodeWithText(text(R.string.window_title)).performScrollTo().assertExists()
        compose.onNodeWithText(text(R.string.window_compare)).assertExists()

        val picture = File(
            System.getProperty("rainvector.screenshot.dir", "build/reports/screenshots"),
            "trip-screen.png",
        ).apply { parentFile?.mkdirs() }
        val bitmap = capturedFrame(scene)
        writePng(bitmap, picture)
        bitmap.recycle()
        assertTrue("the harness wrote no picture to $picture", picture.isFile && picture.length() > 0)
        println("screenshot: ${picture.absolutePath}")
    }

    @Test
    fun `a today choice changes to tomorrow while the screen stays open`() {
        val fake = TripViewModelTest.Fake()
        val zone = ZoneId.of("UTC")
        val clock = MutableClock(Instant.parse("2032-12-13T06:00:30Z"), zone)
        val dirs = createTempDirectory("rainvector-time-rollover").toFile()
        val model = TripViewModel(
            backend = fake,
            gate = TripViewModelTest.Gate(hostedConfirmed = true),
            secrets = TripViewModelTest.Secrets(),
            weatherDir = File(dirs, "weather").also { it.mkdirs() }.absolutePath,
            routesDir = File(dirs, "routes").also { it.mkdirs() }.absolutePath,
            scope = scope,
            io = Dispatchers.Unconfined,
            clock = clock,
            zone = zone,
        )
        model.imported("gpx".toByteArray(), model.importStarted())
        model.selectSegment(1)
        model.setDeparture(DepartureTime.Picked(LocalDateTime.of(2032, 12, 13, 6, 1)))

        compose.setContent { RainVectorApp(model) { } }
        compose.waitForIdle()
        compose.onNode(hasText("Departure: Today at", substring = true)).performScrollTo().assertIsDisplayed()
        compose.mainClock.autoAdvance = false

        clock.current = Instant.parse("2032-12-13T06:01:01Z")
        compose.mainClock.advanceTimeBy(30_000L)
        compose.waitForIdle()
        compose.onNode(hasText("Departure: Tomorrow at", substring = true)).assertIsDisplayed()
        dirs.deleteRecursively()
    }

    @Test
    fun `the first picker updates Tomorrow across midnight while open`() {
        val fake = TripViewModelTest.Fake()
        val zone = ZoneId.of("UTC")
        val clock = MutableClock(Instant.parse("2032-12-13T23:59:30Z"), zone)
        val dirs = createTempDirectory("rainvector-first-picker-rollover").toFile()
        val model = TripViewModel(
            backend = fake,
            gate = TripViewModelTest.Gate(hostedConfirmed = true),
            secrets = TripViewModelTest.Secrets(),
            weatherDir = File(dirs, "weather").also { it.mkdirs() }.absolutePath,
            routesDir = File(dirs, "routes").also { it.mkdirs() }.absolutePath,
            scope = scope,
            io = Dispatchers.Unconfined,
            clock = clock,
            zone = zone,
        )
        model.imported("gpx".toByteArray(), model.importStarted())
        model.selectSegment(1)
        compose.setContent { RainVectorApp(model) { } }
        compose.waitForIdle()

        val departureChoice = compose.activity.getString(
            R.string.time_choice,
            compose.activity.getString(R.string.departure_label),
            compose.activity.getString(R.string.time_now),
        )
        val departurePicker = compose.onNodeWithText(departureChoice).performScrollTo().assertIsDisplayed()
        compose.mainClock.autoAdvance = false
        departurePicker.performClick()
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()
        clock.current = Instant.parse("2032-12-14T00:00:30Z")
        compose.mainClock.advanceTimeBy(30_000L)
        compose.waitForIdle()

        compose.onNodeWithText(compose.activity.getString(R.string.time_tomorrow)).performClick()
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()
        compose.onNodeWithText(compose.activity.getString(R.string.time_picker_set)).performClick()
        compose.mainClock.advanceTimeByFrame()
        compose.waitForIdle()

        val picked = model.state.value.departure as DepartureTime.Picked
        assertEquals(LocalDate.of(2032, 12, 15), picked.localDateTime.toLocalDate())
        dirs.deleteRecursively()
    }

    // The traveler's own dark, chosen over a light device: the screen the
    // choice draws is photographed and measured, not asserted by a
    // description of it. The frame before the press is the light screen;
    // pressing Dark must darken the whole window at once, and the choice
    // must be written through to the store the next launch reads — a
    // relaunched model itself is proved in TripViewModelTest (issue #43
    // criterion 6).
    @Test
    fun `the appearance choice darkens the screen at once and keeps it dark`() {
        val fake = TripViewModelTest.Fake()
        val gate = TripViewModelTest.Gate(hostedConfirmed = true)
        val dirs = createTempDirectory("rainvector-appearance-harness").toFile()
        val model = TripViewModel(
            backend = fake,
            gate = gate,
            secrets = TripViewModelTest.Secrets(),
            weatherDir = File(dirs, "weather/knmi").also { it.mkdirs() }.absolutePath,
            routesDir = File(dirs, "saved-routes").also { it.mkdirs() }.absolutePath,
            scope = scope,
            io = Dispatchers.Unconfined,
        )
        lateinit var scene: View
        compose.setContent {
            RainVectorApp(model) { }
            val view = LocalView.current
            LaunchedEffect(view) { scene = view }
        }
        compose.waitForIdle()

        fun text(id: Int): String = compose.activity.getString(id)
        fun luminance(): Double {
            val frame = capturedFrame(scene)
            // A grid across the whole drawn frame: the screen sits on the
            // scheme's surface colour, and that is the half of the day.
            val sample = ArrayList<Int>(1024)
            var y = 0
            while (y < frame.height) {
                var x = 0
                while (x < frame.width) {
                    val argb = frame.getPixel(x, y)
                    sample.add((((argb shr 16) and 0xFF) + ((argb shr 8) and 0xFF) + (argb and 0xFF)) / 3)
                    x += 16
                }
                y += 16
            }
            frame.recycle()
            println("appearance: ${sample.size} samples, luminance=${sample.average()}, max=${sample.max()}")
            return sample.average()
        }

        val dayBefore = luminance()
        compose.onAllNodesWithText(text(R.string.settings_entry))[0].performClick()
        compose.waitForIdle()
        compose.onNodeWithText(text(R.string.appearance_dark)).performScrollTo().performClick()
        compose.waitForIdle()
        val dayAfter = luminance()
        assertTrue(
            "choosing Dark on a light device did not darken the screen ($dayBefore before, $dayAfter after)",
            dayAfter < dayBefore / 2,
        )
        // The picture, so a reviewer can see it too.
        val picture = File(
            System.getProperty("rainvector.screenshot.dir", "build/reports/screenshots"),
            "trip-screen-forced-dark.png",
        ).apply { parentFile?.mkdirs() }
        val bitmap = capturedFrame(scene)
        writePng(bitmap, picture)
        bitmap.recycle()
        assertTrue("the harness wrote no picture to $picture", picture.isFile && picture.length() > 0)
        println("screenshot: ${picture.absolutePath}")

        // And the choice is standing in the store the next launch reads:
        // the press wrote through to the gate, not just to the frame
        // (issue #43 criterion 6's survival half; a relaunched model opens
        // with it — proved in TripViewModelTest).
        assertEquals(Appearance.Dark, model.state.value.appearance)
        assertEquals(SettingsStore.APPEARANCE_DARK, gate.appearance)
    }

    // The same tree in the dark half of the system's day-or-night pair:
    // the picture is the night screen itself, and what changes underneath
    // it is the theme split in resources (issue #42 criterion 5). The
    // physical bars and their icon contrast live outside the app window
    // and outside anything Robolectric can draw; resources carry their
    // half of the proof (ManifestPolicyTest), a device carries the rest.
    @Config(sdk = [35], qualifiers = "w411dp-h891dp-night-xhdpi")
    @Test
    fun `the night screen leaves its own picture on disk`() {
        val fake = TripViewModelTest.Fake()
        val dirs = createTempDirectory("rainvector-night-harness").toFile()
        val model = TripViewModel(
            backend = fake,
            gate = TripViewModelTest.Gate(hostedConfirmed = true),
            secrets = TripViewModelTest.Secrets(),
            weatherDir = File(dirs, "weather/knmi").also { it.mkdirs() }.absolutePath,
            routesDir = File(dirs, "saved-routes").also { it.mkdirs() }.absolutePath,
            scope = scope,
            io = Dispatchers.Unconfined,
        )
        lateinit var scene: View
        compose.setContent {
            RainVectorApp(model) { }
            val view = LocalView.current
            LaunchedEffect(view) { scene = view }
        }
        compose.waitForIdle()
        compose.onNodeWithText(compose.activity.getString(R.string.app_name)).assertIsDisplayed()
        val picture = File(
            System.getProperty("rainvector.screenshot.dir", "build/reports/screenshots"),
            "trip-screen-night.png",
        ).apply { parentFile?.mkdirs() }
        val bitmap = capturedFrame(scene)
        writePng(bitmap, picture)
        bitmap.recycle()
        assertTrue("the harness wrote no night picture to $picture", picture.isFile && picture.length() > 0)
        println("screenshot: ${picture.absolutePath}")
    }

    /**
     * The frame the window holds after every recomposition has landed:
     * draw the decor view into a software bitmap on the UI thread. (The
     * ui-test `captureToImage()` route waits on a hardware frame callback
     * that a JVM test never commits, so this is the Robolectric capture
     * that works without an emulator: recompose first, then draw.)
     */
    private fun capturedFrame(scene: View): Bitmap {
        // A Robolectric test body runs on the main looper's thread, so this
        // draws where a device would draw — after waitForIdle settled the
        // composition, on the UI thread, into a software canvas.
        var view: View = scene
        while (view.parent is View) {
            view = view.parent as View
        }
        val frame = Bitmap.createBitmap(view.width, view.height, Bitmap.Config.ARGB_8888)
        view.draw(Canvas(frame))
        return frame
    }

    private fun writePng(frame: Bitmap, picture: File) {
        // Non-uniform pixels are the only thing a harness can assert about
        // a picture without a human: an unrendered frame is one flat colour.
        val argb = IntArray(frame.width * frame.height)
        frame.getPixels(argb, 0, frame.width, 0, 0, frame.width, frame.height)
        val first = argb[0]
        val sawSomethingElse = argb.any { it != first }
        assertTrue("every pixel of the captured frame is the same colour — nothing rendered", sawSomethingElse)
        // Android's own PNG encoder, as the app would use it on a device.
        picture.outputStream().use { out ->
            frame.compress(Bitmap.CompressFormat.PNG, 0, out)
        }
    }
}

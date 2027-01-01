// SPDX-License-Identifier: MIT
package dev.rainvector.app

import android.content.ContentResolver
import android.content.Intent
import android.content.res.Configuration
import android.net.Uri
import android.os.Bundle
import android.os.Parcelable
import android.provider.OpenableColumns
import androidx.activity.ComponentActivity
import androidx.activity.compose.BackHandler
import androidx.activity.compose.setContent
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.contract.ActivityResultContracts
import androidx.activity.viewModels
import androidx.compose.foundation.clickable
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.runtime.getValue
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.unit.dp
import androidx.compose.ui.res.stringResource
import androidx.lifecycle.ViewModelProvider.AndroidViewModelFactory
import androidx.lifecycle.viewmodel.initializer
import androidx.lifecycle.viewmodel.viewModelFactory
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.File
import java.io.InputStream
import java.time.Instant
import java.time.LocalDateTime
import java.time.LocalTime
import java.time.ZoneId


class MainActivity : ComponentActivity() {
    // The activity's own scope reads picked files only: the view model holds
    // every answer, and a rotation retires this scope while the state it fed
    // survives in the retained view model (issue #42 criterion 3). A read
    // still on its way at rotation is simply re-importable — no state of
    // mine is lost but the bytes that had not arrived yet.
    private val readScope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)

    // The signature of the arrival this screen has already taken in,
    // written into the instance state and read back: a recreation hands
    // the launch intent over again, and replaying it would replace the
    // route the traveler loaded since with the file that first opened
    // the app (issue #42 criterion 3). Only a different arrival — or one
    // arriving through onNewIntent, which is always news — is news.
    private var consumedArrival: String? = null

    // The one way the screen gets its view model (issue #42 criterion 3): a
    // viewModels() delegate hands out the same instance across a rotation,
    // and nothing is written to app storage to achieve it. The directories
    // and the vault are read from the application context, which outlives
    // any activity, so the factory costs nothing to run again.
    private val model: TripViewModel by viewModels {
        viewModelFactory {
            initializer {
                val app = this[AndroidViewModelFactory.APPLICATION_KEY]
                    ?: error("the view model factory needs the application context")
                val dir = File(app.filesDir, "weather/knmi").also { it.mkdirs() }
                // Saved routes live beside the weather and not inside it:
                // deleting one cannot move the other, and neither travels
                // with the other's clearing (issue #16 criterion 3).
                // filesDir is app-private, and the manifest keeps all of it
                // out of cloud backup (DESIGN.md 7.1).
                val routes = File(app.filesDir, "saved-routes").also { it.mkdirs() }
                // Cache credentials live in one Keystore-backed vault file
                // outside every backup set: no cloud sync, no device-to-
                // device transfer, no export carries a password off the
                // device that was given it (issue #1 story 42; issue #17
                // criterion 2).
                val credentials = SecretVault(
                    File(app.noBackupFilesDir, "cache-credentials.bin"),
                    KeystoreCipherBox(),
                )
                TripViewModel(
                    backend = GoBackend(),
                    gate = SettingsStore(app),
                    secrets = credentials,
                    weatherDir = dir.absolutePath,
                    routesDir = routes.absolutePath,
                )
            }
        }
    }

    companion object {
        private const val KEY_CONSUMED_ARRIVAL = "dev.rainvector.app.consumedArrival"

        /** An arriving route as the intent states it, with a signature
         *  that says which arrival it was across a recreation. */
        internal data class Arrival(val uri: Uri, val via: RouteArrival, val signature: String)

        /**
         * The one door a route enters through from another app — the
         * share sheet's SEND stream, a SEND_MULTIPLE bundle holding
         * exactly one, or an open-with's VIEW file. Which types are
         * accepted is stated in the manifest, never guessed here from a
         * file's name; a file whose bytes are not GPX fails at the
         * decoder, not at an extension (issue #45 criterion 1). Nothing
         * is copied into app storage to receive it, and no permission of
         * our own is asked for: the sender's grant is the read
         * (issue #45 criterion 3). A many-file share earns [onTooMany]
         * instead of one of them arriving in secret (issue #45
         * criterion 6).
         */
        internal fun arrivalOf(intent: Intent, onTooMany: () -> Unit): Arrival? =
            when (intent.action) {
                // The share sheet's stream is readable under the grant
                // the sender attached.
                Intent.ACTION_SEND -> intent.streamUri()?.let {
                    Arrival(it, RouteArrival.Shared, "${intent.action}:$it")
                }
                Intent.ACTION_SEND_MULTIPLE -> multiArrivalOf(intent, onTooMany)
                Intent.ACTION_VIEW -> intent.data?.let {
                    Arrival(it, RouteArrival.Opened, "${intent.action}:$it")
                }
                else -> null
            }

        // This activity is exported: a sender's extra is read as data,
        // never blindly cast. A parcelable of the wrong kind reads as no
        // arrival rather than a crash (issue #45 criterion 3).
        @Suppress("DEPRECATION")
        private fun Intent.streamUri(): Uri? =
            (getParcelableExtra<Parcelable>(Intent.EXTRA_STREAM) as? Uri)

        /** A SEND_MULTIPLE's stream list, accepted only when it carries
         *  the one file a route arrival is. */
        @Suppress("DEPRECATION")
        private fun multiArrivalOf(intent: Intent, onTooMany: () -> Unit): Arrival? {
            val items = intent.getParcelableArrayListExtra<Parcelable>(Intent.EXTRA_STREAM)
                ?: return null
            if (items.size > 1) {
                onTooMany()
                return null
            }
            val uri = items.singleOrNull() as? Uri ?: return null
            return Arrival(uri, RouteArrival.Shared, "${intent.action}:$uri")
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        consumedArrival = savedInstanceState?.getString(KEY_CONSUMED_ARRIVAL)
        // Edge to edge is kept, not declined (issue #42): the system bars
        // stay visible exactly where Android puts them, the scaffold lays
        // content into the space that is actually on screen, and the auto
        // bar styles follow the day-or-night theme so the status and
        // navigation icons keep their contrast against it.
        enableEdgeToEdge()
        // The stored appearance is honoured from the first frame, before
        // Compose settles, so the bars the traveler sees when the window
        // opens are the bars their choice asked for (issue #43 criterion 6).
        val stored = Appearance.parse(SettingsStore(applicationContext).appearance)
        val nightIn = resources.configuration.uiMode and Configuration.UI_MODE_NIGHT_MASK ==
            Configuration.UI_MODE_NIGHT_YES
        applySystemBarAppearance(window, isDark(stored, nightIn))
        setContent {
            RainVectorApp(model) { contentUri ->
                contentUri?.let { receiveRoute(it, via = null) }
            }
        }
        // A route shared in or opened to arrive before this activity
        // exists too; its intent is read here, through the same path a
        // pick takes (issue #45).
        receiveLaunch(intent)
    }

    override fun onSaveInstanceState(outState: Bundle) {
        super.onSaveInstanceState(outState)
        consumedArrival?.let { outState.putString(KEY_CONSUMED_ARRIVAL, it) }
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        // The activity stays singleTask so this is where a route arriving
        // while the screen is already open lands: the loaded route is
        // replaced on the traveler's own screen, and no second screen
        // opens to hold the new file (issue #45 criterion 5). An intent
        // delivered here is always news — it did not exist until it was
        // handed over.
        // The delivered intent becomes the activity's launch intent, so a
        // later recreation replays this newest arrival into the guard
        // that already consumed it rather than the stale launch one.
        setIntent(intent)
        val arrival = arrivalOf(intent) { model.importTooMany() } ?: return
        receive(arrival)
    }

    /** Take an arrival in under the guard: it is the arrival the screen
     *  has now taken in, and it replaces whatever stood on the screen. */
    private fun receive(arrival: Arrival) {
        consumedArrival = arrival.signature
        receiveRoute(arrival.uri, arrival.via)
    }

    /** A launch delivery: news once, and a recreation's replay of the
     *  same arrival is not (issue #42 criterion 3). */
    private fun receiveLaunch(intent: Intent) {
        val arrival = arrivalOf(intent) { model.importTooMany() } ?: return
        if (arrival.signature == consumedArrival) return
        receive(arrival)
    }

    /** Read one arriving file — picked, shared in or opened — and hand
     *  its bytes to the view model: the one import path every route
     *  takes, size limit and all (issue #45 criterion 6). */
    private fun receiveRoute(uri: Uri, via: RouteArrival?) {
        // The generation is taken at the arrival, before any reading: if
        // a second file arrives while this one is still being read, this
        // read's answer can no longer be published. The file itself is
        // read off the main thread and bounded while reading, so the
        // binding's 32 MiB limit holds even for a file that would
        // exhaust memory before Go would check it (DESIGN.md 8).
        val generation = model.importStarted()
        readScope.launch {
            // A rotation or a cancel drops this read in silence: the file
            // itself did not fail, and a cancellation is no news to the
            // screen that outlives the activity whose read it stopped.
            // The name is asked off the main thread too: one provider is
            // another app, and a slow answer must not freeze the screen
            // that is about to show the import's work sign (DESIGN.md 8).
            try {
                val name =
                    if (via != null) withContext(Dispatchers.IO) { receivedRouteName(contentResolver, uri) }
                    else null
                val bytes = withContext(Dispatchers.IO) {
                    readReceivedRoute(contentResolver, uri, 32L shl 20)
                }
                if (bytes != null) model.imported(bytes, generation, via?.let { RouteOrigin(name, it) })
                else model.importEmpty(generation)
            } catch (cancelled: CancellationException) {
                model.importCancelled(generation)
                throw cancelled
            } catch (e: Exception) {
                model.importFailed(e.message, generation)
            }
        }
    }


    override fun onResume() {
        super.onResume()
        // Local-only reads: re-reading the weather status and the saved
        // shelf on every return to the screen cannot send a request, keeps
        // the age honest after any absence, and shows a store edited by any
        // earlier session (issue #16 criterion 1).
        model.refreshStatus()
        model.refreshSaved()
    }

    override fun onDestroy() {
        readScope.cancel()
        super.onDestroy()
    }
}

/**
 * The whole of what receiving a file does to read it: the device hands
 * over the sender's bytes through the provider the URI names — a local
 * exchange with the app that sent the file, whose URI is its only input
 * and which has no network path anywhere in it — bounded while reading,
 * so the binding's cap holds before anything is buffered (DESIGN.md 8;
 * issue #45 criteria 3 and 6).
 */
internal fun readReceivedRoute(resolver: ContentResolver, uri: Uri, maxBytes: Long): ByteArray? =
    resolver.openInputStream(uri)?.use { readBounded(it, maxBytes) }

/** The name the sender's provider gives its file — asked of the
 *  provider, never constructed from a path. It states the card's origin
 *  only; a route's type is answered by the manifest's declared types and
 *  by the decoder, never by this name (issue #45 criterion 1). */
internal fun receivedRouteName(resolver: ContentResolver, uri: Uri): String? {
    if (uri.scheme == "content") {
        try {
            resolver.query(uri, arrayOf(OpenableColumns.DISPLAY_NAME), null, null, null)?.use { cursor ->
                val column = cursor.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                if (column >= 0 && cursor.moveToFirst() && !cursor.isNull(column)) return cursor.getString(column)
            }
        } catch (_: Exception) {
            // A provider that will not name its file still hands over its
            // bytes; the card then states the door, not a name.
        }
    }
    return uri.lastPathSegment
}

fun readBounded(input: InputStream, maxBytes: Long): ByteArray {
    // A plain read loop into a manually grown buffer:
    // InputStream.readNBytes needs API 33 and this app supports API 30, and
    // ByteArrayOutputStream doubles its array, so growth past the cap is
    // what must be prevented. Growth tops out at the cap and the cap is
    // checked before every write, so no buffer here is ever larger than the
    // limit plus one chunk; a grow or the final trim still holds old and new
    // arrays briefly, as any array copy does.
    var buffer = ByteArray(minOf(maxBytes, input.available().coerceAtLeast(64 * 1024).toLong()).toInt())
    var size = 0
    val chunk = ByteArray(64 * 1024)
    while (true) {
        val n = input.read(chunk)
        if (n < 0) break
        if (size.toLong() + n > maxBytes) {
            throw IllegalArgumentException("the GPX file is larger than the ${(maxBytes shr 20)} MiB limit")
        }
        if (size + n > buffer.size) {
            val grown = minOf(maxBytes, maxOf(size.toLong() + n, (buffer.size + buffer.size / 2).toLong()))
            buffer = buffer.copyOf(grown.toInt())
        }
        chunk.copyInto(buffer, size, 0, n)
        size += n
    }
    return if (size == buffer.size) buffer else buffer.copyOf(size)
}

/**
 * Carry the screen's half of the day into the system bars (issue #43
 * criterion 6): the status and navigation icons follow the scheme the
 * screen actually draws in, whether the verdict came from the device or
 * from the traveler's own appearance choice.
 */
internal fun applySystemBarAppearance(window: android.view.Window, dark: Boolean) {
    applySystemBarAppearance(window.decorView, dark)
}

/**
 * The same verdict read to the view the window draws with — the decor
 * view from an activity, and the same view under a harness that composes
 * the screen onto one.
 */
internal fun applySystemBarAppearance(root: android.view.View, dark: Boolean) {
    val mask = android.view.WindowInsetsController.APPEARANCE_LIGHT_STATUS_BARS or
        android.view.WindowInsetsController.APPEARANCE_LIGHT_NAVIGATION_BARS
    root.windowInsetsController?.setSystemBarsAppearance(if (dark) 0 else mask, mask)
}

/**
 * The day-or-night split (issue #42 criterion 5, issue #43 criterion 6):
 * the Material 3 baseline schemes and nothing else — a RainVector palette
 * is a separate decision — so the window matches the system bars in both.
 * `Follow system` changes with the device and its display schedule; a
 * picked light or dark screen stands over it and moves the system bars'
 * icon appearance with it, the moment the choice is made.
 */
@Composable
fun RainVectorTheme(appearance: Appearance = Appearance.System, content: @Composable () -> Unit) {
    val dark = isDark(appearance, isSystemInDarkTheme())
    val colorScheme = if (dark) darkColorScheme() else lightColorScheme()
    val view = LocalView.current
    LaunchedEffect(dark) {
        // The root view is the decor view once the tree is attached, which
        // is exactly when this effect runs: the bars answer through it.
        applySystemBarAppearance(view.rootView, dark)
    }
    MaterialTheme(colorScheme = colorScheme, content = content)
}

/**
 * The app's whole interface, in the one form the activity installs and the
 * screenshot harness photographs: the same tree on both paths, so the
 * picture shows the screen a device draws and not a harness's paraphrase
 * of it (issue #42 criterion 1). The appearance rides in the retained
 * state, so a theme chosen in Settings is standing before the first
 * recomposition settles (issue #43 criterion 6).
 */
@Composable
fun RainVectorApp(model: TripViewModel, onPicked: (android.net.Uri?) -> Unit) {
    val state by model.state.collectAsState()
    RainVectorTheme(appearance = state.appearance) { TripScreen(model, onPicked) }
}

private data class AnswerClock(val instant: Instant, val zone: ZoneId)

@Composable
private fun rememberMinuteAnswerTime(model: TripViewModel, enabled: Boolean): MutableState<AnswerClock> {
    val answerTime = remember(model) {
        mutableStateOf(AnswerClock(model.answerInstant(), model.localZone()))
    }
    LaunchedEffect(model, enabled) {
        if (enabled) {
            while (true) {
                val now = model.answerInstant()
                val untilNextMinute = 60_000L - Math.floorMod(now.toEpochMilli(), 60_000L)
                delay(untilNextMinute)
                answerTime.value = AnswerClock(model.answerInstant(), model.localZone())
            }
        }
    }
    return answerTime
}

/**
 * The screen. It lives inside the system bars: a scaffold carries a top app
 * bar with the app's name, the bar takes the status-bar inset itself, and
 * the content it frames takes the rest — including the navigation bar at
 * the bottom (issue #42 criteria 1 and 2). A failure states itself inside
 * the section that failed, and a section at work says so where the work was
 * asked for (issue #42 criterion 6).
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun TripScreen(
    model: TripViewModel,
    onPicked: (android.net.Uri?) -> Unit,
) {
    val state by model.state.collectAsState()
    var anyTimePickerOpen by remember { mutableStateOf(false) }
    val hasPickedTime = anyTimePickerOpen || state.departure is DepartureTime.Picked ||
        state.earliest is DepartureTime.Picked || state.latest is DepartureTime.Picked
    val answerClock = rememberMinuteAnswerTime(model, hasPickedTime)
    val answerTime = answerClock.value.instant
    val zone = answerClock.value.zone
    val refreshAnswerTime = {
        answerClock.value = AnswerClock(model.answerInstant(), model.localZone())
    }
    val picker = rememberLauncherForActivityResult(ActivityResultContracts.OpenDocument()) { uri ->
        uri?.let(onPicked)
    }

    Scaffold(
        // After the first run the bar carries the way into Settings, and
        // while Settings is open the bar says its name (issue #43
        // criterion 1): the entry and the screen it opens live in one bar,
        // and swapping the content behind the bar is the whole of the
        // "navigation" this app has (issue #38: no navigation library).
        topBar = {
            TopAppBar(
                title = {
                    Text(
                        stringResource(
                            // The first run is the same Settings content
                            // doing its work, so the bar names it there
                            // too (issue #43 criterion 3).
                            if (state.settingsOpen || !state.confirmed) R.string.settings_title
                            else R.string.app_name,
                        ),
                    )
                },
                navigationIcon = {
                    if (state.confirmed && state.settingsOpen) {
                        TextButton(onClick = model::closeSettings) {
                            Text(stringResource(R.string.settings_back))
                        }
                    }
                },
                actions = {
                    if (state.confirmed && !state.settingsOpen) {
                        TextButton(onClick = model::openSettings) {
                            Text(stringResource(R.string.settings_entry))
                        }
                    }
                },
            )
        },
    ) { insets ->
        // The device's own Back leaves Settings the way the bar's Back
        // does — content swapped back, editor draft retired, trip screen
        // standing (#38's decision that Settings is swapped content, not
        // navigation; issue #43).
        BackHandler(enabled = state.settingsOpen) { model.closeSettings() }
        if (!state.confirmed) {
            ConfirmPage(
                insets = insets,
                state = state,
                onConfirm = model::confirmHosted,
                onSetUpPrivate = model::startCacheSetup,
                onCancelPrivate = model::cancelCacheSetup,
                onBase = model::setDraftBase,
                onUser = model::setDraftUser,
                onPassword = model::setDraftPassword,
                onTest = model::testConnection,
                onSave = model::savePrivateSource,
                onClearCredential = model::clearCredential,
            )
        } else if (state.settingsOpen) {
            SettingsPage(
                insets = insets,
                state = state,
                onConfirm = model::confirmHosted,
                onSetUpPrivate = model::startCacheSetup,
                onCancelPrivate = model::cancelCacheSetup,
                onBase = model::setDraftBase,
                onUser = model::setDraftUser,
                onPassword = model::setDraftPassword,
                onTest = model::testConnection,
                onSave = model::savePrivateSource,
                onClearCredential = model::clearCredential,
                onAppearance = model::setAppearance,
            )
        } else {
            Column(
                Modifier
                    .fillMaxSize()
                    .padding(insets)
                    .verticalScroll(rememberScrollState())
                    .padding(16.dp),
                verticalArrangement = Arrangement.spacedBy(12.dp),
            ) {
                SnapshotCard(state, onRefresh = model::refresh, onSettings = model::openSettings)
                RouteCard(state, onPick = { picker.launch(arrayOf("*/*")) }, onSelect = model::selectSegment,
                    onSpeedText = model::setSpeedText, onRecorded = model::setUseRecorded)
                SavedRoutesCard(state, onName = model::setSavedName, onSave = model::saveRoute,
                    onOpen = model::openSaved, onDelete = model::deleteSaved)
                if (state.segments != null && state.selectedSegment >= 1) {
                    SectionError(ErrorAt.Timing, state)
                    DepartureTimeField(
                        label = R.string.departure_label,
                        choice = state.departure,
                        answerTime = answerTime,
                        zone = zone,
                        onChoice = model::setDeparture,
                        onRefreshTime = refreshAnswerTime,
                        onPickerVisibilityChanged = { anyTimePickerOpen = it },
                        modifier = Modifier.fillMaxWidth(),
                    )
                    Row(
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(8.dp),
                    ) {
                        Button(onClick = model::evaluate) { Text(stringResource(R.string.evaluate_button)) }
                        WorkingIndicator(state.evaluating)
                    }
                    // The window belongs to the chosen segment as much as
                    // the timing does: a route imported and a segment chosen
                    // but no window card mounted would leave the comparison
                    // unreachable (issue #42 criterion 2).
                    WindowCard(
                        state = state,
                        answerTime = answerTime,
                        zone = zone,
                        onEarliest = model::setEarliest,
                        onLatest = model::setLatest,
                        onSpacing = model::setSpacing,
                        onSpacingText = model::setSpacingText,
                        onCompare = model::compare,
                        onRefreshTime = refreshAnswerTime,
                        onPickerVisibilityChanged = { anyTimePickerOpen = it },
                    )
                }
                state.result?.let { ResultCard(it, state.source.base) }
                state.comparison?.let { comparison ->
                    ComparisonCard(
                        comparison,
                        inspecting = state.inspecting,
                        error = state.error,
                        onInspect = { departure -> model.inspectCandidate(departure, comparison.stamp) },
                        selectedBase = state.source.base,
                    )
                }
            }
        }
    }
}

@Composable
fun ConfirmPage(
    insets: PaddingValues,
    state: UiState,
    onConfirm: () -> Unit,
    onSetUpPrivate: () -> Unit,
    onCancelPrivate: () -> Unit,
    onBase: (String) -> Unit,
    onUser: (String) -> Unit,
    onPassword: (String) -> Unit,
    onTest: () -> Unit,
    onSave: () -> Unit,
    onClearCredential: () -> Unit,
) {
    Column(
        Modifier
            .fillMaxSize()
            .padding(insets)
            .verticalScroll(rememberScrollState())
            .padding(24.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        Text(stringResource(R.string.confirm_privacy))
        // The first-run choice and the Settings source section are this
        // one piece of content, not two forms that could drift
        // (issue #43 criterion 3).
        SourcePicker(
            state = state,
            onConfirm = onConfirm,
            onSetUpPrivate = onSetUpPrivate,
            onCancelPrivate = onCancelPrivate,
            onBase = onBase,
            onUser = onUser,
            onPassword = onPassword,
            onTest = onTest,
            onSave = onSave,
            onClearCredential = onClearCredential,
        )
    }
}

/**
 * Settings: the same source choice the first run shows, and the
 * day-or-night appearance. Nothing here but Save and Test can contact
 * anything, and both are explicit acts of the traveler (issue #43
 * criteria 2, 3, 6 and 7).
 */
@Composable
fun SettingsPage(
    insets: PaddingValues,
    state: UiState,
    onConfirm: () -> Unit,
    onSetUpPrivate: () -> Unit,
    onCancelPrivate: () -> Unit,
    onBase: (String) -> Unit,
    onUser: (String) -> Unit,
    onPassword: (String) -> Unit,
    onTest: () -> Unit,
    onSave: () -> Unit,
    onClearCredential: () -> Unit,
    onAppearance: (Appearance) -> Unit,
) {
    Column(
        Modifier
            .fillMaxSize()
            .padding(insets)
            .verticalScroll(rememberScrollState())
            .padding(16.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        SourcePicker(
            state = state,
            onConfirm = onConfirm,
            onSetUpPrivate = onSetUpPrivate,
            onCancelPrivate = onCancelPrivate,
            onBase = onBase,
            onUser = onUser,
            onPassword = onPassword,
            onTest = onTest,
            onSave = onSave,
            onClearCredential = onClearCredential,
        )
        AppearanceCard(current = state.appearance, onPick = onAppearance)
    }
}

/**
 * The weather source as one form, used by the first run and by Settings
 * alike (issue #43 criterion 3): the hosted cache stated and chosen by a
 * press, the self-hosted cache chosen by a press and then edited, and
 * Save as the only act that moves the source. The weather card states
 * what stands installed; changing it happens here and nowhere else.
 */
@Composable
fun SourcePicker(
    state: UiState,
    onConfirm: () -> Unit,
    onSetUpPrivate: () -> Unit,
    onCancelPrivate: () -> Unit,
    onBase: (String) -> Unit,
    onUser: (String) -> Unit,
    onPassword: (String) -> Unit,
    onTest: () -> Unit,
    onSave: () -> Unit,
    onClearCredential: () -> Unit,
) {
    Column(verticalArrangement = Arrangement.spacedBy(12.dp)) {
        Text(stringResource(R.string.confirm_title), style = MaterialTheme.typography.titleMedium)
        Text(stringResource(R.string.hosted_cache_line, state.hostedBase), fontWeight = FontWeight.Bold)
        Text(stringResource(R.string.confirm_hosted_body))
        // One choice, two shapes: a press selects which source the draft
        // names, and Save — pressed beside the choice or in the editor —
        // is the only act that moves the source (issue #43 criterion 2).
        // Selecting the hosted draft ends any open editor the way Cancel
        // always did; nothing is contacted and nothing is stored.
        Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            val chooseHosted: () -> Unit = { if (state.editingSource) onCancelPrivate() }
            if (state.editingSource) {
                OutlinedButton(onClick = chooseHosted) { Text(stringResource(R.string.confirm_use_hosted)) }
            } else {
                Button(onClick = chooseHosted) { Text(stringResource(R.string.confirm_use_hosted)) }
            }
            if (state.editingSource) {
                Button(onClick = onSetUpPrivate) { Text(stringResource(R.string.confirm_use_own)) }
            } else {
                OutlinedButton(onClick = onSetUpPrivate) { Text(stringResource(R.string.confirm_use_own)) }
            }
        }
        if (!state.editingSource) {
            Button(onClick = onConfirm) { Text(stringResource(R.string.source_save)) }
        }
        if (state.editingSource) {
            SourceEditor(
                state = state,
                onBase = onBase,
                onUser = onUser,
                onPassword = onPassword,
                onTest = onTest,
                onSave = onSave,
                onCancel = onCancelPrivate,
                onClearCredential = onClearCredential,
                onChooseHosted = onCancelPrivate,
            )
        }
    }
}

/** The traveler's own day-or-night choice (issue #43 criterion 6): applied
 *  to this screen the moment it is made, kept for the next launch, and
 *  honoured by the system bars as well as the window. */
@Composable
fun AppearanceCard(current: Appearance, onPick: (Appearance) -> Unit) {
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Text(stringResource(R.string.appearance_title), style = MaterialTheme.typography.titleMedium)
            Text(stringResource(R.string.appearance_note))
            SingleChoiceSegmentedButtonRow(Modifier.fillMaxWidth()) {
                SegmentedButton(
                    selected = current == Appearance.System,
                    onClick = { onPick(Appearance.System) },
                    shape = SegmentedButtonDefaults.itemShape(index = 0, count = 3),
                ) { Text(stringResource(R.string.appearance_follow_system)) }
                SegmentedButton(
                    selected = current == Appearance.Light,
                    onClick = { onPick(Appearance.Light) },
                    shape = SegmentedButtonDefaults.itemShape(index = 1, count = 3),
                ) { Text(stringResource(R.string.appearance_light)) }
                SegmentedButton(
                    selected = current == Appearance.Dark,
                    onClick = { onPick(Appearance.Dark) },
                    shape = SegmentedButtonDefaults.itemShape(index = 2, count = 3),
                ) { Text(stringResource(R.string.appearance_dark)) }
            }
        }
    }
}

/**
 * The self-hosted-cache editor (issue #17 criterion 1): an editable HTTPS
 * address with port and path prefix, optional Basic Auth, and a connection
 * test that says what a refresh would find. Editing validates locally —
 * nothing here dials the typed address until Test or Refresh is pressed —
 * and Save is the only act that changes the selected source, refusing
 * outright when the address is not one.
 */
@Composable
fun SourceEditor(
    state: UiState,
    onBase: (String) -> Unit,
    onUser: (String) -> Unit,
    onPassword: (String) -> Unit,
    onTest: () -> Unit,
    onSave: () -> Unit,
    onCancel: () -> Unit,
    onClearCredential: () -> Unit,
    onChooseHosted: () -> Unit,
) {
    val copy = rememberCopy()
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Text(stringResource(R.string.source_own_title), style = MaterialTheme.typography.titleMedium)
            // The way back to the hosted cache lives here as well as on
            // the first screen: a source is changeable at any time, and
            // whoever is editing a self-hosted address is the person most
            // likely to want it (DESIGN.md 4.3.1; issue #1 story 18).
            TextButton(onClick = onChooseHosted) { Text(stringResource(R.string.source_use_hosted_instead)) }
            OutlinedTextField(
                value = state.draftBase,
                onValueChange = onBase,
                label = { Text(stringResource(R.string.source_address)) },
                singleLine = true,
                isError = state.draftProblem != null,
                supportingText = state.draftProblem?.let { { Text(stringResource(R.string.cache_invalid)) } },
                modifier = Modifier.fillMaxWidth(),
            )
            OutlinedTextField(
                value = state.draftUser,
                onValueChange = onUser,
                label = { Text(stringResource(R.string.source_user)) },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            OutlinedTextField(
                value = state.draftPassword,
                onValueChange = onPassword,
                label = {
                    Text(stringResource(
                        if (state.hasSavedCredential) R.string.source_password_replace
                        else R.string.source_password,
                    ))
                },
                singleLine = true,
                visualTransformation = PasswordVisualTransformation(),
                keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Password),
                modifier = Modifier.fillMaxWidth(),
            )
            if (state.hasSavedCredential) {
                TextButton(onClick = onClearCredential) { Text(stringResource(R.string.source_delete_credential)) }
            }
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Button(onClick = onTest, enabled = state.connection != ConnectionState.Running) {
                    Text(stringResource(R.string.source_test))
                }
                Button(onClick = onSave, enabled = state.validatedDraftBase != null) {
                    Text(stringResource(R.string.source_save))
                }
                TextButton(onClick = onCancel) { Text(stringResource(R.string.source_cancel)) }
            }
            when (val connection = state.connection) {
                ConnectionState.Running -> WorkingIndicator(true)
                is ConnectionState.Done -> when {
                    connection.status == "ok" -> Text(
                        stringResource(R.string.conn_ok, connection.message ?: "?", connection.forecasts.joinToString()),
                        color = MaterialTheme.colorScheme.primary,
                    )
                    // The editor's own guards name their sentence; what the
                    // endpoint answered is quoted beside its kind.
                    connection.guardKey != null -> Text(
                        stringResource(connection.guardKey!!),
                        color = MaterialTheme.colorScheme.error,
                    )
                    connection.kind == "address" && connection.message == null ->
                        Text(stringResource(R.string.conn_no_address), color = MaterialTheme.colorScheme.error)
                    else -> Text(
                        copy.connectionFailure(connection.kind),
                        color = MaterialTheme.colorScheme.error,
                    )
                }
                else -> {}
            }
            SectionError(ErrorAt.Source, state)
        }
    }
}

/**
 * The weather card: a read-only statement of what stands installed —
 * source, reference time, age, both spans, and where the forecast came
 * from — plus one way into Settings and the explicit Refresh
 * (issue #43 criterion 4). The source-switching controls that used to sit
 * here live in Settings now; the card states the choice, it does not make
 * it. Which cache a product's bytes came from is the record's fact, not
 * the selected source's, so a forecast installed under an earlier choice
 * keeps stating itself here after a switch (issue #43 criterion 5).
 */
@Composable
fun SnapshotCard(
    state: UiState,
    onRefresh: () -> Unit,
    onSettings: () -> Unit,
) {
    val copy = rememberCopy()
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text(stringResource(R.string.weather_title), style = MaterialTheme.typography.titleMedium)
            // Which cache the traveler stands on is a fact the card states
            // even before anything is installed; which cache the bytes came
            // from is stated beside the weather itself, below (issue #43
            // criterion 4).
            when (val source = state.source) {
                is WeatherSource.Hosted -> Text(stringResource(R.string.hosted_cache_line, source.base))
                is WeatherSource.SelfHosted -> Text(stringResource(R.string.source_own_line, source.base))
            }
            val snapshot = state.snapshot
            when {
                state.snapshotLoading -> Text(stringResource(R.string.weather_reading))
                state.snapshotStatusFailed -> Text(stringResource(R.string.err_weather_status))
                snapshot == null -> Unit
                !snapshot.installed && snapshot.notices.any { it.code == "status-record-unreadable" } -> Unit
                !snapshot.installed -> Text(stringResource(R.string.weather_none))
                else -> {
                    // Each product states its own verdict, age and reach: a
                    // cache that publishes no longer-range model says so as
                    // an absence, not as a failure, and the model's own age
                    // is never aged against the nowcast's fifteen minutes
                    // (issue #50 criteria 1 and 3). Each names the cache its
                    // bytes came from, which after a source change is not
                    // the one the traveler stands on (issue #43 criterion 5).
                    snapshot.products.forEach { product -> ProductBlock(copy, product) }
                    ProvenanceBlock(snapshot.provenanceParts)
                }
            }
            if (!state.snapshotLoading) {
                snapshot?.notices?.forEach { Text(copy.noticeText(it), style = MaterialTheme.typography.bodySmall) }
            }
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Button(onClick = onRefresh, enabled = state.refresh != RefreshState.Running) {
                    Text(stringResource(R.string.weather_refresh))
                }
                when (val refresh = state.refresh) {
                    RefreshState.Running -> WorkingIndicator(true)
                    is RefreshState.Done -> Text(copy.refreshLine(refresh))
                    else -> {}
                }
            }
            // The card's one way into Settings (issue #43 criterion 4):
            // the same screen the app bar opens, from the card the source
            // left behind.
            TextButton(onClick = onSettings) { Text(stringResource(R.string.settings_entry)) }
            if (state.selectedCredentialReadFailed) {
                Text(stringResource(R.string.err_credential_read), color = MaterialTheme.colorScheme.error)
            }
            SectionError(ErrorAt.Weather, state)
        }
    }
}

/**
 * One product of an answer or of the installed forecast. [live] ages it
 * against the clock as the weather panel sits open; a comparison passes
 * false, because its products keep the ages the answer was computed at —
 * re-aging the header while its rows kept the old verdicts would state two
 * answers at once (issue #50 criterion 5).
 */
@Composable
fun ProductBlock(copy: ScreenCopy, product: ProductInfo, live: Boolean = true) {
    Column(Modifier, Arrangement.spacedBy(2.dp)) {
        Text(copy.productName(product.product), fontWeight = FontWeight.Bold)
        when {
            !product.installed -> Text(stringResource(R.string.product_uninstalled))
            !product.usable -> Text(
                stringResource(R.string.product_unreadable),
            )
            else -> {
                val (age, stale) = if (live) liveAge(product, nowTick())
                else (product.ageSeconds ?: 0L) to (product.stale == true)
                Text(copy.snapshotLine(product.reference, age, stale, product.staleAfterSeconds))
                Text(
                    stringResource(
                        R.string.product_predicted,
                        copy.dateTime(product.validFrom),
                        copy.dateTime(product.validTo),
                    ),
                )
                if (product.measuredFrom != null && product.measuredTo != null) {
                    Text(
                        stringResource(
                            R.string.product_measured,
                            copy.dateTime(product.measuredFrom),
                            copy.dateTime(product.measuredTo),
                        ),
                    )
                }
                Text(copy.resolutionLine(product), style = MaterialTheme.typography.bodySmall)
                Text(stringResource(R.string.product_from, product.base ?: "?"))
                // Whichever minutes this product did or did not answer of
                // the trip being asked about — an installed forecast that
                // spoke nothing must not read as if it had (issue #50
                // criterion 3). Absent from the weather panel's rows,
                // which describe no trip.
                product.coveredSeconds?.let { covered ->
                    Text(
                        if (covered > 0) stringResource(R.string.product_answered, copy.formatDuration(covered))
                        else stringResource(R.string.product_answered_none),
                        style = MaterialTheme.typography.bodySmall,
                    )
                }
            }
        }
    }
}

@Composable
fun RouteCard(
    state: UiState,
    onPick: () -> Unit,
    onSelect: (Long) -> Unit,
    onSpeedText: (String) -> Unit,
    onRecorded: (Boolean) -> Unit,
) {
    val copy = rememberCopy()
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text(stringResource(R.string.route_title), style = MaterialTheme.typography.titleMedium)
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                OutlinedButton(onClick = onPick) { Text(stringResource(R.string.route_import)) }
                WorkingIndicator(state.importing)
            }
            val segments = state.segments
            if (state.openingSavedId != null) {
                Text(stringResource(R.string.route_opening))
            } else if (segments == null && !state.importing) {
                // While a picked file is still being read there is no
                // answer yet, and "no route imported" would be the wrong
                // one (issue #42 criterion 6).
                Text(stringResource(R.string.route_none))
            } else if (segments != null) {
                // An arriving route says on the card what it is and where
                // it came from — a name the sender's provider stated, and
                // the door it came through (issue #45 criteria 2 and 5).
                state.routeOrigin?.let { origin ->
                    origin.name?.let { name ->
                        Text(name, style = MaterialTheme.typography.titleSmall)
                    }
                    Text(
                        stringResource(
                            if (origin.via == RouteArrival.Shared) R.string.route_arrived_shared
                            else R.string.route_arrived_opened,
                        ),
                        style = MaterialTheme.typography.bodySmall,
                    )
                }
                Text(
                    stringResource(
                        if (segments.size > 1) R.string.route_select_multi else R.string.route_select_one,
                    ),
                )
                segments.forEach { segment ->
                    Row(
                        Modifier.selectable(
                            selected = state.selectedSegment == segment.index,
                            onClick = { onSelect(segment.index) },
                        ).padding(4.dp),
                        horizontalArrangement = Arrangement.spacedBy(8.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        RadioButton(selected = state.selectedSegment == segment.index, onClick = { onSelect(segment.index) })
                        Text(copy.segmentDescription(segment.description))
                    }
                }
                if (state.selectedSegment >= 1) {
                    val chosen = segments.firstOrNull { it.index == state.selectedSegment }
                    Text(stringResource(R.string.route_timing))
                    // Two ways to time a segment, chosen as one mutually
                    // exclusive decision — a segmented control says that
                    // better than two radios side by side (issue #38,
                    // timing controls).
                    SingleChoiceSegmentedButtonRow(Modifier.fillMaxWidth()) {
                        SegmentedButton(
                            selected = !state.useRecorded,
                            onClick = { onRecorded(false) },
                            shape = SegmentedButtonDefaults.itemShape(index = 0, count = 2),
                        ) { Text(stringResource(R.string.timing_by_speed)) }
                        SegmentedButton(
                            selected = state.useRecorded,
                            enabled = chosen?.recordedUsable == true,
                            onClick = { onRecorded(true) },
                            shape = SegmentedButtonDefaults.itemShape(index = 1, count = 2),
                        ) {
                            Text(
                                stringResource(
                                    if (chosen?.recordedUsable == false) R.string.route_recorded_none
                                    else R.string.timing_recorded_trip,
                                ),
                            )
                        }
                    }
                    if (!state.useRecorded) {
                        Row(
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(8.dp),
                        ) {
                            OutlinedTextField(
                                // The raw text stands in the field until it
                                // is a number: clearing it must not quietly
                                // return the trip to a default speed.
                                value = state.speedText,
                                onValueChange = onSpeedText,
                                keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number),
                                modifier = Modifier.width(110.dp),
                                singleLine = true,
                            )
                            Text(stringResource(R.string.route_kmh))
                        }
                        if (parseSpeed(state.speedText) == null) {
                            Text(
                                stringResource(R.string.route_speed_invalid),
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.error,
                            )
                        }
                    }
                }
            }
            SectionError(ErrorAt.Route, state)
        }
    }
}

/**
 * The shelf. Saving is the traveler's one explicit act — an import stays
 * temporary until this button is pressed — and a row states a route as the
 * store keeps it: a name, a segment, a clock, and no departure, because
 * RainVector keeps routes and not trips (issue #1 stories 10 to 12).
 */
@Composable
fun SavedRoutesCard(
    state: UiState,
    onName: (String) -> Unit,
    onSave: () -> Unit,
    onOpen: (String) -> Unit,
    onDelete: (String) -> Unit,
) {
    val copy = rememberCopy()
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text(stringResource(R.string.saved_title), style = MaterialTheme.typography.titleMedium)
            if (state.savedLoading) {
                Text(stringResource(R.string.saved_reading))
            } else if (state.savedListFailed) {
                Text(stringResource(R.string.err_saved_list))
            } else if (state.saved.isEmpty()) {
                Text(stringResource(R.string.saved_empty))
            }
            state.saved.forEach { route ->
                Row(
                    Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    Column(Modifier.weight(1f)) {
                        Text(route.name, fontWeight = FontWeight.Bold)
                        Text(copy.savedRow(route), style = MaterialTheme.typography.bodySmall)
                        if (route.id in state.deletingSavedIds) {
                            Text(stringResource(R.string.saved_deleting), style = MaterialTheme.typography.bodySmall)
                        }
                    }
                    TextButton(
                        onClick = { onOpen(route.id) },
                        enabled = route.id !in state.deletingSavedIds,
                    ) { Text(stringResource(R.string.saved_open)) }
                    WorkingIndicator(state.openingSavedId == route.id)
                    TextButton(
                        onClick = { onDelete(route.id) },
                        enabled = route.id !in state.deletingSavedIds && state.openingSavedId != route.id,
                    ) { Text(stringResource(R.string.saved_delete)) }
                    WorkingIndicator(route.id in state.deletingSavedIds)
                }
            }
            OutlinedTextField(
                value = state.savedName,
                onValueChange = onName,
                label = { Text(stringResource(R.string.saved_name_label)) },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Button(
                    onClick = onSave,
                    enabled = state.gpxBytes != null && state.selectedSegment >= 1 && !state.savingRoute,
                ) {
                    Text(stringResource(R.string.saved_button))
                }
                if (state.savingRoute) {
                    WorkingIndicator(true)
                    Text(stringResource(R.string.saved_saving))
                }
            }
            Text(
                stringResource(R.string.saved_privacy),
                style = MaterialTheme.typography.bodySmall,
            )
            SectionError(ErrorAt.Saved, state)
        }
    }
}

@Composable
fun ResultCard(result: TripResult, selectedBase: String) {
    val copy = rememberCopy()
    val metrics = result.metrics
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text(stringResource(R.string.result_title, copy.dateTime(result.departure)), style = MaterialTheme.typography.titleMedium)
            result.travel?.let { Text(stringResource(R.string.result_timed, it)) }
            if (!metrics.estimate) {
                Text(
                    stringResource(R.string.result_no_estimate),
                    style = MaterialTheme.typography.titleMedium,
                    color = MaterialTheme.colorScheme.error,
                )
                Text(copy.noEstimateReason(metrics.noEstimateReason))
            } else {
                Text(stringResource(R.string.metrics_rain, metrics.rainMM?.let { copy.fixed2(it) } ?: "?"))
                Text(
                    stringResource(
                        R.string.metrics_wet_peak,
                        copy.formatDuration(metrics.wetSeconds),
                        metrics.peakMMPerHour?.let { copy.fixed1(it) } ?: "?",
                    ),
                )
                Text(copy.resultCoverage(metrics))
            }
            TimelineBlock(result.timeline, result.timelineTruncated)
            // A candidate row's timeline stands at its comparison's answer
            // time — re-aging it live would pair a frozen verdict with a
            // fresh clock; the trip panel's own evaluation lives on (issue
            // #50 criterion 5).
            result.products.forEach { product -> ProductBlock(copy, product, live = !result.fromComparison) }
            copy.mixedSourceNote(result.products)?.let { Text(it) }
            copy.fallbackNotes(result.products, selectedBase).forEach { Text(it) }
            result.weather.notices.forEach { Text(copy.noticeText(it)) }
            ProvenanceBlock(result.weather.provenanceParts)
        }
    }
}

@Composable
fun ProvenanceBlock(provenance: List<ProvenancePart>) {
    if (provenance.isEmpty()) return
    val copy = rememberCopy()
    Text(stringResource(R.string.provenance_title), fontWeight = FontWeight.Bold)
    // The indent belongs to the layout, not to leading spaces in the
    // sentence, so a right-to-left translation indents on its own edge.
    provenance.forEach {
        Text(copy.provenanceText(it), Modifier.padding(start = 16.dp), style = MaterialTheme.typography.bodySmall)
    }
}

/**
 * A time is either the common `Now` choice or a local date and time selected
 * in Material's clock. Saving the selection at the model seam keeps display
 * formatting separate from the timestamp the binding receives.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun DepartureTimeField(
    label: Int,
    choice: DepartureTime,
    answerTime: Instant,
    zone: ZoneId,
    onChoice: (DepartureTime) -> Unit,
    onRefreshTime: () -> Unit,
    onPickerVisibilityChanged: (Boolean) -> Unit,
    modifier: Modifier = Modifier,
) {
    val copy = rememberCopy()
    val today = LocalDateTime.ofInstant(answerTime, zone).toLocalDate()
    val selected = choice.resolvedLocalDateTime(answerTime, zone)
    val formatted = if (choice == DepartureTime.Now) {
        stringResource(R.string.time_now)
    } else {
        stringResource(
            if (selected.toLocalDate() == today) R.string.time_selected_today else R.string.time_selected_tomorrow,
            copy.time(selected, zone),
        )
    }
    var pickerOpen by remember { mutableStateOf(false) }

    Column(modifier) {
        Text(stringResource(label), style = MaterialTheme.typography.labelLarge)
        OutlinedButton(
            onClick = {
                onRefreshTime()
                onPickerVisibilityChanged(true)
                pickerOpen = true
            },
            modifier = Modifier.fillMaxWidth(),
        ) {
            Text(stringResource(R.string.time_choice, stringResource(label), formatted))
        }
    }

    if (pickerOpen) {
        val pickerToday = today
        var tomorrow by remember(choice, today) {
            mutableStateOf(selected.toLocalDate().isAfter(today))
        }
        var keyboardInput by remember(choice) { mutableStateOf(false) }
        val timePicker = rememberTimePickerState(
            initialHour = selected.hour,
            initialMinute = selected.minute,
            is24Hour = copy.use24HourTime(),
        )
        AlertDialog(
            onDismissRequest = {
                pickerOpen = false
                onPickerVisibilityChanged(false)
            },
            title = { Text(stringResource(R.string.time_picker_title, stringResource(label))) },
            text = {
                Column(horizontalAlignment = Alignment.CenterHorizontally) {
                    Text(stringResource(R.string.time_picker_day), style = MaterialTheme.typography.labelLarge)
                    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        FilterChip(
                            selected = !tomorrow,
                            onClick = { tomorrow = false },
                            label = { Text(stringResource(R.string.time_today)) },
                        )
                        FilterChip(
                            selected = tomorrow,
                            onClick = { tomorrow = true },
                            label = { Text(stringResource(R.string.time_tomorrow)) },
                        )
                    }
                    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        FilterChip(
                            selected = !keyboardInput,
                            onClick = { keyboardInput = false },
                            label = { Text(stringResource(R.string.time_mode_clock)) },
                        )
                        FilterChip(
                            selected = keyboardInput,
                            onClick = { keyboardInput = true },
                            label = { Text(stringResource(R.string.time_mode_keyboard)) },
                        )
                    }
                    if (keyboardInput) TimeInput(state = timePicker) else TimePicker(state = timePicker)
                }
            },
            confirmButton = {
                TextButton(onClick = {
                    val date = pickerToday.plusDays(if (tomorrow) 1 else 0)
                    onChoice(DepartureTime.Picked(LocalDateTime.of(date, LocalTime.of(timePicker.hour, timePicker.minute))))
                    pickerOpen = false
                    onPickerVisibilityChanged(false)
                }) {
                    Text(stringResource(R.string.time_picker_set))
                }
            },
            dismissButton = {
                TextButton(onClick = {
                    pickerOpen = false
                    onPickerVisibilityChanged(false)
                }) {
                    Text(stringResource(R.string.time_picker_cancel))
                }
            },
        )
    }
}

/**
 * The window: the two instants the traveler is willing to leave between and
 * the interval to weigh within them. Both endpoints are always answered for,
 * whether or not the spacing lands on the later one, so a window never
 * overlooks the last departure one could still take.
 */
@Composable
fun WindowCard(
    state: UiState,
    answerTime: Instant,
    zone: ZoneId,
    onEarliest: (DepartureTime) -> Unit,
    onLatest: (DepartureTime) -> Unit,
    onSpacing: (Int) -> Unit,
    onSpacingText: (String) -> Unit,
    onCompare: () -> Unit,
    onRefreshTime: () -> Unit,
    onPickerVisibilityChanged: (Boolean) -> Unit,
) {
    val copy = rememberCopy()
    val enteredSpacingSeconds = parseSpacingSeconds(state.spacingText)
    val validSpacing = enteredSpacingSeconds != null
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Text(stringResource(R.string.window_title), style = MaterialTheme.typography.titleMedium)
            DepartureTimeField(
                label = R.string.window_earliest_label,
                choice = state.earliest,
                answerTime = answerTime,
                zone = zone,
                onChoice = onEarliest,
                onRefreshTime = onRefreshTime,
                onPickerVisibilityChanged = onPickerVisibilityChanged,
            )
            DepartureTimeField(
                label = R.string.window_latest_label,
                choice = state.latest,
                answerTime = answerTime,
                zone = zone,
                onChoice = onLatest,
                onRefreshTime = onRefreshTime,
                onPickerVisibilityChanged = onPickerVisibilityChanged,
            )
            Text(stringResource(R.string.spacing_quick_picks), style = MaterialTheme.typography.labelLarge)
            Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
                listOf(5, 10, 15, 30).forEach { minutes ->
                    val seconds = minutes * 60L
                    FilterChip(
                        selected = state.spacingSeconds == seconds && enteredSpacingSeconds == seconds,
                        onClick = { onSpacing(minutes) },
                        label = { Text(stringResource(R.string.dur_minutes, minutes.toString())) },
                    )
                }
            }
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(stringResource(R.string.window_every))
                OutlinedTextField(
                    value = state.spacingText,
                    onValueChange = onSpacingText,
                    isError = !validSpacing,
                    supportingText = if (validSpacing) null else {
                        { Text(stringResource(R.string.spacing_invalid)) }
                    },
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Decimal),
                    modifier = Modifier.width(100.dp),
                    singleLine = true,
                )
                Text(stringResource(R.string.window_min_both))
            }
            copy.coarseAnsweredNote(state.snapshot, state.spacingSeconds)?.let {
                Text(it, style = MaterialTheme.typography.bodySmall)
            }
            SectionError(ErrorAt.Window, state)
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                Button(onClick = onCompare, enabled = validSpacing) {
                    Text(stringResource(R.string.window_compare))
                }
                WorkingIndicator(state.comparing)
            }
        }
    }
}

/**
 * A compared window. The candidates keep their order and their own numbers,
 * the recommendation states how many it was chosen among and what that does
 * not promise, and a row can be tapped to be asked where its trip is wet.
 */
@Composable
fun ComparisonCard(
    comparison: Comparison,
    inspecting: String?,
    error: ScreenError?,
    onInspect: (String) -> Unit,
    selectedBase: String,
) {
    val copy = rememberCopy()
    val recommendation = comparison.recommendation
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text(stringResource(R.string.comparison_title), style = MaterialTheme.typography.titleMedium)
            Text(copy.comparisonLine(comparison))
            // The products this whole window was answered from, each with
            // its own age against its own limit — one set at one answer
            // time, which is what keeps every row comparable with every
            // other (issue #50 criterion 5). Each at its answer-time age,
            // not this screen's clock: the ranking below was computed at
            // that instant, and the panel sits on one frozen answer
            // (issue #50 criterion 5).
            comparison.weather.products.forEach { product -> ProductBlock(copy, product, live = false) }
            copy.fallbackNotes(comparison.weather.products, selectedBase).forEach { Text(it) }
            comparison.weather.notices.forEach { Text(copy.noticeText(it)) }
            if (recommendation != null) {
                Text(copy.recommendationLine(comparison), fontWeight = FontWeight.Bold)
                Text(copy.rankingScopeNote(comparison))
                copy.mixedSourceNote(recommendation.products)?.let { Text(it) }
                TimelineBlock(recommendation.timeline, recommendation.timelineTruncated)
            } else {
                Text(
                    stringResource(R.string.comparison_no_rec),
                    style = MaterialTheme.typography.titleMedium,
                    color = MaterialTheme.colorScheme.error,
                )
                Text(copy.noRecommendationReason(comparison.noRecommendationReason))
                Text(copy.comparisonCovered(comparison))
            }
            Text(stringResource(R.string.comparison_all), fontWeight = FontWeight.Bold)
            comparison.candidates.forEach { candidate ->
                // A tapped row carries its own work sign: the traveler
                // asked about this departure, and the answer is on its way
                // to this line, not to a button elsewhere on the screen
                // (issue #42 criterion 6).
                Row(
                    Modifier
                        .fillMaxWidth()
                        .clickable { onInspect(candidate.departure) }
                        .padding(vertical = 4.dp),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    Column(Modifier.weight(1f)) {
                        Text(
                            copy.candidateLine(candidate, includeSeconds = comparison.spacingSeconds % 60L != 0L),
                            fontWeight = if (candidate.departure == recommendation?.departure) FontWeight.Bold else null,
                        )
                        if (error?.row == candidate.departure) Text(
                            copy.errorText(error),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.error,
                        )
                    }
                    if (inspecting == candidate.departure) WorkingIndicator(true)
                }
            }
            // What a comparison never can say belongs to the whole panel,
            // not to the branch that found a winner: candidates shown
            // without one are still deterministic answers about minutes
            // between the ones tested.
            Text(copy.comparisonNote(comparison))
            Text(stringResource(R.string.comparison_tap), style = MaterialTheme.typography.bodySmall)
            // The comparison answered from one snapshot, so its source is
            // stated once here rather than left to the weather card, which
            // can come back describing a newer forecast.
            ProvenanceBlock(comparison.weather.provenanceParts)
        }
    }
}

/**
 * The stretches of one trip in the order they are met: when they fall and
 * how far along the route, with the depth and peak of those minutes.
 * Minutes the forecast cannot speak for are named as such, because a gap in
 * the evidence is the one thing a traveler must not read as a dry stretch.
 */
@Composable
fun TimelineBlock(timeline: List<Stretch>, truncated: Boolean) {
    if (timeline.isEmpty()) return
    val copy = rememberCopy()
    Text(stringResource(R.string.timeline_title), fontWeight = FontWeight.Bold)
    timeline.forEach { Text(copy.stretchLine(it), style = MaterialTheme.typography.bodySmall) }
    if (truncated) {
        Text(stringResource(R.string.timeline_truncated), style = MaterialTheme.typography.bodySmall)
    }
}

/** The failure the ViewModel named, stated inside the section that failed
 *  (issue #42 criterion 6) — never at the top of a scroll the traveler has
 *  already left behind. */
@Composable
fun SectionError(at: ErrorAt, state: UiState) {
    // A failure that names a comparison row states itself there instead
    // (issue #42 criterion 6).
    val error = state.error?.takeIf { it.at == at && it.row == null } ?: return
    val copy = rememberCopy()
    Card(colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.errorContainer)) {
        Text(copy.errorText(error), Modifier.padding(12.dp))
    }
}

/** A section that is at work says so, beside the button that asked for it
 *  (issue #42 criterion 6): an answer on its way is never a frozen screen. */
@Composable
fun WorkingIndicator(working: Boolean) {
    if (!working) return
    Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        CircularProgressIndicator(Modifier.size(20.dp))
        Text(stringResource(R.string.working))
    }
}

/** A clock the screen recomposes against, so age and staleness advance on an
 * open, untouched screen rather than freezing at the moment it was drawn. */
@Composable
fun nowTick(): Instant {
    var now by remember { mutableStateOf(Instant.now()) }
    LaunchedEffect(Unit) {
        while (true) {
            delay(30_000)
            now = Instant.now()
        }
    }
    return now
}

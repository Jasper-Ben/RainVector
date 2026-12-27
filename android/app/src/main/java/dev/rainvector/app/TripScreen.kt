// SPDX-License-Identifier: MIT
package dev.rainvector.app

import android.app.Activity
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.compose.setContent
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.runtime.getValue
import androidx.compose.runtime.setValue
import kotlinx.coroutines.delay
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.PasswordVisualTransformation
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import androidx.compose.foundation.clickable
import java.io.File
import java.io.InputStream
import java.time.Duration
import java.time.Instant
import kotlin.math.floor


class MainActivity : ComponentActivity() {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
    private lateinit var model: TripViewModel

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val dir = File(filesDir, "weather/knmi").also { it.mkdirs() }
        // Saved routes live beside the weather and not inside it: deleting
        // one cannot move the other, and neither travels with the other's
        // clearing (issue #16 criterion 3). filesDir is app-private, and the
        // manifest keeps all of it out of cloud backup (DESIGN.md 7.1).
        val routes = File(filesDir, "saved-routes").also { it.mkdirs() }
        // Cache credentials and the direct-mode provider key share one
        // Keystore-backed vault file that lives outside every backup set:
        // no cloud sync, no device-to-device transfer, no export carries a
        // password or a key off the device that was given it (issue #1
        // story 42; issue #17 criterion 2; issue #18 criterion 1).
        val credentials = SecretVault(
            File(noBackupFilesDir, "cache-credentials.bin"),
            KeystoreCipherBox(),
        )
        model = TripViewModel(
            backend = GoBackend(),
            gate = SettingsStore(applicationContext),
            secrets = credentials,
            apiKeys = credentials,
            weatherDir = dir.absolutePath,
            routesDir = routes.absolutePath,
            scope = scope,
        )
        setContent { MaterialTheme { TripScreen(model) { contentUri ->
            contentUri?.let { uri ->
                // The generation is taken at the pick, before any reading:
                // if a second file is picked while this one is still being
                // read, this read's answer can no longer be published. The
                // file itself is read off the main thread and bounded while
                // reading, so the binding's 32 MiB limit holds even for a
                // file that would exhaust memory before Go would check it
                // (DESIGN.md 8).
                val generation = model.importStarted()
                scope.launch {
                    runCatching {
                        withContext(Dispatchers.IO) {
                            contentResolver.openInputStream(uri)?.use { readBounded(it, 32L shl 20) }
                        }
                    }
                        .onSuccess { bytes ->
                            if (bytes != null) model.imported(bytes, generation)
                            else model.importFailed("the picker offered no contents", generation)
                        }
                        .onFailure { model.importFailed(it.message ?: "the picked file could not be read", generation) }
                }
            }
        } } }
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
        scope.cancel()
        super.onDestroy()
    }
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


@Composable
fun TripScreen(model: TripViewModel, onPicked: (android.net.Uri?) -> Unit) {
    val state by model.state.collectAsState()
    val picker = rememberLauncherForActivityResult(ActivityResultContracts.OpenDocument()) { uri ->
        uri?.let(onPicked)
    }

    if (!state.confirmed) {
        ConfirmPage(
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
            onSetUpDirect = model::startDirectSetup,
            onCancelDirect = model::cancelDirectSetup,
            onKey = model::setDraftKey,
            onTestKey = model::testKey,
            onSaveDirect = model::saveDirectSource,
            onClearKey = model::clearDirectKey,
        )
        return
    }

    Column(
        Modifier
            .fillMaxSize()
            .verticalScroll(rememberScrollState())
            .padding(16.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        Text("RainVector", style = MaterialTheme.typography.titleLarge)
        state.error?.let {
            Card(colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.errorContainer)) {
                Text(it, Modifier.padding(12.dp))
            }
        }
        SnapshotCard(state, onRefresh = model::refresh, onChangeSource = model::startCacheSetup, onSetUpDirect = model::startDirectSetup)
        if (state.editingSource) {
            SourceEditor(
                state = state,
                onBase = model::setDraftBase,
                onUser = model::setDraftUser,
                onPassword = model::setDraftPassword,
                onTest = model::testConnection,
                onSave = model::savePrivateSource,
                onCancel = model::cancelCacheSetup,
                onClearCredential = model::clearCredential,
                onChooseHosted = model::confirmHosted,
                onChooseDirect = model::startDirectSetup,
            )
        }
        if (state.editingDirect) {
            DirectEditor(
                state = state,
                onKey = model::setDraftKey,
                onTestKey = model::testKey,
                onSave = model::saveDirectSource,
                onCancel = model::cancelDirectSetup,
                onClearKey = model::clearDirectKey,
                onChooseHosted = model::confirmHosted,
                onChooseCache = model::startCacheSetup,
            )
        }
        RouteCard(state, onPick = { picker.launch(arrayOf("*/*")) }, onSelect = model::selectSegment,
            onSpeed = model::setSpeed, onRecorded = model::setUseRecorded)
        SavedRoutesCard(state, onName = model::setSavedName, onSave = model::saveRoute,
            onOpen = model::openSaved, onDelete = model::deleteSaved)
        if (state.segments != null && state.selectedSegment >= 1) {
            OutlinedTextField(
                value = state.departure,
                onValueChange = model::setDeparture,
                label = { Text("Departure (RFC 3339, blank = now)") },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            Button(onClick = model::evaluate) { Text("Evaluate trip") }
            WindowCard(
                state,
                onEarliest = model::setEarliest,
                onLatest = model::setLatest,
                onSpacing = model::setSpacing,
                onCompare = model::compare,
            )
        }
        state.result?.let { ResultCard(it) }
        state.comparison?.let { comparison ->
            ComparisonCard(comparison, onInspect = { departure -> model.inspectCandidate(departure, comparison.stamp) })
        }
    }
}

@Composable
fun ConfirmPage(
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
    onSetUpDirect: () -> Unit,
    onCancelDirect: () -> Unit,
    onKey: (String) -> Unit,
    onTestKey: () -> Unit,
    onSaveDirect: () -> Unit,
    onClearKey: () -> Unit,
) {
    Column(
        Modifier.padding(24.dp).fillMaxSize().verticalScroll(rememberScrollState()),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        Text("Choose the weather source", style = MaterialTheme.typography.headlineSmall)
        Text(
            "RainVector evaluates trips entirely on this device. A forecast only arrives when you " +
                "press Refresh, and the request says nothing about any route, departure or position. " +
                "Until you choose, this app contacts nothing at all."
        )
        Text("Hosted cache: ${state.hostedBase}", fontWeight = FontWeight.Bold)
        Text(
            "The hosted cache redistributes KNMI forecasts (CC BY 4.0) and never receives travel " +
                "plans. You can run or use a RainVector-compatible cache of your own instead; " +
                "nothing you type here is contacted until you test or refresh it."
        )
        Button(onClick = onConfirm) { Text("Use the hosted cache") }
        OutlinedButton(onClick = onSetUpPrivate) { Text("Use a cache of my own") }
        OutlinedButton(onClick = onSetUpDirect) { Text("Use KNMI with my own key") }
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
                onChooseHosted = onConfirm,
                onChooseDirect = onSetUpDirect,
            )
        }
        if (state.editingDirect) {
            DirectEditor(
                state = state,
                onKey = onKey,
                onTestKey = onTestKey,
                onSave = onSaveDirect,
                onCancel = onCancelDirect,
                onClearKey = onClearKey,
                onChooseHosted = onConfirm,
                onChooseCache = onSetUpPrivate,
            )
        }
    }
}

/**
 * The direct-mode key editor (issue #18 criterion 1): the traveler's own
 * KNMI Open Data key, typed once, tested with one bounded question, and
 * kept in the Keystore-backed vault that backups never carry. Editing the
 * field changes nothing; Save stores the key and makes direct mode the
 * source, a blank field leaves a saved key standing, and deletion is this
 * screen's own button. What a refresh then sends — your IP address and the
 * moment of the request, and nothing about any route — is said here,
 * before it is true (DESIGN.md 4.3).
 */
@Composable
fun DirectEditor(
    state: UiState,
    onKey: (String) -> Unit,
    onTestKey: () -> Unit,
    onSave: () -> Unit,
    onCancel: () -> Unit,
    onClearKey: () -> Unit,
    onChooseHosted: () -> Unit,
    onChooseCache: () -> Unit,
) {
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Text("KNMI directly, with your key", style = MaterialTheme.typography.titleMedium)
            Text(
                "Direct refreshes ask KNMI's own API with a personal Open Data key " +
                    "(free under KNMI's data terms) and involve no RainVector service at all — " +
                    "KNMI sees your IP address and the moment of each request, nothing about " +
                    "your route or position. The key is kept in this device's Keystore-backed " +
                    "storage and never leaves it: not in backups, not in exports, not in any " +
                    "request header but KNMI's own."
            )
            // The link to the provider's own registration and terms (DESIGN.md 4.3):
            // the browser says who holds the key, not this app, which asks for none.
            val browser = androidx.compose.ui.platform.LocalContext.current
            TextButton(onClick = {
                browser.startActivity(
                    android.content.Intent(
                        android.content.Intent.ACTION_VIEW,
                        android.net.Uri.parse("https://developer.dataplatform.knmi.nl/register"),
                    ),
                )
            }) { Text("Register with the KNMI developer portal (opens the browser)") }
            TextButton(onClick = onChooseHosted) { Text("Use the RainVector cache instead") }
            TextButton(onClick = onChooseCache) { Text("Use a cache of my own instead") }
            OutlinedTextField(
                value = state.draftKey,
                onValueChange = onKey,
                label = {
                    Text(if (state.hasSavedKey) "Replace key (blank keeps the saved one)"
                    else "KNMI Open Data key")
                },
                singleLine = true,
                visualTransformation = PasswordVisualTransformation(),
                keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Password),
                modifier = Modifier.fillMaxWidth(),
            )
            if (state.hasSavedKey) {
                TextButton(onClick = onClearKey) { Text("Delete the saved key") }
            }
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Button(onClick = onTestKey, enabled = state.keyCheck != ConnectionState.Running) {
                    Text("Test key")
                }
                Button(onClick = onSave) { Text("Save & use") }
                TextButton(onClick = onCancel) { Text("Cancel") }
            }
            when (val check = state.keyCheck) {
                ConnectionState.Running -> CircularProgressIndicator(Modifier.size(20.dp))
                is ConnectionState.Done -> when (check.status) {
                    "ok" -> Text("KNMI accepts this key — newest forecast file: ${check.message ?: "?"}",
                        color = MaterialTheme.colorScheme.primary)
                    else -> Text("KNMI refused (${check.kind ?: "?"}): ${check.message ?: ""}",
                        color = MaterialTheme.colorScheme.error)
                }
                else -> {}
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
    onChooseDirect: () -> Unit,
) {
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Text("Your own cache", style = MaterialTheme.typography.titleMedium)
            // The way back to the hosted cache lives here as well as on
            // the first screen: a source is changeable at any time, and
            // whoever is editing a self-hosted address is the person most
            // likely to want it (DESIGN.md 4.3.1; issue #1 story 18).
            TextButton(onClick = onChooseHosted) { Text("Use the RainVector cache instead") }
            TextButton(onClick = onChooseDirect) { Text("Use KNMI with my own key instead") }
            OutlinedTextField(
                value = state.draftBase,
                onValueChange = onBase,
                label = { Text("Cache address (https://host:port/prefix)") },
                singleLine = true,
                isError = state.draftProblem != null,
                supportingText = state.draftProblem?.let { { Text(it) } },
                modifier = Modifier.fillMaxWidth(),
            )
            OutlinedTextField(
                value = state.draftUser,
                onValueChange = onUser,
                label = { Text("User (optional)") },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            OutlinedTextField(
                value = state.draftPassword,
                onValueChange = onPassword,
                label = {
                    Text(if (state.hasSavedCredential) "Replace password (blank keeps the saved one)"
                    else "Password (optional)")
                },
                singleLine = true,
                visualTransformation = PasswordVisualTransformation(),
                keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Password),
                modifier = Modifier.fillMaxWidth(),
            )
            if (state.hasSavedCredential) {
                TextButton(onClick = onClearCredential) { Text("Delete the saved credential") }
            }
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Button(onClick = onTest, enabled = state.connection != ConnectionState.Running) {
                    Text("Test connection")
                }
                Button(onClick = onSave, enabled = state.validatedDraftBase != null) { Text("Save & use") }
                TextButton(onClick = onCancel) { Text("Cancel") }
            }
            when (val connection = state.connection) {
                ConnectionState.Running -> CircularProgressIndicator(Modifier.size(20.dp))
                is ConnectionState.Done -> when (connection.status) {
                    "ok" -> {
                        Text("Reachable, speaks protocol ${connection.message ?: "?"} — serves ${connection.forecasts.joinToString()}",
                            color = MaterialTheme.colorScheme.primary)
                    }
                    else -> Text("Would not refresh here (${connection.kind ?: "?"}): ${connection.message ?: ""}",
                        color = MaterialTheme.colorScheme.error)
                }
                else -> {}
            }
        }
    }
}

@Composable
fun SnapshotCard(
    state: UiState,
    onRefresh: () -> Unit,
    onChangeSource: () -> Unit,
    onSetUpDirect: () -> Unit,
) {
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text("Weather source", style = MaterialTheme.typography.titleMedium)
            val snapshot = state.snapshot
            when (val source = state.source) {
                is WeatherSource.Hosted -> Text("Hosted cache: ${source.base}")
                is WeatherSource.SelfHosted -> Text("Your cache: ${source.base}")
                is WeatherSource.Direct -> Text("KNMI directly, with your own key")
            }
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                TextButton(onClick = onChangeSource) { Text("Change weather source") }
                if (state.source !is WeatherSource.Direct) {
                    TextButton(onClick = onSetUpDirect) { Text("Use KNMI with my own key") }
                }
            }
            when {
                snapshot == null -> Text("Reading local weather…")
                !snapshot.installed -> Text("No forecast installed from this source yet. Refreshing downloads one for offline use.")
                !snapshot.usable -> Text("The installed snapshot cannot be read (${snapshot.reason ?: "?"}). Refresh again.")
                else -> {
                    val (age, stale) = liveAge(snapshot, nowTick())
                    Text("Forecast reference: ${snapshot.reference}")
                    Text("Age: ${formatDuration(age)}" + (if (stale) " — stale" else " — fresh"))
                    Text("Predicted: ${snapshot.validFrom} .. ${snapshot.validTo}")
                    Text("Measured:  ${snapshot.measuredFrom} .. ${snapshot.measuredTo}")
                    Text("From: ${snapshot.base}")
                }
            }
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Button(onClick = onRefresh, enabled = state.refresh != RefreshState.Running) {
                    Text("Refresh weather")
                }
                when (val refresh = state.refresh) {
                    RefreshState.Running -> CircularProgressIndicator(Modifier.size(20.dp))
                    is RefreshState.Done -> Text(refreshLine(refresh, state.source is WeatherSource.Direct))
                    else -> {}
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
    onSpeed: (Double) -> Unit,
    onRecorded: (Boolean) -> Unit,
) {
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text("Route", style = MaterialTheme.typography.titleMedium)
            OutlinedButton(onClick = onPick) { Text("Import GPX") }
            val segments = state.segments
            if (segments == null) {
                Text("No route imported yet. Importing asks no permission and sends nothing anywhere.")
            } else {
                Text(if (segments.size > 1) "Select one continuous segment:" else "One continuous segment:")
                segments.forEach { segment ->
                    Row(
                        Modifier.selectable(
                            selected = state.selectedSegment == segment.index,
                            onClick = { onSelect(segment.index) },
                        ).padding(4.dp),
                    ) {
                        RadioButton(selected = state.selectedSegment == segment.index, onClick = { onSelect(segment.index) })
                        Text("  ${segment.summary}")
                    }
                }
                if (state.selectedSegment >= 1) {
                    val chosen = segments.firstOrNull { it.index == state.selectedSegment }
                    Text("Timing:")
                    Row(Modifier, Arrangement.Start) {
                        RadioButton(
                            selected = !state.useRecorded,
                            onClick = { onSpeed(state.speedKMH) },
                        )
                        Text("speed")
                        OutlinedTextField(
                            value = state.speedKMH.toString(),
                            onValueChange = { it.toDoubleOrNull()?.let(onSpeed) },
                            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number),
                            modifier = Modifier.width(110.dp),
                            singleLine = true,
                        )
                        Text(" km/h")
                    }
                    Row(
                        Modifier.selectable(selected = state.useRecorded, enabled = chosen?.recordedUsable == true,
                            onClick = { onRecorded(true) }),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        RadioButton(
                            selected = state.useRecorded,
                            enabled = chosen?.recordedUsable == true,
                            onClick = { onRecorded(true) },
                        )
                        Text("recorded timings" + if (chosen?.recordedUsable == false) " (this segment has none)" else "")
                    }
                }
            }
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
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text("Saved routes", style = MaterialTheme.typography.titleMedium)
            if (state.saved.isEmpty()) {
                Text("Nothing saved yet. An imported route stays on this screen until you save it.")
            }
            state.saved.forEach { route ->
                Row(
                    Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    Column(Modifier.weight(1f)) {
                        Text(route.name, fontWeight = FontWeight.Bold)
                        Text(
                            route.summary + " — segment ${route.segment}, " +
                                when (route.travel) {
                                    "recorded" -> "recorded timings"
                                    "speed" -> "${route.speedKMH} km/h"
                                    // A route saved without a preference says so,
                                    // rather than wearing the screen's default.
                                    else -> "clock chosen when used"
                                },
                            style = MaterialTheme.typography.bodySmall,
                        )
                    }
                    TextButton(onClick = { onOpen(route.id) }) { Text("Open") }
                    TextButton(onClick = { onDelete(route.id) }) { Text("Delete") }
                }
            }
            OutlinedTextField(
                value = state.savedName,
                onValueChange = onName,
                label = { Text("Name this route") },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            Button(
                onClick = onSave,
                enabled = state.gpxBytes != null && state.selectedSegment >= 1,
            ) {
                Text("Save this route")
            }
            Text(
                "Saving, opening and deleting contact nothing: they read and write " +
                    "this device's own store, excluded from cloud backup.",
                style = MaterialTheme.typography.bodySmall,
            )
        }
    }
}

@Composable
fun ResultCard(result: TripResult) {
    val metrics = result.metrics
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text("Trip at ${result.departure}", style = MaterialTheme.typography.titleMedium)
            if (result.travel != null) Text("Timed by ${result.travel}")
            if (!metrics.estimate) {
                Text("No estimate", style = MaterialTheme.typography.titleMedium, color = MaterialTheme.colorScheme.error)
                Text(metrics.noEstimateReason
                    ?: "the forecast gives no rate anywhere on this trip; that is not evidence of a dry ride")
            } else {
                Text("Rain: ${metrics.rainMM?.let { String.format("%.2f", it) } ?: "?"} mm")
                Text("Wet: ${formatDuration(metrics.wetSeconds)}   Peak: ${metrics.peakMMPerHour?.let { String.format("%.1f", it) } ?: "?"} mm/h")
                Text(
                    "Coverage: " + coveragePhrase(metrics) +
                        if (metrics.complete) " — complete" else "",
                )
            }
            TimelineBlock(result.timeline, result.timelineTruncated)
            Text(snapshotLine(result.reference, result.ageSeconds, result.stale))
            Text("Predicted: ${result.validFrom} .. ${result.validTo}")
            Text("Measured:  ${result.measuredFrom} .. ${result.measuredTo}")
            if (result.provenance.isNotEmpty()) {
                Text("Provenance:", fontWeight = FontWeight.Bold)
                result.provenance.forEach { Text("  $it", style = MaterialTheme.typography.bodySmall) }
            }
        }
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
    onEarliest: (String) -> Unit,
    onLatest: (String) -> Unit,
    onSpacing: (Int) -> Unit,
    onCompare: () -> Unit,
) {
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text("Departure window", style = MaterialTheme.typography.titleMedium)
            OutlinedTextField(
                value = state.earliest,
                onValueChange = onEarliest,
                label = { Text("Earliest (RFC 3339, blank = now)") },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            OutlinedTextField(
                value = state.latest,
                onValueChange = onLatest,
                label = { Text("Latest (RFC 3339, blank = now)") },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text("Every")
                OutlinedTextField(
                    value = state.spacingMinutes.toString(),
                    onValueChange = { it.toIntOrNull()?.let(onSpacing) },
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number),
                    modifier = Modifier.width(80.dp),
                    singleLine = true,
                )
                Text("min — both ends included")
            }
            Button(onClick = onCompare) { Text("Compare departures") }
        }
    }
}

/**
 * A compared window. The candidates keep their order and their own numbers,
 * the recommendation states how many it was chosen among and what that does
 * not promise, and a row can be tapped to be asked where its trip is wet.
 */
@Composable
fun ComparisonCard(comparison: Comparison, onInspect: (String) -> Unit) {
    val recommendation = comparison.recommendation
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text("Departure comparison", style = MaterialTheme.typography.titleMedium)
            // The window is stated as the instants it was asked with, dates
            // and all: two endpoints on either side of midnight are not the
            // same window their clock times would describe.
            Text(
                "${comparison.earliest} .. ${comparison.latest} every " +
                    "${formatDuration(comparison.spacingSeconds)} · ${formatDuration(comparison.travelSeconds)} per trip" +
                    (comparison.travel?.let { " by $it timings" } ?: "")
            )
            comparison.snapshot?.let { snapshot ->
                val (age, stale) = liveAge(snapshot, nowTick())
                Text(snapshotLine(snapshot.reference, age, stale, snapshot.staleAfterSeconds))
                Text("Predicted: ${snapshot.validFrom} .. ${snapshot.validTo}")
                Text("Measured:  ${snapshot.measuredFrom} .. ${snapshot.measuredTo}")
            }
            if (recommendation != null) {
                Text(
                    "Recommended ${recommendation.departure} — best of the ${comparison.covered} fully " +
                        "covered candidates by rain depth, then wet duration, then earliest departure",
                    fontWeight = FontWeight.Bold,
                )
                Text(
                    "That is the best among the ${comparison.candidates.size} departures tested here, not a claim " +
                        "about every instant between them."
                )
                TimelineBlock(recommendation.timeline, recommendation.timelineTruncated)
            } else {
                Text("No recommendation", style = MaterialTheme.typography.titleMedium, color = MaterialTheme.colorScheme.error)
                Text(
                    comparison.noRecommendationReason
                        ?: "every candidate has travel time the forecast cannot speak for, which is not evidence of a dry ride"
                )
                Text("Covered: ${comparison.covered} of ${comparison.candidates.size} candidates.")
            }
            Text("All candidates", fontWeight = FontWeight.Bold)
            comparison.candidates.forEach { candidate ->
                Text(
                    candidateLine(candidate),
                    Modifier
                        .fillMaxWidth()
                        .clickable { onInspect(candidate.departure) }
                        .padding(vertical = 4.dp),
                    fontWeight = if (candidate.departure == recommendation?.departure) FontWeight.Bold else null,
                )
            }
            // What a comparison never can say belongs to the whole panel, not
            // to the branch that found a winner: candidates shown without one
            // are still deterministic answers about minutes between the ones
            // tested.
            Text(
                "Every answer here is a deterministic nowcast over the ${comparison.candidates.size} departures " +
                    "tested — minutes between them are not answered, and no rain probabilities or promise of " +
                    "staying dry is implied."
            )
            Text(
                "Tap a departure for where and when its trip is wet.",
                style = MaterialTheme.typography.bodySmall,
            )
            // The comparison answered from one snapshot, so its source is
            // stated once here rather than left to the weather card, which
            // can come back describing a newer forecast.
            comparison.snapshot?.provenance?.takeIf { it.isNotEmpty() }?.let { provenance ->
                Text("Provenance:", fontWeight = FontWeight.Bold)
                provenance.forEach { Text("  $it", style = MaterialTheme.typography.bodySmall) }
            }
        }
    }
}

/**
 * The stretches of one trip in the order they are met: when they fall and how
 * far along the route, with the depth and peak of those minutes. Minutes the
 * forecast cannot speak for are named as such, because a gap in the evidence
 * is the one thing a traveler must not read as a dry stretch.
 */
@Composable
fun TimelineBlock(timeline: List<Stretch>, truncated: Boolean) {
    if (timeline.isEmpty()) return
    Text("Where and when", fontWeight = FontWeight.Bold)
    timeline.forEach { Text(stretchLine(it), style = MaterialTheme.typography.bodySmall) }
    if (truncated) {
        Text(
            "The list stops here; the totals above counted every minute anyway.",
            style = MaterialTheme.typography.bodySmall,
        )
    }
}

/** One candidate row, as it is read: the numbers, and how much of the trip they describe. */
fun candidateLine(candidate: Candidate): String {
    val metrics = candidate.metrics
    if (!metrics.estimate) {
        return "${candidate.departure} · no estimate: " +
            (metrics.noEstimateReason ?: "the forecast gives no rate anywhere on this trip")
    }
    val depth = metrics.rainMM?.let { String.format("%.2f", it) } ?: "?"
    val peak = metrics.peakMMPerHour?.let { String.format("%.1f", it) } ?: "?"
    return "${candidate.departure} · $depth mm · ${formatDuration(metrics.wetSeconds)} wet · " +
        "peak $peak mm/h · ${coveragePhrase(metrics)}"
}

/** One stretch of a trip, said by when and by where at once. */
fun stretchLine(stretch: Stretch): String {
    val whenAlong = "from ${formatDuration(stretch.fromNanos / 1_000_000_000)} to " +
        formatDuration(stretch.toNanos / 1_000_000_000)
    val where = "${String.format("%.1f", stretch.fromMetres / 1000)} km to " +
        String.format("%.1f", stretch.toMetres / 1000) + " km"
    if (stretch.state == "unknown") {
        return "no forecast · $whenAlong · $where — the forecast says nothing there"
    }
    // Minutes that recorded no rain at all are named by their state alone: a
    // zero is an answer of its own, and printing one beside "dry" would make
    // the state look like an inference from it.
    val measured = listOfNotNull(
        stretch.rainMM?.takeIf { it > 0.0 }?.let { String.format("%.2f mm", it) },
        stretch.peakMMPerHour?.takeIf { it > 0.0 }?.let { "peak " + String.format("%.1f mm/h", it) },
    ).joinToString(", ")
    return listOf("${stretch.state} · $whenAlong · $where", measured)
        .filter { it.isNotEmpty() }
        .joinToString(" · ")
}


fun refreshLine(done: RefreshState.Done, direct: Boolean = false): String = when (done.status) {
    "refreshed" -> "Refreshed with a newer forecast."
    "current" -> if (direct) "Already current — nothing newer at KNMI."
    else "Already current — nothing newer at the cache."
    // Neutral about whose file is kept: the binding suppresses a snapshot
    // belonging to another cache and says so in a note, so this line must
    // not promise one the chosen cache has (issue #17 criterion 3).
    "keeping" -> "Nothing newer was accepted; what was installed before still stands."
    "failed" -> "Refresh failed: " + when (done.kind) {
        "unavailable" -> "nothing answered at the cache address."
        "unknown-host" -> "the cache name did not resolve."
        "untrusted" -> "the cache certificate is not one this device trusts."
        "unauthorized" -> "the cache refused the credential saved for this address; check the user and password it was given."
        "incompatible" -> "the cache speaks a protocol this build does not."
        "digest", "too-large" -> "the cache's bytes were not what it promised."
        "address" -> "the configured address is not one a cache may have."
        else -> done.message ?: "the refresh could not be completed."
    }
    else -> done.status
} + done.notes.firstOrNull()?.let { " ($it)" } ?: ""

/**
 * The age as of *now*, not as of the last status call: the screen's clock and
 * the binding's freshness limit (the same provisional fifteen minutes the
 * binding defaults to, carried in the status answer) decide stale or fresh
 * while the app sits open and offline (DESIGN.md 8, misleading forecasts).
 */
fun liveAge(snapshot: SnapshotInfo, now: Instant): Pair<Long?, Boolean> {
    val reference = snapshot.reference?.let { runCatching { Instant.parse(it) }.getOrNull() }
        ?: return snapshot.ageSeconds to (snapshot.stale == true)
    val age = maxOf(snapshot.ageSeconds ?: 0L, Duration.between(reference, now).seconds)
    return age to (age > (snapshot.staleAfterSeconds ?: 15L * 60))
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

fun formatDuration(seconds: Long?): String = when {
    seconds == null -> "?"
    seconds < 60 -> "$seconds s"
    seconds % 60 == 0L -> "${seconds / 60} min"
    // The odd seconds stay on the duration: a wet stretch of 10 min 40 s and
    // one of 11 min are different answers, and both print "10 min" the moment
    // the seconds are dropped.
    else -> "${seconds / 60} min ${seconds % 60} s"
}

/**
 * The forecast an answer came from: which one, how old, and whether its age
 * passed the freshness limit. A snapshot older than that limit but still
 * covering the trip keeps its recommendation (DESIGN.md 6.4), so the age is
 * stated beside the answer rather than replacing it — and named, because
 * "stale" without the limit it staled against is a warning nobody can check.
 */
fun snapshotLine(reference: String?, ageSeconds: Long?, stale: Boolean, staleAfterSeconds: Long? = null): String =
    when {
        !stale -> "Forecast $reference — age ${formatDuration(ageSeconds)}"
        staleAfterSeconds == null -> "Forecast $reference — age ${formatDuration(ageSeconds)} — stale"
        else -> "Forecast $reference — age ${formatDuration(ageSeconds)} — stale: older than the " +
            "${formatDuration(staleAfterSeconds)} freshness limit"
    }

/**
 * How much of a trip an answer speaks for, led by the share: that is the
 * number which survives the durations arriving in whole seconds, and it is
 * only ever rounded down, because a partial answer whose fractions rounded its
 * percentage up to 100% would state a covered trip (DESIGN.md 6.3) — the one
 * thing coverage exists to keep apart.
 */
fun coveragePhrase(metrics: TripMetrics): String {
    if (metrics.complete) return "all of the trip covered"
    val share = String.format("%.1f", floor(metrics.coveragePercent * 10.0) / 10.0)
    val covered = formatDuration(metrics.coveredSeconds)
    val total = formatDuration(metrics.totalSeconds)
    // Where the truncated durations do differ they are worth setting out, and
    // named as what they are: the binding floors each duration at a whole
    // second, so 0.9 s of answered travel arrives as 0 s and never as the
    // second nearest to it.
    val where = if (covered == total) "" else " ($covered of $total, whole seconds rounded down)"
    return "$share% of the trip covered$where — the numbers describe that part only"
}

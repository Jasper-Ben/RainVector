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
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.File
import java.io.InputStream
import java.time.Duration
import java.time.Instant


class MainActivity : ComponentActivity() {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
    private lateinit var model: TripViewModel

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val dir = File(filesDir, "weather/knmi").also { it.mkdirs() }
        model = TripViewModel(
            backend = GoBackend(),
            gate = SettingsStore(applicationContext),
            weatherDir = dir.absolutePath,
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
        // Local-only status: re-reading it on every return to the screen
        // cannot send a request, and keeps the age honest after any absence.
        model.refreshStatus()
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
        ConfirmPage(state.hostedBase, onConfirm = model::confirmHosted)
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
        SnapshotCard(state, onRefresh = model::refresh)
        RouteCard(state, onPick = { picker.launch(arrayOf("*/*")) }, onSelect = model::selectSegment,
            onSpeed = model::setSpeed, onRecorded = model::setUseRecorded)
        if (state.segments != null && state.selectedSegment >= 1) {
            OutlinedTextField(
                value = state.departure,
                onValueChange = model::setDeparture,
                label = { Text("Departure (RFC 3339, blank = now)") },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            Button(onClick = model::evaluate) { Text("Evaluate trip") }
        }
        state.result?.let { ResultCard(it) }
    }
}

@Composable
fun ConfirmPage(base: String, onConfirm: () -> Unit) {
    Column(
        Modifier.padding(24.dp).fillMaxSize().verticalScroll(rememberScrollState()),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        Text("Choose the weather source", style = MaterialTheme.typography.headlineSmall)
        Text(
            "RainVector evaluates trips entirely on this device. A forecast only arrives when you " +
                "press Refresh, and the request says nothing about any route, departure or position. " +
                "Until you confirm, this app contacts nothing at all."
        )
        Text("Hosted cache: $base", fontWeight = FontWeight.Bold)
        Text(
            "The hosted cache redistributes KNMI forecasts (CC BY 4.0) and never receives travel " +
                "plans. A cache of your own can be configured in a later version."
        )
        Button(onClick = onConfirm) { Text("Use the hosted cache") }
    }
}

@Composable
fun SnapshotCard(state: UiState, onRefresh: () -> Unit) {
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text("Weather source", style = MaterialTheme.typography.titleMedium)
            val snapshot = state.snapshot
            when {
                snapshot == null -> Text("Reading local weather…")
                !snapshot.installed -> Text("No forecast installed yet. Refreshing downloads one for offline use.")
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
                    is RefreshState.Done -> Text(refreshLine(refresh))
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

@Composable
fun ResultCard(result: TripResult) {
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text("Trip at ${result.departure}", style = MaterialTheme.typography.titleMedium)
            if (result.travel != null) Text("Timed by ${result.travel}")
            if (!result.estimate) {
                Text("No estimate", style = MaterialTheme.typography.titleMedium, color = MaterialTheme.colorScheme.error)
                Text(result.noEstimateReason
                    ?: "the forecast gives no rate anywhere on this trip; that is not evidence of a dry ride")
            } else {
                Text("Rain: ${result.rainMM?.let { String.format("%.2f", it) } ?: "?"} mm")
                Text("Wet: ${formatDuration(result.wetSeconds)}   Peak: ${result.peakMMPerHour?.let { String.format("%.1f", it) } ?: "?"} mm/h")
                val pct = if (result.complete) "100.0" else String.format("%.1f", result.coveragePercent)
                Text("Coverage: $pct% (${result.coveredSeconds / 60} of ${result.totalSeconds / 60} min)" +
                    when {
                        result.complete -> " — complete"
                        else -> " — partial: every metric describes the covered portion only"
                    })
            }
            Text("Forecast: ${result.reference} — age ${formatDuration(result.ageSeconds)}" +
                if (result.stale) " — stale" else "")
            Text("Predicted: ${result.validFrom} .. ${result.validTo}")
            Text("Measured:  ${result.measuredFrom} .. ${result.measuredTo}")
            if (result.provenance.isNotEmpty()) {
                Text("Provenance:", fontWeight = FontWeight.Bold)
                result.provenance.forEach { Text("  $it", style = MaterialTheme.typography.bodySmall) }
            }
        }
    }
}

fun refreshLine(done: RefreshState.Done): String = when (done.status) {
    "refreshed" -> "Refreshed with a newer forecast."
    "current" -> "Already current — nothing newer at the cache."
    "keeping" -> "Keeping the installed forecast (the cache offered an older one)."
    "failed" -> "Refresh failed: " + when (done.kind) {
        "unavailable" -> "nothing answered at the cache address."
        "unknown-host" -> "the cache name did not resolve."
        "untrusted" -> "the cache certificate is not one this device trusts."
        "unauthorized" -> "the cache refused this device; a later version can supply its credential."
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
    else -> "${seconds / 60} min"
}

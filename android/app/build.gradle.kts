// SPDX-License-Identifier: MIT
plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
    id("org.jetbrains.kotlin.plugin.compose")
}

// The release identity and the release version arrive from the environment,
// set by the release pipeline (issue #35, docs/releasing.md); nothing here
// is typed by hand. A release build without them fails closed — it does not
// silently sign with a debug key and it does not ship an old hard-coded
// version. The one decline is RAINVECTOR_UNSIGNED_RELEASE=1, the explicit
// unsigned build for recipe-driven distributors (F-Droid signs its own
// rebuilds; docs/feasibility/f-droid-publication.md).
val releaseVersion = providers.environmentVariable("RAINVECTOR_VERSION")
val releaseVersionCode = providers.environmentVariable("RAINVECTOR_VERSION_CODE")
val keystoreFile = providers.environmentVariable("RAINVECTOR_KEYSTORE_FILE")
val keystorePassword = providers.environmentVariable("RAINVECTOR_KEYSTORE_PASSWORD")
val signingKeyAlias = providers.environmentVariable("RAINVECTOR_KEY_ALIAS")
val signingKeyPassword = providers.environmentVariable("RAINVECTOR_KEY_PASSWORD")

val signingComplete = listOf(keystoreFile, keystorePassword, signingKeyAlias, signingKeyPassword)
    .all { it.orNull?.isNotEmpty() == true } && keystoreFile.orNull?.let { file(it).isFile } == true
val unsignedRelease = providers.environmentVariable("RAINVECTOR_UNSIGNED_RELEASE").orNull == "1"

// Which task was asked for decides whether this is a release build: version
// fields and signing are only demanded where an installable release artifact
// is actually produced. A password never appears in this script or its logs.
val buildingRelease = gradle.startParameter.taskNames.any { name ->
    val task = name.substringAfterLast(':').substringAfterLast('/')
    (task.startsWith("assembleRelease") || task.startsWith("bundleRelease")) &&
        !task.endsWith("UnitTest")
}
if (buildingRelease) {
    if (!releaseVersion.isPresent || !releaseVersionCode.isPresent) {
        throw GradleException(
            "a release build needs RAINVECTOR_VERSION and RAINVECTOR_VERSION_CODE " +
                "(tools/android-version.sh maps one release version to the other; " +
                "RAINVECTOR_UNSIGNED_RELEASE=1 is the unsigned-recipe opt-out)"
        )
    }
    if (!signingComplete && !unsignedRelease) {
        throw GradleException(
            "a release build needs the signing environment RAINVECTOR_KEYSTORE_FILE, " +
                "RAINVECTOR_KEYSTORE_PASSWORD, RAINVECTOR_KEY_ALIAS and RAINVECTOR_KEY_PASSWORD; " +
                "it will not sign with a debug key (RAINVECTOR_UNSIGNED_RELEASE=1 is the " +
                "unsigned-recipe opt-out)"
        )
    }
}

android {
    namespace = "dev.rainvector.app"
    compileSdk = 35
    buildToolsVersion = "37.0.0"

    defaultConfig {
        applicationId = "dev.rainvector.app"
        // The Go CLI embeds this same file. A changed address requires a new
        // Android confirmation because SettingsStore records the accepted base.
        val hostedBase = file("../../internal/cacheclient/hosted-base.txt").readText().trim()
        buildConfigField("String", "HOSTED_BASE", "\"$hostedBase\"")
        // The same floor the decoder verification harness uses: the Go
        // bindings' own PIE link needs API 30 (tools/knmi-android-verify.sh).
        minSdk = 30
        targetSdk = 35
        // The release pipeline supplies both fields, from the same tag the
        // CLI and the chart are stamped with; outside a release the
        // development identity stays as it always was.
        versionCode = releaseVersionCode.orNull?.toInt() ?: 1
        versionName = releaseVersion.orNull ?: "0.1-cache-preview"

        testInstrumentationRunner = "androidx.test.runner.AndroidJUnitRunner"
    }

    signingConfigs {
        create("release") {
            if (signingComplete) {
                storeFile = file(keystoreFile.get())
                storePassword = keystorePassword.get()
                keyAlias = signingKeyAlias.get()
                keyPassword = signingKeyPassword.get()
            }
        }
    }

    buildFeatures {
        buildConfig = true
    }

    buildTypes {
        release {
            isMinifyEnabled = false
            // The one release identity; no configuration at all when the
            // signing environment is absent, which the checks above have
            // already refused or opted out of.
            if (signingComplete) {
                signingConfig = signingConfigs.getByName("release")
            }
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    kotlinOptions {
        jvmTarget = "17"
    }

    // The Go bindings, built from this repository's own source by
    // tools/android-build.sh before Gradle runs. No prebuilt binary is ever
    // checked in or downloaded (DESIGN.md 9, F-Droid eligibility).
    sourceSets["main"].jniLibs.srcDirs("libs")

    testOptions {
        unitTests.isReturnDefaultValues = true
        // The screenshot harness (issue #39) is a Robolectric test: it needs
        // the merged manifest and binary resources, not just stubbed classes.
        unitTests.isIncludeAndroidResources = true
    }
}

// Check every source-set's text resources before any variant is built. XML
// parsing decodes entities, and Android's Unicode escapes are decoded too.
val checkInterfaceCopy = tasks.register("checkInterfaceCopy") {
    val resources = fileTree("src") { include("**/res/values*/*.xml") }
    inputs.files(resources)
    doLast {
        val factory = javax.xml.parsers.DocumentBuilderFactory.newInstance()
        factory.setFeature("http://apache.org/xml/features/disallow-doctype-decl", true)
        val unicodeEscape = Regex("""\\u([0-9a-fA-F]{4})""")
        resources.files.sorted().forEach { resource ->
            val document = factory.newDocumentBuilder().parse(resource)
            listOf("string", "plurals", "string-array", "item").forEach { tag ->
                val entries = document.getElementsByTagName(tag)
                for (index in 0 until entries.length) {
                    val entry = entries.item(index)
                    if (tag == "item" && entry.attributes?.getNamedItem("type")?.nodeValue != "string") continue
                    val text = unicodeEscape.replace(entry.textContent) {
                        it.groupValues[1].toInt(16).toChar().toString()
                    }
                    if ('—' in text || ';' in text) {
                        throw GradleException("Forbidden punctuation in $resource: ${entry.attributes.getNamedItem("name")?.nodeValue}")
                    }
                }
            }
        }
    }
}
tasks.named("preBuild").configure { dependsOn(checkInterfaceCopy) }

// The Android platform jar Robolectric runs the harness against (issue #39),
// resolved by Gradle at build time instead of by Robolectric at test time:
// the hash lock below covers it, and `robolectric.offline` below makes the
// test JVM refuse to fetch anything itself. The coordinates are exactly the
// ones Robolectric 4.14.1's DefaultSdkProvider names for SDK 35 (targetSdk);
// a Robolectric bump must revisit them, and the test fails loudly — not
// silently online — if they drift.
val robolectricAndroidAll = configurations.create("robolectricAndroidAll") {
    isCanBeConsumed = false
    isVisible = false
}

dependencies {
    // The archive the pinned gomobile run writes; absent until built.
    implementation(fileTree(mapOf("dir" to "libs", "include" to listOf("*.aar"))))

    implementation(platform("androidx.compose:compose-bom:2024.12.01"))
    implementation("androidx.activity:activity-compose:1.9.3")
    implementation("androidx.lifecycle:lifecycle-viewmodel-compose:2.8.7")
    implementation("androidx.compose.ui:ui")
    implementation("androidx.compose.material3:material3")
    implementation("androidx.compose.ui:ui-tooling-preview")
    debugImplementation("androidx.compose.ui:ui-tooling")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.9.0")

    testImplementation("junit:junit:4.13.2")
    testImplementation("org.jetbrains.kotlinx:kotlinx-coroutines-test:1.9.0")
    // The device runs org.json from the Android platform; a JVM unit test
    // only has a stubbed android.jar, so the reference implementation stands
    // in for the platform's — the binding's JSON contract is the same file.
    testImplementation("org.json:json:20240303")
    // The screenshot harness (issue #39). Test-only: none of this reaches
    // any APK — the compose rule's host activity is registered at runtime by
    // the harness's own application class, not merged in from
    // ui-test-manifest. android/DEPENDENCIES.md records the licences.
    testImplementation("org.robolectric:robolectric:4.14.1")
    testImplementation("androidx.compose.ui:ui-test-junit4")
    robolectricAndroidAll("org.robolectric:android-all-instrumented:15-robolectric-12650502-i7")
}

val robolectricDeps = tasks.register<Copy>("syncRobolectricAndroidAll") {
    from(robolectricAndroidAll)
    into(layout.buildDirectory.dir("robolectric-deps"))
}

// Every test JVM, both variants: no unit test may fetch at run time, whatever
// it is. The platform jar is staged by Gradle; `robolectric.offline=true`
// makes a Robolectric test that was not staged fail instead of phone home.
tasks.withType<Test>().configureEach {
    dependsOn(robolectricDeps)
    systemProperty("robolectric.offline", "true")
    systemProperty("robolectric.dependency.dir", layout.buildDirectory.get().dir("robolectric-deps").asFile.absolutePath)
}
tasks.matching { it.name == "testDebugUnitTest" }.withType(Test::class.java).configureEach {
    val picture = layout.buildDirectory.file("reports/screenshots/trip-screen.png").get().asFile
    systemProperty("rainvector.screenshot.dir", picture.parentFile.absolutePath)
    // The picture is the task's deliverable: delete it and the task is stale
    // again, so the command can never print a path it did not just write.
    outputs.file(picture)
    testLogging { showStandardStreams = true }
}

// The harness writes one picture to one path, so it runs exactly once — on
// the debug variant; the release variant keeps the rest of the suite.
tasks.matching { it.name == "testReleaseUnitTest" }.withType(Test::class.java).configureEach {
    filter.excludeTestsMatching("dev.rainvector.app.TripScreenScreenshotTest")
}

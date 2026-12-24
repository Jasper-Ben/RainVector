// SPDX-License-Identifier: MIT
plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
    id("org.jetbrains.kotlin.plugin.compose")
}

android {
    namespace = "dev.rainvector.app"
    compileSdk = 35
    buildToolsVersion = "37.0.0"

    defaultConfig {
        applicationId = "dev.rainvector.app"
        // The same floor the decoder verification harness uses: the Go
        // bindings' own PIE link needs API 30 (tools/knmi-android-verify.sh).
        minSdk = 30
        targetSdk = 35
        versionCode = 1
        versionName = "0.1-cache-preview"

        testInstrumentationRunner = "androidx.test.runner.AndroidJUnitRunner"
    }

    buildTypes {
        release {
            isMinifyEnabled = false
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
    }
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
}

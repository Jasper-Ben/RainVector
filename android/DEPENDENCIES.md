<!-- SPDX-License-Identifier: MIT -->

# Android dependency licence record

Recorded per DESIGN.md 11.1: every direct dependency of the Android build,
its licence, and why it is acceptable. Transitive runtime code reaches the
APK only through these; `gradle/verification-metadata.xml` pins the exact
artifacts by hash so a substituted binary fails the build.

| Dependency | Version | Licence | Role |
| --- | --- | --- | --- |
| Kotlin (plugin + stdlib) | 2.0.21 | Apache-2.0 | language runtime |
| AGP (`com.android.tools.build:gradle`) | 8.7.3 | Apache-2.0 | build plugin |
| androidx.compose (BOM 2024.12.01) | — | Apache-2.0 | UI |
| androidx.activity, lifecycle, core-ktx | — | Apache-2.0 | Activity, SAF picker, preferences |
| kotlinx-coroutines-android | 1.9.0 | Apache-2.0 | async on the UI |
| org.json:json (test only) | 20240303 | Public domain ([source](https://github.com/stleary/JSON-java/blob/20240303/LICENSE)) | stands in for the platform's org.json in JVM tests |
| junit (test only) | 4.13.2 | EPL-1.0 ([source](https://github.com/junit-team/junit4/blob/r4.13.2/pom.xml)) | test framework |
| kotlinx-coroutines-test (test only) | 1.9.0 | Apache-2.0 | deterministic test clock |
| hamcrest-core (test only, via junit) | 1.3 | BSD-3-Clause ("New BSD License"; [source](https://github.com/hamcrest/JavaHamcrest/blob/v1.3/LICENSE.txt)) | matcher library in test assertions |
| Go module `golang.org/x/mobile` (tool) | v0.0.0-20261210021432-8278c22f72ca | BSD-3-Clause | gomobile/gobind; `bind/` runtime linked into the AAR |
| `app/libs/rainvector.aar` | built, never downloaded | MIT + BSD-3-Clause (Go runtime) | this repository's `mobile` package |

Transitive runtime code in the APK reaches only through these roots: the
AndroidX/Compose family (AOSP artifacts, Apache-2.0 throughout), the Kotlin
stdlib and coroutines (Apache-2.0), and the Go runtime plus `golang.org/x`
packages linked into the AAR (BSD-3-Clause, MIT). AGP and the Kotlin plugin
run at build time only; their own dependencies (ASM under BSD-3-Clause,
protobuf-java under BSD-3-Clause, Guava and Kotlin build tools under
Apache-2.0, among others) never package into the APK, but they run code on
the build machine, so the
same closure review covers them too: `gradle buildEnvironment` for plugin
classpath artifacts, checked against this record.
The review method is the closure `gradle app:dependencies` inspected against
this list — every artifact reaching the APK must trace to a root above —
repeated whenever any version changes. `gradle/verification-metadata.xml`
pins every resolved artifact by SHA-256, so an unexpected or substituted
binary fails the build even when its licence would have been acceptable.

No Google Play Services, Firebase, or map SDK appears or may appear here
(DESIGN.md 11.1, issue #14 criterion 1); the app asks for no permission
beyond `INTERNET` and ships no telemetry. Compose and androidx are the AOSP
AndroidX family, not Google-proprietary artifacts. `tools/check.sh` covers
the Go half of the graph. New dependencies arrive only as a reviewed change
to this file and to the lock of hashes beside it. If
`gradle --write-verification-metadata` is ever rerun, re-add the SPDX header
comment to `gradle/verification-metadata.xml`, which the generator overwrites.

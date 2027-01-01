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
| androidx.compose.ui:ui-test, ui-test-junit4 (BOM) (test only) | 1.7.6 | Apache-2.0 | drives the real screen from the screenshot harness (issue #39); the host activity is registered at runtime by the harness, so `ui-test-manifest` — whose manifest would ride a debug APK — is deliberately not used |
| org.robolectric:robolectric (test only) | 4.14.1 | MIT ([source](https://github.com/robolectric/robolectric/blob/robolectric-4.14.1/LICENSE.txt)) | runs the screen-level tests on the JVM, no emulator (issue #39) |
| org.robolectric:android-all-instrumented (test only, resolved by Gradle, never by the test) | 15-robolectric-12650502-i7 | Apache-2.0 (AOSP framework code plus Robolectric's instrumentation; [build recipe](https://github.com/robolectric/android-all)) | the Android 15 platform the harness renders against (issue #39) |
| Go module `golang.org/x/mobile` (tool) | v0.0.0-20261210021432-8278c22f72ca | BSD-3-Clause | gomobile/gobind; `bind/` runtime linked into the AAR |
| Go module `golang.org/x/sync` | v0.25.0 | BSD-3-Clause ([source](https://go.googlesource.com/sync/+/refs/tags/v0.25.0/LICENSE)) | coalesces concurrent legacy route recovery in the AAR |
| `app/libs/rainvector.aar` | built, never downloaded | MIT + BSD-3-Clause (Go runtime) | this repository's `mobile` package |

The screenshot harness (issue #39) reaches the test JVM through those three
roots and nothing else, and its transitive closure is test-runtime code
reviewed against this list, pinned in the same lock, and never packaged:
the androidx.test, espresso, tracing, lifecycle and compose-ui families
(AOSP, Apache-2.0 throughout); ASM (BSD-3-Clause); hamcrest-library and
hamcrest-integration (BSD-3-Clause); `com.ibm.icu:icu4j` (Unicode-3.0);
Bouncy Castle `bcprov-jdk18on` (MIT); conscrypt, Guava and its
annotations, error-prone, j2objc, auto-value, javawriter, snakeyaml,
sqlite4java and test-parameter-injector (Apache-2.0); checker-qual (MIT);
Robolectric's own modules and `nativeruntime` (MIT); and
`nativeruntime-dist-compat`, whose AOSP-derived native libraries are
Apache-2.0. The Maven parents the resolution pulls in beside them —
`icu4j-root`, the error-prone and auto-value parents, the injector parent,
and `org.sonatype.oss:oss-parent` — carry build metadata, no code.
The instrumented platform jar is deliberately resolved by a Gradle
configuration and handed to the test JVM through `robolectric.dependency.dir`
with `robolectric.offline=true`, because Robolectric's own runtime downloader
would fetch it outside the lock — and the coordinates must be revisited
whenever Robolectric is bumped, as its `DefaultSdkProvider` pins them per SDK.

Release lint also resolves AGP's lint, IntelliJ and UAST tools and their
build-time dependencies, including Groovy, Apache HttpClient, Commons Codec
and Kotlin reflection; these do not ship in the APK. Their SHA-256 pins were
calculated from Google Maven or Maven Central artifacts. Google's published
SHA-256 checksums were compared where available; the Kotlin reflection files
were also compared with Google's Maven Central mirror.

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
repeated whenever any version changes. `gradle/verification-metadata.xml` pins
by SHA-256 the resolved artifacts, the metadata source Gradle selects for each
component, and the POMs of the parents Gradle resolves — so an unexpected or
substituted binary fails the build even when its licence would have been
acceptable. A file Gradle reads only to follow a metadata redirect to the
Gradle-metadata sibling is not verified and needs no pin unless the resolution
also needs it as a file; the harness cold-resolution run of issue #39
caught the graph's one unpinned file in exactly that first way — a resolved
parent, `guava-parent`. Coverage is per resolved file, not per published file:
a module recorded by pom alone fails a build whose Gradle cache is empty —
where the GMM sibling is fetched and has nothing to check against — while
every build with a warm cache never notices. `org.junit:junit-bom` 5.9.2 and
5.9.3 were in that state; their
`.module` digests are now recorded with `origin="Verified by repo1.maven.org"`,
taken from the published files rather than from a cache or from
`--write-verification-metadata`. No component entered the graph that way, only
a second file of two components already in it.

## The toolchain the build runs on

Recorded beside the dependencies rather than among them, because none of it
reaches the APK: these are the programs `nix develop .#android` puts on the
build machine, where DESIGN.md 11.1 asks for exactly this — a pinned Go,
gomobile and Android SDK/NDK, with the AAR built from this checkout's source
and never downloaded.

| Tool | Version | Licence | Where it comes from |
| --- | --- | --- | --- |
| Go | 1.27.4 | BSD-3-Clause | nixpkgs `go_1_27` |
| Gradle | 8.14.9 | Apache-2.0 | nixpkgs `gradle` |
| OpenJDK | 21 | GPL-2.0 with Classpath Exception | nixpkgs `jdk21` |
| Android SDK: platform 35, build-tools 37.0.0, platform-tools | — | Android SDK Licence Agreement | nixpkgs `androidenv`, fetching Google's archives |
| Android NDK | 27.2.12479018 | Android SDK Licence Agreement (its LLVM, Python and other components carry their own notices) | the same composition |
| Host C compiler | the GCC its `stdenv.cc` names (16.2.0 in the pinned nixpkgs) | GPL-3.0-or-later with the GCC Runtime Library Exception 3.1 | nixpkgs `stdenv.cc`; gomobile's own setup builds its host-side cgo stubs with it, and every Android binary is compiled by the NDK's clang instead |
| unzip (the source-build check only) | 6.0 | Info-ZIP ([licence](http://www.info-zip.org/pub/infozip/license.html)) | nixpkgs `unzip`; the check reads the finished APK's entry list with it, and nothing builds with it |

The source-build check of [ADR 0015](../docs/adr/0015-build-the-android-app-as-an-explicitly-invoked-nix-check.md)
puts these same programs on its build machine, plus the `unzip` row above, and
`git` because `tools/android-build.sh` reports the commit the bindings were
generated from wherever a commit exists — a Nix source tree carries none, and
there the script says so and names the source tree instead. That build also needs
the network the shell takes for granted, which is why ADR 0015 has it asked for
by name rather than run by `nix flake check`.

The SDK Licence permits using these components to build software and forbids
redistributing them, which is why the flake fetches them from Google's own
server at shell-entry rather than carrying anything, and why entering that
shell is the operator's own acceptance of the terms — see the note in
[../README.md](../README.md). Two things are worth keeping apart here, because
DESIGN.md 11.1 asks for both. None of these programs is a dependency the
application resolves, links or ships, which is the rule that decides
eligibility and the one this file exists to keep checkable. And the toolchain a
developer's shell happens to provide is not the toolchain an F-Droid build
uses: that build runs in F-Droid's own container against their own SDK, and the
obligation this repository carries towards it is the one in the same clause —
the AAR is built from this checkout during the build, never downloaded — so no
opaque binary is in the artifact whoever's SDK ran. Building the APK the way an
F-Droid submission would, on a Debian build host under their metadata, is
issue #33's subject rather than this table's; what the shells had to change for
#29 is that they no longer pretend the toolchain is somewhere else.

No Google Play Services, Firebase, or map SDK appears or may appear here
(DESIGN.md 11.1, issue #14 criterion 1); the app asks for no permission
beyond `INTERNET` and ships no telemetry. Compose and androidx are the AOSP
AndroidX family, not Google-proprietary artifacts. `tools/check.sh` covers
the Go half of the graph. New dependencies arrive only as a reviewed change
to this file and to the lock of hashes beside it. If
`gradle --write-verification-metadata` is ever rerun, re-add the SPDX header
comment to `gradle/verification-metadata.xml`, which the generator overwrites.

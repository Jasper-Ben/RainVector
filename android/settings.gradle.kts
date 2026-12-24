// SPDX-License-Identifier: MIT
pluginManagement {
    repositories {
        // Google's Maven hosts the AndroidX and AGP artifacts, all Apache-2.0
        // licensed build tooling and libraries — no proprietary SDKs land in
        // the dependency graph, and no Play Services artifact is referenced.
        google()
        mavenCentral()
        gradlePluginPortal()
    }
}

dependencyResolutionManagement {
    repositories {
        google()
        mavenCentral()
    }
}

rootProject.name = "RainVector"
include(":app")

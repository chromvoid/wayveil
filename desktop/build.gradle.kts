import org.jetbrains.compose.desktop.application.tasks.AbstractJLinkTask

plugins {
    kotlin("jvm") version "2.3.21"
    kotlin("plugin.compose") version "2.3.21"
    kotlin("plugin.serialization") version "2.3.21"
    id("org.jetbrains.compose") version "1.12.2"
}

group = "app.wayveil"
version = file("../linux/VERSION").readText().trim()

kotlin { jvmToolchain(21) }

dependencies {
    implementation(compose.desktop.currentOs)
    implementation("org.jetbrains.compose.material3:material3:1.9.0")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-swing:1.11.0")
    implementation("org.jetbrains.kotlinx:kotlinx-serialization-json:1.12.0")
    testImplementation(kotlin("test"))
    testImplementation("org.jetbrains.kotlinx:kotlinx-coroutines-test:1.11.0")
}

// The portal shader, the logo and the icons are read from the Android app and the app icon from the iOS asset set,
// so the platforms never drift apart.
val repository = layout.projectDirectory.dir("..")
tasks.processResources {
    from(repository.file("android/app/src/main/assets/portal.agsl")) { into("portal") }
    from(repository.dir("android/app/src/main/res/drawable")) {
        include("ic_portal.xml", "ic_server.xml", "ic_route.xml", "ic_stats.xml", "ic_paste.xml", "ic_file.xml")
        into("drawable")
    }
    from(repository.file("ios/App/Resources/Assets.xcassets/AppIcon.appiconset/Icon1024.png")) {
        into("icon")
        rename { "wayveil.png" }
    }
}

tasks.test { useJUnitPlatform() }

compose.desktop {
    application {
        mainClass = "app.wayveil.desktop.MainKt"
        nativeDistributions {
            packageName = "Wayveil"
            packageVersion = project.version.toString()
            // Additional modules reported by suggestRuntimeModules for Skiko and coroutines.
            modules("java.instrument", "java.prefs", "jdk.unsupported")
            linux {
                iconFile.set(repository.file("ios/App/Resources/Assets.xcassets/AppIcon.appiconset/Icon1024.png"))
            }
            windows {
                iconFile.set(repository.file("windows/packaging/Wayveil.ico"))
            }
        }
    }
}

// Compose exposes this jlink switch only internally; keep java for installation checks.
tasks.withType<AbstractJLinkTask>().configureEach {
    @Suppress("INVISIBLE_MEMBER", "INVISIBLE_REFERENCE")
    stripNativeCommands.set(false)
}

// Development only: the window app against an in-process fake service, see src/test/kotlin/.../FakeMain.kt.
tasks.register<JavaExec>("runFake") {
    group = "application"
    description = "Runs the window app against a fake Wayveil service."
    classpath = sourceSets.test.get().runtimeClasspath
    mainClass = "app.wayveil.desktop.FakeMainKt"
    javaLauncher = javaToolchains.launcherFor { languageVersion = JavaLanguageVersion.of(21) }
    args(providers.gradleProperty("fakeArgs").orElse("").get().split(' ').filter { it.isNotEmpty() })
    providers.gradleProperty("fakeLanguage").orNull?.let { jvmArgs("-Duser.language=$it", "-Duser.country=") }
}

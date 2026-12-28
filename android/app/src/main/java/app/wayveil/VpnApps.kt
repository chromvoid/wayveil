package app.wayveil

data class VpnAppsSelection(val selected: Set<String>, val deselectedDefaults: Set<String> = emptySet())

class VpnAppsRequired : IllegalStateException("vpn_apps_required")

object VpnApps {
    val DEFAULT_PACKAGES = setOf(
        "com.google.android.youtube", "com.google.android.apps.youtube.music",
        "com.google.android.apps.youtube.kids", "app.revanced.android.youtube",
        "app.revanced.android.apps.youtube.music", "com.vanced.android.youtube",
        "com.vanced.android.apps.youtube.music", "org.schabi.newpipe", "org.polymorphicshade.tubular",
        "com.github.libretube", "org.telegram.messenger", "org.telegram.messenger.web", "org.thunderdog.challegram",
        "com.whatsapp", "com.whatsapp.w4b", "com.instagram.android", "com.facebook.katana",
        "com.facebook.orca", "com.twitter.android", "com.instagram.barcelona", "com.discord",
        "org.thoughtcrime.securesms", "com.viber.voip", "com.zhiliaoapp.musically",
        "com.ss.android.ugc.trill", "tv.twitch.android.app", "com.reddit.frontpage",
        "com.linkedin.android", "com.openai.chatgpt", "com.anthropic.claude",
        "com.android.chrome", "org.mozilla.firefox",
    )
    val NEVER_ALLOWED = setOf("ru.oneme.app", "com.google.android.projection.gearhead")

    fun selectable(packageName: String, ownPackage: String): Boolean =
        packageName != ownPackage && packageName !in NEVER_ALLOWED

    fun reconcile(saved: VpnAppsSelection?, installed: Set<String>, ownPackage: String): VpnAppsSelection {
        val deselected = saved?.deselectedDefaults.orEmpty().intersect(DEFAULT_PACKAGES)
        val defaults = installed.intersect(DEFAULT_PACKAGES) - deselected
        return VpnAppsSelection((saved?.selected.orEmpty() + defaults).filterTo(mutableSetOf()) {
            selectable(it, ownPackage)
        }, deselected)
    }

    fun select(selection: VpnAppsSelection, packageName: String, selected: Boolean, ownPackage: String): VpnAppsSelection {
        if (!selectable(packageName, ownPackage)) return selection
        val deselected = when {
            selected -> selection.deselectedDefaults - packageName
            packageName in DEFAULT_PACKAGES -> selection.deselectedDefaults + packageName
            else -> selection.deselectedDefaults
        }
        return VpnAppsSelection(if (selected) selection.selected + packageName else selection.selected - packageName, deselected)
    }

    fun allowedPackages(selected: Set<String>, installed: Set<String>, ownPackage: String): Set<String> {
        val apps = selected.intersect(installed).filterTo(mutableSetOf()) { selectable(it, ownPackage) }
        if (apps.isEmpty()) throw VpnAppsRequired()
        return apps + ownPackage
    }
}

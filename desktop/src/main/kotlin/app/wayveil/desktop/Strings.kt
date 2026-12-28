@file:Suppress("EnumEntryName")

package app.wayveil.desktop

import androidx.compose.runtime.Composable
import androidx.compose.runtime.staticCompositionLocalOf
import java.util.Locale
import javax.xml.parsers.DocumentBuilderFactory
import org.w3c.dom.Element

/** Every text the window shows. The names are the Android resource names, so `strings.xml` stays a verbatim port. */
enum class Str {
    settings, portal_animation, portal_silk, portal_eclipse, portal_orbits, portal_aurora,
    app_name, disconnected, connecting, connected, reconnecting, stopping, connection_error, waiting_server,
    server_not_ready, connect, disconnect, add_profile, replace_profile, profile, remove_profile, remove_confirm, remove,
    route_ru, route_ru_hint, routing_exceptions, routing_exceptions_direct, routing_exceptions_proxy,
    routing_exceptions_hint, routing_site_address, routing_add, routing_remove, routing_empty, routing_invalid_domain,
    routing_conflicting_entry, routing_duplicate_entry, routing_too_many_entries, routing_save_failed,
    routing_overrides_damaged, routing_reconnect_hint, routing_categories, edit_disconnected, import_title,
    import_hint_mac, profile_input, open_file, import_profile, cancel, close, about, about_body_linux, privacy_policy,
    support, start_failed, tunnel_failed, profile_or_permission_required, read_failed, save_failed, disconnect_first,
    dismiss_error, node_catalog, activate_device, activation_disclosure, access_activating, access_valid_until, no_nodes,
    refresh_catalog, catalog_refreshing, remove_access, remove_access_confirm, invalid_invitation, device_limit_reached,
    activation_conflict, access_expired, access_revoked, node_unavailable, already_activated, access_rate_limited,
    access_network_error, other_vpn_active, connection_title, routing_title, own_profile, add_profile_hint_mac,
    source_paste, source_file, clipboard_empty, routing_exceptions_count, statistics, stats_server, stats_location,
    stats_address, stats_protocol, stats_protocol_value, stats_port_speed, stats_port_hint, stats_speed, stats_now,
    stats_traffic, stats_session, stats_traffic_value, stats_unavailable, service_not_running, service_not_running_hint,
    service_forbidden, service_error, service_not_running_hint_windows, service_forbidden_windows, about_body_windows,
    node_auto, node_auto_hint, node_in_use,
}

/** Windows has its own service commands and permissions; other desktops keep the Linux wording. */
internal fun platformText(key: Str, osName: String = System.getProperty("os.name")): Str =
    if (osName.startsWith("Windows", ignoreCase = true)) when (key) {
        Str.service_not_running_hint -> Str.service_not_running_hint_windows
        Str.service_forbidden -> Str.service_forbidden_windows
        Str.about_body_linux -> Str.about_body_windows
        else -> key
    } else key

internal fun serviceStartCommand(osName: String = System.getProperty("os.name")): String =
    if (osName.startsWith("Windows", ignoreCase = true)) "Start-Service Wayveil" else "sudo systemctl start wayveil"

enum class StrArray { stats_byte_units, stats_speed_units }

/** The texts of one language, read from the Android-format `strings/<folder>/strings.xml` resource. */
class Strings private constructor(
    val locale: Locale,
    private val strings: Map<String, String>,
    private val arrays: Map<String, List<String>>,
) {
    operator fun get(key: Str): String = strings[key.name] ?: error("Missing string ${key.name}")

    fun format(key: Str, vararg args: Any): String = String.format(locale, get(key), *args)

    fun array(key: StrArray): List<String> = arrays[key.name] ?: error("Missing string array ${key.name}")

    /** Keys present in the resource file, for the completeness test. */
    internal val keys: Set<String> get() = strings.keys
    internal val arrayKeys: Set<String> get() = arrays.keys

    companion object {
        /** Russian for a Russian system locale, English otherwise. */
        fun folderFor(locale: Locale): String = if (locale.language == "ru") "values-ru" else "values"

        fun forLocale(locale: Locale = Locale.getDefault()): Strings {
            val folder = folderFor(locale)
            val stream = Strings::class.java.getResourceAsStream("/strings/$folder/strings.xml")
                ?: error("Missing strings for $folder")
            val document = stream.use {
                DocumentBuilderFactory.newInstance().apply {
                    isExpandEntityReferences = false
                    setFeature("http://apache.org/xml/features/disallow-doctype-decl", true)
                }.newDocumentBuilder().parse(it)
            }
            val strings = LinkedHashMap<String, String>()
            val nodes = document.getElementsByTagName("string")
            for (i in 0 until nodes.length) {
                val element = nodes.item(i) as Element
                strings[element.getAttribute("name")] = unescape(element.textContent)
            }
            val arrays = LinkedHashMap<String, List<String>>()
            val arrayNodes = document.getElementsByTagName("string-array")
            for (i in 0 until arrayNodes.length) {
                val element = arrayNodes.item(i) as Element
                val items = element.getElementsByTagName("item")
                arrays[element.getAttribute("name")] = (0 until items.length).map { unescape(items.item(it).textContent) }
            }
            return Strings(if (folder == "values-ru") Locale.forLanguageTag("ru") else locale, strings, arrays)
        }

        /** Undoes Android's resource escapes: \n, \t, \', \", \\ and \uXXXX. */
        internal fun unescape(text: String): String {
            val result = StringBuilder(text.length)
            var i = 0
            while (i < text.length) {
                val c = text[i]
                if (c != '\\' || i + 1 >= text.length) { result.append(c); i++; continue }
                when (val next = text[i + 1]) {
                    'n' -> result.append('\n')
                    't' -> result.append('\t')
                    'u' -> {
                        result.append(text.substring(i + 2, i + 6).toInt(16).toChar())
                        i += 4
                    }
                    else -> result.append(next)
                }
                i += 2
            }
            return result.toString()
        }
    }
}

val LocalStrings = staticCompositionLocalOf<Strings> { error("No strings") }

@Composable
fun str(key: Str): String = LocalStrings.current[key]

@Composable
fun str(key: Str, vararg args: Any): String = LocalStrings.current.format(key, *args)

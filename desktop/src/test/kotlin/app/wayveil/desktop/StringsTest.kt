package app.wayveil.desktop

import java.io.File
import java.util.Locale
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertTrue

class StringsTest {
    private val english = Strings.forLocale(Locale.ENGLISH)
    private val russian = Strings.forLocale(Locale.forLanguageTag("ru-RU"))

    @Test
    fun picksRussianOnlyForARussianLocale() {
        assertEquals("values-ru", Strings.folderFor(Locale.forLanguageTag("ru")))
        assertEquals("values-ru", Strings.folderFor(Locale.forLanguageTag("ru-UA")))
        assertEquals("values", Strings.folderFor(Locale.US))
        assertEquals("values", Strings.folderFor(Locale.forLanguageTag("uk-UA")))
        assertEquals("values", Strings.folderFor(Locale.ROOT))
        assertEquals("VPN выключен", russian[Str.disconnected])
        assertEquals("VPN is off", english[Str.disconnected])
        assertEquals("ru", russian.locale.language)
    }

    @Test
    fun everyUsedKeyExistsInBothLanguagesWithTheSamePlaceholders() {
        val placeholder = Regex("%\\d+\\$[sd]")
        for (key in Str.entries) {
            for (strings in listOf(english, russian)) assertTrue(key.name in strings.keys, "${key.name} is missing in ${strings.locale}")
            assertEquals(placeholder.findAll(english[key]).map { it.value }.toSet(),
                placeholder.findAll(russian[key]).map { it.value }.toSet(), key.name)
        }
        for (key in StrArray.entries) assertEquals(english.array(key).size, russian.array(key).size, key.name)
        // Nothing unused is carried along either.
        assertEquals(Str.entries.map { it.name }.toSet(), english.keys)
        assertEquals(Str.entries.map { it.name }.toSet(), russian.keys)
    }

    @Test
    fun selectsTheServiceAndAboutTextsForTheOperatingSystem() {
        val windows = mapOf(
            Str.service_not_running_hint to Str.service_not_running_hint_windows,
            Str.service_forbidden to Str.service_forbidden_windows,
            Str.about_body_linux to Str.about_body_windows,
        )
        for ((linux, windowsKey) in windows) {
            assertEquals(windowsKey, platformText(linux, "Windows 11"))
            assertEquals(linux, platformText(linux, "Linux"))
            assertEquals(linux, platformText(linux, "Mac OS X"))
        }
        assertEquals("Start-Service Wayveil", serviceStartCommand("Windows 11"))
        assertEquals("sudo systemctl start wayveil", serviceStartCommand("Linux"))
        assertTrue(english.format(Str.about_body_windows, "1.2.3").startsWith("Wayveil 1.2.3\n\n"))
        assertTrue(russian.format(Str.about_body_windows, "1.2.3").startsWith("Wayveil 1.2.3\n\n"))
    }

    @Test
    fun keepsTheAndroidTextsVerbatim() {
        for ((folder, strings) in listOf("values" to english, "values-ru" to russian)) {
            val android = File("../android/app/src/main/res/$folder/strings.xml").readText()
            val ported = Regex("<string name=\"([^\"]+)\">(.*?)</string>", RegexOption.DOT_MATCHES_ALL).findAll(android)
                .associate { it.groupValues[1] to Strings.unescape(it.groupValues[2]) }
            // route_ru_hint takes the Mac wording: a computer has no per-app VPN.
            for (key in Str.entries - Str.route_ru_hint) {
                val text = ported[key.name] ?: continue
                assertEquals(text.replace("&amp;", "&"), strings[key], "${key.name} in $folder")
            }
        }
    }

    @Test
    fun formatsAndUnescapes() {
        assertEquals("Exceptions: 3", english.format(Str.routing_exceptions_count, 3))
        assertEquals("↓ 1 MB  ↑ 2 MB", english.format(Str.stats_traffic_value, "1 MB", "2 MB"))
        assertEquals("The server isn't ready yet. Try connecting again in a minute.", english[Str.server_not_ready])
        assertTrue(english.format(Str.about_body_linux, "1.2.3").startsWith("Wayveil 1.2.3\n\n"))
        assertEquals(listOf("Б", "КБ", "МБ", "ГБ", "ТБ"), russian.array(StrArray.stats_byte_units))
        assertEquals("a\nb'c\" d", Strings.unescape("a\\nb\\'c\\\"\\u0020d"))
    }

    @Test
    fun formatsTrafficLikeAndroid() {
        val units = english.array(StrArray.stats_byte_units)
        assertEquals("512 B", formatTrafficBytes(512, Locale.ENGLISH, units))
        assertEquals("1.5 KB", formatTrafficBytes(1536, Locale.ENGLISH, units))
        assertEquals("700 MB", formatTrafficBytes(734_003_200, Locale.ENGLISH, units))
        val speed = english.array(StrArray.stats_speed_units)
        assertEquals("38.4 Mbit/s", formatBitrate(4_800_000.0, Locale.ENGLISH, speed))
        assertEquals("38,4 Мбит/с", formatBitrate(4_800_000.0, russian.locale, russian.array(StrArray.stats_speed_units)))
        assertEquals("10 Gbit/s", formatPortSpeed(10_000, Locale.ENGLISH, speed))
        assertEquals("100 Mbit/s", formatPortSpeed(100, Locale.ENGLISH, speed))
    }

    @Test
    fun normalisesRoutingExceptionsLikeTheService() {
        assertEquals("example.org", normalizeRoutingInput(" https://www.Example.ORG/path?q=1 "))
        assertEquals("xn--d1acufc.xn--p1ai", normalizeRoutingInput("домен.рф"))
        assertEquals("example.org", normalizeRoutingInput("example.org:8443"))
        for (bad in listOf("", "ru", "user@example.org", "1.2.3.4", "exa mple.org", "example.org:0", "-a.org")) {
            assertFailsWith<RoutingFailure>(bad) { normalizeRoutingInput(bad) }
        }
        val overrides = RoutingOverrides(direct = listOf("example.org"))
        assertEquals(listOf("example.org", "vk.com"), overrides.add("vk.com", direct = true).direct)
        assertEquals("duplicate_entry", assertFailsWith<RoutingFailure> { overrides.add("www.example.org", direct = true) }.code)
        assertEquals("conflicting_entry", assertFailsWith<RoutingFailure> { overrides.add("example.org", direct = false) }.code)
        assertEquals(emptyList(), overrides.remove("example.org", direct = true).direct)
        assertEquals(".рф", ".${displayDomain("xn--p1ai")}")
    }
}

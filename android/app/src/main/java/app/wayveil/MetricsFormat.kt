package app.wayveil

import java.text.NumberFormat
import java.time.OffsetDateTime
import java.time.format.DateTimeFormatter
import java.time.format.DateTimeParseException
import java.util.Locale
import kotlin.math.round

fun formatTrafficBytes(bytes: Long, locale: Locale, units: Array<String>): String {
    var value = bytes.toDouble()
    var unit = 0
    while (round(value) >= 1024 && unit < 4) { value /= 1024; unit++ }
    return "${formatMetricNumber(value, locale, whole = unit == 0)} ${units[unit]}"
}

fun formatBitrate(bytesPerSecond: Double, locale: Locale, units: Array<String>): String {
    var value = bytesPerSecond * 8 / 1000
    var unit = 0
    while (round(value) >= 1000 && unit < 2) { value /= 1000; unit++ }
    return "${formatMetricNumber(value, locale)} ${units[unit]}"
}

fun formatDownloadMbps(bytesPerSecond: Long, locale: Locale, unit: String): String =
    "${formatMetricNumber(bytesPerSecond * 8.0 / 1_000_000, locale)} $unit"

fun formatPortSpeed(mbps: Int, locale: Locale, units: Array<String>): String {
    val value = if (mbps >= 1000) mbps / 1000.0 else mbps.toDouble()
    val unit = if (mbps >= 1000) 2 else 1
    return "${formatMetricNumber(value, locale, whole = value % 1.0 == 0.0)} ${units[unit]}"
}

private fun formatMetricNumber(value: Double, locale: Locale, whole: Boolean = false): String =
    NumberFormat.getNumberInstance(locale).apply {
        isGroupingUsed = false
        minimumFractionDigits = if (whole || value == 0.0 || roundMetricNumber(value) >= 100) 0 else 1
        maximumFractionDigits = minimumFractionDigits
    }.format(value)

private fun roundMetricNumber(value: Double) = round(value * 10) / 10

fun protocolLabel(endpointKind: String?): Int? = when (endpointKind) {
    "hysteria2" -> R.string.stats_protocol_value
    "vless_reality" -> R.string.stats_protocol_reality
    "vless_xhttp" -> R.string.stats_protocol_xhttp
    "vless_xhttp_cdn" -> R.string.stats_protocol_cdn
    else -> null
}

// The controller sends the start of the next Moscow month; the day is shown as it falls there.
fun formatQuotaReset(periodEnd: String, locale: Locale): String? = try {
    OffsetDateTime.parse(periodEnd).format(DateTimeFormatter.ofPattern("d MMMM", locale))
} catch (_: DateTimeParseException) {
    null
}

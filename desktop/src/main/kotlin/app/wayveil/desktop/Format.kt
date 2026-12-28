package app.wayveil.desktop

import java.text.NumberFormat
import java.util.Locale
import kotlin.math.round

// Ported from android/app/src/main/java/app/wayveil/MetricsFormat.kt.

fun formatTrafficBytes(bytes: Long, locale: Locale, units: List<String>): String {
    var value = bytes.toDouble()
    var unit = 0
    while (round(value) >= 1024 && unit < 4) { value /= 1024; unit++ }
    return "${formatMetricNumber(value, locale, whole = unit == 0)} ${units[unit]}"
}

fun formatBitrate(bytesPerSecond: Double, locale: Locale, units: List<String>): String {
    var value = bytesPerSecond * 8 / 1000
    var unit = 0
    while (round(value) >= 1000 && unit < 2) { value /= 1000; unit++ }
    return "${formatMetricNumber(value, locale)} ${units[unit]}"
}

fun formatPortSpeed(mbps: Int, locale: Locale, units: List<String>): String {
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

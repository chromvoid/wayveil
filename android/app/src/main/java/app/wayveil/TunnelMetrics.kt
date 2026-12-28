package app.wayveil

import java.time.Instant
import java.time.YearMonth
import java.time.ZoneId

data class TrafficTotals(
    val since: Long = 0,
    val month: String = "",
    val rxBytes: Long = 0,
    val txBytes: Long = 0,
    val monthRxBytes: Long = 0,
    val monthTxBytes: Long = 0,
) {
    fun inMonth(nowMillis: Long): TrafficTotals {
        val current = YearMonth.from(Instant.ofEpochMilli(nowMillis).atZone(ZoneId.systemDefault())).toString()
        return if (month == current) this else copy(month = current, monthRxBytes = 0, monthTxBytes = 0)
    }
}

data class MetricsSnapshot(
    val startedAt: Long,
    val latencyMillis: Long?,
    val medianLatencyMillis: Long?,
    val lastLatencyAt: Long?,
    val sessionRxBytes: Long,
    val sessionTxBytes: Long,
    val engineRxBytes: Long,
    val engineTxBytes: Long,
    val downloadMedianBps: Long,
    val downloadPeakBps: Long,
    val totals: TrafficTotals,
)

fun MetricsSnapshot.withLiveCounters(counters: Pair<Long, Long>, nowMillis: Long): MetricsSnapshot {
    val rxDelta = if (counters.first >= engineRxBytes) counters.first - engineRxBytes else counters.first
    val txDelta = if (counters.second >= engineTxBytes) counters.second - engineTxBytes else counters.second
    val current = totals.inMonth(nowMillis)
    return copy(
        sessionRxBytes = sessionRxBytes + rxDelta,
        sessionTxBytes = sessionTxBytes + txDelta,
        engineRxBytes = counters.first,
        engineTxBytes = counters.second,
        totals = current.copy(
            rxBytes = current.rxBytes + rxDelta,
            txBytes = current.txBytes + txDelta,
            monthRxBytes = current.monthRxBytes + rxDelta,
            monthTxBytes = current.monthTxBytes + txDelta,
        ),
    )
}

class TunnelMetrics(private val startedAt: Long, totals: TrafficTotals) {
    private val latencies = ArrayDeque<Long>()
    private var lastLatencyAt: Long? = null
    private var previousRxBytes = 0L
    private var previousTxBytes = 0L
    private var sessionRxBytes = 0L
    private var sessionTxBytes = 0L
    private var downloadMedianBps = 0L
    private var downloadPeakBps = 0L
    private var totals = totals

    fun recordLatency(millis: Long, measuredAt: Long) {
        if (latencies.size == 20) latencies.removeFirst()
        latencies.addLast(millis)
        lastLatencyAt = measuredAt
    }

    fun sample(rxBytes: Long, txBytes: Long, medianBps: Long, peakBps: Long, nowMillis: Long): MetricsSnapshot {
        val rxDelta = if (rxBytes >= previousRxBytes) rxBytes - previousRxBytes else rxBytes
        val txDelta = if (txBytes >= previousTxBytes) txBytes - previousTxBytes else txBytes
        previousRxBytes = rxBytes
        previousTxBytes = txBytes
        sessionRxBytes += rxDelta
        sessionTxBytes += txDelta
        downloadMedianBps = medianBps
        downloadPeakBps = peakBps
        val current = totals.inMonth(nowMillis)
        totals = current.copy(
            since = current.since.takeIf { it != 0L } ?: startedAt,
            rxBytes = current.rxBytes + rxDelta,
            txBytes = current.txBytes + txDelta,
            monthRxBytes = current.monthRxBytes + rxDelta,
            monthTxBytes = current.monthTxBytes + txDelta,
        )
        return snapshot()
    }

    fun resetEngine() {
        previousRxBytes = 0
        previousTxBytes = 0
        downloadMedianBps = 0
        downloadPeakBps = 0
    }

    fun snapshot(): MetricsSnapshot {
        val sorted = latencies.sorted()
        val median = if (sorted.isEmpty()) null else {
            val high = sorted[sorted.size / 2]
            if (sorted.size % 2 == 1) high else sorted[sorted.size / 2 - 1].let { low -> low + (high - low) / 2 }
        }
        return MetricsSnapshot(startedAt, latencies.lastOrNull(), median, lastLatencyAt,
            sessionRxBytes, sessionTxBytes, previousRxBytes, previousTxBytes, downloadMedianBps, downloadPeakBps, totals)
    }
}

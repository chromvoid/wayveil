package app.wayveil

import kotlinx.serialization.json.*

internal fun compactEndpointAttempts(report: String): String? = try {
    Json.parseToJsonElement(report).jsonArray.mapNotNull { element ->
        val attempt = element.jsonObject
        val id = attempt.getValue("id").jsonPrimitive.content
        if (',' in id || ':' in id) return@mapNotNull null
        val stage = attempt.getValue("stage").jsonPrimitive.content
        val ms = attempt.getValue("ms").jsonPrimitive.long
        "$id:$stage:$ms"
    }.joinToString(",").takeIf { it.isNotEmpty() }
} catch (_: Exception) { null }

/** Observes the service; it never decides whether to connect, retry or stop. */
internal class TunnelTelemetry(private val clock: () -> Long, private val write: (HealthEvent) -> Unit) {
    private var phase = TunnelPhase.DISCONNECTED
    private var phaseAt = clock()
    private var context: Map<String, Any?> = emptyMap()
    private var attempt = 0
    private var attemptAt: Long? = null
    private var coreStartMs: Long? = null
    private var endpointAttempts: String? = null
    private var httpsMs: Long? = null
    private var httpsResult = "not_run"
    private var reconnectAt: Long? = null
    private var reconnectReason: String? = null
    private var reconnectAttempts = 0
    private var reconnectErrorCode: String? = null
    private var statsAt: Long? = null
    private var previousStats = LongArray(4)
    private var statsDelta = LongArray(4)

    @get:Synchronized val initialAttemptPending: Boolean
        get() = attempt == 1 && attemptAt != null

    @Synchronized fun begin(managed: Boolean, nodeId: String?) {
        context = mapOf("node.id" to nodeId.orEmpty(),
            "profile.kind" to if (managed) "managed" else "personal")
        attempt = 0
        reconnectAt = null
        reconnectReason = null
        reconnectAttempts = 0
        reconnectErrorCode = null
        statsAt = null
        previousStats = LongArray(4)
        statsDelta = LongArray(4)
        nextAttempt()
    }

    @Synchronized fun selected(nodeId: String?) {
        context = context + mapOf("node.id" to nodeId.orEmpty())
    }

    @Synchronized fun coreReady() { attemptAt?.let { coreStartMs = clock() - it } }

    @Synchronized fun endpointAttempts(report: String) { endpointAttempts = compactEndpointAttempts(report) }

    @Synchronized fun httpsCheck(duration: Long, result: String) {
        httpsMs = duration
        httpsResult = result
    }

    @Synchronized fun transition(to: TunnelPhase, errorCode: String? = null) {
        if (phase == to) {
            if (to == TunnelPhase.ERROR) {
                finishAttempt("failed", errorCode)
                finishReconnect("failed", errorCode)
            }
            return
        }
        val now = clock()
        val severity = when (to) {
            TunnelPhase.ERROR -> Severity.ERROR
            TunnelPhase.RECONNECTING -> Severity.WARN
            else -> Severity.INFO
        }
        emit("tunnel.phase", severity, mapOf("tunnel.phase.from" to phase.name,
            "tunnel.phase.to" to to.name, "duration_ms" to now - phaseAt, "error.code" to errorCode))
        phase = to
        phaseAt = now
        when (to) {
            TunnelPhase.CONNECTED -> {
                finishAttempt("connected")
                finishReconnect("connected")
                if (statsAt == null) statsAt = now
            }
            TunnelPhase.ERROR -> { finishAttempt("failed", errorCode); finishReconnect("failed", errorCode) }
            TunnelPhase.STOPPING, TunnelPhase.DISCONNECTED -> {
                finishAttempt("cancelled", errorCode); finishReconnect("cancelled", errorCode)
            }
            else -> Unit
        }
    }

    /**
     * A failed health check was repeated; `recovered` means the repeat passed and no reconnect followed,
     * `trafficAlive` that it failed too but the tunnel received [rxDeltaBytes] meanwhile and was kept.
     */
    @Synchronized fun recheck(errorCode: String, recovered: Boolean, trafficAlive: Boolean = false, rxDeltaBytes: Long? = null) {
        emit("tunnel.recheck", if (recovered) Severity.INFO else Severity.WARN,
            mapOf("error.code" to errorCode, "result" to when {
                trafficAlive -> "traffic_alive"
                recovered -> "recovered"
                else -> "failed"
            }) + (rxDeltaBytes?.let { mapOf("rx.delta_bytes" to it) } ?: emptyMap()))
    }

    /** Failed rounds belong to the same outage until recovery, stop or a terminal error. */
    @Synchronized fun failedCheck(errorCode: String, onFailedAttempt: () -> Unit = {}): Boolean {
        val firstFailure = reconnectErrorCode == null
        if (finishAttempt("failed", errorCode)) onFailedAttempt()
        if (reconnectAt == null) startReconnect("check_failed")
        reconnectErrorCode = errorCode
        return firstFailure
    }

    @Synchronized fun reconnect(reason: String) {
        if (initialAttemptPending) return
        finishAttempt("failed", reason)
        if (reconnectAt == null) startReconnect(reason)
        reconnectAttempts++
        nextAttempt()
    }

    private fun startReconnect(reason: String) {
        reconnectAt = clock()
        reconnectReason = reason
    }

    private fun nextAttempt() {
        attempt++
        attemptAt = clock()
        coreStartMs = null
        endpointAttempts = null
        httpsMs = null
        httpsResult = "not_run"
    }

    private fun finishAttempt(result: String, errorCode: String? = null): Boolean {
        val started = attemptAt ?: return false
        val recorded = result != "failed" || reconnectAt == null
        if (recorded) {
            emit("tunnel.connect", if (result == "failed") Severity.WARN else Severity.INFO,
                mapOf("result" to result, "total_ms" to clock() - started, "core_start_ms" to coreStartMs,
                    "https_check_ms" to httpsMs, "https_check.result" to httpsResult, "error.code" to errorCode) +
                    endpointAttributes())
        }
        attemptAt = null
        return recorded
    }

    private fun finishReconnect(result: String, errorCode: String? = null) {
        val started = reconnectAt ?: return
        emit("tunnel.reconnect", if (result == "failed") Severity.WARN else Severity.INFO,
            mapOf("reason" to reconnectReason, "duration_ms" to clock() - started,
                "result" to result, "tunnel.attempts" to reconnectAttempts,
                "error.code" to (errorCode ?: reconnectErrorCode)) + endpointAttributes())
        reconnectAt = null
        reconnectReason = null
        reconnectAttempts = 0
        reconnectErrorCode = null
    }

    @Synchronized fun resetPacketCounters() { previousStats = LongArray(4) }

    private fun endpointAttributes(): Map<String, Any?> = endpointAttempts?.let { mapOf("endpoint.attempts" to it) } ?: emptyMap()

    /** HEV order: tx packets, tx bytes, rx packets, rx bytes. Handles a restarted packet loop. */
    @Synchronized fun packetStats(stats: LongArray) {
        for (i in 0..3) {
            statsDelta[i] += if (stats[i] >= previousStats[i]) stats[i] - previousStats[i] else stats[i]
            previousStats[i] = stats[i]
        }
        val started = statsAt ?: return
        if (phase != TunnelPhase.CONNECTED || clock() - started < 300_000) return
        emit("tunnel.stats", Severity.INFO, mapOf("tx.packets" to statsDelta[0], "tx.bytes" to statsDelta[1],
            "rx.packets" to statsDelta[2], "rx.bytes" to statsDelta[3]))
        statsDelta = LongArray(4)
        statsAt = clock()
    }

    private fun emit(name: String, severity: Severity, attributes: Map<String, Any?>) {
        write(HealthEvent(name, severity, attributes = context + ("tunnel.attempt" to attempt) + attributes))
    }
}

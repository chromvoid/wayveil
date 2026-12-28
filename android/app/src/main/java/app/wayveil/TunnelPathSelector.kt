package app.wayveil

import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.async
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.coroutineScope

enum class TunnelPath { DIRECT, WHITELIST }
enum class WhitelistError { QUOTA_EXHAUSTED, BYPASS_UNAVAILABLE }

internal const val WHITELIST_RECHECK_INTERVAL = 5 * 60 * 1_000L

internal fun interface PathClock { fun now(): Long }

internal interface PathMemory {
    fun rememberedWhitelist(networkKey: String, now: Long): Boolean
    fun rememberPath(networkKey: String, whitelist: Boolean, now: Long)
    fun rememberedFallback(networkKey: String, now: Long): Boolean
    fun rememberFallback(networkKey: String, fallback: Boolean, now: Long)
}

internal interface PathRunner {
    suspend fun start(path: TunnelPath, networkKey: String)
    suspend fun stop()
}

internal data class PathState(
    val path: TunnelPath = TunnelPath.DIRECT,
    val error: WhitelistError? = null,
    val nextCheckAt: Long? = null,
    /** On the CDN path: no whitelist was detected, but every direct endpoint failed (a direct-failure fallback). */
    val fallback: Boolean = false,
)

/** Calls are serialized by the owner; cancelling a call also cancels its probes and pending start. */
internal class TunnelPathSelector(
    private val clock: PathClock,
    private val memory: PathMemory,
    private val runner: PathRunner,
    private val probes: (String) -> WhitelistProbe,
    private val publish: suspend (PathState) -> Unit = {},
    private val telemetry: (String, WhitelistProbeResult, String) -> Unit = { _, _, _ -> },
    /** Network key, whether the fallback was remembered, and the CDN start failure, if any. */
    private val fallbackTelemetry: (String, Boolean, Exception?) -> Unit = { _, _, _ -> },
) {
    @Volatile var state = PathState()
        private set
    @Volatile var networkKey = ""
        private set
    // Whether the last CDN start succeeded: the recheck keeps a working fallback.
    private var cdnStarted = false

    suspend fun operate(reason: String, networkKey: String, hasCdn: Boolean, exhausted: Boolean) {
        when {
            reason == "start" -> connect(networkKey, hasCdn, exhausted, reason)
            reason == "network_change" || networkKey != this.networkKey -> connect(networkKey, hasCdn, exhausted, "network_change")
            reason == "recheck" -> recheck(hasCdn, exhausted)
            reason == "ticket_refresh" -> restart(hasCdn, exhausted)
            reason == "catalog_refresh" -> refresh(hasCdn, exhausted)
            else -> connectFailed(hasCdn, exhausted)
        }
    }

    suspend fun connect(networkKey: String, hasCdn: Boolean, exhausted: Boolean, reason: String = "start") {
        this.networkKey = networkKey
        when {
            memory.rememberedWhitelist(networkKey, clock.now()) ->
                if (reason == "network_change") connectRememberedNetwork(hasCdn, exhausted)
                else whitelist(hasCdn, exhausted)
            // The probes pass on such networks, so only the remembered failure saves the 27-second direct attempt.
            memory.rememberedFallback(networkKey, clock.now()) && unavailable(hasCdn, exhausted) == null ->
                fallback(remembered = true)?.let { throw it }
            else -> {
                update(PathState())
                connectDirect(hasCdn, exhausted, reason)
            }
        }
    }

    private suspend fun connectDirect(hasCdn: Boolean, exhausted: Boolean, reason: String) = coroutineScope {
        val start = async { attempt(TunnelPath.DIRECT) }
        val probe = async { inspect(foreignOnly = false, reason) }
        val result = probe.await()
        if (result.detected) {
            start.cancelAndJoin()
            whitelist(hasCdn, exhausted)
        } else {
            val failure = start.await()
            if (failure != null) failedDirect(failure, hasCdn, exhausted, result)
            else rememberDirect()
        }
    }

    private suspend fun connectRememberedNetwork(hasCdn: Boolean, exhausted: Boolean) = coroutineScope {
        val start = async {
            try { whitelist(hasCdn, exhausted); null }
            catch (failure: CancellationException) { throw failure }
            catch (failure: Exception) { failure }
        }
        val probe = async { inspect(foreignOnly = true, "network_change") }
        if (probe.await().directReachable) {
            start.cancelAndJoin()
            direct(hasCdn, exhausted)
        } else start.await()?.let { throw it }
    }

    suspend fun recheck(hasCdn: Boolean, exhausted: Boolean) {
        if (clock.now() < (state.nextCheckAt ?: Long.MAX_VALUE)) return
        if (state.path == TunnelPath.DIRECT) {
            update(state.copy(nextCheckAt = null))
            return
        }
        // Schedule before IO so a failed probe cannot cause a busy retry loop.
        update(state.copy(nextCheckAt = clock.now() + WHITELIST_RECHECK_INTERVAL))
        // A working fallback stays: its probes report direct as reachable while direct handshakes time out.
        if (state.fallback && state.error == null && cdnStarted) refresh(hasCdn, exhausted)
        else if (inspect(foreignOnly = true, "recheck").directReachable) direct(hasCdn, exhausted)
        else refresh(hasCdn, exhausted)
    }

    suspend fun connectFailed(hasCdn: Boolean, exhausted: Boolean) {
        if (state.path == TunnelPath.WHITELIST) {
            if (state.error == null && unavailable(hasCdn, exhausted) == null) startCdn()?.let { throw it }
            else refresh(hasCdn, exhausted)
            return
        }
        if (state.nextCheckAt?.let { clock.now() >= it } == true) {
            update(state.copy(nextCheckAt = null))
        }
        direct(hasCdn, exhausted)
    }

    suspend fun restart(hasCdn: Boolean, exhausted: Boolean) {
        if (state.path == TunnelPath.WHITELIST) whitelist(hasCdn, exhausted, state.fallback)
        else direct(hasCdn, exhausted)
    }

    /** Apply catalog availability without replacing the selected network or its probe deadline. */
    suspend fun refresh(hasCdn: Boolean, exhausted: Boolean) {
        if (state.path != TunnelPath.WHITELIST) return
        val error = unavailable(hasCdn, exhausted)
        if (error != state.error) whitelist(hasCdn, exhausted, state.fallback)
    }

    private suspend fun failedDirect(failure: Exception, hasCdn: Boolean, exhausted: Boolean, result: WhitelistProbeResult) {
        if (result.detected) return whitelist(hasCdn, exhausted)
        if (failure.telemetryErrorCode() == "core_no_endpoint" && unavailable(hasCdn, exhausted) == null) {
            if (fallback(remembered = false) == null) return
            // Direct keeps priority while the CDN fails too, as when the node is down; the next probe tries the CDN again.
        }
        update(PathState(nextCheckAt = clock.now() + WHITELIST_RECHECK_INTERVAL))
        throw failure
    }

    /** The CDN path for a network where no whitelist was detected but every direct endpoint failed. */
    private suspend fun fallback(remembered: Boolean): Exception? {
        // Written before the first suspension, so a ticket refresh that cancels this start cannot lose it.
        // The probes found no whitelist, so an older whitelist memory must not take precedence over the fallback.
        if (!remembered) {
            memory.rememberFallback(networkKey, true, clock.now())
            memory.rememberPath(networkKey, false, clock.now())
        }
        update(PathState(TunnelPath.WHITELIST, null, clock.now() + WHITELIST_RECHECK_INTERVAL, fallback = true))
        val failure = startCdn()
        fallbackTelemetry(networkKey, remembered, failure)
        // A network whose CDN fails is not sent past direct for six hours, as when the node itself is down.
        if (failure != null) memory.rememberFallback(networkKey, false, clock.now())
        return failure
    }

    private suspend fun direct(hasCdn: Boolean, exhausted: Boolean) {
        if (state.path != TunnelPath.DIRECT) {
            update(PathState())
        }
        val failure = attempt(TunnelPath.DIRECT)
        if (failure == null) rememberDirect()
        else {
            if (clock.now() < (state.nextCheckAt ?: Long.MIN_VALUE)) throw failure
            failedDirect(failure, hasCdn, exhausted, inspect(foreignOnly = false, "connect_failed"))
        }
    }

    private fun rememberDirect() {
        memory.rememberPath(networkKey, false, clock.now())
        memory.rememberFallback(networkKey, false, clock.now())
    }

    private suspend fun whitelist(hasCdn: Boolean, exhausted: Boolean, fallback: Boolean = false) {
        if (!fallback) memory.rememberPath(networkKey, true, clock.now())
        val error = unavailable(hasCdn, exhausted)
        update(PathState(TunnelPath.WHITELIST, error, clock.now() + WHITELIST_RECHECK_INTERVAL, fallback))
        if (error != null) runner.stop()
        else startCdn()?.let { throw it }
    }

    private suspend fun startCdn(): Exception? {
        cdnStarted = false
        return attempt(TunnelPath.WHITELIST).also { cdnStarted = it == null }
    }

    private fun unavailable(hasCdn: Boolean, exhausted: Boolean): WhitelistError? = when {
        exhausted -> WhitelistError.QUOTA_EXHAUSTED
        !hasCdn -> WhitelistError.BYPASS_UNAVAILABLE
        else -> null
    }

    private suspend fun inspect(foreignOnly: Boolean, reason: String): WhitelistProbeResult =
        probes(networkKey).check(foreignOnly).also { telemetry(networkKey, it, reason) }

    private suspend fun attempt(path: TunnelPath): Exception? = try {
        runner.start(path, networkKey)
        null
    } catch (failure: CancellationException) { throw failure }
    catch (failure: Exception) { failure }

    private suspend fun update(value: PathState) {
        state = value
        publish(value)
    }

}

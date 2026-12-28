package app.wayveil

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.content.pm.ServiceInfo
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.net.VpnService
import android.os.Build
import android.os.PowerManager
import android.os.Process
import android.os.SystemClock
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.core.content.ContextCompat
import com.chromvoid.core.mobile.Engine
import com.chromvoid.core.mobile.Mobile
import com.chromvoid.core.mobile.Platform
import java.net.URL
import java.util.concurrent.atomic.AtomicReference
import java.util.concurrent.atomic.AtomicBoolean
import kotlin.coroutines.resume
import kotlin.coroutines.resumeWithException
import javax.net.ssl.HttpsURLConnection
import kotlinx.coroutines.*
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.serialization.json.*

enum class TunnelPhase { DISCONNECTED, CONNECTING, CONNECTED, RECONNECTING, STOPPING, ERROR }
data class TunnelStatus(
    val phase: TunnelPhase = TunnelPhase.DISCONNECTED, val error: String? = null,
    val profile: ConnectionProfile? = null, val node: CatalogNode? = null,
    val path: TunnelPath = TunnelPath.DIRECT, val endpointKind: String? = null,
    val whitelistQuota: WhitelistQuota? = null, val whitelistError: WhitelistError? = null,
    /** On [TunnelPath.WHITELIST]: the CDN carries a direct-failure fallback, not a whitelist bypass. */
    val fallback: Boolean = false,
) {
    val running get() = phase in setOf(TunnelPhase.CONNECTING, TunnelPhase.CONNECTED, TunnelPhase.RECONNECTING, TunnelPhase.STOPPING)

    internal fun withWhitelistError(value: WhitelistError?) = copy(
        phase = if (value != null && phase !in setOf(TunnelPhase.STOPPING, TunnelPhase.DISCONNECTED)) TunnelPhase.RECONNECTING else phase,
        whitelistError = value,
    )
}

/**
 * Leaving doze or a long screen-off restarts the tunnel, unless it received [LIVE_TRAFFIC_RX_BYTES] in the
 * [WAKE_TRAFFIC_WINDOW] before the wake ([recentRxBytes]): a restart would drop that call, so it is only checked.
 */
internal fun shouldReconnectOnWake(screenOffMs: Long, exitedIdle: Boolean, recentRxBytes: Long? = null): Boolean =
    (exitedIdle || screenOffMs >= 30 * 60 * 1000L) && (recentRxBytes ?: 0) < LIVE_TRAFFIC_RX_BYTES

/**
 * A failed first connect ends the service only when the user is there to see the error and the network was up.
 * An automatic restart (after the process was killed, a reboot or an update) and a connect without any network
 * keep the tunnel in RECONNECTING, so the next network change or retry brings it back without opening the app.
 */
internal fun startFailureEndsTunnel(automaticStart: Boolean, hasNetwork: Boolean): Boolean =
    !automaticStart && hasNetwork

/** Without a physical network a connect attempt cannot succeed; the network callback reconnects once one appears. */
internal fun shouldRetryConnect(needsReconnect: Boolean, pathBusy: Boolean, pathError: Boolean, hasNetwork: Boolean): Boolean =
    needsReconnect && !pathBusy && !pathError && hasNetwork

// The health loop and a network change can overlap, so each uses its own bounded lock.
internal inline fun <T> PowerManager.WakeLock.duringTunnelAttempt(timeoutMs: Long, attempt: () -> T): T {
    acquire(timeoutMs)
    try { return attempt() } finally { if (isHeld) release() }
}

internal fun nextReconnectDelay(previous: Long): Long = (previous * 2).coerceIn(5_000L, 60_000L)

internal fun nextAccessRetryDelay(previous: Long, failed: Boolean): Long =
    if (failed) (previous * 2).coerceIn(30_000L, 300_000L) else 0L

internal fun accessRefreshDelay(ticketExpiresAt: Long, now: Long, retryDelay: Long = 0L): Long {
    val renewal = ((ticketExpiresAt - now - 300) * 1_000).coerceIn(30_000L, 300_000L)
    return if (retryDelay == 0L) renewal else minOf(renewal, retryDelay)
}

internal suspend fun waitForAccessRefresh(wait: Long, retryDelay: Long, wakeups: Channel<Unit>): Long {
    if (retryDelay == 0L) delay(wait)
    else if (withTimeoutOrNull(wait) { wakeups.receive() } != null) return 0L
    return retryDelay
}

internal fun shouldRefreshAccess(retry: Boolean, hasNetwork: Boolean): Boolean = !retry || hasNetwork

internal fun ensureTunnelNetwork(expectedKey: String, currentKey: String?) {
    if (currentKey != expectedKey) throw CancellationException("The physical network changed")
}

internal data class ConnectionCheck(val reachable: Boolean, val errorCode: String? = null,
    val httpsMs: Long? = null, val httpsResult: String = "not_run", val firstFailure: String? = null,
    /** Both checks failed, but the tunnel received [rxDeltaBytes] meanwhile, so it counts as reachable. */
    val trafficAlive: Boolean = false, val rxDeltaBytes: Long? = null)

internal const val HEALTH_RECHECK_DELAY = 2_000L

/**
 * On a running tunnel one lost check is not an outage, and a reconnect costs 5–90 s without traffic,
 * so a failed check is repeated once and only a second failure in a row reports the tunnel as down.
 * A check opens a new connection, and some networks hold new handshakes while open streams still work: when
 * [traffic] of the checked core grew by [LIVE_TRAFFIC_RX_BYTES] received from the first check to the end of
 * the second, the tunnel counts as reachable, since a restart would drop that traffic.
 */
internal suspend fun checkTunnelHealth(
    needsReconnect: Boolean,
    reconnect: () -> Unit,
    check: suspend () -> ConnectionCheck,
    recheck: suspend () -> ConnectionCheck = check,
    traffic: () -> TrafficMark? = { null },
): ConnectionCheck? {
    if (needsReconnect) { reconnect(); return null }
    val base = traffic()
    val first = check()
    if (first.reachable || first.errorCode == "superseded") return first
    val second = recheck().copy(firstFailure = first.errorCode ?: "check_failed")
    if (second.reachable || second.errorCode == "superseded") return second
    val received = trafficGrowth(base, traffic())?.rxBytes ?: return second
    return if (received >= LIVE_TRAFFIC_RX_BYTES) second.copy(reachable = true, trafficAlive = true, rxDeltaBytes = received)
        else second.copy(rxDeltaBytes = received)
}

// TrySwitch probes the transport. Only HTTPS through the VPN confirms the packet path as well.
internal suspend fun verifiedFallback(
    candidates: List<String>,
    switch: suspend (String) -> Boolean,
    verify: suspend () -> ConnectionCheck,
): ConnectionCheck? {
    for (id in candidates) {
        if (!switch(id)) continue
        val result = verify()
        if (result.reachable) return result
        if (result.errorCode == "superseded") break
    }
    return null
}

internal suspend fun connectNodes(nodes: List<CatalogNode?>, connect: suspend (CatalogNode?) -> Boolean) {
    for ((index, node) in nodes.withIndex()) {
        try {
            if (connect(node)) return
        } catch (failure: CancellationException) {
            throw failure
        } catch (failure: Exception) {
            if (index == nodes.lastIndex ||
                failure.telemetryErrorCode() !in setOf("core_no_endpoint", "core_authentication_failed")) throw failure
        }
    }
}

class WayveilVpnService : VpnService() {
    private val restart get() = (application as WayveilApplication).tunnelRestart
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private val lock = Mutex()
    private val pathLock = Mutex()
    private val connectWakeLock by lazy {
        getSystemService(PowerManager::class.java).newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "wayveil:connect")
            .apply { setReferenceCounted(false) }
    }
    private val fallbackWakeLock by lazy {
        getSystemService(PowerManager::class.java).newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "wayveil:fallback")
            .apply { setReferenceCounted(false) }
    }
    @Volatile private var core: Engine? = null
    private var tunnelMetrics: TunnelMetrics? = null
    private var lastTrafficWrite = -30_000L
    private var persistedTraffic: TrafficTotals? = null
    private var lastMetricsWakeup = -10_000L
    private var platform: TunnelPlatform? = null
    private var telemetryNetwork: (() -> Network?)? = null
    private var packetThread: Thread? = null
    private var startupJob: Job? = null
    private var startAccepted = false
    @Volatile private var automaticStart = false
    private var healthJob: Job? = null
    private var accessJob: Job? = null
    private var settingsJob: Job? = null
    @Volatile private var pathJob: Job? = null
    private var pathMonitorJob: Job? = null
    private var pathSelector: TunnelPathSelector? = null
    private val pathWakeups = Channel<Unit>(Channel.CONFLATED)
    // Path operations hold pathLock through every engine replacement.
    private var pathReason = "start"
    private var engineNetworkKey: String? = null
    private var ticketExpiresAt = 0L
    private var activeProfile: ConnectionProfile? = null
    private var activeNode: CatalogNode? = null
    private var nodeChoice: String? = null
    private var activeEndpoint: Pair<String, String>? = null
    private val endpointPreferences by lazy {
        val preferences = getSharedPreferences("endpoints", MODE_PRIVATE)
        EndpointPreferences(
            { checkNotNull(platform).networkKey() },
            { preferences.getString(it, null) },
            { key, value -> preferences.edit().putString(key, value).commit() },
        )
    }
    private var activeRules: JsonObject? = null
    private var generation = 0L
    private var needsReconnect = false
    private var reconnectDelay = 0L
    private var retryAt = 0L
    private val accessWakeups = Channel<Unit>(Channel.CONFLATED)
    private var startupCheck: ConnectionCheck? = null
    private var lastHealthLog = 0L
    private val healthWakeups = Channel<Unit>(Channel.CONFLATED)
    private val probe = AtomicReference<HttpsURLConnection?>()
    private var receiverRegistered = false
    private var screenOffAt: Long? = null
    private var wasDeviceIdle = false
    // Guarded by lock: the core's counters at the last health check, and samples while the screen is off.
    private var healthTraffic: TrafficMark? = null
    private val recentTraffic = RecentTraffic()
    private var trafficSampler: Job? = null
    private var diagnosticHost: String? = null
    private val diagnostics by lazy { TunnelProbes(this, scope) }
    private var reconnectDiagnosticsJob: Job? = null
    private val idleReceiver = object : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) {
            val exitedIdle = when (intent.action) {
                Intent.ACTION_SCREEN_OFF -> {
                    screenOffAt = SystemClock.elapsedRealtime()
                    scope.launch { lock.withLock { sampleTrafficWhileScreenOff() } }
                    return
                }
                Intent.ACTION_SCREEN_ON -> false
                PowerManager.ACTION_DEVICE_IDLE_MODE_CHANGED -> {
                    val idle = getSystemService(PowerManager::class.java).isDeviceIdleMode
                    val exited = wasDeviceIdle && !idle
                    wasDeviceIdle = idle
                    if (!exited) return
                    true
                }
                else -> return
            }
            val screenOffMs = screenOffAt?.let { SystemClock.elapsedRealtime() - it } ?: 0L
            val screenOn = intent.action == Intent.ACTION_SCREEN_ON
            if (screenOn) screenOffAt = null
            scope.launch { lock.withLock {
                val recentRx = core?.let { recentTraffic.rxGrowth(trafficMark(it, generation)) }
                if (screenOn) { trafficSampler?.cancel(); trafficSampler = null }
                val reconnect = shouldReconnectOnWake(screenOffMs, exitedIdle, recentRx)
                Telemetry.event("tunnel.wake", attributes = mapOf(
                    "wake.source" to if (exitedIdle) "idle_exit" else "screen_on",
                    "screen_off_ms" to screenOffMs,
                    "wake.action" to if (reconnect) "reconnect" else "check",
                ) + (recentRx?.let { mapOf("rx.delta_bytes" to it) } ?: emptyMap()))
                if (reconnect) {
                    reconnectCore("device_wake")
                } else {
                    retryAt = 0L
                    healthWakeups.trySend(Unit)
                }
            } }
        }
    }

    /** Called under lock. Samples cost nothing while the CPU sleeps; a call keeps it awake and gets sampled. */
    private fun sampleTrafficWhileScreenOff() {
        if (!receiverRegistered || trafficSampler?.isActive == true ||
            getSystemService(PowerManager::class.java).isInteractive) return
        trafficSampler = scope.launch {
            while (isActive) {
                lock.withLock { core?.let { trafficMark(it, generation) }?.let(recentTraffic::sample) }
                delay(WAKE_TRAFFIC_SAMPLE_INTERVAL)
            }
        }
    }

    private fun trafficMark(engine: Engine, engineGeneration: Long): TrafficMark? = try {
        TrafficMark(engineGeneration, engine.proxyRxBytes(), engine.proxyTxBytes(), SystemClock.elapsedRealtime())
    } catch (_: Exception) { null }

    override fun onCreate() {
        super.onCreate()
        service = this
        Telemetry.serviceStarted()
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == STOP) {
            if (intent.getBooleanExtra("from_notification", false)) {
                Telemetry.event("ui.action", attributes = mapOf("action" to "disconnect", "ui.context" to "notification"))
            }
            requestStop(); return START_NOT_STICKY
        }
        if (!shouldStartTunnel(intent != null, restart.isRequested, Build.VERSION.SDK_INT)) {
            stopSelf()
            return START_NOT_STICKY
        }
        startAccepted = true
        restart.requested()
        if (!state.value.running) {
            // A sticky recreation has no intent; it is as automatic as a restart from TunnelRestart.
            automaticStart = intent == null || intent.getBooleanExtra(EXTRA_AUTOMATIC, false)
            val store = (application as WayveilApplication).profiles
            diagnosticHost = null
            timeline.begin(store.access.value != null, store.access.value?.node)
        }
        try {
            val notification = notification(R.string.connecting)
            if (Build.VERSION.SDK_INT >= 34) startForeground(1, notification, ServiceInfo.FOREGROUND_SERVICE_TYPE_SYSTEM_EXEMPTED)
            else startForeground(1, notification)
        } catch (error: Exception) {
            publishStatus(TunnelStatus(TunnelPhase.ERROR, getString(R.string.start_failed)), error.telemetryErrorCode())
            runDiagnostics()
            stopSelf()
            return START_NOT_STICKY
        }
        if (startupJob?.isActive != true) startupJob = scope.launch { startTunnel() }
        return START_STICKY
    }

    private suspend fun startTunnel() {
        val app = application as WayveilApplication
        val store = app.profiles
        lock.withLock {
            currentCoroutineContext().ensureActive()
            if (core != null || packetThread != null || platform != null) return
            store.refreshVpnApps()
            if (store.selectedVpnApps.value.isEmpty()) {
                publishStatus(TunnelStatus(TunnelPhase.ERROR, getString(R.string.vpn_apps_required)), "vpn_apps_required")
                stopForeground(STOP_FOREGROUND_REMOVE)
                stopSelf()
                return
            }
            if ((store.profile.value == null && store.access.value == null) || prepare(this) != null || !store.consentGranted()) {
                publishStatus(TunnelStatus(TunnelPhase.ERROR, getString(R.string.profile_or_permission_required)), "profile_or_permission_required")
                stopSelf()
                return
            }
            if (automaticStart) keepReconnecting()
            else publishStatus(TunnelStatus(TunnelPhase.CONNECTING))
        }
        try {
            val managed = store.access.value != null
            val adapter = TunnelPlatform(this, networkRecovered = {
                accessWakeups.trySend(Unit)
                scope.launch { lock.withLock {
                    if (retryAt != 0L || pathSelector == null) {
                        reconnectDelay = 0L
                        retryAt = 0L
                        healthWakeups.trySend(Unit)
                    }
                } }
            }) {
                accessWakeups.trySend(Unit)
                // Before the path selector starts, the startup job is waiting for the network.
                if (pathSelector == null) healthWakeups.trySend(Unit)
                else reconnectCore("network_change")
            }
            lock.withLock {
                currentCoroutineContext().ensureActive()
                platform = adapter
                adapter.start()
                val networkSource = adapter::physicalNetwork
                telemetryNetwork = networkSource
                Telemetry.registerTunnelNetwork(networkSource)
            }
            var cachedByBudget = false
            val node = if (managed) awaitStartupNode(adapter) {
                val remembered = endpointPreferences.rememberedWhitelist(adapter.networkKey(), System.currentTimeMillis())
                awaitStartupConnection(scope,
                    connection = { app.access.connectionWithoutFallback(preferCached = remembered) },
                    cached = { failure ->
                        app.access.cachedConnection(failure)?.also { cachedByBudget = failure.code == "catalog_timeout" }
                    })
            } else null
            lock.withLock {
                currentCoroutineContext().ensureActive()
                val profile = node?.profile ?: checkNotNull(store.profile.value)
                setActiveNode(node, profile)
                nodeChoice = store.access.value?.node
                activeRules = app.routing.rules()
                tunnelMetrics = TunnelMetrics(System.currentTimeMillis(), store.traffic.value)
                val apps = store.selectedVpnApps.value
                if (apps.isEmpty()) {
                    requestStop()
                    return
                }
                adapter.openTun(apps)
                pathSelector = createPathSelector()
                needsReconnect = false
                screenOffAt = null
                wasDeviceIdle = getSystemService(PowerManager::class.java).isDeviceIdleMode
                ContextCompat.registerReceiver(this, idleReceiver,
                    IntentFilter().apply {
                        addAction(PowerManager.ACTION_DEVICE_IDLE_MODE_CHANGED)
                        addAction(Intent.ACTION_SCREEN_ON)
                        addAction(Intent.ACTION_SCREEN_OFF)
                    }, ContextCompat.RECEIVER_NOT_EXPORTED)
                receiverRegistered = true
                sampleTrafficWhileScreenOff()
                healthJob = scope.launch { monitorConnection() }
                pathMonitorJob = scope.launch { monitorPath() }
                if (managed) accessJob = scope.launch { monitorAccess(cachedByBudget) }
                settingsJob = scope.launch { monitorSettings(store) }
                reconnectCore("start")
            }
        } catch (error: Exception) {
            if (error is CancellationException) throw error
            lock.withLock {
                currentCoroutineContext().ensureActive()
                Log.e("Wayveil", "Tunnel startup failed: ${error.javaClass.simpleName}")
                accessFailure(error, "tunnel.start")
                runDiagnostics()
                cleanup()
                val message = when (error) {
                    is VpnAppsRequired -> R.string.vpn_apps_required
                    is AccessFailure -> error.messageResource
                    else -> R.string.start_failed
                }
                publishStatus(TunnelStatus(TunnelPhase.ERROR, getString(message)),
                    if (error is VpnAppsRequired) "vpn_apps_required" else error.telemetryErrorCode())
                stopForeground(STOP_FOREGROUND_REMOVE)
                stopSelf()
            }
        }
    }

    private suspend fun awaitStartupNode(adapter: TunnelPlatform, connection: suspend () -> CatalogNode): CatalogNode {
        while (true) {
            if (adapter.physicalNetwork() == null) {
                lock.withLock { keepReconnecting("no_physical_network") }
                healthWakeups.receive()
                continue
            }
            try {
                return awaitManagedConnection(connection)
            } catch (failure: AccessFailure) {
                if ((!failure.networkError && failure.code !in setOf("try_again_later", "server_not_ready")) ||
                    startFailureEndsTunnel(automaticStart, adapter.physicalNetwork() != null)) throw failure
                lock.withLock { keepReconnecting(failure.code) }
                withTimeoutOrNull(30_000L) { healthWakeups.receive() }
            }
        }
    }

    private suspend fun monitorSettings(store: ProfileStore) {
        val access = (application as WayveilApplication).access
        combine(store.access, store.selectedVpnApps, access.state) { _, _, catalog ->
            catalog.error?.let(::AccessFailure)
        }.collect { failure ->
            lock.withLock {
                val adapter = platform ?: return@withLock
                if (state.value.phase == TunnelPhase.STOPPING) return@withLock
                // A foreground catalog refresh can discover revocation before the service's next renewal.
                if (activeNode != null && failure?.terminal == true) {
                    failAccess(failure.messageResource, failure.code)
                    return@withLock
                }
                val apps = store.selectedVpnApps.value
                if (apps.isEmpty()) requestStop()
                else if (apps != adapter.applications || store.access.value?.node != nodeChoice) {
                    reconnectCore("settings_change")
                }
            }
        }
    }

    private fun startPackets(adapter: TunnelPlatform, engine: Engine) {
        check(packetThread == null) { "The packet loop is already running" }
        val native = HevTunnel
        val config = engine.hevConfig()
        val fd = adapter.duplicateTun()
        var prepared = false
        try {
            native.prepare()
            timeline.resetPacketCounters()
            prepared = true
            val worker = Thread({
                val current = Thread.currentThread()
                val result = runCatching { native.run(config, fd) }
                scope.launch { lock.withLock {
                    if (packetThread === current && core != null && state.value.phase != TunnelPhase.STOPPING) {
                        Log.e("Wayveil", "Packet loop stopped: ${result.getOrNull() ?: result.exceptionOrNull()?.javaClass?.simpleName}")
                        failAccess(R.string.start_failed, result.exceptionOrNull()?.telemetryErrorCode()
                            ?: "hev_exit_${result.getOrNull()}")
                    }
                } }
            }, "Wayveil packets")
            packetThread = worker
            worker.start()
        } catch (error: Throwable) {
            packetThread = null
            if (prepared) {
                native.stop()
                native.run(config, fd)
            } else android.os.ParcelFileDescriptor.adoptFd(fd).close()
            throw error
        }
    }

    private fun stopPackets() {
        val worker = packetThread ?: return
        logPacketStats("Stopping packet loop")
        HevTunnel.stop()
        worker.join(10_000)
        check(!worker.isAlive) { "The packet loop did not stop" }
        packetThread = null
    }

    private fun createPathSelector() = TunnelPathSelector(
        clock = PathClock(System::currentTimeMillis),
        memory = object : PathMemory {
            override fun rememberedWhitelist(networkKey: String, now: Long) = endpointPreferences.rememberedWhitelist(networkKey, now)
            override fun rememberPath(networkKey: String, whitelist: Boolean, now: Long) =
                endpointPreferences.rememberPath(networkKey, whitelist, now)
            override fun rememberedFallback(networkKey: String, now: Long) = endpointPreferences.rememberedFallback(networkKey, now)
            override fun rememberFallback(networkKey: String, fallback: Boolean, now: Long) =
                endpointPreferences.rememberFallback(networkKey, fallback, now)
        },
        runner = object : PathRunner {
            override suspend fun start(path: TunnelPath, networkKey: String) = restartEngine(path, networkKey)
            override suspend fun stop() { lock.withLock { closeEngine(); publishStatus(state.value) } }
        },
        probes = {
            val adapter = checkNotNull(platform)
            val catalog = (application as WayveilApplication).access.state.value.catalog
            AndroidWhitelistProbe(adapter.physicalNetwork(), whitelistTargets(catalog?.nodes.orEmpty()), ::protect)
        },
        publish = { selection ->
            lock.withLock {
                publishStatus(state.value.copy(error = null, path = selection.path, fallback = selection.fallback,
                    whitelistError = selection.error), selection.error?.name?.lowercase())
            }
            pathWakeups.trySend(Unit)
        },
        telemetry = { key, result, reason ->
            val event = whitelistStateEvent(result, key, platform?.carrierMccMnc().orEmpty(), reason)
            Telemetry.event(event.name, event.severity, event.body, event.attributes)
        },
        fallbackTelemetry = { key, remembered, failure ->
            val event = pathFallbackEvent(key, platform?.carrierMccMnc().orEmpty(), remembered, failure?.telemetryErrorCode())
            Telemetry.event(event.name, event.severity, event.body, event.attributes)
        },
    )

    /** Only path operations are serialized; probes can interrupt a pending native Start. */
    @Synchronized private fun reconnectCore(reason: String) {
        if (pathSelector == null || state.value.phase == TunnelPhase.STOPPING) return
        if (reason in setOf("connect_failed", "device_wake", "recheck", "catalog_refresh") && pathJob?.isActive == true) return
        pathJob?.cancel()
        probe.getAndSet(null)?.disconnect()
        pathJob = scope.launch {
            pathLock.withLock {
                currentCoroutineContext().ensureActive()
                val selector = pathSelector ?: return@withLock
                pathReason = reason
                try {
                    reconnectNodes(selector, reason)
                } catch (failure: CancellationException) { throw failure }
                catch (failure: Exception) {
                    lock.withLock {
                        currentCoroutineContext().ensureActive()
                        if (timeline.failedCheck(failure.telemetryErrorCode(), ::runDiagnostics)) {
                            accessFailure(failure, "tunnel.path")
                        }
                        if (failure is VpnAppsRequired) {
                            failAccess(R.string.vpn_apps_required, "vpn_apps_required")
                        } else if (reason == "start" && selector.state.path == TunnelPath.DIRECT &&
                            startFailureEndsTunnel(automaticStart, platform?.physicalNetwork() != null)) {
                            failAccess(R.string.start_failed, failure.telemetryErrorCode())
                        } else {
                            keepReconnecting(failure.telemetryErrorCode())
                            // Completion wakes the health loop even on failure. Throttle only failed full rounds.
                            reconnectDelay = nextReconnectDelay(reconnectDelay)
                            retryAt = SystemClock.elapsedRealtime() + reconnectDelay
                        }
                    }
                }
            }
        }.also { job ->
            job.invokeOnCompletion {
                pathWakeups.trySend(Unit)
                healthWakeups.trySend(Unit)
            }
        }
    }

    // The path lock serializes node changes, app allowlist changes, and network recovery.
    private suspend fun reconnectNodes(selector: TunnelPathSelector, reason: String) {
        val app = application as WayveilApplication
        val candidates = lock.withLock {
            currentCoroutineContext().ensureActive()
            if (reason == "network_change" || reason == "device_wake") {
                reconnectDelay = 0L
                retryAt = 0L
            }
            val adapter = checkNotNull(platform)
            val apps = app.profiles.selectedVpnApps.value
            if (apps.isEmpty()) {
                requestStop()
                return
            }
            if (apps != adapter.applications) {
                closeEngine()
                publishStatus(state.value.copy(phase = TunnelPhase.RECONNECTING))
                updateNotification(R.string.reconnecting)
                adapter.openTun(apps)
            }
            if (adapter.physicalNetwork() == null) {
                closeEngine()
                keepReconnecting("no_physical_network")
                return
            }
            val access = app.profiles.access.value
            val choice = access?.node
            val keepNode = activeNode?.id?.takeIf {
                nodeChoice == choice && reason in setOf("settings_change", "ticket_refresh")
            }
            nodeChoice = choice
            when {
                choice == null -> listOf(null)
                reason == "recheck" || reason == "catalog_refresh" -> listOfNotNull(activeNode)
                else -> {
                    val now = System.currentTimeMillis() / 1000
                    val catalog = app.access.state.value.catalog
                    if (catalog != null && catalog.expiresAt != 0L && catalog.expiresAt <= now) {
                        throw AccessFailure("access_expired")
                    }
                    val nodes = catalog?.connectionNodes(choice, now, keepNode, access.russiaPin).orEmpty()
                    if (reason == "start" && nodes.isEmpty()) listOfNotNull(activeNode?.takeIf { it.expiresAt > now }) else nodes
                }
            }
        }
        if (candidates.isEmpty()) throw AccessFailure("node_unavailable")
        connectNodes(candidates) { node ->
            val networkKey = lock.withLock {
                currentCoroutineContext().ensureActive()
                if (node != null) {
                    val changedNode = activeNode?.id != node.id
                    if (changedNode) closeEngine()
                    setActiveNode(node, checkNotNull(node.profile))
                    if (changedNode) {
                        val phase = if (state.value.phase == TunnelPhase.CONNECTING) TunnelPhase.CONNECTING else TunnelPhase.RECONNECTING
                        publishStatus(TunnelStatus(phase, profile = node.profile, node = node))
                    }
                }
                checkNotNull(platform).networkKey()
            }
            val hasCdn = node?.endpoints?.any { it.jsonObject["kind"]?.jsonPrimitive?.content == "vless_xhttp_cdn" } == true
            val exhausted = node?.whitelist?.exhausted == true
            if (reason == "settings_change" || node != candidates.first()) {
                selector.connect(networkKey, hasCdn, exhausted, reason)
            } else selector.operate(reason, networkKey, hasCdn, exhausted)
            selector.state.error == null
        }
    }

    private fun setActiveNode(node: CatalogNode?, profile: ConnectionProfile) {
        activeNode = node
        activeProfile = profile
        diagnosticHost = profile.server
        ticketExpiresAt = node?.expiresAt ?: 0
        timeline.selected(node?.id)
    }

    private suspend fun monitorPath() {
        while (currentCoroutineContext().isActive) {
            if (platform?.physicalNetwork() == null) {
                pathWakeups.receive()
                continue
            }
            val next = pathSelector?.state?.nextCheckAt
            if (next != null && next <= System.currentTimeMillis() && pathJob?.isActive != true) reconnectCore("recheck")
            val wait = if (pathJob?.isActive == true) WHITELIST_RECHECK_INTERVAL
                else pathSelector?.state?.nextCheckAt?.let { (it - System.currentTimeMillis()).coerceAtLeast(1) }
                    ?: WHITELIST_RECHECK_INTERVAL
            withTimeoutOrNull(wait) { pathWakeups.receive() }
        }
    }

    // Called under lock so the status and the health loop see the same pending retry.
    private fun keepReconnecting(errorCode: String? = null) {
        val previous = state.value
        if (previous.phase == TunnelPhase.STOPPING) return
        needsReconnect = true
        publishStatus(previous.copy(phase = TunnelPhase.RECONNECTING, error = null), errorCode)
        if (previous.phase != TunnelPhase.RECONNECTING) updateNotification(R.string.reconnecting)
    }

    // The service keeps the TUN while reconnecting. App selection changes replace the interface separately.
    private fun closeEngine() {
        generation++
        probe.getAndSet(null)?.disconnect()
        stopPackets()
        core?.let { captureMetrics(it) }
        core?.close()
        core = null
        activeEndpoint = null
        engineNetworkKey = null
        startupCheck = null
        tunnelMetrics?.resetEngine()
    }

    private suspend fun restartEngine(path: TunnelPath, networkKey: String) {
        val adapter: TunnelPlatform
        val node: CatalogNode?
        val configs: List<String>
        lock.withLock {
            currentCoroutineContext().ensureActive()
            adapter = checkNotNull(platform)
            needsReconnect = true
            ensureTunnelNetwork(networkKey, adapter.networkKey())
            node = activeNode
            configs = TunnelConfig.attempts(checkNotNull(activeProfile), TunnelConfig.rulesFor(node, checkNotNull(activeRules)), node?.endpoints,
                preferredEndpoint(node, networkKey), whitelistMode = path == TunnelPath.WHITELIST,
                hasIPv6Route = adapter.hasIPv6Route())
            if (configs.size == 1) Mobile.validate(configs.single())
            timeline.reconnect(pathReason)
            closeEngine()
            val phase = if (state.value.phase == TunnelPhase.CONNECTING) TunnelPhase.CONNECTING else TunnelPhase.RECONNECTING
            publishStatus(state.value.copy(phase = phase, error = null))
            if (phase == TunnelPhase.RECONNECTING) updateNotification(R.string.reconnecting)
        }
        connectWakeLock.duringTunnelAttempt(if (configs.size == 1) 75_000L else 120_000L) {
            startAndVerifyEngine(configs, adapter, node, networkKey, path)
        }
    }

    private suspend fun startAndVerifyEngine(
        configs: List<String>, adapter: TunnelPlatform, node: CatalogNode?, networkKey: String, path: TunnelPath,
    ) {
        for ((index, config) in configs.withIndex()) {
            val engine = try {
                startCore(config, adapter, node, networkKey, path)
            } catch (failure: CancellationException) {
                throw failure
            } catch (failure: Exception) {
                if (index != configs.lastIndex) continue
                lock.withLock { keepReconnecting(failure.telemetryErrorCode()) }
                throw failure
            }
            if (verifyStartup(engine, adapter, node, networkKey)) return
        }
        throw AccessFailure("core_no_endpoint")
    }

    private suspend fun verifyStartup(
        engine: Engine, adapter: TunnelPlatform, node: CatalogNode?, networkKey: String,
    ): Boolean {
        try {
            val engineGeneration = lock.withLock {
                currentCoroutineContext().ensureActive()
                ensureTunnelNetwork(networkKey, if (platform === adapter) adapter.networkKey() else null)
                core = engine
                engineNetworkKey = networkKey
                timeline.coreReady()
                startPackets(adapter, engine)
                generation
            }
            suspend fun verify() = checkConnection(engine, engineGeneration, checkCore = false)
            val initial = verify()
            // A core can pass its transfer probe while HTTPS through the actual VPN still fails.
            // Only the fallback core contains ISP transports.
            val check = if (!initial.reachable && initial.httpsMs != null && node != null &&
                engine.activeEndpoint().startsWith("isp.")) {
                val activeId = engine.activeEndpoint()
                val candidates = node.endpoints.mapNotNull {
                    val point = it.jsonObject
                    if ("entry_socks5" in point) point["id"]?.jsonPrimitive?.content?.takeUnless { id -> id == activeId }
                    else null
                }
                verifiedFallback(candidates, switch = { id ->
                    currentCoroutineContext().ensureActive()
                    ensureTunnelNetwork(networkKey, adapter.networkKey())
                    engine.trySwitch(id)
                }, verify = { verify() })?.copy(firstFailure = initial.errorCode) ?: initial
            } else initial
            lock.withLock {
                currentCoroutineContext().ensureActive()
                ensureTunnelNetwork(networkKey, if (platform === adapter) adapter.networkKey() else null)
                if (core !== engine || generation != engineGeneration || state.value.phase == TunnelPhase.STOPPING) {
                    throw CancellationException("The connection attempt was superseded")
                }
                if (!check.reachable) {
                    check.httpsMs?.let { timeline.httpsCheck(it, check.httpsResult) }
                    closeEngine()
                    return false
                }
                healthTraffic = trafficMark(engine, generation)
                startupCheck = check
                needsReconnect = false
                reconnectDelay = 0L
                retryAt = 0L
            }
            return true
        } catch (failure: Throwable) {
            if (core !== engine) engine.close()
            throw failure
        }
    }

    private suspend fun startCore(config: String, adapter: TunnelPlatform, node: CatalogNode?, key: String, path: TunnelPath): Engine =
        suspendCancellableCoroutine { continuation ->
            val pending = AtomicBoolean(true)
            val (sequence, exclusive) = synchronized(coreStartLock) {
                ++coreStartSequence to (pendingCoreStarts++ == 0)
            }
            val physical = adapter.physicalNetwork()
            continuation.invokeOnCancellation { pending.set(false) }
            // Native Start has no cancellation handle; discard late engines and reject further sockets.
            Dispatchers.IO.asExecutor().execute {
                val guarded = object : Platform {
                    override fun physicalDNSServers(): String = adapter.physicalDNSServers()

                    override fun protectSocket(fd: Long) {
                        check(pending.get() && adapter.physicalNetwork() == physical) { "The connection attempt was superseded" }
                        adapter.protectSocket(fd)
                    }
                }
                val result: Result<Engine> = try { Result.success(Mobile.start(config, guarded)) }
                    catch (failure: Exception) { Result.failure(failure) }
                synchronized(coreStartLock) {
                    try {
                        // The report is process-global. Overlapping Starts cannot identify its owner.
                        val reliable = exclusive && sequence == coreStartSequence
                        val report = Mobile.lastStartReport()
                        if (reliable) {
                            timeline.endpointAttempts(report)
                            compactEndpointAttempts(report)?.let { Log.i("Wayveil", "Endpoint attempts: $it") }
                        }
                        if (pending.get() && node != null) endpointPreferences.recordUdpStart(node.id, key, path, report, reliable, System.currentTimeMillis())
                    } finally { pendingCoreStarts-- }
                }
                // Persist the UDP attempt before health checks can schedule the six-hour retry.
                result.fold(onSuccess = { engine ->
                    if (!pending.get()) engine.close()
                    else continuation.resume(engine) { _, unused, _ -> unused.close() }
                }, onFailure = { failure ->
                    if (continuation.isActive) continuation.resumeWithException(failure)
                })
            }
        }

    private suspend fun monitorAccess(refreshSoon: Boolean) {
        val app = application as WayveilApplication
        var retryDelay = nextAccessRetryDelay(0L, refreshSoon)
        while (currentCoroutineContext().isActive) {
            val wait = lock.withLock {
                accessRefreshDelay(ticketExpiresAt, System.currentTimeMillis() / 1000, retryDelay)
            }
            val previousDelay = waitForAccessRefresh(wait, retryDelay, accessWakeups)
            if (!shouldRefreshAccess(retryDelay != 0L, platform?.physicalNetwork() != null)) continue
            // Ignore changes before this request, but retain a recovery signal arriving during it.
            accessWakeups.tryReceive()
            try {
                val previous = lock.withLock { activeNode }
                val node = app.access.connection(keepNode = previous?.id)
                retryDelay = nextAccessRetryDelay(previousDelay, app.access.state.value.error != null)
                val replacement = checkNotNull(node.profile)
                lock.withLock {
                    val current = activeProfile ?: return@withLock
                    if (activeNode !== previous || pathJob?.isActive == true || nodeChoice != app.profiles.access.value?.node) return@withLock
                    if (previous?.id != node.id) {
                        reconnectCore("ticket_refresh")
                        return@withLock
                    }
                    val changed = current.server != replacement.server || current.port != replacement.port ||
                        current.serverName != replacement.serverName || current.obfsPassword != replacement.obfsPassword || current.certificate != replacement.certificate ||
                        endpointsChanged(previous.endpoints, node.endpoints)
                    val renew = shouldRenewTicket(ticketExpiresAt, node.expiresAt, System.currentTimeMillis() / 1000)
                    setActiveNode(node, replacement)
                    publishStatus(state.value.copy(profile = activeProfile, node = activeNode))
                    if (changed || renew) reconnectCore("ticket_refresh")
                    else if (pathSelector?.state?.path == TunnelPath.WHITELIST && pathJob?.isActive != true) reconnectCore("catalog_refresh")
                }
            } catch (failure: AccessFailure) {
                accessFailure(failure, "tunnel.refresh_access")
                if (failure.terminal) {
                    lock.withLock { failAccess(failure.messageResource, failure.code) }
                    return
                }
                retryDelay = nextAccessRetryDelay(previousDelay, failed = true)
                // Keep the TUN in place during outages; the next refresh can recover it.
            } catch (failure: CancellationException) { throw failure }
            catch (failure: Exception) {
                accessFailure(failure, "tunnel.refresh_access")
                lock.withLock { failAccess(R.string.start_failed, failure.telemetryErrorCode()) }; return
            }
        }
    }

    private fun failAccess(message: Int, errorCode: String) {
        runDiagnostics()
        cleanup()
        publishStatus(TunnelStatus(TunnelPhase.ERROR, getString(message)), errorCode)
        stopForeground(STOP_FOREGROUND_REMOVE)
        stopSelf()
    }

    // Called under lock after checking that the engine still owns this network.
    private fun publishCheck(check: ConnectionCheck, engine: Engine, networkKey: String) {
        needsReconnect = !check.reachable
        if (check.reachable) rememberEndpoint(engine, activeNode, networkKey)
        check.httpsMs?.let { timeline.httpsCheck(it, check.httpsResult) }
        check.firstFailure?.let { timeline.recheck(it, check.reachable, check.trafficAlive, check.rxDeltaBytes) }
        if (!check.reachable) timeline.failedCheck(check.errorCode ?: "check_failed", ::runDiagnostics)
        publishStatus(TunnelStatus(if (check.reachable) TunnelPhase.CONNECTED else TunnelPhase.RECONNECTING,
            profile = activeProfile, node = activeNode), check.errorCode.takeUnless { check.reachable })
        updateNotification(if (check.reachable) R.string.connected else R.string.reconnecting)
    }

    private suspend fun monitorConnection() {
        while (currentCoroutineContext().isActive) {
            restart.postpone()
            val remaining: Long
            val retryMissingCore: Boolean
            val hasNetwork: Boolean
            val snapshot = lock.withLock {
                remaining = retryAt - SystemClock.elapsedRealtime()
                hasNetwork = platform?.physicalNetwork() != null
                val busy = pathJob?.isActive == true
                val pathError = pathSelector?.state?.error != null
                retryMissingCore = shouldRetryConnect(needsReconnect, busy, pathError, hasNetwork)
                if (remaining > 0 || busy || pathError) null
                else core?.let {
                    ConnectionSnapshot(it, generation, needsReconnect, engineNetworkKey.orEmpty(), startupCheck)
                        .also { startupCheck = null }
                }
            }
            if (snapshot == null) {
                when {
                    !hasNetwork -> healthWakeups.receive()
                    remaining > 0 -> withTimeoutOrNull(remaining) { healthWakeups.receive() }
                    retryMissingCore -> reconnectCore("connect_failed")
                    else -> withTimeoutOrNull(5_000L) { healthWakeups.receive() }
                }
                continue
            }
            val (engine, currentGeneration, retry, networkKey, firstCheck) = snapshot
            val probeTunnel = suspend { checkConnection(engine, currentGeneration, checkCore = true) }
            val check = firstCheck ?: checkTunnelHealth(retry,
                reconnect = { reconnectCore("connect_failed") },
                check = probeTunnel,
                recheck = {
                    fallbackWakeLock.duringTunnelAttempt(30_000L) {
                        delay(HEALTH_RECHECK_DELAY)
                        probeTunnel()
                    }
                },
                traffic = { trafficMark(engine, currentGeneration) },
            )
            if (check == null) continue
            val reachable = check.reachable
            currentCoroutineContext().ensureActive()
            // The pause step a live return to Hysteria2 is taken at.
            var udpRetryLevel = 0
            var leavingUdp = false
            val switchEndpoints = lock.withLock {
                if (core === engine && generation == currentGeneration && state.value.phase != TunnelPhase.STOPPING) {
                    val traffic = trafficMark(engine, currentGeneration)
                    val sinceLastCheck = trafficGrowth(healthTraffic, traffic)
                    healthTraffic = traffic
                    publishCheck(check, engine, networkKey)
                    val now = android.os.SystemClock.elapsedRealtime()
                    if (reachable && now - lastHealthLog >= 30_000) {
                        lastHealthLog = now
                        logPacketStats("VPN health OK; core=${Mobile.version()}")
                    }
                    val node = activeNode ?: return@withLock null
                    val activeId = engine.activeEndpoint()
                    val active = node.endpoints.firstOrNull { it.jsonObject["id"]?.jsonPrimitive?.content == activeId }?.jsonObject
                    val activeKind = active?.get("kind")?.jsonPrimitive?.content
                    if (!reachable) {
                        leavingUdp = activeKind == "hysteria2"
                        return@withLock tcpFallbackEndpoints(active, node.endpoints, platform?.hasIPv6Route() == true)
                    }
                    if (node.endpoints.any { it.jsonObject.routeTier() != null }) return@withLock null
                    // Failing checks with live traffic mean a network that holds new connections: no switch there.
                    if (reachable && !retry && !check.trafficAlive && pathSelector?.state?.path == TunnelPath.DIRECT &&
                        pathJob?.isActive != true && platform?.networkKey() == networkKey) {
                        udpRetryLevel = endpointPreferences.udpRetryLevel(node.id, networkKey)
                        return@withLock endpointPreferences.takeUdpRetry(node.id, networkKey, activeKind, node.endpoints,
                            sinceLastCheck, System.currentTimeMillis())
                    }
                }
                null
            }
            val latency = if (reachable && !check.trafficAlive) try { engine.ping() } catch (error: Exception) {
                accessFailure(error, "tunnel.ping"); null
            } else null
            currentCoroutineContext().ensureActive()
            lock.withLock {
                if (core === engine && generation == currentGeneration && state.value.phase != TunnelPhase.STOPPING) {
                    if (latency != null) tunnelMetrics?.recordLatency(latency, SystemClock.elapsedRealtime())
                    captureMetrics(engine)
                    persistTraffic()
                }
            }
            fun current() = core === engine && generation == currentGeneration && platform?.networkKey() == networkKey &&
                state.value.phase != TunnelPhase.STOPPING && pathJob?.isActive != true
            suspend fun switch(id: String): Boolean {
                currentCoroutineContext().ensureActive()
                if (!lock.withLock { current() }) return false
                val switched = try { engine.trySwitch(id) }
                catch (failure: CancellationException) { throw failure }
                catch (failure: Exception) { accessFailure(failure, if (reachable) "tunnel.retry_udp" else "tunnel.fallback"); return false }
                currentCoroutineContext().ensureActive()
                val event = when {
                    reachable -> "tunnel.udp_retry"
                    leavingUdp -> "tunnel.udp_fallback"
                    else -> "tunnel.tcp_fallback"
                }
                Telemetry.event(event, attributes = mapOf(
                    "endpoint.id" to id, "result" to if (switched) "switched" else "failed",
                ) + if (reachable) mapOf("udp.retry.level" to udpRetryLevel) else emptyMap())
                return switched && lock.withLock { current() }
            }
            if (reachable) {
                if (switchEndpoints.orEmpty().any { switch(it) }) {
                    lock.withLock { if (current()) rememberEndpoint(engine, activeNode, networkKey) }
                }
                withTimeoutOrNull(30_000L) { healthWakeups.receive() }
            } else if (!switchEndpoints.isNullOrEmpty()) {
                // Keep the CPU awake through verification. A failed switch leaves needsReconnect set.
                val recovered = fallbackWakeLock.duringTunnelAttempt(60_000L) {
                    val verified = verifiedFallback(switchEndpoints, ::switch) {
                        checkConnection(engine, currentGeneration, checkCore = false)
                    } ?: return@duringTunnelAttempt false
                    lock.withLock {
                        if (!current()) return@withLock false
                        if (leavingUdp) activeNode?.let {
                            endpointPreferences.recordUdpAttempt(it.id, networkKey, System.currentTimeMillis())
                        }
                        healthTraffic = trafficMark(engine, currentGeneration)
                        publishCheck(verified, engine, networkKey)
                        true
                    }
                }
                if (recovered) withTimeoutOrNull(30_000L) { healthWakeups.receive() }
            }
        }
    }

    private data class ConnectionSnapshot(
        val engine: Engine, val generation: Long, val retry: Boolean, val networkKey: String, val firstCheck: ConnectionCheck?,
    )

    private suspend fun checkConnection(engine: Engine, currentGeneration: Long, checkCore: Boolean): ConnectionCheck {
        // Mobile.start already verifies data transfer on the selected endpoint.
        if (checkCore) {
            try { engine.check() }
            catch (error: Exception) { return ConnectionCheck(false, error.telemetryErrorCode()) }
        }
        currentCoroutineContext().ensureActive()
        val connectivity = getSystemService(ConnectivityManager::class.java)
        val network = connectivity.allNetworks.firstOrNull { network ->
            connectivity.getNetworkCapabilities(network)?.let {
                it.hasTransport(NetworkCapabilities.TRANSPORT_VPN) &&
                    (Build.VERSION.SDK_INT < 30 || it.ownerUid == Process.myUid())
            } == true
        } ?: return ConnectionCheck(false, "vpn_network_unavailable")
        val started = SystemClock.elapsedRealtime()
        val connection = try {
            network.openConnection(URL("https://1.1.1.1/cdn-cgi/trace")) as HttpsURLConnection
        } catch (error: Exception) {
            return ConnectionCheck(false, error.telemetryErrorCode(), SystemClock.elapsedRealtime() - started, "error")
        }
        return try {
            val current = lock.withLock {
                currentCoroutineContext().ensureActive()
                if (core !== engine || generation != currentGeneration || state.value.phase == TunnelPhase.STOPPING) {
                    false
                } else {
                    probe.set(connection)
                    true
                }
            }
            if (!current) return ConnectionCheck(false, "superseded")
            connection.connectTimeout = 8_000
            connection.readTimeout = 8_000
            connection.useCaches = false
            connection.instanceFollowRedirects = false
            val status = connection.responseCode
            ConnectionCheck(status == 200, if (status == 200) null else "https_status_$status",
                SystemClock.elapsedRealtime() - started, if (status == 200) "ok" else "failed")
        } catch (error: CancellationException) { throw error }
        catch (error: Exception) {
            ConnectionCheck(false, error.telemetryErrorCode(), SystemClock.elapsedRealtime() - started, "error")
        }
        finally { connection.disconnect(); probe.compareAndSet(connection, null) }
    }

    private fun logPacketStats(message: String) {
        val stats = HevTunnel.stats()
        timeline.packetStats(stats)
        Log.i("Wayveil", "$message; HEV txPackets=${stats[0]} txBytes=${stats[1]} rxPackets=${stats[2]} rxBytes=${stats[3]}")
    }

    private fun preferredEndpoint(node: CatalogNode?, networkKey: String): String? = node?.let {
        endpointPreferences.startEndpoint(it.id, networkKey, it.endpoints, System.currentTimeMillis())
    }

    private fun rememberEndpoint(engine: Engine, node: CatalogNode?, networkKey: String) {
        if (networkKey != platform?.networkKey()) return
        val id = engine.activeEndpoint()
        if (id.isEmpty()) return
        val endpoints = node?.endpoints
        val kind = if (endpoints.isNullOrEmpty()) "hysteria2" else endpoints
            .firstOrNull { it.jsonObject["id"]?.jsonPrimitive?.content == id }
            ?.jsonObject?.get("kind")?.jsonPrimitive?.content.orEmpty()
        // Called under lock for the current core, so generation names the core that runs this endpoint.
        if (node != null) endpointPreferences.remember(node.id, networkKey, id, kind, System.currentTimeMillis(), node.endpoints, generation)?.let {
            Telemetry.event("tunnel.udp_run", attributes = mapOf(
                "duration_ms" to it.durationMs, "result" to it.result, "udp.retry.level" to it.level,
            ))
        }
        val endpoint = id to kind
        if (activeEndpoint != endpoint) {
            activeEndpoint = endpoint
            Log.i("Wayveil", "Active endpoint: id=$id kind=$kind")
            Telemetry.event("tunnel.endpoint", attributes = mapOf("endpoint.id" to id, "endpoint.kind" to kind))
            publishStatus(state.value)
        }
    }

    // Called under lock, alongside the existing health tick or before the engine is closed.
    private fun captureMetrics(engine: Engine) {
        val metrics = tunnelMetrics ?: return
        timeline.packetStats(HevTunnel.stats())
        val snapshot = metrics.sample(engine.proxyRxBytes(), engine.proxyTxBytes(),
            engine.downloadMedianBps(), engine.downloadPeakBps(), System.currentTimeMillis())
        (application as WayveilApplication).profiles.updateTraffic(snapshot.totals, persist = false)
        if (state.value.phase == TunnelPhase.CONNECTED) metricsState.value = snapshot
    }

    private fun persistTraffic(stopping: Boolean = false) {
        val totals = tunnelMetrics?.snapshot()?.totals ?: return
        val now = SystemClock.elapsedRealtime()
        if (totals != persistedTraffic && (stopping || now - lastTrafficWrite >= 30_000)) {
            (application as WayveilApplication).profiles.updateTraffic(totals, persist = true)
            persistedTraffic = totals
            lastTrafficWrite = now
        }
    }

    private fun wakeMetrics() {
        scope.launch { lock.withLock {
            if (state.value.phase != TunnelPhase.CONNECTED) return@withLock
            val now = SystemClock.elapsedRealtime()
            val measuredAt = tunnelMetrics?.snapshot()?.lastLatencyAt
            if ((measuredAt == null || now - measuredAt > 10_000) && now - lastMetricsWakeup >= 10_000) {
                lastMetricsWakeup = now
                healthWakeups.trySend(Unit)
            }
        } }
    }

    private fun requestStop() {
        restart.clear()
        publishStatus(TunnelStatus(TunnelPhase.STOPPING))
        metricsState.value = null
        startupJob?.cancel()
        pathJob?.cancel()
        healthJob?.cancel()
        probe.getAndSet(null)?.disconnect()
        scope.launch { lock.withLock {
            val closed = cleanup()
            publishStatus(if (closed) TunnelStatus() else TunnelStatus(TunnelPhase.ERROR, getString(R.string.start_failed)),
                if (closed) null else "packet_shutdown_failed")
            stopForeground(STOP_FOREGROUND_REMOVE)
            stopSelf()
        } }
    }

    private fun cleanup(): Boolean {
        generation++
        pathJob?.cancel()
        pathJob = null
        pathMonitorJob?.cancel()
        pathMonitorJob = null
        pathSelector = null
        engineNetworkKey = null
        accessJob?.cancel()
        accessJob = null
        settingsJob?.cancel()
        settingsJob = null
        activeProfile = null
        activeNode = null
        nodeChoice = null
        startupCheck = null
        activeEndpoint = null
        activeRules = null
        ticketExpiresAt = 0
        healthJob?.cancel()
        healthJob = null
        probe.getAndSet(null)?.disconnect()
        if (receiverRegistered) { unregisterReceiver(idleReceiver); receiverRegistered = false }
        trafficSampler?.cancel()
        trafficSampler = null
        healthTraffic = null
        val packetStopped = try { stopPackets(); true }
        catch (error: Exception) {
            accessFailure(error, "tunnel.stop_packets")
            Log.e("Wayveil", "Packet loop shutdown failed"); false
        }
        core?.let { captureMetrics(it) }
        persistTraffic(stopping = true)
        val engine = core
        core = null
        try { engine?.close() } catch (error: Exception) { accessFailure(error, "tunnel.close_core") }
        tunnelMetrics = null
        metricsState.value = null
        telemetryNetwork?.let(Telemetry::unregisterTunnelNetwork)
        telemetryNetwork = null
        platform?.close()
        platform = null
        return packetStopped
    }

    override fun onRevoke() {
        Telemetry.event("tunnel.revoke", Severity.WARN, attributes = buildMap {
            put("tunnel.phase", state.value.phase.name)
            if (Build.VERSION.SDK_INT >= 29) {
                put("vpn.always_on", isAlwaysOn)
                put("vpn.lockdown", isLockdownEnabled)
            }
        })
        requestStop()
    }
    override fun onDestroy() {
        // A rejected sticky recreation must leave recovery to the pending job.
        if (startAccepted) restart.clear()
        Telemetry.serviceStopped()
        if (service === this) service = null
        startupJob?.cancel()
        pathJob?.cancel()
        healthJob?.cancel()
        probe.getAndSet(null)?.disconnect()
        scope.launch { lock.withLock {
            val closed = cleanup()
            if (state.value.phase != TunnelPhase.ERROR) {
                publishStatus(if (closed) TunnelStatus() else TunnelStatus(TunnelPhase.ERROR, getString(R.string.start_failed)),
                    if (closed) null else "packet_shutdown_failed")
            }
        } }.invokeOnCompletion {
            // Let already-started physical-network diagnostics finish after a failed startup.
            scope.launch {
                diagnostics.join()
                scope.cancel()
            }
        }
        super.onDestroy()
    }

    private fun notification(status: Int): Notification {
        val manager = getSystemService(NotificationManager::class.java)
        manager.createNotificationChannel(NotificationChannel("tunnel", getString(R.string.vpn_channel), NotificationManager.IMPORTANCE_LOW))
        val open = PendingIntent.getActivity(this, 0, Intent(this, MainActivity::class.java), PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        val stop = PendingIntent.getService(this, 1, Intent(this, WayveilVpnService::class.java).setAction(STOP)
            .putExtra("from_notification", true), PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        return NotificationCompat.Builder(this, "tunnel")
            .setSmallIcon(R.drawable.ic_vpn).setContentTitle(getString(R.string.app_name)).setContentText(getString(status))
            .setContentIntent(open).setOngoing(true).setOnlyAlertOnce(true)
            .addAction(0, getString(R.string.disconnect), stop).build()
    }

    private fun updateNotification(status: Int) {
        getSystemService(NotificationManager::class.java).notify(1, notification(status))
    }

    private fun runDiagnostics() {
        val store = (application as WayveilApplication).profiles
        val host = diagnosticHost ?: activeProfile?.server ?: store.profile.value?.server
            ?: (application as WayveilApplication).access.state.value.catalog?.selected(store.access.value?.node.orEmpty())?.profile?.server
        diagnostics.start(host)
    }

    private fun publishStatus(value: TunnelStatus, errorCode: String? = null) {
        val previous = state.value.phase
        val selection = pathSelector?.state
        val enriched = value.copy(
            path = selection?.path ?: value.path,
            fallback = selection?.fallback ?: value.fallback,
            endpointKind = activeEndpoint?.second,
            whitelistQuota = activeNode?.whitelist,
        ).withWhitelistError(selection?.error ?: value.whitelistError)
        timeline.transition(enriched.phase, errorCode)
        state.value = enriched
        if (previous == enriched.phase) return
        if (previous == TunnelPhase.RECONNECTING && enriched.phase == TunnelPhase.CONNECTED) accessWakeups.trySend(Unit)
        reconnectDiagnosticsJob?.cancel()
        reconnectDiagnosticsJob = if (enriched.phase == TunnelPhase.RECONNECTING) scope.launch {
            delay(20_000)
            lock.withLock {
                if (state.value.phase == TunnelPhase.RECONNECTING) runDiagnostics()
            }
        } else null
    }

    companion object {
        private const val STOP = "app.wayveil.STOP"
        private val coreStartLock = Any()
        private var coreStartSequence = 0L
        private var pendingCoreStarts = 0
        private val state = MutableStateFlow(TunnelStatus())
        private val timeline = TunnelTelemetry(SystemClock::elapsedRealtime) {
            Telemetry.event(it.name, it.severity, it.body, it.attributes)
        }
        val status = state.asStateFlow()
        private val metricsState = MutableStateFlow<MetricsSnapshot?>(null)
        val metrics = metricsState.asStateFlow()
        @Volatile private var service: WayveilVpnService? = null
        internal val isRunning get() = service != null
        fun liveCounters(): Pair<Long, Long>? {
            if (state.value.phase != TunnelPhase.CONNECTED) return null
            val engine = service?.core ?: return null
            return engine.proxyRxBytes() to engine.proxyTxBytes()
        }
        fun requestMetricsRefresh() { service?.wakeMetrics() }
        fun clearError() {
            if (service?.platform != null) return
            if (state.value.phase == TunnelPhase.ERROR) {
                timeline.transition(TunnelPhase.DISCONNECTED)
                state.value = TunnelStatus()
            }
        }
        private const val EXTRA_AUTOMATIC = "automatic"
        fun start(context: Context, automatic: Boolean = false) {
            ContextCompat.startForegroundService(context,
                Intent(context, WayveilVpnService::class.java).putExtra(EXTRA_AUTOMATIC, automatic))
        }
        fun stop(context: Context) { context.startService(Intent(context, WayveilVpnService::class.java).setAction(STOP)) }
    }
}

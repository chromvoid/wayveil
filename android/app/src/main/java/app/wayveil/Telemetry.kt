package app.wayveil

import android.app.ActivityManager
import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.os.Build
import android.os.Process
import android.util.AtomicFile
import java.io.File
import java.net.URL
import java.util.UUID
import java.util.concurrent.Executors
import java.util.concurrent.ScheduledFuture
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicReference
import javax.net.ssl.HttpsURLConnection
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.serialization.json.*

/** Local diagnostics only: callers must never include profiles, credentials or destinations. */
object Telemetry {
    private var workerThread: Thread? = null
    private val worker = Executors.newSingleThreadScheduledExecutor { task ->
        Thread(task, "wayveil-telemetry").also { workerThread = it }
    }
    private val networkWorker = Executors.newSingleThreadExecutor { Thread(it, "wayveil-telemetry-upload") }
    private val mutableEnabled = MutableStateFlow(true)
    private val enabledLock = Any()
    private var enabledOverride: Boolean? = null
    val enabled = mutableEnabled.asStateFlow()
    private val mutableReports = MutableStateFlow<Map<String, Boolean>>(emptyMap())
    val reports = mutableReports.asStateFlow()
    private val version = AppVersion(BuildConfig.VERSION_NAME, BuildConfig.VERSION_CODE)
    private var journal: TelemetryJournal? = null
    private var uploader: TelemetryUploader? = null
    private var settings: AtomicFile? = null
    private var installation = ""
    private var context: Context? = null
    private val tunnelNetwork = AtomicReference<(() -> Network?)?>(null)
    private var periodic: ScheduledFuture<*>? = null
    private var lastExitAt = 0L
    private var firstFrameReported = false

    internal fun start(context: Context, access: () -> DeviceAccess?) {
        enqueue {
            this.context = context.applicationContext
            val file = AtomicFile(File(context.noBackupFilesDir, "telemetry-settings.json"))
            settings = file
            val saved = try {
                Json.parseToJsonElement(String(file.readFully(), Charsets.UTF_8)).jsonObject
            } catch (_: Exception) { null }
            installation = saved?.get("installation")?.jsonPrimitive?.content ?: UUID.randomUUID().toString()
            lastExitAt = saved?.get("last_exit_at")?.jsonPrimitive?.long ?: 0L
            synchronized(enabledLock) {
                mutableEnabled.value = enabledOverride ?: saved?.get("enabled")?.jsonPrimitive?.boolean ?: true
            }
            saveSettings()
            val store = TelemetryJournal(File(context.noBackupFilesDir, "telemetry"))
            journal = store
            uploader = TelemetryUploader(store, resource(), access, AndroidTelemetryTransport(context), System::currentTimeMillis,
                send = { networkWorker.execute(it) }, dispatch = { enqueue(it) },
                schedule = { delay, task -> worker.schedule({ safely(task) }, delay, TimeUnit.MILLISECONDS); Unit },
                enabled = { mutableEnabled.value },
                failure = { attributes -> append("telemetry.upload", Severity.WARN, null, attributes) },
                accepted = { records ->
                    val codes = records.mapNotNull { it.reportCode }
                    if (codes.isNotEmpty()) mutableReports.value += codes.associateWith { true }
                })
            append("app.start", Severity.INFO, null, mapOf("cold" to true))
            if (Build.VERSION.SDK_INT >= 30) safely {
                val exits = context.getSystemService(ActivityManager::class.java)
                    .getHistoricalProcessExitReasons(null, 0, 0).map { exit ->
                        PreviousExit(exit.timestamp, exit.reason, exit.status, exit.importance,
                            exit.description, exit.pss, exit.rss) {
                            if (exit.reason != android.app.ApplicationExitInfo.REASON_CRASH_NATIVE || Build.VERSION.SDK_INT >= 31)
                                exit.traceInputStream else null
                        }
                    }
                TelemetryExitHistory.collect(exits, lastExitAt,
                    write = { append(it.name, it.severity, it.body, it.attributes, sync = true) },
                    checkpoint = { lastExitAt = it; saveSettings() })
            }
            // A report is explicit consent to retry, even after a process restart with the toggle off.
            uploader?.request(explicit = store.records().any { it.reportCode != null })
            worker.scheduleAtFixedRate({ safely { store.prune() } }, 1, 1, TimeUnit.HOURS)
        }
        Thread.setDefaultUncaughtExceptionHandler(TelemetryCrashHandler(Thread.getDefaultUncaughtExceptionHandler()) {
            eventSync(it.name, it.severity, it.body, it.attributes)
        })
    }

    internal fun firstFrame(startMs: Long) = enqueue {
        if (!firstFrameReported) {
            firstFrameReported = true
            append("app.first_frame", Severity.INFO, null, mapOf("start_ms" to startMs))
        }
    }

    fun event(name: String, severity: Severity = Severity.INFO, body: String? = null, attributes: Map<String, Any?> = emptyMap()) {
        safely {
            val time = System.currentTimeMillis()
            val snapshot = attributes.toMap()
            enqueue { append(name, severity, body, snapshot, time) }
        }
    }

    /** Flushes this record to disk before returning; reserved for a crash handler. */
    fun eventSync(name: String, severity: Severity = Severity.INFO, body: String? = null, attributes: Map<String, Any?> = emptyMap()) {
        safely {
            val time = System.currentTimeMillis()
            val snapshot = attributes.toMap()
            val write = { append(name, severity, body, snapshot, time, sync = true) }
            if (Thread.currentThread() === workerThread) write() else {
                val pending = worker.submit { safely(write) }
                var interrupted = false
                try {
                    while (true) {
                        try { pending.get(); break }
                        catch (_: InterruptedException) { interrupted = true }
                    }
                } finally { if (interrupted) Thread.currentThread().interrupt() }
            }
        }
    }

    fun describe(t: Throwable): Map<String, Any?> = TelemetryEncoding.describe(t)

    fun setEnabled(value: Boolean) {
        synchronized(enabledLock) { enabledOverride = value; mutableEnabled.value = value }
        enqueue {
            saveSettings()
            if (value) uploader?.request()
        }
    }

    /** The code is available immediately, independently of disk and network availability. */
    fun report(): String {
        val code = TelemetryEncoding.reportCode()
        enqueue {
            mutableReports.value += code to false
            append("app.report", Severity.INFO, null, mapOf("report.code" to code), sync = true)
            uploader?.request(explicit = true)
        }
        return code
    }

    internal fun upload() = enqueue { uploader?.request() }

    internal fun serviceStarted() = enqueue {
        if (periodic == null) periodic = worker.scheduleAtFixedRate(
            { safely { uploader?.request() } }, 15, 15, TimeUnit.MINUTES)
    }

    internal fun serviceStopped() = enqueue { periodic?.cancel(false); periodic = null }

    internal fun registerTunnelNetwork(source: () -> Network?) { tunnelNetwork.set(source) }

    internal fun unregisterTunnelNetwork(source: () -> Network?): Boolean = tunnelNetwork.compareAndSet(source, null)

    private fun append(name: String, severity: Severity, body: String?, attributes: Map<String, Any?>,
        time: Long = System.currentTimeMillis(), sync: Boolean = false) {
        journal?.append(TelemetryEncoding.record(name, severity, body, attributes,
            attributes["network.type"] as? String ?: networkType(), time, version = version), sync)
    }

    private fun networkType(): String {
        val connectivity = context?.getSystemService(ConnectivityManager::class.java) ?: return "none"
        return telemetryNetworkType(
            tunnel = tunnelNetwork.get()?.invoke()?.let(connectivity::getNetworkCapabilities),
            active = connectivity.activeNetwork?.let(connectivity::getNetworkCapabilities),
            physical = { underlyingNetwork(connectivity)?.let(connectivity::getNetworkCapabilities) },
            hasTransport = NetworkCapabilities::hasTransport,
        )
    }

    private fun resource(): Map<String, Any?> = linkedMapOf(
        "service.name" to "wayveil-android", "service.version" to BuildConfig.VERSION_NAME,
        "service.version.code" to BuildConfig.VERSION_CODE, "os.name" to "android",
        "os.version" to "${Build.VERSION.RELEASE} (${Build.VERSION.SDK_INT})",
        "device.manufacturer" to Build.MANUFACTURER, "device.model.identifier" to Build.MODEL,
        "wayveil.installation_id" to installation)

    private fun saveSettings() {
        val file = settings ?: return
        val output = file.startWrite()
        try {
            output.write(buildJsonObject {
                put("installation", installation); put("enabled", mutableEnabled.value); put("last_exit_at", lastExitAt)
            }.toString().toByteArray(Charsets.UTF_8))
            file.finishWrite(output)
        } catch (error: Throwable) { file.failWrite(output); throw error }
    }

    private fun enqueue(task: () -> Unit) { safely { worker.execute { safely(task) } } }
    private fun safely(task: () -> Unit) { try { task() } catch (_: Throwable) { /* Diagnostics must not break the app. */ } }
}

internal fun <C> telemetryNetworkType(tunnel: C?, active: C?, physical: () -> C?, hasTransport: (C, Int) -> Boolean): String {
    val caps = tunnel ?: active?.takeUnless { hasTransport(it, NetworkCapabilities.TRANSPORT_VPN) }
        ?: physical() ?: return "none"
    return when {
        hasTransport(caps, NetworkCapabilities.TRANSPORT_WIFI) -> "wifi"
        hasTransport(caps, NetworkCapabilities.TRANSPORT_CELLULAR) -> "cellular"
        hasTransport(caps, NetworkCapabilities.TRANSPORT_ETHERNET) -> "ethernet"
        else -> "other"
    }
}

private fun underlyingNetwork(connectivity: ConnectivityManager): Network? = connectivity.allNetworks.firstOrNull {
    connectivity.getNetworkCapabilities(it)?.let { caps ->
        caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET) && caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
    } == true
}

internal fun accessNetworks(connectivity: ConnectivityManager): Map<AccessNetwork, Network> {
    val status = WayveilVpnService.status.value
    val active = connectivity.activeNetwork
    val defaultNetwork = active?.let(connectivity::getNetworkCapabilities)?.let { caps ->
        when {
            !caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN) -> DefaultNetwork.NOT_VPN
            Build.VERSION.SDK_INT >= 30 -> if (caps.ownerUid == Process.myUid()) DefaultNetwork.OUR_VPN else DefaultNetwork.OTHER_VPN
            else -> DefaultNetwork.UNKNOWN_VPN
        }
    } ?: DefaultNetwork.NOT_VPN
    val physical = physicalNetwork(connectivity)
    return buildMap {
        for (route in accessNetworkOrder(status, defaultNetwork, physical != null)) {
            val network = when (route) {
                AccessNetwork.OUR_VPN -> connectivity.allNetworks.firstOrNull {
                    connectivity.getNetworkCapabilities(it)?.let { caps ->
                        caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN) && caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET) &&
                            (Build.VERSION.SDK_INT < 30 || caps.ownerUid == Process.myUid())
                    } == true
                }
                AccessNetwork.OTHER_VPN -> active
                AccessNetwork.PHYSICAL -> physical
            }
            if (network != null) put(route, network)
        }
    }
}

internal class AndroidTelemetryTransport(private val context: Context) : TelemetryTransport {
    override fun send(body: ByteArray, token: String?): TelemetryResponse {
        val connectivity = context.getSystemService(ConnectivityManager::class.java)
        val networks = accessNetworks(connectivity)
        return tryAccessNetworks(networks.keys.toList()) { route, responded ->
            send(networks.getValue(route), body, token, responded)
        }
    }

    private fun send(network: Network, body: ByteArray, token: String?, responded: (Int) -> Unit): TelemetryResponse {
        val connection = network.openConnection(URL(Invitation.ORIGIN + "/v1/telemetry/logs")) as HttpsURLConnection
        try {
            connection.connectTimeout = 10_000; connection.readTimeout = 10_000
            connection.instanceFollowRedirects = false; connection.useCaches = false
            connection.requestMethod = "POST"; connection.doOutput = true
            connection.setRequestProperty("Content-Type", "application/json")
            if (token != null) connection.setRequestProperty("Authorization", "Bearer $token")
            connection.setFixedLengthStreamingMode(body.size)
            connection.outputStream.use { it.write(body) }
            val status = connection.responseCode
            responded(status)
            return TelemetryResponse(status, connection.getHeaderField("Retry-After")?.toLongOrNull()?.coerceAtLeast(0))
        } finally { connection.disconnect() }
    }
}

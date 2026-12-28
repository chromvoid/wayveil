package app.wayveil

import android.content.Context
import android.net.ConnectivityManager
import android.net.DnsResolver
import android.net.InetAddresses
import android.net.Network
import android.net.NetworkCapabilities
import android.os.CancellationSignal
import android.os.SystemClock
import java.io.IOException
import java.net.ConnectException
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.Socket
import java.net.SocketTimeoutException
import java.net.URL
import java.net.UnknownHostException
import javax.net.ssl.HttpsURLConnection
import javax.net.ssl.SSLException
import kotlin.coroutines.resume
import kotlin.coroutines.resumeWithException
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.TimeoutCancellationException
import kotlinx.coroutines.asExecutor
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitAll
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.launch
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withTimeout
import kotlinx.serialization.json.*

/** Every diagnostic connection is explicitly bound to a physical network. */
internal fun physicalNetwork(connectivity: ConnectivityManager): Network? = connectivity.allNetworks.firstOrNull {
    connectivity.getNetworkCapabilities(it)?.let { caps ->
        acceptsPhysicalNetwork(caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET),
            caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN), caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN))
    } == true
}

internal fun acceptsPhysicalNetwork(internet: Boolean, notVpn: Boolean, vpn: Boolean) = internet && notVpn && !vpn

internal fun networkType(caps: NetworkCapabilities?): String = when {
    caps == null -> "none"
    caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> "wifi"
    caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> "cellular"
    caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) -> "ethernet"
    else -> "other"
}

internal class NetworkChangeTelemetry(
    private val now: () -> Long,
    private val write: (HealthEvent) -> Unit,
) {
    private val recent = mutableMapOf<Pair<Long, Map<String, Any?>>, Long>()
    private val lastRecorded = mutableMapOf<Long, Map<String, Any?>>()

    @Synchronized fun changed(network: Long, type: String, validated: Boolean, metered: Boolean, carrier: String, event: String) {
        val attributes = mapOf("network.type" to type, "validated" to validated, "metered" to metered,
            "network.carrier.mcc_mnc" to carrier, "event" to event)
        val state = attributes - "event" + ("lost" to (event == "lost"))
        if (lastRecorded[network] == state) return
        val time = now()
        recent.entries.removeAll { time - it.value >= 1_000 }
        if (recent.putIfAbsent(network to state, time) == null) {
            lastRecorded[network] = state
            write(HealthEvent("network.change", attributes = attributes))
        }
    }
}

internal interface ProbeTransport {
    suspend fun http(url: String): Int
    suspend fun tcp(host: String, port: Int)
    suspend fun dns(host: String)
}

internal data class WhitelistTarget(
    val id: String, val host: String, val port: Int, val node: Boolean = false, val russian: Boolean = false,
)

internal data class WhitelistTargetResult(val target: WhitelistTarget, val reachable: Boolean, val durationMs: Long)

internal data class WhitelistProbeResult(val targets: List<WhitelistTargetResult>) {
    val detected get() = targets.none { !it.target.russian && it.reachable } && targets.any { it.target.russian && it.reachable }
    val nodeReachable get() = targets.any { it.target.node && it.reachable }
    val directReachable get() = nodeReachable ||
        (targets.none { it.target.node } && targets.any { !it.target.russian && it.reachable })
    val noNetwork get() = targets.none { it.reachable }
}

internal interface WhitelistProbe {
    suspend fun check(foreignOnly: Boolean): WhitelistProbeResult
}

internal fun whitelistTargets(nodes: List<CatalogNode>): List<WhitelistTarget> = buildList {
    nodes.filter { it.ready }.forEach { node ->
        val tcp = node.endpoints.map { it.jsonObject }.filter {
            it["kind"]?.jsonPrimitive?.content in setOf("vless_reality", "vless_xhttp")
        }
        tcp.forEach { endpoint ->
            val firstHop = endpoint["entry_socks5"]?.jsonObject ?: endpoint
            add(WhitelistTarget("node.${node.id}.${endpoint.getValue("id").jsonPrimitive.content}",
                firstHop.getValue("server").jsonPrimitive.content, firstHop.getValue("server_port").jsonPrimitive.int, node = true))
        }
    }
    add(WhitelistTarget("cloudflare", "1.1.1.1", 443))
    add(WhitelistTarget("ya", "ya.ru", 443, russian = true))
    add(WhitelistTarget("vk", "vk.com", 443, russian = true))
    add(WhitelistTarget("gosuslugi", "gosuslugi.ru", 443, russian = true))
}.distinctBy { it.host to it.port }

internal class WhitelistTcpProbes(
    private val targets: List<WhitelistTarget>,
    private val transport: ProbeTransport,
    private val now: () -> Long,
) : WhitelistProbe {
    override suspend fun check(foreignOnly: Boolean): WhitelistProbeResult = coroutineScope {
        WhitelistProbeResult(targets.filter { !foreignOnly || !it.russian }.map { target ->
            async {
                val started = now()
                val reachable = try {
                    withTimeout(3_000) { transport.tcp(target.host, target.port) }
                    true
                } catch (_: TimeoutCancellationException) { false }
                catch (error: CancellationException) { throw error }
                catch (_: Exception) { false }
                WhitelistTargetResult(target, reachable, now() - started)
            }
        }.awaitAll())
    }
}

internal class AndroidWhitelistProbe(
    network: Network?, targets: List<WhitelistTarget>, protect: (Socket) -> Boolean,
) : WhitelistProbe by WhitelistTcpProbes(targets, AndroidProbeTransport(network, protect, 3_000), SystemClock::elapsedRealtime)

internal fun whitelistStateEvent(
    result: WhitelistProbeResult, networkKey: String, carrier: String, reason: String,
): HealthEvent = HealthEvent("whitelist.state", attributes = buildMap {
    put("detected", result.detected)
    put("network.key", networkKey)
    put("network.carrier.mcc_mnc", carrier)
    put("reason", reason)
    result.targets.forEach {
        put("probe.${it.target.id}.reachable", it.reachable)
        put("probe.${it.target.id}.duration_ms", it.durationMs)
    }
})

/** The selector took the CDN path because every direct endpoint failed although no whitelist was detected. */
internal fun pathFallbackEvent(networkKey: String, carrier: String, remembered: Boolean, errorCode: String?): HealthEvent =
    HealthEvent("path.fallback", if (errorCode == null) Severity.INFO else Severity.WARN, attributes = buildMap {
        put("reason", "direct_failed")
        put("remembered", remembered)
        put("result", if (errorCode == null) "connected" else "failed")
        errorCode?.let { put("error.code", it) }
        put("network.key", networkKey)
        put("network.carrier.mcc_mnc", carrier)
    })

internal class DiagnosticProbes(private val now: () -> Long, private val write: (HealthEvent) -> Unit) {
    private var lastStarted: Long? = null

    @Synchronized private fun begin(): Boolean {
        val time = now()
        if (lastStarted?.let { time - it < 300_000 } == true) return false
        lastStarted = time
        return true
    }

    suspend fun run(transport: ProbeTransport, nodeHost: String?) {
        if (!begin()) return
        coroutineScope {
            listOf(
                async { probe("controller") { transport.http("https://link.chromvoid.com/healthz") } },
                async { probe("cloudflare") { transport.http("https://1.1.1.1/cdn-cgi/trace") } },
                async { probe("ya") { transport.http("https://ya.ru/") } },
                async { probe("node_tcp") {
                    transport.tcp(nodeHost?.takeIf { it.isNotBlank() } ?: throw UnknownHostException(), 443); null
                } },
                async { probe("dns") {
                    transport.dns(nodeHost?.takeIf { it.isNotBlank() } ?: throw UnknownHostException()); null
                } },
            ).awaitAll()
        }
    }

    private suspend fun probe(target: String, request: suspend () -> Int?) {
        val started = now()
        var status: Int? = null
        val result = try {
            status = withTimeout(5_000) { request() }
            "ok"
        } catch (_: TimeoutCancellationException) { "timeout" }
        catch (error: CancellationException) { throw error }
        catch (error: Exception) {
            when (error) {
                is SocketTimeoutException -> "timeout"
                is SSLException -> "tls_error"
                is UnknownHostException -> "dns_error"
                is ConnectException -> if (error.message?.contains("refused", ignoreCase = true) == true) "refused" else "error"
                else -> "error"
            }
        }
        write(HealthEvent("probe.result", if (result in setOf("ok", "refused")) Severity.INFO else Severity.WARN,
            attributes = buildMap {
                put("probe.target", target); put("probe.result", result); put("duration_ms", now() - started)
                status?.let { put("http.status", it) }
            }))
    }
}

internal class TunnelProbes(private val scope: CoroutineScope, private val run: suspend (String?) -> Unit) {
    private var job: Job? = null

    constructor(context: Context, scope: CoroutineScope) : this(scope, { nodeHost ->
        val connectivity = context.getSystemService(ConnectivityManager::class.java)
        diagnostics.run(AndroidProbeTransport(physicalNetwork(connectivity)), nodeHost)
    })

    fun start(nodeHost: String?) {
        if (job?.isActive == true) return
        job = scope.launch { run(nodeHost) }
    }

    suspend fun join() { job?.join() }

    private companion object {
        // Keep the limit across service restarts within this process.
        val diagnostics = DiagnosticProbes(SystemClock::elapsedRealtime) {
            Telemetry.event(it.name, it.severity, it.body, it.attributes)
        }
    }
}

private class AndroidProbeTransport(
    private val network: Network?,
    private val protect: ((Socket) -> Boolean)? = null,
    private val tcpTimeout: Int = 5_000,
) : ProbeTransport {
    override suspend fun http(url: String): Int {
        val selected = network ?: throw IOException("No underlying network")
        val connection = selected.openConnection(URL(url)) as HttpsURLConnection
        connection.connectTimeout = 5_000; connection.readTimeout = 5_000
        connection.instanceFollowRedirects = false; connection.useCaches = false; connection.requestMethod = "GET"
        return suspendCancellableCoroutine { continuation ->
            continuation.invokeOnCancellation { connection.disconnect() }
            Dispatchers.IO.asExecutor().execute {
                try {
                    if (continuation.isActive) continuation.resume(connection.responseCode)
                } catch (error: Exception) { continuation.resumeWithException(error) }
                finally { connection.disconnect() }
            }
        }
    }

    override suspend fun tcp(host: String, port: Int) {
        val selected = network ?: throw IOException("No underlying network")
        val address = resolve(selected, host).first()
        val socket = selected.socketFactory.createSocket()
        suspendCancellableCoroutine { continuation ->
            continuation.invokeOnCancellation { socket.close() }
            Dispatchers.IO.asExecutor().execute {
                try {
                    if (continuation.isActive) {
                        if (protect != null) {
                            if (!protect.invoke(socket)) throw IOException("Could not protect the probe socket")
                            selected.bindSocket(socket)
                        }
                        socket.connect(InetSocketAddress(address, port), tcpTimeout)
                        continuation.resume(Unit)
                    }
                } catch (error: Exception) { continuation.resumeWithException(error) }
                finally { socket.close() }
            }
        }
    }

    override suspend fun dns(host: String) { resolve(network ?: throw IOException("No underlying network"), host) }

    private suspend fun resolve(selected: Network, host: String): List<InetAddress> {
        if (InetAddresses.isNumericAddress(host)) return listOf(InetAddresses.parseNumericAddress(host))
        return suspendCancellableCoroutine { continuation ->
            val cancellation = CancellationSignal()
            continuation.invokeOnCancellation { cancellation.cancel() }
            DnsResolver.getInstance().query(selected, host, DnsResolver.FLAG_EMPTY, Dispatchers.IO.asExecutor(), cancellation,
                object : DnsResolver.Callback<List<InetAddress>> {
                    override fun onAnswer(answer: List<InetAddress>, rcode: Int) {
                        if (answer.isEmpty()) continuation.resumeWithException(UnknownHostException())
                        else continuation.resume(answer)
                    }
                    override fun onError(error: DnsResolver.DnsException) {
                        continuation.resumeWithException(UnknownHostException())
                    }
                })
        }
    }
}

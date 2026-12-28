package app.wayveil

import android.content.pm.PackageManager
import android.net.ConnectivityManager
import android.net.IpPrefix
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.net.VpnService
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.ParcelFileDescriptor
import android.os.SystemClock
import android.telephony.SubscriptionManager
import android.telephony.TelephonyManager
import java.net.Inet4Address
import com.chromvoid.core.mobile.Platform
import java.net.Inet6Address
import java.net.InetAddress
import java.security.MessageDigest
import java.util.concurrent.ConcurrentHashMap

internal fun endpointNetworkKey(type: String, operator: String): String = when (type) {
    "cellular" -> "cellular:$operator"
    "wifi", "ethernet" -> type
    else -> "other"
}

internal fun formatPhysicalDnsServers(servers: List<InetAddress>): String =
    servers.mapNotNull { it.hostAddress?.substringBefore('%') }.joinToString(",")

class TunnelPlatform(
    private val service: VpnService,
    private val networkRecovered: () -> Unit,
    private val networkChanged: () -> Unit,
) : Platform {
    private val connectivity = service.getSystemService(ConnectivityManager::class.java)
    @Volatile private var network: Network? = null
    @Volatile private var descriptor: ParcelFileDescriptor? = null
    var applications: Set<String> = emptySet()
        private set
    // The network last passed to setUnderlyingNetworks; capability changes of the same network
    // reach the VPN without another call.
    @Volatile private var underlying: Network? = null
    private var registered = false
    @Volatile private var lastNetwork = ""
    private val networkCapabilities = ConcurrentHashMap<Network, NetworkCapabilities>()
    private val networkTelemetry = NetworkChangeTelemetry(SystemClock::elapsedRealtime) {
        Telemetry.event(it.name, it.severity, it.body, it.attributes)
    }

    private val callback = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(value: Network) {
            recordNetwork(value, "available")
            network = value; updateNetwork()
        }
        override fun onLinkPropertiesChanged(value: Network, properties: LinkProperties) {
            if (network == value) updateNetwork()
        }
        override fun onCapabilitiesChanged(value: Network, capabilities: NetworkCapabilities) {
            val wasValidated = networkCapabilities[value]?.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED)
            recordNetwork(value, "capabilities", capabilities)
            if (network == value) {
                updateNetwork()
                if (wasValidated == false && capabilities.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED)) {
                    networkRecovered()
                }
            }
        }
        override fun onLost(value: Network) {
            recordNetwork(value, "lost", networkCapabilities.remove(value))
            if (network == value) { network = null; updateNetwork() }
        }
    }

    private fun recordNetwork(value: Network, event: String, capabilities: NetworkCapabilities? = null) {
        try {
            val caps = capabilities ?: if (event == "lost") null else connectivity.getNetworkCapabilities(value)
            if (caps?.hasTransport(NetworkCapabilities.TRANSPORT_VPN) == true) return
            if (event != "lost" && caps != null) networkCapabilities[value] = caps
            val carrier = try { service.getSystemService(TelephonyManager::class.java)?.networkOperator.orEmpty() }
                catch (_: SecurityException) { "" }
            networkTelemetry.changed(value.networkHandle, networkType(caps), caps?.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED) == true,
                caps?.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED) != true, carrier, event)
        } catch (_: RuntimeException) { /* Observation must not interrupt network handling. */ }
    }

    fun start() {
        network = connectivity.allNetworks.firstOrNull {
            connectivity.getNetworkCapabilities(it)?.let { caps ->
                caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET) &&
                    caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
            } == true
        }
        updateNetwork(notify = false)
        val request = NetworkRequest.Builder().addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
            .addCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN).build()
        val handler = Handler(Looper.getMainLooper())
        if (Build.VERSION.SDK_INT >= 31) connectivity.registerBestMatchingNetworkCallback(request, callback, handler)
        else connectivity.requestNetwork(request, callback, handler)
        registered = true
    }

    @Synchronized fun openTun(selectedApplications: Set<String>) {
        check(VpnService.prepare(service) == null) { "VPN permission is required" }
        val builder = service.Builder().setSession(service.getString(R.string.app_name)).setMtu(1400).setMetered(false)
            .addAddress("172.19.0.1", 30).addAddress("fdfe:dcba:9876::1", 126)
            .addDnsServer("172.19.0.2")
            .addRoute("0.0.0.0", 0).addRoute("::", 0)
        val installed = (selectedApplications - VpnApps.NEVER_ALLOWED - service.packageName).filterTo(mutableSetOf()) {
            try { builder.addAllowedApplication(it); true }
            catch (_: PackageManager.NameNotFoundException) { false }
        }
        // Never establish with only our own package or an empty allowlist.
        VpnApps.allowedPackages(selectedApplications, installed, service.packageName)
        // HTTPS connection checks use the VPN; the core's server sockets are already protected.
        builder.addAllowedApplication(service.packageName)
        // Android Auto stays outside the allowlist; local routes also bypass the tunnel
        // so wireless head units remain reachable.
        if (Build.VERSION.SDK_INT >= 33) LOCAL_NETWORKS.forEach { (address, length) ->
            builder.excludeRoute(IpPrefix(InetAddress.getByName(address), length))
        }
        val current = network
        builder.setUnderlyingNetworks(current?.let { arrayOf(it) } ?: emptyArray())
        val previous = descriptor
        descriptor = builder.establish() ?: error("VPN permission was revoked")
        applications = selectedApplications
        previous?.close()
        underlying = current
        // The network may have changed while the interface was being established.
        syncUnderlying()
    }

    fun duplicateTun(): Int = ParcelFileDescriptor.dup(checkNotNull(descriptor).fileDescriptor).detachFd()

    fun networkKey(): String {
        val current = network ?: return "other"
        val type = networkType(connectivity.getNetworkCapabilities(current))
        if (type == "cellular") {
            return endpointNetworkKey(type, carrierMccMnc()) + ":" + SubscriptionManager.getDefaultDataSubscriptionId()
        }
        val link = connectivity.getLinkProperties(current) ?: return "$type:${current.networkHandle}"
        // Avoid SSID/location permissions and keep raw LAN addresses out of preferences.
        val gateways = link.routes.filter { it.isDefaultRoute }.mapNotNull { it.gateway?.hostAddress }.sorted()
        val local = link.linkAddresses.firstOrNull { it.address is Inet4Address }?.address?.hostAddress
        val fingerprint = MessageDigest.getInstance("SHA-256").digest("$gateways/$local".toByteArray())
        return "$type:" + android.util.Base64.encodeToString(fingerprint, android.util.Base64.NO_WRAP)
    }

    fun physicalNetwork(): Network? = network

    fun hasIPv6Route(): Boolean = network?.let(connectivity::getLinkProperties)?.routes.orEmpty().any {
        it.isDefaultRoute && it.destination.address is Inet6Address
    }

    override fun physicalDNSServers(): String = try {
        formatPhysicalDnsServers(network?.let(connectivity::getLinkProperties)?.dnsServers.orEmpty())
    } catch (_: Exception) { "" }

    fun carrierMccMnc(): String =
        try { service.getSystemService(TelephonyManager::class.java)?.networkOperator.orEmpty() }
        catch (_: SecurityException) { "" }

    override fun protectSocket(fd: Long) {
        require(fd in 0..Int.MAX_VALUE) { "Invalid transport socket" }
        val current = network ?: error("The physical network is unavailable")
        check(service.protect(fd.toInt())) { "Could not protect the transport socket" }
        ParcelFileDescriptor.fromFd(fd.toInt()).use { current.bindSocket(it.fileDescriptor) }
    }

    private fun updateNetwork(notify: Boolean = true) {
        val current = network
        val properties = current?.let(connectivity::getLinkProperties)
        val signature = "${current?.networkHandle}/${properties?.interfaceName}/${networkKey()}"
        syncUnderlying()
        if (signature != lastNetwork) {
            lastNetwork = signature
            if (notify) networkChanged()
        }
    }

    // Signal strength changes the capabilities every few seconds; repeating the call for the same
    // network makes Android re-announce the VPN network to every listening app each time.
    @Synchronized private fun syncUnderlying() {
        val current = network
        if (descriptor == null || current == underlying) return
        service.setUnderlyingNetworks(current?.let { arrayOf(it) } ?: emptyArray())
        underlying = current
    }

    fun close() {
        if (registered) { connectivity.unregisterNetworkCallback(callback); registered = false }
        descriptor?.close()
        descriptor = null
        underlying = null
        network = null
        networkCapabilities.clear()
    }

    private companion object {
        // The tunnel's own 172.19.0.0/30 and fdfe:dcba:9876::/126 are more specific and stay routed.
        val LOCAL_NETWORKS = listOf(
            "10.0.0.0" to 8, "172.16.0.0" to 12, "192.168.0.0" to 16, "169.254.0.0" to 16,
            "fc00::" to 7, "fe80::" to 10,
        )
    }
}

package app.wayveil

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.os.Build
import java.net.URI
import java.net.URL
import java.net.SocketException
import java.net.SocketTimeoutException
import java.io.ByteArrayOutputStream
import java.io.IOException
import java.security.MessageDigest
import java.security.SecureRandom
import java.util.Base64
import javax.net.ssl.HttpsURLConnection
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.async
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.serialization.json.*

object Invitation {
    const val ORIGIN = "https://link.chromvoid.com"

    fun parse(text: String): String {
        try {
            require(text.length <= 2048)
            val uri = URI(text.trim())
            val https = uri.scheme == "https" && uri.rawAuthority == "link.chromvoid.com" && uri.path in listOf("", "/")
            val app = uri.scheme == "wayveil" && uri.rawAuthority == "invite" && uri.path.isEmpty()
            require((https || app) && uri.rawQuery == null)
            val token = uri.rawFragment.orEmpty()
            require(token.matches(Regex("[A-Za-z0-9_-]{43}")) && Base64.getUrlDecoder().decode(token).size == 32)
            return token
        } catch (_: Exception) { throw AccessFailure("invalid_invitation") }
    }

    fun isLink(text: String) = text.trim().let { it.startsWith("https://") || it.startsWith("wayveil://invite") }

    internal fun digest(token: String): String = Base64.getUrlEncoder().withoutPadding()
        .encodeToString(MessageDigest.getInstance("SHA-256").digest(token.toByteArray(Charsets.UTF_8)))
}

class AccessFailure(val code: String) : Exception(code) {
    val terminal get() = code in setOf("unauthorized", "access_expired", "access_revoked", "access_inactive")
    val networkError get() = code == "network_error" || code == "other_vpn_active"
    val messageResource get() = when (code) {
        "invalid_invitation" -> R.string.invalid_invitation
        "device_limit_reached" -> R.string.device_limit_reached
        "installation_conflict", "credential_conflict" -> R.string.activation_conflict
        "access_expired", "access_inactive" -> R.string.access_expired
        "access_revoked", "unauthorized" -> R.string.access_revoked
        "activating" -> R.string.access_activating
        "server_not_ready" -> R.string.server_not_ready
        "node_unavailable" -> R.string.node_unavailable
        "already_activated" -> R.string.already_activated
        "try_again_later" -> R.string.access_rate_limited
        "other_vpn_active" -> R.string.other_vpn_active
        else -> R.string.access_network_error
    }
}

/** Machine codes only: exception messages can contain credentials or personal endpoints. */
internal fun Throwable.telemetryErrorCode(): String = if (this is AccessFailure) code else when (message) {
    // gomobile exposes Go errors as one Java exception type. Only recognize fixed core messages.
    "Invalid VPN configuration." -> "core_invalid_configuration"
    "The server certificate is invalid." -> "core_invalid_certificate"
    "Could not authenticate the VPN transport. Check the profile and network." -> "core_authentication_failed"
    "No VPN endpoint passed the data transfer check." -> "core_no_endpoint"
    "Could not open the VPN packet adapter." -> "core_packet_adapter_failed"
    "Could not resolve the VPN server." -> "core_dns_failed"
    "The VPN transport connection failed." -> "core_transport_failed"
    "The VPN server does not allow UDP." -> "core_udp_unavailable"
    "The VPN connection check failed." -> "core_check_failed"
    "The VPN engine is closed." -> "core_closed"
    "The VPN transport is not connected." -> "core_not_connected"
    "The VPN latency check failed." -> "core_ping_failed"
    "Could not reconnect the VPN transport." -> "core_reconnect_failed"
    else -> javaClass.name
}

internal fun accessFailure(error: Throwable, context: String) {
    Telemetry.event("access.failure", Severity.WARN, attributes =
        mapOf("error.code" to error.telemetryErrorCode(), "ui.context" to context) +
            Telemetry.describe(error).filterKeys { it != "error.message" })
}

internal fun traceAccessRequest(
    method: String,
    path: String,
    network: () -> String,
    now: () -> Long = { System.nanoTime() / 1_000_000 },
    write: (HealthEvent) -> Unit = { Telemetry.event(it.name, it.severity, it.body, it.attributes) },
    request: ((Int?) -> Unit) -> String,
): String {
    val started = now()
    var status: Int? = null
    var failure: Exception? = null
    try {
        return request { status = it }
    } catch (error: Exception) {
        failure = error
        throw error
    } finally {
        val attributes = linkedMapOf<String, Any?>(
            "http.method" to method, "http.route" to path.substringBefore('?').substringBefore('#'),
            "duration_ms" to now() - started, "network.type" to network(),
        )
        status?.let { attributes["http.status"] = it }
        failure?.let {
            attributes["error.code"] = it.telemetryErrorCode()
            attributes.putAll(Telemetry.describe(it).filterKeys { key -> key != "error.message" })
            attributes.putAll(networkErrorAttributes(it))
        }
        write(HealthEvent("access.request", if (failure != null || (status ?: 200) !in 200..299) Severity.WARN else Severity.INFO,
            attributes = attributes))
    }
}

internal enum class AccessNetwork { OUR_VPN, OTHER_VPN, PHYSICAL }
internal enum class DefaultNetwork { NOT_VPN, OUR_VPN, OTHER_VPN, UNKNOWN_VPN }

internal fun accessNetworkOrder(
    status: TunnelStatus, defaultNetwork: DefaultNetwork, hasPhysical: Boolean,
): List<AccessNetwork> = buildList {
    val phase = status.phase
    if (status.path == TunnelPath.WHITELIST && status.whitelistError == null && phase != TunnelPhase.ERROR) {
        add(AccessNetwork.OUR_VPN)
        return@buildList
    }
    when (phase) {
        TunnelPhase.CONNECTED -> add(AccessNetwork.OUR_VPN)
        TunnelPhase.DISCONNECTED -> if (defaultNetwork == DefaultNetwork.OTHER_VPN || defaultNetwork == DefaultNetwork.UNKNOWN_VPN)
            add(AccessNetwork.OTHER_VPN)
        TunnelPhase.ERROR -> if (defaultNetwork == DefaultNetwork.OTHER_VPN) add(AccessNetwork.OTHER_VPN)
        TunnelPhase.CONNECTING, TunnelPhase.RECONNECTING, TunnelPhase.STOPPING -> Unit
    }
    if (hasPhysical) add(AccessNetwork.PHYSICAL)
}

internal fun <T> tryAccessNetworks(
    networks: List<AccessNetwork>,
    request: (AccessNetwork, (Int) -> Unit) -> T,
): T {
    var failure: IOException? = null
    for (network in networks) {
        var responded = false
        try { return request(network) { responded = true } }
        catch (error: IOException) {
            if (responded) throw error
            failure = error
        }
    }
    throw failure ?: IOException("No access network")
}

// Persisted before enrollment so retries after a lost response use the same device slot.
class DeviceAccess(
    val installation: String, val token: String, val invitation: String = "", val device: String = "", val node: String = "",
    val invitationDigest: String = "", val russiaPin: Boolean = false,
) {
    fun toJson() = buildJsonObject {
        put("installation", installation); put("token", token); put("invitation", invitation); put("device", device); put("node", node)
        put("invitation_digest", invitationDigest)
        if (russiaPin) put("russia_pin", true)
    }.toString()

    fun enrolled(id: String) = DeviceAccess(installation, token, device = id, node = node, invitationDigest = Invitation.digest(invitation))
    fun select(id: String, russia: Boolean = false) = DeviceAccess(installation, token, invitation, device, id, invitationDigest, russia)

    companion object {
        private fun secret() = Base64.getUrlEncoder().withoutPadding().encodeToString(ByteArray(32).also { SecureRandom().nextBytes(it) })
        fun pending(invitation: String) = DeviceAccess(secret(), secret(), invitation)
        fun parse(text: String): DeviceAccess {
            val json = Json.parseToJsonElement(text).jsonObject
            fun field(name: String) = json.getValue(name).jsonPrimitive.content
            return DeviceAccess(field("installation"), field("token"), field("invitation"), field("device"), field("node"),
                json["invitation_digest"]?.jsonPrimitive?.content.orEmpty(), json["russia_pin"]?.jsonPrimitive?.boolean ?: false)
        }
    }
}

data class WhitelistQuota(val quotaBytes: Long, val usedBytes: Long, val periodEnd: String, val exhausted: Boolean)

class CatalogNode(
    val id: String, val name: String, val profile: ConnectionProfile?, val expiresAt: Long,
    val location: String = "", val portMbps: Int = 0, val endpoints: JsonArray = JsonArray(emptyList()),
    val whitelist: WhitelistQuota? = null, val manualOnly: Boolean = false, val russiaExit: Boolean = false,
) {
    val ready get() = profile != null
}

class NodeCatalog(
    val label: String, val expiresAt: Long, val nodes: List<CatalogNode>, val device: String,
    val whitelist: WhitelistQuota? = null,
) {
    private val automaticNodes = nodes.filter { it.ready && !it.manualOnly }.sortedWith(compareBy<CatalogNode> {
        when (it.id.substringBefore('-')) {
            "nl" -> 0
            "us" -> 1
            else -> 2
        }
    }.thenBy { it.id })

    fun selected(id: String, russiaPin: Boolean = false) = if (russiaPin) {
        nodes.find { it.id == id && it.russiaExit }
    } else nodes.find { it.id == id } ?: automaticNodes.firstOrNull()

    internal fun connectionNodes(id: String, validAfter: Long, keepNode: String? = null, russiaPin: Boolean = false): List<CatalogNode> {
        val candidates = if (id.isEmpty()) automaticNodes else listOfNotNull(selected(id, russiaPin)?.takeIf { it.ready })
        return candidates.filter { it.expiresAt > validAfter }.sortedBy { it.id != keepNode }
    }

    companion object {
        fun parse(json: JsonObject): NodeCatalog {
            val grant = json.getValue("grant").jsonObject
            val whitelist = grant["whitelist"]?.jsonObject?.let {
                WhitelistQuota(it.getValue("quota_bytes").jsonPrimitive.long, it.getValue("used_bytes").jsonPrimitive.long,
                    it.getValue("period_end").jsonPrimitive.content, it.getValue("exhausted").jsonPrimitive.boolean)
            }
            val nodes = json.getValue("nodes").jsonArray.map { item ->
                val node = item.jsonObject
                fun field(key: String) = node[key]?.jsonPrimitive?.content.orEmpty()
                val ready = node.getValue("ready").jsonPrimitive.boolean
                val profile = if (ready) ConnectionProfile.parse(buildJsonObject {
                    put("name", field("name")); put("server", field("server")); put("server_port", node.getValue("server_port"))
                    put("password", field("ticket")); put("obfs_password", field("obfs_password"))
                    put("server_name", field("server_name")); put("certificate", field("certificate"))
                }.toString()) else null
                val expiry = if (ready) {
                    val claims = String(Base64.getUrlDecoder().decode(field("ticket").split('.')[1]), Charsets.UTF_8)
                    Json.parseToJsonElement(claims).jsonObject.getValue("exp").jsonPrimitive.long
                } else 0
                CatalogNode(field("id"), field("name"), profile, expiry,
                    field("location"), node["port_mbps"]?.jsonPrimitive?.int ?: 0,
                    if (ready) node["endpoints"]?.jsonArray ?: JsonArray(emptyList()) else JsonArray(emptyList()), whitelist,
                    node["manual_only"]?.jsonPrimitive?.boolean ?: false, node["russia_exit"]?.jsonPrimitive?.boolean ?: false)
            }
            require(nodes.map { it.id }.distinct().size == nodes.size)
            return NodeCatalog(grant.getValue("label").jsonPrimitive.content, grant.getValue("expires_at").jsonPrimitive.long,
                nodes, json.getValue("device_id").jsonPrimitive.content, whitelist)
        }
    }
}

data class AccessState(val catalog: NodeCatalog? = null, val loading: Boolean = false, val error: String? = null)

internal fun cachedConnection(
    access: DeviceAccess?, catalog: NodeCatalog?, failure: AccessFailure, now: Long, keepNode: String? = null,
): CatalogNode? {
    if ((!failure.networkError && failure.code !in setOf("try_again_later", "catalog_timeout")) || access == null || catalog == null) return null
    if (access.device.isEmpty() || catalog.device != access.device || (catalog.expiresAt != 0L && catalog.expiresAt <= now)) return null
    if (access.russiaPin) return catalog.connectionNodes(access.node, now + 60, russiaPin = true).firstOrNull()
    val id = access.node.takeIf { catalog.selected(it)?.ready == true }.orEmpty()
    return catalog.connectionNodes(id, now + 60, keepNode).firstOrNull()
}

internal fun cachedWhitelistConnection(access: DeviceAccess?, catalog: NodeCatalog?, now: Long): CatalogNode? =
    cachedConnection(access, catalog, AccessFailure("network_error"), now)?.takeIf { node ->
        node.whitelist?.exhausted != true && node.endpoints.any { it.jsonObject["kind"]?.jsonPrimitive?.content == "vless_xhttp_cdn" }
    }

internal fun shouldRenewTicket(ticketExpiresAt: Long, expiresAt: Long, now: Long) =
    ticketExpiresAt - now <= 300 && expiresAt > ticketExpiresAt

internal suspend fun catalogConnection(
    refresh: suspend () -> NodeCatalog,
    selected: () -> DeviceAccess?,
    now: () -> Long = { System.currentTimeMillis() / 1000 },
    keepNode: String? = null,
): CatalogNode {
    val catalog = refresh()
    val access = selected() ?: throw AccessFailure("unauthorized")
    return catalog.connectionNodes(access.node, now(), keepNode, access.russiaPin).firstOrNull()
        ?: throw AccessFailure(if (access.russiaPin) "node_unavailable" else "activating")
}

internal suspend fun awaitStartupConnection(
    scope: CoroutineScope,
    connection: suspend () -> CatalogNode,
    cached: (AccessFailure) -> CatalogNode?,
): CatalogNode {
    // A separate job keeps blocking catalog IO out of the startup deadline and STOP.
    val request = scope.async { connection() }
    var keepRefreshing = false
    try {
        withTimeoutOrNull(10_000) { request.await() }?.let { return it }
        cached(AccessFailure("catalog_timeout"))?.let {
            keepRefreshing = true
            return it
        }
        return request.await()
    } catch (failure: AccessFailure) {
        if (failure.terminal) throw failure
        return cached(failure) ?: throw failure
    } finally {
        if (!keepRefreshing) request.cancel()
    }
}

internal suspend fun awaitManagedConnection(
    connection: suspend () -> CatalogNode,
    wait: suspend (Long) -> Unit = { delay(it) },
    now: () -> Long = { System.nanoTime() / 1_000_000 },
): CatalogNode {
    val deadline = now() + 90_000
    var failure = AccessFailure("activating")
    return withTimeoutOrNull(90_000) {
        while (now() < deadline) {
            currentCoroutineContext().ensureActive()
            try {
                val node = connection()
                currentCoroutineContext().ensureActive()
                if (now() >= deadline) break
                return@withTimeoutOrNull node
            } catch (error: AccessFailure) {
                if (error.code != "activating" && !error.networkError) throw error
                failure = error
            }
            val remaining = deadline - now()
            if (remaining <= 0) break
            wait(minOf(3_000, remaining))
        }
        null
    } ?: throw if (failure.code == "activating") AccessFailure("server_not_ready") else failure
}

internal fun refreshRoutingRules(
    catalog: JsonObject,
    token: String,
    currentVersion: Long,
    request: (String, String, String) -> JsonObject,
    accept: (String) -> Boolean,
) {
    try {
        val version = (catalog["routing_rules_version"] as? JsonPrimitive)?.takeUnless { it.isString }?.longOrNull ?: return
        if (version > currentVersion) accept(request("GET", "/v1/routing-rules", token).toString())
    } catch (error: Exception) {
        accessFailure(error, "access.routing_rules")
        // A routing update must not turn a successful catalog refresh into a connection failure.
    }
}

internal suspend fun activateAccess(
    text: String,
    saved: DeviceAccess?,
    save: (DeviceAccess) -> Unit,
    enroll: (DeviceAccess) -> DeviceAccess,
    refresh: () -> NodeCatalog,
    wait: suspend (Long) -> Unit = { delay(it) },
): NodeCatalog {
    val invitation = Invitation.parse(text)
    if (saved != null) {
        val matches = if (saved.device.isEmpty()) saved.invitation == invitation
            else saved.invitationDigest == Invitation.digest(invitation)
        if (!matches) throw AccessFailure("already_activated")
    }
    val access = saved ?: DeviceAccess.pending(invitation).also(save)
    if (access.device.isEmpty()) {
        var attempt = 0
        while (true) {
            val enrolled = try { enroll(access) }
            catch (error: Exception) {
                if (error is CancellationException) throw error
                val failure = error as? AccessFailure ?: AccessFailure("network_error")
                if (!failure.networkError || attempt == 2) throw failure
                wait(++attempt * 1_000L)
                continue
            }
            save(enrolled)
            break
        }
    }
    return refresh()
}

internal fun enrollmentBody(access: DeviceAccess, model: String): JsonObject = buildJsonObject {
    put("invite_token", access.invitation); put("api_token", access.token)
    put("installation_id", access.installation); put("name", "Android " + model.take(60))
    put("platform", "android"); put("app_version", BuildConfig.VERSION_NAME)
}

internal fun HttpsURLConnection.setAccessHeaders(token: String, entryVersion: String? = null) {
    setRequestProperty("X-Wayveil-App-Version", BuildConfig.VERSION_NAME)
    if (url.path == "/v1/catalog") {
        setRequestProperty("X-Wayveil-Platform", "android")
        setRequestProperty("X-Wayveil-Routing", "manual-ru-v1")
        setRequestProperty("X-Wayveil-Endpoint-Policy", "ipv6-first")
        setRequestProperty("X-Wayveil-Entry", "socks5-store-v1")
        if (entryVersion != null) setRequestProperty("X-Wayveil-Entry-Version", entryVersion)
    }
    if (token.isNotEmpty()) setRequestProperty("Authorization", "Bearer $token")
}

internal fun accessRequestTimeouts(cellular: Boolean): Pair<Int, Int> =
    if (cellular) 15_000 to 20_000 else 10_000 to 10_000

internal fun retryAccessGet(
    method: String,
    path: String,
    wait: (Long) -> Unit = { Thread.sleep(it) },
    request: () -> String,
): String {
    try { return request() }
    catch (error: IOException) {
        if (method != "GET" || path !in setOf("/v1/catalog", "/v1/routing-rules") ||
            (error !is SocketTimeoutException && error !is SocketException)) throw error
    }
    wait(1_000)
    return request()
}

internal fun JsonObject.validEntryPool(device: String): JsonObject? = takeIf {
    device.isNotEmpty() && it["device_id"]?.jsonPrimitive?.content == device &&
        it["version"]?.jsonPrimitive?.content?.matches(Regex("[A-Za-z0-9_-]{43}")) == true &&
        (it["proxies"] as? JsonArray)?.size in 1..3
}

// Only a fresh, authorized response can select a local secret. A version alone grants nothing.
internal fun JsonObject.authorizedPool(saved: JsonObject?): JsonObject? {
    val device = getValue("device_id").jsonPrimitive.content
    val offer = this["entry_pool"] as? JsonObject ?: return null
    if ("proxies" in offer) return JsonObject(offer + ("device_id" to JsonPrimitive(device))).validEntryPool(device)
    return saved?.validEntryPool(device)?.takeIf { it["version"] == offer["version"] }
}

// The offline catalog contains neither proxy credentials nor references to them.
internal fun catalogWithEntries(json: JsonObject, pool: JsonObject? = null): JsonObject {
    val proxies = pool?.get("proxies") as? JsonArray
    val nodes = json.getValue("nodes").jsonArray.map { raw ->
        val node = raw.jsonObject
        val endpoints = node["endpoints"] as? JsonArray ?: return@map node
        val resolved = endpoints.mapNotNull { endpoint ->
            val point = endpoint as? JsonObject ?: return@mapNotNull endpoint
            if ("entry_socks5" in point) return@mapNotNull null
            val slot = point["entry_slot"] ?: return@mapNotNull point
            val index = (slot as? JsonPrimitive)?.intOrNull ?: return@mapNotNull null
            val entry = proxies?.getOrNull(index - 1) as? JsonObject ?: return@mapNotNull null
            JsonObject(point - "entry_slot" + ("entry_socks5" to entry))
        }
        JsonObject(node + ("endpoints" to JsonArray(resolved)))
    }
    return JsonObject(json - "entry_pool" + ("nodes" to JsonArray(nodes)))
}

class AccessManager(private val context: Context, private val store: ProfileStore, private val routing: RoutingRulesStore) {
    private val lock = Mutex()
    @Volatile private var offline = store.loadCatalog()
    private val mutableState = MutableStateFlow(AccessState(offline))
    val state = mutableState.asStateFlow()

    fun clearError() { mutableState.value = mutableState.value.copy(error = null) }

    suspend fun activate(text: String) = withContext(Dispatchers.IO) { lock.withLock {
        activateAccess(text, store.access.value, store::saveAccess, ::enroll, ::refreshLocked)
    } }

    suspend fun refresh(): NodeCatalog = withContext(Dispatchers.IO) { lock.withLock { refreshLocked() } }

    private fun refreshLocked(): NodeCatalog {
        mutableState.value = AccessState(offline, loading = true)
        try {
            var access = store.access.value ?: throw AccessFailure("unauthorized")
            if (access.device.isEmpty()) {
                access = enroll(access)
                store.saveAccess(access)
            }
            val saved = store.entryPool(access.device)
            val text = request("GET", "/v1/catalog", access.token, entryVersion = saved?.get("version")?.jsonPrimitive?.content)
            val result = Json.parseToJsonElement(text).jsonObject
            require(result.getValue("device_id").jsonPrimitive.content == access.device)
            val pool = result.authorizedPool(saved)
            val clean = catalogWithEntries(result)
            val cached = NodeCatalog.parse(clean)
            val catalog = if (pool == null) cached else NodeCatalog.parse(catalogWithEntries(result, pool))
            if (pool != saved) store.saveEntryPool(pool)
            store.saveCatalog(clean.toString())
            offline = cached
            refreshRoutingRules(result, access.token, routing.base().version,
                { method, path, token -> Json.parseToJsonElement(request(method, path, token)).jsonObject }, routing::accept)
            mutableState.value = AccessState(catalog)
            return catalog
        } catch (failure: AccessFailure) {
            if (failure.terminal) {
                offline = null
                store.removeCatalog()
            }
            mutableState.value = AccessState(offline, error = failure.code)
            throw failure
        } catch (_: Exception) {
            mutableState.value = AccessState(offline, error = "network_error")
            throw AccessFailure("network_error")
        }
    }

    private fun enroll(access: DeviceAccess): DeviceAccess {
        val result = Json.parseToJsonElement(request("POST", "/v1/devices/enroll", "", enrollmentBody(access, Build.MODEL))).jsonObject
        return access.enrolled(result.getValue("device_id").jsonPrimitive.content)
    }

    suspend fun select(id: String) = lock.withLock { withContext(Dispatchers.IO) {
        val node = mutableState.value.catalog?.nodes?.find { it.id == id && it.ready }
        require(id.isEmpty() || node != null)
        val access = checkNotNull(store.access.value)
        if (id != access.node) store.saveAccess(access.select(id, node?.russiaExit == true))
    } }

    suspend fun connection(keepNode: String?): CatalogNode {
        try { return connectionWithoutFallback(preferCached = false, keepNode = keepNode) }
        catch (failure: AccessFailure) { return cachedConnection(failure, keepNode) ?: throw failure }
    }

    internal suspend fun connectionWithoutFallback(preferCached: Boolean, keepNode: String? = null): CatalogNode {
        // The service also reads the current catalog when it selects alternatives.
        // Only skip refresh when that catalog is the credential-free offline copy.
        if (preferCached && mutableState.value.catalog === offline) {
            cachedWhitelistConnection(store.access.value, offline, System.currentTimeMillis() / 1000)?.let { return it }
        }
        return catalogConnection(::refresh, { store.access.value }, keepNode = keepNode)
    }

    internal fun cachedConnection(failure: AccessFailure, keepNode: String? = null): CatalogNode? =
        cachedConnection(store.access.value, offline, failure, System.currentTimeMillis() / 1000, keepNode)
            ?.also { accessFailure(failure, "access.cached_connection") }

    suspend fun remove() = withContext(Dispatchers.IO) { lock.withLock {
        val access = store.access.value ?: return@withLock
        try { request("DELETE", "/v1/devices/self", access.token) }
        catch (failure: AccessFailure) {
            if (failure.code != "unauthorized") throw failure
            accessFailure(failure, "access.remove")
        }
        store.removeAccess()
        offline = null
        mutableState.value = AccessState()
    } }

    private fun request(method: String, path: String, token: String, body: JsonObject? = null, entryVersion: String? = null): String {
        val connectivity = context.getSystemService(ConnectivityManager::class.java)
        var otherVpnActive = false
        try {
            return retryAccessGet(method, path) {
                val networks = accessNetworks(connectivity)
                otherVpnActive = otherVpnActive || AccessNetwork.OTHER_VPN in networks
                requestOnce(connectivity, networks, method, path, token, body, entryVersion)
            }
        } catch (error: IOException) {
            throw AccessFailure(if (otherVpnActive) "other_vpn_active" else "network_error").apply { initCause(error) }
        }
    }

    private fun requestOnce(connectivity: ConnectivityManager, networks: Map<AccessNetwork, Network>,
        method: String, path: String, token: String, body: JsonObject?, entryVersion: String?): String {
        if (networks.isEmpty()) return traceAccessRequest(method, path, { "none" }) { throw IOException("No access network") }
        return tryAccessNetworks(networks.keys.toList()) { route, responded ->
            val network = networks.getValue(route)
            val type = when (route) {
                AccessNetwork.OUR_VPN -> "vpn"
                AccessNetwork.OTHER_VPN -> "other_vpn"
                AccessNetwork.PHYSICAL -> networkType(connectivity.getNetworkCapabilities(network))
            }
            traceAccessRequest(method, path, { type }) { response ->
                request(network, method, path, token, body, entryVersion) { status ->
                    responded(status)
                    response(status)
                }
            }
        }
    }

    private fun request(network: Network, method: String, path: String, token: String,
        body: JsonObject?, entryVersion: String?, response: (Int) -> Unit): String {
        val maxBytes = if (path == "/v1/routing-rules") RoutingRules.MAX_DOCUMENT_BYTES else 256 * 1024
        val connection = network.openConnection(URL(Invitation.ORIGIN + path)) as HttpsURLConnection
        try {
            val cellular = context.getSystemService(ConnectivityManager::class.java).getNetworkCapabilities(network)
                ?.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) == true
            val (connectTimeout, readTimeout) = accessRequestTimeouts(cellular)
            connection.connectTimeout = connectTimeout; connection.readTimeout = readTimeout
            connection.instanceFollowRedirects = false; connection.useCaches = false; connection.requestMethod = method
            connection.setAccessHeaders(token, entryVersion)
            if (body != null) {
                connection.doOutput = true; connection.setRequestProperty("Content-Type", "application/json")
                connection.outputStream.use { it.write(body.toString().toByteArray(Charsets.UTF_8)) }
            }
            val status = connection.responseCode
            response(status)
            if (status == 204) return "{}"
            val stream = if (status in 200..299) connection.inputStream else connection.errorStream
            val bytes = stream?.use {
                val output = ByteArrayOutputStream()
                val buffer = ByteArray(4096)
                while (true) {
                    val count = it.read(buffer)
                    if (count < 0) break
                    require(output.size() + count <= maxBytes)
                    output.write(buffer, 0, count)
                }
                output.toByteArray()
            } ?: throw AccessFailure("network_error")
            require(bytes.size <= maxBytes)
            val text = if (path == "/v1/routing-rules") bytes.decodeToString(throwOnInvalidSequence = true) else String(bytes, Charsets.UTF_8)
            if (status !in 200..299) {
                val result = Json.parseToJsonElement(text).jsonObject
                throw AccessFailure(result["error"]?.jsonPrimitive?.content ?: "network_error")
            }
            return text
        } finally { connection.disconnect() }
    }
}

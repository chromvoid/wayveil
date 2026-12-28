package app.wayveil

import kotlinx.serialization.json.*

private fun JsonObject.isManagedRelay() = this["id"]?.jsonPrimitive?.content?.startsWith("relay.") == true
private fun JsonObject.kind() = this["kind"]?.jsonPrimitive?.content
private fun JsonObject.hasIPv6Address() = ':' in this["server"]?.jsonPrimitive?.content.orEmpty()
internal fun JsonObject.routeTier(): Int? = this["route_tier"]?.jsonPrimitive?.intOrNull?.takeIf { it in 1..4 }

object TunnelConfig {
    fun rulesFor(node: CatalogNode?, rules: JsonObject): JsonObject =
        if (node?.russiaExit == true) JsonObject(emptyMap()) else rules

    fun attempts(
        profile: ConnectionProfile, rules: JsonObject, endpoints: JsonArray?, preferredEndpoint: String?,
        whitelistMode: Boolean, hasIPv6Route: Boolean,
    ): List<String> {
        val points = endpoints.orEmpty().map { it.jsonObject }
        if (whitelistMode || points.none { it.routeTier() != null }) {
            return listOf(create(profile, rules, endpoints, preferredEndpoint, whitelistMode, hasIPv6Route))
        }
        val regular = points.filter { it.kind() != "vless_xhttp_cdn" }
        val reachable = regular.filter { hasIPv6Route || !it.hasIPv6Address() }.ifEmpty { regular }
        val (entries, ordinary) = reachable.partition { "entry_socks5" in it }
        val preferred = ordinary.firstOrNull { it["id"]?.jsonPrimitive?.content == preferredEndpoint }
        val direct = ordinary.filter { it.routeTier() == 1 || it.routeTier() == 3 }
        // Keep relay priorities and remembered direct transports (including the UDP pause) intact.
        return buildList {
            if (preferred == null && direct.size > 1 && direct.size == ordinary.size) {
                add(create(profile, rules, JsonArray(direct), hasIPv6Route = hasIPv6Route, parallelStart = true))
            } else {
                val tiers = ordinary.groupBy { it.routeTier() ?: 5 }
                for (tier in tiers.keys.sortedBy { if (it == preferred?.routeTier()) 0 else it }) {
                    add(create(profile, rules, JsonArray(tiers.getValue(tier)), preferredEndpoint, hasIPv6Route = hasIPv6Route))
                }
            }
            // The fallback core retains the direct transports for live retries.
            if (entries.isNotEmpty()) add(create(profile, rules, JsonArray(direct + entries), preferredEndpoint,
                hasIPv6Route = hasIPv6Route, entryFallback = true))
        }
    }

    fun create(
        profile: ConnectionProfile, rules: JsonObject,
        endpoints: JsonArray? = null, preferredEndpoint: String? = null,
        whitelistMode: Boolean = false, hasIPv6Route: Boolean = false, entryFallback: Boolean = false,
        parallelStart: Boolean = false,
    ): String = buildJsonObject {
        put("profile", Json.parseToJsonElement(profile.toJson()))
        put("routing", if (rules.isEmpty()) "ALL" else "RUSSIAN_DIRECT")
        put("rules", rules)
        put("whitelist_mode", whitelistMode)
        if (entryFallback) put("entry_fallback", true)
        if (parallelStart) put("parallel_start", true)
        if (!endpoints.isNullOrEmpty()) {
            val (cdn, regular) = endpoints.map { it.jsonObject }.partition { it.kind() == "vless_xhttp_cdn" }
            if (!whitelistMode && regular.any { it.routeTier() != null }) {
                val ordered = regular.filter { hasIPv6Route || !it.hasIPv6Address() }
                    .ifEmpty { regular }
                    .sortedBy { it.routeTier() ?: 5 }
                put("endpoints", JsonArray(ordered + cdn))
                ordered.firstOrNull()?.routeTier()?.let { firstTier ->
                    ordered.firstOrNull {
                        (if (entryFallback) "entry_socks5" in it else it.routeTier() == firstTier) &&
                            it["id"]?.jsonPrimitive?.content == preferredEndpoint
                    }?.let { put("preferred_endpoint", checkNotNull(preferredEndpoint)) }
                }
                return@buildJsonObject
            }
            val (ipv6, other) = regular.partition { it.hasIPv6Address() }
            val (hysteriaIPv6, otherIPv6) = ipv6.partition { it.kind() == "hysteria2" }
            val orderedIPv6 = hysteriaIPv6.sortedBy { it.isManagedRelay() } + otherIPv6
            val orderedOther = other.sortedBy { point ->
                when {
                    point.isManagedRelay() -> 2
                    point.kind() == "hysteria2" -> 0
                    else -> 1
                }
            }
            val ordered = if (hasIPv6Route) orderedIPv6 + orderedOther else orderedOther + orderedIPv6
            put("endpoints", JsonArray(ordered + cdn))
            // A remembered fallback cannot take precedence over a usable address family or a direct IPv6 Hysteria2 route.
            val preferences = when {
                whitelistMode -> cdn
                hasIPv6Route && ipv6.isNotEmpty() -> hysteriaIPv6.ifEmpty { ipv6 }
                else -> other.ifEmpty { ipv6 }
            }
            preferences.firstOrNull {
                !it.isManagedRelay() && it["id"]?.jsonPrimitive?.content == preferredEndpoint
            }?.let { put("preferred_endpoint", checkNotNull(preferredEndpoint)) }
        }
    }.toString()
}

internal fun endpointsChanged(current: JsonArray, replacement: JsonArray): Boolean {
    fun withoutTickets(endpoints: JsonArray) = endpoints.map { JsonObject(it.jsonObject - "password") }
    return withoutTickets(current) != withoutTickets(replacement)
}

// UDP attempts can trigger about 10 minutes of server blocking by mobile TSPU (net4people #490), so retry only every six hours.
internal const val UDP_RETRY_INTERVAL = 6 * 60 * 60 * 1000L

// Where every direct handshake times out, a direct attempt costs about 27 s without traffic, so retry it only every six hours.
internal const val DIRECT_RETRY_INTERVAL = 6 * 60 * 60 * 1000L

/**
 * A return to Hysteria2 that died within 30 minutes failed: each such failure moves the pause before the next return
 * on that node and network one step up, from six hours to a week. An hour of Hysteria2 in a row resets it to six hours.
 */
internal val UDP_RETRY_STEPS = longArrayOf(UDP_RETRY_INTERVAL, 24 * 60 * 60 * 1000L, 3 * 24 * 60 * 60 * 1000L, 7 * 24 * 60 * 60 * 1000L)
internal const val UDP_RUN_FAILED_BEFORE = 30 * 60 * 1000L
internal const val UDP_RUN_PROVEN_AFTER = 60 * 60 * 1000L

// TrySwitch closes every open stream, so a live return to Hysteria2 waits for an interval between checks with less traffic.
internal const val UDP_SWITCH_QUIET_BYTES = 16 * 1024L

// Received bytes that prove a tunnel alive although its checks fail: the network holds new handshakes, not open streams.
internal const val LIVE_TRAFFIC_RX_BYTES = 8 * 1024L

// A wake does not restart a tunnel that received LIVE_TRAFFIC_RX_BYTES within this window, as during a call.
internal const val WAKE_TRAFFIC_WINDOW = 15_000L
internal const val WAKE_TRAFFIC_SAMPLE_INTERVAL = 5_000L

internal fun shouldRetryUdp(activeKind: String?, hasHysteria2: Boolean, lastAttempt: Long?, now: Long,
    interval: Long = UDP_RETRY_INTERVAL): Boolean =
    activeKind != "hysteria2" && hasHysteria2 && (lastAttempt == null || now - lastAttempt >= interval)

/** A run of Hysteria2 that ended on TCP or the CDN: how long it lasted and the pause step after it. */
internal data class UdpRunEnd(val durationMs: Long, val level: Int) {
    val result: String get() = when {
        durationMs >= UDP_RUN_PROVEN_AFTER -> "proven"
        durationMs < UDP_RUN_FAILED_BEFORE -> "failed"
        else -> "kept"
    }
}

internal fun udpRetryInterval(level: Int): Long = UDP_RETRY_STEPS[level.coerceIn(0, UDP_RETRY_STEPS.lastIndex)]

/** An interval with little traffic can lose its open streams to TrySwitch; an unmeasured interval cannot. */
internal fun quietForUdpSwitch(growth: TrafficGrowth?): Boolean =
    growth != null && growth.rxBytes + growth.txBytes < UDP_SWITCH_QUIET_BYTES

private val TCP_ENDPOINT_KINDS = setOf("vless_reality", "vless_xhttp")

// A tiered core only knows the endpoints passed to its own start attempt.
internal fun tcpFallbackEndpoints(active: JsonObject?, endpoints: JsonArray, hasIPv6Route: Boolean): List<String> {
    if (active == null || (active.kind() != "hysteria2" && active.kind() !in TCP_ENDPOINT_KINDS)) return emptyList()
    return endpoints.mapNotNull {
        val point = it.jsonObject
        if (point["id"] != active["id"] && point.kind() in TCP_ENDPOINT_KINDS && point.routeTier() == active.routeTier() &&
            (hasIPv6Route || !point.hasIPv6Address())) point["id"]?.jsonPrimitive?.content else null
    }
}

private fun firstTcpEndpoint(endpoints: JsonArray): String? = endpoints.firstNotNullOfOrNull {
    if (it.jsonObject["kind"]?.jsonPrimitive?.content in TCP_ENDPOINT_KINDS) it.jsonObject["id"]?.jsonPrimitive?.content else null
}

private fun JsonArray.kindOf(id: String?): String? =
    firstOrNull { it.jsonObject["id"]?.jsonPrimitive?.content == id }?.jsonObject?.get("kind")?.jsonPrimitive?.content

/** Byte counters of one core at [at]; [generation] tells cores apart, since each new core counts from zero. */
internal data class TrafficMark(val generation: Long, val rxBytes: Long, val txBytes: Long, val at: Long = 0)
internal data class TrafficGrowth(val rxBytes: Long, val txBytes: Long)

/** Growth from [base] to [current]; null when they come from different cores, so a restart starts a new base. */
internal fun trafficGrowth(base: TrafficMark?, current: TrafficMark?): TrafficGrowth? {
    if (base == null || current == null || base.generation != current.generation) return null
    if (current.rxBytes < base.rxBytes || current.txBytes < base.txBytes) return null
    return TrafficGrowth(current.rxBytes - base.rxBytes, current.txBytes - base.txBytes)
}

/** Samples kept while the screen is off, to tell what the tunnel received in the window before a wake. */
internal class RecentTraffic {
    private val samples = ArrayDeque<TrafficMark>()

    fun sample(mark: TrafficMark) {
        if (samples.lastOrNull()?.generation != mark.generation) samples.clear()
        samples.addLast(mark)
        while (samples.size > 8) samples.removeFirst()
    }

    /**
     * Bytes received from the last sample at least [WAKE_TRAFFIC_WINDOW] before [current], or from the core's oldest
     * sample when the core is younger, so the window spans 15 s to 15 s plus one sample interval. Samples older than
     * that never count; null without a sample of the same core in that span, as after the CPU slept through it.
     */
    fun rxGrowth(current: TrafficMark?): Long? {
        current ?: return null
        val recent = samples.filter { it.at >= current.at - WAKE_TRAFFIC_WINDOW - WAKE_TRAFFIC_SAMPLE_INTERVAL }
        val base = recent.lastOrNull { it.at <= current.at - WAKE_TRAFFIC_WINDOW } ?: recent.firstOrNull() ?: return null
        return trafficGrowth(base, current)?.rxBytes
    }
}

internal class EndpointPreferences(
    private val networkKey: () -> String,
    private val read: (String) -> String?,
    private val write: (String, String) -> Unit,
) {
    fun captureNetworkKey(): String = networkKey()

    fun preferred(nodeId: String, networkKey: String): String? = read("$nodeId/$networkKey")

    /**
     * [endpoints] are the node's catalog entries and [core] the generation of the core that runs [endpointId];
     * with them the outcome of a return to Hysteria2 is followed.
     */
    fun remember(nodeId: String, networkKey: String, endpointId: String, kind: String, now: Long,
        endpoints: JsonArray? = null, core: Long = 0): UdpRunEnd? {
        val key = "$nodeId/$networkKey"
        val previous = read(key)
        // A CDN endpoint is not remembered, but it ends a run of Hysteria2 like a TCP endpoint.
        val ended = endpoints?.let { followUdpRun(nodeId, networkKey, kind, it.kindOf(previous), core, now) }
        if (kind != "vless_xhttp_cdn" && previous != endpointId) write(key, endpointId)
        if (kind != "vless_xhttp_cdn" && endpoints?.any { it.jsonObject.routeTier() != null } == true) {
            val since = read("$key/confirmed")?.toLongOrNull()
            if (previous != endpointId || since == null || now - since !in 0 until DIRECT_RETRY_INTERVAL) {
                write("$key/confirmed", now.toString())
            }
        }
        return ended
    }

    /** The pause step and the last failure in one value, so a failed return is written at once. */
    private data class UdpReturns(val level: Int = 0, val failedAt: Long? = null) {
        override fun toString() = "$level:${failedAt ?: ""}"

        companion object {
            fun parse(value: String?): UdpReturns {
                val parts = value?.split(':') ?: return UdpReturns()
                return UdpReturns(parts[0].toIntOrNull()?.coerceIn(0, UDP_RETRY_STEPS.lastIndex) ?: 0, parts.getOrNull(1)?.toLongOrNull())
            }
        }
    }

    private fun udpReturns(nodeId: String, networkKey: String) = UdpReturns.parse(read("$nodeId/$networkKey/udp_returns"))

    /** Open runs: the core generation and start per node and network; kept in memory, so they end with the process. */
    private val udpRuns = mutableMapOf<String, Pair<Long, Long>>()

    /**
     * A run starts when Hysteria2 becomes active after a TCP endpoint and lasts while the same core runs it on this
     * network, however long the checks are silent. TCP or CDN active on that core ends it: within
     * [UDP_RUN_FAILED_BEFORE] it raises the pause. [UDP_RUN_PROVEN_AFTER] of the run resets it, also while it lasts.
     * Another core (a restart, a network change) ends the run without an outcome; Hysteria2 on that core starts the
     * next one. A stopped VPN or another process ends it without an outcome, and the next run needs a return from TCP.
     */
    private fun followUdpRun(nodeId: String, networkKey: String, kind: String, previousKind: String?, core: Long, now: Long): UdpRunEnd? {
        val pair = "$nodeId/$networkKey"
        val open = udpRuns[pair]
        val run = open?.takeIf { it.first == core }
        if (run == null) udpRuns.remove(pair)
        val state = udpReturns(nodeId, networkKey)
        val lived = run?.let { now - it.second }
        val next = when {
            kind == "hysteria2" && run == null -> {
                // Hysteria2 on a new core after a tracked run is the next run, counted from zero.
                if (open != null || previousKind in TCP_ENDPOINT_KINDS) udpRuns[pair] = core to now
                return null
            }
            lived == null -> return null
            // The run stays open while its core runs Hysteria2; the reset after an hour is written once.
            kind == "hysteria2" -> {
                if (lived >= UDP_RUN_PROVEN_AFTER && state.level != 0) write("$pair/udp_returns", state.copy(level = 0).toString())
                return null
            }
            lived >= UDP_RUN_PROVEN_AFTER -> state.copy(level = 0)
            lived < UDP_RUN_FAILED_BEFORE -> UdpReturns((state.level + 1).coerceAtMost(UDP_RETRY_STEPS.lastIndex), now)
            else -> state
        }
        udpRuns.remove(pair)
        if (next != state) write("$pair/udp_returns", next.toString())
        return UdpRunEnd(lived, next.level)
    }

    fun udpRetryLevel(nodeId: String, networkKey: String): Int = udpReturns(nodeId, networkKey).level

    /** After a failed return to Hysteria2, until its pause ends. */
    fun udpPaused(nodeId: String, networkKey: String, now: Long): Boolean =
        udpReturns(nodeId, networkKey).let { state -> state.failedAt?.let { now - it in 0 until udpRetryInterval(state.level) } } == true

    /** The endpoint a new connect tries first: the remembered one, but never Hysteria2 while its pause lasts. */
    fun startEndpoint(nodeId: String, networkKey: String, endpoints: JsonArray, now: Long): String? {
        val remembered = preferred(nodeId, networkKey)?.takeIf { id ->
            if (endpoints.none { it.jsonObject.routeTier() != null }) return@takeIf true
            val since = read("$nodeId/$networkKey/confirmed")?.toLongOrNull() ?: return@takeIf false
            now - since in 0 until DIRECT_RETRY_INTERVAL && endpoints.kindOf(id) != null
        }
        if (!udpPaused(nodeId, networkKey, now) || endpoints.kindOf(remembered) in TCP_ENDPOINT_KINDS) return remembered
        return firstTcpEndpoint(endpoints) ?: remembered
    }

    /**
     * The direct Hysteria2 endpoints to try on a working TCP tunnel, in catalog order. Record one attempt after the
     * pause since the last attempt or failure has ended and [traffic] since the previous check was quiet.
     */
    fun takeUdpRetry(nodeId: String, networkKey: String, activeKind: String?, endpoints: JsonArray,
        traffic: TrafficGrowth?, now: Long): List<String>? {
        val udp = endpoints.mapNotNull {
            val point = it.jsonObject
            if (point["kind"]?.jsonPrimitive?.content == "hysteria2" && !point.isManagedRelay()) {
                point["id"]?.jsonPrimitive?.content
            } else null
        }
        val state = udpReturns(nodeId, networkKey)
        val last = listOfNotNull(lastUdpAttempt(nodeId, networkKey), state.failedAt).maxOrNull()
        if (!shouldRetryUdp(activeKind, udp.isNotEmpty(), last, now, udpRetryInterval(state.level))) return null
        if (!quietForUdpSwitch(traffic)) return null
        // Persist before TrySwitch so a process death cannot trigger another immediate UDP attempt.
        recordUdpAttempt(nodeId, networkKey, now)
        return udp
    }

    fun rememberedWhitelist(networkKey: String, now: Long): Boolean =
        read("whitelist/$networkKey")?.toLongOrNull()?.let { now - it in 0 until UDP_RETRY_INTERVAL } == true

    fun rememberPath(networkKey: String, whitelist: Boolean, now: Long) {
        write("whitelist/$networkKey", if (whitelist) now.toString() else "direct")
    }

    fun rememberedFallback(networkKey: String, now: Long): Boolean =
        read("direct_failed/$networkKey")?.toLongOrNull()?.let { now - it in 0 until DIRECT_RETRY_INTERVAL } == true

    fun rememberFallback(networkKey: String, fallback: Boolean, now: Long) {
        val key = "direct_failed/$networkKey"
        // Called on every direct connect, so write only to replace a stored timestamp.
        if (fallback) write(key, now.toString())
        else if (read(key)?.toLongOrNull() != null) write(key, "direct")
    }

    fun recordUdpStart(nodeId: String, networkKey: String, path: TunnelPath, report: String, reliable: Boolean, now: Long) {
        if (path != TunnelPath.DIRECT) return
        // An overlapping Start can hide a UDP attempt; conservatively defer the next retry.
        val attempted = !reliable || try { Json.parseToJsonElement(report).jsonArray.any {
            it.jsonObject["kind"]?.jsonPrimitive?.content == "hysteria2" &&
                it.jsonObject["stage"]?.jsonPrimitive?.content != "deadline"
        } } catch (_: Exception) { false }
        if (attempted) recordUdpAttempt(nodeId, networkKey, now)
    }

    fun lastUdpAttempt(nodeId: String, networkKey: String): Long? = read("$nodeId/$networkKey/udp_attempt")?.toLongOrNull()

    fun recordUdpAttempt(nodeId: String, networkKey: String, now: Long) {
        write("$nodeId/$networkKey/udp_attempt", now.toString())
    }
}

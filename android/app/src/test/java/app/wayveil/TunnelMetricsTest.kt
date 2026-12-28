package app.wayveil

import java.time.Instant
import java.util.Locale
import java.util.TimeZone
import kotlinx.coroutines.async
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.test.runTest
import org.junit.Assert.*
import org.junit.Test

class TunnelMetricsTest {
    private val now = Instant.parse("2026-10-30T12:00:00Z").toEpochMilli()

    @Test fun endpointReportsCompactAttemptsAndOmitInvalidReportsOrDelimitedIds() {
        val report = """[{"id":"hysteria2","kind":"hysteria2","stage":"handshake","ms":10003},{"id":"reality","kind":"reality","stage":"probe","ms":10001},{"id":"xhttp","kind":"xhttp","stage":"ok","ms":812}]"""
        assertEquals("hysteria2:handshake:10003,reality:probe:10001,xhttp:ok:812", compactEndpointAttempts(report))
        for (invalid in listOf("[]", "", "garbage", "{}")) assertNull(compactEndpointAttempts(invalid))
        assertEquals("xhttp:ok:812", compactEndpointAttempts("""[{"id":"hysteria,2","stage":"handshake","ms":10003},{"id":"real:ity","stage":"probe","ms":10001},{"id":"xhttp","stage":"ok","ms":812}]"""))
    }

    @Test fun catalogRefreshWaitsUpToFiveMinutesButReachesTicketRenewalThreshold() {
        val time = now / 1000
        assertEquals(300_000L, accessRefreshDelay(time + 3600, time))
        assertEquals(45_000L, accessRefreshDelay(time + 345, time))
        assertEquals(30_000L, accessRefreshDelay(time + 310, time))
        assertEquals(30_000L, accessRefreshDelay(time + 300, time))
        assertEquals(30_000L, accessRefreshDelay(time + 100, time))
    }

    @Test fun accessRefreshRetriesWaitForAPhysicalNetwork() {
        assertFalse(shouldRefreshAccess(retry = true, hasNetwork = false))
        assertTrue(shouldRefreshAccess(retry = true, hasNetwork = true))
        assertTrue(shouldRefreshAccess(retry = false, hasNetwork = false))
        assertTrue(shouldRefreshAccess(retry = false, hasNetwork = true))
    }

    @Test fun failedRoundsBackOffWhileNetworkRecoveryWakesOnlyPendingCatalogRetries() = runTest {
        assertEquals(listOf(5L, 10L, 20L, 40L, 60L, 60L),
            generateSequence(0L, ::nextReconnectDelay).drop(1).take(6).map { it / 1_000 }.toList())
        val retries = generateSequence(0L) { nextAccessRetryDelay(it, failed = true) }.drop(1).take(6).toList()
        assertEquals(listOf(30L, 60L, 120L, 240L, 300L, 300L), retries.map { it / 1_000 })
        val time = now / 1000
        assertEquals(45_000L, accessRefreshDelay(time + 345, time, retries.last()))
        assertEquals(30_000L, accessRefreshDelay(time + 3600, time, retries.first()))
        assertEquals(0L, nextAccessRetryDelay(retries.last(), failed = false))

        val wakeups = Channel<Unit>(Channel.CONFLATED)
        assertEquals(60_000L, waitForAccessRefresh(60_000, 60_000, wakeups))
        val waiting = async { waitForAccessRefresh(300_000, retries.last(), wakeups) }
        testScheduler.runCurrent()
        wakeups.trySend(Unit)
        testScheduler.runCurrent()
        assertTrue(waiting.isCompleted)
        assertEquals(0L, waiting.await())
        wakeups.trySend(Unit)
        val healthy = async { waitForAccessRefresh(300_000, 0, wakeups) }
        testScheduler.runCurrent()
        assertFalse(healthy.isCompleted)
        healthy.await()
    }

    @Test fun wakeChecksShortSleepAndReconnectsAfterThirtyMinutesOrDoze() {
        val thirtyMinutes = 30 * 60 * 1000L
        assertFalse(shouldReconnectOnWake(0, exitedIdle = false))
        assertFalse(shouldReconnectOnWake(thirtyMinutes - 1, exitedIdle = false))
        assertTrue(shouldReconnectOnWake(thirtyMinutes, exitedIdle = false))
        assertTrue(shouldReconnectOnWake(thirtyMinutes + 1, exitedIdle = false))
        assertTrue(shouldReconnectOnWake(0, exitedIdle = true))
        assertTrue(shouldReconnectOnWake(thirtyMinutes - 1, exitedIdle = true))
    }

    @Test fun wakeOnlyChecksATunnelThatReceivedTrafficJustBeforeIt() {
        val thirtyMinutes = 30 * 60 * 1000L
        for (live in listOf(8192L, 819_200L)) {
            assertFalse(shouldReconnectOnWake(0, exitedIdle = true, recentRxBytes = live))
            assertFalse(shouldReconnectOnWake(thirtyMinutes, exitedIdle = false, recentRxBytes = live))
        }
        for (idle in listOf(null, 0L, 8191L)) {
            assertTrue(shouldReconnectOnWake(0, exitedIdle = true, recentRxBytes = idle))
            assertTrue(shouldReconnectOnWake(thirtyMinutes, exitedIdle = false, recentRxBytes = idle))
        }
        assertFalse(shouldReconnectOnWake(thirtyMinutes - 1, exitedIdle = false, recentRxBytes = 0))
    }

    @Test fun trafficIsMeasuredOnlyWithinOneCoreAndTheWakeWindow() {
        assertEquals(TrafficGrowth(300, 20), trafficGrowth(TrafficMark(4, 100, 10), TrafficMark(4, 400, 30)))
        // A restarted core counts from zero: its bytes are not growth over the previous core's base.
        assertNull(trafficGrowth(TrafficMark(4, 100, 10), TrafficMark(5, 50_000, 30)))
        assertNull(trafficGrowth(TrafficMark(4, 100, 10), TrafficMark(4, 50, 30)))
        assertNull(trafficGrowth(null, TrafficMark(4, 400, 30)))

        assertEquals(15_000L, WAKE_TRAFFIC_WINDOW)
        val recent = RecentTraffic()
        // Samples every 5 s at 700 or 600 B/s: a wake at 31 s counts from the sample at 15 s and only checks.
        for (rate in listOf(700L, 600L)) {
            val steady = RecentTraffic()
            for (second in 0..30 step 5) steady.sample(TrafficMark(4, rate * second, 0, second * 1000L))
            val received = steady.rxGrowth(TrafficMark(4, rate * 31, 0, 31_000))
            assertEquals(rate * 16, received)
            assertFalse(shouldReconnectOnWake(30 * 60 * 1000L, exitedIdle = false, recentRxBytes = received))
        }
        // 8192 bytes that came 11–14 s before the wake keep the tunnel.
        for (second in 0..30 step 5) recent.sample(TrafficMark(4, if (second >= 20) 8192L else 0L, 0, second * 1000L))
        val call = recent.rxGrowth(TrafficMark(4, 8192, 0, 31_000))
        assertEquals(8192L, call)
        assertFalse(shouldReconnectOnWake(0, exitedIdle = true, recentRxBytes = call))
        // Bytes older than the window plus one sample interval never count.
        val old = RecentTraffic()
        for (second in 0..30 step 5) old.sample(TrafficMark(4, if (second >= 10) 8192L else 0L, 0, second * 1000L))
        assertEquals(0L, old.rxGrowth(TrafficMark(4, 8192, 0, 31_000)))
        // With a sample missed, a base 21 s before the wake is too old: only the later sample counts.
        val missed = RecentTraffic()
        missed.sample(TrafficMark(4, 0, 0, 15_000))
        missed.sample(TrafficMark(4, 8192, 0, 30_000))
        assertEquals(0L, missed.rxGrowth(TrafficMark(4, 8192, 0, 36_000)))
        assertNull(recent.rxGrowth(TrafficMark(5, 31_000, 0, 31_000)))
        // When the CPU slept through the window, no sample is recent enough.
        assertNull(recent.rxGrowth(TrafficMark(4, 900_000, 0, 600_000)))
        // A new core counts from its first samples, without waiting for 15 s of them.
        recent.sample(TrafficMark(5, 0, 0, 32_000))
        recent.sample(TrafficMark(5, 9000, 0, 37_000))
        assertEquals(20_000L, recent.rxGrowth(TrafficMark(5, 20_000, 0, 40_000)))
        assertNull(RecentTraffic().rxGrowth(TrafficMark(4, 1, 0, 100_000)))
    }

    @Test fun retainedWhitelistErrorsStayRunningUntilTheUserStopsTheTunnel() {
        for (error in WhitelistError.entries) {
            val status = TunnelStatus(TunnelPhase.CONNECTING, path = TunnelPath.WHITELIST).withWhitelistError(error)
            assertEquals(TunnelPhase.RECONNECTING, status.phase)
            assertTrue(status.running)
            assertEquals(error, status.whitelistError)
            assertEquals(TunnelPhase.RECONNECTING, status.withWhitelistError(null).phase)
            assertEquals(TunnelPhase.STOPPING, status.copy(phase = TunnelPhase.STOPPING).withWhitelistError(error).phase)
            assertEquals(TunnelPhase.DISCONNECTED, status.copy(phase = TunnelPhase.DISCONNECTED).withWhitelistError(error).phase)
        }
        assertFalse(TunnelStatus(TunnelPhase.ERROR).running)
    }

    @Test fun wakeHealthCheckChecksTheExistingTunnelAndReconnectsOnlyAfterFailure() = runBlocking {
        for (reachableOnWake in listOf(true, false)) {
            var needsReconnect = false
            var checks = 0
            var reconnects = 0
            val check: suspend () -> ConnectionCheck = {
                checks++
                if (checks <= 2) assertEquals(0, reconnects)
                ConnectionCheck(if (checks <= 2) reachableOnWake else true)
            }
            val reconnect = { reconnects++; needsReconnect = false }
            val wake = checkNotNull(checkTunnelHealth(needsReconnect, reconnect, check))
            needsReconnect = !wake.reachable
            val next = checkTunnelHealth(needsReconnect, reconnect, check)
            if (reachableOnWake) assertTrue(checkNotNull(next).reachable) else assertNull(next)
            assertTrue(checkNotNull(checkTunnelHealth(needsReconnect, reconnect, check)).reachable)
            assertEquals(if (reachableOnWake) 0 else 1, reconnects)
            assertEquals(3, checks)
        }
    }

    @Test fun fallbackVerifiesThePacketPathBeforeAcceptingASwitch() = runTest {
        val attempts = mutableListOf<String>()
        val ok = ConnectionCheck(true, httpsMs = 300, httpsResult = "ok")
        val result = async {
            verifiedFallback(listOf("reality-v6", "reality", "xhttp"), switch = { attempts.add(it) }) {
                attempts.add("https")
                if (attempts.size == 2) ConnectionCheck(false, "https_status_503") else ok
            }
        }
        testScheduler.runCurrent()
        assertTrue(result.isCompleted)
        assertEquals(ok, result.await())
        assertEquals(listOf("reality-v6", "https", "reality", "https"), attempts)
        assertNull(verifiedFallback(listOf("xhttp"), { true }) { ConnectionCheck(false, "vpn_network_unavailable") })
        assertNull(verifiedFallback(listOf("xhttp"), { false }) { error("No switch to verify") })
    }

    @Test fun oneLostHealthCheckIsRepeatedBeforeTheTunnelCountsAsDown() = runBlocking {
        val results = ArrayDeque(listOf(
            ConnectionCheck(false, "core_check_failed"), ConnectionCheck(true, httpsMs = 300, httpsResult = "ok")))
        var waits = 0
        val recovered = checkNotNull(checkTunnelHealth(false, { error("no reconnect") }, { results.removeFirst() },
            recheck = { waits++; results.removeFirst() }))
        assertTrue(recovered.reachable)
        assertEquals("core_check_failed", recovered.firstFailure)
        assertEquals(300L, recovered.httpsMs)
        assertEquals(1, waits)

        results += listOf(ConnectionCheck(false, "core_check_failed"), ConnectionCheck(false, "java.net.SocketTimeoutException"))
        val down = checkNotNull(checkTunnelHealth(false, { error("no reconnect") }, { results.removeFirst() }))
        assertFalse(down.reachable)
        assertEquals("java.net.SocketTimeoutException", down.errorCode)
        assertEquals("core_check_failed", down.firstFailure)

        results += ConnectionCheck(true)
        assertNull(checkNotNull(checkTunnelHealth(false, { error("no reconnect") }, { results.removeFirst() })).firstFailure)
        results += ConnectionCheck(false, "superseded")
        assertEquals("superseded", checkNotNull(checkTunnelHealth(false, { error("no reconnect") }, { results.removeFirst() },
            recheck = { error("a superseded engine is not checked again") })).errorCode)
        assertTrue(results.isEmpty())
    }

    @Test fun twoFailedChecksKeepATunnelThatReceivedTrafficMeanwhile() = runBlocking {
        val failed = ConnectionCheck(false, "java.net.SocketTimeoutException")
        // The bytes arrive during the first or the second check; both count.
        for ((received, alive) in listOf(8192L to true, 50_000L to true, 8191L to false)) for (during in 0..1) {
            val results = ArrayDeque(listOf(ConnectionCheck(false, "core_check_failed"), failed))
            var rx = 1000L
            var checks = 0
            val result = checkNotNull(checkTunnelHealth(false, { error("no reconnect") },
                { if (checks++ == during) rx += received; results.removeFirst() },
                traffic = { TrafficMark(7, rx, 50) }))
            assertEquals(alive, result.reachable)
            assertEquals(alive, result.trafficAlive)
            assertEquals(received, result.rxDeltaBytes)
            assertEquals("core_check_failed", result.firstFailure)
        }
        // Without traffic, a second failure still reports the tunnel as down, as before.
        val results = ArrayDeque(listOf(ConnectionCheck(false, "core_check_failed"), failed))
        assertEquals(failed.copy(firstFailure = "core_check_failed"),
            checkTunnelHealth(false, { error("no reconnect") }, { results.removeFirst() }))
        // A core replaced between the checks gives no growth.
        val replaced = ArrayDeque(listOf(ConnectionCheck(false, "core_check_failed"), failed))
        val marks = ArrayDeque(listOf(TrafficMark(7, 1000, 0), TrafficMark(8, 900_000, 0)))
        assertFalse(checkNotNull(checkTunnelHealth(false, { error("no reconnect") }, { replaced.removeFirst() },
            traffic = { marks.removeFirst() })).reachable)
        // A repeat that passes needs no measurement.
        val recovered = ArrayDeque(listOf(ConnectionCheck(false, "core_check_failed"), ConnectionCheck(true)))
        var measured = 0
        val result = checkNotNull(checkTunnelHealth(false, { error("no reconnect") }, { recovered.removeFirst() },
            traffic = { measured++; TrafficMark(7, 0, 0) }))
        assertTrue(result.reachable && !result.trafficAlive)
        assertEquals(1, measured)
    }

    @Test fun repeatedHealthChecksAreReportedWithTheirOutcome() {
        val events = mutableListOf<HealthEvent>()
        val timeline = TunnelTelemetry({ 0L }, events::add)
        timeline.recheck("core_check_failed", recovered = true)
        timeline.recheck("java.net.SocketTimeoutException", recovered = false)
        assertEquals(listOf("tunnel.recheck", "tunnel.recheck"), events.map { it.name })
        assertEquals(listOf("recovered", "failed"), events.map { it.attributes["result"] })
        assertEquals(listOf(Severity.INFO, Severity.WARN), events.map { it.severity })
        assertEquals("core_check_failed", events[0].attributes["error.code"])
        timeline.recheck("java.net.SocketTimeoutException", recovered = true, trafficAlive = true, rxDeltaBytes = 9000)
        assertEquals("traffic_alive", events[2].attributes["result"])
        assertEquals(9000L, events[2].attributes["rx.delta_bytes"])
        assertFalse("rx.delta_bytes" in events[0].attributes)
    }

    @Test fun udpStartReportsDeferRetriesForRealOrUnreliableDirectAttemptsOnTheCapturedNetwork() {
        var network = "wifi"
        val saved = mutableMapOf<String, String>()
        val preferences = EndpointPreferences({ network }, saved::get) { key, value -> saved[key] = value }
        val key = preferences.captureNetworkKey()
        network = "cellular:25001"
        val attempted = """[{"kind":"hysteria2","stage":"handshake"},{"kind":"vless_xhttp","stage":"ok"}]"""
        val deadline = """[{"kind":"hysteria2","stage":"deadline"},{"kind":"vless_xhttp","stage":"ok"}]"""
        preferences.recordUdpStart("node", key, TunnelPath.DIRECT, deadline, reliable = true, 1000L)
        preferences.recordUdpStart("node", key, TunnelPath.WHITELIST, attempted, reliable = true, 1000L)
        preferences.recordUdpStart("node", key, TunnelPath.WHITELIST, attempted, reliable = false, 1000L)
        assertTrue(saved.isEmpty())

        preferences.recordUdpStart("node", key, TunnelPath.DIRECT, deadline, reliable = false, 1000L)
        val conservativeAttempt = preferences.lastUdpAttempt("node", "wifi")
        assertEquals(1000L, conservativeAttempt)
        assertFalse(shouldRetryUdp("vless_xhttp", true, conservativeAttempt, 1000L))
        assertTrue(shouldRetryUdp("vless_xhttp", true, conservativeAttempt, 1000L + UDP_RETRY_INTERVAL))
        assertNull(preferences.lastUdpAttempt("node", network))

        preferences.recordUdpStart("node", key, TunnelPath.DIRECT, attempted, reliable = true, 2000L)
        assertEquals(2000L, preferences.lastUdpAttempt("node", "wifi"))
        assertNull(preferences.lastUdpAttempt("node", network))
        preferences.recordUdpStart("node", network, TunnelPath.DIRECT,
            """[{"kind":"vless_xhttp","stage":"ok"}]""", reliable = true, 3000L)
        assertNull(preferences.lastUdpAttempt("node", network))
    }

    @Test fun tunnelTimelineObservesSuccessNetworkRecoveryAndStopWithMonotonicDurations() {
        var time = 0L
        val events = mutableListOf<HealthEvent>()
        val timeline = TunnelTelemetry({ time }, events::add)
        timeline.begin(true, "node-id")
        timeline.transition(TunnelPhase.CONNECTING)
        timeline.endpointAttempts("""[{"id":"hysteria2","stage":"ok","ms":100}]""")
        time += 100; timeline.coreReady()
        time += 40; timeline.httpsCheck(40, "ok")
        timeline.transition(TunnelPhase.CONNECTED)
        time += 1000
        timeline.selected("replacement-node-id")
        timeline.reconnect("network_change")
        timeline.transition(TunnelPhase.RECONNECTING, "network_change")
        timeline.endpointAttempts("""[{"id":"reality","stage":"ok","ms":10}]""")
        time += 10; timeline.coreReady()
        time += 40; timeline.httpsCheck(40, "ok")
        timeline.transition(TunnelPhase.CONNECTED)
        time += 200
        timeline.transition(TunnelPhase.STOPPING)
        time += 20
        timeline.transition(TunnelPhase.DISCONNECTED)
        timeline.transition(TunnelPhase.DISCONNECTED)
        val phases = events.filter { it.name == "tunnel.phase" }
        assertEquals(listOf("CONNECTING", "CONNECTED", "RECONNECTING", "CONNECTED", "STOPPING", "DISCONNECTED"),
            phases.map { it.attributes["tunnel.phase.to"] })
        assertEquals(listOf("DISCONNECTED", "CONNECTING", "CONNECTED", "RECONNECTING", "CONNECTED", "STOPPING"),
            phases.map { it.attributes["tunnel.phase.from"] })
        assertEquals(listOf(0L, 140L, 1000L, 50L, 200L, 20L), phases.map { it.attributes["duration_ms"] })
        assertEquals(Severity.WARN, phases[2].severity)
        assertEquals(listOf("node-id", "node-id", "replacement-node-id", "replacement-node-id", "replacement-node-id", "replacement-node-id"),
            phases.map { it.attributes["node.id"] })
        assertTrue(phases.all { it.attributes["profile.kind"] == "managed" })
        val connections = events.filter { it.name == "tunnel.connect" }
        assertEquals(listOf(1, 2), connections.map { it.attributes["tunnel.attempt"] })
        assertEquals(listOf("connected", "connected"), connections.map { it.attributes["result"] })
        assertEquals(listOf("hysteria2:ok:100", "reality:ok:10"), connections.map { it.attributes["endpoint.attempts"] })
        assertEquals(100L, connections.first().attributes["core_start_ms"])
        assertEquals(40L, connections.first().attributes["https_check_ms"])
        assertEquals(140L, connections.first().attributes["total_ms"])
        val reconnect = events.single { it.name == "tunnel.reconnect" }
        assertEquals("network_change", reconnect.attributes["reason"])
        assertEquals("replacement-node-id", reconnect.attributes["node.id"])
        assertEquals("connected", reconnect.attributes["result"])
        assertEquals(50L, reconnect.attributes["duration_ms"])
        assertEquals(1, reconnect.attributes["tunnel.attempts"])
        assertEquals("reality:ok:10", reconnect.attributes["endpoint.attempts"])

        for (ticketRefresh in listOf(false, true)) {
            timeline.transition(TunnelPhase.DISCONNECTED)
            val completed = events.count { it.name == "tunnel.connect" }
            timeline.begin(false, null)
            timeline.transition(TunnelPhase.CONNECTING)
            time += 100; timeline.coreReady()
            if (ticketRefresh) {
                timeline.reconnect("ticket_refresh")
                timeline.transition(TunnelPhase.RECONNECTING, "ticket_refresh")
            }
            timeline.reconnect("network_change")
            assertEquals(completed, events.count { it.name == "tunnel.connect" })
            assertTrue(timeline.initialAttemptPending)
            time += 50; timeline.coreReady()
            time += 40; timeline.transition(TunnelPhase.CONNECTED)
            val startup = events.filter { it.name == "tunnel.connect" }.drop(completed).single()
            assertEquals("connected", startup.attributes["result"])
            assertEquals(1, startup.attributes["tunnel.attempt"])
            assertEquals(190L, startup.attributes["total_ms"])
            assertFalse(startup.attributes.containsKey("endpoint.attempts"))
        }
    }

    @Test fun failedStartupAndLongReconnectUseCodesWithoutRepeatingFailedRounds() {
        var time = 0L
        val events = mutableListOf<HealthEvent>()
        val timeline = TunnelTelemetry({ time }, events::add)
        timeline.begin(false, null)
        timeline.transition(TunnelPhase.CONNECTING)
        val failure = AccessFailure("node_unavailable")
        timeline.endpointAttempts("""[{"id":"hysteria2","stage":"handshake","ms":10003}]""")
        time = 70
        timeline.transition(TunnelPhase.ERROR, failure.telemetryErrorCode())
        val phase = events.last { it.name == "tunnel.phase" }
        assertEquals(Severity.ERROR, phase.severity)
        assertEquals("node_unavailable", phase.attributes["error.code"])
        assertEquals("personal", phase.attributes["profile.kind"])
        assertEquals("", phase.attributes["node.id"])
        assertEquals("failed", events.last().attributes["result"])
        assertEquals("node_unavailable", events.last().attributes["error.code"])
        assertEquals("hysteria2:handshake:10003", events.last().attributes["endpoint.attempts"])
        assertEquals("core_transport_failed", Exception("The VPN transport connection failed.").telemetryErrorCode())
        assertEquals("core_no_endpoint", Exception("No VPN endpoint passed the data transfer check.").telemetryErrorCode())
        assertEquals("core_authentication_failed", Exception("Could not authenticate the VPN transport. Check the profile and network.").telemetryErrorCode())
        assertEquals("java.lang.Exception", Exception("personal-host token password").telemetryErrorCode())
        timeline.begin(false, null)
        timeline.transition(TunnelPhase.ERROR, "foreground_start_failed")
        assertEquals(1, events.count { it.name == "tunnel.phase" && it.attributes["tunnel.phase.to"] == "ERROR" })
        assertEquals("foreground_start_failed", events.last().attributes["error.code"])
        assertFalse(events.last().attributes.containsKey("endpoint.attempts"))
        timeline.transition(TunnelPhase.DISCONNECTED)
        timeline.begin(false, null)
        timeline.transition(TunnelPhase.CONNECTING)
        timeline.coreReady()
        time += 80
        timeline.httpsCheck(80, "error")
        assertTrue(timeline.failedCheck("java.net.SocketTimeoutException"))
        val outageStarted = time
        timeline.transition(TunnelPhase.RECONNECTING, "java.net.SocketTimeoutException")
        repeat(120) {
            time += 5000
            timeline.reconnect("check_failed")
            time += 30
            assertFalse(timeline.failedCheck("core_check_failed"))
        }
        assertEquals(3, events.count { it.name == "tunnel.connect" })
        assertFalse(events.any { it.name == "tunnel.reconnect" })
        time += 5000
        timeline.reconnect("check_failed")
        timeline.transition(TunnelPhase.STOPPING)
        timeline.transition(TunnelPhase.DISCONNECTED)
        val results = events.filter { it.name == "tunnel.connect" }
        assertEquals(listOf("failed", "failed", "failed", "cancelled"), results.map { it.attributes["result"] })
        assertEquals(listOf(1, 1, 1, 122), results.map { it.attributes["tunnel.attempt"] })
        assertEquals("java.net.SocketTimeoutException", results[2].attributes["error.code"])
        val reconnect = events.single { it.name == "tunnel.reconnect" }
        assertEquals("cancelled", reconnect.attributes["result"])
        assertEquals(121, reconnect.attributes["tunnel.attempts"])
        assertEquals(time - outageStarted, reconnect.attributes["duration_ms"])
        assertEquals("core_check_failed", reconnect.attributes["error.code"])

        timeline.begin(false, null)
        timeline.transition(TunnelPhase.CONNECTED)
        timeline.reconnect("network_change")
        timeline.transition(TunnelPhase.RECONNECTING)
        timeline.endpointAttempts("""[{"id":"reality","stage":"probe","ms":10001}]""")
        timeline.transition(TunnelPhase.ERROR, "core_no_endpoint")
        assertEquals("tunnel.reconnect", events.last().name)
        assertEquals("failed", events.last().attributes["result"])
        assertEquals("reality:probe:10001", events.last().attributes["endpoint.attempts"])
    }

    @Test fun packetTelemetryReportsFiveMinuteHevDeltasAcrossCoreRestartsOnlyWhenConnected() {
        var time = 0L
        val events = mutableListOf<HealthEvent>()
        val timeline = TunnelTelemetry({ time }, events::add)
        timeline.begin(false, null)
        timeline.transition(TunnelPhase.CONNECTED)
        timeline.packetStats(longArrayOf(10, 100, 20, 200))
        time = 299_999
        timeline.packetStats(longArrayOf(11, 110, 21, 210))
        assertFalse(events.any { it.name == "tunnel.stats" })
        timeline.resetPacketCounters()
        time++
        timeline.packetStats(longArrayOf(2, 20, 3, 30))
        val first = events.single { it.name == "tunnel.stats" }
        assertEquals(13L, first.attributes["tx.packets"])
        assertEquals(130L, first.attributes["tx.bytes"])
        assertEquals(24L, first.attributes["rx.packets"])
        assertEquals(240L, first.attributes["rx.bytes"])
        time += 300_000
        timeline.packetStats(longArrayOf(3, 30, 4, 40))
        assertEquals(10L, events.last().attributes["rx.bytes"])
        timeline.transition(TunnelPhase.DISCONNECTED)
        time += 300_000
        timeline.packetStats(longArrayOf(4, 40, 5, 50))
        assertEquals(2, events.count { it.name == "tunnel.stats" })
        timeline.begin(false, null)
        timeline.transition(TunnelPhase.CONNECTED)
        timeline.packetStats(LongArray(4))
        for (minute in 1L..20L) {
            time += 60_000
            if (minute % 4 == 0L) {
                timeline.reconnect("network_change")
                timeline.transition(TunnelPhase.RECONNECTING)
                timeline.coreReady()
                timeline.transition(TunnelPhase.CONNECTED)
            }
            timeline.packetStats(longArrayOf(minute, minute * 10, minute, minute * 10))
        }
        val periodic = events.filter { it.name == "tunnel.stats" }.drop(2)
        assertEquals(4, periodic.size)
        assertTrue(periodic.all { it.attributes["rx.bytes"] == 50L && it.attributes["tx.packets"] == 5L })
    }

    @Test fun latencyKeepsTheLatestTwentySuccessfulSamples() {
        val metrics = TunnelMetrics(now, TrafficTotals())
        assertNull(metrics.snapshot().latencyMillis)
        assertNull(metrics.snapshot().medianLatencyMillis)
        metrics.recordLatency(24, 100)
        assertEquals(24L, metrics.snapshot().medianLatencyMillis)
        metrics.recordLatency(30, 200)
        assertEquals(27L, metrics.snapshot().medianLatencyMillis)
        for (latency in 1L..20L) metrics.recordLatency(latency, latency * 100)
        val snapshot = metrics.snapshot()
        assertEquals(20L, snapshot.latencyMillis)
        assertEquals(10L, snapshot.medianLatencyMillis)
        assertEquals(2000L, snapshot.lastLatencyAt)
    }

    @Test fun trafficUsesDeltasAndKeepsTheSessionAcrossEngineRestarts() {
        val metrics = TunnelMetrics(now, TrafficTotals(rxBytes = 1000, txBytes = 500))
        metrics.recordLatency(24, 100)
        metrics.sample(100, 40, 50, 80, now)
        val first = metrics.sample(150, 60, 70, 90, now)
        assertEquals(150L, first.sessionRxBytes)
        assertEquals(60L, first.sessionTxBytes)
        assertEquals(1150L, first.totals.rxBytes)
        assertEquals(560L, first.totals.txBytes)
        assertEquals(now, first.startedAt)
        assertEquals(now, first.totals.since)
        val decreased = metrics.sample(10, 80, 2, 3, now)
        assertEquals(160L, decreased.sessionRxBytes)
        assertEquals(80L, decreased.sessionTxBytes)
        assertEquals(2L, decreased.downloadMedianBps)
        assertEquals(3L, decreased.downloadPeakBps)
        metrics.resetEngine()
        assertEquals(0L, metrics.snapshot().downloadMedianBps)
        assertEquals(0L, metrics.snapshot().downloadPeakBps)
        val restarted = metrics.sample(20, 5, 4, 8, now)
        assertEquals(180L, restarted.sessionRxBytes)
        assertEquals(85L, restarted.sessionTxBytes)
        assertEquals(24L, restarted.latencyMillis)
        assertEquals(1180L, restarted.totals.rxBytes)
        assertEquals(585L, restarted.totals.txBytes)
        assertEquals(restarted, metrics.sample(20, 5, 4, 8, now))
    }

    @Test fun liveCountersAddOnlyTrafficSinceTheSnapshotIncludingAnEngineReset() {
        val snapshot = TunnelMetrics(now, TrafficTotals()).sample(100, 10, 0, 0, now)
        assertEquals(100L, snapshot.engineRxBytes)
        assertEquals(10L, snapshot.engineTxBytes)

        val live = snapshot.withLiveCounters(150L to 30L, now)
        assertEquals(150L, live.sessionRxBytes)
        assertEquals(30L, live.sessionTxBytes)
        assertEquals(150L, live.totals.rxBytes)
        assertEquals(30L, live.totals.txBytes)
        assertEquals(150L, live.totals.monthRxBytes)
        assertEquals(30L, live.totals.monthTxBytes)

        val restarted = snapshot.withLiveCounters(20L to 5L, now)
        assertEquals(120L, restarted.sessionRxBytes)
        assertEquals(15L, restarted.sessionTxBytes)
        assertEquals(120L, restarted.totals.rxBytes)
        assertEquals(15L, restarted.totals.txBytes)
        assertEquals(120L, restarted.totals.monthRxBytes)
        assertEquals(15L, restarted.totals.monthTxBytes)
        assertEquals(100L, snapshot.sessionRxBytes)
        assertEquals(10L, snapshot.sessionTxBytes)
    }

    @Test fun monthlyTrafficRollsOverAtTheLocalCalendarBoundaryIncludingTheYear() {
        val originalZone = TimeZone.getDefault()
        TimeZone.setDefault(TimeZone.getTimeZone("GMT+03:00"))
        try {
            val december = Instant.parse("2026-12-31T20:59:59Z").toEpochMilli()
            val january = december + 1000
            val existing = TrafficTotals(now, "2026-12", 1000, 500, 300, 200)
            assertEquals(existing, existing.inMonth(december))
            assertEquals(existing.copy(month = "2027-01", monthRxBytes = 0, monthTxBytes = 0), existing.inMonth(january))
            val metrics = TunnelMetrics(december, existing)
            metrics.sample(20, 10, 0, 0, december)
            val rolled = metrics.sample(35, 18, 0, 0, january)
            assertEquals(1035L, rolled.totals.rxBytes)
            assertEquals(518L, rolled.totals.txBytes)
            assertEquals(15L, rolled.totals.monthRxBytes)
            assertEquals(8L, rolled.totals.monthTxBytes)
            assertEquals(now, rolled.totals.since)
        } finally { TimeZone.setDefault(originalZone) }
    }

    @Test fun trafficAndSpeedsUseTheLocaleAndRequestedUnitScales() {
        val russian = Locale.forLanguageTag("ru-RU")
        val bytes = arrayOf("Б", "КБ", "МБ", "ГБ", "ТБ")
        val bits = arrayOf("Кбит/с", "Мбит/с", "Гбит/с")
        assertEquals("0 Б", formatTrafficBytes(0, russian, bytes))
        assertEquals("1,0 МБ", formatTrafficBytes(1_048_166, russian, bytes))
        assertEquals("1,0 Гбит/с", formatBitrate(124_950_000.0, russian, bits))
        assertEquals("1,5 КБ", formatTrafficBytes(1536, russian, bytes))
        assertEquals("100 МБ", formatTrafficBytes(100 * 1024 * 1024, russian, bytes))
        assertEquals("100 МБ", formatTrafficBytes(104_826_143, russian, bytes))
        assertEquals("1,0 МБ", formatTrafficBytes(1_048_535, russian, bytes))
        assertEquals("1,0 ТБ", formatTrafficBytes(1L shl 40, russian, bytes))
        assertEquals("0 Кбит/с", formatBitrate(0.0, russian, bits))
        assertEquals("31,4 Мбит/с", formatBitrate(3_925_000.0, russian, bits))
        assertEquals("1,0 Гбит/с", formatBitrate(125_000_000.0, russian, bits))
        assertEquals("1,0 Гбит/с", formatBitrate(124_995_000.0, russian, bits))
        assertEquals("100 Кбит/с", formatBitrate(12_500.0, russian, bits))
        assertEquals("0,1 Мбит/с", formatDownloadMbps(12_500, russian, bits[1]))
        assertEquals("1000 Мбит/с", formatDownloadMbps(125_000_000, russian, bits[1]))
        assertEquals("1.5 KB", formatTrafficBytes(1536, Locale.US, arrayOf("B", "KB", "MB", "GB", "TB")))
        assertEquals("31.4 Mbit/s", formatBitrate(3_925_000.0, Locale.US, arrayOf("Kbit/s", "Mbit/s", "Gbit/s")))
        assertEquals("1 Гбит/с", formatPortSpeed(1000, russian, bits))
        assertEquals("10 Гбит/с", formatPortSpeed(10_000, russian, bits))
        assertEquals("500 Мбит/с", formatPortSpeed(500, russian, bits))
    }

    @Test
    fun namesTheActiveProtocolAndTheQuotaReset() {
        assertEquals(R.string.stats_protocol_value, protocolLabel("hysteria2"))
        assertEquals(R.string.stats_protocol_reality, protocolLabel("vless_reality"))
        assertEquals(R.string.stats_protocol_xhttp, protocolLabel("vless_xhttp"))
        assertEquals(R.string.stats_protocol_cdn, protocolLabel("vless_xhttp_cdn"))
        assertNull(protocolLabel(null))
        assertNull(protocolLabel("future_kind"))
        val russian = Locale.forLanguageTag("ru-RU")
        assertEquals("1 декабря", formatQuotaReset("2026-12-01T00:00:00+03:00", russian))
        assertEquals("1 January", formatQuotaReset("2027-01-01T00:00:00+03:00", Locale.US))
        assertNull(formatQuotaReset("soon", russian))
    }
}

package app.wayveil

import android.app.ApplicationExitInfo
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import org.junit.Assert.*
import org.junit.Test

private const val NO_ENDPOINT = "No VPN endpoint passed the data transfer check."

class TunnelRestartTest {
    @Test fun stickyStartRequiresTheRestartMarkerAndExitInfoSupport() {
        assertTrue(shouldStartTunnel(hasIntent = false, restartRequested = true, sdkInt = 30))
        assertFalse(shouldStartTunnel(hasIntent = false, restartRequested = false, sdkInt = 30))
        assertFalse(shouldStartTunnel(hasIntent = false, restartRequested = true, sdkInt = 29))
        assertTrue(shouldStartTunnel(hasIntent = true, restartRequested = false, sdkInt = 29))
    }

    @Test fun tunnelRestartResumesAfterANativeCrash() {
        val decision = tunnelRestartDecision(7, 7, true, ApplicationExitInfo.REASON_CRASH_NATIVE,
            emptyList(), 60_000L, updatedSinceRequest = false)
        assertEquals(TunnelRestartDecision.START, decision)
        assertFalse(decision.clearMarker)
    }

    @Test fun tunnelRestartResumesAfterAPackageUpdateWithoutClearingTheMarker() {
        val decision = tunnelRestartDecision(7, 7, true, ApplicationExitInfo.REASON_PACKAGE_UPDATED,
            emptyList(), 60_000L, updatedSinceRequest = false)
        assertEquals(TunnelRestartDecision.START, decision)
        assertFalse(decision.clearMarker)
    }

    @Test fun packageUpdatesOverrideUserRequestedExitsButNotExplicitStops() {
        val installed = tunnelRestartDecision(7, 7, true, ApplicationExitInfo.REASON_USER_REQUESTED,
            emptyList(), 60_000L, updatedSinceRequest = true)
        assertEquals(TunnelRestartDecision.START, installed)
        assertFalse(installed.clearMarker)
        for (reason in listOf(ApplicationExitInfo.REASON_USER_STOPPED, ApplicationExitInfo.REASON_PERMISSION_CHANGE,
            ApplicationExitInfo.REASON_PACKAGE_STATE_CHANGE)) {
            val stopped = tunnelRestartDecision(7, 7, true, reason, emptyList(), 60_000L,
                updatedSinceRequest = true)
            assertEquals("Exit reason: $reason", TunnelRestartDecision.USER_EXIT, stopped)
            assertTrue(stopped.clearMarker)
        }
    }

    @Test fun packageUpdateDetectionRequiresACurrentTimestampAndAChange() {
        assertFalse(packageUpdatedSinceRequest(100L, 100L))
        assertTrue(packageUpdatedSinceRequest(100L, 200L))
        assertTrue(packageUpdatedSinceRequest(null, 200L))
        assertFalse(packageUpdatedSinceRequest(100L, null))
        assertFalse(packageUpdatedSinceRequest(null, null))
    }

    @Test fun packageReplacementCanRestartWithoutExitInfoOnApi29() {
        assertTrue(skipTunnelRestartWithoutExitInfo(sdkInt = 29, trigger = "app_start"))
        assertFalse(skipTunnelRestartWithoutExitInfo(sdkInt = 29, trigger = "package_replaced"))
        assertFalse(skipTunnelRestartWithoutExitInfo(sdkInt = 29, trigger = "job"))
        assertFalse(skipTunnelRestartWithoutExitInfo(sdkInt = 30, trigger = "app_start"))
    }

    @Test fun tunnelRestartClearsTheMarkerAfterAnIntentionalProcessExit() {
        for (reason in listOf(ApplicationExitInfo.REASON_USER_REQUESTED, ApplicationExitInfo.REASON_USER_STOPPED,
            ApplicationExitInfo.REASON_PERMISSION_CHANGE,
            ApplicationExitInfo.REASON_PACKAGE_STATE_CHANGE)) {
            val decision = tunnelRestartDecision(7, 7, true, reason, emptyList(), 60_000L,
                updatedSinceRequest = false)
            assertEquals("Exit reason: $reason", TunnelRestartDecision.USER_EXIT, decision)
            assertTrue(decision.clearMarker)
        }
    }

    @Test fun tunnelRestartRequiresTheSameBootAndVpnPermission() {
        for (updated in listOf(false, true)) {
            val rebooted = tunnelRestartDecision(7, 8, true, ApplicationExitInfo.REASON_USER_REQUESTED,
                emptyList(), 60_000L, updatedSinceRequest = updated)
            assertEquals(TunnelRestartDecision.BOOT_CHANGED, rebooted)
            assertTrue(rebooted.clearMarker)
            val revoked = tunnelRestartDecision(7, 7, false, ApplicationExitInfo.REASON_USER_REQUESTED,
                emptyList(), 60_000L, updatedSinceRequest = updated)
            assertEquals(TunnelRestartDecision.NO_PERMISSION, revoked)
            assertTrue(revoked.clearMarker)
            assertEquals(TunnelRestartDecision.NOT_REQUESTED,
                tunnelRestartDecision(null, 7, true, ApplicationExitInfo.REASON_USER_REQUESTED, emptyList(),
                    60_000L, updatedSinceRequest = updated))
        }
    }

    @Test fun tunnelRestartGivesUpOnTheFourthAttemptWithinThirtyMinutes() {
        val history = mutableListOf<Long>()
        for (attempt in 1..4) {
            val now = attempt * 60_000L
            val decision = tunnelRestartDecision(7, 7, true, ApplicationExitInfo.REASON_CRASH_NATIVE, history, now,
                updatedSinceRequest = false)
            if (attempt <= 3) {
                assertEquals(TunnelRestartDecision.START, decision)
                history += now
            } else {
                assertEquals(TunnelRestartDecision.GAVE_UP, decision)
                assertTrue(decision.clearMarker)
            }
        }
        val installed = tunnelRestartDecision(7, 7, true, ApplicationExitInfo.REASON_USER_REQUESTED,
            history, 4 * 60_000L, updatedSinceRequest = true)
        assertEquals(TunnelRestartDecision.GAVE_UP, installed)
        assertTrue(installed.clearMarker)
    }

    @Test fun tunnelRestartAllowsThreeAttemptsSpacedMoreThanThirtyMinutesApart() {
        val history = mutableListOf<Long>()
        for (attempt in 1..3) {
            val now = attempt * 31 * 60_000L
            assertEquals(TunnelRestartDecision.START,
                tunnelRestartDecision(7, 7, true, ApplicationExitInfo.REASON_CRASH_NATIVE, history, now,
                    updatedSinceRequest = false))
            history += now
        }
    }

    @Test fun directStartupRunsTheProbeAlongsideTheCore() = runBlocking {
        val fixture = PathFixture()
        fixture.probe = { _, _ -> probeResult(node = true) }

        fixture.selector.connect("wifi", hasCdn = true, exhausted = false)

        assertEquals(listOf(TunnelPath.DIRECT to "wifi"), fixture.starts)
        assertEquals(listOf("wifi" to false), fixture.checks)
        assertEquals(PathState(), fixture.selector.state)
        assertEquals(listOf("start"), fixture.reasons)
    }

    @Test fun whitelistProbeCancelsAPendingDirectStartBeforeStartingCdn() = runBlocking {
        val fixture = PathFixture()
        val started = CompletableDeferred<Unit>()
        var cancelled = false
        fixture.start = { path, _ ->
            if (path == TunnelPath.DIRECT) {
                started.complete(Unit)
                try { awaitCancellation() } finally { cancelled = true }
            } else assertTrue(cancelled)
        }
        fixture.probe = { _, _ -> started.await(); probeResult(russian = true) }

        fixture.selector.connect("cellular:25001", hasCdn = true, exhausted = false)

        assertEquals(listOf(TunnelPath.DIRECT, TunnelPath.WHITELIST), fixture.starts.map { it.first })
        assertTrue(cancelled)
        assertEquals(TunnelPath.WHITELIST, fixture.selector.state.path)
        assertEquals(fixture.now + WHITELIST_RECHECK_INTERVAL, fixture.selector.state.nextCheckAt)
    }

    @Test fun failedDirectStartupConsumesTheParallelProbeAndUsesCdn() = runBlocking {
        val fixture = PathFixture()
        val failedStart = CompletableDeferred<Unit>()
        fixture.probe = { _, _ -> failedStart.await(); probeResult(russian = true) }
        fixture.start = { path, _ ->
            if (path == TunnelPath.DIRECT) {
                failedStart.complete(Unit)
                throw IllegalStateException("Direct start failed")
            }
        }

        fixture.selector.connect("cellular:25001", hasCdn = true, exhausted = false)

        assertEquals(listOf("start"), fixture.reasons)
        assertEquals(listOf(TunnelPath.DIRECT, TunnelPath.WHITELIST), fixture.starts.map { it.first })
    }

    @Test fun whitelistRechecksEveryFiveMinutesAndReturnsOnlyWhenANodeAnswers() = runBlocking {
        val fixture = PathFixture()
        fixture.probe = { _, _ -> probeResult(russian = true) }
        fixture.selector.connect("cellular:25001", hasCdn = true, exhausted = false)
        val count = fixture.checks.size

        fixture.now += WHITELIST_RECHECK_INTERVAL - 1
        fixture.selector.recheck(hasCdn = true, exhausted = false)
        assertEquals(count, fixture.checks.size)
        fixture.probe = { _, foreignOnly -> assertTrue(foreignOnly); probeResult(cloudflare = true) }
        fixture.now++
        fixture.selector.recheck(hasCdn = true, exhausted = false)
        assertEquals(TunnelPath.WHITELIST, fixture.selector.state.path)
        assertEquals(count + 1, fixture.checks.size)

        fixture.probe = { _, foreignOnly -> assertTrue(foreignOnly); probeResult(node = true) }
        fixture.now += WHITELIST_RECHECK_INTERVAL
        fixture.selector.recheck(hasCdn = true, exhausted = false)
        assertEquals(PathState(), fixture.selector.state)
        assertEquals(TunnelPath.DIRECT, fixture.starts.last().first)
        assertFalse(fixture.preferences.rememberedWhitelist("cellular:25001", fixture.now))
    }

    @Test fun networkChangesUseTheNewNetworksModeInBothDirections() = runBlocking {
        val fixture = PathFixture()
        fixture.probe = { key, _ -> probeResult(node = key == "wifi", russian = key != "wifi") }
        fixture.selector.connect("wifi", hasCdn = true, exhausted = false)
        fixture.selector.connect("cellular:25001", hasCdn = true, exhausted = false, reason = "network_change")
        assertEquals(TunnelPath.WHITELIST, fixture.selector.state.path)
        fixture.selector.connect("wifi", hasCdn = true, exhausted = false, reason = "network_change")

        assertEquals(TunnelPath.DIRECT, fixture.selector.state.path)
        assertEquals(TunnelPath.DIRECT to "wifi", fixture.starts.last())
        assertEquals(listOf("start", "network_change", "network_change"), fixture.reasons)
    }

    @Test fun profilesWithoutTcpEndpointsReturnToDirectWhenForeignTargetsRecover() = runBlocking {
        for (reason in listOf("recheck", "network_change")) {
            val fixture = PathFixture()
            var restored = false
            fixture.probe = { _, foreignOnly ->
                WhitelistProbeResult(whitelistTargets(emptyList()).filter { !foreignOnly || !it.russian }.map {
                    WhitelistTargetResult(it, if (restored) it.id == "cloudflare" else it.russian, 10)
                })
            }
            fixture.selector.connect("cellular:25001", hasCdn = false, exhausted = false)
            assertEquals(WhitelistError.BYPASS_UNAVAILABLE, fixture.selector.state.error)
            assertTrue(fixture.preferences.rememberedWhitelist("cellular:25001", fixture.now))

            restored = true
            if (reason == "recheck") {
                fixture.now += WHITELIST_RECHECK_INTERVAL
                fixture.selector.recheck(hasCdn = false, exhausted = false)
            } else fixture.selector.connect("cellular:25001", hasCdn = false, exhausted = false, reason = reason)

            assertEquals(PathState(), fixture.selector.state)
            assertEquals(TunnelPath.DIRECT to "cellular:25001", fixture.starts.last())
            assertFalse(fixture.preferences.rememberedWhitelist("cellular:25001", fixture.now))
            assertEquals("cellular:25001" to true, fixture.checks.last())
        }
    }

    @Test fun rememberedWhitelistStartsImmediatelyUntilItsSixHourExpiry() = runBlocking {
        val fixture = PathFixture()
        fixture.preferences.rememberPath("cellular:25001", true, fixture.now)

        fixture.selector.connect("cellular:25001", hasCdn = true, exhausted = false)
        assertEquals(listOf(TunnelPath.WHITELIST to "cellular:25001"), fixture.starts)
        assertTrue(fixture.checks.isEmpty())
        assertEquals(fixture.now + WHITELIST_RECHECK_INTERVAL, fixture.selector.state.nextCheckAt)

        fixture.now += 6 * 60 * 60 * 1_000L
        fixture.probe = { _, _ -> probeResult(node = true) }
        fixture.selector.connect("cellular:25001", hasCdn = true, exhausted = false)
        assertEquals(TunnelPath.DIRECT to "cellular:25001", fixture.starts.last())
        assertEquals(listOf("cellular:25001" to false), fixture.checks)
    }

    @Test fun changingToARememberedWhitelistNetworkImmediatelyChecksTheNode() = runBlocking {
        val fixture = PathFixture()
        fixture.preferences.rememberPath("cellular:25001", true, fixture.now)
        fixture.probe = { _, foreignOnly -> assertTrue(foreignOnly); probeResult(node = true) }
        fixture.start = { path, _ -> if (path == TunnelPath.WHITELIST) throw IllegalStateException("CDN unavailable") }

        fixture.selector.connect("cellular:25001", hasCdn = true, exhausted = false, reason = "network_change")

        assertEquals(TunnelPath.DIRECT, fixture.selector.state.path)
        assertEquals(listOf(TunnelPath.WHITELIST, TunnelPath.DIRECT), fixture.starts.map { it.first })
        assertEquals(TunnelPath.DIRECT to "cellular:25001", fixture.starts.last())
        assertEquals(listOf("network_change"), fixture.reasons)
    }

    @Test fun exhaustedOrMissingCdnStopsTheCoreAndWaitsForTheFiveMinuteRecheck() = runBlocking {
        for (exhausted in listOf(true, false)) {
            val fixture = PathFixture()
            fixture.probe = { _, _ -> probeResult(russian = true) }
            fixture.selector.connect("cellular:25001", hasCdn = false, exhausted = exhausted)

            assertEquals(if (exhausted) WhitelistError.QUOTA_EXHAUSTED else WhitelistError.BYPASS_UNAVAILABLE,
                fixture.selector.state.error)
            assertEquals(1, fixture.stops)
            assertFalse(fixture.starts.any { it.first == TunnelPath.WHITELIST })
            repeat(2) { fixture.selector.connectFailed(hasCdn = false, exhausted = exhausted) }
            assertEquals(1, fixture.stops)
            fixture.now += WHITELIST_RECHECK_INTERVAL - 1
            fixture.selector.recheck(hasCdn = false, exhausted = exhausted)
            assertEquals(1, fixture.checks.size)
            fixture.now++
            fixture.probe = { _, foreignOnly -> assertTrue(foreignOnly); probeResult() }
            fixture.selector.recheck(hasCdn = false, exhausted = exhausted)
            assertEquals(2, fixture.checks.size)
            assertEquals(1, fixture.stops)

            fixture.selector.refresh(hasCdn = true, exhausted = false)
            assertEquals(TunnelPath.WHITELIST, fixture.starts.last().first)
            assertNull(fixture.selector.state.error)
        }
    }

    @Test fun noNetworkDoesNotEnableWhitelistAndPreservesTheStartFailure() = runBlocking {
        val fixture = PathFixture()
        val failure = IllegalStateException("No network")
        fixture.start = { _, _ -> throw failure }
        fixture.probe = { _, _ -> probeResult() }

        val caught = try {
            fixture.selector.connect("wifi", hasCdn = true, exhausted = false)
            null
        } catch (error: IllegalStateException) { error }

        assertEquals(failure.javaClass, caught?.javaClass)
        assertEquals(failure.message, caught?.message)
        assertEquals(TunnelPath.DIRECT, fixture.selector.state.path)
        assertFalse(fixture.starts.any { it.first == TunnelPath.WHITELIST })
        assertEquals(listOf("start"), fixture.reasons)
    }

    @Test fun offlineFailuresKeepRetryingAndRecoverOnTheSameNetworkBeforeRecheck() = runBlocking {
        val fixture = PathFixture()
        fixture.probe = { _, _ -> probeResult(node = true) }
        fixture.selector.connect("wifi", hasCdn = true, exhausted = false)
        fixture.starts.clear(); fixture.checks.clear(); fixture.reasons.clear()
        fixture.start = { _, _ -> throw IllegalStateException("No network") }
        fixture.probe = { _, _ -> probeResult() }
        val failedAt = fixture.now

        repeat(2) {
            try { fixture.selector.connectFailed(hasCdn = true, exhausted = false) }
            catch (_: IllegalStateException) { }
            fixture.now += 5_000L
        }
        assertEquals(List(2) { TunnelPath.DIRECT to "wifi" }, fixture.starts)
        assertEquals(listOf("connect_failed"), fixture.reasons)
        assertEquals(1, fixture.checks.size)
        assertEquals(failedAt + WHITELIST_RECHECK_INTERVAL, fixture.selector.state.nextCheckAt)

        // The same Network is available again after ten seconds, before any recheck.
        fixture.start = { _, _ -> }
        fixture.selector.connectFailed(hasCdn = true, exhausted = false)
        assertEquals(failedAt + 10_000L, fixture.now)
        assertEquals(List(3) { TunnelPath.DIRECT to "wifi" }, fixture.starts)
        assertEquals(listOf("connect_failed"), fixture.reasons)
        assertEquals(1, fixture.checks.size)
        assertEquals(TunnelPath.DIRECT, fixture.selector.state.path)
        assertFalse(fixture.preferences.rememberedWhitelist("wifi", fixture.now))
    }

    @Test fun reachableNetworksKeepRetryingWithoutRepeatingTheWhitelistProbe() = runBlocking {
        val fixture = PathFixture()
        fixture.probe = { _, _ -> probeResult(node = true) }
        fixture.selector.connect("wifi", hasCdn = true, exhausted = false)
        fixture.starts.clear(); fixture.checks.clear(); fixture.reasons.clear()
        fixture.start = { _, _ -> throw IllegalStateException("Node unavailable") }

        repeat(10) {
            try { fixture.selector.connectFailed(hasCdn = true, exhausted = false) }
            catch (_: IllegalStateException) { }
        }
        assertEquals(10, fixture.starts.size)
        assertEquals(listOf("connect_failed"), fixture.reasons)
        assertEquals(1, fixture.checks.size)
        fixture.now += WHITELIST_RECHECK_INTERVAL
        try { fixture.selector.connectFailed(hasCdn = true, exhausted = false) }
        catch (_: IllegalStateException) { }
        assertEquals(11, fixture.starts.size)
        assertEquals(2, fixture.checks.size)
    }

    @Test fun whitelistStartAndHealthFailuresRetryImmediatelyWhenCdnIsAvailable() = runBlocking {
        val fixture = PathFixture()
        fixture.preferences.rememberPath("cellular:25001", true, fixture.now)
        fixture.start = { _, _ -> throw IllegalStateException("CDN unavailable") }
        val failure = try {
            fixture.selector.connect("cellular:25001", hasCdn = true, exhausted = false)
            null
        } catch (error: IllegalStateException) { error }
        assertEquals("CDN unavailable", failure?.message)
        assertEquals(1, fixture.starts.size)

        val recheckAt = fixture.selector.state.nextCheckAt
        fixture.now += 5_000
        val retryFailure = try {
            fixture.selector.connectFailed(hasCdn = true, exhausted = false)
            null
        } catch (error: IllegalStateException) { error }
        assertEquals("CDN unavailable", retryFailure?.message)
        assertEquals(recheckAt, fixture.selector.state.nextCheckAt)

        fixture.start = { _, _ -> }
        fixture.now += 5_000
        fixture.selector.connectFailed(hasCdn = true, exhausted = false)
        assertEquals(recheckAt, fixture.selector.state.nextCheckAt)
        assertEquals(List(3) { TunnelPath.WHITELIST to "cellular:25001" }, fixture.starts)
        assertTrue(fixture.checks.isEmpty())
    }

    @Test fun everyOperationUsesTheCurrentNetworkWhenTheChangeEventWasCancelled() = runBlocking {
        for (reason in listOf("connect_failed", "ticket_refresh", "recheck", "catalog_refresh")) {
            val fixture = PathFixture()
            var currentNetwork = "wifi"
            fixture.start = { _, key -> assertEquals(currentNetwork, key) }
            fixture.probe = { _, _ -> probeResult(node = true) }
            fixture.selector.connect(currentNetwork, hasCdn = true, exhausted = false)

            currentNetwork = "cellular:25001"
            fixture.preferences.rememberPath(currentNetwork, true, fixture.now)
            fixture.probe = { key, foreignOnly ->
                assertEquals(currentNetwork, key)
                assertTrue(foreignOnly)
                probeResult()
            }
            fixture.selector.operate(reason, currentNetwork, hasCdn = true, exhausted = false)
            assertEquals(currentNetwork, fixture.selector.networkKey)
            assertEquals(TunnelPath.WHITELIST to currentNetwork, fixture.starts.last())
            assertEquals(currentNetwork to true, fixture.checks.last())
            assertEquals("network_change", fixture.reasons.last())

            currentNetwork = "wifi"
            fixture.probe = { key, foreignOnly ->
                assertEquals(currentNetwork, key)
                assertFalse(foreignOnly)
                probeResult(node = true)
            }
            fixture.selector.operate(reason, currentNetwork, hasCdn = true, exhausted = false)
            assertEquals(currentNetwork, fixture.selector.networkKey)
            assertEquals(TunnelPath.DIRECT to currentNetwork, fixture.starts.last())
            assertEquals(currentNetwork to false, fixture.checks.last())
        }
    }

    @Test fun aChangedNetworkCancelsTheStartInsteadOfReportingADirectFailure() = runBlocking {
        for (currentKey in listOf("cellular:25001", null)) {
            val fixture = PathFixture()
            fixture.probe = { _, _ -> probeResult(node = true) }
            fixture.start = { _, key ->
                ensureTunnelNetwork(key, "wifi")
                ensureTunnelNetwork(key, currentKey)
            }

            val cancelled = try {
                fixture.selector.connect("wifi", hasCdn = true, exhausted = false)
                false
            } catch (_: CancellationException) { true }

            assertTrue(cancelled)
            assertEquals(listOf(TunnelPath.DIRECT to "wifi"), fixture.starts)
            assertEquals(PathState(), fixture.selector.state)
            assertEquals(listOf("start"), fixture.reasons)
        }
    }

    @Test fun noEndpointWithoutAWhitelistFallsBackToCdnAndRemembersIt() = runBlocking {
        val fixture = PathFixture()
        fixture.probe = { _, _ -> probeResult(node = true, cloudflare = true, russian = true) }
        fixture.start = { path, _ -> if (path == TunnelPath.DIRECT) throw Exception(NO_ENDPOINT) }

        fixture.selector.connect("wifi", hasCdn = true, exhausted = false)

        assertEquals(listOf(TunnelPath.DIRECT, TunnelPath.WHITELIST), fixture.starts.map { it.first })
        assertEquals(PathState(TunnelPath.WHITELIST, null, fixture.now + WHITELIST_RECHECK_INTERVAL, fallback = true),
            fixture.selector.state)
        assertTrue(fixture.preferences.rememberedFallback("wifi", fixture.now))
        assertFalse(fixture.preferences.rememberedWhitelist("wifi", fixture.now))
        assertEquals(listOf("wifi" to null), fixture.fallbacks)
        assertEquals(listOf("start"), fixture.reasons)
    }

    @Test fun otherFailuresOrAnUnavailableCdnKeepTheDirectFailure() = runBlocking {
        for ((hasCdn, exhausted, message) in listOf(Triple(false, false, NO_ENDPOINT), Triple(true, true, NO_ENDPOINT),
            Triple(true, false, "The VPN transport connection failed."))) {
            val fixture = PathFixture()
            fixture.probe = { _, _ -> probeResult(node = true) }
            fixture.start = { _, _ -> throw Exception(message) }

            val caught = try {
                fixture.selector.connect("wifi", hasCdn = hasCdn, exhausted = exhausted)
                null
            } catch (error: Exception) { error }

            assertEquals(message, caught?.message)
            assertEquals(listOf(TunnelPath.DIRECT to "wifi"), fixture.starts)
            assertEquals(PathState(nextCheckAt = fixture.now + WHITELIST_RECHECK_INTERVAL), fixture.selector.state)
            assertFalse(fixture.preferences.rememberedFallback("wifi", fixture.now))
            assertTrue(fixture.fallbacks.isEmpty())
        }
    }

    @Test fun aRememberedFallbackSkipsDirectUntilItsSixHourExpiry() = runBlocking {
        for (reason in listOf("start", "network_change")) {
            val fixture = PathFixture()
            fixture.preferences.rememberFallback("wifi", true, fixture.now)

            fixture.selector.connect("wifi", hasCdn = true, exhausted = false, reason = reason)
            assertEquals(listOf(TunnelPath.WHITELIST to "wifi"), fixture.starts)
            assertTrue(fixture.checks.isEmpty())
            assertTrue(fixture.selector.state.fallback)

            fixture.now += DIRECT_RETRY_INTERVAL
            fixture.probe = { _, _ -> probeResult(node = true) }
            fixture.selector.connect("wifi", hasCdn = true, exhausted = false, reason = reason)
            assertEquals(listOf(TunnelPath.WHITELIST, TunnelPath.DIRECT), fixture.starts.map { it.first })
            assertEquals(PathState(), fixture.selector.state)
        }
    }

    @Test fun aWorkingFallbackIgnoresRechecksAndADirectConnectForgetsIt() = runBlocking {
        val fixture = PathFixture()
        fixture.probe = { _, _ -> probeResult(node = true) }
        fixture.start = { path, _ -> if (path == TunnelPath.DIRECT) throw Exception(NO_ENDPOINT) }
        fixture.selector.connect("wifi", hasCdn = true, exhausted = false)
        val checks = fixture.checks.size

        repeat(2) {
            fixture.now = checkNotNull(fixture.selector.state.nextCheckAt)
            fixture.selector.recheck(hasCdn = true, exhausted = false)
        }
        assertEquals(listOf(TunnelPath.DIRECT, TunnelPath.WHITELIST), fixture.starts.map { it.first })
        assertEquals(0, fixture.stops)
        assertEquals(checks, fixture.checks.size)
        assertEquals(PathState(TunnelPath.WHITELIST, null, fixture.now + WHITELIST_RECHECK_INTERVAL, fallback = true),
            fixture.selector.state)

        // Once the CDN tunnel fails, the recheck tries direct, and a direct connect clears the memory.
        fixture.start = { path, _ -> if (path == TunnelPath.WHITELIST) throw Exception(NO_ENDPOINT) }
        try { fixture.selector.connectFailed(hasCdn = true, exhausted = false) } catch (_: Exception) { }
        fixture.now = checkNotNull(fixture.selector.state.nextCheckAt)
        fixture.selector.recheck(hasCdn = true, exhausted = false)
        assertEquals(TunnelPath.DIRECT to "wifi", fixture.starts.last())
        assertEquals(PathState(), fixture.selector.state)
        assertFalse(fixture.preferences.rememberedFallback("wifi", fixture.now))
    }

    @Test fun aFallbackAfterAWhitelistReplacesTheWhitelistMemory() = runBlocking {
        val fixture = PathFixture()
        fixture.probe = { _, _ -> probeResult(russian = true) }
        fixture.selector.connect("cellular:25001", hasCdn = true, exhausted = false)
        fixture.probe = { _, _ -> probeResult(node = true) }
        fixture.start = { path, _ -> if (path == TunnelPath.DIRECT) throw Exception(NO_ENDPOINT) }
        fixture.now += WHITELIST_RECHECK_INTERVAL
        fixture.selector.recheck(hasCdn = true, exhausted = false)
        assertTrue(fixture.selector.state.fallback)
        val starts = fixture.starts.size

        fixture.selector.connect("cellular:25001", hasCdn = true, exhausted = false)

        assertEquals(listOf(TunnelPath.WHITELIST), fixture.starts.drop(starts).map { it.first })
        assertTrue(fixture.selector.state.fallback)
        assertFalse(fixture.preferences.rememberedWhitelist("cellular:25001", fixture.now))
    }

    @Test fun aTicketRefreshDuringTheFirstCdnStartStillRemembersTheFallback() = runBlocking {
        val fixture = PathFixture()
        val cdnStarted = CompletableDeferred<Unit>()
        fixture.probe = { _, _ -> probeResult(node = true) }
        fixture.start = { path, _ ->
            if (path == TunnelPath.DIRECT) throw Exception(NO_ENDPOINT)
            cdnStarted.complete(Unit)
            awaitCancellation()
        }
        val connect = launch { fixture.selector.connect("wifi", hasCdn = true, exhausted = false) }
        cdnStarted.await()
        connect.cancelAndJoin()
        fixture.start = { path, _ -> if (path == TunnelPath.DIRECT) throw Exception(NO_ENDPOINT) }

        fixture.selector.operate("ticket_refresh", "wifi", hasCdn = true, exhausted = false)

        assertEquals(listOf(TunnelPath.DIRECT, TunnelPath.WHITELIST, TunnelPath.WHITELIST), fixture.starts.map { it.first })
        assertTrue(fixture.selector.state.fallback)
        assertTrue(fixture.preferences.rememberedFallback("wifi", fixture.now))
        assertTrue(fixture.fallbacks.isEmpty())
    }

    @Test fun aTicketRefreshWhilePublishingTheFallbackStillRemembersIt() = runBlocking {
        val fixture = PathFixture()
        val published = CompletableDeferred<Unit>()
        fixture.probe = { _, _ -> probeResult(node = true) }
        fixture.start = { path, _ -> if (path == TunnelPath.DIRECT) throw Exception(NO_ENDPOINT) }
        fixture.publish = { if (it.fallback) { published.complete(Unit); awaitCancellation() } }
        val connect = launch { fixture.selector.connect("wifi", hasCdn = true, exhausted = false) }
        published.await()
        connect.cancelAndJoin()
        fixture.publish = {}

        fixture.selector.operate("ticket_refresh", "wifi", hasCdn = true, exhausted = false)

        assertEquals(listOf(TunnelPath.DIRECT, TunnelPath.WHITELIST), fixture.starts.map { it.first })
        assertTrue(fixture.selector.state.fallback)
        assertTrue(fixture.preferences.rememberedFallback("wifi", fixture.now))
    }

    @Test fun aRememberedFallbackWhoseCdnFailsIsForgotten() = runBlocking {
        val fixture = PathFixture()
        fixture.preferences.rememberFallback("wifi", true, fixture.now)
        fixture.start = { path, _ -> if (path == TunnelPath.WHITELIST) throw Exception(NO_ENDPOINT) }

        val failure = try {
            fixture.selector.connect("wifi", hasCdn = true, exhausted = false)
            null
        } catch (error: Exception) { error }
        assertEquals(NO_ENDPOINT, failure?.message)
        assertFalse(fixture.preferences.rememberedFallback("wifi", fixture.now))
        assertEquals(listOf("wifi" to NO_ENDPOINT), fixture.fallbacks)

        fixture.start = { _, _ -> }
        fixture.probe = { _, _ -> probeResult(node = true) }
        fixture.selector.connect("wifi", hasCdn = true, exhausted = false)
        assertEquals(listOf(TunnelPath.WHITELIST, TunnelPath.DIRECT), fixture.starts.map { it.first })
        assertEquals(PathState(), fixture.selector.state)
    }

    private fun probeResult(node: Boolean = false, cloudflare: Boolean = false, russian: Boolean = false) =
        WhitelistProbeResult(listOf(
            WhitelistTargetResult(WhitelistTarget("node", "node.example", 443, node = true), node, 10),
            WhitelistTargetResult(WhitelistTarget("cloudflare", "1.1.1.1", 443), cloudflare, 10),
            WhitelistTargetResult(WhitelistTarget("ya", "ya.ru", 443, russian = true), russian, 10),
        ))

    private class PathFixture {
        var now = 1_000_000L
        private val saved = mutableMapOf<String, String>()
        val preferences = EndpointPreferences({ "unused" }, saved::get) { key, value -> saved[key] = value }
        val starts = mutableListOf<Pair<TunnelPath, String>>()
        val checks = mutableListOf<Pair<String, Boolean>>()
        val reasons = mutableListOf<String>()
        val fallbacks = mutableListOf<Pair<String, String?>>()
        var stops = 0
        var start: suspend (TunnelPath, String) -> Unit = { _, _ -> }
        var probe: suspend (String, Boolean) -> WhitelistProbeResult = { _, _ -> error("A probe result is required") }
        var publish: suspend (PathState) -> Unit = {}
        val selector = TunnelPathSelector(PathClock { now }, object : PathMemory {
            override fun rememberedWhitelist(networkKey: String, now: Long) = preferences.rememberedWhitelist(networkKey, now)
            override fun rememberPath(networkKey: String, whitelist: Boolean, now: Long) =
                preferences.rememberPath(networkKey, whitelist, now)
            override fun rememberedFallback(networkKey: String, now: Long) = preferences.rememberedFallback(networkKey, now)
            override fun rememberFallback(networkKey: String, fallback: Boolean, now: Long) =
                preferences.rememberFallback(networkKey, fallback, now)
        }, object : PathRunner {
            override suspend fun start(path: TunnelPath, networkKey: String) {
                starts += path to networkKey
                start.invoke(path, networkKey)
            }
            override suspend fun stop() { stops++ }
        }, probes = { key -> object : WhitelistProbe {
            override suspend fun check(foreignOnly: Boolean): WhitelistProbeResult {
                checks += key to foreignOnly
                return probe(key, foreignOnly)
            }
        } }, publish = { publish(it) }, telemetry = { _, _, reason -> reasons += reason },
            fallbackTelemetry = { key, _, failure -> fallbacks += key to failure?.message })
    }
}

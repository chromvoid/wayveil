package app.wayveil

import android.service.quicksettings.Tile
import java.io.File
import java.io.IOException
import java.net.URI
import java.util.Base64
import javax.net.ssl.HttpsURLConnection
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.cancel
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.test.advanceTimeBy
import kotlinx.coroutines.test.currentTime
import kotlinx.coroutines.test.runCurrent
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.withContext
import kotlinx.serialization.json.*
import org.junit.Assert.*
import org.junit.Test

@OptIn(ExperimentalCoroutinesApi::class)
class ConnectionProfileTest {
    @Test fun vpnAppsBuiltInSelectionMatchesTheApprovedList() {
        assertEquals(setOf(
            "com.google.android.youtube", "com.google.android.apps.youtube.music",
            "com.google.android.apps.youtube.kids", "app.revanced.android.youtube",
            "app.revanced.android.apps.youtube.music", "com.vanced.android.youtube",
            "com.vanced.android.apps.youtube.music", "org.schabi.newpipe", "org.polymorphicshade.tubular",
            "com.github.libretube", "org.telegram.messenger",
            "org.telegram.messenger.web", "org.thunderdog.challegram", "com.whatsapp", "com.whatsapp.w4b",
            "com.instagram.android", "com.facebook.katana", "com.facebook.orca", "com.twitter.android",
            "com.instagram.barcelona", "com.discord", "org.thoughtcrime.securesms", "com.viber.voip",
            "com.zhiliaoapp.musically", "com.ss.android.ugc.trill", "tv.twitch.android.app", "com.reddit.frontpage",
            "com.linkedin.android", "com.openai.chatgpt", "com.anthropic.claude", "com.android.chrome", "org.mozilla.firefox",
        ), VpnApps.DEFAULT_PACKAGES)
    }

    @Test fun vpnAppsSelectInstalledDefaultsAndAddNewOnesLater() {
        val own = "com.chromvoid.wayveil"
        val installed = setOf("com.google.android.youtube", "com.example.other", "ru.oneme.app", own)
        val first = VpnApps.reconcile(null, installed, own)
        assertEquals(setOf("com.google.android.youtube"), first.selected)
        assertEquals(emptySet<String>(), first.deselectedDefaults)
        val later = VpnApps.reconcile(first, installed + "com.openai.chatgpt", own)
        assertEquals(setOf("com.google.android.youtube", "com.openai.chatgpt"), later.selected)
    }

    @Test fun vpnAppsAddYouTubeClientsToASelectionSavedBeforeTheyWereDefaults() {
        val own = "com.chromvoid.wayveil"
        val saved = VpnAppsSelection(setOf("com.google.android.youtube"))
        val installed = setOf("com.google.android.youtube", "app.revanced.android.youtube", own)
        assertEquals(installed - own, VpnApps.reconcile(saved, installed, own).selected)
    }

    @Test fun vpnAppsKeepExplicitlyDeselectedDefaultsOff() {
        val own = "com.chromvoid.wayveil"
        val installed = setOf("com.google.android.youtube")
        val first = VpnApps.reconcile(null, installed, own)
        val removed = VpnApps.select(first, "com.google.android.youtube", false, own)
        assertEquals(setOf("com.google.android.youtube"), removed.deselectedDefaults)
        val uninstalled = VpnApps.reconcile(removed, emptySet(), own)
        assertEquals(emptySet<String>(), VpnApps.reconcile(uninstalled, installed, own).selected)
        val restored = VpnApps.select(removed, "com.google.android.youtube", true, own)
        assertEquals(installed, restored.selected)
        assertEquals(emptySet<String>(), restored.deselectedDefaults)
    }

    @Test fun vpnAppsRejectForbiddenSavedPackagesAndRequireAnInstalledSelection() {
        val own = "com.chromvoid.wayveil"
        val forbidden = setOf("ru.oneme.app", "com.google.android.projection.gearhead", own)
        val selected = forbidden + setOf("com.example.chosen", "com.example.uninstalled")
        val installed = forbidden + setOf("com.example.chosen", "com.example.notchosen")
        val selection = VpnApps.reconcile(VpnAppsSelection(selected), installed, own)
        assertEquals(setOf("com.example.chosen", "com.example.uninstalled"), selection.selected)
        forbidden.forEach { assertEquals(selection, VpnApps.select(selection, it, true, own)) }
        assertEquals(setOf("com.example.chosen", own), VpnApps.allowedPackages(selected, installed, own))
        for (empty in listOf(emptySet(), forbidden, setOf("com.example.uninstalled"))) {
            assertEquals("vpn_apps_required", assertThrows(VpnAppsRequired::class.java) {
                VpnApps.allowedPackages(empty, installed, own)
            }.message)
        }
    }

    @Test fun accessNetworkOrderPreservesRunningTunnelRoutesAndUsesOtherVpnOnlyWhenStopped() {
        val physical = listOf(AccessNetwork.PHYSICAL)
        val otherVpn = listOf(AccessNetwork.OTHER_VPN, AccessNetwork.PHYSICAL)
        val physicalRoutes = mapOf(
            TunnelPhase.DISCONNECTED to physical,
            TunnelPhase.CONNECTING to physical,
            TunnelPhase.CONNECTED to listOf(AccessNetwork.OUR_VPN, AccessNetwork.PHYSICAL),
            TunnelPhase.RECONNECTING to physical,
            TunnelPhase.STOPPING to physical,
            TunnelPhase.ERROR to physical,
        )
        val expectedRoutes = mapOf(
            DefaultNetwork.NOT_VPN to physicalRoutes,
            DefaultNetwork.OUR_VPN to physicalRoutes,
            DefaultNetwork.OTHER_VPN to physicalRoutes + mapOf(
                TunnelPhase.DISCONNECTED to otherVpn, TunnelPhase.ERROR to otherVpn,
            ),
            DefaultNetwork.UNKNOWN_VPN to physicalRoutes + (TunnelPhase.DISCONNECTED to otherVpn),
        )
        for (phase in TunnelPhase.entries) {
            for (defaultNetwork in DefaultNetwork.entries) {
                val expected = expectedRoutes.getValue(defaultNetwork).getValue(phase)
                assertEquals("$phase, default network: $defaultNetwork", expected,
                    accessNetworkOrder(TunnelStatus(phase), defaultNetwork, hasPhysical = true))
                assertEquals("$phase without physical, default network: $defaultNetwork", expected - AccessNetwork.PHYSICAL,
                    accessNetworkOrder(TunnelStatus(phase), defaultNetwork, hasPhysical = false))
                for (hasPhysical in listOf(true, false)) {
                    val whitelistRoutes = if (phase == TunnelPhase.ERROR) {
                        if (hasPhysical) expected else expected - AccessNetwork.PHYSICAL
                    } else listOf(AccessNetwork.OUR_VPN)
                    assertEquals(whitelistRoutes,
                        accessNetworkOrder(TunnelStatus(phase, path = TunnelPath.WHITELIST), defaultNetwork, hasPhysical))
                }
            }
        }
        for (error in WhitelistError.entries) {
            val status = TunnelStatus(TunnelPhase.RECONNECTING, path = TunnelPath.WHITELIST, whitelistError = error)
            assertEquals(physical, accessNetworkOrder(status, DefaultNetwork.OUR_VPN, hasPhysical = true))
            assertTrue(accessNetworkOrder(status, DefaultNetwork.OUR_VPN, hasPhysical = false).isEmpty())
        }
    }

    @Test fun accessNetworksFallBackOnceOnIoFailureAndKeepTheLastFailure() {
        val routes = listOf(AccessNetwork.OTHER_VPN, AccessNetwork.PHYSICAL)
        val attempts = mutableListOf<AccessNetwork>()
        val failure = IOException("private-host")
        val result = tryAccessNetworks(routes) { network, _ ->
            attempts += network
            if (network == AccessNetwork.OTHER_VPN) throw failure
            "response"
        }
        assertEquals("response", result)
        assertEquals(routes, attempts)
        attempts.clear()
        val physicalFailure = java.net.SocketException("private-physical-host")
        assertSame(physicalFailure, assertThrows(IOException::class.java) {
            tryAccessNetworks(routes) { network, _ ->
                attempts += network
                throw if (network == AccessNetwork.OTHER_VPN) failure else physicalFailure
            }
        })
        assertEquals(routes, attempts)
        assertEquals(R.string.other_vpn_active, AccessFailure("other_vpn_active").messageResource)
    }

    @Test fun accessNetworksDoNotRetryHttpResponsesOrNonIoFailures() {
        val routes = listOf(AccessNetwork.OTHER_VPN, AccessNetwork.PHYSICAL)
        for (status in listOf(200, 403)) {
            val attempts = mutableListOf<AccessNetwork>()
            assertEquals(status, tryAccessNetworks(routes) { network, responded ->
                attempts += network
                responded(status)
                status
            })
            assertEquals(listOf(AccessNetwork.OTHER_VPN), attempts)
            attempts.clear()
            val failure = IOException("private-response")
            assertSame(failure, assertThrows(IOException::class.java) {
                tryAccessNetworks(routes) { network, responded ->
                    attempts += network
                    responded(status)
                    throw failure
                }
            })
            assertEquals(listOf(AccessNetwork.OTHER_VPN), attempts)
        }
        var attempts = 0
        val failure = AccessFailure("access_revoked")
        assertSame(failure, assertThrows(AccessFailure::class.java) {
            tryAccessNetworks(routes) { _, _ -> attempts++; throw failure }
        })
        assertEquals(1, attempts)
    }

    @Test fun controllerEnrollmentAndRequestsIncludePlatformAndAppVersion() {
        val access = DeviceAccess("installation", "token", "invite")
        assertEquals(Json.parseToJsonElement("""{"invite_token":"invite","api_token":"token","installation_id":"installation","name":"Android Test phone","platform":"android","app_version":"${BuildConfig.VERSION_NAME}"}"""),
            enrollmentBody(access, "Test phone"))
        for ((path, token) in listOf("/v1/devices/enroll" to "", "/v1/catalog" to access.token)) {
            val connection = URI("https://controller.invalid$path").toURL().openConnection() as HttpsURLConnection
            connection.setAccessHeaders(token, "version")
            assertEquals(BuildConfig.VERSION_NAME, connection.getRequestProperty("X-Wayveil-App-Version"))
            assertEquals(if (path == "/v1/catalog") "android" else null, connection.getRequestProperty("X-Wayveil-Platform"))
            assertEquals(if (path == "/v1/catalog") "version" else null, connection.getRequestProperty("X-Wayveil-Entry-Version"))
            assertEquals(if (path == "/v1/catalog") "socks5-store-v1" else null, connection.getRequestProperty("X-Wayveil-Entry"))
            connection.disconnect()
        }
    }

    @Test fun accessRequestsAllowMoreTimeOnCellularNetworks() {
        assertEquals(15_000 to 20_000, accessRequestTimeouts(cellular = true))
        assertEquals(10_000 to 10_000, accessRequestTimeouts(cellular = false))
    }

    @Test fun catalogAndRoutingRequestsRetryTransportFailuresOnceAfterOneSecond() {
        for ((path, failure) in listOf("/v1/catalog" to java.net.SocketTimeoutException(),
            "/v1/routing-rules" to java.net.SocketException())) {
            var attempts = 0
            val waits = mutableListOf<Long>()
            val result = retryAccessGet("GET", path, wait = { waits += it }) {
                if (++attempts == 1) throw failure
                "response"
            }
            assertEquals("response", result)
            assertEquals(2, attempts)
            assertEquals(listOf(1_000L), waits)
        }
    }

    @Test fun controllerGetRetriesOnlyOnceAndPostDoesNotRetry() {
        for (method in listOf("GET", "POST")) {
            var attempts = 0
            val waits = mutableListOf<Long>()
            val failure = java.net.SocketTimeoutException()
            assertSame(failure, assertThrows(java.net.SocketTimeoutException::class.java) {
                retryAccessGet(method, if (method == "GET") "/v1/catalog" else "/v1/devices/enroll", wait = { waits += it }) {
                    attempts++
                    throw failure
                }
            })
            assertEquals(if (method == "GET") 2 else 1, attempts)
            assertEquals(if (method == "GET") listOf(1_000L) else emptyList<Long>(), waits)
        }
    }

    @Test fun accessRequestRecordsOnlyRouteStatusTimingAndMachineErrors() {
        var now = 100L
        val events = mutableListOf<HealthEvent>()
        val response = traceAccessRequest("GET", "/v1/catalog?token=private-token#private-invitation", { "vpn" },
            { now }, events::add) { status ->
            now += 25
            status(200)
            "private-response"
        }
        assertEquals("private-response", response)
        assertEquals(HealthEvent("access.request", attributes = mapOf(
            "http.method" to "GET", "http.route" to "/v1/catalog", "duration_ms" to 25L,
            "network.type" to "vpn", "http.status" to 200,
        )), events.single())
        val failure = java.io.IOException("private-token private-password https://private.example/profile")
        assertSame(failure, assertThrows(java.io.IOException::class.java) {
            traceAccessRequest("POST", "/v1/devices/enroll?invite=private-invitation", { "cellular" },
                { now }, events::add) {
                now += 5000
                throw failure
            }
        })
        val event = events.last()
        assertEquals(Severity.WARN, event.severity)
        assertEquals("java.io.IOException", event.attributes["error.code"])
        assertEquals(5000L, event.attributes["duration_ms"])
        assertEquals("cellular", event.attributes["network.type"])
        assertFalse(event.attributes.toString().contains("private"))
        assertFalse(event.attributes.containsKey("http.status"))
        assertEquals("access_revoked", AccessFailure("access_revoked").telemetryErrorCode())
        var network = "vpn"
        assertThrows(IOException::class.java) {
            traceAccessRequest("GET", "/v1/catalog", { network }, { now }, events::add) { status ->
                status(200)
                // A VPN read failure can happen after headers; the physical fallback has no response yet.
                status(null)
                network = "wifi"
                throw IOException("private-physical-endpoint")
            }
        }
        assertEquals("wifi", events.last().attributes["network.type"])
        assertFalse(events.last().attributes.containsKey("http.status"))
    }

    @Test fun accessRequestKeepsHttpFailureStatusWithoutLocalizedText() {
        val events = mutableListOf<HealthEvent>()
        val failure = assertThrows(AccessFailure::class.java) {
            traceAccessRequest("GET", "/v1/catalog", { "wifi" }, { 10L }, events::add) { status ->
                status(403)
                throw AccessFailure("access_revoked")
            }
        }
        assertEquals("access_revoked", failure.code)
        assertEquals(403, events.single().attributes["http.status"])
        assertEquals("access_revoked", events.single().attributes["error.code"])
        assertEquals(Severity.WARN, events.single().severity)
    }

    private val profile = ConnectionProfile("Personal server", "vpn.example.com", 46219, "secret@+:/", "obfs-secret", "vpn.example.com", "")

    private val endpoints = Json.parseToJsonElement("""
        [
          {"id":"hysteria2","kind":"hysteria2","server":"vpn.example.com","server_port":46219,"server_name":"vpn.example.com","password":"ticket","obfs_password":"obfs-secret","certificate":""},
          {"id":"tcp","kind":"vless_xhttp","server":"vpn.example.com","server_port":443,"server_name":"vpn.example.com","public_key":"key","short_id":"01","fingerprint":"firefox","flow":"","mux":true,"uuid":"device-uuid","path":"/connect","mode":"auto"}
        ]
    """).jsonArray

    private val routingFixtures get() = File(checkNotNull(System.getProperty("routingTestdataDir")))

    @Test fun quickSettingsTileShowsEveryTunnelPhase() {
        assertEquals(Tile.STATE_ACTIVE to R.string.connecting, tileAppearance(TunnelPhase.CONNECTING))
        assertEquals(Tile.STATE_ACTIVE to R.string.tile_on, tileAppearance(TunnelPhase.CONNECTED))
        assertEquals(Tile.STATE_ACTIVE to R.string.reconnecting, tileAppearance(TunnelPhase.RECONNECTING))
        assertEquals(Tile.STATE_INACTIVE to R.string.tile_off, tileAppearance(TunnelPhase.DISCONNECTED))
        assertEquals(Tile.STATE_INACTIVE to R.string.tile_off, tileAppearance(TunnelPhase.ERROR))
        assertEquals(Tile.STATE_INACTIVE to R.string.stopping, tileAppearance(TunnelPhase.STOPPING))
    }

    @Test fun validatesAllSharedRoutingDocuments() {
        validateRoutingFixtures("documents", RoutingRules::parseDocument)
    }

    @Test fun validatesAllSharedRoutingOverrides() {
        validateRoutingFixtures("overrides", RoutingRules::parseOverrides)
    }

    private fun validateRoutingFixtures(directory: String, parse: (String) -> Any) {
        for (valid in listOf(true, false)) {
            val files = checkNotNull(File(routingFixtures, "$directory/${if (valid) "valid" else "invalid"}").listFiles())
                .filter { it.extension == "json" }
            assertTrue("Missing routing fixtures: $directory", files.isNotEmpty())
            files.forEach { file ->
                if (valid) parse(file.readText(Charsets.UTF_8))
                else {
                    val failure = assertThrows(file.name, RoutingFailure::class.java) { parse(file.readText(Charsets.UTF_8)) }
                    assertEquals(file.name, File(file.parentFile, "${file.nameWithoutExtension}.error").readText().trim(), failure.code)
                }
            }
        }
    }

    @Test fun normalizesAllSharedRoutingInputs() {
        Json.parseToJsonElement(File(routingFixtures, "input.json").readText()).jsonArray.forEach { item ->
            val fixture = item.jsonObject
            val name = fixture.getValue("name").jsonPrimitive.content
            val input = fixture.getValue("input").jsonPrimitive.content
            val expected = fixture.getValue("expected")
            if (expected == JsonNull) {
                val failure = assertThrows(name, RoutingFailure::class.java) { RoutingRules.normalizeInput(input) }
                assertEquals(name, "invalid_domain", failure.code)
            } else assertEquals(name, expected.jsonPrimitive.content, RoutingRules.normalizeInput(input))
        }
    }

    @Test fun mergesAllSharedRoutingRules() {
        Json.parseToJsonElement(File(routingFixtures, "merge.json").readText()).jsonArray.forEach { item ->
            val fixture = item.jsonObject
            val actual = RoutingRules.merge(
                RoutingRules.parseDocument(fixture.getValue("base").toString()),
                RoutingRules.parseOverrides(fixture.getValue("overrides").toString())
            )
            val expected = fixture.getValue("expected").jsonObject
            assertEquals(expected.keys, actual.keys)
            expected.forEach { (key, entries) ->
                assertEquals(fixture.getValue("name").jsonPrimitive.content, entries.jsonArray.toSet(), actual.getValue(key).jsonArray.toSet())
                assertEquals(actual.getValue(key).jsonArray.toSet().size, actual.getValue(key).jsonArray.size)
            }
        }
    }

    @Test fun importsHysteriaCredentialsWithoutChangingPercentEncoding() {
        val value = ConnectionProfile.parse("hy2://secret%40%2B%3A%2F@vpn.example.com:46219?obfs=salamander&obfs-password=obfs-secret&sni=vpn.example.com#Personal%20server")
        assertEquals(profile.password, value.password)
        assertEquals(profile.port, value.port)
        assertEquals(profile.name, value.name)
        assertEquals(profile.obfsPassword, value.obfsPassword)
    }

    @Test fun importsWayveilLinksAndRoundTripsTheStoredProfile() {
        val data = Base64.getUrlEncoder().withoutPadding().encodeToString(profile.toJson().toByteArray())
        val value = ConnectionProfile.parse("wayveil://profile?data=$data")
        assertEquals(profile.toJson(), value.toJson())
    }

    @Test fun exportLinksRoundTripEveryProfileField() {
        val plain = ConnectionProfile("My profile", "vpn.example.com", 443, "secret", "", "vpn.example.com", "")
        val salamander = ConnectionProfile("Мой сервер", "vpn.example.com", 46219, "secret@+:/", "obfs-secret", "tls.example.com", certificate)
        for (original in listOf(plain, salamander)) {
            val link = original.exportLink()
            assertTrue(link.startsWith("wayveil://profile?data="))
            assertTrue(link.substringAfter("data=").none { it in "=+/" })
            assertEquals(original.toJson(), ConnectionProfile.parse(link).toJson())
        }
    }

    @Test fun exportsTheSameFixedLinkAsIos() {
        val fixed = ConnectionProfile("My profile", "vpn.example.com", 443, "secret", "", "vpn.example.com", "")
        val iosLink = "wayveil://profile?data=eyJ2ZXJzaW9uIjoxLCJuYW1lIjoiTXkgcHJvZmlsZSIsInNlcnZlciI6InZwbi5leGFtcGxlLmNvbSIsInNlcnZlcl9wb3J0Ijo0NDMsInBhc3N3b3JkIjoic2VjcmV0Iiwib2Jmc19wYXNzd29yZCI6IiIsInNlcnZlcl9uYW1lIjoidnBuLmV4YW1wbGUuY29tIiwiY2VydGlmaWNhdGUiOiIifQ"
        assertEquals(iosLink, fixed.exportLink())
        assertEquals(fixed.toJson(), ConnectionProfile.parse(iosLink).toJson())
    }

    @Test fun exportQrFitsCertificatesFallsBackToLAndReportsOversizeLinks() {
        val withCertificate = ConnectionProfile("Мой сервер", "vpn.example.com", 46219, "secret@+:/", "obfs-secret", "tls.example.com", certificate)
        assertNotNull(profileQrCode(withCertificate.exportLink()))
        assertNotNull(profileQrCode("wayveil://profile?data=" + "a".repeat(2500)))
        assertNull(profileQrCode("wayveil://profile?data=" + "a".repeat(4000)))
    }

    @Test fun rejectsInsecureTlsAndUnsupportedCertificateFingerprints() {
        listOf("?insecure=1", "?pinSHA256=deadbeef", "?obfs=gecko", "?obfs=salamander").forEach { query ->
            assertThrows(ProfileError::class.java) { ConnectionProfile.parse("hy2://password@vpn.example.com$query") }
        }
    }

    @Test fun rejectsMalformedProfilesWithoutExposingCredentialsInErrors() {
        val secret = "do-not-include-this-in-errors"
        val invalid = profile.toJson().replace("\"server_port\":46219", "\"server_port\":0").replace(profile.password, secret)
        val error = assertThrows(ProfileError::class.java) { ConnectionProfile.parse(invalid) }
        assertFalse(error.message.orEmpty().contains(secret))
        assertThrows(ProfileError::class.java) { ConnectionProfile.parse("x".repeat(ConnectionProfile.MAX_LENGTH + 1)) }
    }

    @Test fun coreConfigurationPreservesTheProfileAndIncludesBaseRulesWithPersonalOverrides() {
        val store = RoutingRulesStore(bundledRoutingRules, { null }, {}, { null }, {})
        val baseSuffixes = setOf("ru", "su", "xn--p1ai", "yandex.net", "yastatic.net", "vk.com", "userapi.com", "yandexcloud.net",
            "emias.info", "sypexgeo.net")
        assertEquals(baseSuffixes, store.rules().getValue("direct_suffix").jsonArray.map { it.jsonPrimitive.content }.toSet())
        store.add("bank.example", direct = true)
        store.add("news.example.ru", direct = false)
        val rules = store.rules()
        assertEquals(baseSuffixes + "bank.example", rules.getValue("direct_suffix").jsonArray.map { it.jsonPrimitive.content }.toSet())
        assertEquals(listOf(JsonPrimitive("news.example.ru")), rules.getValue("proxy_suffix").jsonArray)
        assertTrue(rules.getValue("direct_domain").jsonArray.isEmpty())
        val config = Json.parseToJsonElement(TunnelConfig.create(profile, rules)).jsonObject
        assertEquals(Json.parseToJsonElement(profile.toJson()), config.getValue("profile"))
        assertEquals("RUSSIAN_DIRECT", config.getValue("routing").jsonPrimitive.content)
        assertEquals(setOf("profile", "routing", "rules", "whitelist_mode"), config.keys)
        assertFalse(config.getValue("whitelist_mode").jsonPrimitive.boolean)
        assertEquals(rules, config.getValue("rules"))
        assertEquals(config.toString(), TunnelConfig.create(profile, rules, JsonArray(emptyList()), "tcp"))
        val withEndpoints = Json.parseToJsonElement(TunnelConfig.create(profile, rules, endpoints, "tcp")).jsonObject
        assertEquals(JsonObject(config + mapOf("endpoints" to endpoints, "preferred_endpoint" to JsonPrimitive("tcp"))), withEndpoints)
        val cdn = buildJsonObject { put("id", "cdn"); put("kind", "vless_xhttp_cdn"); put("server", "edge.example.ru") }
        val udp = endpoints.first().jsonObject
        val dualStack = listOf("relay.test.v6" to "2001:db8::7", "hysteria2.v4" to "192.0.2.5",
            "hysteria2.v6" to "2001:db8::5", "relay.test" to "192.0.2.7").associate { (id, server) ->
            id to JsonObject(udp + mapOf("id" to JsonPrimitive(id), "server" to JsonPrimitive(server)))
        }
        val tcp = endpoints.last().jsonObject
        val tcpV6 = JsonObject(tcp + mapOf("id" to JsonPrimitive("tcp-v6"), "server" to JsonPrimitive("2001:db8::5")))
        val catalogEndpoints = JsonArray(listOf(cdn, tcp, tcpV6) + dualStack.values)
        fun ordered(preferred: String, ipv6: Boolean) =
            Json.parseToJsonElement(TunnelConfig.create(profile, rules, catalogEndpoints, preferred, hasIPv6Route = ipv6)).jsonObject
        val direct = ordered("tcp", ipv6 = true)
        assertFalse(direct.getValue("whitelist_mode").jsonPrimitive.boolean)
        assertFalse("preferred_endpoint" in direct)
        val ipv6Routes = listOf(dualStack.getValue("hysteria2.v6"), dualStack.getValue("relay.test.v6"), tcpV6)
        val ipv4Routes = listOf(dualStack.getValue("hysteria2.v4"), tcp, dualStack.getValue("relay.test"))
        assertEquals(JsonArray(ipv6Routes + ipv4Routes + cdn), direct.getValue("endpoints"))
        assertEquals(direct, ordered("relay.test.v6", ipv6 = true))
        assertEquals(direct, ordered("tcp-v6", ipv6 = true))
        val ipv4 = ordered("tcp", ipv6 = false)
        assertEquals(JsonArray(ipv4Routes + ipv6Routes + cdn), ipv4.getValue("endpoints"))
        assertEquals(JsonPrimitive("tcp"), ipv4.getValue("preferred_endpoint"))
        fun ranked(endpoint: JsonObject, tier: Int) = JsonObject(endpoint + ("route_tier" to JsonPrimitive(tier)))
        val directV6 = ranked(dualStack.getValue("hysteria2.v6"), 1)
        val directTcpV6 = ranked(tcpV6, 1)
        val relayV6 = ranked(dualStack.getValue("relay.test.v6"), 2)
        val directV4 = ranked(dualStack.getValue("hysteria2.v4"), 3)
        val relayV4 = ranked(dualStack.getValue("relay.test"), 4)
        val rankedCatalog = JsonArray(listOf(directV6, relayV6, directTcpV6, directV4, relayV4))
        fun rankedConfig(ipv6: Boolean) = Json.parseToJsonElement(TunnelConfig.create(
            profile, rules, rankedCatalog, "relay.test", hasIPv6Route = ipv6
        )).jsonObject
        assertEquals(JsonArray(listOf(directV6, directTcpV6, relayV6, directV4, relayV4)),
            rankedConfig(true).getValue("endpoints"))
        assertEquals(JsonArray(listOf(directV4, relayV4)), rankedConfig(false).getValue("endpoints"))
        assertFalse("preferred_endpoint" in rankedConfig(true))
        assertFalse("preferred_endpoint" in rankedConfig(false))
        val attempts = TunnelConfig.attempts(profile, rules, rankedCatalog, "missing",
            whitelistMode = false, hasIPv6Route = true)
        assertEquals(listOf(listOf(directV6, directTcpV6), listOf(relayV6), listOf(directV4), listOf(relayV4)),
            attempts.map { Json.parseToJsonElement(it).jsonObject.getValue("endpoints").jsonArray.toList() })
        val isp = ranked(JsonObject(tcp + mapOf("id" to JsonPrimitive("isp.1.tcp"), "entry_socks5" to buildJsonObject {})), 4)
        val catalog = JsonArray(listOf(directV6, directV4, isp))
        val saved = mutableMapOf<String, String>()
        val prefs = EndpointPreferences({ "wifi" }, saved::get) { key, value -> saved[key] = value }
        prefs.remember("gb", "cellular", "isp.1.tcp", "vless_reality", 1000, catalog)
        fun plan(network: String, now: Long) = TunnelConfig.attempts(profile, rules, catalog,
            prefs.startEndpoint("gb", network, catalog, now), false, true).map { Json.parseToJsonElement(it).jsonObject }
        val cold = plan("wifi", 2000)
        assertEquals(listOf(JsonArray(listOf(directV6, directV4)), catalog), cold.map { it.getValue("endpoints") })
        assertEquals(listOf(true, false), cold.map { "parallel_start" in it })
        assertEquals(listOf(false, true), cold.map { "entry_fallback" in it })
        val warm = plan("cellular", 2000)
        assertEquals(cold.first(), warm.first())
        assertEquals("isp.1.tcp", warm.last().getValue("preferred_endpoint").jsonPrimitive.content)
        assertTrue("entry_fallback" in warm.last())
        val mixed = TunnelConfig.attempts(profile, rules, JsonArray(listOf(directV4, relayV4, isp)),
            "isp.1.tcp", false, false).map { Json.parseToJsonElement(it).jsonObject }
        assertEquals(listOf(listOf(directV4), listOf(relayV4), listOf(directV4, isp)),
            mixed.map { it.getValue("endpoints").jsonArray.toList() })
        assertEquals(cold, plan("cellular", 1000 + DIRECT_RETRY_INTERVAL))
        assertNull(prefs.startEndpoint("gb", "cellular", rankedCatalog, 2000))
        val whitelist = Json.parseToJsonElement(
            TunnelConfig.create(profile, rules, catalogEndpoints, "cdn", whitelistMode = true, hasIPv6Route = true)
        ).jsonObject
        assertTrue(whitelist.getValue("whitelist_mode").jsonPrimitive.boolean)
        assertEquals("cdn", whitelist.getValue("preferred_endpoint").jsonPrimitive.content)
        assertFalse("preferred_endpoint" in Json.parseToJsonElement(
            TunnelConfig.create(profile, rules, endpoints, "tcp", whitelistMode = true)).jsonObject)
    }

    @Test fun workingEndpointIsSavedForTheNetworkCapturedBeforeTheCheck() {
        var network = "wifi"
        val saved = mutableMapOf<String, String>()
        val preferences = EndpointPreferences({ network }, saved::get) { key, id -> saved[key] = id }
        val networkKey = preferences.captureNetworkKey()

        network = "cellular:25001"
        preferences.remember("node", networkKey, "tcp", "vless_xhttp", 1000L)

        assertEquals(mapOf("node/wifi" to "tcp"), saved)
        assertEquals("tcp", preferences.preferred("node", networkKey))
        assertNull(preferences.preferred("node", preferences.captureNetworkKey()))
    }

    @Test fun endpointPreferenceUsesTheSameKeyAndWritesOnlyChangesOnTheSameNetwork() {
        val saved = mutableMapOf("node/wifi" to "hysteria")
        var writes = 0
        val preferences = EndpointPreferences({ "wifi" }, saved::get) { key, id -> saved[key] = id; writes++ }
        val networkKey = preferences.captureNetworkKey()
        assertEquals("hysteria", preferences.preferred("node", networkKey))

        preferences.remember("node", networkKey, "tcp", "vless_reality", 1000L)
        preferences.remember("node", networkKey, "tcp", "vless_reality", 2000L)

        assertEquals(mapOf("node/wifi" to "tcp"), saved)
        assertEquals("tcp", preferences.preferred("node", networkKey))
        assertEquals(1, writes)
    }

    @Test fun whitelistModeIsRememberedPerNetworkForSixHoursAndDoesNotReplaceDirectPreferences() {
        val saved = mutableMapOf<String, String>()
        val preferences = EndpointPreferences({ "wifi" }, saved::get) { key, value -> saved[key] = value }
        preferences.remember("node", "wifi", "tcp", "vless_xhttp", 1000L)
        preferences.remember("node", "wifi", "cdn", "vless_xhttp_cdn", 2000L)
        preferences.rememberPath("wifi", whitelist = true, 2000L)
        val restored = EndpointPreferences({ "wifi" }, saved::get) { key, value -> saved[key] = value }
        assertEquals("tcp", restored.preferred("node", "wifi"))
        assertNull(restored.lastUdpAttempt("node", "wifi"))
        assertTrue(restored.rememberedWhitelist("wifi", 2000L))
        assertTrue(restored.rememberedWhitelist("wifi", 2000L + UDP_RETRY_INTERVAL - 1))
        assertFalse(restored.rememberedWhitelist("wifi", 2000L + UDP_RETRY_INTERVAL))
        assertFalse(restored.rememberedWhitelist("wifi", 1999L))
        assertFalse(restored.rememberedWhitelist("cellular:25001", 3000L))
        restored.rememberPath("wifi", whitelist = false, 3000L)
        assertFalse(restored.rememberedWhitelist("wifi", 3000L))
    }

    @Test fun udpRetryRequiresTcpAHysteriaEndpointAndSixHoursSinceTheLastAttempt() {
        val now = 50_000_000L
        val sixHours = 21_600_000L
        assertFalse(shouldRetryUdp("hysteria2", true, null, now))
        assertFalse(shouldRetryUdp("vless_reality", false, null, now))
        assertFalse(shouldRetryUdp("vless_reality", true, now - sixHours + 1, now))
        assertTrue(shouldRetryUdp("vless_reality", true, now - sixHours - 1, now))
        assertTrue(shouldRetryUdp("vless_xhttp", true, null, now))
        assertTrue(shouldRetryUdp("vless_xhttp", true, now - sixHours, now))
    }

    @Test fun tcpFallbackUsesReachableCandidatesFromTheRunningCoreInCatalogOrder() {
        val catalog = Json.parseToJsonElement("""
            [{"id":"hy","kind":"hysteria2"},
             {"id":"reality-v6","kind":"vless_reality","server":"2001:db8::1"},
             {"id":"reality","kind":"vless_reality","server":"192.0.2.1"},
             {"id":"cdn","kind":"vless_xhttp_cdn"},
             {"id":"xhttp","kind":"vless_xhttp"}]
        """).jsonArray
        val hy = catalog.first().jsonObject
        assertEquals(listOf("reality", "xhttp"), tcpFallbackEndpoints(hy, catalog, false))
        assertEquals(listOf("reality-v6", "reality", "xhttp"), tcpFallbackEndpoints(hy, catalog, true))
        assertEquals(listOf("xhttp"), tcpFallbackEndpoints(catalog[2].jsonObject, catalog, false))
        assertEquals(listOf("reality"), tcpFallbackEndpoints(catalog[4].jsonObject, catalog, false))
        assertTrue(tcpFallbackEndpoints(catalog[3].jsonObject, catalog, true).isEmpty())
        assertTrue(tcpFallbackEndpoints(null, catalog, true).isEmpty())
        val tiered = JsonArray(catalog.mapIndexed { i, point ->
            JsonObject(point.jsonObject + ("route_tier" to JsonPrimitive(if (i == 1) 1 else 3)))
        })
        assertEquals(listOf("reality", "xhttp"), tcpFallbackEndpoints(tiered.first().jsonObject, tiered, true))
        assertTrue(tcpFallbackEndpoints(tiered[1].jsonObject, tiered, true).isEmpty())
        assertEquals(listOf("xhttp"), tcpFallbackEndpoints(tiered[2].jsonObject, tiered, true))
    }

    @Test fun udpAttemptTimeIsStoredPerNodeAndNetworkWithoutReplacingThePreferredEndpoint() {
        val saved = mutableMapOf<String, String>()
        val preferences = EndpointPreferences({ "wifi" }, saved::get) { key, value -> saved[key] = value }
        assertNull(preferences.lastUdpAttempt("node-one", "wifi"))
        preferences.remember("node-one", "wifi", "tcp", "vless_reality", 1000L)
        assertNull(preferences.lastUdpAttempt("node-one", "wifi"))
        preferences.recordUdpAttempt("node-one", "wifi", 1000L)
        assertEquals(1000L, preferences.lastUdpAttempt("node-one", "wifi"))
        assertFalse(shouldRetryUdp("vless_reality", true, preferences.lastUdpAttempt("node-one", "wifi"), 31_000L))
        assertFalse(shouldRetryUdp("vless_reality", true, preferences.lastUdpAttempt("node-one", "wifi"), 1000L + UDP_RETRY_INTERVAL - 1))

        preferences.remember("node-one", "wifi", "tcp", "vless_reality", 31_000L)
        assertEquals(1000L, preferences.lastUdpAttempt("node-one", "wifi"))
        assertTrue(shouldRetryUdp("vless_reality", true, preferences.lastUdpAttempt("node-one", "wifi"), 1000L + UDP_RETRY_INTERVAL))

        preferences.remember("node-two", "wifi", "hysteria", "hysteria2", 3000L)
        assertNull(preferences.lastUdpAttempt("node-two", "wifi"))

        preferences.recordUdpAttempt("node-one", "wifi", 1000L)
        preferences.recordUdpAttempt("node-one", "cellular:25001", 2000L)
        preferences.recordUdpAttempt("node-two", "wifi", 3000L)

        val restored = EndpointPreferences({ "wifi" }, saved::get) { key, value -> saved[key] = value }
        assertEquals(1000L, restored.lastUdpAttempt("node-one", "wifi"))
        assertEquals(2000L, restored.lastUdpAttempt("node-one", "cellular:25001"))
        assertEquals(3000L, restored.lastUdpAttempt("node-two", "wifi"))
        assertNull(restored.lastUdpAttempt("node-two", "cellular:25001"))
        assertEquals("tcp", restored.preferred("node-one", "wifi"))

        saved["node-one/wifi/udp_attempt"] = "not-a-number"
        assertNull(restored.lastUdpAttempt("node-one", "wifi"))
    }

    @Test fun liveReturnToHysteriaWaitsForAQuietIntervalAndRecordsOnlyTheSwitch() {
        val saved = mutableMapOf<String, String>()
        val preferences = EndpointPreferences({ "wifi" }, saved::get) { key, value -> saved[key] = value }
        val busy = TrafficGrowth(rxBytes = 16_284, txBytes = 100)
        val quiet = TrafficGrowth(rxBytes = 16_283, txBytes = 100)
        assertNull(preferences.takeUdpRetry("node", "wifi", "vless_xhttp", endpoints, busy, 1000L))
        assertNull(preferences.takeUdpRetry("node", "wifi", "vless_xhttp", endpoints, TrafficGrowth(40_000, 2_000), 1000L))
        assertNull(preferences.takeUdpRetry("node", "wifi", "vless_xhttp", endpoints, null, 1000L))
        assertNull(preferences.lastUdpAttempt("node", "wifi"))
        assertEquals(listOf("hysteria2"), preferences.takeUdpRetry("node", "wifi", "vless_xhttp", endpoints, quiet, 1000L))
        assertEquals(1000L, preferences.lastUdpAttempt("node", "wifi"))
        assertNull(preferences.takeUdpRetry("node", "wifi", "vless_xhttp", endpoints, quiet, 1000L + UDP_RETRY_INTERVAL - 1))
        val dualStack = Json.parseToJsonElement("""[
            {"id":"hysteria2.v6","kind":"hysteria2"},{"id":"hysteria2.v4","kind":"hysteria2"},
            {"id":"tcp","kind":"vless_reality"},{"id":"relay.test","kind":"hysteria2"}
        ]""").jsonArray
        assertEquals(listOf("hysteria2.v6", "hysteria2.v4"),
            preferences.takeUdpRetry("node", "wifi", "vless_xhttp", dualStack, quiet, 1000L + UDP_RETRY_INTERVAL))
        assertNull(preferences.takeUdpRetry("node", "wifi", "vless_xhttp", dualStack, quiet, 1001L + UDP_RETRY_INTERVAL))
        assertNull(preferences.takeUdpRetry("node", "wifi", "hysteria2", endpoints, quiet, 1000L + 2 * UDP_RETRY_INTERVAL))
    }

    @Test fun aRunOfHysteriaReportsItsLengthResultAndPauseStepOnceWhenItEnds() {
        val saved = mutableMapOf<String, String>()
        val preferences = EndpointPreferences({ "wifi" }, saved::get) { key, value -> saved[key] = value }
        val minute = 60_000L
        var now = 1_000_000L
        fun run(lived: Long, end: String = "vless_xhttp"): UdpRunEnd? {
            assertNull(preferences.remember("node", "wifi", "tcp", "vless_xhttp", now, endpoints))
            assertNull(preferences.remember("node", "wifi", "hysteria2", "hysteria2", now, endpoints))
            assertNull(preferences.remember("node", "wifi", "hysteria2", "hysteria2", now + lived / 2, endpoints))
            now += lived
            return preferences.remember("node", "wifi", if (end == "vless_xhttp") "tcp" else "cdn", end, now, endpoints)
        }
        assertEquals(UdpRunEnd(29 * minute, 1), run(29 * minute))
        assertEquals("failed", UdpRunEnd(30 * minute - 1, 1).result)
        // TCP seen again after the run ended reports nothing.
        assertNull(preferences.remember("node", "wifi", "tcp", "vless_xhttp", now, endpoints))
        assertEquals(UdpRunEnd(10 * minute, 2), run(10 * minute, end = "vless_xhttp_cdn"))
        val kept = run(30 * minute)
        assertEquals(UdpRunEnd(30 * minute, 2), kept)
        assertEquals("kept", kept?.result)
        val proven = run(60 * minute)
        assertEquals(UdpRunEnd(60 * minute, 0), proven)
        assertEquals("proven", proven?.result)
        // Without the catalog's endpoints no run is followed.
        assertNull(preferences.remember("node", "wifi", "hysteria2", "hysteria2", now))
        assertNull(preferences.remember("node", "wifi", "tcp", "vless_xhttp", now + minute))
    }

    @Test fun failedReturnsToHysteriaRaiseThePausePerNodeAndNetworkAndAnHourResetsIt() {
        val saved = mutableMapOf<String, String>()
        val preferences = EndpointPreferences({ "wifi" }, saved::get) { key, value -> saved[key] = value }
        val minute = 60_000L
        var now = 1_000_000L
        // Health checks see Hysteria2 every minute until the run ends on [end] after [lived].
        fun run(lived: Long, node: String = "node", network: String = "wifi", store: EndpointPreferences = preferences,
            end: String = "vless_xhttp") {
            store.remember(node, network, "tcp", "vless_xhttp", now, endpoints)
            val start = now
            while (now < start + lived) {
                store.remember(node, network, "hysteria2", "hysteria2", now, endpoints)
                now += minute
            }
            now = start + lived
            store.remember(node, network, if (end == "vless_xhttp") "tcp" else "cdn", end, now, endpoints)
            now += minute
        }
        assertEquals(30 * minute, UDP_RUN_FAILED_BEFORE)
        assertEquals(60 * minute, UDP_RUN_PROVEN_AFTER)
        assertEquals(6 * 60 * minute, UDP_RETRY_INTERVAL)
        assertEquals(0, preferences.udpRetryLevel("node", "wifi"))
        val steps = listOf(24 * 60 * minute, 3 * 24 * 60 * minute, 7 * 24 * 60 * minute, 7 * 24 * 60 * minute)
        for ((index, pause) in steps.withIndex()) {
            run(29 * minute)
            assertEquals(pause, udpRetryInterval(preferences.udpRetryLevel("node", "wifi")))
            assertEquals(minOf(index + 1, 3), preferences.udpRetryLevel("node", "wifi"))
        }
        assertEquals(0, preferences.udpRetryLevel("node", "cellular:25001"))
        assertEquals(0, preferences.udpRetryLevel("other-node", "wifi"))

        // The pause runs from the failure, even when the last recorded attempt is older.
        val failedAt = now - minute
        assertTrue(preferences.udpPaused("node", "wifi", failedAt + steps.last() - 1))
        assertFalse(preferences.udpPaused("node", "wifi", failedAt + steps.last()))
        assertNull(preferences.takeUdpRetry("node", "wifi", "vless_xhttp", endpoints, TrafficGrowth(0, 0), failedAt + steps.last() - 1))
        assertEquals(listOf("hysteria2"), preferences.takeUdpRetry("node", "wifi", "vless_xhttp", endpoints, TrafficGrowth(0, 0), failedAt + steps.last()))

        run(45 * minute)
        run(59 * minute)
        assertEquals(3, preferences.udpRetryLevel("node", "wifi"))
        val restored = EndpointPreferences({ "wifi" }, saved::get) { key, value -> saved[key] = value }
        assertEquals(3, restored.udpRetryLevel("node", "wifi"))
        // The last sighting at 59 minutes, the fallback at 60: the run lasted an hour.
        run(60 * minute, store = restored)
        assertEquals(0, restored.udpRetryLevel("node", "wifi"))
        run(30 * minute, store = restored)
        assertEquals(0, restored.udpRetryLevel("node", "wifi"))
        // A restart that ends on the CDN is a failed return too.
        run(10 * minute, store = restored, end = "vless_xhttp_cdn")
        assertEquals(1, restored.udpRetryLevel("node", "wifi"))
        assertTrue(restored.udpPaused("node", "wifi", now))

        fun startRun(store: EndpointPreferences, core: Long = 0) {
            store.remember("node", "wifi", "tcp", "vless_xhttp", now, endpoints, core)
            store.remember("node", "wifi", "hysteria2", "hysteria2", now, endpoints, core)
        }
        // The phone sleeps through the checks: sightings at 5 and 40 minutes and a fall at 45 leave the step.
        var start = now
        startRun(restored)
        restored.remember("node", "wifi", "hysteria2", "hysteria2", start + 5 * minute, endpoints)
        restored.remember("node", "wifi", "hysteria2", "hysteria2", start + 40 * minute, endpoints)
        restored.remember("node", "wifi", "tcp", "vless_xhttp", start + 45 * minute, endpoints)
        assertEquals(1, restored.udpRetryLevel("node", "wifi"))
        // A run of 40 minutes, then the VPN stops and starts again: the new run is not 60 minutes old 20 minutes later.
        now = start + 46 * minute
        start = now
        startRun(restored)
        restored.remember("node", "wifi", "hysteria2", "hysteria2", start + 40 * minute, endpoints)
        val stopped = EndpointPreferences({ "wifi" }, saved::get) { key, value -> saved[key] = value }
        stopped.remember("node", "wifi", "hysteria2", "hysteria2", start + 41 * minute, endpoints)
        stopped.remember("node", "wifi", "hysteria2", "hysteria2", start + 60 * minute, endpoints)
        stopped.remember("node", "wifi", "tcp", "vless_xhttp", start + 61 * minute, endpoints)
        assertEquals(1, stopped.udpRetryLevel("node", "wifi"))
        // A restart onto another core ends the run without an outcome.
        now = start + 62 * minute
        startRun(stopped, core = 1)
        stopped.remember("node", "wifi", "tcp", "vless_xhttp", now + 10 * minute, endpoints, core = 2)
        assertEquals(1, stopped.udpRetryLevel("node", "wifi"))
        // An hour of Hysteria2 on one core resets the step while it still runs.
        now += 11 * minute
        startRun(stopped, core = 3)
        stopped.remember("node", "wifi", "hysteria2", "hysteria2", now + 59 * minute, endpoints, core = 3)
        assertEquals(1, stopped.udpRetryLevel("node", "wifi"))
        stopped.remember("node", "wifi", "hysteria2", "hysteria2", now + 60 * minute, endpoints, core = 3)
        assertEquals(0, stopped.udpRetryLevel("node", "wifi"))
        now += 61 * minute
        // A short return from REALITY raises the step as well.
        val withReality = JsonArray(listOf(endpoints[0],
            buildJsonObject { put("id", "reality"); put("kind", "vless_reality") }, endpoints[1]))
        stopped.remember("node", "wifi", "reality", "vless_reality", now, withReality, core = 6)
        stopped.remember("node", "wifi", "hysteria2", "hysteria2", now, withReality, core = 6)
        stopped.remember("node", "wifi", "reality", "vless_reality", now + 10 * minute, withReality, core = 6)
        assertEquals(1, stopped.udpRetryLevel("node", "wifi"))
        // A core replaced under Hysteria2 starts the next run from zero: its own hour resets the step.
        now += 11 * minute
        startRun(stopped, core = 7)
        stopped.remember("node", "wifi", "hysteria2", "hysteria2", now + 40 * minute, endpoints, core = 7)
        stopped.remember("node", "wifi", "hysteria2", "hysteria2", now + 41 * minute, endpoints, core = 8)
        stopped.remember("node", "wifi", "hysteria2", "hysteria2", now + 100 * minute, endpoints, core = 8)
        assertEquals(1, stopped.udpRetryLevel("node", "wifi"))
        stopped.remember("node", "wifi", "hysteria2", "hysteria2", now + 101 * minute, endpoints, core = 8)
        assertEquals(0, stopped.udpRetryLevel("node", "wifi"))
        now += 102 * minute
        // A run past its hour stays open: a core replaced after it starts the next run, whose early fall counts.
        startRun(stopped, core = 9)
        stopped.remember("node", "wifi", "hysteria2", "hysteria2", now + 60 * minute, endpoints, core = 9)
        stopped.remember("node", "wifi", "hysteria2", "hysteria2", now + 61 * minute, endpoints, core = 10)
        stopped.remember("node", "wifi", "tcp", "vless_xhttp", now + 71 * minute, endpoints, core = 10)
        assertEquals(1, stopped.udpRetryLevel("node", "wifi"))
        assertTrue(stopped.udpPaused("node", "wifi", now + 71 * minute + udpRetryInterval(1) - 1))
        assertFalse(stopped.udpPaused("node", "wifi", now + 71 * minute + udpRetryInterval(1)))
        // A fall after an hour of the same run is not a failure.
        now += 72 * minute
        startRun(stopped, core = 11)
        stopped.remember("node", "wifi", "hysteria2", "hysteria2", now + 60 * minute, endpoints, core = 11)
        assertEquals(0, stopped.udpRetryLevel("node", "wifi"))
        stopped.remember("node", "wifi", "tcp", "vless_xhttp", now + 75 * minute, endpoints, core = 11)
        assertEquals(0, stopped.udpRetryLevel("node", "wifi"))
        now += 76 * minute

        run(10 * minute, network = "cellular:25001")
        assertEquals(1, preferences.udpRetryLevel("node", "cellular:25001"))
        assertEquals(0, preferences.udpRetryLevel("node", "wifi"))
        assertEquals(0, preferences.udpRetryLevel("other-node", "cellular:25001"))
    }

    @Test fun newConnectDoesNotPutHysteriaFirstWhileItsPauseLasts() {
        val saved = mutableMapOf<String, String>()
        val preferences = EndpointPreferences({ "wifi" }, saved::get) { key, value -> saved[key] = value }
        fun preferred(now: Long) = Json.parseToJsonElement(TunnelConfig.create(profile, JsonObject(emptyMap()), endpoints,
            preferences.startEndpoint("node", "wifi", endpoints, now))).jsonObject["preferred_endpoint"]?.jsonPrimitive?.content
        preferences.remember("node", "wifi", "tcp", "vless_xhttp", 0L, endpoints)
        preferences.remember("node", "wifi", "hysteria2", "hysteria2", 1000L, endpoints)
        // Without a failure the remembered endpoint stays first, as before.
        assertEquals("hysteria2", preferred(2000L))
        preferences.remember("node", "wifi", "tcp", "vless_xhttp", 2000L, endpoints)
        // A restart or catalog change can leave Hysteria2 remembered; while paused the TCP endpoint is first.
        saved["node/wifi"] = "hysteria2"
        assertEquals("tcp", preferred(2000L))
        assertEquals("tcp", preferred(2000L + udpRetryInterval(1) - 1))
        assertEquals("hysteria2", preferred(2000L + udpRetryInterval(1)))
        assertNull(preferences.startEndpoint("node", "cellular:25001", endpoints, 2000L))
        // With two TCP endpoints the remembered one stays first, not the first in the catalog.
        val twoTcp = JsonArray(listOf(endpoints[0], buildJsonObject { put("id", "reality"); put("kind", "vless_reality") }, endpoints[1]))
        saved["node/wifi"] = "tcp"
        assertTrue(preferences.udpPaused("node", "wifi", 2000L))
        assertEquals("tcp", preferences.startEndpoint("node", "wifi", twoTcp, 2000L))
        saved["node/wifi"] = "hysteria2"
        assertEquals("reality", preferences.startEndpoint("node", "wifi", twoTcp, 2000L))
    }

    @Test fun endpointChangesIgnoreOnlyTicketsAndPreserveFallbackOrder() {
        val hysteria = endpoints.first().jsonObject
        val renewed = JsonObject(hysteria + ("password" to JsonPrimitive("new-ticket")))
        assertFalse(endpointsChanged(endpoints, JsonArray(listOf(renewed, endpoints.last()))))
        for (endpoint in endpoints.indices) {
            endpoints[endpoint].jsonObject.forEach { (key, value) ->
                if (key != "password") {
                    val changed = JsonObject(endpoints[endpoint].jsonObject + (key to JsonPrimitive("changed:$value")))
                    assertTrue("endpoint $endpoint, $key", endpointsChanged(endpoints,
                        JsonArray(endpoints.mapIndexed { index, original -> if (index == endpoint) changed else original })))
                }
            }
        }
        assertTrue(endpointsChanged(endpoints, JsonArray(listOf(endpoints.first()))))
        assertTrue(endpointsChanged(endpoints, JsonArray(endpoints + JsonObject(hysteria + ("id" to JsonPrimitive("extra"))))))
        assertTrue(endpointsChanged(endpoints, JsonArray(endpoints.reversed())))
        assertTrue(endpointsChanged(endpoints, JsonArray(listOf(JsonObject(hysteria + ("extra" to JsonPrimitive(true))), endpoints.last()))))
    }

    @Test fun invitationOnlyAcceptsTheOwnedOriginAndNeverReturnsSecretsInErrors() {
        val token = Base64.getUrlEncoder().withoutPadding().encodeToString(ByteArray(32) { 17 })
        assertEquals(token, Invitation.parse("https://link.chromvoid.com/#$token"))
        assertEquals(token, Invitation.parse("wayveil://invite#$token"))
        listOf("http://link.chromvoid.com/#$token", "https://link.chromvoid.com.evil.test/#$token",
            "https://link.chromvoid.com@evil.test/#$token", "https://link.chromvoid.com/admin#$token",
            "https://link.chromvoid.com/?token=$token", "https://link.chromvoid.com/#short").forEach {
            val error = assertThrows(AccessFailure::class.java) { Invitation.parse(it) }
            assertFalse(error.message.orEmpty().contains(token))
        }
    }

    @Test fun pendingEnrollmentPersistsTheSameIdentityAndDropsTheInvitationOnSuccess() {
        val invitation = Base64.getUrlEncoder().withoutPadding().encodeToString(ByteArray(32) { 17 })
        val pending = DeviceAccess.pending(invitation)
        val restored = DeviceAccess.parse(pending.toJson())
        assertEquals(pending.installation, restored.installation)
        assertEquals(pending.token, restored.token)
        assertEquals(32, Base64.getUrlDecoder().decode(restored.token).size)
        val serialized = restored.enrolled("device-one").select("node-one").toJson()
        assertFalse(serialized.contains(invitation))
        val enrolled = DeviceAccess.parse(serialized)
        assertEquals("", enrolled.invitation)
        assertEquals("tZ5lxAKmKebFsoNVx2KKEAImK1W0OlL5QcAnQOO9-vw", enrolled.invitationDigest)
        assertEquals("device-one", enrolled.device)
        assertEquals("node-one", enrolled.node)
        assertEquals(pending.token, enrolled.token)
    }

    @Test fun deviceAccessReadsLegacyFormatWithoutAnInvitationDigest() {
        val legacy = DeviceAccess.parse("""{"installation":"installation","token":"api-token","invitation":"","device":"device-one","node":"node-one"}""")
        assertEquals("installation", legacy.installation)
        assertEquals("api-token", legacy.token)
        assertEquals("", legacy.invitation)
        assertEquals("device-one", legacy.device)
        assertEquals("node-one", legacy.node)
        assertEquals("", legacy.invitationDigest)
    }

    @Test fun activatingTheSameInvitationOnAnEnrolledDeviceRefreshesTheCatalog() = runBlocking {
        val token = Base64.getUrlEncoder().withoutPadding().encodeToString(ByteArray(32) { 17 })
        val enrolled = DeviceAccess.parse(DeviceAccess.pending(token).enrolled("device-one").toJson())
        val catalog = NodeCatalog("Access", 0, emptyList(), enrolled.device)
        var refreshes = 0

        val result = activateAccess("https://link.chromvoid.com/#$token", enrolled,
            save = { fail("An enrolled device must keep its identity") },
            enroll = { error("An enrolled device must not enroll again") },
            refresh = { refreshes++; catalog },
            wait = { fail("An enrolled device must not wait") },
        )

        assertSame(catalog, result)
        assertEquals(1, refreshes)
    }

    @Test fun activatingAnotherInvitationDoesNotReplaceExistingAccess() {
        val token = Base64.getUrlEncoder().withoutPadding().encodeToString(ByteArray(32) { 17 })
        for (saved in listOf(DeviceAccess.pending("another-invitation"), DeviceAccess.pending("another-invitation").enrolled("device-one"),
            DeviceAccess("installation", "api-token", device = "legacy-device"))) {
            val failure = assertThrows(AccessFailure::class.java) {
                runBlocking {
                    activateAccess("https://link.chromvoid.com/#$token", saved,
                        save = { fail("Another invitation must not overwrite access") },
                        enroll = { error("Another invitation must not enroll") },
                        refresh = { error("Another invitation must not refresh") },
                        wait = { fail("Another invitation must not wait") },
                    )
                }
            }
            assertEquals("already_activated", failure.code)
        }
    }

    @Test fun activationRetriesInstantEnrollmentNetworkFailuresWithTheSameIdentity() = runBlocking {
        val token = Base64.getUrlEncoder().withoutPadding().encodeToString(ByteArray(32) { 17 })
        val catalog = NodeCatalog("Access", 0, emptyList(), "device-one")
        val saves = mutableListOf<DeviceAccess>()
        val attempts = mutableListOf<DeviceAccess>()
        val waits = mutableListOf<Long>()
        var refreshes = 0

        val result = activateAccess("https://link.chromvoid.com/#$token", null, saves::add,
            enroll = {
                attempts += it
                when (attempts.size) {
                    1 -> throw java.net.SocketException("Network is not ready")
                    2 -> throw AccessFailure("network_error")
                    else -> it.enrolled(catalog.device)
                }
            },
            refresh = { refreshes++; catalog },
            wait = { waits += it },
        )

        assertSame(catalog, result)
        assertEquals(3, attempts.size)
        assertTrue(attempts.all { it === saves.first() })
        assertEquals(listOf(1_000L, 2_000L), waits)
        assertEquals(2, saves.size)
        assertEquals("", saves.last().invitation)
        assertEquals("tZ5lxAKmKebFsoNVx2KKEAImK1W0OlL5QcAnQOO9-vw", saves.last().invitationDigest)
        assertEquals(catalog.device, saves.last().device)
        assertEquals(1, refreshes)
    }

    @Test fun activationStopsAfterThreeNetworkFailuresAndDoesNotRetryServerErrors() {
        val token = Base64.getUrlEncoder().withoutPadding().encodeToString(ByteArray(32) { 17 })
        for ((code, expectedAttempts) in listOf("network_error" to 3, "other_vpn_active" to 3, "device_limit_reached" to 1)) {
            var attempts = 0
            val waits = mutableListOf<Long>()
            val failure = assertThrows(AccessFailure::class.java) {
                runBlocking {
                    activateAccess("https://link.chromvoid.com/#$token", DeviceAccess.pending(token),
                        save = { fail("Failed enrollment must not overwrite access") },
                        enroll = { attempts++; throw AccessFailure(code) },
                        refresh = { error("Failed enrollment must not refresh") },
                        wait = { waits += it },
                    )
                }
            }

            assertEquals(code, failure.code)
            assertEquals(expectedAttempts, attempts)
            assertEquals(if (expectedAttempts == 3) listOf(1_000L, 2_000L) else emptyList<Long>(), waits)
        }
    }

    @Test fun catalogWaitsForAcknowledgementAndDoesNotReplaceAManualNodeSelection() {
        val pending = buildJsonObject { put("id", "pending"); put("name", "Pending"); put("ready", false) }
        val claims = Base64.getUrlEncoder().withoutPadding().encodeToString("{\"exp\":2000000000}".toByteArray())
        val ready = buildJsonObject {
            put("id", "ready"); put("name", "Ready"); put("ready", true)
            put("server", profile.server); put("server_port", profile.port); put("server_name", profile.serverName)
            put("ticket", "header.$claims.signature"); put("obfs_password", profile.obfsPassword); put("certificate", "")
            put("endpoints", endpoints)
        }
        fun catalog(nodes: List<JsonObject>, quota: JsonObject? = null) = NodeCatalog.parse(buildJsonObject {
            put("device_id", "device-one")
            put("grant", buildJsonObject { put("label", "Access"); put("expires_at", 0); quota?.let { put("whitelist", it) } }); put("nodes", JsonArray(nodes))
        })
        val via = buildJsonObject { put("entry_slot", 1) }
        val live = JsonObject(ready + ("endpoints" to JsonArray(endpoints + via)))
        val offer = buildJsonObject {
            put("version", "v".repeat(43))
            put("proxies", JsonArray(listOf(buildJsonObject { put("password", "temporary") })))
        }
        val wire = buildJsonObject {
            put("device_id", "device-one"); put("entry_pool", offer)
            put("nodes", JsonArray(listOf(pending, live)))
        }
        val pool = checkNotNull(wire.authorizedPool(null))
        val hit = JsonObject(wire + ("entry_pool" to JsonObject(offer - "proxies")))
        assertEquals(pool, hit.authorizedPool(pool))
        assertNull(JsonObject(hit + ("device_id" to JsonPrimitive("other"))).authorizedPool(pool))
        assertNull(JsonObject(hit - "entry_pool").authorizedPool(pool))
        val clean = catalogWithEntries(wire)
        assertEquals(JsonArray(listOf(pending, ready)), clean["nodes"])
        assertFalse(clean.toString().contains("temporary"))
        assertTrue(catalogWithEntries(hit, hit.authorizedPool(pool)).toString().contains("temporary"))
        assertNull(catalog(listOf(pending)).selected(""))
        assertFalse(catalog(listOf(pending)).selected("pending")!!.ready)
        val ru = JsonObject(ready + mapOf("id" to JsonPrimitive("ru"), "manual_only" to JsonPrimitive(true),
            "russia_exit" to JsonPrimitive(true)))
        val active = catalog(listOf(ru, pending, ready))
        assertEquals(listOf("ready"), active.connectionNodes("", 0, keepNode = "ru").map { it.id })
        val russian = active.connectionNodes("ru", 0).single()
        assertTrue(russian.russiaExit)
        val rules = buildJsonObject { put("direct_suffix", JsonArray(listOf(JsonPrimitive("ru")))) }
        assertTrue(TunnelConfig.rulesFor(russian, rules).isEmpty())
        assertSame(rules, TunnelConfig.rulesFor(active.selected(""), rules))
        assertEquals("device-one", active.device)
        assertEquals("ready", active.selected("")!!.id)
        assertEquals(2000000000, active.selected("ready")!!.expiresAt)
        assertEquals("", active.selected("ready")!!.location)
        assertEquals(0, active.selected("ready")!!.portMbps)
        assertEquals(endpoints, active.selected("ready")!!.endpoints)
        assertTrue(catalog(listOf(JsonObject(ready - "endpoints"))).selected("ready")!!.endpoints.isEmpty())
        assertTrue(active.selected("pending")!!.endpoints.isEmpty())
        assertTrue(catalog(listOf(JsonObject(pending + ("endpoints" to endpoints)))).selected("pending")!!.endpoints.isEmpty())
        val located = catalog(listOf(JsonObject(ready + mapOf("location" to JsonPrimitive("Amsterdam"), "port_mbps" to JsonPrimitive(10000)))))
            .selected("ready")!!
        assertEquals("Amsterdam", located.location)
        assertEquals(10000, located.portMbps)
        assertNull(active.whitelist)
        assertNull(active.selected("ready")!!.whitelist)
        val quota = buildJsonObject {
            put("quota_bytes", 1073741824L); put("used_bytes", 52428800L)
            put("period_end", "2026-12-01T00:00:00+03:00"); put("exhausted", false)
        }
        val metered = catalog(listOf(ready), quota)
        assertEquals(WhitelistQuota(1073741824L, 52428800L, "2026-12-01T00:00:00+03:00", false), metered.whitelist)
        assertEquals(metered.whitelist, metered.selected("ready")!!.whitelist)
        val exhausted = catalog(listOf(ready), JsonObject(quota + mapOf(
            "used_bytes" to JsonPrimitive(1073741824L), "exhausted" to JsonPrimitive(true))))
        val access = DeviceAccess("installation", "token", device = "device-one", node = "ready")
        assertTrue(cachedConnection(access, exhausted, AccessFailure("network_error"), 1_999_999_000L)!!.whitelist!!.exhausted)
        assertNull(cachedWhitelistConnection(access, exhausted, 1_999_999_000L))
        assertNull(cachedWhitelistConnection(access, metered, 1_999_999_000L))
        val cdn = buildJsonObject { put("id", "cdn"); put("kind", "vless_xhttp_cdn") }
        val restored = catalog(listOf(JsonObject(ready + ("endpoints" to JsonArray(endpoints + cdn)))), quota)
        assertSame(restored.selected("ready"), cachedWhitelistConnection(access, restored, 1_999_999_000L))
        assertEquals("ready", active.selected("removed")!!.id)
        assertEquals("pending", active.selected("pending")!!.id)
        assertFalse(active.selected("pending")!!.ready)
    }

    @Test fun cachedConnectionUsesOnlyTransientFailuresForTheSameDevice() {
        val now = 2_000_000_000L
        val access = DeviceAccess("installation", "token", device = "device-one", node = "ready")
        val node = CatalogNode("ready", "Ready", profile, now + 61)
        val catalog = NodeCatalog("Access", 0, listOf(node), "device-one")

        listOf("network_error", "other_vpn_active", "try_again_later", "catalog_timeout").forEach { code ->
            assertSame(node, cachedConnection(access, catalog, AccessFailure(code), now))
        }
        assertFalse(AccessFailure("catalog_timeout").terminal)
        listOf("unauthorized", "access_expired", "access_revoked", "access_inactive", "activating", "invalid_invitation").forEach { code ->
            assertNull(code, cachedConnection(access, catalog, AccessFailure(code), now))
        }
        val foreign = NodeCatalog("Access", 0, listOf(node), "another-device")
        assertNull(cachedConnection(access, foreign, AccessFailure("network_error"), now))
    }

    @Test fun cachedConnectionRequiresAValidTicketAndGrant() {
        val now = 2_000_000_000L
        val access = DeviceAccess("installation", "token", device = "device-one", node = "ready")
        fun cached(ticketExpiry: Long, grantExpiry: Long = 0): CatalogNode? {
            val node = CatalogNode("ready", "Ready", profile, ticketExpiry)
            val catalog = NodeCatalog("Access", grantExpiry, listOf(node), "device-one")
            return cachedConnection(access, catalog, AccessFailure("network_error"), now)
        }

        listOf(now - 1, now, now + 59, now + 60).forEach { expiry ->
            assertNull("Ticket expiring at $expiry", cached(expiry))
        }
        assertNotNull(cached(now + 61))
        assertNotNull(cached(now + 61, now + 1))
        assertNull(cached(now + 61, now - 1))
        assertNull(cached(now + 61, now))
    }

    @Test fun automaticConnectionTriesEveryReadyNetherlandsNodeBeforeUs() = runBlocking {
        val now = 2_000_000_000L
        val access = DeviceAccess("installation", "token", device = "device-one")
        val pending = CatalogNode("nl-03", "Pending", null, 0)
        val first = CatalogNode("nl-01", "Netherlands", profile, now + 600)
        val second = CatalogNode("nl-02", "Netherlands 2", profile, now + 600)
        val expired = CatalogNode("nl-04", "Expired", profile, now - 1)
        val us = CatalogNode("us-01", "United States", profile, now + 600)
        val catalog = NodeCatalog("Access", 0, listOf(us, second, expired, pending, first), "device-one")
        val failure = AccessFailure("network_error")

        assertSame(first, cachedConnection(access, catalog, failure, now))
        val ruPin = DeviceAccess.parse(access.select("ru", russia = true).toJson())
        assertNull(cachedConnection(ruPin, catalog, failure, now))
        assertSame(first, cachedConnection(ruPin.select(""), catalog, failure, now))
        assertSame(first, cachedConnection(access.select(pending.id), catalog, failure, now))
        assertSame(second, cachedConnection(access.select(second.id), catalog, failure, now))
        assertNull(cachedConnection(access, NodeCatalog("Access", 0, listOf(pending), "device-one"), failure, now))
        val automatic = catalog.connectionNodes(access.node, now)
        assertEquals(listOf(first, second, us), automatic)
        assertSame(us, catalogConnection({ catalog }, { access }, { now }, keepNode = us.id))
        assertEquals(listOf(second), catalog.connectionNodes(second.id, now, keepNode = us.id))
        assertEquals("", DeviceAccess.parse(access.toJson()).node)

        val attempted = mutableListOf<CatalogNode?>()
        connectNodes(automatic) { node ->
            attempted += node
            if (node == first) throw AccessFailure("core_no_endpoint")
            node == us
        }
        assertEquals(automatic, attempted)
        attempted.clear()
        connectNodes(automatic) { node -> attempted += node; true }
        assertEquals(listOf(first), attempted)

        val localFailure = AccessFailure("core_packet_adapter_failed")
        attempted.clear()
        val result = runCatching { connectNodes(automatic) { node -> attempted += node; throw localFailure } }
        assertSame(localFailure, result.exceptionOrNull())
        assertEquals(listOf(first), attempted)
    }

    @Test fun ticketRenewalRequiresANewerTicketWithinFiveMinutesOfExpiry() {
        val now = 2_000_000_000L
        assertFalse(shouldRenewTicket(now + 300, now + 300, now))
        assertFalse(shouldRenewTicket(now + 300, now + 299, now))
        assertTrue(shouldRenewTicket(now + 300, now + 301, now))
        assertTrue(shouldRenewTicket(now - 1, now + 600, now))
        assertFalse(shouldRenewTicket(now + 301, now + 600, now))
    }

    @Test fun startupConnectionReturnsAFreshNodeBeforeTheBudgetWithoutReadingCache() = runTest {
        val fresh = CatalogNode("fresh", "Fresh", profile, 2_000_000_000)
        val result = awaitStartupConnection(backgroundScope,
            connection = { delay(1_000); fresh },
            cached = { error("A successful refresh must not read the cache") })
        assertSame(fresh, result)
        assertEquals(1_000L, currentTime)
    }

    @Test fun startupConnectionBudgetIncludesTheMutexAndLeavesTheRefreshRunning() = runTest {
        val fresh = CatalogNode("fresh", "Fresh", profile, 2_000_000_000)
        val saved = CatalogNode("saved", "Saved", profile, 2_000_000_000)
        val mutex = Mutex(locked = true)
        var refreshed = false
        var cancelled = false
        val startup = async {
            awaitStartupConnection(backgroundScope,
                connection = {
                    try {
                        mutex.withLock { delay(1_000); refreshed = true; fresh }
                    } catch (failure: kotlinx.coroutines.CancellationException) {
                        cancelled = true
                        throw failure
                    }
                },
                cached = { saved })
        }
        runCurrent()
        advanceTimeBy(9_999)
        assertFalse(startup.isCompleted)
        advanceTimeBy(1)
        runCurrent()
        assertSame(saved, startup.await())
        assertEquals(10_000L, currentTime)
        assertFalse(refreshed)
        assertFalse(cancelled)
        mutex.unlock()
        runCurrent()
        advanceTimeBy(1_000)
        runCurrent()
        assertTrue(refreshed)
        assertFalse(cancelled)
    }

    @Test fun startupConnectionWithoutCacheWaitsForTheSameRefreshAfterTheBudget() = runTest {
        val fresh = CatalogNode("fresh", "Fresh", profile, 2_000_000_000)
        var requests = 0
        val result = awaitStartupConnection(backgroundScope,
            connection = { requests++; delay(25_000); fresh },
            cached = { assertEquals(10_000L, currentTime); null })
        assertSame(fresh, result)
        assertEquals(25_000L, currentTime)
        assertEquals(1, requests)
    }

    @Test fun startupConnectionUsesCacheImmediatelyOnFastTransientFailures() = runTest {
        val now = 2_000_000_000L
        val saved = CatalogNode("saved", "Saved", profile, now + 600)
        val access = DeviceAccess("installation", "token", device = "device-one", node = saved.id)
        val catalog = NodeCatalog("Access", 0, listOf(saved), access.device)
        val requests = CoroutineScope(backgroundScope.coroutineContext + SupervisorJob())
        try {
            for (code in listOf("network_error", "try_again_later")) {
                val failure = AccessFailure(code)
                val fallbacks = mutableListOf<String>()
                val result = awaitStartupConnection(requests,
                    connection = { throw failure },
                    cached = { error ->
                        cachedConnection(access, catalog, error, now)?.also { fallbacks += error.code }
                    })
                assertSame(saved, result)
                assertEquals(0L, currentTime)
                assertEquals(listOf(code), fallbacks)
            }
        } finally { requests.cancel() }
    }

    @Test fun startupConnectionDoesNotLogCachedFallbackAgainAfterBackgroundFailure() = runTest {
        val now = 2_000_000_000L
        val saved = CatalogNode("saved", "Saved", profile, now + 600)
        val access = DeviceAccess("installation", "token", device = "device-one", node = saved.id)
        val catalog = NodeCatalog("Access", 0, listOf(saved), access.device)
        val requests = CoroutineScope(backgroundScope.coroutineContext + SupervisorJob())
        try {
            for (code in listOf("network_error", "try_again_later")) {
                val fallbacks = mutableListOf<String>()
                var finished = false
                val result = awaitStartupConnection(requests,
                    connection = { delay(15_000); finished = true; throw AccessFailure(code) },
                    cached = { failure ->
                        cachedConnection(access, catalog, failure, now)?.also { fallbacks += failure.code }
                    })
                assertSame(saved, result)
                assertFalse(finished)
                assertEquals(listOf("catalog_timeout"), fallbacks)
                advanceTimeBy(5_000)
                runCurrent()
                assertTrue(finished)
                assertEquals(listOf("catalog_timeout"), fallbacks)
            }
        } finally { requests.cancel() }
    }

    @Test fun startupConnectionPropagatesTerminalErrorsWithoutReadingCache() = runTest {
        val requests = CoroutineScope(backgroundScope.coroutineContext + SupervisorJob())
        try {
            for (code in listOf("unauthorized", "access_expired", "access_revoked", "access_inactive")) {
                val failure = AccessFailure(code)
                val error = runCatching {
                    awaitStartupConnection(requests,
                        connection = { throw failure },
                        cached = { error("A terminal failure must not read the cache") })
                }.exceptionOrNull()
                assertSame(failure, error)
                assertEquals(0L, currentTime)
            }
        } finally { requests.cancel() }
    }

    @Test fun startupConnectionRejectsATicketWithOnlySixtySecondsLeftAtTheBudget() = runTest {
        val now = 2_000_000_000L
        val saved = CatalogNode("saved", "Saved", profile, now + 70)
        val fresh = CatalogNode("fresh", "Fresh", profile, now + 600)
        val access = DeviceAccess("installation", "token", device = "device-one", node = saved.id)
        val catalog = NodeCatalog("Access", 0, listOf(saved), access.device)
        val result = awaitStartupConnection(backgroundScope,
            connection = { delay(25_000); fresh },
            cached = { cachedConnection(access, catalog, it, now + currentTime / 1_000) })
        assertSame(fresh, result)
        assertEquals(25_000L, currentTime)
    }

    @Test fun startupCancellationAndDeadlineDoNotWaitForBlockingCatalogIo() = runTest {
        val release = CompletableDeferred<Unit>()
        val fresh = CatalogNode("fresh", "Fresh", profile, 2_000_000_000)
        suspend fun blockedConnection() = awaitStartupConnection(backgroundScope,
            connection = { withContext(NonCancellable) { release.await() }; fresh },
            cached = { null })
        val cancelled = launch { blockedConnection() }
        runCurrent()
        cancelled.cancelAndJoin()
        assertEquals(0L, currentTime)

        val failure = runCatching {
            awaitManagedConnection(connection = { blockedConnection() }, now = { currentTime })
        }.exceptionOrNull()
        assertEquals("server_not_ready", (failure as AccessFailure).code)
        assertEquals(90_000L, currentTime)
        release.complete(Unit)
        runCurrent()
    }

    @Test fun managedConnectionReturnsTheNodeWhenTheSecondAttemptIsReady() = runBlocking {
        val node = CatalogNode("ready", "Ready", profile, 2000000000)
        var attempts = 0
        var elapsed = 0L
        val waits = mutableListOf<Long>()

        val result = awaitManagedConnection(
            connection = { if (++attempts == 1) throw AccessFailure("activating") else node },
            wait = { waits += it; elapsed += it },
            now = { elapsed },
        )

        assertSame(node, result)
        assertEquals(2, attempts)
        assertEquals(listOf(3000L), waits)
    }

    @Test fun managedConnectionImmediatelyPropagatesTerminalAndUnavailableErrors() {
        listOf("access_revoked", "node_unavailable").forEach { code ->
            val failure = AccessFailure(code)
            var attempts = 0

            val result = assertThrows(AccessFailure::class.java) {
                runBlocking {
                    awaitManagedConnection(
                        connection = { attempts++; throw failure },
                        wait = { fail("A terminal or unavailable node must not be retried") },
                        now = { 0L },
                    )
                }
            }

            assertSame(failure, result)
            assertEquals(1, attempts)
        }
    }

    @Test fun managedConnectionPreservesNetworkErrorsOrReportsServerNotReadyAfterNinetySeconds() {
        for (code in listOf("activating", "network_error", "other_vpn_active")) {
            var elapsed = 0L
            var attempts = 0
            val error = AccessFailure(code)

            val failure = assertThrows(AccessFailure::class.java) {
                runBlocking {
                    awaitManagedConnection(
                        connection = { attempts++; throw error },
                        wait = { elapsed += it },
                        now = { elapsed },
                    )
                }
            }

            assertEquals(if (code == "activating") "server_not_ready" else code, failure.code)
            if (code != "activating") assertSame(error, failure)
            assertEquals(90_000L, elapsed)
            assertEquals(30, attempts)
        }
    }

    @Test fun managedConnectionRetriesANetworkErrorAndThenReturnsTheReadyNode() = runBlocking {
        val node = CatalogNode("ready", "Ready", profile, 2000000000)
        for (code in listOf("network_error", "other_vpn_active")) {
            var attempts = 0
            var elapsed = 0L

            val result = awaitManagedConnection(
                connection = { if (++attempts == 1) throw AccessFailure(code) else node },
                wait = { elapsed += it },
                now = { elapsed },
            )

            assertSame(node, result)
            assertEquals(2, attempts)
            assertEquals(3000L, elapsed)
        }
    }

    @Test fun cancellingManagedConnectionStopsWaitingWithoutReturningANode() = runBlocking {
        val waiting = CompletableDeferred<Unit>()
        var attempts = 0
        var returned = false
        val job = launch {
            awaitManagedConnection(
                connection = { attempts++; throw AccessFailure("activating") },
                wait = { waiting.complete(Unit); awaitCancellation() },
            )
            returned = true
        }

        waiting.await()
        job.cancelAndJoin()

        assertTrue(job.isCancelled)
        assertFalse(returned)
        assertEquals(1, attempts)
    }

    private val bundledRoutingRules = File(System.getProperty("routingDefaultRulesFile")).readText()

    private fun routingDocument(version: Long) = JsonObject(Json.parseToJsonElement(bundledRoutingRules).jsonObject + ("version" to JsonPrimitive(version)))
    private fun routingCatalog(version: Long) = buildJsonObject { put("routing_rules_version", version) }

    @Test fun routingRefreshAcceptsANewerValidListWithTheCatalogToken() {
        var cache: String? = null
        var writes = 0
        val store = RoutingRulesStore(bundledRoutingRules, { cache }, { cache = it; writes++ }, { null }, {})
        val received = mutableListOf<List<String>>()
        val replacement = routingDocument(2)

        refreshRoutingRules(routingCatalog(2), "device-token", store.base().version, { method, path, token ->
            received += listOf(method, path, token)
            replacement
        }, store::accept)

        assertEquals(listOf(listOf("GET", "/v1/routing-rules", "device-token")), received)
        assertEquals(2L, store.base().version)
        assertEquals(replacement.toString(), cache)
        assertEquals(1, writes)
    }

    @Test fun failedOrStaleRoutingResponsesLeaveTheWorkingCacheUntouched() {
        val responses: List<() -> JsonObject> = listOf(
            { JsonObject(routingDocument(3) + ("categories" to JsonArray(emptyList()))) },
            { routingDocument(2) },
            { routingDocument(1) },
            { Json.parseToJsonElement("{").jsonObject },
            { throw AccessFailure("access_revoked") },
            { throw AccessFailure("internal_error") },
            { throw IOException("Network unavailable") },
        )
        responses.forEachIndexed { index, response ->
            val original = routingDocument(2).toString()
            var cache: String? = original
            var writes = 0
            val store = RoutingRulesStore(bundledRoutingRules, { cache }, { cache = it; writes++ }, { null }, {})

            refreshRoutingRules(routingCatalog(3), "device-token", store.base().version, { _, _, _ -> response() }, store::accept)

            assertEquals("response $index", 2L, store.base().version)
            assertEquals("response $index", original, cache)
            assertEquals("response $index", 0, writes)
        }
    }

    @Test fun routingRefreshOnlyDownloadsWhenTheCatalogAdvertisesANewerVersion() {
        val store = RoutingRulesStore(bundledRoutingRules, { null }, {}, { null }, {})
        listOf(buildJsonObject {}, routingCatalog(1), routingCatalog(0)).forEach { result ->
            refreshRoutingRules(result, "device-token", store.base().version, { _, _, _ ->
                fail("No routing download was expected")
                routingDocument(2)
            }, store::accept)
        }
    }

    @Test fun routingCacheChoosesTheNewestValidSupportedDocument() {
        val cases = listOf(
            Triple(routingDocument(3).toString(), routingDocument(2).toString(), 3L),
            Triple(bundledRoutingRules, routingDocument(3).toString(), 3L),
            Triple(bundledRoutingRules, "{", 1L),
            Triple(bundledRoutingRules, JsonObject(routingDocument(9) + ("format" to JsonPrimitive(2))).toString(), 1L),
        )
        cases.forEach { (builtIn, cache, expected) ->
            val store = RoutingRulesStore(builtIn, { cache }, { fail("Loading must not replace the cache") }, { null }, {})
            assertEquals(expected, store.base().version)
        }
    }

    @Test fun damagedOverridesStayInactiveUntilASuccessfulEdit() {
        val reads: List<() -> String?> = listOf({ "{" }, { throw IOException("Cannot decrypt overrides") })
        reads.forEach { read ->
            var saved: String? = null
            val store = RoutingRulesStore(bundledRoutingRules, { null }, {}, read, { saved = it })
            assertEquals(RoutingOverrides(), store.overrides())
            assertNotNull(store.overridesError)
            assertEquals(10, store.rules().getValue("direct_suffix").jsonArray.size)

            store.add("https://www.Gosuslugi.ru/help", direct = true)

            assertNull(store.overridesError)
            assertEquals(RoutingOverrides(direct = listOf("gosuslugi.ru")), store.overrides())
            assertEquals(store.overrides(), RoutingRules.parseOverrides(checkNotNull(saved)))
        }
    }

    @Test fun routingEditingErrorsUseTheExpectedMessageResources() {
        val resources = mapOf(
            "invalid_domain" to R.string.routing_invalid_domain,
            "tld_not_allowed" to R.string.routing_invalid_domain,
            "unexpected_parse_error" to R.string.routing_invalid_domain,
            "conflicting_entry" to R.string.routing_conflicting_entry,
            "duplicate_entry" to R.string.routing_duplicate_entry,
            "too_many_entries" to R.string.routing_too_many_entries,
        )
        resources.forEach { (code, resource) ->
            assertEquals(code, resource, RoutingFailure(code).routingMessageResource)
        }
        assertEquals(R.string.routing_save_failed, IOException("Cannot write overrides").routingMessageResource)
    }

    @Test fun overrideEditingPersistsNormalizedNamesAndReportsDistinctErrors() {
        var saved: String? = null
        val store = RoutingRulesStore(bundledRoutingRules, { null }, {}, { saved }, { saved = it })
        val host = "xn--e1afmkfd.xn--p1ai"
        store.add("https://www.ПРИМЕР.РФ:443/help", direct = true)
        assertEquals(listOf(host), store.overrides().direct)
        assertEquals(store.overrides(), RoutingRules.parseOverrides(checkNotNull(saved)))
        assertEquals("duplicate_entry", assertThrows(RoutingFailure::class.java) { store.add(host, direct = true) }.code)
        assertEquals("conflicting_entry", assertThrows(RoutingFailure::class.java) { store.add(host, direct = false) }.code)
        assertEquals("invalid_domain", assertThrows(RoutingFailure::class.java) { store.add("not a domain", direct = true) }.code)
        store.remove(host, direct = true)
        assertEquals(RoutingOverrides(), RoutingRules.parseOverrides(checkNotNull(saved)))

        val full = RoutingOverrides(direct = (1..500).map { "entry$it.example" }).toJson()
        val limited = RoutingRulesStore(bundledRoutingRules, { null }, {}, { full }, { fail("An over-limit edit must not be saved") })
        assertEquals("too_many_entries", assertThrows(RoutingFailure::class.java) { limited.add("extra.example", direct = true) }.code)
        assertEquals(500, limited.overrides().direct.size)
    }

    private val certificate = """
        -----BEGIN CERTIFICATE-----
        MIIDXDCCAkSgAwIBAgIUfWyapFXz/KJyvMfPbZ11jrQHnGUwDQYJKoZIhvcNAQEL
        BQAwQDEYMBYGA1UEAwwPdnBuLmV4YW1wbGUuY29tMSQwIgYDVQQKDBtXYXl2ZWls
        IFByb2ZpbGUgRXhwb3J0IFRlc3QwHhcNMjYxMDI5MjIzNjEwWhcNMzYxMDI2MjIz
        NjEwWjBAMRgwFgYDVQQDDA92cG4uZXhhbXBsZS5jb20xJDAiBgNVBAoMG1dheXZl
        aWwgUHJvZmlsZSBFeHBvcnQgVGVzdDCCASIwDQYJKoZIhvcNAQEBBQADggEPADCC
        AQoCggEBAMc1Ux/OX4hTevsBafx6OKAYLc78LdyXlnIuy1+tFryCVc862B8xe5O4
        9lG4ZBr1mqt9ml1YHPfGLbPF02zM+8K0mfV5PYL0dqX+l1AHpKif1fnzoYofqriV
        xJfSX0vyaEAZeQTSRcNkO4X3cTIHhJX7Am6FzwTsWIHCSFTWHFsennHWdWgldn32
        rlmNPXvXdYqKmUJXq18yno0RNPSmWueRLhcdKX4ekH5ak8/HplIVnoLNqWxevtDW
        Nz5mwK6Wv5PG5SXELTsshrSp0/+Ecixmw1v0j3LMSQVP4LOSk6F3u6ybSrwout2e
        lMB5KcEJI20j4MdK8EZrw2O0koxbnCECAwEAAaNOMEwwHQYDVR0OBBYEFOj+sUDF
        KaRcDBiVoUJWUFqE2toJMA8GA1UdEwEB/wQFMAMBAf8wGgYDVR0RBBMwEYIPdnBu
        LmV4YW1wbGUuY29tMA0GCSqGSIb3DQEBCwUAA4IBAQA96vunWm2lYQS2Q9DZk9qR
        JZ0/NgzPNJxCYSZ5ikh7AKpRJ5sDR0fLd/gkQ2wzSGvGYBJYimU0AaUnFvvDiFFP
        gz5qkCy1j95l4PXqPr0IXABODJqknlin+jzVJPq+clXFYgo+Z+bOIN6zWgW1vDwH
        lexquLnX93cz3iIKOTzS426f9lgpsyFyDUe8jouc1YeQQ9WjMOb3nCd2bjyfleB0
        f9H0KJjaDdTTK28Y0NwE8zYgYJRjc9ABexT8AlyJbEK+EV36z9JYjsVI4RxCPmRN
        9560sshhaZKGSX0HBTY0QyvQZuu2+tfDjmsIOTny7UXgUQw8qmg1qcgxdyUaPH7n
        -----END CERTIFICATE-----
    """.trimIndent()
}

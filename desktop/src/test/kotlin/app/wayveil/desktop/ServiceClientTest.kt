package app.wayveil.desktop

import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlin.test.AfterTest
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertIs
import kotlin.test.assertTrue
import kotlin.time.Duration.Companion.milliseconds
import kotlin.time.Duration.Companion.seconds
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.async
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.encodeToJsonElement
import kotlinx.serialization.json.put

class ServiceClientTest {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    private val path = FakeService.temporaryPath()
    private val service = FakeService(path)
    private val client = ServiceClient(path, scope, minBackoff = 20.milliseconds, maxBackoff = 100.milliseconds)

    @AfterTest
    fun tearDown() {
        client.close()
        service.stop()
        scope.cancel()
    }

    private fun ready(predicate: (ServiceState) -> Boolean = { true }): ServiceState = runBlocking {
        withTimeout(5.seconds) {
            (client.link.first { it is ServiceLink.Ready && predicate(it.state) } as ServiceLink.Ready).state
        }
    }

    @Test
    fun subscribesAndFollowsPushedStates() {
        service.start()
        client.start()
        assertEquals(Phase.DISCONNECTED, ready().phase)
        assertEquals("subscribe", service.requests.first().first)
        service.update { it.copy(phase = Phase.CONNECTED, mode = Mode.STATIC, profile = ProfileSummary("Home", "vpn.example.net")) }
        val state = ready { it.phase == Phase.CONNECTED }
        assertEquals("Home", state.profile?.name)
    }

    @Test
    fun answersRequestsByIdEvenOutOfOrder() = runBlocking {
        val slow = CountDownLatch(1)
        service.handler = { method, params ->
            if (method == "select") {
                slow.await(5, TimeUnit.SECONDS)
                JsonPrimitive("slow:" + FakeService.text(params, "node"))
            } else {
                slow.countDown()
                JsonPrimitive("fast")
            }
        }
        service.start()
        client.start()
        ready()
        withTimeout(5.seconds) {
            val first = async { client.call("select", buildJsonObject { put("node", "ams") }) }
            // The fast reply is sent while the slow one still waits, so it arrives first and must find its own caller.
            val second = async { client.call("status") }
            assertEquals(JsonPrimitive("fast"), second.await())
            assertEquals(JsonPrimitive("slow:ams"), first.await())
        }
        assertEquals(buildJsonObject { put("node", "ams") }, service.requests.single { it.first == "select" }.second)
    }

    @Test
    fun decodesResultsAndReportsErrorCodes() = runBlocking {
        service.handler = { method, _ ->
            when (method) {
                "routing" -> WireJson.encodeToJsonElement(RoutingInfo(listOf(RoutingCategory("ru-tld", mapOf("en" to "Russian domain zones"), listOf("ru"))), listOf("example.org"), emptyList()))
                else -> throw ServiceException("device_limit_reached")
            }
        }
        service.start()
        client.start()
        ready()
        withTimeout(5.seconds) {
            val routing = client.request<RoutingInfo>("routing")
            assertEquals(listOf("example.org"), routing.direct)
            assertEquals("Russian domain zones", routing.categories.single().title["en"])
            val failure = assertFailsWith<ServiceException> { client.call("activate", buildJsonObject { put("text", "x") }) }
            assertEquals("device_limit_reached", failure.code)
            val strings = Strings.forLocale(java.util.Locale.ENGLISH)
            assertEquals(strings[Str.device_limit_reached], ErrorMessages.message(failure.code, strings))
        }
    }

    @Test
    fun readsNullListsFromTheServiceAsEmpty() {
        val routing = WireJson.decodeFromString<RoutingInfo>("""{"categories":[],"direct":null,"proxy":null}""")
        assertEquals(emptyList(), routing.direct)
        val state = WireJson.decodeFromString<ServiceState>(
            """{"phase":"connected","error":null,"mode":"managed","profile":null,"access":{"pending":false,"activated":true},""" +
                """"catalog":{"label":"L","expires_at":1,"nodes":[{"id":"a","name":"A","location":"","port_mbps":100,"ready":true,"ticket_expires_at":2}]},""" +
                """"selected_node":"a","loading":false,"access_error":null,"stats":{"tx":1,"rx":2,"connected_at":3,"active_endpoint":null},"version":"0.1.0","extra":1}""")
        assertEquals(100, state.catalog?.nodes?.single()?.portMbps)
        // A service from before automatic node choice sends no node_selection and gets no "Auto" row.
        assertEquals(null, state.nodeSelection)
        assertFalse(nodeChoices(state).showAuto)
        assertEquals(2, state.stats.rx)
        assertTrue(state.running)
    }

    @Test
    fun followsTheNodeTheServiceChoosesAndHandsTheChoiceBack() {
        val strings = Strings.forLocale(java.util.Locale.ENGLISH)
        val catalog = CatalogSummary("Family", 0, listOf(NodeSummary("ams", "Amsterdam", ready = true), NodeSummary("hel", "Helsinki", ready = true)))
        service.update { it.copy(mode = Mode.MANAGED, access = AccessSummary(activated = true), catalog = catalog, selectedNode = "hel",
            nodeSelection = NodeSelection.PINNED) }
        service.handler = { _, _ -> JsonObject(emptyMap()) }
        service.start()
        client.start()
        ready()
        // The sheet's "Auto" row sends the model's autoNode.
        WayveilController(client, strings, scope).select(nodeChoices(ready()).autoNode)
        runBlocking { withTimeout(5.seconds) { while (service.requests.none { it.first == "select" }) delay(10) } }
        assertEquals(buildJsonObject { put("node", "") }, service.requests.single { it.first == "select" }.second)
        // The service moves to another node on its own; the window follows its state.
        service.update { it.copy(selectedNode = "ams", nodeSelection = NodeSelection.AUTO) }
        val state = ready { it.selectedNode == "ams" }
        assertEquals("Auto · Amsterdam", present(ServiceLink.Ready(state), null, DismissedErrors(), strings).connectionTitle)
        assertEquals(listOf("ams"), nodeChoices(state).nodes.filter { it.inUse }.map { it.node.id })
    }

    @Test
    fun reportsTheServiceNotRunningAndReconnectsWhenItStarts() {
        client.start()
        runBlocking { withTimeout(5.seconds) { client.link.first { it == ServiceLink.NotRunning } } }
        runBlocking {
            val failure = assertFailsWith<ServiceException> { client.call("connect") }
            assertEquals("unavailable", failure.code)
        }
        service.start()
        ready()
    }

    @Test
    fun reconnectsAfterTheServiceRestarts() {
        service.start()
        client.start()
        ready()
        service.stop()
        runBlocking { withTimeout(5.seconds) { client.link.first { it == ServiceLink.NotRunning } } }
        service.update { it.copy(phase = Phase.ERROR, error = "tunnel_failed") }
        service.start()
        val state = ready { it.phase == Phase.ERROR }
        assertEquals("tunnel_failed", state.error)
        assertEquals(2, service.requests.count { it.first == "subscribe" })
    }

    @Test
    fun failsPendingRequestsWhenTheConnectionDrops() = runBlocking {
        val received = CountDownLatch(1)
        service.handler = { _, _ -> received.countDown(); Thread.sleep(10_000); JsonPrimitive("late") }
        service.start()
        client.start()
        ready()
        withTimeout(5.seconds) {
            val call = async { runCatching { client.call("refresh") } }
            while (!received.await(10, TimeUnit.MILLISECONDS)) kotlinx.coroutines.yield()
            service.stop()
            val failure = call.await().exceptionOrNull()
            assertIs<ServiceException>(failure)
            assertEquals("unavailable", failure.code)
        }
    }

    @Test
    fun showsARefusedUser() {
        service.refuseWith = "forbidden"
        service.start()
        client.start()
        runBlocking { withTimeout(5.seconds) { client.link.first { it == ServiceLink.Forbidden } } }
    }
}

package app.wayveil.desktop

import androidx.compose.ui.awt.ComposeWindow
import java.awt.Toolkit
import java.awt.datatransfer.StringSelection
import java.awt.event.KeyEvent
import java.awt.event.MouseEvent
import java.io.ByteArrayOutputStream
import javax.swing.SwingUtilities
import java.net.StandardProtocolFamily
import java.net.UnixDomainSocketAddress
import java.nio.ByteBuffer
import java.nio.channels.ServerSocketChannel
import java.nio.file.Files
import java.nio.file.Path
import java.util.Timer
import kotlin.concurrent.schedule
import kotlin.concurrent.thread
import kotlin.system.exitProcess
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.encodeToJsonElement
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonPrimitive

/**
 * Development only: `./gradlew runFake` opens the window against a fake service that acts like the real one,
 * and `-PfakeArgs=<scenario>` picks the starting state. The scenario can be switched while the window is open:
 *
 *     echo "scenario connected" | nc -U <control socket printed on start>
 *
 * Commands: `scenario <name>`, `phase <phase>`, `error <code|none>`, `access_error <code|none>`, `failover <node>`, `down`,
 * `up`, `quit`, and for driving the window without a mouse: `click <x> <y>` (window content points), `type <text>`,
 * `key escape`, `clipboard <text>`, `minimize`, `restore`.
 */
fun main(args: Array<String>) {
    val directory = Files.createTempDirectory("wv")
    val service = FakeService(directory.resolve("s.sock")).start()
    val demo = DemoService(service)
    demo.scenario(args.firstOrNull() ?: "catalog")
    val control = directory.resolve("c.sock")
    var window: ComposeWindow? = null
    controlSocket(control) { command ->
        val target = window
        if (target != null) WindowDriver(target).command(command) ?: demo.command(command) else demo.command(command)
    }
    println("Fake service: ${service.path}")
    println("Control: $control")
    System.out.flush()
    runWayveil(service.path) { window = it }
    service.stop()
    exitProcess(0)
}

private fun controlSocket(path: Path, run: (String) -> String) {
    val server = ServerSocketChannel.open(StandardProtocolFamily.UNIX)
    server.bind(UnixDomainSocketAddress.of(path))
    thread(isDaemon = true) {
        while (true) {
            val channel = server.accept()
            thread(isDaemon = true) {
                channel.use {
                    val text = ByteArrayOutputStream()
                    val buffer = ByteBuffer.allocate(1024)
                    while (true) {
                        buffer.clear()
                        if (it.read(buffer) < 0) break
                        text.write(buffer.array(), 0, buffer.position())
                        if (text.toString().contains('\n')) break
                    }
                    val reply = try { run(text.toString().trim()) } catch (failure: Exception) { "error: ${failure.message}" }
                    it.write(ByteBuffer.wrap((reply + "\n").toByteArray()))
                }
            }
        }
    }
}

/** The fake service's behaviour: connects in a second and a half, carries traffic, activates invitations. */
class DemoService(private val service: FakeService) {
    private val timer = Timer(true)
    private var traffic: java.util.TimerTask? = null
    private var routing = RoutingInfo(categories = demoCategories, direct = listOf("example.org"), proxy = emptyList())

    init {
        service.handler = ::handle
    }

    private val catalog = CatalogSummary(
        label = "Wayveil · Family",
        expiresAt = 1_798_675_200,
        nodes = listOf(
            NodeSummary("ams", "Amsterdam", "Netherlands", 1000, ready = true),
            NodeSummary("hel", "Helsinki", "Finland", 10_000, ready = true),
            NodeSummary("fra", "Frankfurt", "Germany", 1000, ready = false),
        ),
    )

    fun scenario(name: String) {
        stopTraffic()
        val base = ServiceState(version = "0.1.0")
        val managed = base.copy(mode = Mode.MANAGED, access = AccessSummary(activated = true), catalog = catalog, selectedNode = "ams",
            nodeSelection = NodeSelection.AUTO)
        service.update {
            when (name) {
                "none" -> base
                "static" -> base.copy(mode = Mode.STATIC, profile = ProfileSummary("Home server", "vpn.example.net"))
                "catalog" -> managed
                "pinned" -> managed.copy(selectedNode = "hel", nodeSelection = NodeSelection.PINNED)
                // A service from before automatic node choice.
                "legacy" -> managed.copy(nodeSelection = null)
                "connecting" -> managed.copy(phase = Phase.CONNECTING)
                "connected" -> managed.copy(phase = Phase.CONNECTED,
                    stats = TunnelStats(rx = 734_003_200, tx = 52_428_800, connectedAt = System.currentTimeMillis() / 1000 - 1800))
                "error" -> managed.copy(phase = Phase.ERROR, error = "server_not_ready")
                "pending" -> base.copy(mode = Mode.MANAGED, access = AccessSummary(pending = true), loading = true)
                "activating" -> managed.copy(selectedNode = "fra",
                    catalog = catalog.copy(nodes = catalog.nodes.map { it.copy(ready = false) }))
                "expired" -> managed.copy(accessError = "access_expired")
                else -> error("Unknown scenario $name")
            }
        }
        if (service.state.phase == Phase.CONNECTED) startTraffic()
    }

    fun command(text: String): String {
        val parts = text.split(' ', limit = 2)
        val argument = parts.getOrNull(1)?.trim()
        when (parts[0]) {
            "scenario" -> scenario(checkNotNull(argument))
            "phase" -> { service.update { it.copy(phase = checkNotNull(argument)) }; if (argument == Phase.CONNECTED) startTraffic() else stopTraffic() }
            "error" -> service.update { it.copy(error = argument.takeIf { it != "none" }) }
            "access_error" -> service.update { it.copy(accessError = argument.takeIf { it != "none" }) }
            // The service moving to another node on its own, as it does when the current one stops responding.
            "failover" -> service.update { it.copy(selectedNode = checkNotNull(argument)) }
            "down" -> service.stop()
            "up" -> service.start()
            "quit" -> exitProcess(0)
            else -> return "unknown command"
        }
        return "ok"
    }

    private fun later(millis: Long, action: () -> Unit) { timer.schedule(millis) { action() } }

    private fun startTraffic() {
        stopTraffic()
        var step = 0
        traffic = timer.schedule(0, 250) {
            step++
            // About 38 Mbit/s down and 3 Mbit/s up, wavering a little.
            val down = (1_200_000 + 300_000 * kotlin.math.sin(step / 6.0)).toLong()
            val up = (90_000 + 20_000 * kotlin.math.cos(step / 5.0)).toLong()
            service.update { it.copy(stats = it.stats.copy(rx = it.stats.rx + down, tx = it.stats.tx + up)) }
        }
    }

    private fun stopTraffic() { traffic?.cancel(); traffic = null }

    private fun state(): JsonElement = WireJson.encodeToJsonElement(service.state)

    private fun handle(method: String, params: JsonObject): JsonElement {
        val state = service.state
        when (method) {
            "status" -> return state()
            "connect" -> {
                if (state.mode == Mode.NONE) throw ServiceException("profile_required")
                if (state.running) return state()
                service.update { it.copy(phase = Phase.CONNECTING, error = null) }
                later(1_800) {
                    if (service.state.phase != Phase.CONNECTING) return@later
                    service.update { it.copy(phase = Phase.CONNECTED, stats = TunnelStats(connectedAt = System.currentTimeMillis() / 1000)) }
                    startTraffic()
                }
            }
            "disconnect" -> {
                stopTraffic()
                service.update { it.copy(phase = Phase.DISCONNECTING, error = null) }
                Thread.sleep(600)
                service.update { it.copy(phase = Phase.DISCONNECTED, stats = TunnelStats()) }
            }
            "activate" -> {
                if (state.running) throw ServiceException("disconnect_first")
                if (state.access.activated) throw ServiceException("already_activated")
                val text = FakeService.text(params, "text").trim()
                if (!Regex("(https://link\\.chromvoid\\.com/?|wayveil://invite)#[A-Za-z0-9_-]{43}").matches(text)) throw ServiceException("invalid_invitation")
                service.update { it.copy(loading = true) }
                Thread.sleep(1_200)
                service.update {
                    it.copy(mode = Mode.MANAGED, access = AccessSummary(activated = true), nodeSelection = NodeSelection.AUTO, loading = false, profile = null,
                        catalog = catalog.copy(nodes = catalog.nodes.map { node -> node.copy(ready = false) }), selectedNode = "")
                }
                later(5_000) { service.update { it.copy(catalog = catalog, selectedNode = "ams") } }
            }
            "import_profile" -> {
                if (state.running) throw ServiceException("disconnect_first")
                val text = FakeService.text(params, "text").trim()
                if (!text.startsWith("hysteria2://") && !text.startsWith("{")) throw ServiceException("invalid_profile")
                service.update { it.copy(mode = if (it.managed) Mode.MANAGED else Mode.STATIC, profile = ProfileSummary("Home server", "vpn.example.net")) }
            }
            "remove_profile" -> service.update { it.copy(mode = if (it.managed) Mode.MANAGED else Mode.NONE, profile = null) }
            "remove_access" -> {
                service.update { it.copy(loading = true) }
                Thread.sleep(500)
                service.update { it.copy(mode = if (it.profile != null) Mode.STATIC else Mode.NONE, access = AccessSummary(), catalog = null, selectedNode = "", loading = false, accessError = null) }
            }
            "refresh" -> {
                service.update { it.copy(loading = true) }
                Thread.sleep(900)
                service.update { it.copy(loading = false, accessError = null) }
            }
            "select" -> {
                if (state.running) throw ServiceException("disconnect_first")
                val node = FakeService.text(params, "node")
                // An empty node hands the choice back to the service, which keeps the node it is on.
                if (node.isEmpty() && state.nodeSelection != null) service.update { it.copy(nodeSelection = NodeSelection.AUTO) }
                else {
                    if (state.catalog?.nodes?.any { it.id == node && it.ready } != true) throw ServiceException("node_unavailable")
                    service.update { it.copy(selectedNode = node, nodeSelection = it.nodeSelection?.let { NodeSelection.PINNED }) }
                }
            }
            "routing" -> return WireJson.encodeToJsonElement(routing)
            "set_overrides" -> {
                fun list(name: String) = (params[name] as JsonArray).jsonArray.map { it.jsonPrimitive.content }
                routing = routing.copy(direct = list("direct"), proxy = list("proxy"))
            }
            else -> throw ServiceException("unknown_method")
        }
        return state()
    }

    companion object {
        val demoCategories = listOf(
            RoutingCategory("ru-tld", mapOf("ru" to "Российские доменные зоны", "en" to "Russian domain zones"), listOf("ru", "su", "xn--p1ai")),
            RoutingCategory("vk-yandex", mapOf("ru" to "VK и Яндекс", "en" to "VK and Yandex"), listOf("yandex.net", "yastatic.net", "vk.com", "userapi.com", "yandexcloud.net")),
            RoutingCategory("ru-services", mapOf("ru" to "Российские сервисы вне зоны .ru", "en" to "Russian services outside .ru"), listOf("emias.info", "sypexgeo.net")),
        )
    }
}

/** Sends synthetic input to the window, so screenshots of sheets and dialogs need no real mouse. */
private class WindowDriver(private val window: ComposeWindow) {
    fun command(text: String): String? {
        val parts = text.split(' ', limit = 2)
        when (parts[0]) {
            "click" -> {
                val (x, y) = parts[1].trim().split(' ').map { it.toInt() }
                SwingUtilities.invokeAndWait { click(x, y) }
            }
            "type" -> SwingUtilities.invokeAndWait { parts[1].forEach { key(KeyEvent.KEY_TYPED, KeyEvent.VK_UNDEFINED, it) } }
            "key" -> SwingUtilities.invokeAndWait {
                val code = when (parts[1].trim()) { "escape" -> KeyEvent.VK_ESCAPE; "enter" -> KeyEvent.VK_ENTER; else -> error("Unknown key") }
                key(KeyEvent.KEY_PRESSED, code, KeyEvent.CHAR_UNDEFINED)
                key(KeyEvent.KEY_RELEASED, code, KeyEvent.CHAR_UNDEFINED)
            }
            "minimize" -> SwingUtilities.invokeAndWait { window.extendedState = java.awt.Frame.ICONIFIED }
            "restore" -> SwingUtilities.invokeAndWait { window.extendedState = java.awt.Frame.NORMAL; window.toFront() }
            "clipboard" -> Toolkit.getDefaultToolkit().systemClipboard.setContents(StringSelection(parts[1]), null)
            else -> return null
        }
        return "ok"
    }

    private fun target() = window.focusOwner ?: SwingUtilities.getDeepestComponentAt(window.contentPane, 10, 10) ?: window.contentPane

    private fun click(x: Int, y: Int) {
        val root = window.contentPane
        val component = SwingUtilities.getDeepestComponentAt(root, x, y) ?: root
        val point = SwingUtilities.convertPoint(root, x, y, component)
        val now = System.currentTimeMillis()
        component.dispatchEvent(MouseEvent(component, MouseEvent.MOUSE_MOVED, now, 0, point.x, point.y, 0, false, MouseEvent.NOBUTTON))
        component.dispatchEvent(MouseEvent(component, MouseEvent.MOUSE_PRESSED, now, MouseEvent.BUTTON1_DOWN_MASK, point.x, point.y, 1, false, MouseEvent.BUTTON1))
        component.dispatchEvent(MouseEvent(component, MouseEvent.MOUSE_RELEASED, now + 50, 0, point.x, point.y, 1, false, MouseEvent.BUTTON1))
        component.dispatchEvent(MouseEvent(component, MouseEvent.MOUSE_CLICKED, now + 50, 0, point.x, point.y, 1, false, MouseEvent.BUTTON1))
    }

    private fun key(id: Int, code: Int, char: Char) {
        val component = target()
        component.dispatchEvent(KeyEvent(component, id, System.currentTimeMillis(), 0, code, char))
    }
}

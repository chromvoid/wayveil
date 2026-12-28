package app.wayveil.desktop

import java.io.ByteArrayOutputStream
import java.io.IOException
import java.net.StandardProtocolFamily
import java.net.UnixDomainSocketAddress
import java.nio.ByteBuffer
import java.nio.channels.ServerSocketChannel
import java.nio.channels.SocketChannel
import java.nio.file.Files
import java.nio.file.Path
import java.util.concurrent.CopyOnWriteArrayList
import kotlin.concurrent.thread
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.encodeToJsonElement
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.longOrNull
import kotlinx.serialization.json.put

/**
 * An in-process stand-in for `wayveil daemon`: the same newline-delimited JSON over a Unix socket, with `subscribe`
 * pushing every state. [handler] answers the other methods; throwing [ServiceException] sends that error code.
 */
class FakeService(val path: Path) : AutoCloseable {
    @Volatile var state = ServiceState(version = "0.1.0")
        private set
    @Volatile var handler: (String, JsonObject) -> JsonElement = { method, _ ->
        if (method == "status") WireJson.encodeToJsonElement(state) else throw ServiceException("unknown_method")
    }
    /** Sent to every new client before it is closed, as the service does for refused peers; null serves normally. */
    @Volatile var refuseWith: String? = null
    val requests = CopyOnWriteArrayList<Pair<String, JsonObject>>()

    private var server: ServerSocketChannel? = null
    private val clients = CopyOnWriteArrayList<Client>()

    private inner class Client(val channel: SocketChannel) {
        @Volatile var subscribed = false
        private val lock = Any()
        fun send(value: JsonElement) = synchronized(lock) {
            val buffer = ByteBuffer.wrap((value.toString() + "\n").toByteArray())
            try { while (buffer.hasRemaining()) channel.write(buffer) } catch (_: IOException) { }
        }
    }

    fun start(): FakeService {
        Files.deleteIfExists(path)
        val socket = ServerSocketChannel.open(StandardProtocolFamily.UNIX)
        socket.bind(UnixDomainSocketAddress.of(path))
        server = socket
        thread(isDaemon = true, name = "fake-service") {
            while (true) {
                val channel = try { socket.accept() } catch (_: IOException) { break }
                val client = Client(channel)
                refuseWith?.let { code ->
                    client.send(buildJsonObject { put("id", JsonNull); put("error", error(code)) })
                    channel.close()
                    continue
                }
                clients += client
                thread(isDaemon = true, name = "fake-client") { serve(client) }
            }
        }
        return this
    }

    /** Stops listening and drops every client, like a stopped service. */
    fun stop() {
        server?.close()
        server = null
        clients.forEach { it.channel.close() }
        clients.clear()
        Files.deleteIfExists(path)
    }

    override fun close() = stop()

    /** Changes the state and publishes it to the subscribers. */
    fun update(transform: (ServiceState) -> ServiceState) {
        val next = synchronized(this) { transform(state).also { state = it } }
        val event = buildJsonObject {
            put("event", "state")
            put("state", WireJson.encodeToJsonElement(next))
        }
        clients.filter { it.subscribed }.forEach { it.send(event) }
    }

    private fun error(code: String) = buildJsonObject { put("code", code); put("message", code) }

    private fun serve(client: Client) {
        val buffer = ByteBuffer.allocate(4096)
        val line = ByteArrayOutputStream()
        try {
            while (true) {
                buffer.clear()
                if (client.channel.read(buffer) < 0) break
                buffer.flip()
                while (buffer.hasRemaining()) {
                    val byte = buffer.get()
                    if (byte != '\n'.code.toByte()) { line.write(byte.toInt()); continue }
                    val message = WireJson.parseToJsonElement(line.toString(Charsets.UTF_8)).jsonObject
                    line.reset()
                    val id = message["id"]?.jsonPrimitive?.longOrNull
                    val method = message["method"]?.jsonPrimitive?.content.orEmpty()
                    val params = message["params"] as? JsonObject ?: JsonObject(emptyMap())
                    requests += method to params
                    if (method == "subscribe") {
                        client.send(buildJsonObject { put("id", id); put("result", JsonObject(emptyMap())) })
                        client.subscribed = true
                        client.send(buildJsonObject { put("event", "state"); put("state", WireJson.encodeToJsonElement(state)) })
                        continue
                    }
                    // Requests are answered off the reading thread, so a slow method does not hold up the others.
                    thread(isDaemon = true) {
                        val reply = try {
                            buildJsonObject { put("id", id); put("result", handler(method, params)) }
                        } catch (failure: ServiceException) {
                            buildJsonObject { put("id", id); put("error", error(failure.code)) }
                        }
                        client.send(reply)
                    }
                }
            }
        } catch (_: IOException) {
        } finally {
            clients.remove(client)
            client.channel.close()
        }
    }

    companion object {
        /** A short socket path: Unix socket paths are limited to about 100 bytes. */
        fun temporaryPath(): Path = Files.createTempDirectory("wv").resolve("s.sock")

        fun text(params: JsonObject, name: String) = (params[name] as? JsonPrimitive)?.content.orEmpty()
    }
}

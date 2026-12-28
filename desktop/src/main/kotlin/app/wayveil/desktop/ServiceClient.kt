package app.wayveil.desktop

import java.io.ByteArrayOutputStream
import java.io.IOException
import java.net.StandardProtocolFamily
import java.net.UnixDomainSocketAddress
import java.nio.ByteBuffer
import java.nio.channels.SocketChannel
import java.nio.file.Path
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.atomic.AtomicLong
import kotlin.time.Duration
import kotlin.time.Duration.Companion.milliseconds
import kotlin.time.Duration.Companion.minutes
import kotlin.time.Duration.Companion.seconds
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.TimeoutCancellationException
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.decodeFromJsonElement
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.longOrNull
import kotlinx.serialization.json.put

val DEFAULT_SOCKET = if (System.getProperty("os.name").startsWith("Windows", ignoreCase = true)) {
    Path.of(System.getenv("ProgramData") ?: "C:\\ProgramData", "Wayveil", "wayveil.sock").toString()
} else {
    "/run/wayveil/wayveil.sock"
}

/** The same line limit as the service (daemon.MaxLineBytes). */
private const val MAX_LINE_BYTES = 64 * 1024

val WireJson = Json {
    ignoreUnknownKeys = true
    // The service writes nil Go slices as null; they read as empty lists.
    coerceInputValues = true
    explicitNulls = false
}

/** What the window knows about the service. */
sealed interface ServiceLink {
    /** The first connection attempt has not finished yet. */
    data object Starting : ServiceLink
    /** Nothing listens on the socket: the service is stopped or restarting. */
    data object NotRunning : ServiceLink
    /** The service refused this user. */
    data object Forbidden : ServiceLink
    data class Ready(val state: ServiceState) : ServiceLink
}

/** A failed call, with the service's error code (or `unavailable` when the service could not be reached). */
class ServiceException(val code: String) : Exception(code)

/**
 * One connection to the service's Unix socket: `subscribe` keeps [link] up to date and [call] sends requests that are
 * answered by id over the same connection. When the service is not running or restarts, it reconnects with backoff.
 */
class ServiceClient(
    private val path: Path,
    private val scope: CoroutineScope,
    private val minBackoff: Duration = 250.milliseconds,
    private val maxBackoff: Duration = 3.seconds,
    private val requestTimeout: Duration = 2.minutes,
) {
    private val mutableLink = MutableStateFlow<ServiceLink>(ServiceLink.Starting)
    val link: StateFlow<ServiceLink> = mutableLink.asStateFlow()

    private val ids = AtomicLong(0)
    private val pending = ConcurrentHashMap<Long, CompletableDeferred<JsonElement>>()
    private val writeLock = Mutex()
    @Volatile private var channel: SocketChannel? = null
    @Volatile private var closed = false
    private var job: Job? = null

    fun start(): ServiceClient {
        check(job == null) { "Already started" }
        job = scope.launch(Dispatchers.IO) { run() }
        return this
    }

    fun close() {
        closed = true
        job?.cancel()
        channel?.close()
    }

    /** Sends [method] and returns its result; throws [ServiceException] with the service's code on failure. */
    suspend fun call(method: String, params: JsonObject = JsonObject(emptyMap())): JsonElement {
        val current = channel ?: throw ServiceException("unavailable")
        val id = ids.incrementAndGet()
        val reply = CompletableDeferred<JsonElement>()
        pending[id] = reply
        try {
            val line = buildJsonObject {
                put("id", id)
                put("method", method)
                put("params", params)
            }.toString()
            if (line.toByteArray().size > MAX_LINE_BYTES) throw ServiceException("invalid_request")
            try { send(current, line) } catch (_: IOException) { throw ServiceException("unavailable") }
            return try { withTimeout(requestTimeout) { reply.await() } }
            catch (_: TimeoutCancellationException) { throw ServiceException("unavailable") }
        } finally {
            pending.remove(id)
        }
    }

    suspend inline fun <reified T> request(method: String, params: JsonObject = JsonObject(emptyMap())): T =
        WireJson.decodeFromJsonElement(call(method, params))

    private suspend fun send(target: SocketChannel, line: String) = writeLock.withLock {
        withContext(Dispatchers.IO) {
            val buffer = ByteBuffer.wrap((line + "\n").toByteArray())
            while (buffer.hasRemaining()) target.write(buffer)
        }
    }

    private suspend fun run() {
        var backoff = minBackoff
        while (scope.isActive && !closed) {
            val opened = try {
                SocketChannel.open(StandardProtocolFamily.UNIX).also { socket ->
                    try { socket.connect(UnixDomainSocketAddress.of(path)) }
                    catch (failure: IOException) { socket.close(); throw failure }
                }
            } catch (_: IOException) { null }
            var forbidden = false
            if (opened != null) {
                channel = opened
                try {
                    forbidden = serve(opened) { backoff = minBackoff }
                } catch (_: IOException) {
                } finally {
                    channel = null
                    opened.close()
                    pending.values.forEach { it.completeExceptionally(ServiceException("unavailable")) }
                }
            }
            if (closed) return
            mutableLink.value = if (forbidden) ServiceLink.Forbidden else ServiceLink.NotRunning
            delay(backoff)
            backoff = (backoff * 2).coerceAtMost(maxBackoff)
        }
    }

    /** Subscribes and reads until the connection closes; returns whether the service refused this user. */
    private suspend fun serve(socket: SocketChannel, onState: () -> Unit): Boolean {
        val subscribeId = ids.incrementAndGet()
        send(socket, buildJsonObject {
            put("id", subscribeId)
            put("method", "subscribe")
            put("params", JsonObject(emptyMap()))
        }.toString())
        var forbidden = false
        val buffer = ByteBuffer.allocate(16 * 1024)
        val line = ByteArrayOutputStream()
        while (true) {
            buffer.clear()
            if (socket.read(buffer) < 0) return forbidden
            buffer.flip()
            while (buffer.hasRemaining()) {
                val byte = buffer.get()
                if (byte != '\n'.code.toByte()) {
                    if (line.size() > MAX_LINE_BYTES) throw IOException("Line too long")
                    line.write(byte.toInt())
                    continue
                }
                val text = line.toString(Charsets.UTF_8)
                line.reset()
                val message = try { WireJson.parseToJsonElement(text).jsonObject } catch (_: Exception) { continue }
                if (message["event"]?.jsonPrimitive?.content == "state") {
                    val state = try { WireJson.decodeFromJsonElement<ServiceState>(message.getValue("state")) }
                    catch (_: Exception) { continue }
                    mutableLink.value = ServiceLink.Ready(state)
                    onState()
                    continue
                }
                val id = (message["id"] as? JsonPrimitive)?.longOrNull
                val error = (message["error"] as? JsonObject)?.get("code")?.jsonPrimitive?.content
                if (id == null) {
                    // Refusals that are not answers to a request come before the service closes the connection.
                    if (error == "forbidden") forbidden = true
                    continue
                }
                if (id == subscribeId) {
                    if (error == "forbidden") forbidden = true
                    continue
                }
                val reply = pending[id] ?: continue
                if (error != null) reply.completeExceptionally(ServiceException(error))
                else reply.complete(message["result"] ?: JsonNull)
            }
        }
    }
}

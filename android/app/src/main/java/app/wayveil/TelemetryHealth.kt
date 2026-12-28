package app.wayveil

import android.app.ApplicationExitInfo
import java.io.ByteArrayOutputStream
import java.io.IOException
import java.io.InputStream
import java.nio.ByteBuffer
import java.nio.charset.CodingErrorAction
import java.util.Collections
import java.util.IdentityHashMap
import java.util.TreeMap

internal data class HealthEvent(
    val name: String,
    val severity: Severity = Severity.INFO,
    val body: String? = null,
    val attributes: Map<String, Any?> = emptyMap(),
)

internal class TelemetryLifecycle(private val clock: () -> Long, private val write: (HealthEvent) -> Unit) {
    private val started = IdentityHashMap<Any, Long>()

    fun pre(activity: Any) { started[activity] = clock() }

    fun post(activity: Any, event: String) {
        val duration = clock() - checkNotNull(started.remove(activity))
        if (duration > 100) write(HealthEvent("app.lifecycle", attributes = mapOf(
            "lifecycle.event" to event, "duration_ms" to duration)))
    }
}

internal class TelemetryCrashHandler(
    private val previous: Thread.UncaughtExceptionHandler?,
    private val write: (HealthEvent) -> Unit,
) : Thread.UncaughtExceptionHandler {
    override fun uncaughtException(thread: Thread, error: Throwable) {
        try {
            val seen = Collections.newSetFromMap(IdentityHashMap<Throwable, Boolean>())
            val body = buildString {
                var cause: Throwable? = error
                while (cause != null && seen.add(cause)) {
                    if (isNotEmpty()) append("\nCaused by: ")
                    append(cause.javaClass.name)
                    append('\n')
                    append(healthStack(cause.stackTrace))
                    cause = cause.cause
                }
            }
            write(HealthEvent("app.crash", Severity.FATAL, body,
                mapOf("thread.name" to thread.name) + TelemetryEncoding.describe(error)))
        } catch (_: Throwable) {
            // A diagnostic failure must not replace the process's existing crash handling.
        } finally {
            previous?.uncaughtException(thread, error)
        }
    }
}

private fun healthStack(frames: Array<StackTraceElement>): String = frames.take(64).joinToString("\n") {
    "    at ${it.className}.${it.methodName}(${it.fileName ?: "Unknown Source"}:${it.lineNumber})"
}

internal data class PreviousExit(
    val timestamp: Long,
    val reason: Int,
    val status: Int,
    val importance: Int,
    val description: String?,
    val pssKb: Long,
    val rssKb: Long,
    val trace: () -> InputStream? = { null },
)

internal object TelemetryExitHistory {
    fun collect(exits: List<PreviousExit>, after: Long, write: (HealthEvent) -> Unit, checkpoint: (Long) -> Unit) {
        val fresh = exits.filter { it.timestamp > after }.sortedBy { it.timestamp }
        fresh.forEach { exit ->
            var nativeTraceAvailable = false
            val native = if (exit.reason == ApplicationExitInfo.REASON_CRASH_NATIVE) try {
                exit.trace()?.use {
                    nativeTraceAvailable = true
                    NativeTombstone.read(it)
                }
            } catch (_: Exception) { null } else null
            val body = if (exit.reason == ApplicationExitInfo.REASON_ANR) try {
                exit.trace()?.use(::mainTrace)
            } catch (_: IOException) { null } else native?.body
            write(HealthEvent("app.exit.previous", body = body, attributes = mapOf(
                "exit.reason" to reasonName(exit.reason),
                "exit.status" to exit.status,
                "exit.importance" to exit.importance,
                "exit.description" to exit.description?.let {
                    TelemetryEncoding.describe(IllegalStateException(it))["error.message"]
                },
                "exit.pss_kb" to exit.pssKb,
                "exit.rss_kb" to exit.rssKb,
                "exit.at" to exit.timestamp,
            ) + when {
                native != null -> native.attributes
                nativeTraceAvailable -> mapOf("exit.trace" to "unreadable")
                else -> emptyMap()
            }))
        }
        fresh.lastOrNull()?.let { checkpoint(it.timestamp) }
    }

    private fun reasonName(reason: Int): String = when (reason) {
        ApplicationExitInfo.REASON_ANR -> "ANR"
        ApplicationExitInfo.REASON_CRASH -> "CRASH"
        ApplicationExitInfo.REASON_CRASH_NATIVE -> "CRASH_NATIVE"
        ApplicationExitInfo.REASON_DEPENDENCY_DIED -> "DEPENDENCY_DIED"
        ApplicationExitInfo.REASON_EXCESSIVE_RESOURCE_USAGE -> "EXCESSIVE_RESOURCE_USAGE"
        ApplicationExitInfo.REASON_EXIT_SELF -> "EXIT_SELF"
        ApplicationExitInfo.REASON_FREEZER -> "FREEZER"
        ApplicationExitInfo.REASON_INITIALIZATION_FAILURE -> "INITIALIZATION_FAILURE"
        ApplicationExitInfo.REASON_LOW_MEMORY -> "LOW_MEMORY"
        ApplicationExitInfo.REASON_OTHER -> "OTHER"
        ApplicationExitInfo.REASON_PACKAGE_STATE_CHANGE -> "PACKAGE_STATE_CHANGE"
        ApplicationExitInfo.REASON_PACKAGE_UPDATED -> "PACKAGE_UPDATED"
        ApplicationExitInfo.REASON_PERMISSION_CHANGE -> "PERMISSION_CHANGE"
        ApplicationExitInfo.REASON_SIGNALED -> "SIGNALED"
        ApplicationExitInfo.REASON_USER_REQUESTED -> "USER_REQUESTED"
        ApplicationExitInfo.REASON_USER_STOPPED -> "USER_STOPPED"
        else -> "UNKNOWN"
    }

    private fun mainTrace(stream: InputStream): String? {
        val input = stream.buffered()
        val prefix = "\"main\"".toByteArray(Charsets.UTF_8)
        var matched = 0
        var lineStart = true
        while (true) {
            val byte = input.read()
            if (byte == -1) return null
            if (lineStart) {
                if (byte == prefix[matched].toInt()) {
                    matched++
                    if (matched == prefix.size) break
                } else {
                    matched = 0
                    lineStart = false
                }
            }
            if (byte == '\n'.code) {
                matched = 0
                lineStart = true
            }
        }
        val output = ByteArrayOutputStream(16 * 1024)
        output.write(prefix)
        val buffer = ByteArray(4096)
        while (output.size() < 16 * 1024) {
            val count = input.read(buffer, 0, minOf(buffer.size, 16 * 1024 - output.size()))
            if (count == -1) break
            output.write(buffer, 0, count)
        }
        return Charsets.UTF_8.newDecoder().onMalformedInput(CodingErrorAction.IGNORE)
            .decode(ByteBuffer.wrap(output.toByteArray())).toString()
    }
}

// Field numbers follow system/core/debuggerd/proto/tombstone.proto in AOSP.
private class NativeTombstone(val body: String, val attributes: Map<String, Any?>) {
    companion object {
        fun read(stream: InputStream): NativeTombstone {
            val limit = 4 * 1024 * 1024
            val output = ByteArrayOutputStream()
            val buffer = ByteArray(8192)
            while (output.size() < limit) {
                val count = stream.read(buffer, 0, minOf(buffer.size, limit - output.size()))
                if (count == -1) break
                output.write(buffer, 0, count)
            }
            require(output.size() < limit) { "Tombstone exceeds the read limit" }
            var tid = 0L
            var signal: Signal? = null
            var abort = ""
            val threads = mutableListOf<NativeThread>()
            ProtoReader(output.toByteArray()).fields { field ->
                when (field) {
                    6 -> tid = number()
                    10 -> signal = Signal(message())
                    14 -> abort = text()
                    16 -> message().fields { entry ->
                        when (entry) {
                            1 -> number()
                            2 -> threads += NativeThread(message())
                            else -> skip()
                        }
                    }
                    else -> skip()
                }
            }
            val info = requireNotNull(signal)
            require(info.name.isNotEmpty()) { "Missing tombstone signal name" }
            val thread = requireNotNull(threads.firstOrNull { it.id == tid })
            val body = buildString {
                append("signal ${info.number} (${info.name}), code ${info.code} (${info.codeName})")
                if (info.hasFaultAddress) append(", fault addr 0x${info.faultAddress.hex()}")
                if (abort.isNotEmpty()) append("\nAbort message: $abort")
                append("\nThread: ${thread.name}")
                thread.frames.forEachIndexed { index, frame ->
                    append("\n#${index.toString().padStart(2, '0')} pc ${frame.relPc.hex().padStart(16, '0')} ${frame.file}")
                    if (frame.fileMapOffset != 0L) append(" (offset 0x${frame.fileMapOffset.hex()})")
                    if (frame.function.isNotEmpty()) append(" (${frame.function}+${frame.functionOffset})")
                    if (frame.buildId.isNotEmpty()) append(" (BuildId: ${frame.buildId})")
                }
            }
            return NativeTombstone(TelemetryEncoding.utf8Prefix(body, 16 * 1024), buildMap {
                put("exit.signal", info.name)
                thread.frames.firstOrNull()?.let { put("exit.top_frame", "${it.file} ${it.relPc.hex().padStart(16, '0')}") }
            })
        }
    }
}

private fun Long.hex(): String = java.lang.Long.toHexString(this)

private class Signal(reader: ProtoReader) {
    var number = 0L
    var name = ""
    var code = 0L
    var codeName = ""
    var hasFaultAddress = false
    var faultAddress = 0L
    init {
        reader.fields { field ->
            when (field) {
                1 -> number = number().toInt().toLong()
                2 -> name = text()
                3 -> code = number().toInt().toLong()
                4 -> codeName = text()
                8 -> hasFaultAddress = number() != 0L
                9 -> faultAddress = number()
                else -> skip()
            }
        }
    }
}

private class NativeThread(reader: ProtoReader) {
    var id = 0L
    var name = ""
    val frames = mutableListOf<NativeFrame>()
    init {
        reader.fields { field ->
            when (field) {
                1 -> id = number()
                2 -> name = text()
                4 -> if (frames.size < 32) frames += NativeFrame(message()) else skip()
                else -> skip()
            }
        }
    }
}

private class NativeFrame(reader: ProtoReader) {
    var relPc = 0L
    var function = ""
    var functionOffset = 0L
    var file = ""
    var fileMapOffset = 0L
    var buildId = ""
    init {
        reader.fields { field ->
            when (field) {
                1 -> relPc = number()
                2 -> number() // Absolute pc is not stable across runs; grouping uses rel_pc.
                4 -> function = text()
                5 -> functionOffset = number()
                6 -> file = text().substringAfterLast('/')
                7 -> fileMapOffset = number()
                8 -> buildId = text()
                else -> skip()
            }
        }
    }
}

private class ProtoReader(private val bytes: ByteArray, private var position: Int = 0, private val end: Int = bytes.size) {
    private var wire = 0

    fun fields(read: ProtoReader.(Int) -> Unit) {
        while (position < end) {
            val tag = varint()
            require(tag in 1..0xffffffffL && tag ushr 3 != 0L) { "Invalid protobuf tag" }
            wire = (tag and 7).toInt()
            read((tag ushr 3).toInt())
        }
    }

    fun number(): Long {
        require(wire == 0) { "Expected protobuf varint" }
        return varint()
    }

    fun message(): ProtoReader {
        require(wire == 2) { "Expected protobuf length-delimited field" }
        val size = varint()
        require(size in 0..(end - position).toLong()) { "Truncated protobuf field" }
        val start = position
        position += size.toInt()
        return ProtoReader(bytes, start, position)
    }

    fun text(): String {
        val value = message()
        return Charsets.UTF_8.newDecoder().decode(ByteBuffer.wrap(bytes, value.position, value.end - value.position)).toString()
    }

    fun skip() {
        when (wire) {
            0 -> varint()
            1 -> advance(8)
            2 -> message()
            5 -> advance(4)
            else -> throw IllegalArgumentException("Unsupported protobuf wire type")
        }
    }

    private fun advance(count: Int) {
        require(count <= end - position) { "Truncated protobuf field" }
        position += count
    }

    private fun varint(): Long {
        var value = 0L
        for (shift in 0..63 step 7) {
            require(position < end) { "Truncated protobuf varint" }
            val byte = bytes[position++].toInt() and 0xff
            require(shift != 63 || byte <= 1) { "Protobuf varint overflow" }
            value = value or ((byte and 0x7f).toLong() shl shift)
            if (byte and 0x80 == 0) return value
        }
        throw IllegalArgumentException("Invalid protobuf varint")
    }
}

internal class TelemetryHangWatchdog(
    private val clock: () -> Long,
    private val post: (() -> Unit) -> Unit,
    private val stack: () -> Array<StackTraceElement>,
    private val write: (HealthEvent) -> Unit,
) {
    private class Probe(val startedAt: Long, var body: String? = null)
    private var active = false
    private var pending: Probe? = null

    @Synchronized fun foreground(value: Boolean) {
        active = value
        if (!value) pending = null
    }

    @Synchronized fun poll() {
        if (!active) return
        val probe = pending
        if (probe == null) {
            val next = Probe(clock())
            pending = next
            post { recovered(next) }
        } else if (probe.body == null && clock() - probe.startedAt >= 1500) {
            probe.body = healthStack(stack())
        }
    }

    fun mainResponsive() {
        val probe = synchronized(this) { pending } ?: return
        recovered(probe)
    }

    private fun recovered(probe: Probe) {
        val event = synchronized(this) {
            if (!active || pending !== probe) return
            pending = null
            probe.body?.let {
                HealthEvent("app.hang", Severity.WARN, it, mapOf("duration_ms" to clock() - probe.startedAt))
            }
        }
        if (event != null) write(event)
    }
}

internal class TelemetryFrames {
    private val durations = TreeMap<Long, Long>()
    private var total = 0L
    private var janky = 0L

    @Synchronized fun add(durationNanos: Long) {
        if (durationNanos < 0) return
        total++
        if (durationNanos > 32_000_000) janky++
        durations[durationNanos] = (durations[durationNanos] ?: 0) + 1
    }

    @Synchronized fun snapshot(): Map<String, Any?> {
        val rank = (total * 95 + 99) / 100
        var count = 0L
        val p95 = durations.entries.firstOrNull { count += it.value; count >= rank }?.key ?: 0L
        val result = mapOf("frames.total" to total, "frames.janky" to janky, "frames.p95_ms" to p95 / 1_000_000.0)
        durations.clear()
        total = 0
        janky = 0
        return result
    }
}

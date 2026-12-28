package app.wayveil

import android.system.ErrnoException
import android.system.OsConstants
import java.security.SecureRandom
import java.util.UUID
import kotlinx.serialization.json.*

enum class Severity(val number: Int) {
    TRACE(1), DEBUG(5), INFO(9), WARN(13), ERROR(17), FATAL(21)
}

/** The app that records an event, which can differ from the one that uploads it after an update. */
internal data class AppVersion(val name: String, val code: Int)

internal data class TelemetryRecord(val id: String, val timeMillis: Long, val json: String, val reportCode: String? = null) {
    val byteSize = json.toByteArray(Charsets.UTF_8).size
}

internal fun networkErrorAttributes(
    error: Throwable,
    names: (Throwable) -> Pair<String?, String?> = ::systemNetworkErrorNames,
): Map<String, Any?> {
    val seen = java.util.Collections.newSetFromMap(java.util.IdentityHashMap<Throwable, Boolean>())
    val attributes = linkedMapOf<String, Any?>()
    var cause: Throwable? = error
    while (cause != null && seen.add(cause)) {
        val (errno, gai) = names(cause)
        errno?.let { attributes.putIfAbsent("error.errno", it) }
        gai?.let { attributes.putIfAbsent("error.gai", it) }
        cause = cause.cause
    }
    return attributes
}

private fun systemNetworkErrorNames(error: Throwable): Pair<String?, String?> =
    (if (error is ErrnoException) OsConstants.errnoName(error.errno) else null) to
        (if (error.javaClass.name == "android.system.GaiException") gaiErrorName(error.message) else null)

// GaiException.error is hidden and blocked for target API 27+. Read only its fixed machine-code prefix.
private val gaiPrefix = Regex("^[A-Za-z_][A-Za-z0-9_]* failed: (EAI_[A-Z_]+) \\(")

internal fun gaiErrorName(message: String?, name: (String) -> String? = ::canonicalGaiName): String? =
    message?.let { gaiPrefix.find(it)?.groupValues?.get(1) }?.let(name)

private fun canonicalGaiName(name: String): String? {
    val code = when (name) {
        "EAI_AGAIN" -> OsConstants.EAI_AGAIN
        "EAI_BADFLAGS" -> OsConstants.EAI_BADFLAGS
        "EAI_FAIL" -> OsConstants.EAI_FAIL
        "EAI_FAMILY" -> OsConstants.EAI_FAMILY
        "EAI_MEMORY" -> OsConstants.EAI_MEMORY
        "EAI_NODATA" -> OsConstants.EAI_NODATA
        "EAI_NONAME" -> OsConstants.EAI_NONAME
        "EAI_OVERFLOW" -> OsConstants.EAI_OVERFLOW
        "EAI_SERVICE" -> OsConstants.EAI_SERVICE
        "EAI_SOCKTYPE" -> OsConstants.EAI_SOCKTYPE
        "EAI_SYSTEM" -> OsConstants.EAI_SYSTEM
        else -> return null
    }
    return OsConstants.gaiName(code)
}

internal object TelemetryEncoding {
    private const val RECORD_BYTES = 48 * 1024
    private const val CODE_ALPHABET = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
    private val random = SecureRandom()

    fun record(
        name: String, severity: Severity, body: String?, attributes: Map<String, Any?>,
        network: String, now: Long, id: String = UUID.randomUUID().toString(), version: AppVersion? = null,
    ): TelemetryRecord {
        val values = linkedMapOf<String, Any?>("event.id" to id, "network.type" to network)
        version?.let { values["service.version"] = it.name; values["service.version.code"] = it.code }
        val fixed = values.keys.toSet()
        attributes.entries.asSequence().filter { it.key !in fixed }
            .take(64 - fixed.size).forEach { values[it.key] = it.value }
        val bodyBytes = when (name) {
            "app.crash" -> RECORD_BYTES
            "app.exit.previous" -> 16 * 1024
            else -> 8192
        }
        var message = body?.let { utf8Prefix(it, bodyBytes) }
        fun encode() = buildJsonObject {
            put("timeUnixNano", (now * 1_000_000).toString())
            put("severityNumber", severity.number)
            put("severityText", severity.name)
            put("eventName", utf8Prefix(name, 2048))
            message?.let { put("body", buildJsonObject { put("stringValue", it) }) }
            put("attributes", attributeArray(values))
        }
        var json = encode().toString()
        // A record must fit even the anonymous request limit, including JSON escaping.
        while (json.toByteArray(Charsets.UTF_8).size > RECORD_BYTES) {
            if (name == "app.crash" && !message.isNullOrEmpty()) message = message?.let { it.take(it.length / 2) }
            else if (values.size > fixed.size) values.remove(values.keys.last())
            else if (!message.isNullOrEmpty()) message = message?.let { it.take(it.length / 2) }
            else break
            json = encode().toString()
        }
        val reportCode = if (name == "app.report") (values["report.code"] as? String)?.let { utf8Prefix(it, 2048) } else null
        return TelemetryRecord(id, now, json, reportCode)
    }

    fun batch(resource: Map<String, Any?>, records: List<TelemetryRecord>): ByteArray = buildString {
        append("{\"resourceLogs\":[{\"resource\":")
        append(buildJsonObject { put("attributes", attributeArray(resource)) })
        append(",\"scopeLogs\":[{\"scope\":{\"name\":\"app.wayveil\"},\"logRecords\":[")
        records.forEachIndexed { index, record ->
            if (index > 0) append(',')
            append(record.json)
        }
        append("]}]}]}")
    }.toByteArray(Charsets.UTF_8)

    fun batches(
        resource: Map<String, Any?>, records: List<TelemetryRecord>, maxBytes: Int = 200 * 1024,
    ): List<List<TelemetryRecord>> {
        val result = mutableListOf<List<TelemetryRecord>>()
        val envelopeBytes = batch(resource, emptyList()).size
        var size = envelopeBytes
        var current = mutableListOf<TelemetryRecord>()
        records.forEach { record ->
            val recordBytes = record.byteSize
            require(envelopeBytes + recordBytes <= maxBytes)
            val added = recordBytes + if (current.isEmpty()) 0 else 1
            if (current.size == 500 || size + added > maxBytes) {
                result += current
                current = mutableListOf()
                size = envelopeBytes
            }
            size += recordBytes + if (current.isEmpty()) 0 else 1
            current += record
        }
        if (current.isNotEmpty()) result += current
        return result
    }

    private fun attributeArray(attributes: Map<String, Any?>): JsonArray = buildJsonArray {
        attributes.forEach { (key, value) ->
            val encoded = when (value) {
                is String -> buildJsonObject { put("stringValue", utf8Prefix(value, 2048)) }
                is Boolean -> buildJsonObject { put("boolValue", value) }
                is Byte, is Short, is Int, is Long -> buildJsonObject { put("intValue", value.toString()) }
                is Float -> if (value.isFinite()) buildJsonObject { put("doubleValue", value.toDouble()) } else null
                is Double -> if (value.isFinite()) buildJsonObject { put("doubleValue", value) } else null
                else -> null
            }
            if (encoded != null) add(buildJsonObject {
                put("key", utf8Prefix(key, 2048)); put("value", encoded)
            })
        }
    }

    internal fun utf8Prefix(value: String, bytes: Int): String {
        val encoded = value.toByteArray(Charsets.UTF_8)
        if (encoded.size <= bytes) return value
        var end = bytes
        while (end > 0 && (encoded[end].toInt() and 0xc0) == 0x80) end--
        return String(encoded, 0, end, Charsets.UTF_8)
    }

    fun reportCode(): String = buildString(8) {
        repeat(8) { append(CODE_ALPHABET[random.nextInt(CODE_ALPHABET.length)]) }
    }

    private val url = Regex("(?i)\\b[a-z][a-z0-9+.-]*://[^\\s<>\\\"']+")
    private val ipv4 = Regex("(?<![\\w.])(?:[0-9]{1,3}\\.){3}[0-9]{1,3}(?![\\w.])")
    private val ipv6 = Regex("(?i)(?<![\\w:])\\[?(?=[0-9a-f:.]*:)(?:[0-9a-f]{0,4}:){2,}[0-9a-f:.]*(?:%[a-z0-9_.-]+)?\\]?(?![\\w])")
    private val host = Regex("(?i)(?<![\\w.-])(?:[\\p{L}0-9_][\\p{L}0-9_-]*\\.)+[\\p{L}][\\p{L}0-9-]*\\.?(?![\\w-])|\\blocalhost\\b")
    private val namedHost = Regex("""(?i)(\b(?:host(?:name)?|resolv(?:e|ing)(?:\s+host(?:name)?)?|connecting to|connect to)\b\s*[:=]?\s*["']?)([\p{L}0-9_][\p{L}0-9_.-]*)(?=["'\s,:;]|$)""")

    fun describe(t: Throwable): Map<String, Any?> {
        val seen = java.util.Collections.newSetFromMap(java.util.IdentityHashMap<Throwable, Boolean>())
        val causes = mutableListOf<String>()
        var cause = t.cause
        seen += t
        while (cause != null && seen.add(cause)) {
            causes += cause.javaClass.name
            cause = cause.cause
        }
        val message = t.message?.let {
            val masked = host.replace(ipv6.replace(ipv4.replace(url.replace(it, "<addr>"), "<addr>"), "<addr>"), "<addr>")
            if (t is java.net.UnknownHostException && masked.matches(Regex("[\\p{L}0-9_.-]+"))) "<addr>"
            else namedHost.replace(masked) { match -> match.groupValues[1] + "<addr>" }.take(300)
        }
        return buildMap {
            put("error.type", t.javaClass.name)
            put("error.causes", causes.joinToString(","))
            if (message != null) put("error.message", message)
        }
    }
}

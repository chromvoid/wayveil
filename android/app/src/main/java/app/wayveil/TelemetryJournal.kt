package app.wayveil

import java.io.File
import java.io.FileOutputStream
import kotlinx.serialization.json.*

internal class TelemetryJournal(
    directory: File, private val now: () -> Long = System::currentTimeMillis,
) {
    private val file = File(directory, "journal.jsonl")
    private val entries = mutableListOf<TelemetryRecord>()
    private var bytes = 0

    init {
        check(directory.isDirectory || directory.mkdirs())
        File(directory, "journal.tmp").delete()
        var damaged = false
        if (file.isFile) file.bufferedReader(Charsets.UTF_8).useLines { lines ->
            lines.forEach { line ->
                try {
                    val json = Json.parseToJsonElement(line).jsonObject
                    val id = json.getValue("attributes").jsonArray.first {
                        it.jsonObject["key"]?.jsonPrimitive?.content == "event.id"
                    }.jsonObject.getValue("value").jsonObject.getValue("stringValue").jsonPrimitive.content
                    val reportCode = if (json["eventName"]?.jsonPrimitive?.content == "app.report") {
                        json.getValue("attributes").jsonArray.firstOrNull {
                            it.jsonObject["key"]?.jsonPrimitive?.content == "report.code"
                        }?.jsonObject?.get("value")?.jsonObject?.get("stringValue")?.jsonPrimitive?.content
                    } else null
                    entries += TelemetryRecord(id, json.getValue("timeUnixNano").jsonPrimitive.long / 1_000_000, line, reportCode)
                } catch (_: Exception) { damaged = true }
            }
        }
        entries.sortBy { it.timeMillis }
        bytes = entries.sumOf(::lineBytes)
        if (trim() || damaged) rewrite()
    }

    @Synchronized fun append(record: TelemetryRecord, sync: Boolean = false) {
        entries += record
        bytes += lineBytes(record)
        if (trimSize()) rewrite(sync)
        else FileOutputStream(file, true).use {
            it.write((record.json + "\n").toByteArray(Charsets.UTF_8))
            if (sync) it.fd.sync()
        }
    }

    @Synchronized fun records(): List<TelemetryRecord> = entries.toList()

    @Synchronized fun remove(ids: Set<String>) {
        if (entries.removeAll { it.id in ids }) {
            bytes = entries.sumOf(::lineBytes)
            rewrite()
        }
    }

    @Synchronized fun prune() {
        if (trim()) rewrite()
    }

    private fun trim(): Boolean {
        val count = entries.size
        val cutoff = now() - MAX_AGE_MILLIS
        entries.removeAll { it.timeMillis < cutoff }
        if (entries.size != count) bytes = entries.sumOf(::lineBytes)
        trimSize()
        return count != entries.size
    }

    private fun trimSize(): Boolean {
        if (bytes <= MAX_BYTES) return false
        while (bytes > MAX_BYTES * 3 / 4 && entries.isNotEmpty()) {
            val oldest = entries.minBy { it.timeMillis }
            bytes -= lineBytes(oldest)
            entries.remove(oldest)
        }
        return true
    }

    private fun rewrite(sync: Boolean = false) {
        val temporary = File(file.parentFile, "journal.tmp")
        FileOutputStream(temporary).use { output ->
            entries.forEach { output.write((it.json + "\n").toByteArray(Charsets.UTF_8)) }
            if (sync) output.fd.sync()
        }
        check(temporary.renameTo(file)) { "Cannot replace telemetry journal" }
    }

    private fun lineBytes(record: TelemetryRecord) = record.byteSize + 1

    companion object {
        const val MAX_BYTES = 2 * 1024 * 1024
        const val MAX_AGE_MILLIS = 7L * 24 * 60 * 60 * 1000
    }
}

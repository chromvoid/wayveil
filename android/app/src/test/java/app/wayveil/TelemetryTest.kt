package app.wayveil

import android.net.NetworkCapabilities.*
import android.net.Network
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleEventObserver
import androidx.lifecycle.LifecycleOwner
import androidx.lifecycle.LifecycleRegistry
import java.io.File
import java.io.FileInputStream
import java.net.Inet6Address
import java.net.InetAddress
import java.nio.file.Files
import kotlinx.coroutines.*
import kotlinx.serialization.json.*
import org.junit.Assert.*
import org.junit.Test

class TelemetryTest {
    private val time = 1_793_500_000_000L
    private val resource = linkedMapOf<String, Any?>(
        "service.name" to "wayveil-android", "wayveil.installation_id" to "installation",
    )

    private fun record(id: String, at: Long = time, body: String? = null) = TelemetryEncoding.record(
        "app.start", Severity.INFO, body, emptyMap(), "wifi", at, id,
    )

    @Test fun defaultNetworkTypePrefersTheTunnelThenNonVpnActiveThenPhysical() {
        val wifi = setOf(TRANSPORT_WIFI)
        val cellular = setOf(TRANSPORT_CELLULAR)
        val vpn = setOf(TRANSPORT_VPN, TRANSPORT_WIFI)
        assertEquals("wifi", telemetryNetworkType(wifi, vpn, { cellular }, Set<Int>::contains))
        assertEquals("wifi", telemetryNetworkType(wifi, cellular, { cellular }, Set<Int>::contains))
        assertEquals("wifi", telemetryNetworkType(null, wifi, { cellular }, Set<Int>::contains))
        assertEquals("cellular", telemetryNetworkType(null, vpn, { cellular }, Set<Int>::contains))
        assertEquals("cellular", telemetryNetworkType(null, null, { cellular }, Set<Int>::contains))
        assertEquals("none", telemetryNetworkType<Set<Int>>(null, vpn, { null }, Set<Int>::contains))
        assertEquals("none", telemetryNetworkType<Set<Int>>(null, null, { null }, Set<Int>::contains))
        assertEquals("ethernet", telemetryNetworkType(null, setOf(TRANSPORT_ETHERNET), { cellular }, Set<Int>::contains))
        assertEquals("other", telemetryNetworkType(null, emptySet<Int>(), { cellular }, Set<Int>::contains))
    }

    @Test fun tunnelNetworkCleanupPreservesANewerRegistrationAndRemovesItsOwn() {
        val old: () -> Network? = { null }
        val current: () -> Network? = { null }
        Telemetry.registerTunnelNetwork(old)
        Telemetry.registerTunnelNetwork(current)
        try {
            assertFalse(Telemetry.unregisterTunnelNetwork(old))
            assertTrue(Telemetry.unregisterTunnelNetwork(current))
        } finally { Telemetry.unregisterTunnelNetwork(current) }
    }

    @Test fun otlpJsonMatchesTheWireContractExactly() {
        val event = TelemetryEncoding.record("tunnel.phase", Severity.ERROR, "Failed", linkedMapOf(
            "tunnel.phase.to" to "ERROR", "duration_ms" to 5230L, "cold" to true, "ratio" to 1.5,
            "ignored" to listOf("unsupported"), "event.id" to "overridden", "network.type" to "vpn",
        ), "wifi", time, "record")
        val expected = """{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"wayveil-android"}},{"key":"wayveil.installation_id","value":{"stringValue":"installation"}}]},"scopeLogs":[{"scope":{"name":"app.wayveil"},"logRecords":[{"timeUnixNano":"1793500000000000000","severityNumber":17,"severityText":"ERROR","eventName":"tunnel.phase","body":{"stringValue":"Failed"},"attributes":[{"key":"event.id","value":{"stringValue":"record"}},{"key":"network.type","value":{"stringValue":"wifi"}},{"key":"tunnel.phase.to","value":{"stringValue":"ERROR"}},{"key":"duration_ms","value":{"intValue":"5230"}},{"key":"cold","value":{"boolValue":true}},{"key":"ratio","value":{"doubleValue":1.5}}]}]}]}]}"""
        assertEquals(expected, String(TelemetryEncoding.batch(resource, listOf(event)), Charsets.UTF_8))
        assertEquals(String::class.java, TelemetryRecord::class.java.getDeclaredField("json").type)
        assertTrue(TelemetryRecord::class.java.declaredFields.none { JsonElement::class.java.isAssignableFrom(it.type) })
    }

    @Test fun fullJournalReloadsWithoutTreesAndKeepsThePreviousWireBytes() = inDirectory { directory ->
        val journal = TelemetryJournal(directory) { time }
        val events = mutableListOf<TelemetryRecord>()
        var addedBytes = 0
        while (addedBytes <= TelemetryJournal.MAX_BYTES) {
            val event = record("record-${events.size}", time + events.size, "я🙂\\\"\n".repeat(1024))
            events += event
            addedBytes += event.byteSize + 1
            journal.append(event)
        }
        val remaining = journal.records()
        assertTrue(remaining.size < events.size)
        assertEquals(events.takeLast(remaining.size), remaining)
        val file = File(directory, "journal.jsonl")
        assertTrue(file.length() <= TelemetryJournal.MAX_BYTES * 3 / 4)
        val discarded = events[events.size - remaining.size - 1]
        assertTrue(file.length() + discarded.byteSize + 1 > TelemetryJournal.MAX_BYTES * 3 / 4)
        val small = List(100) { record("small-$it", time + events.size + it) }
        FileInputStream(file).use { original ->
            val before = file.length()
            small.forEach { journal.append(it) }
            assertEquals(before + small.sumOf { it.byteSize.toLong() + 1 }, file.length())
            assertEquals(file.length(), original.channel.size())
        }
        val restored = TelemetryJournal(directory) { time }.records()
        assertEquals(remaining + small, restored)
        val batches = TelemetryEncoding.batches(resource, restored)
        assertTrue(batches.size > 1)
        batches.forEach { batch ->
            // This is the original tree-based serializer, retained only as a wire reference.
            val previous = buildJsonObject {
                put("resourceLogs", buildJsonArray {
                    add(buildJsonObject {
                        put("resource", buildJsonObject {
                            put("attributes", buildJsonArray {
                                resource.forEach { (key, value) -> add(buildJsonObject {
                                    put("key", key); put("value", buildJsonObject { put("stringValue", value as String) })
                                }) }
                            })
                        })
                        put("scopeLogs", buildJsonArray {
                            add(buildJsonObject {
                                put("scope", buildJsonObject { put("name", "app.wayveil") })
                                put("logRecords", JsonArray(batch.map { Json.parseToJsonElement(it.json) }))
                            })
                        })
                    })
                })
            }.toString().toByteArray(Charsets.UTF_8)
            assertArrayEquals(previous, TelemetryEncoding.batch(resource, batch))
        }
    }

    @Test fun journalPrunesExpiredRecordsInBulkAtPruneAndReopen() = inDirectory { directory ->
        var now = time
        var journal = TelemetryJournal(directory) { now }
        val boundary = record("boundary", time - TelemetryJournal.MAX_AGE_MILLIS)
        journal.append(record("expired", boundary.timeMillis - 1))
        journal.append(boundary, sync = true)
        journal.append(record("boundary-2", boundary.timeMillis))
        journal.append(record("fresh"))
        assertEquals(listOf("expired", "boundary", "boundary-2", "fresh"), journal.records().map { it.id })
        journal.prune()
        assertEquals(listOf("boundary", "boundary-2", "fresh"), journal.records().map { it.id })
        now++
        journal.append(record("next", now))
        assertEquals(listOf("boundary", "boundary-2", "fresh", "next"), journal.records().map { it.id })
        journal.prune()
        assertEquals(listOf("fresh", "next"), journal.records().map { it.id })
        now += TelemetryJournal.MAX_AGE_MILLIS + 1
        journal = TelemetryJournal(directory) { now }
        assertTrue(journal.records().isEmpty())
        assertEquals(0L, File(directory, "journal.jsonl").length())
    }

    @Test fun journalRecoversACompleteRecordBeforeAnInterruptedTrailingLine() = inDirectory { directory ->
        val event = TelemetryEncoding.record("app.report", Severity.INFO, null, mapOf("report.code" to "0123ABCD"), "wifi", time, "complete")
        assertEquals("0123ABCD", event.reportCode)
        TelemetryJournal(directory) { time }.append(event, sync = true)
        File(directory, "journal.jsonl").appendText("{\"timeUnixNano\":")
        val restored = TelemetryJournal(directory) { time }
        assertEquals(listOf(event), restored.records())
        assertEquals("0123ABCD", restored.records().single().reportCode)
        restored.append(record("next"))
        assertEquals(listOf("complete", "next"), TelemetryJournal(directory) { time }.records().map { it.id })
        assertNull(restored.records().last().reportCode)
    }

    @Test fun batchesRespectBothRecordCountAndEncodedUtf8Size() {
        val small = (0..1000).map { record("$it") }
        val countBatches = TelemetryEncoding.batches(resource, small)
        assertEquals(listOf(500, 500, 1), countBatches.map { it.size })
        assertEquals(small, countBatches.flatten())
        val large = (0..80).map { record("$it", body = "я".repeat(4096)) }
        val byteBatches = TelemetryEncoding.batches(resource, large)
        assertTrue(byteBatches.size > 1)
        byteBatches.forEachIndexed { index, batch ->
            assertTrue(TelemetryEncoding.batch(resource, batch).size <= 200 * 1024)
            if (index < byteBatches.lastIndex) assertTrue(
                TelemetryEncoding.batch(resource, batch + byteBatches[index + 1].first()).size > 200 * 1024,
            )
        }
        assertEquals(large, byteBatches.flatten())
    }

    @Test fun valuesAreClippedOnUtf8BoundariesAndEveryRecordFitsAnAnonymousBatch() {
        val event = TelemetryEncoding.record("event", Severity.INFO, "🙂".repeat(3000),
            mapOf("message" to "я".repeat(2000)), "none", time)
        val eventJson = Json.parseToJsonElement(event.json).jsonObject
        assertEquals(8192, eventJson.getValue("body").jsonObject.getValue("stringValue").jsonPrimitive.content.toByteArray().size)
        val message = eventJson.getValue("attributes").jsonArray.last().jsonObject.getValue("value").jsonObject
            .getValue("stringValue").jsonPrimitive.content
        assertEquals(2048, message.toByteArray().size)
        assertFalse(message.contains('\uFFFD'))
        val escaped = TelemetryEncoding.record("event", Severity.INFO, "\u0000".repeat(8192),
            (0..100).associate { "attribute-$it" to "\u0000".repeat(2048) }, "none", time)
        assertTrue(escaped.byteSize <= 48 * 1024)
        assertTrue(Json.parseToJsonElement(escaped.json).jsonObject.getValue("attributes").jsonArray.size <= 64)
        assertTrue(TelemetryEncoding.batch(resource, listOf(escaped)).size < 64 * 1024)
    }

    @Test fun everyRecordKeepsTheVersionThatRecordedItThroughTrimming() {
        fun keys(record: TelemetryRecord) = Json.parseToJsonElement(record.json).jsonObject.getValue("attributes").jsonArray
            .map { it.jsonObject.getValue("key").jsonPrimitive.content }
        val version = AppVersion("0.1.9", 14)
        val event = TelemetryEncoding.record("tunnel.phase", Severity.INFO, null,
            mapOf("service.version" to "spoofed", "tunnel.phase.to" to "CONNECTED"), "wifi", time, "record", version)
        assertEquals(listOf("event.id", "network.type", "service.version", "service.version.code", "tunnel.phase.to"), keys(event))
        assertTrue(event.json.contains("""{"key":"service.version","value":{"stringValue":"0.1.9"}},{"key":"service.version.code","value":{"intValue":"14"}}"""))
        val trimmed = TelemetryEncoding.record("event", Severity.INFO, "\u0000".repeat(8192),
            (0..100).associate { "attribute-$it" to "\u0000".repeat(2048) }, "none", time, version = version)
        assertTrue(trimmed.byteSize <= 48 * 1024)
        assertTrue(keys(trimmed).size <= 64)
        assertEquals(listOf("event.id", "network.type", "service.version", "service.version.code"), keys(trimmed).take(4))
    }

    @Test fun reportCodesUseEightCrockfordBase32Characters() {
        val codes = List(100) { TelemetryEncoding.reportCode() }
        assertTrue(codes.all { it.matches(Regex("[0123456789ABCDEFGHJKMNPQRSTVWXYZ]{8}")) })
        assertEquals(100, codes.toSet().size)
    }

    @Test fun networkErrorNamesWalkTheCauseChainWithoutMessagesAndStopAtCycles() {
        val errno = java.io.IOException("private errno message https://secret.example/errno")
        val gai = java.net.UnknownHostException("private.example").apply { initCause(errno) }
        val outer = java.io.IOException("private token", gai)
        errno.initCause(outer)
        val visited = mutableListOf<Throwable>()
        val names: (Throwable) -> Pair<String?, String?> = {
            visited += it
            when (it) {
                errno -> "EPERM" to null
                gai -> null to "EAI_NODATA"
                else -> null to null
            }
        }
        assertEquals(mapOf("error.errno" to "EPERM", "error.gai" to "EAI_NODATA"), networkErrorAttributes(outer, names))
        assertEquals(listOf(outer, gai, errno), visited)
        assertEquals(mapOf("error.errno" to "EPERM", "error.gai" to "EAI_NODATA"), networkErrorAttributes(errno, names))
        assertTrue(networkErrorAttributes(java.io.IOException("EAI_NODATA secret.example")).isEmpty())
    }

    @Test fun gaiErrorNameUsesOnlyAKnownCodeFromTheStandardPrefix() {
        val name: (String) -> String? = { if (it == "EAI_NODATA") it else null }
        assertEquals("EAI_NODATA", gaiErrorName("android_getaddrinfo failed: EAI_NODATA (secret.example token)", name))
        assertNull(gaiErrorName("android_getaddrinfo failed: EAI_UNKNOWN (secret.example EAI_NODATA)", name))
        assertNull(gaiErrorName("android_getaddrinfo failed: GAI_ error 123 (secret.example EAI_NODATA)", name))
        assertNull(gaiErrorName("secret.example failed: EAI_NODATA (token)", name))
    }

    @Test fun describeMasksAddressesBeforeClippingAndIncludesCauseClasses() {
        val error = IllegalStateException(
            "Failed https://secret:token@vpn.example.com:443/path?invite=hidden 192.168.2.4 " +
                "[2001:db8::1]:443 2001:4860:4860::8888 fe80::1234%wlan0 vpn.example.com. localhost " + "x".repeat(400),
            java.io.IOException("inner secret"),
        )
        val description = TelemetryEncoding.describe(error)
        assertEquals("java.lang.IllegalStateException", description["error.type"])
        assertEquals("java.io.IOException", description["error.causes"])
        val message = description.getValue("error.message") as String
        assertEquals(300, message.length)
        assertTrue(message.startsWith("Failed <addr> <addr> <addr>:443 <addr> <addr> <addr> <addr> "))
        listOf("secret", "token", "example", "192.", "2001", "4860", "fe80", "wlan0", "localhost").forEach {
            assertFalse("Leaked $it in $message", message.contains(it))
        }
        assertEquals("Unable to resolve host \"<addr>\": No address associated with hostname",
            TelemetryEncoding.describe(java.net.UnknownHostException("Unable to resolve host \"gateway\": No address associated with hostname"))["error.message"])
        assertEquals("<addr>", TelemetryEncoding.describe(java.net.UnknownHostException("gateway"))["error.message"])
    }

    @Test fun crashKeeps64FramesPerCauseAndFlushesBeforeCallingPreviousHandler() = inDirectory { directory ->
        val rootClass = "app.wayveil.diagnostics.performance.lifecycle.MainThreadLifecycleStopCoordinator"
        val causeClass = "androidx.lifecycle.runtime.internal.application.ForegroundActivityLifecycleObserverDispatcher"
        val cause = java.io.IOException("private cause").apply {
            stackTrace = Array(70) { StackTraceElement(causeClass, "dispatchPendingLifecycleObservers$it",
                "ForegroundActivityLifecycleObserverDispatcher.kt", it) }
        }
        val error = IllegalStateException("Failed https://secret:token@private.example/path", cause).apply {
            stackTrace = Array(70) { StackTraceElement(rootClass, "dispatchPendingLifecycleObservers$it",
                "MainThreadLifecycleStopCoordinator.kt", it) }
        }
        val thread = Thread("crashed-worker")
        var captured: HealthEvent? = null
        val calls = mutableListOf<String>()
        val journal = TelemetryJournal(directory) { time }
        val previous = Thread.UncaughtExceptionHandler { actualThread, actualError ->
            assertSame(thread, actualThread)
            assertSame(error, actualError)
            assertEquals("app.crash", Json.parseToJsonElement(TelemetryJournal(directory) { time }.records().single().json)
                .jsonObject.getValue("eventName").jsonPrimitive.content)
            calls += "previous"
        }
        TelemetryCrashHandler(previous) { event ->
            captured = event
            journal.append(TelemetryEncoding.record(event.name, event.severity, event.body, event.attributes, "none", time), sync = true)
            calls += "sync"
        }.uncaughtException(thread, error)
        assertEquals(listOf("sync", "previous"), calls)
        val event = captured!!
        assertEquals(Severity.FATAL, event.severity)
        assertEquals("crashed-worker", event.attributes["thread.name"])
        assertEquals("java.lang.IllegalStateException", event.attributes["error.type"])
        assertEquals("java.io.IOException", event.attributes["error.causes"])
        assertEquals("Failed <addr>", event.attributes["error.message"])
        val body = event.body!!
        assertTrue(body.toByteArray(Charsets.UTF_8).size > 16 * 1024)
        assertEquals(128, body.lineSequence().count { it.startsWith("    at ") })
        assertTrue(body.contains("$rootClass.dispatchPendingLifecycleObservers63(MainThreadLifecycleStopCoordinator.kt:63)"))
        assertTrue(body.contains("Caused by: java.io.IOException\n    at $causeClass.dispatchPendingLifecycleObservers0("))
        assertTrue(body.contains("$causeClass.dispatchPendingLifecycleObservers63(ForegroundActivityLifecycleObserverDispatcher.kt:63)"))
        assertFalse(body.contains("Observers64"))
        assertFalse(body.contains("private"))
        val persisted = Json.parseToJsonElement(TelemetryJournal(directory) { time }.records().single().json)
            .jsonObject.getValue("body").jsonObject.getValue("stringValue").jsonPrimitive.content
        assertEquals(body, persisted)
        assertEquals(128, persisted.lineSequence().count { it.startsWith("    at ") })
        TelemetryCrashHandler(previous) { throw java.io.IOException("Disk unavailable") }.uncaughtException(thread, error)
        assertEquals(listOf("sync", "previous", "previous"), calls)
    }

    @Test fun exitHistoryFiltersAndCheckpointsTheInjectedListAndStartsAnrTraceAtMain() {
        val main = "\"main\" prio=5 tid=1 Native\n" + "    at Main.freeze(Main.kt:42)\n".repeat(1000)
        val trace = ("Header without main\n".repeat(1500) + "\"worker\" prio=5\nworker frames\n" + main).toByteArray()
        var closed = false
        var opened = 0
        val exits = listOf(
            PreviousExit(9, android.app.ApplicationExitInfo.REASON_CRASH, 1, 100, null, 1, 2),
            PreviousExit(10, android.app.ApplicationExitInfo.REASON_CRASH, 1, 100, null, 1, 2),
            PreviousExit(11, android.app.ApplicationExitInfo.REASON_ANR, 6, 100,
                "ANR at https://secret:token@private.example/path", 123, 456) {
                opened++
                object : java.io.ByteArrayInputStream(trace) {
                    override fun close() { closed = true; super.close() }
                }
            },
            PreviousExit(12, android.app.ApplicationExitInfo.REASON_CRASH_NATIVE, 11, 200, null, 2, 3),
            PreviousExit(13, android.app.ApplicationExitInfo.REASON_LOW_MEMORY, 0, 300, null, 3, 4),
            PreviousExit(14, android.app.ApplicationExitInfo.REASON_USER_REQUESTED, 0, 400, null, 4, 5),
        )
        val events = mutableListOf<HealthEvent>()
        var checkpoint = 10L
        TelemetryExitHistory.collect(exits.reversed(), checkpoint, events::add) {
            assertEquals(4, events.size)
            checkpoint = it
        }
        assertEquals(14L, checkpoint)
        assertEquals(listOf("ANR", "CRASH_NATIVE", "LOW_MEMORY", "USER_REQUESTED"), events.map { it.attributes["exit.reason"] })
        val anr = events.first()
        assertEquals("app.exit.previous", anr.name)
        assertEquals(mapOf("exit.reason" to "ANR", "exit.status" to 6, "exit.importance" to 100,
            "exit.description" to "ANR at <addr>", "exit.pss_kb" to 123L, "exit.rss_kb" to 456L, "exit.at" to 11L), anr.attributes)
        assertEquals(main.take(16 * 1024), anr.body)
        assertEquals(16 * 1024, anr.body!!.toByteArray(Charsets.UTF_8).size)
        val encoded = TelemetryEncoding.record(anr.name, anr.severity, anr.body, anr.attributes, "none", time)
        assertEquals(anr.body, Json.parseToJsonElement(encoded.json).jsonObject.getValue("body").jsonObject
            .getValue("stringValue").jsonPrimitive.content)
        assertTrue(closed)
        assertEquals(1, opened)
        TelemetryExitHistory.collect(exits, checkpoint, events::add) { fail("No checkpoint for already handled exits") }
        assertEquals(4, events.size)
        assertEquals(1, opened)
        val multibyte = PreviousExit(15, android.app.ApplicationExitInfo.REASON_ANR, 0, 100, null, 1, 2) {
            java.io.ByteArrayInputStream(("\"main\"\n" + "🙂".repeat(6000)).toByteArray(Charsets.UTF_8))
        }
        TelemetryExitHistory.collect(listOf(multibyte), checkpoint, events::add) {}
        assertEquals(16 * 1024 - 1, events.last().body!!.toByteArray(Charsets.UTF_8).size)
        assertFalse(events.last().body!!.contains('\uFFFD'))
    }

    @Test fun nativeExitSummarizesTheCrashingThreadAndGroupsBySignalAndRelativePc() {
        val first = proto(1 to 0x1234L, 2 to 0x7f001234L, 4 to "hev_task_io_yielder", 5 to 12,
            6 to "/data/app/~~random/base/lib/arm64/libwayveilhev.so", 8 to "abc123")
        val second = proto(1 to 0x5678L, 2 to 0x7f005678L,
            6 to "/data/app/~~other/base/lib/arm64/libwayveilcore.so", 8 to "def456")
        val third = proto(1 to 0x9abcL, 4 to "start_thread", 5 to 0, 6 to "/apex/lib64/libc.so",
            7 to 0x4000L, 8 to "fed987")
        val crashing = proto(1 to 42, 2 to "hev-worker", 4 to first, 4 to second, 4 to third)
        val worker = proto(1 to 17, 2 to "other-worker", 4 to proto(1 to 0xeeeeL, 6 to "/ignored.so"))
        val trace = proto(16 to proto(1 to 17, 2 to worker), 6 to 42,
            10 to proto(1 to 11, 2 to "SIGSEGV", 3 to 1, 4 to "SEGV_MAPERR", 8 to 1, 9 to 0xdeadbeefL),
            14 to "native assertion", 16 to proto(1 to 42, 2 to crashing), 103 to "unknown field") +
            // Unknown fixed64, fixed32 and varint fields must not disturb the summary.
            byteArrayOf(0xa1.toByte(), 6, 1, 2, 3, 4, 5, 6, 7, 8,
                0xad.toByte(), 6, 1, 2, 3, 4, 0xb0.toByte(), 6, 0x96.toByte(), 1)
        val events = mutableListOf<HealthEvent>()
        var closed = false
        val exit = PreviousExit(20, android.app.ApplicationExitInfo.REASON_CRASH_NATIVE, 11, 125, null, 2, 3) {
            object : java.io.ByteArrayInputStream(trace) {
                override fun close() { closed = true; super.close() }
            }
        }
        TelemetryExitHistory.collect(listOf(exit), 0, events::add) { assertEquals(20L, it) }
        val event = events.single()
        assertEquals("""
            signal 11 (SIGSEGV), code 1 (SEGV_MAPERR), fault addr 0xdeadbeef
            Abort message: native assertion
            Thread: hev-worker
            #00 pc 0000000000001234 libwayveilhev.so (hev_task_io_yielder+12) (BuildId: abc123)
            #01 pc 0000000000005678 libwayveilcore.so (BuildId: def456)
            #02 pc 0000000000009abc libc.so (offset 0x4000) (start_thread+0) (BuildId: fed987)
        """.trimIndent(), event.body)
        assertEquals(mapOf("exit.reason" to "CRASH_NATIVE", "exit.status" to 11, "exit.importance" to 125,
            "exit.description" to null, "exit.pss_kb" to 2L, "exit.rss_kb" to 3L, "exit.at" to 20L,
            "exit.signal" to "SIGSEGV", "exit.top_frame" to "libwayveilhev.so 0000000000001234"), event.attributes)
        assertTrue(closed)

        val manyFrames = (1..40).map { 4 to first }
        val large = proto(6 to 42, 10 to proto(2 to "SIGSEGV"),
            16 to proto(1 to 42, 2 to proto(1 to 42, *manyFrames.toTypedArray())))
        TelemetryExitHistory.collect(listOf(exit.copy(trace = { large.inputStream() })), 0, events::add) {}
        assertEquals(32, events.last().body!!.lineSequence().count { it.startsWith("#") })
        val longText = proto(6 to 42, 10 to proto(2 to "SIGSEGV"), 14 to "🙂".repeat(6000),
            16 to proto(1 to 42, 2 to crashing))
        TelemetryExitHistory.collect(listOf(exit.copy(trace = { longText.inputStream() })), 0, events::add) {}
        val body = events.last().body!!
        assertTrue(body.toByteArray(Charsets.UTF_8).size <= 16 * 1024)
        assertFalse(body.contains('\uFFFD'))
    }

    @Test fun nativeExitMarksBrokenOrOversizedTracesUnreadableWithoutThrowing() {
        val events = mutableListOf<HealthEvent>()
        val missing = PreviousExit(19, android.app.ApplicationExitInfo.REASON_CRASH_NATIVE, 11, 125, null, 2, 3) { null }
        TelemetryExitHistory.collect(listOf(missing), 0, events::add) {}
        assertNull(events.single().body)
        assertFalse(events.single().attributes.containsKey("exit.trace"))
        val invalid = listOf(
            byteArrayOf(82, 5, 18, 4, 83), // Truncated nested message.
            ByteArray(11) { 0x80.toByte() }, // Unterminated varint.
        )
        invalid.forEach { trace ->
            val exit = PreviousExit(20, android.app.ApplicationExitInfo.REASON_CRASH_NATIVE, 11, 125, null, 2, 3) {
                trace.inputStream()
            }
            TelemetryExitHistory.collect(listOf(exit), 0, events::add) { assertEquals(20L, it) }
            assertNull(events.last().body)
            assertEquals("unreadable", events.last().attributes["exit.trace"])
            assertFalse(events.last().attributes.containsKey("exit.signal"))
            assertFalse(events.last().attributes.containsKey("exit.top_frame"))
        }
        var read = 0
        val oversized = PreviousExit(21, android.app.ApplicationExitInfo.REASON_CRASH_NATIVE, 11, 125, null, 2, 3) {
            object : java.io.InputStream() {
                override fun read(): Int { read++; return 0 }
                override fun read(bytes: ByteArray, offset: Int, length: Int): Int {
                    read += length
                    bytes.fill(0, offset, offset + length)
                    return length
                }
            }
        }
        TelemetryExitHistory.collect(listOf(oversized), 0, events::add) {}
        assertEquals(4 * 1024 * 1024, read)
        assertNull(events.last().body)
        assertEquals("unreadable", events.last().attributes["exit.trace"])
    }

    private fun proto(vararg fields: Pair<Int, Any>): ByteArray {
        val bytes = java.io.ByteArrayOutputStream()
        fun varint(input: Long) {
            var value = input
            while (value ushr 7 != 0L) {
                bytes.write((value.toInt() and 0x7f) or 0x80)
                value = value ushr 7
            }
            bytes.write(value.toInt())
        }
        fields.forEach { (field, value) ->
            val payload = when (value) {
                is String -> value.toByteArray(Charsets.UTF_8)
                is ByteArray -> value
                else -> null
            }
            varint((field.toLong() shl 3) or if (payload == null) 0 else 2)
            if (payload == null) varint((value as Number).toLong())
            else { varint(payload.size.toLong()); bytes.write(payload) }
        }
        return bytes.toByteArray()
    }

    @Test fun watchdogCapturesOnceAndReportsTheWholeHangWhenTheMainQueueRecovers() {
        var now = 0L
        val queue = ArrayDeque<() -> Unit>()
        val events = mutableListOf<HealthEvent>()
        var sampled = 0
        val watchdog = TelemetryHangWatchdog({ now }, queue::addLast, {
            sampled++
            Array(70) { StackTraceElement("Main", "freeze$it", "Main.kt", it) }
        }, events::add)
        watchdog.foreground(true)
        watchdog.poll()
        now = 1000
        watchdog.poll()
        assertEquals(0, sampled)
        now = 1500
        watchdog.poll()
        now = 2500
        watchdog.poll()
        assertEquals(1, queue.size)
        assertEquals(1, sampled)
        assertTrue(events.isEmpty())
        now = 3000
        queue.removeFirst().invoke()
        val event = events.single()
        assertEquals("app.hang", event.name)
        assertEquals(Severity.WARN, event.severity)
        assertEquals(3000L, event.attributes["duration_ms"])
        assertEquals(64, event.body!!.lineSequence().count())
        assertTrue(event.body.contains("Main.freeze0(Main.kt:0)"))
        assertFalse(event.body.contains("freeze64"))
        watchdog.poll()
        now = 3100
        queue.removeFirst().invoke()
        assertEquals(1, events.size)
        now = 4000
        watchdog.poll()
        now = 5500
        watchdog.poll()
        now = 7000
        watchdog.mainResponsive()
        watchdog.foreground(false)
        queue.removeFirst().invoke()
        assertEquals(2, events.size)
        assertEquals(3000L, events.last().attributes["duration_ms"])
    }

    @Test fun watchdogDoesNotPostOrReportInBackgroundAndDiscardsAStaleAcknowledgement() {
        var now = 0L
        val queue = ArrayDeque<() -> Unit>()
        val events = mutableListOf<HealthEvent>()
        var sampled = 0
        val watchdog = TelemetryHangWatchdog({ now }, queue::addLast, {
            sampled++
            emptyArray()
        }, events::add)
        watchdog.poll()
        assertTrue(queue.isEmpty())
        watchdog.foreground(true)
        watchdog.poll()
        now = 1500
        watchdog.poll()
        assertEquals(1, sampled)
        watchdog.foreground(false)
        now = 6000
        repeat(10) { watchdog.poll() }
        assertEquals(1, queue.size)
        queue.removeFirst().invoke()
        assertTrue(events.isEmpty())
        watchdog.foreground(true)
        watchdog.poll()
        queue.removeFirst().invoke()
        assertEquals(1, sampled)
        assertTrue(events.isEmpty())
    }

    @Test fun lifecycleTimingIncludesTheStopObservers() {
        var now = 100L
        val events = mutableListOf<HealthEvent>()
        val timing = TelemetryLifecycle({ now }, events::add)
        val activity = Any()
        val owner = object : LifecycleOwner {
            override val lifecycle = LifecycleRegistry.createUnsafe(this)
        }
        owner.lifecycle.addObserver(LifecycleEventObserver { _, event ->
            if (event == Lifecycle.Event.ON_STOP) now += 300
        })
        owner.lifecycle.handleLifecycleEvent(Lifecycle.Event.ON_CREATE)
        timing.pre(activity)
        owner.lifecycle.handleLifecycleEvent(Lifecycle.Event.ON_START)
        timing.post(activity, "onStart")
        owner.lifecycle.handleLifecycleEvent(Lifecycle.Event.ON_RESUME)
        timing.pre(activity)
        owner.lifecycle.handleLifecycleEvent(Lifecycle.Event.ON_PAUSE)
        timing.post(activity, "onPause")
        assertTrue(events.isEmpty())
        timing.pre(activity)
        owner.lifecycle.handleLifecycleEvent(Lifecycle.Event.ON_STOP)
        timing.post(activity, "onStop")
        assertEquals(listOf(HealthEvent("app.lifecycle", attributes = mapOf(
            "lifecycle.event" to "onStop", "duration_ms" to 300L))), events)
    }

    @Test fun frameMetricsCountStrictlyOver32msAndUseNearestRankP95BeforeReset() {
        val frames = TelemetryFrames()
        (1L..100L).forEach { frames.add(it * 1_000_000) }
        assertEquals(mapOf("frames.total" to 100L, "frames.janky" to 68L, "frames.p95_ms" to 95.0), frames.snapshot())
        assertEquals(mapOf("frames.total" to 0L, "frames.janky" to 0L, "frames.p95_ms" to 0.0), frames.snapshot())
        frames.add(32_000_000)
        frames.add(32_000_001)
        assertEquals(mapOf("frames.total" to 2L, "frames.janky" to 1L, "frames.p95_ms" to 32.000001), frames.snapshot())
    }

    @Test fun endpointPreferencesUseThePhysicalNetworkTypeAndCellularOperator() {
        assertEquals("cellular:25001", endpointNetworkKey("cellular", "25001"))
        assertEquals("cellular:", endpointNetworkKey("cellular", ""))
        assertEquals("wifi", endpointNetworkKey("wifi", "25001"))
        assertEquals("ethernet", endpointNetworkKey("ethernet", ""))
        assertEquals("other", endpointNetworkKey("none", ""))
    }

    @Test fun physicalDnsServersContainOnlyCommaSeparatedAddressLiterals() {
        val ipv4 = InetAddress.getByAddress("dns.example", byteArrayOf(1, 1, 1, 1))
        val ipv6 = Inet6Address.getByAddress("dns6.example", InetAddress.getByName("2001:db8::53").address, 3)
        assertEquals("1.1.1.1,2001:db8:0:0:0:0:0:53", formatPhysicalDnsServers(listOf(ipv4, ipv6)))
        assertEquals("", formatPhysicalDnsServers(emptyList()))
    }

    @Test fun networkChangesRecordOnlyChangedStatesPerNetworkAndKeepTheRateLimit() {
        var now = 0L
        val events = mutableListOf<HealthEvent>()
        val changes = NetworkChangeTelemetry({ now }, events::add)
        changes.changed(1, "wifi", true, false, "", "available")
        repeat(10) {
            now += 1000
            changes.changed(1, "wifi", true, false, "", "capabilities")
        }
        assertEquals(1, events.size)
        changes.changed(1, "wifi", false, false, "", "capabilities")
        assertEquals(2, events.size)
        assertEquals(false, events.last().attributes["validated"])
        changes.changed(2, "wifi", false, false, "", "available")
        assertEquals(3, events.size)
        changes.changed(1, "wifi", true, false, "", "capabilities")
        assertEquals(4, events.size)
        changes.changed(2, "wifi", false, false, "", "capabilities")
        changes.changed(1, "wifi", false, false, "", "capabilities")
        assertEquals(4, events.size)
        now += 999
        changes.changed(1, "wifi", false, false, "", "capabilities")
        assertEquals(4, events.size)
        now++
        changes.changed(1, "wifi", false, false, "", "capabilities")
        assertEquals(5, events.size)
        changes.changed(1, "wifi", false, false, "", "lost")
        assertEquals(6, events.size)
        assertEquals("lost", events.last().attributes["event"])
        now += 1000
        changes.changed(1, "wifi", false, false, "", "lost")
        assertEquals(6, events.size)
    }

    @Test fun whitelistTargetsUseCatalogTcpPortsAndExcludeCdnAndUdp() {
        val profile = ConnectionProfile("Node", "node.example", 46219, "ticket", "", "node.example", "")
        val endpoints = Json.parseToJsonElement("""[
            {"id":"udp","kind":"hysteria2","server":"node.example","server_port":46219},
            {"id":"tcp","kind":"vless_reality","server":"node.example","server_port":8443},
            {"id":"isp.1.tcp","kind":"vless_reality","server":"node.example","server_port":8443,
             "entry_socks5":{"server":"192.0.2.31","server_port":12324}},
            {"id":"xhttp","kind":"vless_xhttp","server":"node.example","server_port":443},
            {"id":"cdn","kind":"vless_xhttp_cdn","server":"cdn.example.ru","server_port":443}
        ]""").jsonArray
        val nodes = listOf(CatalogNode("one", "Node", profile, 1, endpoints = endpoints),
            CatalogNode("legacy", "Legacy", profile, 1), CatalogNode("pending", "Pending", null, 0))
        val targets = whitelistTargets(nodes)
        assertEquals(setOf("node.example" to 8443, "node.example" to 443, "192.0.2.31" to 12324, "1.1.1.1" to 443,
            "ya.ru" to 443, "vk.com" to 443, "gosuslugi.ru" to 443), targets.map { it.host to it.port }.toSet())
        assertEquals(3, targets.count { it.node })
        assertEquals(3, targets.count { it.russian })
        assertTrue(whitelistTargets(emptyList()).none { it.node })
        assertTrue(whitelistTargets(listOf(nodes[1])).none { it.node })
    }

    @Test fun whitelistProbesRunEveryTargetInParallelAndKeepNoNetworkDistinct() = runBlocking {
        val targets = listOf(WhitelistTarget("node", "private-node.example", 8443, node = true),
            WhitelistTarget("cloudflare", "1.1.1.1", 443), WhitelistTarget("ya", "ya.ru", 443, russian = true))
        var now = 0L
        var reachable = setOf("ya.ru")
        val started = mutableListOf<Pair<String, Int>>()
        var barrier = CompletableDeferred<Unit>()
        val transport = object : ProbeTransport {
            override suspend fun http(url: String): Int = error("Whitelist detection must use TCP")
            override suspend fun dns(host: String): Unit = error("TCP transport resolves its target")
            override suspend fun tcp(host: String, port: Int) {
                started += host to port
                barrier.await()
                if (host !in reachable) throw java.net.ConnectException("private details")
            }
        }
        val probes = WhitelistTcpProbes(targets, transport) { now }
        suspend fun check(foreignOnly: Boolean = false): WhitelistProbeResult {
            started.clear()
            barrier = CompletableDeferred()
            val result = async { probes.check(foreignOnly) }
            withTimeout(1_000) {
                while (started.size != if (foreignOnly) 2 else 3) yield()
            }
            now += 123
            barrier.complete(Unit)
            return result.await()
        }
        val whitelist = check()
        assertTrue(whitelist.detected)
        assertFalse(whitelist.noNetwork)
        assertFalse(whitelist.nodeReachable)
        assertEquals(listOf(false, false, true), whitelist.targets.map { it.reachable })
        assertTrue(whitelist.targets.all { it.durationMs == 123L })
        assertEquals(targets.map { it.host to it.port }, started)
        val event = whitelistStateEvent(whitelist, "cellular:25001", "25001", "start")
        assertEquals("whitelist.state", event.name)
        assertEquals(true, event.attributes["detected"])
        assertEquals("cellular:25001", event.attributes["network.key"])
        assertEquals("25001", event.attributes["network.carrier.mcc_mnc"])
        assertEquals("start", event.attributes["reason"])
        assertEquals(false, event.attributes["probe.node.reachable"])
        assertEquals(123L, event.attributes["probe.ya.duration_ms"])
        assertFalse(event.toString().contains("private-node.example"))
        assertFalse(event.toString().contains("1.1.1.1"))

        reachable = emptySet()
        val offline = check()
        assertTrue(offline.noNetwork)
        assertFalse(offline.detected)
        assertFalse(offline.directReachable)
        reachable = setOf("1.1.1.1", "ya.ru")
        val direct = check()
        assertFalse(direct.detected)
        assertFalse(direct.nodeReachable)
        assertFalse(direct.directReachable)
        assertTrue(WhitelistProbeResult(direct.targets.filter { !it.target.node }).directReachable)
        reachable = setOf("private-node.example")
        val recheck = check(foreignOnly = true)
        assertTrue(recheck.nodeReachable)
        assertEquals(listOf("private-node.example" to 8443, "1.1.1.1" to 443), started)
        assertTrue(recheck.targets.none { it.target.russian })
    }

    @Test fun diagnosticProbesClassifyFailuresWithoutLoggingDestinationsAndLimitBatches() = runBlocking {
        var now = 0L
        val events = mutableListOf<HealthEvent>()
        val probes = DiagnosticProbes({ now }, events::add)
        val requests = mutableListOf<String>()
        val transport = object : ProbeTransport {
            override suspend fun http(url: String): Int {
                requests += url
                return when {
                    url.contains("link.chromvoid.com") -> throw javax.net.ssl.SSLHandshakeException("private-node.example token")
                    url.contains("1.1.1.1") -> throw java.net.SocketTimeoutException("private-node.example token")
                    else -> 200
                }
            }
            override suspend fun tcp(host: String, port: Int) {
                assertEquals("private-node.example", host)
                assertEquals(443, port)
                throw java.net.ConnectException("Connection refused: private-node.example token")
            }
            override suspend fun dns(host: String) { throw java.net.UnknownHostException("private-node.example token") }
        }
        probes.run(transport, "private-node.example")
        assertEquals(5, events.size)
        assertEquals(mapOf("controller" to "tls_error", "cloudflare" to "timeout", "ya" to "ok",
            "node_tcp" to "refused", "dns" to "dns_error"),
            events.associate { it.attributes["probe.target"] to it.attributes["probe.result"] })
        assertEquals(200, events.single { it.attributes["probe.target"] == "ya" }.attributes["http.status"])
        assertTrue(events.all { it.name == "probe.result" && it.attributes["duration_ms"] == 0L })
        assertTrue(events.none { it.toString().contains("private-node") || it.toString().contains("token") })
        now = 299_999
        probes.run(transport, "private-node.example")
        assertEquals(5, events.size)
        assertEquals(3, requests.size)
        now = 300_000
        probes.run(transport, "private-node.example")
        assertEquals(10, events.size)
        assertEquals(6, requests.size)
    }

    @Test fun diagnosticNetworkSelectionExcludesVpnEvenIfInternetIsAvailable() {
        assertTrue(acceptsPhysicalNetwork(internet = true, notVpn = true, vpn = false))
        assertFalse(acceptsPhysicalNetwork(internet = true, notVpn = false, vpn = true))
        assertFalse(acceptsPhysicalNetwork(internet = true, notVpn = true, vpn = true))
        assertFalse(acceptsPhysicalNetwork(internet = false, notVpn = true, vpn = false))
    }

    @Test fun failedStartupProbesSurviveStopAndShutdownWaitsForTheirFiveSecondDeadline() = runBlocking {
        var now = 0L
        val events = mutableListOf<HealthEvent>()
        val diagnostics = DiagnosticProbes({ now }, events::add)
        val started = mutableSetOf<String>()
        var controllerCancelled = false
        val transport = object : ProbeTransport {
            override suspend fun http(url: String): Int {
                when {
                    url.contains("link.chromvoid.com") -> {
                        started += "controller"
                        try { awaitCancellation() }
                        finally { controllerCancelled = true }
                    }
                    url.contains("1.1.1.1") -> {
                        started += "cloudflare"
                        delay(2000)
                    }
                    else -> started += "ya"
                }
                return 200
            }
            override suspend fun tcp(host: String, port: Int) { started += "node_tcp" }
            override suspend fun dns(host: String) { started += "dns" }
        }
        val serviceScope = CoroutineScope(coroutineContext + SupervisorJob())
        val probes = TunnelProbes(serviceScope) { host -> diagnostics.run(transport, host) }
        val timeline = TunnelTelemetry({ now }, events::add)
        timeline.begin(false, null)
        timeline.transition(TunnelPhase.CONNECTING)
        timeline.coreReady()
        try {
            withTimeout(6_500) {
                val health = serviceScope.launch {
                    timeline.failedCheck("core_check_failed") { probes.start("private-node.example") }
                    awaitCancellation()
                }
                while (started.size < 5) yield()
                val failed = events.single { it.name == "tunnel.connect" }
                assertEquals("failed", failed.attributes["result"])
                assertFalse(events.any { it.attributes["tunnel.phase.to"] == "STOPPING" })
                delay(1000)
                now = 1000
                timeline.transition(TunnelPhase.STOPPING)
                health.cancelAndJoin()
                assertFalse(controllerCancelled)
                assertFalse(events.any { it.attributes["probe.target"] == "cloudflare" })
                val shutdown = async {
                    probes.join()
                    serviceScope.cancel()
                }
                yield()
                assertFalse(shutdown.isCompleted)
                shutdown.await()
                val stopping = events.indexOfFirst { it.attributes["tunnel.phase.to"] == "STOPPING" }
                assertTrue(events.indexOf(failed) < stopping)
                assertEquals(5, events.count { it.name == "probe.result" })
                val cloudflare = events.single { it.attributes["probe.target"] == "cloudflare" }
                assertEquals("ok", cloudflare.attributes["probe.result"])
                assertTrue(events.indexOf(cloudflare) > stopping)
                assertTrue(controllerCancelled)
                assertEquals("timeout", events.single { it.attributes["probe.target"] == "controller" }.attributes["probe.result"])
            }
        } finally {
            serviceScope.cancel()
        }
    }

    private fun inDirectory(block: (File) -> Unit) {
        val directory = Files.createTempDirectory("telemetry-test").toFile()
        try { block(directory) } finally { directory.deleteRecursively() }
    }
}

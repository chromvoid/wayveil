package app.wayveil

import java.io.File
import java.io.IOException
import java.nio.file.Files
import org.junit.Assert.*
import org.junit.Test

class TelemetryUploaderTest {
    private class Fixture : AutoCloseable {
        var time = 1_793_500_000_000L
        val directory: File = Files.createTempDirectory("wayveil-upload").toFile()
        val journal = TelemetryJournal(directory) { time }
        var enabled = true
        var credentials: DeviceAccess? = DeviceAccess("installation", "token", device = "device")
        var response: () -> TelemetryResponse = { TelemetryResponse(200) }
        val sends = ArrayDeque<() -> Unit>()
        val timers = mutableListOf<Pair<Long, () -> Unit>>()
        val requests = mutableListOf<Pair<ByteArray, String?>>()
        val failures = mutableListOf<Map<String, Any?>>()
        var recordFailures = false
        val failureRecords = mutableListOf<TelemetryRecord>()
        val accepted = mutableListOf<TelemetryRecord>()
        val resource = mapOf<String, Any?>("wayveil.installation_id" to "diagnostic-installation")
        val uploader = TelemetryUploader(journal, resource, { credentials }, TelemetryTransport { body, token ->
            requests += body to token
            response()
        }, { time }, { sends.addLast(it) }, { it() }, { delay, block -> timers += (time + delay) to block },
            { enabled }, { attributes ->
                failures += attributes
                if (recordFailures) {
                    val record = TelemetryEncoding.record("telemetry.upload", Severity.WARN, null, attributes, "wifi", time)
                    journal.append(record)
                    failureRecords += record
                }
            }, { accepted += it })

        fun append(count: Int = 1) = repeat(count) {
            journal.append(TelemetryEncoding.record("app.start", Severity.INFO, null, emptyMap(), "wifi", time))
        }

        fun finish() { sends.removeFirst()() }

        fun advance(milliseconds: Long) {
            time += milliseconds
            val due = timers.filter { it.first <= time }
            timers.removeAll(due.toSet())
            due.forEach { it.second() }
        }

        override fun close() { directory.deleteRecursively() }
    }

    @Test fun successfulResponseRemovesSubmittedRecordsIncludingPartialRejections() {
        Fixture().use { f ->
            f.append(2)
            f.response = { TelemetryResponse(404) }
            f.uploader.request()
            f.finish()
            assertEquals(2, f.journal.records().size)
            assertEquals(404, f.failures.single()["http.status"])
            assertEquals(2, f.failures.single()["log.record.count"])
            // A 200 with partialSuccess has the same result: the entire submitted batch is final.
            f.response = { TelemetryResponse(200) }
            f.advance(30_000)
            f.finish()
            assertTrue(f.journal.records().isEmpty())
            assertEquals(2, f.accepted.size)
            assertEquals(1, f.failures.size)
        }
    }

    @Test fun permanentRejectionDropsTheBatchWithoutAcceptingItsReportAndSendsTheNextImmediately() {
        for (status in listOf(400, 401, 403, 422)) {
            Fixture().use { f ->
                f.recordFailures = true
                f.journal.append(TelemetryEncoding.record("app.report", Severity.INFO, null,
                    mapOf("report.code" to "01234567"), "wifi", f.time))
                f.append(500)
                val next = f.journal.records().last()
                f.response = { TelemetryResponse(status) }
                f.uploader.request()
                f.finish()
                assertEquals(listOf(next) + f.failureRecords, f.journal.records())
                assertTrue(f.accepted.isEmpty())
                assertEquals(status, f.failures.single()["http.status"])
                assertEquals(500, f.failures.single()["log.record.count"])
                assertTrue(f.timers.isEmpty())
                assertEquals(1, f.sends.size)
                f.response = { TelemetryResponse(200) }
                f.finish()
                assertEquals(listOf(next), f.accepted)
                assertEquals(f.failureRecords, f.journal.records())
                assertTrue(f.sends.isEmpty())
            }
        }
    }

    @Test fun repeatedPermanentRejectionsDrainTheOriginalQueueWithoutUploadingTheirOwnErrors() {
        Fixture().use { f ->
            f.recordFailures = true
            f.append(501)
            val originalIds = f.journal.records().map { it.id }.toSet()
            f.response = { TelemetryResponse(400) }
            f.uploader.request()
            f.finish()
            assertEquals(1, f.sends.size)
            f.finish()
            assertEquals(2, f.requests.size)
            assertEquals(listOf(500, 1), f.failures.map { it["log.record.count"] })
            assertTrue(f.accepted.isEmpty())
            assertEquals(f.failureRecords, f.journal.records())
            assertTrue(f.journal.records().none { it.id in originalIds })
            assertTrue(f.sends.isEmpty())
            assertTrue(f.timers.isEmpty())
        }
    }

    @Test fun temporaryHttpFailuresRetainTheBatchAndRetryAfterTheBackoff() {
        for (status in listOf(404, 408, 503)) {
            Fixture().use { f ->
                f.append(2)
                val original = f.journal.records()
                f.response = { TelemetryResponse(status) }
                f.uploader.request()
                f.finish()
                assertEquals(original, f.journal.records())
                assertTrue(f.accepted.isEmpty())
                assertEquals(status, f.failures.single()["http.status"])
                assertEquals(30_000L, f.timers.single().first - f.time)
                f.advance(29_999)
                assertTrue(f.sends.isEmpty())
                f.advance(1)
                assertEquals(1, f.sends.size)
                f.response = { TelemetryResponse(200) }
                f.finish()
                assertEquals(original, f.accepted)
                assertTrue(f.journal.records().isEmpty())
            }
        }
    }

    @Test fun networkErrorsUseExponentialBackoffCappedAtThirtyMinutes() {
        Fixture().use { f ->
            f.append()
            f.response = { throw IOException("https://secret.example.com/token") }
            f.uploader.request()
            var delay = 30_000L
            repeat(8) {
                f.finish()
                assertEquals(1, f.journal.records().size)
                assertEquals(delay, f.timers.last().first - f.time)
                f.advance(delay - 1)
                assertTrue(f.sends.isEmpty())
                f.advance(1)
                assertEquals(1, f.sends.size)
                delay = (delay * 2).coerceAtMost(30 * 60_000L)
            }
            assertEquals("java.io.IOException", f.failures.first()["error.type"])
            assertFalse(f.failures.toString().contains("secret"))
            f.response = { TelemetryResponse(200) }
            f.finish()
            assertTrue(f.journal.records().isEmpty())
        }
    }

    @Test fun retryAfterIsRespectedByAutomaticAndExplicitRequests() {
        Fixture().use { f ->
            f.append()
            f.response = { TelemetryResponse(429, 120) }
            f.uploader.request()
            f.finish()
            f.uploader.request(explicit = true)
            f.advance(119_999)
            assertTrue(f.sends.isEmpty())
            f.advance(1)
            assertEquals(1, f.sends.size)
            f.response = { TelemetryResponse(200) }
            f.finish()
            assertEquals(2, f.requests.size)
        }
    }

    @Test fun onlyOneUploadRunsAndAppendsDuringItRemainInTheJournal() {
        Fixture().use { f ->
            f.append(501)
            repeat(10) { f.uploader.request() }
            assertEquals(1, f.sends.size)
            f.append()
            f.finish()
            assertEquals(500, f.accepted.size)
            assertEquals(2, f.journal.records().size)
            assertEquals(1, f.sends.size)
            f.finish()
            assertEquals(502, f.accepted.size)
            assertTrue(f.journal.records().isEmpty())
            assertEquals(2, f.requests.size)
        }
    }

    @Test fun disablingStopsAutomaticRetriesButExplicitReportRetriesItsSnapshot() {
        Fixture().use { f ->
            f.append()
            f.response = { throw IOException() }
            f.uploader.request()
            f.finish()
            f.enabled = false
            f.advance(30_000)
            f.uploader.request()
            assertTrue(f.sends.isEmpty())
            f.uploader.request(explicit = true)
            assertEquals(1, f.sends.size)
            f.finish()
            f.append()
            f.advance(60_000)
            assertEquals(1, f.sends.size)
            f.response = { TelemetryResponse(200) }
            f.finish()
            assertEquals(1, f.journal.records().size)
            assertEquals(1, f.accepted.size)
            assertTrue(f.sends.isEmpty())
        }
    }

    @Test fun disablingDuringUploadPreventsTheNextAutomaticBatch() {
        Fixture().use { f ->
            f.append(501)
            f.uploader.request()
            f.enabled = false
            f.finish()
            assertEquals(1, f.journal.records().size)
            assertTrue(f.sends.isEmpty())
        }
    }

    @Test fun authorizationIsPresentOnlyForAnEnrolledDevice() {
        for (credentials in listOf(null, DeviceAccess("pending", "secret", invitation = "invitation"),
            DeviceAccess("enrolled", "api-token", device = "device"))) {
            Fixture().use { f ->
                f.credentials = credentials
                f.append()
                f.uploader.request()
                f.finish()
                assertEquals(if (credentials?.device?.isNotEmpty() == true) "api-token" else null,
                    f.requests.single().second)
            }
        }
    }

    @Test fun anonymousBodiesFitThe64KiBLimitAnd413FallsBackToSmallBatches() {
        for (anonymous in listOf(true, false)) {
            Fixture().use { f ->
                if (anonymous) f.credentials = null
                repeat(40) {
                    f.journal.append(TelemetryEncoding.record("app.report", Severity.INFO, "x".repeat(8000),
                        emptyMap(), "wifi", f.time))
                }
                f.response = { TelemetryResponse(if (anonymous) 200 else 413) }
                f.uploader.request()
                f.finish()
                if (anonymous) {
                    assertTrue(f.requests.single().first.size <= 64 * 1024)
                } else {
                    assertTrue(f.requests.single().first.size > 64 * 1024)
                    f.response = { TelemetryResponse(200) }
                    f.advance(30_000)
                    f.finish()
                    assertTrue(f.requests.last().first.size <= 64 * 1024)
                }
            }
        }
    }
}

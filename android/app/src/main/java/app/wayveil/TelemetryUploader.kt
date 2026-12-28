package app.wayveil

internal data class TelemetryResponse(val status: Int, val retryAfterSeconds: Long? = null)

internal fun interface TelemetryTransport {
    fun send(body: ByteArray, token: String?): TelemetryResponse
}

// All state and journal access belong to the journal thread; only transport uses the network thread.
internal class TelemetryUploader(
    private val journal: TelemetryJournal,
    private val resource: Map<String, Any?>,
    private val access: () -> DeviceAccess?,
    private val transport: TelemetryTransport,
    private val now: () -> Long,
    private val send: (() -> Unit) -> Unit,
    private val dispatch: (() -> Unit) -> Unit,
    private val schedule: (Long, () -> Unit) -> Unit,
    private val enabled: () -> Boolean,
    private val failure: (Map<String, Any?>) -> Unit,
    private val accepted: (List<TelemetryRecord>) -> Unit,
) {
    private var sending = false
    private var automaticRequested = false
    private var automaticIds: Set<String>? = null
    private val explicitIds = mutableSetOf<String>()
    private var retryAt = 0L
    private var rateLimitedUntil = 0L
    private var backoff = 30_000L
    private var smallBatches = false
    private var timerGeneration = 0L

    fun request(explicit: Boolean = false) {
        if (explicit) {
            explicitIds += journal.records().map { it.id }
            retryAt = rateLimitedUntil
        } else if (enabled()) {
            automaticRequested = true
            automaticIds = null
        }
        pump()
    }

    private fun pump() {
        if (sending) return
        val automatic = automaticRequested && enabled()
        if (!automatic && explicitIds.isEmpty()) return
        val automaticSnapshot = automaticIds
        val records = journal.records().filter {
            (automatic && (automaticSnapshot == null || it.id in automaticSnapshot)) || it.id in explicitIds
        }
        explicitIds.retainAll(records.map { it.id }.toSet())
        if (records.isEmpty()) {
            automaticRequested = false
            automaticIds = null
            return
        }
        val delay = maxOf(retryAt, rateLimitedUntil) - now()
        if (delay > 0) {
            val generation = ++timerGeneration
            schedule(delay) { if (generation == timerGeneration) pump() }
            return
        }
        timerGeneration++
        val credentials = access()
        val token = credentials?.takeIf { it.device.isNotEmpty() }?.token
        val limit = if (token == null || smallBatches) 60 * 1024 else 200 * 1024
        val batch = TelemetryEncoding.batches(resource, records, limit).first()
        val body = TelemetryEncoding.batch(resource, batch)
        sending = true
        send {
            val result = runCatching { transport.send(body, token) }
            dispatch { complete(batch, result) }
        }
    }

    private fun complete(batch: List<TelemetryRecord>, result: Result<TelemetryResponse>) {
        sending = false
        val response = result.getOrNull()
        val status = response?.status
        val rejected = status != null && status in 400..499 && status !in setOf(404, 408, 413, 429)
        if (status == 200 || rejected) {
            journal.remove(batch.map { it.id }.toSet())
            explicitIds.removeAll(batch.map { it.id }.toSet())
            if (status == 200) accepted(batch)
            else {
                // Do not immediately upload the error that this rejection is about to append.
                if (automaticRequested && automaticIds == null) automaticIds = journal.records().map { it.id }.toSet()
                failure(mapOf("http.status" to status, "log.record.count" to batch.size))
            }
            backoff = 30_000
            retryAt = 0
            rateLimitedUntil = 0
            pump()
            return
        }
        val attributes = mutableMapOf<String, Any?>("log.record.count" to batch.size)
        if (response != null) attributes["http.status"] = response.status
        else {
            val error = result.exceptionOrNull()
            attributes["error.type"] = error?.javaClass?.name ?: "java.io.IOException"
            if (error != null) attributes.putAll(networkErrorAttributes(error))
        }
        failure(attributes)
        val time = now()
        if (response?.status == 429 && response.retryAfterSeconds != null) {
            val seconds = response.retryAfterSeconds.coerceIn(0, (Long.MAX_VALUE - time) / 1000)
            rateLimitedUntil = time + seconds * 1000
            retryAt = rateLimitedUntil
        } else {
            if (response?.status == 413) smallBatches = true
            retryAt = time + backoff
            backoff = (backoff * 2).coerceAtMost(30 * 60_000L)
        }
        pump()
    }
}

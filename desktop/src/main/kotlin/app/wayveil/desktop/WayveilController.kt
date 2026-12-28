package app.wayveil.desktop

import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import java.awt.Toolkit
import java.awt.datatransfer.DataFlavor
import java.io.File
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.put

/** The longest profile or invitation the window reads (ConnectionProfile.MAX_LENGTH on Android). */
const val MAX_PROFILE_LENGTH = 65_536

/** Drives the main screen the way MainActivity does on Android, with the service doing what the app does there. */
class WayveilController(private val client: ServiceClient, private val strings: Strings, private val scope: CoroutineScope) {
    var error by mutableStateOf<String?>(null)
    var dismissed by mutableStateOf(DismissedErrors())
        private set
    var importing by mutableStateOf(false)
        private set
    var importText by mutableStateOf("")
    var saving by mutableStateOf(false)
        private set
    var routing by mutableStateOf<RoutingInfo?>(null)
        private set
    var overridesDamaged by mutableStateOf(false)
        private set
    var savingOverrides by mutableStateOf(false)
        private set

    val link get() = client.link
    private val state get() = (client.link.value as? ServiceLink.Ready)?.state

    val overrides get() = routing?.let { RoutingOverrides(it.direct, it.proxy) } ?: RoutingOverrides()

    /** Called for every state the service publishes. */
    fun onState(state: ServiceState) {
        dismissed = dismissed.follow(state)
    }

    fun onConnected() {
        scope.launch { loadRouting() }
    }

    fun connectOrDisconnect() {
        val current = state ?: return
        scope.launch {
            try { client.call(if (current.running) "disconnect" else "connect") }
            catch (failure: ServiceException) { error = ErrorMessages.message(failure.code, strings) }
        }
    }

    fun dismissError() {
        error = null
        state?.let { dismissed = DismissedErrors(phase = it.error, access = it.accessError) }
    }

    fun paste() {
        val text = try {
            Toolkit.getDefaultToolkit().systemClipboard.getData(DataFlavor.stringFlavor) as? String
        } catch (_: Exception) { null }?.trim()
        if (text.isNullOrEmpty()) error = strings[Str.clipboard_empty] else showImport(text)
    }

    fun openFile(file: File) {
        scope.launch {
            try {
                val text = withContext(Dispatchers.IO) {
                    file.bufferedReader().use { reader ->
                        val result = StringBuilder()
                        val buffer = CharArray(4096)
                        while (true) {
                            val count = reader.read(buffer)
                            if (count == -1) break
                            result.append(buffer, 0, count)
                            require(result.length <= MAX_PROFILE_LENGTH)
                        }
                        result.toString()
                    }
                }
                showImport(text)
            } catch (failure: CancellationException) { throw failure }
            catch (_: Exception) { error = strings[Str.read_failed] }
        }
    }

    fun showImport(text: String) {
        if (state?.running == true) { error = strings[Str.disconnect_first]; return }
        importText = text.take(MAX_PROFILE_LENGTH + 1)
        importing = true
        error = null
    }

    fun dismissImport() {
        importing = false; importText = ""; error = null
    }

    fun importProfile() {
        if (saving) return
        scope.launch {
            saving = true
            val text = importText
            val activating = isInvitationLink(text)
            try {
                if (activating) client.call("activate", buildJsonObject { put("text", text) })
                else {
                    if (state?.managed == true) throw ServiceException("already_activated")
                    client.call("import_profile", buildJsonObject { put("text", text) })
                }
                importText = ""; importing = false; error = null
            } catch (failure: ServiceException) {
                error = ErrorMessages.message(failure.code, strings, if (activating) Str.access_network_error else Str.save_failed)
                if (state?.access?.activated == true) { importText = ""; importing = false }
            } finally {
                saving = false
            }
        }
    }

    fun remove() {
        val managed = state?.managed == true
        scope.launch {
            try { client.call(if (managed) "remove_access" else "remove_profile") }
            catch (failure: ServiceException) { error = ErrorMessages.message(failure.code, strings, Str.save_failed) }
        }
    }

    fun refresh() {
        // A failed refresh shows as the service's access error, as on Android.
        scope.launch { try { client.call("refresh") } catch (_: ServiceException) { } }
    }

    /** Pins [node]; an empty [node] hands the choice back to the service ("Auto"). */
    fun select(node: String) {
        scope.launch {
            try { client.call("select", buildJsonObject { put("node", node) }) }
            catch (failure: ServiceException) { error = ErrorMessages.message(failure.code, strings, Str.save_failed) }
        }
    }

    suspend fun loadRouting() {
        try {
            routing = client.request<RoutingInfo>("routing")
            overridesDamaged = false
        } catch (failure: ServiceException) {
            // The service could not read the saved exceptions; saving a new list replaces them.
            if (failure.code != "unavailable") {
                overridesDamaged = true
                routing = RoutingInfo(routing?.categories.orEmpty())
            }
        }
    }

    /** Returns the message to show under the field, or null when the list was saved. */
    suspend fun updateOverrides(update: RoutingOverrides.() -> RoutingOverrides): Str? {
        // A second click can be queued before the disabled button recomposes; drop it instead of reporting a duplicate.
        if (savingOverrides) return null
        savingOverrides = true
        return try {
            val next = overrides.update()
            client.call("set_overrides", buildJsonObject {
                put("direct", JsonArray(next.direct.map(::JsonPrimitive)))
                put("proxy", JsonArray(next.proxy.map(::JsonPrimitive)))
            })
            routing = (routing ?: RoutingInfo()).copy(direct = next.direct, proxy = next.proxy)
            overridesDamaged = false
            null
        } catch (failure: RoutingFailure) { ErrorMessages.routingKey(failure.code) }
        catch (failure: ServiceException) { ErrorMessages.routingKey(failure.code) }
        finally { savingOverrides = false }
    }

    suspend fun status(): ServiceState? = try { client.request<ServiceState>("status") } catch (_: ServiceException) { null }
}

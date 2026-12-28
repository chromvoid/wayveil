package app.wayveil.desktop

/** The portal's states, as TunnelPhase on Android. */
enum class PortalPhase { DISCONNECTED, CONNECTING, CONNECTED, RECONNECTING, STOPPING, ERROR }

fun portalPhase(phase: String): PortalPhase = when (phase) {
    Phase.CONNECTING -> PortalPhase.CONNECTING
    Phase.CONNECTED -> PortalPhase.CONNECTED
    Phase.RECONNECTING -> PortalPhase.RECONNECTING
    Phase.DISCONNECTING -> PortalPhase.STOPPING
    Phase.ERROR -> PortalPhase.ERROR
    else -> PortalPhase.DISCONNECTED
}

fun statusText(phase: PortalPhase): Str = when (phase) {
    PortalPhase.DISCONNECTED -> Str.disconnected
    PortalPhase.CONNECTING -> Str.connecting
    PortalPhase.CONNECTED -> Str.connected
    PortalPhase.RECONNECTING -> Str.reconnecting
    PortalPhase.STOPPING -> Str.stopping
    PortalPhase.ERROR -> Str.connection_error
}

/** Access failures after which the service no longer connects; AccessFailure.terminal on Android. */
fun terminalAccessFailure(code: String?) = code in setOf("unauthorized", "access_expired", "access_revoked", "access_inactive")

/** Invitation.isLink on Android: anything else is read as a profile. */
fun isInvitationLink(text: String) = text.trim().let { it.startsWith("https://") || it.startsWith("wayveil://invite") }

/** Maps the service's error codes to the messages the Android app shows for the same failures. */
object ErrorMessages {
    // ProfileError messages in android/app/src/main/java/app/wayveil/ConnectionProfile.kt, which Android shows untranslated.
    private val profile = mapOf(
        "invalid_profile" to "Invalid profile. Check the server, credentials, and TLS settings.",
        "profile_too_large" to "The profile is too large.",
        "unsupported_profile" to "Unsupported profile fields. Import a Wayveil profile, not a complete sing-box configuration.",
        "tls_required" to "TLS verification is required. Import a Wayveil profile with the server certificate.",
        "unsupported_fingerprint" to "Certificate fingerprint links are not supported. Import a Wayveil profile with its PEM certificate.",
        "unsupported_options" to "This Hysteria2 link uses unsupported options.",
    )

    private val access = setOf(
        "invalid_invitation", "device_limit_reached", "installation_conflict", "credential_conflict", "access_expired",
        "access_inactive", "access_revoked", "unauthorized", "activating", "server_not_ready", "node_unavailable",
        "already_activated", "try_again_later", "other_vpn_active", "network_error",
    )

    private val routing = setOf("conflicting_entry", "duplicate_entry", "too_many_entries", "invalid_domain", "tld_not_allowed")

    /** AccessFailure.messageResource on Android. */
    fun accessKey(code: String): Str = when (code) {
        "invalid_invitation" -> Str.invalid_invitation
        "device_limit_reached" -> Str.device_limit_reached
        "installation_conflict", "credential_conflict" -> Str.activation_conflict
        "access_expired", "access_inactive" -> Str.access_expired
        "access_revoked", "unauthorized" -> Str.access_revoked
        "activating" -> Str.access_activating
        "server_not_ready" -> Str.server_not_ready
        "node_unavailable" -> Str.node_unavailable
        "already_activated" -> Str.already_activated
        "try_again_later" -> Str.access_rate_limited
        "other_vpn_active" -> Str.other_vpn_active
        else -> Str.access_network_error
    }

    /** routingMessageResource on Android, for codes of the routing exceptions. */
    fun routingKey(code: String): Str = when (code) {
        "conflicting_entry" -> Str.routing_conflicting_entry
        "duplicate_entry" -> Str.routing_duplicate_entry
        "too_many_entries" -> Str.routing_too_many_entries
        in routing -> Str.routing_invalid_domain
        else -> Str.routing_save_failed
    }

    /** The message for [code]; codes the window does not know read as [fallback]. */
    fun message(code: String, strings: Strings, fallback: Str = Str.service_error): String {
        profile[code]?.let { return it }
        val key = when (code) {
            in access -> accessKey(code)
            in routing -> routingKey(code)
            "start_failed" -> Str.start_failed
            "tunnel_failed" -> Str.tunnel_failed
            "profile_required" -> Str.profile_or_permission_required
            "disconnect_first" -> Str.disconnect_first
            "forbidden" -> platformText(Str.service_forbidden)
            "unavailable" -> Str.service_not_running
            else -> fallback
        }
        return strings[key]
    }
}

/** Error codes the person has dismissed; the service has no call to clear them, so the window hides them until they change. */
data class DismissedErrors(val phase: String? = null, val access: String? = null) {
    /** Forgets a dismissal once the service reports something else, so the same failure shows again when it recurs. */
    fun follow(state: ServiceState) = DismissedErrors(
        phase = phase?.takeIf { it == state.error },
        access = access?.takeIf { it == state.accessError },
    )
}

/** What the main screen shows, worked out from the service state by the same rules as WayveilScreen on Android. */
data class MainModel(
    val phase: PortalPhase,
    /** The one line under the portal; null keeps the line empty while the window first reaches the service. */
    val statusLine: Str?,
    val buttonEnabled: Boolean,
    val running: Boolean,
    val visibleError: String?,
    val service: ServiceLink,
    val state: ServiceState?,
    val connectionTitle: String,
    val connectionSubtitle: String?,
    /** No profile and no access: the button opens the connection sheet instead of connecting. */
    val needsProfile: Boolean,
    val showStatistics: Boolean,
    val selectedNode: NodeSummary?,
)

fun present(link: ServiceLink, localError: String?, dismissed: DismissedErrors, strings: Strings): MainModel {
    val state = (link as? ServiceLink.Ready)?.state
    if (state == null) {
        return MainModel(
            phase = PortalPhase.DISCONNECTED,
            statusLine = when (link) {
                // The refusal is too long for the one line; the screen shows it in full below the portal.
                ServiceLink.NotRunning -> Str.service_not_running
                else -> null
            },
            buttonEnabled = false, running = false, visibleError = localError, service = link, state = null,
            connectionTitle = strings[Str.connection_title], connectionSubtitle = null, needsProfile = false,
            showStatistics = false, selectedNode = null,
        )
    }
    val phase = portalPhase(state.phase)
    val running = state.running
    val node = if (state.managed) state.catalog?.selected(state.selectedNode) else null
    val accessError = state.accessError?.takeIf { it.isNotEmpty() }
    val managedReady = node?.ready == true && !terminalAccessFailure(accessError)
    val statusLine = if (!running && state.managed && !managedReady) Str.waiting_server else statusText(phase)
    val phaseError = state.error?.takeIf { it.isNotEmpty() && it != dismissed.phase }
    val visibleError = localError
        ?: phaseError?.let { ErrorMessages.message(it, strings) }
        ?: accessError?.takeIf { it != dismissed.access }?.let { strings[ErrorMessages.accessKey(it)] }
    val label = state.catalog?.label?.takeIf { it.isNotEmpty() }
    val profile = state.profile
    return MainModel(
        phase = phase,
        statusLine = statusLine,
        buttonEnabled = phase != PortalPhase.STOPPING,
        running = running,
        visibleError = visibleError,
        service = link,
        state = state,
        connectionTitle = when {
            state.managed -> node?.name?.let { name ->
                if (state.nodeSelection == NodeSelection.AUTO) "${strings[Str.node_auto]} · $name" else name
            } ?: label ?: strings[Str.connection_title]
            profile != null -> profile.name
            else -> strings[Str.add_profile]
        },
        connectionSubtitle = when {
            state.managed -> if (node != null) label else null
            profile != null -> strings[Str.own_profile]
            else -> strings[Str.add_profile_hint_mac]
        },
        needsProfile = !state.managed && profile == null,
        showStatistics = profile != null || state.managed || running,
        selectedNode = node,
    )
}

/** A node in the connection sheet's list. */
data class NodeRow(
    val node: NodeSummary,
    /** Pinned by the person; never set while the service chooses. */
    val selected: Boolean,
    /** The node the service has chosen, while it chooses. */
    val inUse: Boolean,
    val enabled: Boolean,
)

/** The connection sheet's node list: the "Auto" row, when the service offers it, above the nodes. */
data class NodeChoices(
    val showAuto: Boolean,
    val autoSelected: Boolean,
    val autoEnabled: Boolean,
    /** What the "Auto" row sends to `select`: an empty node hands the choice back to the service. */
    val autoNode: String,
    val nodes: List<NodeRow>,
)

fun nodeChoices(state: ServiceState): NodeChoices {
    val nodes = state.catalog?.nodes.orEmpty()
    val auto = state.nodeSelection == NodeSelection.AUTO
    val current = state.catalog?.selected(state.selectedNode)?.id
    // The service refuses `select` while the tunnel runs, for "Auto" as for a node.
    val editable = !state.running && !state.loading
    return NodeChoices(
        // A service without `node_selection` always keeps the chosen node, so it has no "Auto" to offer.
        showAuto = state.nodeSelection != null && nodes.isNotEmpty(),
        autoSelected = auto,
        autoEnabled = editable,
        autoNode = "",
        nodes = nodes.map { NodeRow(it, selected = !auto && it.id == current, inUse = auto && it.id == current, enabled = it.ready && editable) },
    )
}

package app.wayveil.desktop

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

// The service's public state, as linux/internal/daemon/protocol.go publishes it. It never contains secrets.

@Serializable
data class ProfileSummary(val name: String = "", val server: String = "")

@Serializable
data class AccessSummary(val pending: Boolean = false, val activated: Boolean = false)

@Serializable
data class NodeSummary(
    val id: String = "",
    val name: String = "",
    val location: String = "",
    @SerialName("port_mbps") val portMbps: Int = 0,
    val ready: Boolean = false,
    @SerialName("ticket_expires_at") val ticketExpiresAt: Long = 0,
)

@Serializable
data class CatalogSummary(
    val label: String = "",
    @SerialName("expires_at") val expiresAt: Long = 0,
    val nodes: List<NodeSummary> = emptyList(),
) {
    /** The node the service connects to: the chosen one, or else the first ready one (access.Catalog.Selected). */
    fun selected(id: String): NodeSummary? = nodes.find { it.id == id } ?: nodes.firstOrNull { it.ready }
}

@Serializable
data class TunnelStats(
    val tx: Long = 0,
    val rx: Long = 0,
    @SerialName("connected_at") val connectedAt: Long? = null,
    @SerialName("active_endpoint") val activeEndpoint: String? = null,
)

@Serializable
data class ServiceState(
    val phase: String = Phase.DISCONNECTED,
    val error: String? = null,
    val mode: String = Mode.NONE,
    val profile: ProfileSummary? = null,
    val access: AccessSummary = AccessSummary(),
    val catalog: CatalogSummary? = null,
    @SerialName("selected_node") val selectedNode: String = "",
    /** [NodeSelection.AUTO] or [NodeSelection.PINNED]; null from a service that always keeps the chosen node. */
    @SerialName("node_selection") val nodeSelection: String? = null,
    val loading: Boolean = false,
    @SerialName("access_error") val accessError: String? = null,
    val stats: TunnelStats = TunnelStats(),
    val version: String = "",
) {
    val managed get() = mode == Mode.MANAGED
    /** Like TunnelStatus.running on Android: the tunnel is up or on its way up or down. */
    val running get() = phase in setOf(Phase.CONNECTING, Phase.CONNECTED, Phase.RECONNECTING, Phase.DISCONNECTING)
}

object Phase {
    const val DISCONNECTED = "disconnected"
    const val CONNECTING = "connecting"
    const val CONNECTED = "connected"
    const val RECONNECTING = "reconnecting"
    const val DISCONNECTING = "disconnecting"
    const val ERROR = "error"
}

object NodeSelection {
    /** The service chooses the node and moves to another one when it stops responding. */
    const val AUTO = "auto"
    const val PINNED = "pinned"
}

object Mode {
    const val NONE = "none"
    const val STATIC = "static"
    const val MANAGED = "managed"
}

@Serializable
data class RoutingCategory(
    val id: String = "",
    val title: Map<String, String> = emptyMap(),
    @SerialName("domain_suffix") val domainSuffix: List<String> = emptyList(),
    val domain: List<String> = emptyList(),
)

/** The `routing` result: the bundled categories and the personal exceptions. */
@Serializable
data class RoutingInfo(
    val categories: List<RoutingCategory> = emptyList(),
    val direct: List<String> = emptyList(),
    val proxy: List<String> = emptyList(),
)

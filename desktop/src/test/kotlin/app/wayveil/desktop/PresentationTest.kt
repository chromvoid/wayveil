package app.wayveil.desktop

import java.util.Locale
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertNull
import kotlin.test.assertTrue

class PresentationTest {
    private val strings = Strings.forLocale(Locale.ENGLISH)
    private val catalog = CatalogSummary("Family", 1_800_000_000, listOf(
        NodeSummary("ams", "Amsterdam", "Netherlands", 1000, ready = true),
        NodeSummary("fra", "Frankfurt", "Germany", 1000, ready = false),
    ))
    private val managed = ServiceState(mode = Mode.MANAGED, access = AccessSummary(activated = true), catalog = catalog, selectedNode = "ams")

    private fun present(state: ServiceState, error: String? = null, dismissed: DismissedErrors = DismissedErrors()) =
        present(ServiceLink.Ready(state), error, dismissed, strings)

    @Test
    fun showsTheSelectedNodeOfManagedAccess() {
        val model = present(managed)
        assertEquals("Amsterdam", model.connectionTitle)
        assertEquals("Family", model.connectionSubtitle)
        assertEquals(Str.disconnected, model.statusLine)
        assertTrue(model.showStatistics)
        assertFalse(model.needsProfile)
    }

    @Test
    fun fallsBackToTheFirstReadyNodeAndThenToTheLabel() {
        assertEquals("Amsterdam", present(managed.copy(selectedNode = "gone")).connectionTitle)
        val noneReady = present(managed.copy(selectedNode = "", catalog = catalog.copy(nodes = catalog.nodes.map { it.copy(ready = false) })))
        assertEquals("Family", noneReady.connectionTitle)
        assertNull(noneReady.connectionSubtitle)
        val pending = present(ServiceState(mode = Mode.MANAGED, access = AccessSummary(pending = true)))
        assertEquals(strings[Str.connection_title], pending.connectionTitle)
        assertNull(pending.connectionSubtitle)
    }

    @Test
    fun showsTheAutomaticChoiceAndTheNodeInUse() {
        val auto = managed.copy(nodeSelection = NodeSelection.AUTO)
        assertEquals("Auto · Amsterdam", present(auto).connectionTitle)
        assertEquals("Family", present(auto).connectionSubtitle)
        val choices = nodeChoices(auto)
        assertTrue(choices.showAuto)
        assertTrue(choices.autoSelected)
        assertTrue(choices.autoEnabled)
        assertTrue(choices.nodes.none { it.selected })
        assertEquals(listOf("ams"), choices.nodes.filter { it.inUse }.map { it.node.id })
        // The service refuses `select` while the tunnel runs, for "Auto" as for a node.
        assertFalse(nodeChoices(auto.copy(phase = Phase.CONNECTED)).autoEnabled)
        assertTrue(nodeChoices(auto.copy(phase = Phase.CONNECTED)).nodes.none { it.enabled })
    }

    @Test
    fun marksThePinnedNodeAndNotAuto() {
        val pinned = managed.copy(selectedNode = "fra", nodeSelection = NodeSelection.PINNED)
        assertEquals("Frankfurt", present(pinned).connectionTitle)
        val choices = nodeChoices(pinned)
        assertTrue(choices.showAuto)
        assertFalse(choices.autoSelected)
        // Tapping "Auto" sends `select` with an empty node, which hands the choice back to the service.
        assertEquals("", choices.autoNode)
        assertEquals(listOf("fra"), choices.nodes.filter { it.selected }.map { it.node.id })
        assertTrue(choices.nodes.none { it.inUse })
    }

    @Test
    fun offersNoAutoFromAServiceWithoutIt() {
        val choices = nodeChoices(managed)
        assertFalse(choices.showAuto)
        assertFalse(choices.autoSelected)
        assertEquals(listOf("ams"), choices.nodes.filter { it.selected }.map { it.node.id })
        assertEquals("Amsterdam", present(managed).connectionTitle)
    }

    @Test
    fun waitsForTheServerUntilTheSelectedNodeIsReady() {
        assertEquals(Str.waiting_server, present(managed.copy(selectedNode = "fra")).statusLine)
        assertEquals(Str.waiting_server, present(ServiceState(mode = Mode.MANAGED, access = AccessSummary(pending = true))).statusLine)
        // A terminal access failure also keeps it waiting, as on Android.
        assertEquals(Str.waiting_server, present(managed.copy(accessError = "access_revoked")).statusLine)
        assertEquals(Str.disconnected, present(managed.copy(accessError = "network_error")).statusLine)
        // While the tunnel runs, the line shows the phase.
        assertEquals(Str.connecting, present(managed.copy(selectedNode = "fra", phase = Phase.CONNECTING)).statusLine)
    }

    @Test
    fun describesAStaticProfileAndNoProfile() {
        val static = present(ServiceState(mode = Mode.STATIC, profile = ProfileSummary("Home", "vpn.example.net")))
        assertEquals("Home", static.connectionTitle)
        assertEquals(strings[Str.own_profile], static.connectionSubtitle)
        assertEquals(Str.disconnected, static.statusLine)
        val none = present(ServiceState())
        assertEquals(strings[Str.add_profile], none.connectionTitle)
        assertEquals(strings[Str.add_profile_hint_mac], none.connectionSubtitle)
        assertTrue(none.needsProfile)
        assertFalse(none.showStatistics)
    }

    @Test
    fun mapsEveryPhase() {
        val phases = mapOf(
            Phase.DISCONNECTED to Str.disconnected, Phase.CONNECTING to Str.connecting, Phase.CONNECTED to Str.connected,
            Phase.RECONNECTING to Str.reconnecting, Phase.DISCONNECTING to Str.stopping, Phase.ERROR to Str.connection_error,
        )
        for ((phase, text) in phases) {
            val model = present(ServiceState(mode = Mode.STATIC, profile = ProfileSummary("Home", "h"), phase = phase))
            assertEquals(text, model.statusLine, phase)
            assertEquals(phase in setOf(Phase.CONNECTING, Phase.CONNECTED, Phase.RECONNECTING, Phase.DISCONNECTING), model.running, phase)
            assertEquals(phase != Phase.DISCONNECTING, model.buttonEnabled, phase)
        }
    }

    @Test
    fun showsTheLocalErrorFirstThenThePhaseErrorThenTheAccessError() {
        val failing = managed.copy(phase = Phase.ERROR, error = "server_not_ready", accessError = "network_error")
        assertEquals("Local", present(failing, error = "Local").visibleError)
        assertEquals(strings[Str.server_not_ready], present(failing).visibleError)
        assertEquals(strings[Str.access_network_error], present(failing.copy(error = null)).visibleError)
        assertEquals(strings[Str.start_failed], present(failing.copy(error = "start_failed")).visibleError)
        assertNull(present(managed).visibleError)
    }

    @Test
    fun hidesDismissedErrorsUntilTheyChange() {
        val failing = managed.copy(phase = Phase.ERROR, error = "server_not_ready", accessError = "network_error")
        val dismissed = DismissedErrors(phase = "server_not_ready", access = "network_error")
        assertNull(present(failing, dismissed = dismissed).visibleError)
        assertEquals(strings[Str.tunnel_failed], present(failing.copy(error = "tunnel_failed"), dismissed = dismissed).visibleError)
        // Once the service clears a failure, a later one with the same code shows again.
        val cleared = dismissed.follow(managed)
        assertEquals(DismissedErrors(), cleared)
        assertEquals(dismissed, dismissed.follow(failing))
    }

    @Test
    fun showsTheServiceProblemWithoutAState() {
        val notRunning = present(ServiceLink.NotRunning, null, DismissedErrors(), strings)
        assertEquals(Str.service_not_running, notRunning.statusLine)
        assertFalse(notRunning.buttonEnabled)
        assertNull(notRunning.state)
        assertNull(present(ServiceLink.Forbidden, null, DismissedErrors(), strings).statusLine)
        assertNull(present(ServiceLink.Starting, null, DismissedErrors(), strings).statusLine)
    }

    @Test
    fun mapsServiceErrorCodesToTheAndroidMessages() {
        val expected = mapOf(
            "invalid_invitation" to Str.invalid_invitation, "device_limit_reached" to Str.device_limit_reached,
            "installation_conflict" to Str.activation_conflict, "credential_conflict" to Str.activation_conflict,
            "access_expired" to Str.access_expired, "access_inactive" to Str.access_expired,
            "access_revoked" to Str.access_revoked, "unauthorized" to Str.access_revoked,
            "activating" to Str.access_activating, "server_not_ready" to Str.server_not_ready,
            "node_unavailable" to Str.node_unavailable, "already_activated" to Str.already_activated,
            "try_again_later" to Str.access_rate_limited, "other_vpn_active" to Str.other_vpn_active,
            "network_error" to Str.access_network_error, "disconnect_first" to Str.disconnect_first,
            "start_failed" to Str.start_failed, "tunnel_failed" to Str.tunnel_failed,
            "profile_required" to Str.profile_or_permission_required, "forbidden" to Str.service_forbidden,
            "unavailable" to Str.service_not_running, "duplicate_entry" to Str.routing_duplicate_entry,
            "conflicting_entry" to Str.routing_conflicting_entry, "too_many_entries" to Str.routing_too_many_entries,
            "invalid_domain" to Str.routing_invalid_domain, "tld_not_allowed" to Str.routing_invalid_domain,
            "something_new" to Str.service_error, "invalid_request" to Str.service_error,
        )
        for ((code, key) in expected) assertEquals(strings[platformText(key)], ErrorMessages.message(code, strings), code)
        assertEquals("Invalid profile. Check the server, credentials, and TLS settings.", ErrorMessages.message("invalid_profile", strings))
        assertEquals(strings[Str.save_failed], ErrorMessages.message("something_new", strings, Str.save_failed))
        assertEquals(Str.routing_save_failed, ErrorMessages.routingKey("network_error"))
    }

    @Test
    fun recognisesInvitationLinks() {
        assertTrue(isInvitationLink("  https://link.chromvoid.com/#token"))
        assertTrue(isInvitationLink("wayveil://invite#token"))
        assertFalse(isInvitationLink("hysteria2://secret@vpn.example.net:443"))
        assertFalse(isInvitationLink("{\"server\":\"x\"}"))
    }

    @Test
    fun readsTheSocketPathFromArgumentsThenEnvironment() {
        assertEquals("/tmp/a.sock", socketPath(arrayOf("/tmp/a.sock"), mapOf("WAYVEIL_SOCKET" to "/tmp/b.sock")).toString())
        assertEquals("/tmp/b.sock", socketPath(emptyArray(), mapOf("WAYVEIL_SOCKET" to "/tmp/b.sock")).toString())
        assertEquals(DEFAULT_SOCKET, socketPath(emptyArray(), emptyMap()).toString())
    }
}

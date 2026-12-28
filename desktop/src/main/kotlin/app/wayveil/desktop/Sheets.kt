package app.wayveil.desktop

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.input.pointer.PointerIcon
import androidx.compose.ui.input.pointer.pointerHoverIcon
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import java.text.DateFormat
import java.util.Date
import kotlinx.coroutines.launch

const val APP_VERSION = "0.1.0"
private const val PRIVACY_URL = "https://link.chromvoid.com/privacy"
private const val SUPPORT_URL = "https://link.chromvoid.com/support"

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun Sheet(onDismiss: () -> Unit, content: @Composable ColumnScope.() -> Unit) {
    ModalBottomSheet(onDismissRequest = onDismiss, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true),
        containerColor = Background) {
        Column(Modifier.widthIn(max = 520.dp).fillMaxWidth().align(Alignment.CenterHorizontally).verticalScroll(rememberScrollState())
            .padding(start = 20.dp, end = 20.dp, bottom = 28.dp), verticalArrangement = Arrangement.spacedBy(10.dp), content = content)
    }
}

@Composable
internal fun ConnectionSheet(
    state: ServiceState, controller: WayveilController,
    onRemove: () -> Unit, onPaste: () -> Unit, onFile: () -> Unit, onDismiss: () -> Unit,
) {
    val strings = LocalStrings.current
    val running = state.running
    Sheet(onDismiss) {
        Text(str(Str.connection_title), style = MaterialTheme.typography.titleLarge)
        if (state.managed) {
            val info = state.catalog
            SectionLabel((info?.label?.takeIf { it.isNotEmpty() } ?: str(Str.node_catalog)).uppercase(strings.locale), Modifier.padding(top = 10.dp))
            info?.expiresAt?.takeIf { it > 0 }?.let {
                Text(str(Str.access_valid_until, DateFormat.getDateTimeInstance(DateFormat.MEDIUM, DateFormat.SHORT, strings.locale).format(Date(it * 1000))),
                    color = Muted, style = MaterialTheme.typography.bodySmall)
            }
            if (info?.nodes.isNullOrEmpty()) Text(str(Str.no_nodes), color = Muted, style = MaterialTheme.typography.bodyMedium)
            val choices = nodeChoices(state)
            if (choices.showAuto) NodeOption(choices.autoSelected, choices.autoEnabled, { controller.select(choices.autoNode) }) {
                Column(Modifier.weight(1f)) {
                    Text(str(Str.node_auto), style = MaterialTheme.typography.bodyLarge)
                    Text(str(Str.node_auto_hint), color = Muted, style = MaterialTheme.typography.bodySmall)
                }
            }
            choices.nodes.forEach { (node, selected, inUse, enabled) ->
                NodeOption(selected, enabled, { controller.select(node.id) }) {
                    Column(Modifier.weight(1f)) {
                        Text(node.name, style = MaterialTheme.typography.bodyLarge)
                        if (!node.ready) Text(str(Str.access_activating), color = Muted, style = MaterialTheme.typography.bodySmall)
                        else if (node.location.isNotEmpty()) Text(node.location, color = Muted, style = MaterialTheme.typography.bodySmall)
                    }
                    if (inUse) Text(str(Str.node_in_use), color = Muted, style = MaterialTheme.typography.bodySmall)
                }
            }
            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
                TextButton(onClick = controller::refresh, enabled = !state.loading) {
                    Text(str(if (state.loading) Str.catalog_refreshing else Str.refresh_catalog))
                }
                TextButton(onClick = onRemove, enabled = !running && !state.loading) {
                    Text(str(Str.remove_access), color = Muted)
                }
            }
        } else {
            val profile = state.profile
            if (profile != null) {
                SectionLabel(str(Str.profile), Modifier.padding(top = 10.dp))
                OptionRow(Modifier, selected = true) {
                    Column(Modifier.weight(1f)) {
                        Text(profile.name, style = MaterialTheme.typography.bodyLarge, maxLines = 2, overflow = TextOverflow.Ellipsis)
                        Text(profile.server, color = Muted, style = MaterialTheme.typography.bodySmall, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    }
                    IconButton(onClick = onRemove, enabled = !running) {
                        Icon(Icons.Delete, str(Str.remove_profile), tint = Muted)
                    }
                }
            }
            SectionLabel(str(if (profile == null) Str.add_profile else Str.replace_profile).uppercase(strings.locale),
                Modifier.padding(top = 10.dp))
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                SourceButton(Icons.Paste, Str.source_paste, !running, onPaste)
                SourceButton(Icons.File, Str.source_file, !running, onFile)
            }
        }
        if (running) Text(str(Str.edit_disconnected), color = Cyan.copy(alpha = .7f), style = MaterialTheme.typography.bodySmall)
    }
}

/** A row of the node list; "Auto" and the nodes share it, so they look and answer alike. */
@Composable
private fun NodeOption(selected: Boolean, enabled: Boolean, onClick: () -> Unit, content: @Composable androidx.compose.foundation.layout.RowScope.() -> Unit) {
    OptionRow(Modifier.selectable(selected, enabled = enabled, role = Role.RadioButton, onClick = onClick)
        .then(if (enabled) Modifier.pointerHoverIcon(PointerIcon.Hand) else Modifier), selected) {
        content()
        if (selected) Icon(Icons.Check, null, tint = Cyan)
    }
}

@Composable
private fun androidx.compose.foundation.layout.RowScope.SourceButton(icon: ImageVector, label: Str, enabled: Boolean, onClick: () -> Unit) {
    Surface(onClick = onClick, enabled = enabled, shape = RoundedCornerShape(18.dp), color = Panel,
        contentColor = if (enabled) Cyan else Muted.copy(alpha = .5f),
        modifier = Modifier.weight(1f).then(if (enabled) Modifier.pointerHoverIcon(PointerIcon.Hand) else Modifier)) {
        Column(Modifier.padding(vertical = 14.dp, horizontal = 6.dp), horizontalAlignment = Alignment.CenterHorizontally) {
            Icon(icon, null, modifier = Modifier.size(22.dp))
            Spacer(Modifier.height(6.dp))
            Text(str(label), style = MaterialTheme.typography.labelLarge, textAlign = TextAlign.Center, maxLines = 1)
        }
    }
}

@Composable
internal fun RoutingSheet(running: Boolean, routing: RoutingInfo?, onExceptions: () -> Unit, onDismiss: () -> Unit) {
    val strings = LocalStrings.current
    Sheet(onDismiss) {
        Text(str(Str.routing_title), style = MaterialTheme.typography.titleLarge)
        Spacer(Modifier.height(2.dp))
        Text(str(Str.route_ru_hint), color = Muted, style = MaterialTheme.typography.bodySmall, modifier = Modifier.padding(horizontal = 4.dp))
        val categories = routing?.categories.orEmpty()
        if (categories.isNotEmpty()) {
            StatsSection(str(Str.routing_categories)) {
                categories.forEach { category ->
                    Column {
                        Text(category.title[strings.locale.language] ?: category.title["en"] ?: category.id, style = MaterialTheme.typography.bodyLarge)
                        // Line breaking never breaks before a dot, even after spaces (UAX #14, LB13), so a zero-width
                        // space before each name lets lines break between names instead of inside one.
                        val names = category.domainSuffix.map { ".${displayDomain(it)}" } + category.domain.map(::displayDomain)
                        Text(names.joinToString("  ") { "\u200B$it" }, color = Muted, style = MaterialTheme.typography.bodySmall,
                            maxLines = 2, overflow = TextOverflow.Ellipsis)
                    }
                }
            }
            Spacer(Modifier.height(2.dp))
        }
        SummaryRow(Icons.Route, str(Str.routing_exceptions), null, onClick = onExceptions)
        if (running) Text(str(Str.edit_disconnected), color = Cyan.copy(alpha = .7f), style = MaterialTheme.typography.bodySmall)
    }
}

@Composable
internal fun StatsSheet(state: ServiceState, selectedNode: NodeSummary?, live: LiveStats?, onDismiss: () -> Unit) {
    val strings = LocalStrings.current
    val locale = strings.locale
    val byteUnits = strings.array(StrArray.stats_byte_units)
    val speedUnits = strings.array(StrArray.stats_speed_units)
    val unavailable = str(Str.stats_unavailable)
    val profile = state.profile.takeIf { !state.managed }
    fun bytes(value: Long) = formatTrafficBytes(value, locale, byteUnits)
    Sheet(onDismiss) {
        Text(str(Str.statistics), style = MaterialTheme.typography.titleLarge)
        StatsSection(str(Str.stats_server)) {
            StatsRow(str(Str.stats_server), selectedNode?.name ?: profile?.name ?: unavailable)
            if (!selectedNode?.location.isNullOrEmpty()) StatsRow(str(Str.stats_location), checkNotNull(selectedNode).location)
            if (profile != null) StatsRow(str(Str.stats_address), profile.server)
            StatsRow(str(Str.stats_protocol), str(Str.stats_protocol_value))
            if (selectedNode != null && selectedNode.portMbps > 0) {
                StatsRow(str(Str.stats_port_speed), formatPortSpeed(selectedNode.portMbps, locale, speedUnits))
            }
        }
        if (selectedNode != null && selectedNode.portMbps > 0) Text(str(Str.stats_port_hint),
            color = Muted, style = MaterialTheme.typography.bodySmall, modifier = Modifier.padding(horizontal = 4.dp))
        StatsSection(str(Str.stats_speed)) {
            val rx = live?.rxPerSecond
            val tx = live?.txPerSecond
            StatsRow(str(Str.stats_now), if (rx != null && tx != null)
                str(Str.stats_traffic_value, formatBitrate(rx, locale, speedUnits), formatBitrate(tx, locale, speedUnits)) else unavailable)
        }
        StatsSection(str(Str.stats_traffic)) {
            val stats = live?.stats ?: state.stats
            StatsRow(str(Str.stats_session), str(Str.stats_traffic_value, bytes(stats.rx), bytes(stats.tx)))
        }
    }
}

@Composable
private fun StatsSection(title: String, content: @Composable ColumnScope.() -> Unit) {
    val locale = LocalStrings.current.locale
    SectionLabel(title.uppercase(locale), Modifier.padding(top = 10.dp))
    Surface(shape = RoundedCornerShape(18.dp), color = Panel, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(horizontal = 18.dp, vertical = 14.dp), verticalArrangement = Arrangement.spacedBy(14.dp), content = content)
    }
}

@Composable
private fun StatsRow(label: String, value: String) {
    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(12.dp)) {
        // Labels are short words; values such as host names get the rest of the row.
        Text(label, style = MaterialTheme.typography.bodyLarge, maxLines = 1)
        Column(Modifier.weight(1f), horizontalAlignment = Alignment.End) {
            Text(value, style = MaterialTheme.typography.bodyMedium, textAlign = TextAlign.End)
        }
    }
}

@Composable
internal fun ExceptionsDialog(controller: WayveilController, reconnect: Boolean, onDismiss: () -> Unit) {
    val directInput = remember { mutableStateOf("") }
    val proxyInput = remember { mutableStateOf("") }
    val directError = remember { mutableStateOf<Str?>(null) }
    val proxyError = remember { mutableStateOf<Str?>(null) }
    val scope = rememberCoroutineScope()
    val saving = controller.savingOverrides
    val overrides = controller.overrides
    Dialog(onDismissRequest = { if (!saving) onDismiss() }, properties = DialogProperties(usePlatformDefaultWidth = false)) {
        Surface(modifier = Modifier.fillMaxSize()) {
            Column(Modifier.fillMaxSize(), horizontalAlignment = Alignment.CenterHorizontally) {
                Row(Modifier.widthIn(max = 520.dp).fillMaxWidth().padding(start = 24.dp, end = 12.dp, top = 12.dp, bottom = 12.dp),
                    verticalAlignment = Alignment.CenterVertically) {
                    Text(str(Str.routing_exceptions), style = MaterialTheme.typography.headlineSmall, modifier = Modifier.weight(1f))
                    IconButton(onClick = onDismiss, enabled = !saving) { Icon(Icons.Close, str(Str.close)) }
                }
                LazyColumn(Modifier.widthIn(max = 520.dp).fillMaxWidth().weight(1f),
                    contentPadding = PaddingValues(start = 24.dp, end = 24.dp, bottom = 24.dp),
                    verticalArrangement = Arrangement.spacedBy(12.dp)) {
                    item {
                        Column(verticalArrangement = Arrangement.spacedBy(12.dp)) {
                            Text(str(Str.routing_exceptions_hint), style = MaterialTheme.typography.bodyMedium,
                                color = MaterialTheme.colorScheme.onSurfaceVariant)
                            if (controller.overridesDamaged) Text(str(Str.routing_overrides_damaged),
                                style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.error)
                            if (reconnect) Text(str(Str.routing_reconnect_hint),
                                style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
                        }
                    }
                    for (direct in listOf(true, false)) {
                        val input = if (direct) directInput else proxyInput
                        val error = if (direct) directError else proxyError
                        val names = if (direct) overrides.direct else overrides.proxy
                        val add = {
                            scope.launch {
                                error.value = controller.updateOverrides { add(input.value, direct) }
                                if (error.value == null) input.value = ""
                            }
                        }
                        item(key = "$direct:input") {
                            Column(verticalArrangement = Arrangement.spacedBy(12.dp)) {
                                Text(str(if (direct) Str.routing_exceptions_direct else Str.routing_exceptions_proxy),
                                    style = MaterialTheme.typography.titleLarge)
                                OutlinedTextField(input.value, onValueChange = { input.value = it; error.value = null },
                                    label = { Text(str(Str.routing_site_address)) },
                                    keyboardOptions = KeyboardOptions(autoCorrectEnabled = false, keyboardType = KeyboardType.Uri, imeAction = ImeAction.Done),
                                    keyboardActions = KeyboardActions(onDone = { if (!saving && input.value.isNotBlank()) add() }),
                                    singleLine = true, enabled = !saving, isError = error.value != null,
                                    supportingText = error.value?.let { key -> { Text(str(key)) } },
                                    modifier = Modifier.fillMaxWidth())
                                Button(onClick = { add() }, enabled = !saving && input.value.isNotBlank(), modifier = Modifier.fillMaxWidth()) {
                                    Text(str(Str.routing_add))
                                }
                            }
                        }
                        if (names.isEmpty()) item(key = "$direct:empty") {
                            Text(str(Str.routing_empty), style = MaterialTheme.typography.bodyMedium,
                                color = MaterialTheme.colorScheme.onSurfaceVariant)
                        }
                        items(names, key = { "$direct:$it" }) { domain ->
                            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                                Text(displayDomain(domain), style = MaterialTheme.typography.bodyLarge, modifier = Modifier.weight(1f))
                                IconButton(onClick = { scope.launch { error.value = controller.updateOverrides { remove(domain, direct) } } }, enabled = !saving) {
                                    Icon(Icons.Delete, str(Str.routing_remove, domain))
                                }
                            }
                        }
                    }
                }
            }
        }
    }
}

@Composable
internal fun ConfirmRemoveDialog(managed: Boolean, onConfirm: () -> Unit, onDismiss: () -> Unit) {
    AlertDialog(onDismissRequest = onDismiss,
        title = { Text(str(if (managed) Str.remove_access else Str.remove_profile)) },
        text = { Text(str(if (managed) Str.remove_access_confirm else Str.remove_confirm)) },
        confirmButton = { TextButton(onClick = onConfirm) { Text(str(Str.remove)) } },
        dismissButton = { TextButton(onClick = onDismiss) { Text(str(Str.cancel)) } })
}

@Composable
internal fun ImportDialog(controller: WayveilController, openLink: (String) -> Unit, onFile: () -> Unit) {
    val text = controller.importText
    val saving = controller.saving
    val error = controller.error
    val invitation = isInvitationLink(text)
    // As wide as the window allows, so the two buttons share a row as they do on a phone.
    AlertDialog(onDismissRequest = { if (!saving) controller.dismissImport() },
        modifier = Modifier.padding(horizontal = 24.dp).widthIn(max = 560.dp),
        properties = DialogProperties(usePlatformDefaultWidth = false),
        title = { Text(str(Str.import_title)) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState())) {
                Text(str(Str.import_hint_mac), color = Muted)
                Spacer(Modifier.height(18.dp))
                OutlinedTextField(text, onValueChange = { if (it.length <= MAX_PROFILE_LENGTH) { controller.importText = it; controller.error = null } },
                    label = { Text(str(Str.profile_input)) },
                    visualTransformation = PasswordVisualTransformation(),
                    keyboardOptions = KeyboardOptions(autoCorrectEnabled = false, keyboardType = KeyboardType.Password),
                    enabled = !saving, minLines = 2, maxLines = 4, modifier = Modifier.fillMaxWidth())
                Spacer(Modifier.height(10.dp))
                TextButton(onClick = onFile, enabled = !saving) { Text(str(Str.open_file)) }
                if (invitation) {
                    Text(str(Str.activation_disclosure), style = MaterialTheme.typography.bodySmall)
                    TextButton(onClick = { openLink(PRIVACY_URL) }) { Text(str(Str.privacy_policy)) }
                }
                if (error != null) Text(error, color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall)
            }
        },
        confirmButton = {
            TextButton(onClick = controller::importProfile, enabled = text.isNotBlank() && !saving) {
                Text(str(if (invitation) Str.activate_device else Str.import_profile))
            }
        },
        dismissButton = { TextButton(onClick = controller::dismissImport, enabled = !saving) { Text(str(Str.cancel)) } })
}

@Composable
internal fun AboutDialog(version: String, openLink: (String) -> Unit, onDismiss: () -> Unit) {
    AlertDialog(onDismissRequest = onDismiss,
        icon = { Icon(Icons.Portal, null, Modifier.size(40.dp), tint = Cyan) },
        title = { Text(str(Str.about)) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState())) {
                Text(str(platformText(Str.about_body_linux), version), style = MaterialTheme.typography.bodyMedium)
                Spacer(Modifier.height(8.dp))
                TextButton(onClick = { openLink(PRIVACY_URL) }) { Text(str(Str.privacy_policy)) }
                TextButton(onClick = { openLink(SUPPORT_URL) }) { Text(str(Str.support)) }
            }
        },
        confirmButton = { TextButton(onClick = onDismiss) { Text(str(Str.close)) } })
}

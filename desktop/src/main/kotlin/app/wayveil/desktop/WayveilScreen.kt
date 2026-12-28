package app.wayveil.desktop

import androidx.compose.animation.Crossfade
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.interaction.collectIsPressedAsState
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.RowScope
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.aspectRatio
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.geometry.Rect
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.input.pointer.PointerIcon
import androidx.compose.ui.input.pointer.pointerHoverIcon
import androidx.compose.ui.layout.LayoutCoordinates
import androidx.compose.ui.layout.onGloballyPositioned
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import java.io.File
import java.util.prefs.Preferences
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive

internal enum class PortalStyle(val label: Str, val shaderID: Float, val openingSeconds: Float) {
    SILK(Str.portal_silk, 0f, .66f),
    ECLIPSE(Str.portal_eclipse, 1f, .58f),
    ORBITS(Str.portal_orbits, 2f, .8f),
    AURORA(Str.portal_aurora, 3f, .88f),
}

@Composable
private fun SettingsMenu(style: PortalStyle, onSelect: (PortalStyle) -> Unit, onAbout: () -> Unit) {
    var expanded by remember { mutableStateOf(false) }
    Box {
        IconButton(onClick = { expanded = true }) {
            Icon(Icons.Settings, str(Str.settings), tint = Muted)
        }
        DropdownMenu(expanded = expanded, onDismissRequest = { expanded = false }) {
            Text(str(Str.portal_animation), color = Muted, style = MaterialTheme.typography.labelLarge,
                modifier = Modifier.padding(horizontal = 16.dp, vertical = 8.dp))
            PortalStyle.entries.forEach { option ->
                DropdownMenuItem(
                    text = { Text(str(option.label)) },
                    trailingIcon = { if (option == style) Icon(Icons.Check, null, tint = Cyan) },
                    modifier = Modifier.semantics { selected = option == style },
                    onClick = { onSelect(option); expanded = false },
                )
            }
            HorizontalDivider()
            DropdownMenuItem(text = { Text(str(Str.about)) }, onClick = { expanded = false; onAbout() })
        }
    }
}

/** The tunnel counters, read once a second while the window shows a connected tunnel. */
class LiveStats(val stats: TunnelStats, val rxPerSecond: Double?, val txPerSecond: Double?)

@Composable
private fun rememberLiveStats(controller: WayveilController, connected: Boolean, visible: Boolean, initial: TunnelStats): LiveStats? {
    var live by remember { mutableStateOf<LiveStats?>(null) }
    LaunchedEffect(connected, visible) {
        if (!connected || !visible) { live = null; return@LaunchedEffect }
        var previous = controller.status()?.stats ?: initial
        var previousAt = System.nanoTime()
        live = LiveStats(previous, null, null)
        while (isActive) {
            delay(1_000)
            val stats = controller.status()?.stats ?: continue
            val measuredAt = System.nanoTime()
            val elapsed = (measuredAt - previousAt) / 1e9
            live = if (elapsed > 0 && stats.rx >= previous.rx && stats.tx >= previous.tx) {
                LiveStats(stats, (stats.rx - previous.rx) / elapsed, (stats.tx - previous.tx) / elapsed)
            } else LiveStats(stats, null, null)
            previous = stats
            previousAt = measuredAt
        }
    }
    return live
}

@Composable
fun WayveilScreen(controller: WayveilController, model: MainModel, visible: Boolean, pickFile: () -> File?, openLink: (String) -> Unit) {
    val strings = LocalStrings.current
    var about by remember { mutableStateOf(false) }
    val preferences = remember { Preferences.userRoot().node("app/wayveil") }
    var portalStyle by remember {
        val saved = preferences.get("portal_style", "")
        mutableStateOf(PortalStyle.entries.firstOrNull { it.name == saved } ?: PortalStyle.SILK)
    }
    var remove by remember { mutableStateOf(false) }
    var exceptions by remember { mutableStateOf(false) }
    var connection by remember { mutableStateOf(false) }
    var routing by remember { mutableStateOf(false) }
    var statistics by remember { mutableStateOf(false) }
    val state = model.state
    val endY = with(LocalDensity.current) { 380.dp.toPx() }
    val backdrop = remember(endY) { PortalBackdrop(PageTop, Background, endY) }
    val connected = model.phase == PortalPhase.CONNECTED
    val live = rememberLiveStats(controller, connected, visible, state?.stats ?: TunnelStats())
    val speedUnits = strings.array(StrArray.stats_speed_units)
    val speed = live?.takeIf { connected }?.let { stats ->
        val rx = stats.rxPerSecond ?: return@let null
        val tx = stats.txPerSecond ?: return@let null
        strings.format(Str.stats_traffic_value, formatBitrate(rx, strings.locale, speedUnits), formatBitrate(tx, strings.locale, speedUnits))
    }
    // The portal's passage runs as fast as the tunnel is busy, both directions together.
    val trafficBps = live?.takeIf { connected }?.let { stats ->
        (stats.rxPerSecond ?: return@let null) + (stats.txPerSecond ?: return@let null)
    }
    Surface(color = Background, modifier = Modifier.fillMaxSize()) {
        Box(Modifier.fillMaxSize().background(backdrop.brush), contentAlignment = Alignment.TopCenter) {
            Column(Modifier.widthIn(max = 520.dp).fillMaxWidth().verticalScroll(rememberScrollState()).padding(horizontal = 24.dp, vertical = 18.dp),
                horizontalAlignment = Alignment.CenterHorizontally) {
                Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                    Text(str(Str.app_name), fontSize = 29.sp, fontWeight = FontWeight.SemiBold, letterSpacing = (-1).sp, modifier = Modifier.weight(1f))
                    SettingsMenu(portalStyle, onSelect = {
                        portalStyle = it
                        preferences.put("portal_style", it.name)
                    }, onAbout = { about = true })
                }
                Spacer(Modifier.height(12.dp))
                PortalButton(model.phase, model.statusLine?.let { str(it) }.orEmpty(), model.buttonEnabled, model.state != null,
                    trafficBps, backdrop, visible, portalStyle) {
                    if (!model.running && model.needsProfile) connection = true else controller.connectOrDisconnect()
                }
                // Always one line, so the rows below never move when the phase changes.
                Spacer(Modifier.height(18.dp))
                Crossfade(model.statusLine, label = "status") {
                    Text(it?.let { key -> str(key) }.orEmpty(), color = Muted, textAlign = TextAlign.Center, style = MaterialTheme.typography.bodyMedium,
                        maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.widthIn(max = 330.dp))
                }
                Spacer(Modifier.height(28.dp))
                val visibleError = model.visibleError
                if (visibleError != null) {
                    Surface(color = MaterialTheme.colorScheme.errorContainer.copy(alpha = .5f), shape = RoundedCornerShape(18.dp)) {
                        Row(Modifier.padding(start = 16.dp, top = 8.dp, bottom = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                            Text(visibleError, modifier = Modifier.weight(1f), color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodyMedium)
                            IconButton(onClick = controller::dismissError) { Icon(Icons.Close, str(Str.dismiss_error)) }
                        }
                    }
                    Spacer(Modifier.height(16.dp))
                }
                when (model.service) {
                    ServiceLink.NotRunning -> ServicePanel(str(platformText(Str.service_not_running_hint)), serviceStartCommand())
                    ServiceLink.Forbidden -> ServicePanel(str(platformText(Str.service_forbidden)), null)
                    ServiceLink.Starting -> Unit
                    is ServiceLink.Ready -> {
                        SummaryRow(Icons.Server, model.connectionTitle, model.connectionSubtitle) { connection = true }
                        Spacer(Modifier.height(10.dp))
                        val exceptionCount = controller.overrides.count
                        SummaryRow(Icons.Route, title = str(Str.route_ru),
                            subtitle = if (exceptionCount > 0) str(Str.routing_exceptions_count, exceptionCount) else null) { routing = true }
                        if (model.showStatistics) {
                            Spacer(Modifier.height(10.dp))
                            SummaryRow(Icons.Stats, str(Str.statistics), if (connected) speed else null) { statistics = true }
                        }
                    }
                }
                Spacer(Modifier.height(24.dp))
            }
        }
    }
    if (state != null) {
        val running = state.running
        if (connection) ConnectionSheet(state, controller,
            onRemove = { remove = true },
            onPaste = { connection = false; controller.paste() },
            onFile = { connection = false; pickFile()?.let(controller::openFile) },
            onDismiss = { connection = false })
        if (routing) RoutingSheet(running, controller.routing, onExceptions = { exceptions = true }, onDismiss = { routing = false })
        if (statistics) StatsSheet(state, model.selectedNode, live?.takeIf { connected }) { statistics = false }
        if (exceptions) ExceptionsDialog(controller, running, onDismiss = { exceptions = false })
        if (remove) ConfirmRemoveDialog(state.managed, onConfirm = { controller.remove(); remove = false }, onDismiss = { remove = false })
    }
    if (controller.importing) ImportDialog(controller, openLink,
        onFile = { pickFile()?.let(controller::openFile) })
    if (about) AboutDialog(state?.version?.takeIf { it.isNotEmpty() } ?: APP_VERSION, openLink) { about = false }
}

@Composable
private fun ServicePanel(text: String, command: String?) {
    Surface(shape = RoundedCornerShape(20.dp), color = Panel, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(horizontal = 18.dp, vertical = 16.dp), verticalArrangement = Arrangement.spacedBy(12.dp)) {
            Text(text, color = Muted, style = MaterialTheme.typography.bodyMedium)
            if (command != null) SelectionContainer {
                Surface(shape = RoundedCornerShape(12.dp), color = Background, modifier = Modifier.fillMaxWidth()) {
                    Text(command, color = Cyan, fontFamily = FontFamily.Monospace, fontSize = 13.sp,
                        modifier = Modifier.padding(horizontal = 14.dp, vertical = 10.dp))
                }
            }
        }
    }
}

@Composable
internal fun SummaryRow(icon: ImageVector, title: String, subtitle: String?, border: BorderStroke? = null, enabled: Boolean = true, onClick: () -> Unit) {
    Surface(onClick = onClick, enabled = enabled, border = border, shape = RoundedCornerShape(20.dp), color = Panel,
        modifier = Modifier.fillMaxWidth().pointerHoverIcon(PointerIcon.Hand)) {
        Row(Modifier.padding(start = 18.dp, end = 12.dp, top = 14.dp, bottom = 14.dp), verticalAlignment = Alignment.CenterVertically) {
            Icon(icon, null, tint = Cyan, modifier = Modifier.size(22.dp))
            Spacer(Modifier.width(14.dp))
            Column(Modifier.weight(1f)) {
                Text(title, style = MaterialTheme.typography.bodyLarge, maxLines = 1, overflow = TextOverflow.Ellipsis)
                if (subtitle != null) Text(subtitle, color = Muted, style = MaterialTheme.typography.bodySmall,
                    maxLines = 1, overflow = TextOverflow.Ellipsis)
            }
            if (enabled) Icon(Icons.ArrowRight, null, tint = Muted)
        }
    }
}

@Composable
internal fun OptionRow(modifier: Modifier, selected: Boolean, content: @Composable RowScope.() -> Unit) {
    Surface(shape = RoundedCornerShape(18.dp), color = Panel, modifier = Modifier.fillMaxWidth(),
        border = if (selected) BorderStroke(1.dp, Cyan.copy(alpha = .45f)) else null) {
        Row(modifier.heightIn(min = 56.dp).padding(start = 18.dp, end = 10.dp, top = 8.dp, bottom = 8.dp),
            verticalAlignment = Alignment.CenterVertically, content = content)
    }
}

@Composable
internal fun SectionLabel(text: String, modifier: Modifier = Modifier) {
    Text(text, modifier, color = Muted, fontSize = 10.sp, fontWeight = FontWeight.SemiBold, letterSpacing = 1.3.sp)
}

@Composable
private fun PortalButton(phase: PortalPhase, statusText: String, enabled: Boolean, available: Boolean, trafficBps: Double?,
                         backdrop: PortalBackdrop, visible: Boolean, style: PortalStyle, onClick: () -> Unit) {
    val running = phase !in setOf(PortalPhase.DISCONNECTED, PortalPhase.ERROR)
    var stageCoordinates by remember { mutableStateOf<LayoutCoordinates?>(null) }
    var logoCoordinates by remember { mutableStateOf<LayoutCoordinates?>(null) }
    var logoBounds by remember { mutableStateOf(Rect.Zero) }
    fun updateLogoBounds() {
        val stage = stageCoordinates
        val logo = logoCoordinates
        if (stage != null && stage.isAttached && logo != null && logo.isAttached) {
            logoBounds = stage.localBoundingBoxOf(logo, clipBounds = false)
        }
    }
    BoxWithConstraints(Modifier.widthIn(max = 292.dp).fillMaxWidth().aspectRatio(1f)
        .onGloballyPositioned { stageCoordinates = it; updateLogoBounds() }, contentAlignment = Alignment.Center) {
        val diameter = minOf(164.dp, maxWidth * .6f)
        val interaction = remember { MutableInteractionSource() }
        val pressed by interaction.collectIsPressedAsState()
        PortalEffect(phase, diameter, logoBounds, pressed, trafficBps, backdrop, visible, style, Modifier.matchParentSize())
        // The ring reads as the edge of the button, so a click anywhere up to its outer edge counts.
        // It answers the press itself, so there is no ripple on top of it.
        Box(Modifier.size(diameter * 1.5f).clip(CircleShape)
            .clickable(interaction, indication = null, enabled = enabled, role = Role.Button, onClick = onClick)
            .then(if (enabled) Modifier.pointerHoverIcon(PointerIcon.Hand) else Modifier)
            .semantics { stateDescription = statusText },
            contentAlignment = Alignment.Center) {
            Column(Modifier.size(diameter), horizontalAlignment = Alignment.CenterHorizontally,
                verticalArrangement = Arrangement.Center) {
                Spacer(Modifier.size(diameter * .38f).onGloballyPositioned { logoCoordinates = it; updateLogoBounds() })
                Spacer(Modifier.height(8.dp))
                Text(str(if (running) Str.disconnect else Str.connect),
                    // Without the service there is nothing to connect, so the label fades like a disabled control.
                    color = if (available) Cyan else Cyan.copy(alpha = .38f), style = MaterialTheme.typography.labelLarge, textAlign = TextAlign.Center,
                    modifier = Modifier.padding(horizontal = 12.dp))
            }
        }
    }
}

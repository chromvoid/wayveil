package app.wayveil

import android.app.StatusBarManager
import android.content.ClipData
import android.content.ClipDescription
import android.content.ClipboardManager
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.os.Build
import android.os.PersistableBundle
import android.os.SystemClock
import android.widget.Toast
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.interaction.collectIsPressedAsState
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.selection.selectableGroup
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.KeyboardArrowRight
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Delete
import androidx.compose.material.icons.filled.Info
import androidx.compose.material.icons.filled.Search
import androidx.compose.material.icons.filled.Settings
import androidx.compose.material.icons.filled.Share
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.geometry.Rect
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.FilterQuality
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.layout.LayoutCoordinates
import androidx.compose.ui.layout.onGloballyPositioned
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.platform.LocalUriHandler
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.res.stringArrayResource
import androidx.compose.ui.semantics.LiveRegionMode
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.liveRegion
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import androidx.core.content.edit
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.lifecycle.repeatOnLifecycle
import com.chromvoid.core.mobile.Mobile
import com.journeyapps.barcodescanner.BarcodeEncoder
import java.text.NumberFormat
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import kotlinx.coroutines.delay
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

internal enum class PortalStyle(val label: Int, val shaderID: Float, val openingSeconds: Float) {
    SILK(R.string.portal_silk, 0f, .66f),
    ECLIPSE(R.string.portal_eclipse, 1f, .58f),
    ORBITS(R.string.portal_orbits, 2f, .8f),
    AURORA(R.string.portal_aurora, 3f, .88f),
}

@Composable
private fun SettingsMenu(onAppearance: () -> Unit, onAbout: () -> Unit) {
    var expanded by remember { mutableStateOf(false) }
    Box {
        IconButton(onClick = { expanded = true }) {
            Icon(Icons.Default.Settings, stringResource(R.string.settings), tint = Muted)
        }
        DropdownMenu(expanded = expanded, onDismissRequest = { expanded = false }) {
            DropdownMenuItem(text = { Text(stringResource(R.string.appearance)) }, onClick = { expanded = false; onAppearance() })
            HorizontalDivider()
            DropdownMenuItem(text = { Text(stringResource(R.string.about)) }, onClick = { expanded = false; onAbout() })
        }
    }
}

private val Cyan = Color(0xFF84D5FF)
private val Background = Color(0xFF0B0D10)
private val Panel = Color(0xFF141B22)
private val Backdrop = PortalBackdrop(Color(0xFF0E2D3B), Background, endY = 1000f)
private val Muted = Color(0xFFA5B4C2)
private val Amber = Color(0xFFFFC46B)

@Composable
fun WayveilTheme(content: @Composable () -> Unit) {
    MaterialTheme(colorScheme = darkColorScheme(
        primary = Cyan, onPrimary = Color(0xFF072C3C), background = Background,
        surface = Panel, surfaceVariant = Color(0xFF1E2933), onSurface = Color(0xFFEDF3F8),
        onSurfaceVariant = Muted, outline = Color(0xFF2C3B47), error = Color(0xFFFFB4AB),
    ), content = content)
}

@Composable
fun WayveilScreen(
    profile: ConnectionProfile?, status: TunnelStatus, error: String?,
    access: DeviceAccess?, catalog: AccessState, metrics: MetricsSnapshot?, traffic: TrafficTotals,
    overrides: RoutingOverrides, overridesDamaged: Boolean, savingOverrides: Boolean,
    vpnApps: List<VpnApp>?, selectedVpnApps: Set<String>, vpnAppsOpen: Boolean,
    onOpenVpnApps: () -> Unit, onDismissVpnApps: () -> Unit, onSelectVpnApp: (String, Boolean) -> Unit,
    onAddException: suspend (String, Boolean) -> Int?, onRemoveException: suspend (String, Boolean) -> Int?,
    onConnect: () -> Unit, onPaste: () -> Unit, onScan: () -> Unit, onFile: () -> Unit, onRemove: () -> Unit,
    onRefresh: () -> Unit, onSelectNode: (String) -> Unit,
    onDismissError: () -> Unit,
    appUpdateState: AppUpdateState, onAppUpdate: () -> Unit,
    autoUpdateHint: Boolean, onOpenPlayStore: () -> Unit,
) {
    var about by remember { mutableStateOf(false) }
    val context = LocalContext.current
    val preferences = remember { context.getSharedPreferences("settings", Context.MODE_PRIVATE) }
    var appearance by rememberSaveable { mutableStateOf(false) }
    var shortcuts by rememberSaveable { mutableStateOf(false) }
    var layout by remember {
        val saved = preferences.getString("home_layout", null)
        mutableStateOf(HomeLayout.entries.firstOrNull { it.name == saved } ?: HomeLayout.BALANCED)
    }
    var portalStyle by remember {
        val saved = preferences.getString("portal_style", null)
        mutableStateOf(PortalStyle.entries.firstOrNull { it.name == saved } ?: PortalStyle.SILK)
    }
    var remove by remember { mutableStateOf(false) }
    var exceptions by rememberSaveable { mutableStateOf(false) }
    var connection by rememberSaveable { mutableStateOf(false) }
    var routing by rememberSaveable { mutableStateOf(false) }
    var statistics by rememberSaveable { mutableStateOf(false) }
    val locale = LocalConfiguration.current.locales[0]
    val byteUnits = stringArrayResource(R.array.stats_byte_units)
    val connected = status.phase == TunnelPhase.CONNECTED
    val samples = rememberSpeedSamples(connected, metrics?.startedAt)
    val liveSpeed = samples.lastOrNull()?.rates
    val latency = metrics?.latencyMillis?.takeIf { connected }?.let {
        stringResource(R.string.stats_latency_value, NumberFormat.getIntegerInstance(locale).format(it))
    } ?: stringResource(R.string.stats_unavailable)
    val exceptionCount = overrides.direct.size + overrides.proxy.size
    val appsSubtitle = if (selectedVpnApps.isEmpty()) stringResource(R.string.vpn_apps_none)
        else stringResource(R.string.vpn_apps_count, selectedVpnApps.size)
    val selectedNode = catalog.catalog?.selected(access?.node.orEmpty(), access?.russiaPin == true)
    val russiaExit = (status.node ?: selectedNode)?.russiaExit == true
    val sitesSubtitle = if (russiaExit) stringResource(R.string.route_all)
        else if (exceptionCount > 0) stringResource(R.string.routing_exceptions_count, exceptionCount)
        else stringResource(R.string.route_ru)
    val dashboard = layout == HomeLayout.DASHBOARD
    val minimal = layout == HomeLayout.MINIMAL
    val statusText = when (status.phase) {
        TunnelPhase.DISCONNECTED -> R.string.disconnected
        TunnelPhase.CONNECTING -> R.string.connecting
        TunnelPhase.CONNECTED -> R.string.connected
        TunnelPhase.RECONNECTING -> R.string.reconnecting
        TunnelPhase.STOPPING -> R.string.stopping
        TunnelPhase.ERROR -> R.string.connection_error
    }
    Surface(color = Background, modifier = Modifier.fillMaxSize()) {
        BoxWithConstraints(Modifier.fillMaxSize().background(Backdrop.brush)
            .safeDrawingPadding(), contentAlignment = Alignment.TopCenter) {
            val width = minOf(maxWidth, 520.dp)
            val sideBySide = dashboard && width >= 320.dp && LocalDensity.current.fontScale <= 1.2f
            val compact = maxHeight < width * 1.75f
            Column(Modifier.widthIn(max = 520.dp).fillMaxWidth().verticalScroll(rememberScrollState())
                .heightIn(min = maxHeight).padding(horizontal = if (dashboard) width * .056f else 24.dp,
                    vertical = if (dashboard) 10.dp else 18.dp),
                horizontalAlignment = Alignment.CenterHorizontally) {
                Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                    Text(stringResource(R.string.app_name), fontSize = 29.sp, fontWeight = FontWeight.SemiBold, letterSpacing = (-1).sp, modifier = Modifier.weight(1f))
                    SettingsMenu(onAppearance = { appearance = true }, onAbout = { about = true })
                }
                Spacer(Modifier.height(12.dp))
                if (appUpdateState != AppUpdateState.None) {
                    AppUpdateCard(appUpdateState, status.running, onAppUpdate)
                    Spacer(Modifier.height(16.dp))
                }
                val managedReady = selectedNode?.ready == true &&
                    catalog.error?.let { AccessFailure(it).terminal } != true
                val needsProfile = profile == null && access == null
                val node = status.node ?: selectedNode
                val server = when {
                    access != null -> node?.name ?: catalog.catalog?.label ?: stringResource(R.string.connection_title)
                    profile != null -> profile.name
                    else -> stringResource(R.string.add_profile)
                }
                val mode = when {
                    access?.node == "" -> stringResource(R.string.node_automatic)
                    access != null -> if (node != null) catalog.catalog?.label else null
                    profile != null -> stringResource(R.string.own_profile)
                    else -> stringResource(R.string.add_profile_hint)
                }
                if (!minimal) {
                    if (dashboard && access != null) {
                        DashboardServer(node, server, access.node.isEmpty(), connected) { connection = true }
                    } else if (dashboard || needsProfile) {
                        SummaryRow(R.drawable.ic_server, server, mode) { connection = true }
                    } else {
                        Surface(onClick = { connection = true }, shape = CircleShape, color = Panel) {
                            Row(Modifier.heightIn(min = 48.dp).padding(horizontal = 16.dp),
                                horizontalArrangement = Arrangement.spacedBy(8.dp), verticalAlignment = Alignment.CenterVertically) {
                                Icon(painterResource(R.drawable.ic_server), null, tint = Cyan, modifier = Modifier.size(18.dp))
                                Text(server, Modifier.weight(1f, fill = false), maxLines = 1, overflow = TextOverflow.Ellipsis)
                                if (access?.node == "") Text(stringResource(R.string.node_automatic), color = Cyan,
                                    style = MaterialTheme.typography.labelMedium)
                                Icon(Icons.AutoMirrored.Filled.KeyboardArrowRight, null, tint = Muted)
                            }
                        }
                    }
                    Spacer(Modifier.height(12.dp))
                }
                val line = when {
                    !status.running && access != null && !managedReady -> R.string.waiting_server
                    status.running && status.whitelistError != null -> R.string.whitelist_status_blocked
                    status.phase == TunnelPhase.CONNECTED && status.path == TunnelPath.WHITELIST ->
                        if (status.fallback) R.string.fallback_status_connected else R.string.whitelist_status_connected
                    else -> statusText
                }
                val portal: @Composable () -> Unit = {
                    PortalButton(status.phase, stringResource(statusText), status.phase != TunnelPhase.STOPPING,
                        liveSpeed?.let { it.first + it.second }, portalStyle) {
                        if (!status.running && needsProfile && selectedVpnApps.isNotEmpty()) connection = true else onConnect()
                    }
                }
                Spacer(Modifier.weight(1f))
                if (sideBySide) {
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Box(Modifier.weight(1f)) {
                            HomeStatus(stringResource(line), status.phase, metrics?.startedAt, latency, stacked = true) { statistics = true }
                        }
                        Box(Modifier.width((width * .47f).coerceIn(156.dp, 216.dp))) { portal() }
                    }
                } else {
                    Box(Modifier.widthIn(max = if (minimal) 292.dp else 260.dp)) { portal() }
                    HomeStatus(stringResource(line), status.phase, metrics?.startedAt, latency.takeIf { dashboard },
                        stacked = minimal || dashboard) { statistics = true }
                }
                if (dashboard) Spacer(Modifier.weight(1f))
                if (!minimal) {
                    HomeSpeeds(samples, latency, dashboard, compact) { statistics = true }
                }
                if (!dashboard) Spacer(Modifier.weight(1f))
                Spacer(Modifier.height(if (dashboard) 12.dp else 16.dp))
                if (status.running && (status.path == TunnelPath.WHITELIST || status.whitelistError != null)) {
                    WhitelistCard(status, locale, byteUnits)
                    Spacer(Modifier.height(16.dp))
                }
                val catalogError = catalog.error?.let(::AccessFailure)?.takeIf { !status.running || it.terminal }
                val visibleError = error ?: status.error ?: catalogError?.let { stringResource(it.messageResource) }
                if (visibleError != null) {
                    Surface(color = MaterialTheme.colorScheme.errorContainer.copy(alpha = .5f), shape = RoundedCornerShape(18.dp)) {
                        Row(Modifier.padding(start = 16.dp, top = 8.dp, bottom = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                            Text(visibleError, modifier = Modifier.weight(1f), color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodyMedium)
                            IconButton(onClick = onDismissError) { Icon(Icons.Default.Close, stringResource(R.string.dismiss_error)) }
                        }
                    }
                    Spacer(Modifier.height(16.dp))
                }
                if (autoUpdateHint) {
                    // Play has known about the update for days, so its auto-update is likely off for this app.
                    SummaryRow(R.drawable.ic_autorenew, title = stringResource(R.string.auto_update_hint),
                        subtitle = stringResource(R.string.auto_update_hint_steps), onClick = onOpenPlayStore)
                    Spacer(Modifier.height(10.dp))
                }
                if (minimal) {
                    SummaryRow(R.drawable.ic_server, server, mode) { connection = true }
                    Spacer(Modifier.height(10.dp))
                    SummaryRow(R.drawable.ic_apps, stringResource(R.string.home_apps_sites), null) { shortcuts = true }
                } else if (dashboard && LocalDensity.current.fontScale <= 1.2f) {
                    Row(Modifier.height(IntrinsicSize.Min), horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                        HomeShortcut(R.drawable.ic_apps, stringResource(R.string.home_apps), appsSubtitle,
                            true, Modifier.weight(1f).fillMaxHeight(), selectedVpnApps, onOpenVpnApps)
                        HomeShortcut(R.drawable.ic_route, stringResource(R.string.home_sites), sitesSubtitle,
                            true, Modifier.weight(1f).fillMaxHeight()) { routing = true }
                    }
                } else {
                    HomeShortcut(R.drawable.ic_apps, stringResource(R.string.home_apps), appsSubtitle,
                        false, Modifier.fillMaxWidth(), selectedVpnApps, onOpenVpnApps)
                    Spacer(Modifier.height(10.dp))
                    HomeShortcut(R.drawable.ic_route, stringResource(R.string.home_sites), sitesSubtitle,
                        false, Modifier.fillMaxWidth()) { routing = true }
                }
            }
        }
    }
    if (appearance) AppearanceSheet(layout, portalStyle,
        onLayout = {
            layout = it
            preferences.edit { putString("home_layout", it.name) }
        },
        onStyle = {
            portalStyle = it
            preferences.edit { putString("portal_style", it.name) }
        },
        onDismiss = { appearance = false })
    if (shortcuts) ShortcutsSheet(appsSubtitle, sitesSubtitle,
        onApps = { shortcuts = false; onOpenVpnApps() },
        onSites = { shortcuts = false; routing = true },
        onDismiss = { shortcuts = false })
    if (connection) ConnectionSheet(profile, access, catalog, status, liveSpeed, latency, onSelectNode, onRefresh,
        onRemove = { remove = true },
        onPaste = { connection = false; onPaste() }, onScan = { connection = false; onScan() }, onFile = { connection = false; onFile() },
        onDismiss = { connection = false })
    if (routing) RoutingSheet(status.running, russiaExit, onExceptions = { exceptions = true }, onDismiss = { routing = false })
    if (statistics) StatsSheet(status, profile, selectedNode, metrics, traffic, liveSpeed) { statistics = false }
    if (about) AboutDialog { about = false }
    if (vpnAppsOpen) VpnAppsDialog(vpnApps, selectedVpnApps, status.running, onSelectVpnApp, onDismissVpnApps)
    if (exceptions) ExceptionsDialog(overrides, overridesDamaged, status.running, savingOverrides,
        onAddException, onRemoveException, onDismiss = { exceptions = false })
    if (remove) AlertDialog(onDismissRequest = { remove = false },
        title = { Text(stringResource(if (access == null) R.string.remove_profile else R.string.remove_access)) },
        text = { Text(stringResource(if (access == null) R.string.remove_confirm else R.string.remove_access_confirm)) },
        confirmButton = { TextButton(onClick = { onRemove(); remove = false }) { Text(stringResource(R.string.remove)) } },
        dismissButton = { TextButton(onClick = { remove = false }) { Text(stringResource(R.string.cancel)) } })
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun ConnectionSheet(
    profile: ConnectionProfile?, access: DeviceAccess?, catalog: AccessState, status: TunnelStatus,
    liveSpeed: Pair<Double, Double>?, latency: String,
    onSelectNode: (String) -> Unit, onRefresh: () -> Unit, onRemove: () -> Unit,
    onPaste: () -> Unit, onScan: () -> Unit, onFile: () -> Unit, onDismiss: () -> Unit,
) {
    val running = status.running
    var exporting by remember(profile) { mutableStateOf(false) }
    ModalBottomSheet(onDismissRequest = onDismiss, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true),
        // Keep the top inset outside the moving sheet so nested scrolling cannot resize it mid-drag.
        modifier = Modifier.windowInsetsPadding(WindowInsets.safeDrawing.only(WindowInsetsSides.Top)),
        containerColor = Background) {
        Column(Modifier.widthIn(max = 520.dp).fillMaxWidth().align(Alignment.CenterHorizontally).verticalScroll(rememberScrollState())
            .padding(start = 20.dp, end = 20.dp, bottom = 28.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            if (access != null) {
                val info = catalog.catalog
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(stringResource(R.string.choose_server), Modifier.weight(1f), style = MaterialTheme.typography.titleLarge)
                    IconButton(onClick = onRefresh, enabled = !catalog.loading) {
                        if (catalog.loading) {
                            val refreshing = stringResource(R.string.catalog_refreshing)
                            CircularProgressIndicator(Modifier.size(20.dp).semantics { stateDescription = refreshing }, strokeWidth = 2.dp)
                        } else Icon(painterResource(R.drawable.ic_autorenew), stringResource(R.string.refresh_catalog), tint = Cyan)
                    }
                }
                Column(Modifier.selectableGroup(), verticalArrangement = Arrangement.spacedBy(10.dp)) {
                    ServerOption(null, selected = access.node.isEmpty(), active = false, onSelect = { onSelectNode("") })
                    if (info?.nodes.isNullOrEmpty()) Text(stringResource(R.string.no_nodes), color = Muted,
                        style = MaterialTheme.typography.bodyMedium)
                    info?.nodes?.forEach { node ->
                        val active = status.phase == TunnelPhase.CONNECTED && status.node?.id == node.id
                        ServerOption(node, selected = access.node == node.id, active = active,
                            liveSpeed = if (active) liveSpeed else null, latency = if (active) latency else null,
                            onSelect = { onSelectNode(node.id) })
                    }
                }
                if (running) Text(stringResource(R.string.vpn_changes_reconnect), color = Cyan, style = MaterialTheme.typography.bodySmall)
                HorizontalDivider(Modifier.padding(vertical = 4.dp), color = MaterialTheme.colorScheme.outline)
                SectionLabel((info?.label ?: stringResource(R.string.node_catalog)).uppercase())
                info?.expiresAt?.takeIf { it > 0 }?.let {
                    Text(stringResource(R.string.access_valid_until, java.text.DateFormat.getDateTimeInstance().format(java.util.Date(it * 1000))),
                        color = Muted, style = MaterialTheme.typography.bodySmall)
                }
                TextButton(onClick = onRemove, enabled = !running && !catalog.loading,
                    colors = ButtonDefaults.textButtonColors(contentColor = Muted)) {
                    Text(stringResource(R.string.remove_access))
                }
            } else {
                Text(stringResource(R.string.connection_title), style = MaterialTheme.typography.titleLarge)
                if (profile != null) {
                    SectionLabel(stringResource(R.string.profile), Modifier.padding(top = 10.dp))
                    OptionRow(Modifier, selected = true) {
                        Column(Modifier.weight(1f)) {
                            Text(profile.name, style = MaterialTheme.typography.bodyLarge, maxLines = 2, overflow = TextOverflow.Ellipsis)
                            Text(profile.server, color = Muted, style = MaterialTheme.typography.bodySmall, maxLines = 1, overflow = TextOverflow.Ellipsis)
                        }
                        IconButton(onClick = { exporting = true }) {
                            Icon(Icons.Default.Share, stringResource(R.string.export_profile), tint = Muted)
                        }
                        IconButton(onClick = onRemove, enabled = !running) {
                            Icon(Icons.Default.Delete, stringResource(R.string.remove_profile), tint = Muted)
                        }
                    }
                }
                SectionLabel(stringResource(if (profile == null) R.string.add_profile else R.string.replace_profile).uppercase(),
                    Modifier.padding(top = 10.dp))
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    SourceButton(R.drawable.ic_paste, R.string.source_paste, !running, onPaste)
                    SourceButton(R.drawable.ic_qr, R.string.source_qr, !running, onScan)
                    SourceButton(R.drawable.ic_file, R.string.source_file, !running, onFile)
                }
                if (running) Text(stringResource(R.string.edit_disconnected), color = Cyan.copy(alpha = .7f),
                    style = MaterialTheme.typography.bodySmall)
            }
        }
    }
    if (exporting && profile != null && access == null) ExportProfileDialog(profile) { exporting = false }
}

@Composable
private fun ServerOption(
    node: CatalogNode?, selected: Boolean, active: Boolean,
    liveSpeed: Pair<Double, Double>? = null, latency: String? = null, onSelect: () -> Unit,
) {
    val ready = node == null || node.ready
    Surface(shape = RoundedCornerShape(18.dp), color = if (selected) Color(0xff142734) else Panel,
        border = if (selected) BorderStroke(1.dp, Cyan.copy(alpha = .6f)) else null) {
        Column(Modifier.fillMaxWidth().selectable(selected, enabled = ready, role = Role.RadioButton, onClick = onSelect)
            .padding(horizontal = 14.dp, vertical = 12.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                ServerIcon(node)
                Column(Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                    Text(node?.name ?: stringResource(R.string.node_automatic), style = MaterialTheme.typography.titleMedium,
                        color = if (ready) MaterialTheme.colorScheme.onSurface else Muted)
                    if (node == null) {
                        Text(stringResource(R.string.node_automatic_order), color = Muted, style = MaterialTheme.typography.bodySmall)
                    } else {
                        ServerDetails(node, active)
                        if (node.russiaExit) Text(stringResource(R.string.server_russia_exit), color = Muted, style = MaterialTheme.typography.bodySmall)
                    }
                }
                if (selected) Icon(Icons.Default.Check, null, tint = MaterialTheme.colorScheme.onPrimary,
                    modifier = Modifier.background(Cyan, CircleShape).padding(3.dp).size(16.dp))
            }
            if (active) {
                HorizontalDivider(color = MaterialTheme.colorScheme.outline)
                ConnectionSpeeds(liveSpeed, latency)
            }
        }
    }
}

@Composable
private fun DashboardServer(node: CatalogNode?, server: String, automatic: Boolean, connected: Boolean, onClick: () -> Unit) {
    val autoChoice = automatic && (!connected || node == null)
    Surface(onClick = onClick, shape = RoundedCornerShape(18.dp), color = DashboardPanel, border = DashboardBorder) {
        Row(Modifier.fillMaxWidth().heightIn(min = 56.dp).padding(horizontal = 14.dp, vertical = 6.dp),
            horizontalArrangement = Arrangement.spacedBy(10.dp), verticalAlignment = Alignment.CenterVertically) {
            ServerIcon(if (autoChoice) null else node)
            FlowRow(Modifier.weight(1f), horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                Text(if (autoChoice) stringResource(R.string.home_auto_server) else server, Modifier.align(Alignment.CenterVertically),
                    maxLines = 2, overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.titleMedium)
                if (!autoChoice) {
                    Text(stringResource(if (automatic) R.string.node_automatic else R.string.home_manual), color = Cyan,
                        style = MaterialTheme.typography.labelMedium,
                        modifier = Modifier.background(Cyan.copy(alpha = .12f), CircleShape).padding(horizontal = 8.dp, vertical = 3.dp))
                }
            }
            Icon(Icons.AutoMirrored.Filled.KeyboardArrowRight, null, tint = Muted)
        }
    }
}

@Composable
private fun ServerIcon(node: CatalogNode?) {
    val flag = remember(node?.id) {
        val code = node?.id?.substringBefore('-', "")?.uppercase(Locale.ROOT)
        if (code != null && code in Locale.getISOCountries()) {
            buildString { code.forEach { appendCodePoint(0x1F1E6 + (it - 'A')) } }
        } else null
    }
    Box(Modifier.size(40.dp).background(Cyan.copy(alpha = .09f), CircleShape), contentAlignment = Alignment.Center) {
        if (flag != null) Text(flag, fontSize = 22.sp, maxLines = 1)
        else Icon(painterResource(if (node == null) R.drawable.ic_route else R.drawable.ic_server), null, tint = Cyan)
    }
}

@Composable
private fun ServerDetails(node: CatalogNode, active: Boolean) {
    FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
        if (node.location.isNotBlank() && !node.location.equals(node.name, ignoreCase = true)) {
            Text(node.location, color = Muted, style = MaterialTheme.typography.bodySmall,
                modifier = Modifier.align(Alignment.CenterVertically))
        }
        if (node.portMbps > 0) {
            val port = formatPortSpeed(node.portMbps, LocalConfiguration.current.locales[0],
                stringArrayResource(R.array.stats_speed_units))
            Text(stringResource(R.string.server_port_speed, port), color = Cyan,
                style = MaterialTheme.typography.labelSmall,
                modifier = Modifier.background(Cyan.copy(alpha = .09f), RoundedCornerShape(6.dp))
                    .padding(horizontal = 6.dp, vertical = 2.dp))
        }
    }
    if (!node.ready) Text(stringResource(R.string.server_activating), color = Amber, style = MaterialTheme.typography.bodySmall)
    if (active) Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(6.dp)) {
        val green = Color(0xff60dfba)
        Box(Modifier.size(7.dp).background(green, CircleShape))
        Text(stringResource(R.string.server_connected), color = green, style = MaterialTheme.typography.labelMedium)
    }
}

@Composable
private fun ExportProfileDialog(profile: ConnectionProfile, onDismiss: () -> Unit) {
    val context = LocalContext.current
    val exportLabel = stringResource(R.string.export_profile)
    val link = remember(profile) { profile.exportLink() }
    val qr = remember(link) { profileQrCode(link)?.let { BarcodeEncoder().createBitmap(it).asImageBitmap() } }
    AlertDialog(onDismissRequest = onDismiss,
        title = { Text(stringResource(R.string.export_profile_title)) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState()), verticalArrangement = Arrangement.spacedBy(16.dp)) {
                Text(stringResource(R.string.export_profile_warning), color = Muted)
                if (qr != null) {
                    Image(qr, contentDescription = null, filterQuality = FilterQuality.None,
                        modifier = Modifier.fillMaxWidth().aspectRatio(1f))
                } else Text(stringResource(R.string.export_profile_too_large), color = Muted)
                Button(onClick = {
                    val clip = ClipData.newPlainText(exportLabel, link)
                    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
                        clip.description.extras = PersistableBundle().apply { putBoolean(ClipDescription.EXTRA_IS_SENSITIVE, true) }
                    }
                    context.getSystemService(ClipboardManager::class.java).setPrimaryClip(clip)
                    if (Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU) {
                        Toast.makeText(context, R.string.copied, Toast.LENGTH_SHORT).show()
                    }
                }, modifier = Modifier.fillMaxWidth()) { Text(stringResource(R.string.copy_link)) }
                OutlinedButton(onClick = {
                    context.startActivity(Intent.createChooser(Intent(Intent.ACTION_SEND).apply {
                        type = "text/plain"
                        putExtra(Intent.EXTRA_TEXT, link)
                    }, null))
                }, modifier = Modifier.fillMaxWidth()) { Text(stringResource(R.string.share)) }
            }
        },
        confirmButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.close)) } })
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun ShortcutsSheet(apps: String, sites: String, onApps: () -> Unit, onSites: () -> Unit, onDismiss: () -> Unit) {
    ModalBottomSheet(onDismissRequest = onDismiss, containerColor = Background) {
        Column(Modifier.fillMaxWidth().verticalScroll(rememberScrollState()).padding(20.dp),
            verticalArrangement = Arrangement.spacedBy(10.dp)) {
            Text(stringResource(R.string.home_apps_sites), style = MaterialTheme.typography.titleLarge)
            SummaryRow(R.drawable.ic_apps, stringResource(R.string.vpn_apps_title), apps, onApps)
            SummaryRow(R.drawable.ic_route, stringResource(R.string.home_sites), sites, onSites)
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun RoutingSheet(running: Boolean, russiaExit: Boolean, onExceptions: () -> Unit, onDismiss: () -> Unit) {
    ModalBottomSheet(onDismissRequest = onDismiss, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true),
        containerColor = Background) {
        Column(Modifier.widthIn(max = 520.dp).fillMaxWidth().align(Alignment.CenterHorizontally).verticalScroll(rememberScrollState())
            .padding(start = 20.dp, end = 20.dp, bottom = 28.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            Text(stringResource(R.string.routing_title), style = MaterialTheme.typography.titleLarge)
            Spacer(Modifier.height(2.dp))
            Text(stringResource(if (russiaExit) R.string.server_russia_exit else R.string.route_ru_hint),
                color = Muted, style = MaterialTheme.typography.bodySmall, modifier = Modifier.padding(horizontal = 4.dp))
            SummaryRow(R.drawable.ic_route, stringResource(R.string.routing_exceptions), null, onClick = onExceptions)
            if (running) Text(stringResource(R.string.edit_disconnected), color = Cyan.copy(alpha = .7f), style = MaterialTheme.typography.bodySmall)
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun StatsSheet(
    status: TunnelStatus, savedProfile: ConnectionProfile?, selectedNode: CatalogNode?,
    metrics: MetricsSnapshot?, traffic: TrafficTotals, liveSpeed: Pair<Double, Double>?, onDismiss: () -> Unit,
) {
    val locale = LocalConfiguration.current.locales[0]
    val byteUnits = stringArrayResource(R.array.stats_byte_units)
    val speedUnits = stringArrayResource(R.array.stats_speed_units)
    val lifecycleOwner = LocalLifecycleOwner.current
    val connected = status.phase == TunnelPhase.CONNECTED
    val latestMetrics by rememberUpdatedState(metrics)
    var liveSample by remember { mutableStateOf<Pair<MetricsSnapshot, Pair<Long, Long>>?>(null) }
    var nowMillis by remember { mutableLongStateOf(System.currentTimeMillis()) }
    LaunchedEffect(lifecycleOwner, connected) {
        lifecycleOwner.lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) {
            WayveilVpnService.requestMetricsRefresh()
            try {
                while (isActive) {
                    nowMillis = System.currentTimeMillis()
                    val counters = if (connected) WayveilVpnService.liveCounters() else null
                    val snapshot = latestMetrics
                    liveSample = if (snapshot != null && counters != null) snapshot to counters else null
                    delay(1_000)
                }
            } finally { liveSample = null }
        }
    }
    val node = status.node ?: selectedNode
    val profile = status.profile ?: node?.profile ?: savedProfile
    val connectedMetrics = metrics.takeIf { connected }
    // A newer health snapshot already includes traffic from an older live read.
    val counters = liveSample?.takeIf { connected && it.first === metrics }?.second
    val displayedMetrics = if (metrics != null && counters != null) metrics.withLiveCounters(counters, nowMillis) else metrics
    val totals = (displayedMetrics?.totals ?: traffic).inMonth(nowMillis)
    val unavailable = stringResource(R.string.stats_unavailable)
    fun bytes(value: Long) = formatTrafficBytes(value, locale, byteUnits)
    val latencyPattern = stringResource(R.string.stats_latency_value)
    val trafficPattern = stringResource(R.string.stats_traffic_value)
    fun latency(value: Long?) = value?.let {
        String.format(locale, latencyPattern, NumberFormat.getIntegerInstance(locale).format(it))
    } ?: unavailable
    fun trafficValue(rx: Long, tx: Long) = String.format(locale, trafficPattern, bytes(rx), bytes(tx))
    ModalBottomSheet(onDismissRequest = onDismiss, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true),
        containerColor = Background) {
        Column(Modifier.widthIn(max = 520.dp).fillMaxWidth().align(Alignment.CenterHorizontally).verticalScroll(rememberScrollState())
            .padding(start = 20.dp, end = 20.dp, bottom = 28.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                Icon(painterResource(R.drawable.ic_stats), null, tint = Cyan)
                Text(stringResource(R.string.statistics), style = MaterialTheme.typography.titleLarge)
            }
            StatsSection(stringResource(R.string.stats_server)) {
                StatsRow(stringResource(R.string.stats_server), node?.name ?: profile?.name ?: unavailable)
                if (!node?.location.isNullOrEmpty()) StatsRow(stringResource(R.string.stats_location), checkNotNull(node).location)
                StatsRow(stringResource(R.string.stats_address), profile?.let { "${it.server}:${it.port}" } ?: unavailable)
                StatsRow(stringResource(R.string.stats_protocol), protocolLabel(status.endpointKind)?.let { stringResource(it) } ?: unavailable)
                if (node != null && node.portMbps > 0) {
                    StatsRow(stringResource(R.string.stats_port_speed), formatPortSpeed(node.portMbps, locale, speedUnits))
                }
            }
            if (node != null && node.portMbps > 0) Text(stringResource(R.string.stats_port_hint),
                color = Muted, style = MaterialTheme.typography.bodySmall, modifier = Modifier.padding(horizontal = 4.dp))
            StatsSection(stringResource(R.string.stats_latency)) {
                StatsRow(stringResource(R.string.stats_now), latency(connectedMetrics?.latencyMillis))
                StatsRow(stringResource(R.string.stats_median), latency(connectedMetrics?.medianLatencyMillis))
            }
            StatsSection(stringResource(R.string.stats_speed)) {
                StatsRow(stringResource(R.string.stats_now), liveSpeed?.takeIf { connected }?.let {
                    stringResource(R.string.stats_traffic_value, formatBitrate(it.first, locale, speedUnits), formatBitrate(it.second, locale, speedUnits))
                } ?: unavailable)
                StatsRow(stringResource(R.string.stats_median_download), metrics?.downloadMedianBps?.takeIf { it > 0 }?.let {
                    formatDownloadMbps(it, locale, speedUnits[1])
                } ?: unavailable)
                StatsRow(stringResource(R.string.stats_peak), metrics?.downloadPeakBps?.takeIf { it > 0 }?.let {
                    formatDownloadMbps(it, locale, speedUnits[1])
                } ?: unavailable)
            }
            Text(stringResource(R.string.stats_speed_hint), color = Muted, style = MaterialTheme.typography.bodySmall,
                modifier = Modifier.padding(horizontal = 4.dp))
            StatsSection(stringResource(R.string.stats_traffic)) {
                StatsRow(stringResource(R.string.stats_session), trafficValue(displayedMetrics?.sessionRxBytes ?: 0, displayedMetrics?.sessionTxBytes ?: 0))
                StatsRow(stringResource(R.string.stats_month), trafficValue(totals.monthRxBytes, totals.monthTxBytes))
                StatsRow(stringResource(R.string.stats_total), trafficValue(totals.rxBytes, totals.txBytes),
                    detail = totals.since.takeIf { it > 0 }?.let {
                        val pattern = android.text.format.DateFormat.getBestDateTimePattern(locale, "yMd")
                        stringResource(R.string.stats_since, SimpleDateFormat(pattern, locale).format(Date(it)))
                    })
            }
        }
    }
}

@Composable
private fun StatsSection(title: String, content: @Composable ColumnScope.() -> Unit) {
    val locale = LocalConfiguration.current.locales[0]
    SectionLabel(title.uppercase(locale), Modifier.padding(top = 10.dp))
    Surface(shape = RoundedCornerShape(18.dp), color = Panel, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(horizontal = 18.dp, vertical = 14.dp), verticalArrangement = Arrangement.spacedBy(14.dp), content = content)
    }
}

@Composable
private fun StatsRow(label: String, value: String, detail: String? = null) {
    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(12.dp)) {
        // Labels are short words; values such as host names get the rest of the row.
        Text(label, style = MaterialTheme.typography.bodyLarge, maxLines = 1)
        Column(Modifier.weight(1f), horizontalAlignment = Alignment.End) {
            Text(value, style = MaterialTheme.typography.bodyMedium, textAlign = TextAlign.End)
            if (detail != null) Text(detail, color = Muted, style = MaterialTheme.typography.bodySmall, textAlign = TextAlign.End)
        }
    }
}

// Keep one minute of foreground samples. A gap or a counter reset starts a new line.
@Composable
private fun rememberSpeedSamples(connected: Boolean, startedAt: Long?): List<SpeedSample> {
    val lifecycleOwner = LocalLifecycleOwner.current
    var samples by remember(connected, startedAt) { mutableStateOf(emptyList<SpeedSample>()) }
    LaunchedEffect(lifecycleOwner, connected, startedAt) {
        if (!connected) return@LaunchedEffect
        lifecycleOwner.lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) {
            var previous = WayveilVpnService.liveCounters()
            var previousAt = SystemClock.elapsedRealtime()
            try {
                while (isActive) {
                    delay(1_000)
                    val counters = WayveilVpnService.liveCounters()
                    val measuredAt = SystemClock.elapsedRealtime()
                    val elapsed = measuredAt - previousAt
                    val before = previous
                    samples = if (counters != null && before != null && elapsed > 0 &&
                        counters.first >= before.first && counters.second >= before.second) {
                        val rates = (counters.first - before.first) * 1000.0 / elapsed to (counters.second - before.second) * 1000.0 / elapsed
                        samples.dropWhile { measuredAt - it.at > 60_000 } + SpeedSample(measuredAt, rates)
                    } else emptyList()
                    previous = counters
                    previousAt = measuredAt
                }
            } finally { samples = emptyList() }
        }
    }
    return samples
}

@Composable
private fun WhitelistCard(status: TunnelStatus, locale: Locale, byteUnits: Array<String>) {
    val quota = status.whitelistQuota
    val reset = quota?.let { formatQuotaReset(it.periodEnd, locale) }
    val failed = status.whitelistError != null
    val title = stringResource(when {
        status.whitelistError == WhitelistError.QUOTA_EXHAUSTED -> R.string.whitelist_exhausted_title
        status.fallback -> R.string.fallback_title
        else -> R.string.whitelist_title
    })
    val subtitle = when (status.whitelistError) {
        WhitelistError.QUOTA_EXHAUSTED -> reset?.let { stringResource(R.string.whitelist_exhausted_hint, it) }
        WhitelistError.BYPASS_UNAVAILABLE -> stringResource(R.string.whitelist_unavailable_hint)
        null -> if (quota != null && quota.quotaBytes > 0 && reset != null) stringResource(R.string.whitelist_quota_left,
            formatTrafficBytes((quota.quotaBytes - quota.usedBytes).coerceAtLeast(0), locale, byteUnits),
            formatTrafficBytes(quota.quotaBytes, locale, byteUnits), reset) else null
    }
    val used = if (!failed && quota != null && quota.quotaBytes > 0) (quota.usedBytes.toFloat() / quota.quotaBytes).coerceIn(0f, 1f) else null
    val accent = if (failed) MaterialTheme.colorScheme.error else Cyan
    Surface(shape = RoundedCornerShape(20.dp), color = Panel, modifier = Modifier.fillMaxWidth(),
        border = if (failed) BorderStroke(1.dp, accent.copy(alpha = .45f)) else null) {
        Column(Modifier.padding(start = 18.dp, end = 18.dp, top = 14.dp, bottom = 14.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Icon(painterResource(R.drawable.ic_whitelist), null, tint = accent, modifier = Modifier.size(22.dp))
                Spacer(Modifier.width(14.dp))
                Column(Modifier.weight(1f)) {
                    Text(title, style = MaterialTheme.typography.bodyLarge)
                    if (subtitle != null) Text(subtitle, color = Muted, style = MaterialTheme.typography.bodySmall)
                }
            }
            if (used != null) {
                Spacer(Modifier.height(12.dp))
                // Amber from 80 %, the same threshold as the admin's quota bar.
                LinearProgressIndicator(progress = { used }, color = if (used >= .8f) Amber else Cyan,
                    trackColor = Color.White.copy(alpha = .08f), gapSize = 0.dp, drawStopIndicator = {},
                    modifier = Modifier.fillMaxWidth().height(4.dp).clip(RoundedCornerShape(2.dp)))
            }
        }
    }
}

@Composable
private fun AppUpdateCard(state: AppUpdateState, vpnRunning: Boolean, onAction: () -> Unit) {
    val title = when (state) {
        AppUpdateState.None -> return
        AppUpdateState.Available, AppUpdateState.StoreOnly -> R.string.update_available
        AppUpdateState.Pending -> R.string.update_pending
        is AppUpdateState.Downloading -> R.string.update_downloading
        AppUpdateState.Downloaded -> R.string.update_ready
        AppUpdateState.Installing -> R.string.update_installing
        AppUpdateState.Failed -> R.string.update_failed
    }
    val action = when (state) {
        AppUpdateState.Available -> R.string.update_download
        AppUpdateState.StoreOnly, AppUpdateState.Failed -> R.string.update_open_store
        AppUpdateState.Downloaded -> R.string.update_install
        else -> null
    }
    val progress = (state as? AppUpdateState.Downloading)?.progress
    val accent = if (state == AppUpdateState.Failed) Amber else Cyan
    Surface(shape = RoundedCornerShape(20.dp), color = accent.copy(alpha = .10f),
        border = BorderStroke(1.dp, accent.copy(alpha = .45f)), modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(12.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                when (state) {
                    AppUpdateState.Downloaded -> Icon(Icons.Default.Check, null, tint = accent)
                    AppUpdateState.Failed -> Icon(Icons.Default.Info, null, tint = accent)
                    else -> Icon(painterResource(R.drawable.ic_update), null, tint = accent)
                }
                Text(stringResource(title), color = Color.White, style = MaterialTheme.typography.titleMedium,
                    fontWeight = FontWeight.SemiBold, modifier = Modifier.weight(1f).semantics { liveRegion = LiveRegionMode.Polite })
                if (progress != null) Text(stringResource(R.string.update_downloading_progress, (progress * 100).toInt()),
                    color = Cyan, style = MaterialTheme.typography.titleMedium)
            }
            if (state == AppUpdateState.Downloaded) {
                Text(stringResource(if (vpnRunning) R.string.update_ready_hint_vpn else R.string.update_ready_hint),
                    color = MaterialTheme.colorScheme.onSurface, style = MaterialTheme.typography.bodyMedium)
            }
            if (action != null) {
                Button(onClick = onAction, modifier = Modifier.fillMaxWidth().heightIn(min = 48.dp)) {
                    Text(stringResource(action), textAlign = TextAlign.Center)
                }
            } else {
                val bar = Modifier.fillMaxWidth().height(6.dp)
                val track = Cyan.copy(alpha = .18f)
                if (progress == null) LinearProgressIndicator(modifier = bar, trackColor = track)
                else LinearProgressIndicator(progress = { progress }, modifier = bar, trackColor = track,
                    gapSize = 0.dp, drawStopIndicator = {})
                if (state != AppUpdateState.Installing) {
                    Text(stringResource(R.string.update_downloading_hint),
                        color = MaterialTheme.colorScheme.onSurface, style = MaterialTheme.typography.bodyMedium)
                }
            }
        }
    }
}

@Composable
private fun SummaryRow(icon: Int, title: String, subtitle: String?, onClick: () -> Unit) {
    Surface(onClick = onClick, shape = RoundedCornerShape(20.dp), color = Panel, modifier = Modifier.fillMaxWidth()) {
        Row(Modifier.padding(start = 18.dp, end = 12.dp, top = 14.dp, bottom = 14.dp), verticalAlignment = Alignment.CenterVertically) {
            Icon(painterResource(icon), null, tint = Cyan, modifier = Modifier.size(22.dp))
            Spacer(Modifier.width(14.dp))
            Column(Modifier.weight(1f)) {
                Text(title, style = MaterialTheme.typography.bodyLarge, maxLines = 1, overflow = TextOverflow.Ellipsis)
                if (subtitle != null) Text(subtitle, color = Muted, style = MaterialTheme.typography.bodySmall,
                    maxLines = 1, overflow = TextOverflow.Ellipsis)
            }
            Icon(Icons.AutoMirrored.Filled.KeyboardArrowRight, null, tint = Muted)
        }
    }
}

@Composable
private fun OptionRow(modifier: Modifier, selected: Boolean, content: @Composable RowScope.() -> Unit) {
    Surface(shape = RoundedCornerShape(18.dp), color = Panel, modifier = Modifier.fillMaxWidth(),
        border = if (selected) BorderStroke(1.dp, Cyan.copy(alpha = .45f)) else null) {
        Row(modifier.heightIn(min = 56.dp).padding(start = 18.dp, end = 10.dp, top = 8.dp, bottom = 8.dp),
            verticalAlignment = Alignment.CenterVertically, content = content)
    }
}

@Composable
private fun RowScope.SourceButton(icon: Int, label: Int, enabled: Boolean, onClick: () -> Unit) {
    Surface(onClick = onClick, enabled = enabled, shape = RoundedCornerShape(18.dp), color = Panel,
        contentColor = if (enabled) Cyan else Muted.copy(alpha = .5f), modifier = Modifier.weight(1f)) {
        Column(Modifier.padding(vertical = 14.dp, horizontal = 6.dp), horizontalAlignment = Alignment.CenterHorizontally) {
            Icon(painterResource(icon), null, modifier = Modifier.size(22.dp))
            Spacer(Modifier.height(6.dp))
            Text(stringResource(label), style = MaterialTheme.typography.labelLarge, textAlign = TextAlign.Center, maxLines = 1)
        }
    }
}

@Composable
private fun VpnAppsDialog(
    apps: List<VpnApp>?, selected: Set<String>, reconnect: Boolean,
    onSelect: (String, Boolean) -> Unit, onDismiss: () -> Unit,
) {
    var search by rememberSaveable { mutableStateOf("") }
    var selectedOnly by rememberSaveable { mutableStateOf(false) }
    val locale = LocalConfiguration.current.locales[0]
    val listState = rememberLazyListState()
    // Put selected apps first on open, then keep rows under the user's finger while editing.
    val ordered = remember(apps, locale) {
        apps.orEmpty().sortedWith(compareByDescending<VpnApp> { it.packageName in selected }
            .thenBy { it.label.lowercase(locale) }.thenBy { it.packageName })
    }
    val labelCounts = remember(ordered) { ordered.groupingBy { it.label }.eachCount() }
    val query = search.trim()
    val visibleApps = remember(ordered, selected, selectedOnly, query) {
        ordered.filter {
            (!selectedOnly || it.packageName in selected) &&
                (it.label.contains(query, ignoreCase = true) || it.packageName.contains(query, ignoreCase = true))
        }
    }
    Dialog(onDismissRequest = onDismiss,
        properties = DialogProperties(usePlatformDefaultWidth = false, decorFitsSystemWindows = false)) {
        Surface(modifier = Modifier.fillMaxSize(), color = Background) {
            BoxWithConstraints(Modifier.fillMaxSize().safeDrawingPadding().imePadding(), contentAlignment = Alignment.TopCenter) {
                val compact = maxHeight < 300.dp
                val focus = LocalFocusManager.current
                Column(Modifier.widthIn(max = 520.dp).fillMaxWidth().padding(horizontal = 16.dp)) {
                    if (!compact) {
                        Row(Modifier.fillMaxWidth().padding(vertical = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                            Text(stringResource(R.string.vpn_apps_title), style = MaterialTheme.typography.titleLarge,
                                modifier = Modifier.weight(1f))
                            IconButton(onClick = onDismiss) { Icon(Icons.Default.Close, stringResource(R.string.close)) }
                        }
                    }
                    fun updateSearch(value: String) {
                        search = value
                        listState.requestScrollToItem(0)
                    }
                    TextField(search, onValueChange = ::updateSearch,
                        placeholder = { Text(stringResource(R.string.vpn_apps_search), color = Muted) },
                        leadingIcon = { Icon(Icons.Default.Search, null, tint = Muted) },
                        trailingIcon = if (search.isNotEmpty()) {
                            { IconButton(onClick = { updateSearch("") }) {
                                Icon(Icons.Default.Close, stringResource(R.string.vpn_apps_clear_search))
                            } }
                        } else null,
                        shape = RoundedCornerShape(18.dp), singleLine = true, modifier = Modifier.fillMaxWidth(),
                        keyboardOptions = KeyboardOptions(imeAction = ImeAction.Search),
                        keyboardActions = KeyboardActions(onSearch = { focus.clearFocus() }),
                        colors = TextFieldDefaults.colors(focusedContainerColor = Panel, unfocusedContainerColor = Panel,
                            focusedIndicatorColor = Color.Transparent, unfocusedIndicatorColor = Color.Transparent))
                    if (!compact && apps != null) {
                        Row(Modifier.padding(top = 12.dp).fillMaxWidth().background(Panel, RoundedCornerShape(16.dp))
                            .padding(4.dp).selectableGroup()) {
                            VpnAppsTab(stringResource(R.string.vpn_apps_all), apps.size, !selectedOnly) {
                                selectedOnly = false
                                listState.requestScrollToItem(0)
                            }
                            VpnAppsTab(stringResource(R.string.vpn_apps_selected), selected.size, selectedOnly) {
                                selectedOnly = true
                                listState.requestScrollToItem(0)
                            }
                        }
                    }
                    LazyColumn(Modifier.fillMaxWidth().weight(1f), state = listState,
                        contentPadding = PaddingValues(top = 8.dp, bottom = 20.dp),
                        verticalArrangement = Arrangement.spacedBy(6.dp)) {
                        if (apps == null) {
                            item {
                                Box(Modifier.fillMaxWidth().padding(top = 48.dp), contentAlignment = Alignment.Center) {
                                    CircularProgressIndicator(Modifier.size(32.dp), strokeWidth = 3.dp)
                                }
                            }
                            return@LazyColumn
                        }
                        if (visibleApps.isNotEmpty() && (query.isEmpty() || reconnect)) item {
                            val hint = when {
                                selected.isEmpty() -> R.string.vpn_apps_required
                                reconnect && selected.size == 1 -> R.string.vpn_apps_add_reconnect
                                reconnect -> R.string.vpn_changes_reconnect
                                else -> R.string.vpn_apps_hint
                            }
                            Text(stringResource(hint), Modifier.padding(horizontal = 4.dp, vertical = 6.dp),
                                style = MaterialTheme.typography.bodyMedium,
                                color = if (selected.isEmpty() || reconnect) Amber else Muted)
                        }
                        if (visibleApps.isEmpty()) item {
                            Column(Modifier.fillMaxWidth().padding(top = 24.dp), horizontalAlignment = Alignment.CenterHorizontally) {
                                Text(stringResource(if (selectedOnly && selected.isEmpty()) R.string.vpn_apps_required
                                    else R.string.vpn_apps_not_found), style = MaterialTheme.typography.titleMedium,
                                    textAlign = TextAlign.Center)
                                if (selectedOnly || search.isNotEmpty()) TextButton(onClick = {
                                    focus.clearFocus()
                                    selectedOnly = false
                                    updateSearch("")
                                }) { Text(stringResource(R.string.vpn_apps_show_all)) }
                            }
                        }
                        items(visibleApps, key = { it.packageName }) { app ->
                            val checked = app.packageName in selected
                            VpnAppRow(app, checked,
                                showPackage = labelCounts.getValue(app.label) > 1 || !app.label.contains(query, ignoreCase = true),
                                lastConnectedApp = reconnect && checked && selected.size == 1,
                                onToggle = { onSelect(app.packageName, it) })
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun VpnAppRow(
    app: VpnApp, checked: Boolean, showPackage: Boolean, lastConnectedApp: Boolean, onToggle: (Boolean) -> Unit,
) {
    Surface(shape = RoundedCornerShape(16.dp), color = if (checked) Color(0xff142734) else Panel) {
        Row(Modifier.fillMaxWidth().toggleable(checked, role = Role.Checkbox, onValueChange = onToggle)
            .padding(horizontal = 14.dp, vertical = 10.dp), verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(14.dp)) {
            Image(app.icon, contentDescription = null, modifier = Modifier.size(40.dp))
            Column(Modifier.weight(1f)) {
                Text(app.label, style = MaterialTheme.typography.titleMedium, maxLines = 2, overflow = TextOverflow.Ellipsis)
                if (showPackage) Text(app.packageName, style = MaterialTheme.typography.bodySmall, color = Muted,
                    maxLines = 2, overflow = TextOverflow.Ellipsis)
                if (lastConnectedApp) Text(stringResource(R.string.vpn_apps_last),
                    style = MaterialTheme.typography.bodySmall, color = Amber)
            }
            Checkbox(checked, onCheckedChange = null)
        }
    }
}

@Composable
private fun RowScope.VpnAppsTab(label: String, count: Int, active: Boolean, onClick: () -> Unit) {
    val shape = RoundedCornerShape(12.dp)
    val color = if (active) Cyan else Muted
    Row(Modifier.weight(1f).clip(shape).background(if (active) Color(0xff203f51) else Color.Transparent)
        .selectable(active, role = Role.Tab, onClick = onClick).heightIn(min = 48.dp).padding(horizontal = 6.dp),
        horizontalArrangement = Arrangement.spacedBy(8.dp, Alignment.CenterHorizontally),
        verticalAlignment = Alignment.CenterVertically) {
        Text(label, style = MaterialTheme.typography.labelLarge, color = color, modifier = Modifier.weight(1f, fill = false))
        Text(count.toString(), style = MaterialTheme.typography.labelMedium, color = color,
            modifier = Modifier.background(color.copy(alpha = .13f), CircleShape).padding(horizontal = 7.dp, vertical = 2.dp))
    }
}

@Composable
private fun ExceptionsDialog(
    overrides: RoutingOverrides, damaged: Boolean, reconnect: Boolean, saving: Boolean,
    onAdd: suspend (String, Boolean) -> Int?, onRemove: suspend (String, Boolean) -> Int?, onDismiss: () -> Unit,
) {
    val directInput = rememberSaveable { mutableStateOf("") }
    val proxyInput = rememberSaveable { mutableStateOf("") }
    val directError = rememberSaveable { mutableStateOf<Int?>(null) }
    val proxyError = rememberSaveable { mutableStateOf<Int?>(null) }
    val scope = rememberCoroutineScope()
    Dialog(onDismissRequest = { if (!saving) onDismiss() },
        properties = DialogProperties(usePlatformDefaultWidth = false, decorFitsSystemWindows = false)) {
        Surface(modifier = Modifier.fillMaxSize()) {
            Column(Modifier.fillMaxSize().safeDrawingPadding().imePadding(), horizontalAlignment = Alignment.CenterHorizontally) {
                Row(Modifier.widthIn(max = 520.dp).fillMaxWidth().padding(start = 24.dp, end = 12.dp, top = 12.dp, bottom = 12.dp),
                    verticalAlignment = Alignment.CenterVertically) {
                    Text(stringResource(R.string.routing_exceptions), style = MaterialTheme.typography.headlineSmall,
                        modifier = Modifier.weight(1f))
                    IconButton(onClick = onDismiss, enabled = !saving) { Icon(Icons.Default.Close, stringResource(R.string.close)) }
                }
                LazyColumn(Modifier.widthIn(max = 520.dp).fillMaxWidth().weight(1f),
                    contentPadding = PaddingValues(start = 24.dp, end = 24.dp, bottom = 24.dp),
                    verticalArrangement = Arrangement.spacedBy(12.dp)) {
                    item {
                        Column(verticalArrangement = Arrangement.spacedBy(12.dp)) {
                            Text(stringResource(R.string.routing_exceptions_hint), style = MaterialTheme.typography.bodyMedium,
                                color = MaterialTheme.colorScheme.onSurfaceVariant)
                            if (damaged) Text(stringResource(R.string.routing_overrides_damaged),
                                style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.error)
                            if (reconnect) Text(stringResource(R.string.routing_reconnect_hint),
                                style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
                        }
                    }
                    for (direct in listOf(true, false)) {
                        val input = if (direct) directInput else proxyInput
                        val error = if (direct) directError else proxyError
                        val names = if (direct) overrides.direct else overrides.proxy
                        item(key = "$direct:input") {
                            Column(verticalArrangement = Arrangement.spacedBy(12.dp)) {
                                Text(stringResource(if (direct) R.string.routing_exceptions_direct else R.string.routing_exceptions_proxy),
                                    style = MaterialTheme.typography.titleLarge)
                                OutlinedTextField(input.value, onValueChange = { input.value = it; error.value = null },
                                    label = { Text(stringResource(R.string.routing_site_address)) },
                                    keyboardOptions = KeyboardOptions(autoCorrectEnabled = false, keyboardType = KeyboardType.Uri),
                                    singleLine = true, enabled = !saving, isError = error.value != null,
                                    supportingText = error.value?.let { resource -> { Text(stringResource(resource)) } },
                                    modifier = Modifier.fillMaxWidth())
                                Button(onClick = { scope.launch {
                                    error.value = onAdd(input.value, direct)
                                    if (error.value == null) input.value = ""
                                } }, enabled = !saving && input.value.isNotBlank(), modifier = Modifier.fillMaxWidth()) {
                                    Text(stringResource(R.string.routing_add))
                                }
                            }
                        }
                        if (names.isEmpty()) item(key = "$direct:empty") {
                            Text(stringResource(R.string.routing_empty), style = MaterialTheme.typography.bodyMedium,
                                color = MaterialTheme.colorScheme.onSurfaceVariant)
                        }
                        items(names, key = { "$direct:$it" }) { domain ->
                            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                                Text(domain, style = MaterialTheme.typography.bodyLarge, modifier = Modifier.weight(1f))
                                IconButton(onClick = { scope.launch { error.value = onRemove(domain, direct) } }, enabled = !saving) {
                                    Icon(Icons.Default.Delete, stringResource(R.string.routing_remove, domain))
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
private fun PortalButton(phase: TunnelPhase, statusText: String, enabled: Boolean, trafficBps: Double?,
                         style: PortalStyle, onClick: () -> Unit) {
    val running = phase !in setOf(TunnelPhase.DISCONNECTED, TunnelPhase.ERROR)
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
        PortalEffect(phase, diameter, logoBounds, pressed, trafficBps, Backdrop, style, Modifier.matchParentSize())
        // The ring reads as the edge of the button, so a tap anywhere up to its outer edge counts.
        // It answers the press itself, so there is no ripple on top of it.
        Box(Modifier.size(diameter * 1.5f).clip(CircleShape)
            .clickable(interaction, indication = null, enabled = enabled && phase != TunnelPhase.STOPPING,
                role = Role.Button, onClick = onClick)
            .semantics { stateDescription = statusText },
            contentAlignment = Alignment.Center) {
            Column(Modifier.size(diameter), horizontalAlignment = Alignment.CenterHorizontally,
                verticalArrangement = Arrangement.Center) {
                Spacer(Modifier.size(diameter * .38f).onGloballyPositioned { logoCoordinates = it; updateLogoBounds() })
                Spacer(Modifier.height(8.dp))
                Text(stringResource(if (running) R.string.disconnect else R.string.connect),
                    color = Cyan, textAlign = TextAlign.Center,
                    style = if (diameter < 132.dp) MaterialTheme.typography.labelMedium else MaterialTheme.typography.labelLarge,
                    modifier = if (diameter < 132.dp) Modifier.requiredWidth(diameter * 1.12f) else Modifier.padding(horizontal = 12.dp))
            }
        }
    }
}

@Composable
private fun SectionLabel(text: String, modifier: Modifier = Modifier) {
    Text(text, modifier, color = Muted, fontSize = 10.sp, fontWeight = FontWeight.SemiBold, letterSpacing = 1.3.sp)
}

@Composable
fun ImportDialog(text: String, saving: Boolean, error: String?, onText: (String) -> Unit,
    onDismiss: () -> Unit, onConfirm: () -> Unit, onFile: () -> Unit, onScan: () -> Unit) {
    val uriHandler = LocalUriHandler.current
    AlertDialog(onDismissRequest = { if (!saving) onDismiss() },
        title = { Text(stringResource(R.string.import_title)) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState())) {
                Text(stringResource(R.string.import_hint), color = Muted)
                Spacer(Modifier.height(18.dp))
                OutlinedTextField(text, onValueChange = { if (it.length <= ConnectionProfile.MAX_LENGTH) onText(it) },
                    label = { Text(stringResource(R.string.profile_input)) },
                    visualTransformation = PasswordVisualTransformation(),
                    keyboardOptions = KeyboardOptions(autoCorrectEnabled = false, keyboardType = KeyboardType.Password),
                    enabled = !saving, minLines = 2, maxLines = 4, modifier = Modifier.fillMaxWidth())
                Spacer(Modifier.height(10.dp))
                FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    TextButton(onClick = onScan, enabled = !saving) { Text(stringResource(R.string.scan_qr)) }
                    TextButton(onClick = onFile, enabled = !saving) { Text(stringResource(R.string.open_file)) }
                }
                if (Invitation.isLink(text)) {
                    Text(stringResource(R.string.activation_disclosure), style = MaterialTheme.typography.bodySmall)
                    TextButton(onClick = { uriHandler.openUri("https://link.chromvoid.com/privacy") }) {
                        Text(stringResource(R.string.privacy_policy))
                    }
                }
                if (error != null) Text(error, color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall)
            }
        },
        confirmButton = { TextButton(onClick = onConfirm, enabled = text.isNotBlank() && !saving) { Text(stringResource(if (Invitation.isLink(text)) R.string.activate_device else R.string.import_profile)) } },
        dismissButton = { TextButton(onClick = onDismiss, enabled = !saving) { Text(stringResource(R.string.cancel)) } })
}

@Composable
fun ConsentDialog(onDismiss: () -> Unit, onAgree: () -> Unit) {
    val uriHandler = LocalUriHandler.current
    AlertDialog(onDismissRequest = onDismiss,
        title = { Text(stringResource(R.string.consent_title)) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState())) {
                Text(stringResource(R.string.consent_body))
                TextButton(onClick = { uriHandler.openUri("https://link.chromvoid.com/privacy") }) {
                    Text(stringResource(R.string.privacy_policy))
                }
            }
        },
        confirmButton = { TextButton(onClick = onAgree) { Text(stringResource(R.string.agree_connect)) } },
        dismissButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.cancel)) } })
}

@Composable
private fun AboutDialog(onDismiss: () -> Unit) {
    val appName = stringResource(R.string.app_name)
    var licenses by remember { mutableStateOf(false) }
    var reportCode by rememberSaveable { mutableStateOf<String?>(null) }
    val diagnosticsEnabled by Telemetry.enabled.collectAsStateWithLifecycle()
    val reports by Telemetry.reports.collectAsStateWithLifecycle()
    val context = LocalContext.current
    val uriHandler = LocalUriHandler.current
    val coreVersion by produceState("") {
        value = withContext(Dispatchers.IO) { Mobile.version() }
    }
    val licenseText by produceState("", licenses) {
        if (licenses) value = withContext(Dispatchers.IO) {
            context.assets.open("LICENSES.txt").bufferedReader().use { it.readText() }
        }
    }
    AlertDialog(onDismissRequest = onDismiss,
        icon = { Icon(painterResource(R.drawable.ic_portal), null, Modifier.size(40.dp), tint = Cyan) },
        title = { Text(stringResource(if (licenses) R.string.licenses else R.string.about)) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState())) {
                Text(if (licenses) licenseText else stringResource(R.string.about_body, BuildConfig.VERSION_NAME, coreVersion),
                    style = MaterialTheme.typography.bodyMedium)
                if (!licenses) {
                    Row(Modifier.padding(top = 16.dp), verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                        Column(Modifier.weight(1f)) {
                            Text(stringResource(R.string.telemetry_toggle))
                            Text(stringResource(R.string.telemetry_toggle_hint), color = Muted,
                                style = MaterialTheme.typography.bodySmall)
                        }
                        Switch(checked = diagnosticsEnabled, onCheckedChange = Telemetry::setEnabled)
                    }
                    TextButton(onClick = { reportCode = Telemetry.report() }) {
                        Text(stringResource(R.string.telemetry_report))
                    }
                    if (Build.VERSION.SDK_INT >= 33) TextButton(onClick = {
                        context.getSystemService(StatusBarManager::class.java).requestAddTileService(
                            ComponentName(context, WayveilTileService::class.java),
                            appName,
                            android.graphics.drawable.Icon.createWithResource(context, R.drawable.ic_vpn),
                            context.mainExecutor,
                        ) { }
                    }) {
                        Text(stringResource(R.string.tile_add))
                    }
                    TextButton(onClick = { uriHandler.openUri("https://link.chromvoid.com/privacy") }) {
                        Text(stringResource(R.string.privacy_policy))
                    }
                    TextButton(onClick = { uriHandler.openUri("https://link.chromvoid.com/support") }) {
                        Text(stringResource(R.string.support))
                    }
                }
            }
        },
        confirmButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.close)) } },
        dismissButton = { if (!licenses) TextButton(onClick = { licenses = true }) { Text(stringResource(R.string.licenses)) } })
    reportCode?.let { code ->
        val reportLabel = stringResource(R.string.telemetry_report)
        AlertDialog(onDismissRequest = { reportCode = null },
            title = { Text(reportLabel) },
            text = { Text(stringResource(if (reports[code] == true) R.string.telemetry_report_sent else R.string.telemetry_report_pending, code)) },
            confirmButton = {
                TextButton(onClick = {
                    context.getSystemService(ClipboardManager::class.java).setPrimaryClip(ClipData.newPlainText(reportLabel, code))
                    if (Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU) {
                        Toast.makeText(context, R.string.copied, Toast.LENGTH_SHORT).show()
                    }
                }) { Text(stringResource(R.string.telemetry_copy)) }
            },
            dismissButton = { TextButton(onClick = { reportCode = null }) { Text(stringResource(R.string.close)) } })
    }
}

package app.wayveil

import android.content.pm.PackageManager
import android.os.Build
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.selection.selectableGroup
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.KeyboardArrowRight
import androidx.compose.material.icons.filled.Check
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.Path
import androidx.compose.ui.graphics.PathEffect
import androidx.compose.ui.graphics.StrokeJoin
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringArrayResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.core.graphics.drawable.toBitmap
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.repeatOnLifecycle
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.withContext

internal val DashboardPanel = Color(0xff152435)
internal val DashboardBorder = BorderStroke(1.dp, Color(0x20b7cce3))

internal enum class HomeLayout(val title: Int, val hint: Int) {
    MINIMAL(R.string.home_minimal, R.string.home_minimal_hint),
    BALANCED(R.string.home_balanced, R.string.home_balanced_hint),
    DASHBOARD(R.string.home_dashboard, R.string.home_dashboard_hint),
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
internal fun AppearanceSheet(
    layout: HomeLayout, style: PortalStyle, onLayout: (HomeLayout) -> Unit,
    onStyle: (PortalStyle) -> Unit, onDismiss: () -> Unit,
) {
    ModalBottomSheet(onDismissRequest = onDismiss, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true),
        containerColor = MaterialTheme.colorScheme.background) {
        Column(Modifier.widthIn(max = 520.dp).fillMaxWidth().align(Alignment.CenterHorizontally)
            .verticalScroll(rememberScrollState()).padding(start = 20.dp, end = 20.dp, bottom = 24.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp)) {
            Text(stringResource(R.string.appearance), style = MaterialTheme.typography.titleLarge)
            Text(stringResource(R.string.home_layout), color = MaterialTheme.colorScheme.onSurfaceVariant)
            Column(Modifier.selectableGroup(), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                HomeLayout.entries.forEach { option ->
                    val chosen = option == layout
                    Surface(shape = RoundedCornerShape(18.dp),
                        color = if (chosen) MaterialTheme.colorScheme.primary.copy(alpha = .14f) else MaterialTheme.colorScheme.surface) {
                        Row(Modifier.fillMaxWidth().selectable(chosen, role = Role.RadioButton) { onLayout(option) }
                            .padding(12.dp), verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(14.dp)) {
                            LayoutThumbnail(option)
                            Column(Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(3.dp)) {
                                Text(stringResource(option.title), style = MaterialTheme.typography.titleMedium)
                                Text(stringResource(option.hint), style = MaterialTheme.typography.bodySmall,
                                    color = MaterialTheme.colorScheme.onSurfaceVariant)
                            }
                            if (chosen) Icon(Icons.Default.Check, null, tint = MaterialTheme.colorScheme.primary)
                        }
                    }
                }
            }
            if (Build.VERSION.SDK_INT >= 33) {
                Text(stringResource(R.string.portal_animation), color = MaterialTheme.colorScheme.onSurfaceVariant)
                FlowRow(Modifier.selectableGroup(), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    PortalStyle.entries.forEach { option ->
                        FilterChip(selected = option == style, onClick = { onStyle(option) },
                            label = { Text(stringResource(option.label)) })
                    }
                }
            }
            Button(onClick = onDismiss, modifier = Modifier.fillMaxWidth()) { Text(stringResource(R.string.done)) }
        }
    }
}

// Static thumbnails keep the live portal on a single rendering surface.
@Composable
private fun LayoutThumbnail(layout: HomeLayout) {
    val accent = MaterialTheme.colorScheme.primary
    Canvas(Modifier.size(44.dp, 72.dp).clip(RoundedCornerShape(7.dp)).background(Color(0xff0b1725))) {
        val u = size.width / 44f
        fun bar(x: Int, y: Int, w: Int, h: Int = 3) {
            drawRect(accent.copy(alpha = .42f), Offset(x * u, y * u), Size(w * u, h * u))
        }
        fun ring(x: Int, y: Int, r: Int) {
            drawCircle(accent, r * u, Offset(x * u, y * u), style = Stroke(1.8f * u))
        }
        when (layout) {
            HomeLayout.MINIMAL -> {
                ring(22, 26, 15)
                bar(13, 46, 18)
                bar(6, 55, 32)
                bar(6, 62, 32)
            }
            HomeLayout.BALANCED -> {
                bar(12, 6, 20)
                ring(22, 26, 12)
                repeat(3) { bar(6 + it * 12, 45, 8) }
                bar(6, 55, 32)
                bar(6, 62, 32)
            }
            HomeLayout.DASHBOARD -> {
                bar(6, 6, 32)
                bar(6, 18, 12)
                bar(6, 25, 9)
                ring(31, 23, 8)
                listOf(4, 8, 6, 12, 8, 5, 10, 13).forEachIndexed { i, h -> bar(6 + i * 4, 50 - h, 3, h) }
                bar(6, 56, 14, 9)
                bar(24, 56, 14, 9)
            }
        }
    }
}

@Composable
internal fun HomeStatus(
    text: String, phase: TunnelPhase, startedAt: Long?, latency: String?, stacked: Boolean,
    onStatistics: () -> Unit,
) {
    val color = when (phase) {
        TunnelPhase.CONNECTED -> Color(0xff60dfba)
        TunnelPhase.ERROR -> MaterialTheme.colorScheme.error
        TunnelPhase.DISCONNECTED -> MaterialTheme.colorScheme.onSurfaceVariant
        else -> MaterialTheme.colorScheme.primary
    }
    val statistics = stringResource(R.string.statistics)
    Surface(onClick = onStatistics, shape = RoundedCornerShape(16.dp), color = Color.Transparent,
        modifier = Modifier.semantics { onClick(label = statistics, action = null) }) {
        Column(Modifier.heightIn(min = 48.dp).padding(6.dp), verticalArrangement = Arrangement.Center,
            horizontalAlignment = if (latency != null) Alignment.Start else Alignment.CenterHorizontally) {
            FlowRow(horizontalArrangement = Arrangement.spacedBy(10.dp, Alignment.CenterHorizontally),
                maxItemsInEachRow = if (stacked) 1 else 2) {
                Row(verticalAlignment = Alignment.CenterVertically, modifier = Modifier.align(Alignment.CenterVertically)) {
                    Box(Modifier.size(8.dp).background(color, CircleShape))
                    Spacer(Modifier.width(7.dp))
                    Text(text, style = if (latency != null) MaterialTheme.typography.labelLarge else MaterialTheme.typography.titleSmall)
                }
                if (latency == null && phase == TunnelPhase.CONNECTED && startedAt != null) {
                    SessionTime(startedAt, stacked)
                }
            }
            if (latency != null) {
                Spacer(Modifier.height(6.dp))
                if (phase == TunnelPhase.CONNECTED && startedAt != null) {
                    SessionTime(startedAt, large = true, dashboard = true)
                } else {
                    Text("—:—:—", color = MaterialTheme.colorScheme.onSurfaceVariant, style = MaterialTheme.typography.headlineSmall)
                }
                Row(Modifier.padding(top = 6.dp), verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    Icon(painterResource(R.drawable.ic_pulse), stringResource(R.string.stats_latency),
                        modifier = Modifier.size(18.dp), tint = color)
                    Text(latency, color = MaterialTheme.colorScheme.onSurfaceVariant, style = MaterialTheme.typography.bodyMedium)
                }
            }
        }
    }
}

@Composable
private fun SessionTime(startedAt: Long, large: Boolean, dashboard: Boolean = false) {
    val lifecycle = LocalLifecycleOwner.current.lifecycle
    var now by remember(startedAt) { mutableLongStateOf(System.currentTimeMillis()) }
    LaunchedEffect(lifecycle, startedAt) {
        lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) {
            while (isActive) {
                now = System.currentTimeMillis()
                delay(1_000)
            }
        }
    }
    val seconds = (now - startedAt).coerceAtLeast(0) / 1_000
    Text(String.format(LocalConfiguration.current.locales[0], "%02d:%02d:%02d", seconds / 3600, seconds / 60 % 60, seconds % 60),
        style = when {
            dashboard -> MaterialTheme.typography.headlineMedium.copy(fontWeight = FontWeight.SemiBold, letterSpacing = (-1).sp)
            large -> MaterialTheme.typography.headlineSmall
            else -> MaterialTheme.typography.bodyMedium
        },
        color = if (dashboard) MaterialTheme.colorScheme.onSurface else MaterialTheme.colorScheme.onSurfaceVariant)
}

internal data class SpeedSample(val at: Long, val rates: Pair<Double, Double>)

@Composable
internal fun HomeSpeeds(samples: List<SpeedSample>, latency: String, dashboard: Boolean, compact: Boolean, onStatistics: () -> Unit) {
    val statistics = stringResource(R.string.statistics)
    Surface(onClick = onStatistics, shape = RoundedCornerShape(20.dp),
        color = if (dashboard) DashboardPanel else Color.Transparent,
        border = if (dashboard) DashboardBorder else null,
        modifier = Modifier.fillMaxWidth().semantics { onClick(label = statistics, action = null) }) {
        if (!dashboard) {
            Box(Modifier.padding(4.dp)) { ConnectionSpeeds(samples.lastOrNull()?.rates, latency) }
            return@Surface
        }
        val muted = MaterialTheme.colorScheme.onSurfaceVariant
        val down = Color(0xff72dcff)
        val up = Color(0xffad98ff)
        Column(Modifier.padding(horizontal = 16.dp, vertical = if (compact) 10.dp else 14.dp),
            verticalArrangement = Arrangement.spacedBy(if (compact) 6.dp else 10.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(stringResource(R.string.stats_speed), Modifier.weight(1f), style = MaterialTheme.typography.titleMedium)
                Icon(Icons.AutoMirrored.Filled.KeyboardArrowRight, null, tint = muted)
            }
            val rates = samples.lastOrNull()?.rates
            FlowRow(horizontalArrangement = Arrangement.spacedBy(24.dp)) {
                DashboardRate(R.string.home_download, "↓", rates?.first, down)
                DashboardRate(R.string.home_upload, "↑", rates?.second, up)
            }
            Canvas(Modifier.fillMaxWidth().height(if (compact) 56.dp else 88.dp)) {
                val dash = PathEffect.dashPathEffect(floatArrayOf(3.dp.toPx(), 5.dp.toPx()))
                val top = 7.dp.toPx()
                repeat(4) {
                    val y = top + (size.height - top) * it / 3
                    drawLine(muted.copy(alpha = .2f), Offset(0f, y), Offset(size.width, y), 1.dp.toPx(), pathEffect = dash)
                }
                if (samples.size < 2) return@Canvas
                val end = samples.last().at
                val peak = samples.maxOf { maxOf(it.rates.first, it.rates.second) }.coerceAtLeast(1.0)
                fun x(sample: SpeedSample) = size.width * (1f - (end - sample.at) / 60_000f)
                fun y(rate: Double) = size.height - (size.height - top) * (rate / peak).toFloat()
                fun line(rate: (Pair<Double, Double>) -> Double) = Path().apply {
                    samples.forEachIndexed { index, sample ->
                        val value = y(rate(sample.rates))
                        if (index == 0) moveTo(x(sample), value) else lineTo(x(sample), value)
                    }
                }
                val download = line { it.first }
                val upload = line { it.second }
                val area = Path().apply {
                    addPath(download)
                    lineTo(size.width, size.height)
                    lineTo(x(samples.first()), size.height)
                    close()
                }
                drawPath(area, Brush.verticalGradient(listOf(Color(0x6b4ec4ff), Color(0x05468aff))))
                drawPath(download, down, style = Stroke(2.3.dp.toPx(), join = StrokeJoin.Round))
                drawPath(upload, up, style = Stroke(1.8.dp.toPx(), join = StrokeJoin.Round))
            }
            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
                Text(stringResource(R.string.home_last_minute), color = muted, style = MaterialTheme.typography.labelSmall)
                Text(stringResource(R.string.stats_now), color = muted, style = MaterialTheme.typography.labelSmall)
            }
        }
    }
}

@Composable
private fun DashboardRate(label: Int, arrow: String, bytesPerSecond: Double?, color: Color) {
    val locale = LocalConfiguration.current.locales[0]
    val kilo = bytesPerSecond != null && bytesPerSecond > 0 && bytesPerSecond < 1_000_000
    val value = bytesPerSecond?.let { String.format(locale, "%.1f", it / if (kilo) 1_000 else 1_000_000) }
        ?: stringResource(R.string.stats_unavailable)
    val unit = stringResource(if (kilo) R.string.home_speed_kb else R.string.home_speed_unit)
    val description = "${stringResource(label)} $value $unit"
    Row(Modifier.clearAndSetSemantics { contentDescription = description },
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(5.dp)) {
        Text(arrow, color = color, fontSize = 20.sp)
        Text(value, style = MaterialTheme.typography.titleMedium)
        Text(unit, color = MaterialTheme.colorScheme.onSurfaceVariant, style = MaterialTheme.typography.bodySmall)
    }
}

@Composable
internal fun ConnectionSpeeds(speed: Pair<Double, Double>?, latency: String?) {
    val units = stringArrayResource(R.array.stats_speed_units)
    val locale = LocalConfiguration.current.locales[0]
    val unavailable = stringResource(R.string.stats_unavailable)
    FlowRow(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceEvenly,
        verticalArrangement = Arrangement.spacedBy(8.dp)) {
        val down = speed?.let { formatBitrate(it.first, locale, units) } ?: unavailable
        val up = speed?.let { formatBitrate(it.second, locale, units) } ?: unavailable
        SpeedValue(stringResource(R.string.home_download), "↓ $down", MaterialTheme.colorScheme.primary)
        SpeedValue(stringResource(R.string.home_upload), "↑ $up", Color(0xffbdabff))
        if (latency != null) SpeedValue(stringResource(R.string.stats_latency), latency, Color(0xff76dfc0))
    }
}

@Composable
private fun SpeedValue(label: String, value: String, color: Color) {
    Column(Modifier.padding(horizontal = 4.dp), horizontalAlignment = Alignment.CenterHorizontally) {
        Text(value, color = color, style = MaterialTheme.typography.titleSmall)
        Text(label, color = MaterialTheme.colorScheme.onSurfaceVariant, style = MaterialTheme.typography.labelSmall)
    }
}

@Composable
internal fun HomeShortcut(
    icon: Int, title: String, subtitle: String, tile: Boolean, modifier: Modifier = Modifier,
    packages: Set<String> = emptySet(), onClick: () -> Unit,
) {
    Surface(onClick = onClick, shape = RoundedCornerShape(20.dp), modifier = modifier,
        color = if (tile) DashboardPanel else MaterialTheme.colorScheme.surface, border = if (tile) DashboardBorder else null) {
        Row(Modifier.padding(if (tile) 14.dp else 16.dp), verticalAlignment = Alignment.CenterVertically) {
            if (!tile) {
                Icon(painterResource(icon), null, tint = MaterialTheme.colorScheme.primary, modifier = Modifier.size(22.dp))
                Spacer(Modifier.width(14.dp))
            }
            Column(Modifier.weight(1f).then(if (tile) Modifier.fillMaxHeight() else Modifier),
                verticalArrangement = Arrangement.spacedBy(5.dp)) {
                if (tile) Icon(painterResource(icon), null, tint = MaterialTheme.colorScheme.primary, modifier = Modifier.size(22.dp))
                Text(title, style = MaterialTheme.typography.titleSmall)
                if (tile) Spacer(Modifier.weight(1f))
                FlowRow(horizontalArrangement = Arrangement.spacedBy(6.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                    if (packages.isNotEmpty()) AppIcons(packages)
                    Text(subtitle, color = MaterialTheme.colorScheme.onSurfaceVariant, style = MaterialTheme.typography.bodySmall)
                }
            }
            if (!tile) Icon(Icons.AutoMirrored.Filled.KeyboardArrowRight, null, tint = MaterialTheme.colorScheme.onSurfaceVariant)
        }
    }
}

@Composable
private fun AppIcons(packages: Set<String>) {
    val manager = LocalContext.current.packageManager
    val px = with(LocalDensity.current) { 18.dp.roundToPx() }
    val icons by produceState(emptyList<ImageBitmap>(), packages, px) {
        value = withContext(Dispatchers.IO) {
            packages.sorted().take(3).mapNotNull {
                try {
                    manager.getApplicationIcon(it).toBitmap(px, px).asImageBitmap()
                } catch (_: PackageManager.NameNotFoundException) {
                    null
                }
            }
        }
    }
    Row(horizontalArrangement = Arrangement.spacedBy((-2).dp)) {
        icons.forEach { Image(it, null, Modifier.size(18.dp).clip(CircleShape)) }
    }
}

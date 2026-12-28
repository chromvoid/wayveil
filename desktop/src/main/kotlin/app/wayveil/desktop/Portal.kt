package app.wayveil.desktop

import androidx.compose.foundation.Canvas
import androidx.compose.runtime.Composable
import androidx.compose.runtime.compositionLocalOf
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.setValue
import androidx.compose.runtime.snapshotFlow
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Rect
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.drawscope.drawIntoCanvas
import androidx.compose.ui.graphics.skiaCanvas
import androidx.compose.ui.layout.onGloballyPositioned
import androidx.compose.ui.layout.positionInWindow
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.unit.Dp
import kotlin.math.PI
import kotlin.math.abs
import kotlin.math.ceil
import kotlin.math.cos
import kotlin.math.exp
import kotlin.math.floor
import kotlin.math.round
import kotlin.math.sin
import kotlin.math.sqrt
import kotlin.math.tanh
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.isActive
import androidx.compose.runtime.withFrameNanos
import org.jetbrains.skia.FilterTileMode
import org.jetbrains.skia.Image
import org.jetbrains.skia.ImageInfo
import org.jetbrains.skia.Paint
import org.jetbrains.skia.Path
import org.jetbrains.skia.RuntimeEffect
import org.jetbrains.skia.RuntimeShaderBuilder
import org.jetbrains.skia.SamplingMode
import org.jetbrains.skia.Shader
import org.jetbrains.skia.Surface
import org.jetbrains.skiko.GraphicsApi

// The portal's motion, ported from android/app/src/main/java/app/wayveil/PortalEffect.kt. The shader itself is
// android/app/src/main/assets/portal.agsl, which the build copies into the resources unchanged.

private const val CLOSE_SECONDS = .75f
// The C2 glyph is symmetric under a half turn, so any multiple of it is a resting pose.
private const val HALF_TURN = PI.toFloat()

internal fun smoothstep(edge0: Float, edge1: Float, x: Float): Float {
    val t = ((x - edge0) / (edge1 - edge0)).coerceIn(0f, 1f)
    return t * t * (3f - 2f * t)
}

/** Remembers tunnel transitions and integrates the springs that part, turn and lock the two logo crescents. */
internal class PortalMotion(var wasLit: Boolean, var wasConnected: Boolean) {
    var closeAt = -1L
    var impactAt = -1L
    var holdPower = 0f
    var holdBusy = 0f
    var split = 0f
    var splitVelocity = 0f
    var spin = 0f
    var spinVelocity = 0f
    var spinTarget = Float.NaN

    fun step(dt: Float, connecting: Boolean, close: Float, speed: Float) {
        if (dt <= 0f) return
        val splitTarget = when {
            close < .45f -> .7f
            connecting -> 1f
            else -> 0f
        }
        val h = dt / 4f
        repeat(4) {
            // Parting is critically damped; locking overshoots so the crescents visibly clack together.
            val locking = splitTarget < split
            splitVelocity += ((if (locking) 320f else 45f) * (splitTarget - split) - (if (locking) 14f else 13f) * splitVelocity) * h
            split += splitVelocity * h
            if (connecting) {
                spinTarget = Float.NaN
                spinVelocity += (1.8f * speed - spinVelocity) * (1f - exp(-h * 1.5f))
            } else {
                if (spinTarget.isNaN()) spinTarget = (if (spinVelocity > .2f) ceil(spin / HALF_TURN) else round(spin / HALF_TURN)) * HALF_TURN
                // Closing unwinds half a turn slowly; otherwise the spin snaps forward into the lock with the crescents.
                val closing = close < 1f
                spinVelocity += ((if (closing) 40f else 320f) * (spinTarget - spin) - (if (closing) 11.4f else 14f) * spinVelocity) * h
            }
            spin += spinVelocity * h
        }
        // Settled springs snap to rest so the shader can skip the layers they drive.
        if (abs(split - splitTarget) < .0005f && abs(splitVelocity) < .005f) {
            split = splitTarget
            splitVelocity = 0f
        }
        if (!connecting && close >= 1f && abs(spin - spinTarget) < .001f && abs(spinVelocity) < .01f) {
            spinTarget -= floor(spinTarget / (2f * HALF_TURN)) * 2f * HALF_TURN
            spin = spinTarget
            spinVelocity = 0f
        }
    }
}

/** Places the packets of light that run round the ring while it is connected (PortalTraffic on Android). */
internal object PortalTraffic {
    private val seeds = floatArrayOf(.5524f, .8349f, .8579f, .6066f, .4873f, .2637f)

    fun place(time: Float, into: FloatArray) {
        for (i in seeds.indices) {
            val seed = seeds[i]
            val direction = if (i < 3) 1f else -1f
            val head = i * 2.1f + seed * 6f + direction * time * (4f + 2.5f * seed)
            into[i * 4] = cos(head)
            into[i * 4 + 1] = sin(head)
            into[i * 4 + 2] = 1.3f + 1.2f * seed
            into[i * 4 + 3] = 0f
        }
    }
}

/** Places the one light that shades the whole portal (PortalLight on Android). A desktop has no tilt, so it only circles. */
internal object PortalLight {
    fun place(time: Float, tiltX: Float, tiltY: Float, into: FloatArray) {
        val reach = sqrt(tiltX * tiltX + tiltY * tiltY).coerceAtMost(1f)
        val lean = smoothstep(.1f, .8f, reach)
        val angle = time * .65f
        val orbit = .687f * (1f - .5f * smoothstep(.3f, .9f, reach))
        val x = cos(angle) * orbit - tiltX * .9f
        val y = sin(angle) * orbit - tiltY * .9f
        val away = sqrt(x * x + y * y)
        // Eases towards 72 degrees from the viewer, so it never sinks to the ring's plane.
        val polar = 1.25f * tanh(away / 1.25f)
        val spread = if (away > 1e-6f) sin(polar) / away else 0f
        into[0] = x * spread
        into[1] = y * spread
        into[2] = cos(polar)
        into[3] = lean
    }
}

/** The window's vertical backdrop gradient, in window pixels from its top: the portal paints it where its ring fades out. */
class PortalBackdrop(val top: Color, val bottom: Color, val endY: Float) {
    val brush = Brush.verticalGradient(listOf(top, bottom), endY = endY)
}

/** What the portal shows in the current frame: the frame loop writes it and the draw reads it. */
private class PortalFrame(var power: Float, var busy: Float) {
    var time = 0f
    var age = 10f
    var close = 1f
    var impact = 10f
    var split = 0f
    var spin = 0f
    var spinBlur = 0f
    var press = 0f
    var windowTop = 0f
}

/** portal.agsl with its two child shaders, the logo mask and the baked noise. */
internal class PortalShader(source: String, logoPath: String) {
    val effect: RuntimeEffect = RuntimeEffect.makeForShader(source)
    val builder = RuntimeShaderBuilder(effect)
    private val logo = logoMask(logoPath)
    private val noise = portalNoise()
    val paint = Paint()
    private var shader: Shader? = null

    init {
        builder.child("uLogoMask", logo.makeShader(FilterTileMode.CLAMP, FilterTileMode.CLAMP, SamplingMode.LINEAR))
        builder.child("uNoise", noise.makeShader(FilterTileMode.REPEAT, FilterTileMode.REPEAT, SamplingMode.LINEAR))
    }

    /** Builds this frame's shader from the uniforms set on [builder]. */
    fun update() {
        val next = builder.makeShader()
        paint.shader = next
        shader?.close()
        shader = next
    }

    fun close() {
        shader?.close()
        builder.close()
        paint.close()
        logo.close()
        noise.close()
    }

    companion object {
        fun load(): PortalShader {
            val source = resourceText("/portal/portal.agsl")
            return PortalShader(source, VectorDrawable.load("/drawable/ic_portal.xml").paths.single().data)
        }

        /** The C2 glyph in white on 256 x 256 pixels, as PortalEffect on Android draws ic_portal into its mask. */
        private fun logoMask(pathData: String): Image {
            val surface = Surface.makeRasterN32Premul(256, 256)
            Paint().use { paint ->
                paint.color = -1
                paint.isAntiAlias = true
                Path.makeFromSVGString(pathData).use { surface.canvas.drawPath(it, paint) }
            }
            return surface.makeImageSnapshot().also { surface.close() }
        }

        /** The baked noise in alpha (PortalNoise), which the shader reads with .a. */
        private fun portalNoise(): Image {
            val size = PortalNoise.SIZE
            val baked = PortalNoise.bake()
            val pixels = ByteArray(size * size * 4)
            // Colour is zero, so the byte order of N32 only matters for alpha, which is last in BGRA and RGBA alike.
            for (index in baked.indices) pixels[index * 4 + 3] = baked[index]
            return Image.makeRaster(ImageInfo.makeN32Premul(size, size), pixels, size * 4)
        }
    }
}

internal fun resourceText(name: String): String =
    (PortalShader::class.java.getResourceAsStream(name) ?: error("Missing resource $name")).use { it.readBytes().decodeToString() }

private fun PortalShader.setUniforms(width: Float, height: Float, diameter: Float, logoBounds: Rect, backdrop: PortalBackdrop,
                                     frame: PortalFrame, flow: PortalFlow, packets: FloatArray, light: FloatArray, style: PortalStyle) {
    with(builder) {
        uniform("uResolution", width, height)
        uniform("uLogoRect", logoBounds.left, logoBounds.top, logoBounds.width, logoBounds.height)
        uniform("uScale", minOf(width, height) * .43f / diameter)
        uniform("uPageTop", backdrop.top.red, backdrop.top.green, backdrop.top.blue)
        uniform("uPageBottom", backdrop.bottom.red, backdrop.bottom.green, backdrop.bottom.blue)
        uniform("uPage", frame.windowTop, backdrop.endY)
        uniform("uTilt", 0f, 0f)
        uniform("uTime", frame.time)
        uniform("uPower", frame.power)
        uniform("uBusy", frame.busy)
        uniform("uClose", frame.close)
        uniform("uImpact", frame.impact)
        uniform("uSplit", frame.split)
        uniform("uSpin", frame.spin)
        uniform("uSpinBlur", frame.spinBlur)
        uniform("uPress", frame.press)
        uniform("uStyle", style.shaderID)
        val flashAge = (frame.impact - .32f) / .19f
        uniform("uFlash", frame.power * exp(-flashAge * flashAge))
        uniform("uUnfold", frame.power * smoothstep(0f, style.openingSeconds, frame.impact))
        PortalTraffic.place(frame.time, packets)
        uniform("uPackets", packets)
        PortalLight.place(frame.time, 0f, 0f, light)
        uniform("uLight", light)
        uniform("uTraffic", flow.traffic)
        uniform("uDrift", flow.drift)
        uniform("uBreath", flow.breath)
        uniform("uRipples", flow.ripples)
    }
    update()
}

private fun uptimeMillis() = System.nanoTime() / 1_000_000L

/** Whether the portal animates, set by the window from the renderer Skiko settled on (see [portalAnimates]). */
internal val LocalPortalAnimates = compositionLocalOf { true }

/**
 * Without a GPU Skia shades the portal on the CPU at a few frames a second, each costing a quarter of a second of a core
 * (an Ubuntu VM without /dev/dri), so there the portal stands still.
 */
internal fun portalAnimates(api: GraphicsApi): Boolean = api != GraphicsApi.SOFTWARE_FAST && api != GraphicsApi.SOFTWARE_COMPAT

/**
 * Draws the portal into the window and animates it at the display rate while [visible], also at rest, like Android;
 * still where [LocalPortalAnimates] says it cannot.
 * While the window is minimized or hidden it draws nothing.
 */
@Composable
internal fun PortalEffect(phase: PortalPhase, buttonDiameter: Dp, logoBounds: Rect, pressed: Boolean, trafficBps: Double?,
                          backdrop: PortalBackdrop, visible: Boolean, style: PortalStyle, modifier: Modifier = Modifier) {
    val diameter = with(LocalDensity.current) { buttonDiameter.toPx() }
    val shader = remember { PortalShader.load() }
    DisposableEffect(shader) { onDispose { shader.close() } }
    val packets = remember { FloatArray(24) }
    val light = remember { FloatArray(4) }
    val started = remember(phase) { uptimeMillis() }
    val connecting = phase == PortalPhase.CONNECTING || phase == PortalPhase.RECONNECTING
    val lit = phase == PortalPhase.CONNECTED || connecting
    val targetPower = if (phase == PortalPhase.CONNECTED) 1f else 0f
    val targetBusy = if (connecting) 1f else 0f
    val motion = remember { PortalMotion(lit, phase == PortalPhase.CONNECTED) }
    val frame = remember { PortalFrame(targetPower, targetBusy) }
    val flow = remember { PortalFlow() }
    // Only the draw below reads this, so a new frame redraws the portal without recomposing anything.
    var tick by remember { mutableIntStateOf(0) }
    val pressedNow by rememberUpdatedState(pressed)
    val visibleNow by rememberUpdatedState(visible)
    val animates = LocalPortalAnimates.current
    // The frame loop outlives recompositions, so it reads the traffic through this.
    val trafficNow by rememberUpdatedState(trafficBps)

    LaunchedEffect(phase, animates) {
        val transition = uptimeMillis()
        // Transitions are read from phase changes, so a STOPPING phase too short to render still closes the portal.
        if (motion.wasLit && !lit) {
            motion.closeAt = transition
            motion.holdPower = frame.power; motion.holdBusy = frame.busy
            motion.spinTarget = (round(frame.spin / HALF_TURN) - 1f) * HALF_TURN
        }
        if (lit) motion.closeAt = -1L
        if (phase == PortalPhase.CONNECTED && !motion.wasConnected) motion.impactAt = transition
        motion.wasLit = lit
        motion.wasConnected = phase == PortalPhase.CONNECTED
        if (!animates) {
            // Still, like reduced motion on Android and iOS: the phase's final frame, redrawn only when something changes.
            with(frame) {
                time = 0f; age = 10f; power = targetPower; busy = targetBusy
                close = 1f; impact = 10f; split = 0f; spin = 0f; spinBlur = 0f
            }
            flow.settle()
            motion.splitVelocity = 0f; motion.spinVelocity = 0f; motion.spinTarget = Float.NaN
            // The press still shows, as a still frame for as long as the pointer is down.
            snapshotFlow { pressedNow }.collect {
                frame.press = if (it) 1f else 0f
                tick++
            }
        }
        var previous = 0L
        do {
            if (!visibleNow) {
                // Minimized or hidden: draw nothing until the window is back.
                snapshotFlow { visibleNow }.first { it }
                previous = 0L
            }
            val now = withFrameNanos { it }
            // 60 fps, as on Android: on a faster display every other frame is skipped.
            if (previous != 0L && now - previous < 15_000_000L) continue
            val clock = uptimeMillis()
            val targetPress = if (pressedNow) 1f else 0f
            val dt = if (previous == 0L) 0f else ((now - previous) / 1_000_000_000f).coerceAtMost(.05f)
            previous = now
            with(frame) {
                // The ring gives quickly under the pointer and springs back a little slower.
                press += (targetPress - press) * (1f - exp(-dt * if (pressedNow) 30f else 12f))
                if (abs(targetPress - press) < .001f) press = targetPress
                age = (clock - started) / 1000f
                impact = if (motion.impactAt < 0L) 10f else ((clock - motion.impactAt) / 1000f).coerceAtMost(10f)
                close = if (motion.closeAt < 0L) 1f else ((clock - motion.closeAt) / 1000f / CLOSE_SECONDS).coerceAtMost(1f)
                val blend = 1f - exp(-dt * 7f)
                power += (targetPower - power) * blend
                busy += (targetBusy - busy) * blend
                if (!connecting && age >= 1.7f) {
                    power = targetPower; busy = targetBusy
                }
                if (close < 1f) {
                    val fade = 1f - smoothstep(.4f, 1f, close)
                    power = maxOf(power, motion.holdPower * fade)
                    busy = maxOf(busy, motion.holdBusy * fade)
                }
                motion.step(dt, connecting, close, if (phase == PortalPhase.RECONNECTING) .75f else 1f)
                flow.step(dt, phase == PortalPhase.CONNECTED, trafficNow)
                split = motion.split; spin = motion.spin; spinBlur = (motion.spinVelocity * .035f).coerceIn(-.06f, .06f)
                if (phase != PortalPhase.STOPPING || age < 1.7f) {
                    val speed = if (phase == PortalPhase.RECONNECTING) .75f else 1f
                    time += dt * (.28f + busy * .72f) * speed
                }
            }
            tick++
            // Asking for the next frame at once would have a faster display render every vsync; waiting first lets
            // the window skip the frames in between, so the portal costs what it does at 60 Hz.
            delay(9)
        } while (currentCoroutineContext().isActive && (phase != PortalPhase.STOPPING || frame.age < 1.7f || frame.close < 1f))
    }

    val still = remember(style) { StillPortal() }
    DisposableEffect(still) { onDispose { still.close() } }
    Canvas(modifier.onGloballyPositioned {
        val top = it.positionInWindow().y
        if (top != frame.windowTop) { frame.windowTop = top; tick++ }
    }) {
        val drawn = tick
        val bounds = org.jetbrains.skia.Rect.makeWH(size.width, size.height)
        drawIntoCanvas { canvas ->
            if (animates) {
                shader.setUniforms(size.width, size.height, diameter, logoBounds, backdrop, frame, flow, packets, light, style)
                canvas.skiaCanvas.drawRect(bounds, shader.paint)
            } else {
                // Any change elsewhere in the window redraws the portal too, so the still frame is shaded once and kept.
                val image = still.image(drawn, ceil(size.width).toInt(), ceil(size.height).toInt()) { surface ->
                    shader.setUniforms(size.width, size.height, diameter, logoBounds, backdrop, frame, flow, packets, light, style)
                    surface.canvas.drawRect(bounds, shader.paint)
                }
                canvas.skiaCanvas.drawImage(image, 0f, 0f)
            }
        }
    }
}

/** The still portal's last frame, shaded again only when its frame or size changes. */
private class StillPortal {
    private var image: Image? = null
    private var tick = -1

    fun image(tick: Int, width: Int, height: Int, shade: (Surface) -> Unit): Image {
        val cached = image
        if (cached != null && this.tick == tick && cached.width == width && cached.height == height) return cached
        val surface = Surface.makeRasterN32Premul(maxOf(width, 1), maxOf(height, 1))
        shade(surface)
        cached?.close()
        this.tick = tick
        return surface.makeImageSnapshot().also { image = it; surface.close() }
    }

    fun close() { image?.close(); image = null }
}

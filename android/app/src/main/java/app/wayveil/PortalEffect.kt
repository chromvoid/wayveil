package app.wayveil

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.graphics.Bitmap
import android.graphics.BitmapShader
import android.graphics.Canvas
import android.graphics.ComposeShader
import android.graphics.HardwareRenderer
import android.graphics.LinearGradient
import android.graphics.Matrix
import android.graphics.Paint
import android.graphics.PixelFormat
import android.graphics.PorterDuff
import android.graphics.RectF
import android.graphics.RenderNode
import android.view.SurfaceHolder
import android.view.SurfaceView
import androidx.annotation.RequiresApi
import androidx.compose.ui.layout.positionInWindow
import androidx.compose.ui.viewinterop.AndroidView
import android.graphics.RuntimeShader
import android.graphics.Shader
import android.graphics.SweepGradient
import android.hardware.Sensor
import android.hardware.SensorEvent
import android.hardware.SensorEventListener
import android.hardware.SensorManager
import android.os.Build
import android.os.SystemClock
import android.view.Choreographer
import android.view.HapticFeedbackConstants
import android.view.Surface
import androidx.compose.runtime.*
import androidx.compose.ui.Modifier
import androidx.compose.ui.MotionDurationScale
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Rect
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.toArgb
import androidx.compose.ui.layout.boundsInWindow
import androidx.compose.ui.layout.onGloballyPositioned
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.unit.Dp
import androidx.core.content.ContextCompat
import androidx.core.graphics.createBitmap
import androidx.core.graphics.withRotation
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.repeatOnLifecycle
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.isActive
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlin.coroutines.resume
import kotlin.coroutines.coroutineContext
import kotlin.math.PI
import kotlin.math.exp
import kotlin.math.abs
import kotlin.math.ceil
import kotlin.math.cos
import kotlin.math.floor
import kotlin.math.log10
import kotlin.math.round
import kotlin.math.sin
import kotlin.math.sqrt
import kotlin.math.tanh
import kotlin.math.roundToInt
import java.nio.ByteBuffer

private const val CLOSE_SECONDS = .75f
// The C2 glyph is symmetric under a half turn, so any multiple of it is a resting pose.
private const val HALF_TURN = PI.toFloat()

private fun smoothstep(edge0: Float, edge1: Float, x: Float): Float {
    val t = ((x - edge0) / (edge1 - edge0)).coerceIn(0f, 1f)
    return t * t * (3f - 2f * t)
}

/**
 * Bakes the portal's fractal noise once, so portal.agsl reads in one sample what four octaves of value noise used to cost.
 * The texture tiles with a period of [PERIOD] noise cells in both axes, [SIZE] / [PERIOD] texels to a cell. Each octave
 * raises the frequency by √5 and turns by 26.6° through the integer matrix (2 1; -1 2), so every octave tiles as well.
 * Mirrors PortalNoise in PortalMotion.swift on iOS, byte for byte.
 */
internal object PortalNoise {
    const val SIZE = 512
    const val PERIOD = 16

    /** One byte per texel, row by row from the top: 255 × fbm at the texel's centre, so 0..239. */
    fun bake(): ByteArray {
        // A value per lattice corner from an integer hash, so both platforms bake the same bytes.
        val corners = FloatArray(PERIOD * PERIOD) { index ->
            var n = index * 0x9E3779B1.toInt()
            n = n xor (n ushr 15)
            n *= 0x85EBCA77.toInt()
            n = n xor (n ushr 13)
            (n and 0xFF) / 255f
        }
        fun corner(x: Int, y: Int) = corners[(y % PERIOD + PERIOD) % PERIOD * PERIOD + (x % PERIOD + PERIOD) % PERIOD]
        fun noise(x: Float, y: Float): Float {
            val cellX = floor(x)
            val cellY = floor(y)
            var fx = x - cellX
            var fy = y - cellY
            fx = fx * fx * (3f - 2f * fx)
            fy = fy * fy * (3f - 2f * fy)
            val i = cellX.toInt()
            val j = cellY.toInt()
            val top = corner(i, j) + (corner(i + 1, j) - corner(i, j)) * fx
            val bottom = corner(i, j + 1) + (corner(i + 1, j + 1) - corner(i, j + 1)) * fx
            return top + (bottom - top) * fy
        }
        val texelsPerCell = (SIZE / PERIOD).toFloat()
        val bytes = ByteArray(SIZE * SIZE)
        for (row in 0 until SIZE) {
            for (column in 0 until SIZE) {
                var x = (column + .5f) / texelsPerCell
                var y = (row + .5f) / texelsPerCell
                var sum = 0f
                var amplitude = .5f
                repeat(4) {
                    sum += amplitude * noise(x, y)
                    val nextX = 2f * x + y + 3.1f
                    y = 2f * y - x + 3.1f
                    x = nextX
                    amplitude *= .5f
                }
                bytes[row * SIZE + column] = (sum * 255f).roundToInt().toByte()
            }
        }
        return bytes
    }

    /** The baked noise in alpha, which colour management leaves alone; baked once per process, on first use. */
    val bitmap: Bitmap by lazy {
        Bitmap.createBitmap(SIZE, SIZE, Bitmap.Config.ALPHA_8).apply { copyPixelsFromBuffer(ByteBuffer.wrap(bake())) }
    }
}

/**
 * Waits for the next vsync and returns its time. Waiting on Choreographer rather than withFrameNanos keeps the
 * portal's frames from running Compose's recomposition loop when nothing on screen needs recomposing.
 */
private suspend fun awaitVsync(): Long = suspendCancellableCoroutine { continuation ->
    val callback = Choreographer.FrameCallback { continuation.resume(it) }
    Choreographer.getInstance().postFrameCallback(callback)
    continuation.invokeOnCancellation { Choreographer.getInstance().removeFrameCallback(callback) }
}

/** Remembers tunnel transitions and integrates the springs that part, turn and lock the two logo crescents. */
private class PortalMotion(var wasLit: Boolean, var wasConnected: Boolean) {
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

/**
 * Turns the tunnel's live traffic into what the membrane shows while connected: how busy the passage is, how far its
 * packets have run, the ripples that traffic drops in at the rim, and the slow breath of an open portal.
 * Mirrors PortalFlow in PortalMotion.swift on iOS.
 */
internal class PortalFlow {
    /** The traffic, eased: 0 when there is none, 1 from about 2 MB/s. */
    var traffic = 0f
        private set
    /** Travel driven by traffic. Five units make one full turn in every style. */
    var drift = 0f
        private set
    /** Rises and falls about twelve times a minute while connected, 0..1; .5 otherwise. */
    var breath = .5f
        private set
    /** Per ripple, four floats: the unit vector to where it fell on the rim, its age in seconds, and its strength, 0 once it has died away. */
    val ripples = FloatArray(12)
    private var open = 0f
    private var untilRipple = 0f
    private var nextRipple = 0
    private var seed = 0x2545F491

    /** Advances by [dt] seconds. [bytesPerSecond] is the tunnel's live traffic, null when it is unknown. */
    fun step(dt: Float, connected: Boolean, bytesPerSecond: Double?) {
        if (dt <= 0f) return
        open = if (connected) open + dt else 0f
        breath = if (connected) breath(open) else .5f
        val target = if (connected) bytesPerSecond?.let(::level) ?: 0f else 0f
        traffic += (target - traffic) * (1f - exp(-dt * 3f))
        if (target == 0f && traffic < .001f) traffic = 0f
        // Packets run as fast as the tunnel is busy and stand still without traffic.
        drift = (drift + dt * .6f * traffic) % 5f
        for (i in 0 until 3) {
            if (ripples[i * 4 + 3] <= 0f) continue
            ripples[i * 4 + 2] += dt
            if (ripples[i * 4 + 2] >= RIPPLE_SECONDS) ripples.fill(0f, i * 4, i * 4 + 4)
        }
        if (traffic <= .05f) return
        untilRipple -= dt
        if (untilRipple > 0f) return
        val angle = random() * 2f * PI.toFloat()
        ripples[nextRipple * 4] = cos(angle)
        ripples[nextRipple * 4 + 1] = sin(angle)
        ripples[nextRipple * 4 + 2] = 0f
        ripples[nextRipple * 4 + 3] = .5f + .6f * traffic
        nextRipple = (nextRipple + 1) % 3
        untilRipple = .75f / (.25f + traffic) * (.7f + .6f * random())
    }

    /** Drops all motion, for reduced motion: no traffic, no ripples, no breath. */
    fun settle() {
        traffic = 0f; drift = 0f; breath = .5f; open = 0f; untilRipple = 0f
        ripples.fill(0f)
    }

    /** A number in 0 until 1 from xorshift, so both platforms drop their ripples alike. */
    private fun random(): Float {
        seed = seed xor (seed shl 13)
        seed = seed xor (seed ushr 17)
        seed = seed xor (seed shl 5)
        return (seed ushr 8) / 16_777_216f
    }

    companion object {
        const val RIPPLE_SECONDS = 1.6f

        /** Traffic on a logarithmic scale: 0 up to 2 KB/s, 1 from 2 MB/s. */
        fun level(bytesPerSecond: Double): Float =
            if (bytesPerSecond > 2_000.0) minOf(1.0, log10(bytesPerSecond / 2_000.0) / 3.0).toFloat() else 0f

        /**
         * The breath [seconds] after the portal opened: none while it opens, then it rises for 2 s, falls for 2.6 s and
         * rests for 0.4 s. It starts halfway up a breath, so it never jumps.
         */
        fun breath(seconds: Float): Float {
            if (seconds <= 2f) return .5f
            val phase = (seconds - 1f) / 5f % 1f
            return when {
                phase < .4f -> smoothstep(0f, .4f, phase)
                phase < .92f -> 1f - smoothstep(.4f, .92f, phase)
                else -> 0f
            }
        }
    }
}

/**
 * Places the packets of light that run round the ring while it is connected: three along the inner wire, three the other way along the outer one.
 * The shader gets their heads ready-made, so it does not work out the same six angles for every pixel.
 */
internal object PortalTraffic {
    /** A fixed random number per packet that sets where it starts, how fast it runs and how long its tail is. */
    private val seeds = floatArrayOf(.5524f, .8349f, .8579f, .6066f, .4873f, .2637f)

    /** Writes four floats per packet into [into]: the unit vector from the ring's centre to its head, how fast its tail fades, and 0. */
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

/**
 * Places the one light that shades the whole portal: the ring's reflection, glint and highlight, and the logo's gloss and shadow.
 * It circles slowly at rest and leans towards the edge that the tilt turned to the viewer, so all of them follow the hand together.
 * The iOS port in PortalMotion.swift mirrors this object.
 */
internal object PortalLight {
    /** Writes into [into] the unit vector towards the light (x right, y up, z towards the viewer) and how far tilt has drawn it down, 0..1. */
    fun place(time: Float, tiltX: Float, tiltY: Float, into: FloatArray) {
        val reach = sqrt(tiltX * tiltX + tiltY * tiltY).coerceAtMost(1f)
        val lean = smoothstep(.1f, .8f, reach)
        // The light is placed by its angle from the viewer, in the direction it lies in. Tilt turns it towards the edge
        // that came to face the viewer, so the highlights slide round the ring and cross over the top instead of jumping.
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

/**
 * The page's vertical gradient, in window pixels from the top of the window. The portal's surface lies under the window
 * and paints this gradient itself where the ring fades out, so the two meet without a seam.
 */
internal class PortalBackdrop(val top: Color, val bottom: Color, val endY: Float) {
    val brush = Brush.verticalGradient(listOf(top, bottom), endY = endY)
}

/** What the portal shows in the current frame: the frame loop writes it and the renderers read it, so writing it redraws nothing. */
private class PortalFrame(var power: Float, var busy: Float) {
    var style = PortalStyle.SILK
    var time = 0f
    var age = 10f
    var close = 1f
    var impact = 10f
    var split = 0f
    var spin = 0f
    var spinBlur = 0f
    var tiltX = 0f
    var tiltY = 0f
    var press = 0f
    // Where the portal's top edge sits in the window, to line the painted page up with the real one.
    var windowTop = 0f
    var animating = false
}

/**
 * Draws the portal on a surface of its own under the window, so a portal frame redraws only the portal:
 * the rest of the screen is neither recomposed nor re-rendered on every frame.
 */
private class PortalSurface(context: Context) : SurfaceView(context), SurfaceHolder.Callback {
    private val renderer = HardwareRenderer()
    private val node = RenderNode("portal")
    private var ready = false
    private var laidOut = false
    /** Whether the renderer is still without its surface after it was handed back, and since when. */
    private var lost = false
    private var reattachedAt = 0L
    /** Does the work that changes only with layout, from the surface's size in pixels. */
    var layout: (Float, Float) -> Unit = { _, _ -> }
        set(value) { field = value; laidOut = false }
    /** Draws a frame of the given size. The surface lies under the window, so it paints every pixel opaque. */
    var paint: (Canvas, Float, Float) -> Unit = { _, _, _ -> }

    /** Has the next frame redo the layout work, after the portal moved. */
    fun relayout() { laidOut = false }

    init {
        holder.setFormat(PixelFormat.RGBA_8888)
        holder.addCallback(this)
        renderer.setContentRoot(node)
        renderer.isOpaque = true
    }

    fun draw(vsyncNanos: Long = System.nanoTime()) {
        if (!ready || width == 0 || height == 0) return
        if (!laidOut) {
            layout(width.toFloat(), height.toFloat())
            laidOut = true
        }
        val canvas = node.beginRecording(width, height)
        paint(canvas, width.toFloat(), height.toFloat())
        node.endRecording()
        if (render(vsyncNanos)) {
            lost = false
            return
        }
        val recovered = reattach() && render(vsyncNanos)
        if (!lost && reportsLeft > 0) {
            reportsLeft--
            Telemetry.event("portal.surface_lost", Severity.WARN, attributes = mapOf("recovered" to recovered))
        }
        lost = !recovered
    }

    /** Draws the recorded frame; false when the renderer has no surface to draw on and dropped it. */
    private fun render(vsyncNanos: Long): Boolean =
        renderer.createRenderRequest().setVsyncTime(vsyncNanos).syncAndDraw() and HardwareRenderer.SYNC_LOST_SURFACE_REWARD_IF_FOUND == 0

    /**
     * Hands the surface back to the renderer after it gave it up. Android 10 gives a surface up for good when it has had
     * no free buffer for half a second, as under heavy load, and then drops every frame until it is given a surface again,
     * which otherwise happens only when the app goes to the background and back. If the surface does not take, the next
     * try comes a second later, so a surface that is really gone costs one attempt a second until it is destroyed.
     */
    private fun reattach(): Boolean {
        val now = SystemClock.uptimeMillis()
        val surface = holder.surface
        if (lost && now - reattachedAt < RETRY_MS || !surface.isValid) return false
        reattachedAt = now
        renderer.setSurface(surface)
        return true
    }

    override fun onSizeChanged(w: Int, h: Int, oldw: Int, oldh: Int) {
        super.onSizeChanged(w, h, oldw, oldh)
        // Android 10 and 11 open the window over the surface with drawColor(CLEAR), which clears all of the canvas's clip,
        // and Compose's AndroidView holder does not clip its child, so the whole scrolling column was cleared: the page
        // and the header around the portal went missing. The clip keeps the hole to the portal. Android 12 cuts it to
        // the view's size itself.
        if (Build.VERSION.SDK_INT < 31) clipBounds = android.graphics.Rect(0, 0, w, h)
    }

    override fun surfaceCreated(holder: SurfaceHolder) {
        renderer.setSurface(holder.surface)
        ready = true
    }

    override fun surfaceChanged(holder: SurfaceHolder, format: Int, width: Int, height: Int) {
        node.setPosition(0, 0, width, height)
        laidOut = false
        // A new or resized surface shows a frame at once, also while the frame loop is idle.
        draw()
    }

    override fun surfaceDestroyed(holder: SurfaceHolder) {
        ready = false
        renderer.setSurface(null)
    }

    fun release() {
        ready = false
        renderer.destroy()
    }

    private companion object {
        const val RETRY_MS = 1000L
        /** Lost surfaces left to report in this process, so a phone that keeps losing it does not flood telemetry. */
        var reportsLeft = 5
    }
}

/** Draws the portal's frames on a [PortalSurface]. */
private interface PortalPainter {
    /** Does the work that changes only with layout; [width] and [height] are the surface's size in pixels. */
    fun layout(width: Float, height: Float, diameter: Float, logoBounds: Rect, backdrop: PortalBackdrop, windowTop: Float)
    /** Draws [frame] over the whole surface in opaque pixels. */
    fun paint(canvas: Canvas, width: Float, height: Float, frame: PortalFrame, flow: PortalFlow)
}

/** Draws the portal with portal.agsl, which needs API 33. */
@RequiresApi(33)
private class ShaderPainter(source: String, logo: Bitmap) : PortalPainter {
    private val shader = RuntimeShader(source).apply {
        val mask = BitmapShader(logo, Shader.TileMode.CLAMP, Shader.TileMode.CLAMP)
        mask.setFilterMode(BitmapShader.FILTER_MODE_LINEAR)
        setInputShader("uLogoMask", mask)
        setInputShader("uNoise", BitmapShader(PortalNoise.bitmap, Shader.TileMode.REPEAT, Shader.TileMode.REPEAT).apply {
            setFilterMode(BitmapShader.FILTER_MODE_LINEAR)
        })
    }
    private val fill = Paint().also { it.shader = shader }
    private val packets = FloatArray(24)
    private val light = FloatArray(4)

    override fun layout(width: Float, height: Float, diameter: Float, logoBounds: Rect, backdrop: PortalBackdrop, windowTop: Float) =
        shader.setPortalLayout(width, height, diameter, logoBounds, backdrop, windowTop)

    override fun paint(canvas: Canvas, width: Float, height: Float, frame: PortalFrame, flow: PortalFlow) {
        shader.setPortalFrame(frame, flow, packets, light)
        canvas.drawRect(0f, 0f, width, height, fill)
    }
}

/**
 * Draws the portal below API 33, where there is no runtime shader: a glowing ring that turns and a logo with a gloss
 * that slides across it, in a few canvas calls. It paints the page's gradient under them, like portal.agsl.
 */
private class FallbackPainter(logo: Bitmap, private val density: Float) : PortalPainter {
    private val page = Paint()
    private val line = Paint(Paint.ANTI_ALIAS_FLAG).apply { style = Paint.Style.STROKE }
    private val ring = Paint(Paint.ANTI_ALIAS_FLAG).apply { style = Paint.Style.STROKE; strokeWidth = 4f * density }
    private val gloss = Paint(Paint.ANTI_ALIAS_FLAG or Paint.FILTER_BITMAP_FLAG)
    private val mask = BitmapShader(logo, Shader.TileMode.CLAMP, Shader.TileMode.CLAMP)
    private val logoSize = RectF(0f, 0f, logo.width.toFloat(), logo.height.toFloat())
    private val logoArea = RectF()
    private val arcArea = RectF()
    private val slide = Matrix()
    private var sheen: Shader? = null
    private var diameter = 0f

    override fun layout(width: Float, height: Float, diameter: Float, logoBounds: Rect, backdrop: PortalBackdrop, windowTop: Float) {
        this.diameter = diameter
        page.shader = LinearGradient(0f, -windowTop, 0f, backdrop.endY - windowTop, backdrop.top.toArgb(), backdrop.bottom.toArgb(),
            Shader.TileMode.CLAMP)
        val faint = withAlpha(CYAN, .15f)
        ring.shader = SweepGradient(width / 2f, height / 2f, intArrayOf(faint, CYAN, DEEP, CYAN, faint), null)
        if (logoBounds.isEmpty) {
            sheen = null
            return
        }
        logoArea.set(logoBounds.left, logoBounds.top, logoBounds.right, logoBounds.bottom)
        mask.setLocalMatrix(Matrix().apply { setRectToRect(logoSize, logoArea, Matrix.ScaleToFit.FILL) })
        // The gloss where the sweep is 0; each frame slides it sideways by the sweep times the logo's width.
        val band = logoArea.width() * .7f
        sheen = LinearGradient(logoArea.left - band, logoArea.top, logoArea.left + band, logoArea.bottom,
            intArrayOf(GLOSS_EDGE, CYAN, GLOSS_PEAK, CYAN, GLOSS_EDGE), null, Shader.TileMode.CLAMP).also {
            // The logo's coverage cuts the gloss to its shape, so no offscreen layer is needed for it.
            gloss.shader = ComposeShader(mask, it, PorterDuff.Mode.SRC_IN)
        }
    }

    override fun paint(canvas: Canvas, width: Float, height: Float, frame: PortalFrame, flow: PortalFlow) {
        val x = width / 2f
        val y = height / 2f
        canvas.drawRect(0f, 0f, width, height, page)
        val radius = diameter * (.588f - .014f * frame.press) / .43f / 2f
        val energy = .19f + frame.power * .71f + frame.busy * .65f + frame.press * .35f
        for (glow in GLOWS) {
            line.color = withAlpha(CYAN, .4f / glow * energy)
            line.strokeWidth = glow * density
            canvas.drawCircle(x, y, radius, line)
        }
        line.color = DEEP
        line.strokeWidth = 8f * density
        canvas.drawCircle(x, y, radius, line)
        canvas.withRotation(frame.time * 40f + frame.tiltX * 50f - frame.tiltY * 35f, x, y) {
            drawCircle(x, y, radius, ring)
        }
        line.color = withAlpha(CYAN, .2f + frame.power * .4f)
        line.strokeWidth = .7f * density
        canvas.drawCircle(x, y, radius + 4f * density, line)
        if (frame.busy > .01f) {
            line.color = withAlpha(CYAN, frame.busy)
            line.strokeWidth = 2f * density
            line.strokeCap = Paint.Cap.ROUND
            arcArea.set(x - radius, y - radius, x + radius, y + radius)
            canvas.drawArc(arcArea, -frame.time * 155f, 40f, false, line)
            line.strokeCap = Paint.Cap.BUTT
        }
        if (frame.impact < 1.5f) {
            line.color = withAlpha(CYAN, .4f * exp(-frame.impact * 3f))
            line.strokeWidth = density
            canvas.drawCircle(x, y, radius + frame.impact * 30f * density, line)
        }
        val sheen = sheen ?: return
        val sweep = .5f + sin(frame.time * 1.1f + frame.tiltX * 1.4f - frame.tiltY * 1.1f) * .65f
        slide.setTranslate(logoArea.width() * sweep, 0f)
        sheen.setLocalMatrix(slide)
        canvas.drawRect(logoArea, gloss)
    }

    private companion object {
        const val CYAN = 0xFF84D5FF.toInt()
        const val DEEP = 0xFF123A4D.toInt()
        const val GLOSS_EDGE = 0xFF0B9FD5.toInt()
        const val GLOSS_PEAK = 0xFFDFF6FF.toInt()
        /** Stroke widths of the glow round the ring, in dp, widest first. */
        val GLOWS = floatArrayOf(28f, 16f, 8f)

        /** [color] with its alpha set to [alpha], rounded as Compose rounds it. */
        fun withAlpha(color: Int, alpha: Float) = ((alpha.coerceIn(0f, 1f) * 255f + .5f).toInt() shl 24) or (color and 0xFFFFFF)
    }
}

@RequiresApi(33)
private fun RuntimeShader.setPortalLayout(width: Float, height: Float, diameter: Float, logoBounds: Rect, backdrop: PortalBackdrop, windowTop: Float) {
    setFloatUniform("uResolution", width, height)
    setFloatUniform("uLogoRect", logoBounds.left, logoBounds.top, logoBounds.width, logoBounds.height)
    setFloatUniform("uScale", minOf(width, height) * .43f / diameter)
    setFloatUniform("uPageTop", backdrop.top.red, backdrop.top.green, backdrop.top.blue)
    setFloatUniform("uPageBottom", backdrop.bottom.red, backdrop.bottom.green, backdrop.bottom.blue)
    setFloatUniform("uPage", windowTop, backdrop.endY)
}

@RequiresApi(33)
private fun RuntimeShader.setPortalFrame(frame: PortalFrame, flow: PortalFlow, packets: FloatArray, light: FloatArray) {
    setFloatUniform("uTilt", frame.tiltX, frame.tiltY)
    setFloatUniform("uTime", frame.time)
    setFloatUniform("uPower", frame.power)
    setFloatUniform("uBusy", frame.busy)
    setFloatUniform("uClose", frame.close)
    setFloatUniform("uImpact", frame.impact)
    setFloatUniform("uSplit", frame.split)
    setFloatUniform("uSpin", frame.spin)
    setFloatUniform("uSpinBlur", frame.spinBlur)
    setFloatUniform("uPress", frame.press)
    setFloatUniform("uStyle", frame.style.shaderID)
    val flashAge = (frame.impact - .32f) / .19f
    setFloatUniform("uFlash", frame.power * exp(-flashAge * flashAge))
    setFloatUniform("uUnfold", frame.power * smoothstep(0f, frame.style.openingSeconds, frame.impact))
    PortalTraffic.place(frame.time, packets)
    setFloatUniform("uPackets", packets)
    PortalLight.place(frame.time, frame.tiltX, frame.tiltY, light)
    setFloatUniform("uLight", light)
    setFloatUniform("uTraffic", flow.traffic)
    setFloatUniform("uDrift", flow.drift)
    setFloatUniform("uBreath", flow.breath)
    setFloatUniform("uRipples", flow.ripples)
}

private fun MotionDurationScale?.changes(): Flow<Float> {
    // The first scale read can initialize Compose state. Do it outside the read-only snapshot.
    this?.scaleFactor
    return snapshotFlow { this?.scaleFactor ?: 1f }
}

@Composable
internal fun PortalEffect(phase: TunnelPhase, buttonDiameter: Dp, logoBounds: Rect, pressed: Boolean, trafficBps: Double?, backdrop: PortalBackdrop,
                          style: PortalStyle, modifier: Modifier = Modifier) {
    val context = LocalContext.current
    val resources = LocalResources.current
    val view = LocalView.current
    val lifecycle = LocalLifecycleOwner.current.lifecycle
    val density = LocalDensity.current.density
    val diameter = buttonDiameter.value * density
    val logo = remember(resources) {
        createBitmap(256, 256).also { bitmap ->
            resources.getDrawable(R.drawable.ic_portal, null).mutate().apply {
                setBounds(0, 0, bitmap.width, bitmap.height)
                draw(Canvas(bitmap))
            }
        }
    }
    // Typed as the interface: a RuntimeShader-typed value here would run on Android 10-12 and fail to resolve the class.
    val painter: PortalPainter = remember(logo, density) {
        if (Build.VERSION.SDK_INT >= 33) ShaderPainter(context.assets.open("portal.agsl").bufferedReader().use { it.readText() }, logo)
        else FallbackPainter(logo, density)
    }
    val started = remember(phase) { SystemClock.uptimeMillis() }
    val connecting = phase == TunnelPhase.CONNECTING || phase == TunnelPhase.RECONNECTING
    val lit = phase == TunnelPhase.CONNECTED || connecting
    val targetPower = if (phase == TunnelPhase.CONNECTED) 1f else 0f
    val targetBusy = if (connecting) 1f else 0f
    val motion = remember { PortalMotion(lit, phase == TunnelPhase.CONNECTED) }
    val frame = remember { PortalFrame(targetPower, targetBusy) }
    val flow = remember { PortalFlow() }
    // The frame loop outlives recompositions, so it reads the traffic through this.
    val trafficNow by rememberUpdatedState(trafficBps)
    var surface by remember { mutableStateOf<PortalSurface?>(null) }
    // The frame loop outlives recompositions, so it reads the finger through this.
    val pressedNow by rememberUpdatedState(pressed)
    // The sensor writes here and the frame loop picks it up, so tilt never triggers a redraw of its own.
    val liveTilt = remember { FloatArray(2) }
    val tiltSpring = remember { TiltSpring() }
    var onScreen by remember { mutableStateOf(true) }

    var debugTilt by remember { mutableStateOf<Offset?>(null) }
    var debugSweepEnd by remember { mutableLongStateOf(0L) }

    fun redraw(vsyncNanos: Long = System.nanoTime()) {
        surface?.draw(vsyncNanos)
    }

    LaunchedEffect(lifecycle, view) {
        val durationScale = coroutineContext[MotionDurationScale]
        val manager = context.getSystemService(SensorManager::class.java) ?: return@LaunchedEffect
        lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) {
            durationScale.changes().collectLatest { factor ->
                liveTilt.fill(0f)
                if (factor <= 0f) return@collectLatest
                val sensor = manager.getDefaultSensor(Sensor.TYPE_GYROSCOPE) ?: return@collectLatest
                val tracker = TiltTracker()
                var previous = 0L
                var listening = true
                val listener = object : SensorEventListener {
                    override fun onAccuracyChanged(sensor: Sensor?, accuracy: Int) = Unit
                    override fun onSensorChanged(event: SensorEvent) {
                        if (!listening) return
                        val dt = if (previous == 0L) 0f else (event.timestamp - previous) / 1_000_000_000f
                        previous = event.timestamp
                        tracker.update(event.values[0], event.values[1], dt, view.display?.rotation ?: Surface.ROTATION_0)
                        liveTilt[0] = tracker.x; liveTilt[1] = tracker.y
                    }
                }
                if (manager.registerListener(listener, sensor, 16_666)) {
                    try { awaitCancellation() }
                    finally {
                        listening = false
                        manager.unregisterListener(listener)
                        liveTilt.fill(0f)
                    }
                }
            }
        }
    }

    LaunchedEffect(phase, lifecycle) {
        val durationScale = coroutineContext[MotionDurationScale]
        val transition = SystemClock.uptimeMillis()
        // Transitions are read from phase changes, so a STOPPING phase too short to render still closes the portal.
        if (motion.wasLit && !lit) {
            motion.closeAt = transition
            motion.holdPower = frame.power; motion.holdBusy = frame.busy
            motion.spinTarget = (round(frame.spin / HALF_TURN) - 1f) * HALF_TURN
        }
        if (lit) motion.closeAt = -1L
        if (phase == TunnelPhase.CONNECTED && !motion.wasConnected) {
            motion.impactAt = transition
            if (Build.VERSION.SDK_INT >= 30) view.performHapticFeedback(HapticFeedbackConstants.CONFIRM)
        }
        motion.wasLit = lit
        motion.wasConnected = phase == TunnelPhase.CONNECTED
        lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) {
            durationScale.changes().collectLatest { factor ->
                if (factor <= 0f) {
                    with(frame) {
                        time = 0f; age = 10f; power = targetPower; busy = targetBusy
                        close = 1f; impact = 10f; split = 0f; spin = 0f; spinBlur = 0f; tiltX = 0f; tiltY = 0f
                    }
                    tiltSpring.reset()
                    flow.settle()
                    motion.splitVelocity = 0f; motion.spinVelocity = 0f; motion.spinTarget = Float.NaN
                    // Without animation the press still shows, as a still frame for as long as the finger is down.
                    snapshotFlow { pressedNow }.collect {
                        frame.press = if (it) 1f else 0f
                        redraw()
                    }
                } else {
                    var previous = 0L
                    frame.animating = true
                    try {
                        do {
                            if (!onScreen) {
                                // Scrolled out of view: draw nothing until the button is back.
                                snapshotFlow { onScreen }.first { it }
                                previous = 0L
                            }
                            val now = awaitVsync()
                            // 60 fps: on a faster display every other vsync is skipped.
                            if (previous != 0L && now - previous < 15_000_000L) continue
                            run {
                                val clock = SystemClock.uptimeMillis()
                                val tilt = if (debugSweepEnd > clock) Offset(cos((debugSweepEnd - clock) * .00314f) * .85f, sin((debugSweepEnd - clock) * .00314f) * .85f)
                                    else debugTilt ?: Offset(liveTilt[0], liveTilt[1])
                                val targetPress = if (pressedNow) 1f else 0f
                                val dt = if (previous == 0L) 0f else ((now - previous) / 1_000_000_000f).coerceAtMost(.05f) / factor
                                previous = now
                                with(frame) {
                                    tiltSpring.step(tilt.x, tilt.y, dt)
                                    tiltX = tiltSpring.x; tiltY = tiltSpring.y
                                    // The ring gives quickly under the finger and springs back a little slower.
                                    press += (targetPress - press) * (1f - exp(-dt * if (pressedNow) 30f else 12f))
                                    if (abs(targetPress - press) < .001f) press = targetPress
                                    age = (clock - started) / 1000f / factor
                                    impact = if (motion.impactAt < 0L) 10f else ((clock - motion.impactAt) / 1000f / factor).coerceAtMost(10f)
                                    close = if (motion.closeAt < 0L) 1f else ((clock - motion.closeAt) / 1000f / factor / CLOSE_SECONDS).coerceAtMost(1f)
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
                                    motion.step(dt, connecting, close, if (phase == TunnelPhase.RECONNECTING) .75f else 1f)
                                    flow.step(dt, phase == TunnelPhase.CONNECTED, trafficNow)
                                    split = motion.split; spin = motion.spin; spinBlur = (motion.spinVelocity * .035f).coerceIn(-.06f, .06f)
                                    if (phase != TunnelPhase.STOPPING || age < 1.7f) {
                                        val speed = if (phase == TunnelPhase.RECONNECTING) .75f else 1f
                                        time += dt * (.28f + busy * .72f) * speed
                                    }
                                }
                                redraw(now)
                            }
                        } while (currentCoroutineContext().isActive && (phase != TunnelPhase.STOPPING || frame.age < 1.7f || frame.close < 1f))
                    } finally {
                        frame.animating = false
                    }
                }
            }
        }
    }

    if (BuildConfig.DEBUG) DisposableEffect(context) {
        // Debug builds can film tilt without moving the phone:
        // adb shell am broadcast -a app.wayveil.DEBUG_TILT --ef x .8 --ef y 0   (no extras releases it; --ef sweep 4 circles for 4 s)
        val receiver = object : BroadcastReceiver() {
            override fun onReceive(context: Context, intent: Intent) {
                debugSweepEnd = if (intent.hasExtra("sweep")) SystemClock.uptimeMillis() + (intent.getFloatExtra("sweep", 0f) * 1000).toLong() else 0L
                debugTilt = if (intent.hasExtra("x") || intent.hasExtra("y")) Offset(intent.getFloatExtra("x", 0f), intent.getFloatExtra("y", 0f)) else null
            }
        }
        ContextCompat.registerReceiver(context, receiver, IntentFilter("app.wayveil.DEBUG_TILT"), ContextCompat.RECEIVER_EXPORTED)
        onDispose { context.unregisterReceiver(receiver) }
    }

    val placed = Modifier.onGloballyPositioned {
        onScreen = it.boundsInWindow().height > 0f
        val top = it.positionInWindow().y
        if (top != frame.windowTop) {
            frame.windowTop = top
            surface?.relayout()
            if (!frame.animating) redraw()
        }
    }
    AndroidView(
        factory = { PortalSurface(it).also { created -> surface = created } },
        modifier = modifier.then(placed),
        update = {
            frame.style = style
            it.layout = { width, height -> painter.layout(width, height, diameter, logoBounds, backdrop, frame.windowTop) }
            it.paint = { canvas, width, height -> painter.paint(canvas, width, height, frame, flow) }
            if (!frame.animating) it.draw()
        },
        onRelease = {
            it.release()
            surface = null
        },
    )
}

package app.wayveil.desktop

import kotlin.math.PI
import kotlin.math.cos
import kotlin.math.exp
import kotlin.math.log10
import kotlin.math.sin

/**
 * Turns the tunnel's live traffic into what the membrane shows while connected: how busy the passage is, how far its
 * packets have run, the ripples that traffic drops in at the rim, and the slow breath of an open portal.
 * Mirrors PortalFlow in PortalEffect.kt on Android and PortalMotion.swift on iOS.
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

package app.wayveil

import kotlin.math.abs
import kotlin.math.exp
import kotlin.math.sqrt
import kotlin.math.tanh

/**
 * Turns gyroscope rates into a screen-space tilt that follows the hand and drifts back to neutral when it rests.
 *
 * x > 0 when the right edge of the screen turns away from the viewer, y > 0 when the top edge does.
 * Rates are rad/s about the device axes (x right, y up, z towards the viewer), as both Android and iOS report them.
 * The iOS port in PortalMotion.swift mirrors this class.
 */
internal class TiltTracker(
    private val fullScale: Float = .5f,
    private val recentreSeconds: Float = 2.5f,
    private val forgetSeconds: Float = 10f,
) {
    // Per device axis, roll about y and then pitch about x: how far the phone has turned in radians,
    // and how much of that turn recentring has already taken back since the phone left its old pose.
    private val turned = FloatArray(2)
    private val recentred = FloatArray(2)
    var x = 0f
        private set
    var y = 0f
        private set

    /** [quarterTurns] counts counter-clockwise quarter turns of the device from its natural orientation (Surface.ROTATION_*). */
    fun update(rateX: Float, rateY: Float, dt: Float, quarterTurns: Int) {
        if (dt <= 0f || dt > .25f) return
        val recentre = 1f - exp(-dt / recentreSeconds)
        val forget = exp(-dt / forgetSeconds)
        turn(0, rateY * dt, recentre, forget)
        turn(1, -rateX * dt, recentre, forget)
        // The tilt eases into its full range instead of stopping at it, the same way in every direction.
        val reachX = turned[0] / fullScale
        val reachY = turned[1] / fullScale
        val reach = sqrt(reachX * reachX + reachY * reachY)
        val ease = if (reach > 1e-6f) tanh(reach) / reach else 1f
        val deviceX = reachX * ease
        val deviceY = reachY * ease
        when (quarterTurns and 3) {
            1 -> { x = -deviceY; y = deviceX }
            2 -> { x = -deviceX; y = -deviceY }
            3 -> { x = deviceY; y = -deviceX }
            else -> { x = deviceX; y = deviceY }
        }
    }

    private fun turn(axis: Int, delta: Float, recentre: Float, forget: Float) {
        var tilt = turned[axis]
        var taken = recentred[axis]
        val away = tilt + taken
        if (delta * away < 0f) {
            // Turning back towards the old pose gives the recentring back in proportion, so a turn there and back
            // brings the light home instead of swinging it past neutral to the other side.
            val back = if (abs(delta) > abs(away)) -away else delta
            val share = (taken / away).coerceIn(0f, 1f)
            tilt += back * (1f - share) + (delta - back)
            taken += back * share
        } else {
            tilt += delta
        }
        val settled = tilt * recentre
        turned[axis] = tilt - settled
        // A pose held long enough becomes the new one, and turning away from it counts in full again.
        recentred[axis] = (taken + settled) * forget
    }
}

/**
 * Eases the tilt that a frame draws towards the sensor's on a critically damped spring, stepped on the frame clock.
 * It keeps hand tremor and the beat between the sensor's rate and the display's out of the light, at about 80 ms of lag.
 * The iOS port in PortalMotion.swift mirrors this class.
 */
internal class TiltSpring(private val rate: Float = 24f) {
    var x = 0f
        private set
    var y = 0f
        private set
    private var velocityX = 0f
    private var velocityY = 0f

    fun step(targetX: Float, targetY: Float, dt: Float) {
        if (dt <= 0f) return
        val decay = exp(-rate * dt)
        val driftX = velocityX + (x - targetX) * rate
        x = targetX + decay * (x - targetX + driftX * dt)
        velocityX = decay * (velocityX - driftX * rate * dt)
        val driftY = velocityY + (y - targetY) * rate
        y = targetY + decay * (y - targetY + driftY * dt)
        velocityY = decay * (velocityY - driftY * rate * dt)
    }

    fun reset() {
        x = 0f; y = 0f; velocityX = 0f; velocityY = 0f
    }
}

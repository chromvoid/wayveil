package app.wayveil.desktop

import kotlin.math.floor
import kotlin.math.roundToInt

/**
 * The portal's four octaves of value noise, baked once into a tiling texture that portal.agsl reads as uNoise.
 * Mirrors PortalNoise in PortalEffect.kt on Android and PortalMotion.swift on iOS, byte for byte.
 */
internal object PortalNoise {
    const val SIZE = 512
    const val PERIOD = 16

    /** One byte per texel, row by row from the top: 255 × fbm at the texel's centre, so 0..239. */
    fun bake(): ByteArray {
        // A value per lattice corner from an integer hash, so every platform bakes the same bytes.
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
}

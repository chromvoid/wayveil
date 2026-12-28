package app.wayveil.desktop

import kotlin.math.abs
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertTrue

class PortalNoiseTest {
    private val bytes = PortalNoise.bake()

    private fun at(column: Int, row: Int) = bytes[row * PortalNoise.SIZE + column].toInt() and 0xFF

    @Test
    fun bakesTheSameBytesAsAndroidAndIos() {
        // PortalNoiseTest on Android and PortalMotionTests on iOS check the same texels.
        assertEquals(26, at(0, 0))
        assertEquals(137, at(255, 17))
        assertEquals(138, at(100, 400))
        assertEquals(24, at(511, 511))
    }

    @Test
    fun tilesWithoutASeam() {
        val last = PortalNoise.SIZE - 1
        var seam = 0
        var step = 0
        for (row in 0..last) {
            seam = maxOf(seam, abs(at(last, row) - at(0, row)), abs(at(row, last) - at(row, 0)))
            for (column in 1..last) step = maxOf(step, abs(at(column, row) - at(column - 1, row)))
        }
        assertTrue(seam <= step, "seam $seam, largest step inside $step")
    }
}

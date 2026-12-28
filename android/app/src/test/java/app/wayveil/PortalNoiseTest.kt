package app.wayveil

import kotlin.math.abs
import org.junit.Assert.*
import org.junit.Test

class PortalNoiseTest {
    private val bytes = PortalNoise.bake()

    private fun at(column: Int, row: Int) = bytes[row * PortalNoise.SIZE + column].toInt() and 0xFF

    @Test
    fun bakesTheSameBytesAsIos() {
        // PortalMotionTests on iOS checks the same texels, so both shaders read the same noise.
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
        assertTrue("seam $seam, largest step inside $step", seam <= step)
    }

    @Test
    fun keepsTheRangeOfFourOctaves() {
        val values = bytes.map { it.toInt() and 0xFF }
        assertTrue(values.max() <= 239)
        assertEquals(.47, values.average() / 255, .03)
    }
}

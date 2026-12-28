package app.wayveil.desktop

import kotlin.test.assertEquals
import kotlin.test.assertTrue
import kotlin.test.Test

class PortalFlowTest {
    private fun PortalFlow.run(seconds: Float, connected: Boolean = true, bytesPerSecond: Double?) {
        repeat((seconds * 60).toInt()) { step(1f / 60, connected, bytesPerSecond) }
    }

    @Test
    fun readsTrafficOnALogarithmicScale() {
        assertEquals(0f, PortalFlow.level(1_500.0))
        assertEquals(.5f, PortalFlow.level(63_245.55), .001f)
        assertEquals(1f, PortalFlow.level(2_000_000.0))
        assertEquals(1f, PortalFlow.level(50_000_000.0))
    }

    @Test
    fun breathesFromHalfwayEveryFiveSeconds() {
        assertEquals(.5f, PortalFlow.breath(1f))
        assertEquals(.5f, PortalFlow.breath(2.001f), .01f)
        for (second in 0 until 50) {
            val at = 3f + second * .1f
            assertEquals(PortalFlow.breath(at), PortalFlow.breath(at + 5f), .001f)
        }
        val cycle = (0 until 500).map { PortalFlow.breath(3f + it * .01f) }
        assertEquals(1f, cycle.max(), .01f)
        assertEquals(0f, cycle.min(), .01f)
    }

    @Test
    fun standsStillWithoutTraffic() {
        val flow = PortalFlow()
        flow.run(10f, bytesPerSecond = 500.0)
        assertEquals(0f, flow.traffic)
        assertEquals(0f, flow.drift)
        assertTrue(flow.ripples.all { it == 0f })
    }

    @Test
    fun trafficDropsRipplesThatDieAway() {
        val flow = PortalFlow()
        flow.run(3f, bytesPerSecond = 1_000_000.0)
        assertTrue(flow.drift > 0f)
        assertTrue((0 until 3).any { flow.ripples[it * 4 + 3] > 0f })
        flow.run(3f, connected = false, bytesPerSecond = null)
        assertEquals(0f, flow.traffic)
        assertEquals(.5f, flow.breath)
        assertTrue(flow.ripples.all { it == 0f })
    }

    @Test
    fun dropsTheSameRipplesAsAndroidAndIos() {
        // PortalFlowTest on Android and PortalMotionTests on iOS check the same numbers, so both portals ripple alike.
        val flow = PortalFlow()
        flow.run(3f, bytesPerSecond = 1_000_000.0)
        assertEquals(.89955f, flow.traffic, 1e-4f)
        assertEquals(1.44393f, flow.drift, 1e-3f)
        val expected = floatArrayOf(0f, 0f, 0f, 0f, -.78656f, .61752f, .66667f, 1.0393f, .94702f, -.32116f, .2f, 1.03967f)
        expected.forEachIndexed { i, value -> assertEquals(value, flow.ripples[i], 1e-3f, "ripples[$i]") }
    }
}

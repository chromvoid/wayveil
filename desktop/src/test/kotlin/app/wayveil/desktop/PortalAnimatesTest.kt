package app.wayveil.desktop

import kotlin.test.Test
import kotlin.test.assertFalse
import kotlin.test.assertTrue
import org.jetbrains.skiko.GraphicsApi

class PortalAnimatesTest {
    @Test
    fun standsStillOnlyWithoutAGpu() {
        assertFalse(portalAnimates(GraphicsApi.SOFTWARE_FAST))
        assertFalse(portalAnimates(GraphicsApi.SOFTWARE_COMPAT))
        assertTrue(portalAnimates(GraphicsApi.OPENGL))
        assertTrue(portalAnimates(GraphicsApi.METAL))
        assertTrue(portalAnimates(GraphicsApi.VULKAN))
    }
}

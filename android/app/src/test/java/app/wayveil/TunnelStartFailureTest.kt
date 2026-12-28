package app.wayveil

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class TunnelStartFailureTest {
    @Test
    fun manualConnectOnALiveNetworkShowsTheError() {
        assertTrue(startFailureEndsTunnel(automaticStart = false, hasNetwork = true))
    }

    @Test
    fun automaticRestartKeepsReconnecting() {
        // The process was killed at night without a network: the restart must wait for the network, not give up.
        assertFalse(startFailureEndsTunnel(automaticStart = true, hasNetwork = false))
        assertFalse(startFailureEndsTunnel(automaticStart = true, hasNetwork = true))
    }

    @Test
    fun connectWithoutNetworkWaitsForOne() {
        assertFalse(startFailureEndsTunnel(automaticStart = false, hasNetwork = false))
    }

    @Test
    fun retriesOnlyWithANetwork() {
        assertTrue(shouldRetryConnect(needsReconnect = true, pathBusy = false, pathError = false, hasNetwork = true))
        assertFalse(shouldRetryConnect(needsReconnect = true, pathBusy = false, pathError = false, hasNetwork = false))
        assertFalse(shouldRetryConnect(needsReconnect = false, pathBusy = false, pathError = false, hasNetwork = true))
        assertFalse(shouldRetryConnect(needsReconnect = true, pathBusy = true, pathError = false, hasNetwork = true))
        assertFalse(shouldRetryConnect(needsReconnect = true, pathBusy = false, pathError = true, hasNetwork = true))
    }
}

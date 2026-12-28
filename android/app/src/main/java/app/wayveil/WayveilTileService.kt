package app.wayveil

import android.annotation.SuppressLint
import android.app.PendingIntent
import android.content.Intent
import android.net.VpnService
import android.os.Build
import android.service.quicksettings.Tile
import android.service.quicksettings.TileService
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch

internal fun tileAppearance(phase: TunnelPhase): Pair<Int, Int> = when (phase) {
    TunnelPhase.CONNECTING -> Tile.STATE_ACTIVE to R.string.connecting
    TunnelPhase.CONNECTED -> Tile.STATE_ACTIVE to R.string.tile_on
    TunnelPhase.RECONNECTING -> Tile.STATE_ACTIVE to R.string.reconnecting
    TunnelPhase.DISCONNECTED, TunnelPhase.ERROR -> Tile.STATE_INACTIVE to R.string.tile_off
    TunnelPhase.STOPPING -> Tile.STATE_INACTIVE to R.string.stopping
}

class WayveilTileService : TileService() {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
    private var listeningJob: Job? = null

    override fun onStartListening() {
        super.onStartListening()
        listeningJob?.cancel()
        listeningJob = scope.launch {
            WayveilVpnService.status.collect { status ->
                val (state, subtitle) = tileAppearance(status.phase)
                qsTile?.apply {
                    this.state = state
                    this.subtitle = getString(subtitle)
                    updateTile()
                }
            }
        }
    }

    override fun onStopListening() {
        listeningJob?.cancel()
        listeningJob = null
        super.onStopListening()
    }

    override fun onDestroy() {
        scope.cancel()
        super.onDestroy()
    }

    override fun onClick() {
        super.onClick()
        when (WayveilVpnService.status.value.phase) {
            TunnelPhase.STOPPING -> return
            TunnelPhase.CONNECTING, TunnelPhase.CONNECTED, TunnelPhase.RECONNECTING -> {
                Telemetry.event("ui.action", attributes = mapOf("action" to "disconnect", "ui.context" to "tile"))
                WayveilVpnService.stop(this)
            }
            TunnelPhase.DISCONNECTED, TunnelPhase.ERROR -> {
                Telemetry.event("ui.action", attributes = mapOf("action" to "connect", "ui.context" to "tile"))
                WayveilVpnService.clearError()
                val profiles = (application as WayveilApplication).profiles
                if ((profiles.profile.value != null || profiles.access.value != null) &&
                    profiles.consentGranted() && VpnService.prepare(this) == null) {
                    WayveilVpnService.start(this)
                } else openApp()
            }
        }
    }

    // The Intent overload is required on API 29-33.
    @SuppressLint("StartActivityAndCollapseDeprecated")
    @Suppress("DEPRECATION")
    private fun openApp() {
        val intent = Intent(this, MainActivity::class.java)
            .setAction(MainActivity.ACTION_CONNECT)
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        if (Build.VERSION.SDK_INT >= 34) {
            startActivityAndCollapse(PendingIntent.getActivity(this, 0, intent, PendingIntent.FLAG_IMMUTABLE))
        } else startActivityAndCollapse(intent)
    }
}

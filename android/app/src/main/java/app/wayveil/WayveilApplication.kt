package app.wayveil

import android.app.Application
import android.os.StrictMode
import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.LifecycleOwner
import androidx.lifecycle.ProcessLifecycleOwner
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.launch

class WayveilApplication : Application() {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    lateinit var profiles: ProfileStore
        private set
    lateinit var access: AccessManager
        private set
    lateinit var routing: RoutingRulesStore
        private set
    lateinit var appUpdates: AppUpdates
        private set
    internal lateinit var tunnelRestart: TunnelRestart
        private set

    override fun onCreate() {
        super.onCreate()
        Telemetry.start(this) { if (::profiles.isInitialized) profiles.access.value else null }
        val health = AndroidHealthTelemetry()
        registerActivityLifecycleCallbacks(health)
        profiles = ProfileStore(this)
        scope.launch(Dispatchers.IO) { profiles.refreshVpnApps() }
        routing = RoutingRulesStore.create(this, profiles)
        access = AccessManager(this, profiles, routing)
        tunnelRestart = TunnelRestart(this)
        tunnelRestart.restart("app_start")
        appUpdates = AppUpdates(this)
        scope.launch(Dispatchers.Main.immediate) { appUpdates.observe() }
        if (BuildConfig.DEBUG) StrictMode.setThreadPolicy(StrictMode.ThreadPolicy.Builder()
            .detectDiskReads().detectDiskWrites().detectNetwork().penaltyLog().build())
        ProcessLifecycleOwner.get().lifecycle.addObserver(object : DefaultLifecycleObserver {
            override fun onStart(owner: LifecycleOwner) {
                health.foreground(true)
                Telemetry.event("app.foreground")
                scope.launch(Dispatchers.IO) { profiles.refreshVpnApps() }
            }
            override fun onStop(owner: LifecycleOwner) {
                health.foreground(false)
                Telemetry.event("app.background")
                Telemetry.upload()
            }
        })
        scope.launch {
            var previous = TunnelPhase.DISCONNECTED
            WayveilVpnService.status.collect { status ->
                if (status.phase == TunnelPhase.CONNECTED && previous != TunnelPhase.CONNECTED) Telemetry.upload()
                previous = status.phase
            }
        }
    }
}

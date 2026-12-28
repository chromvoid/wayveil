package app.wayveil

import android.app.Activity
import android.content.ActivityNotFoundException
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.os.PowerManager
import androidx.activity.result.ActivityResult
import androidx.activity.result.ActivityResultLauncher
import androidx.activity.result.IntentSenderRequest
import androidx.activity.result.contract.ActivityResultContracts
import androidx.core.content.ContextCompat
import androidx.core.net.toUri
import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleOwner
import androidx.lifecycle.ProcessLifecycleOwner
import com.google.android.play.core.appupdate.AppUpdateManagerFactory
import com.google.android.play.core.appupdate.AppUpdateOptions
import com.google.android.play.core.install.InstallStateUpdatedListener
import com.google.android.play.core.install.model.AppUpdateType
import com.google.android.play.core.install.model.InstallStatus
import com.google.android.play.core.install.model.UpdateAvailability
import com.google.android.play.core.ktx.requestAppUpdateInfo
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch

sealed interface AppUpdateState {
    data object None : AppUpdateState
    data object Available : AppUpdateState
    data object StoreOnly : AppUpdateState
    data object Pending : AppUpdateState
    data class Downloading(val progress: Float?) : AppUpdateState
    data object Downloaded : AppUpdateState
    data object Installing : AppUpdateState
    data object Failed : AppUpdateState
}

internal fun appUpdateState(
    updateAvailability: Int, installStatus: Int, bytesDownloaded: Long,
    totalBytesToDownload: Long, flexibleAllowed: Boolean,
): AppUpdateState = when (installStatus) {
    InstallStatus.DOWNLOADING -> AppUpdateState.Downloading(
        if (totalBytesToDownload > 0) (bytesDownloaded.toFloat() / totalBytesToDownload).coerceIn(0f, 1f) else null)
    InstallStatus.PENDING -> AppUpdateState.Pending
    InstallStatus.DOWNLOADED -> AppUpdateState.Downloaded
    InstallStatus.INSTALLING -> AppUpdateState.Installing
    InstallStatus.UNKNOWN, InstallStatus.FAILED, InstallStatus.CANCELED -> when {
        updateAvailability != UpdateAvailability.UPDATE_AVAILABLE -> AppUpdateState.None
        installStatus == InstallStatus.FAILED -> AppUpdateState.Failed
        flexibleAllowed -> AppUpdateState.Available
        else -> AppUpdateState.StoreOnly
    }
    else -> AppUpdateState.None
}

internal fun shouldInstallAppUpdate(
    state: AppUpdateState, foreground: Boolean, vpnRunning: Boolean, interactive: Boolean,
): Boolean = state == AppUpdateState.Downloaded && !foreground && (!vpnRunning || !interactive)

internal fun shouldShowAutoUpdateHint(
    updateAvailability: Int, stalenessDays: Int?, state: AppUpdateState,
): Boolean = updateAvailability == UpdateAvailability.UPDATE_AVAILABLE &&
    stalenessDays != null && stalenessDays >= 3 &&
    (state == AppUpdateState.StoreOnly || state == AppUpdateState.Available)

fun openPlayStore(context: Context) {
    try {
        context.startActivity(Intent(Intent.ACTION_VIEW, "market://details?id=${context.packageName}".toUri())
            .setPackage("com.android.vending").addFlags(Intent.FLAG_ACTIVITY_NEW_TASK))
    } catch (_: ActivityNotFoundException) {
        try {
            context.startActivity(Intent(Intent.ACTION_VIEW,
                "https://play.google.com/store/apps/details?id=${context.packageName}".toUri())
                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK))
        } catch (_: ActivityNotFoundException) { }
    }
}

class AppUpdates(context: Context) {
    private val context = context.applicationContext
    private val manager = try { AppUpdateManagerFactory.create(this.context) } catch (_: Exception) { null }
    private val lifecycle = ProcessLifecycleOwner.get().lifecycle
    private val power = this.context.getSystemService(PowerManager::class.java)
    private val mutableState = MutableStateFlow<AppUpdateState>(AppUpdateState.None)
    val state = mutableState.asStateFlow()
    private val mutableAutoUpdateHint = MutableStateFlow(false)
    val autoUpdateHint = mutableAutoUpdateHint.asStateFlow()
    private var availability = UpdateAvailability.UNKNOWN
    private var stalenessDays: Int? = null
    private var flexibleAllowed = false
    private var installRevision = 0
    private var screenOffRegistered = false
    private var activeScope: CoroutineScope? = null
    private val screenOffReceiver = object : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) {
            if (intent.action == Intent.ACTION_SCREEN_OFF) checkBackgroundInstall("screen_off")
        }
    }

    suspend fun observe() = coroutineScope {
        val manager = manager ?: return@coroutineScope
        activeScope = this
        val listener = InstallStateUpdatedListener { update ->
            launch {
                installRevision++
                val status = update.installStatus()
                if (status == InstallStatus.DOWNLOADED && state.value == AppUpdateState.Installing) return@launch
                if (status == InstallStatus.FAILED) updateState(AppUpdateState.Failed)
                else updateState(appUpdateState(availability, status,
                    update.bytesDownloaded(), update.totalBytesToDownload(), flexibleAllowed))
                if (status == InstallStatus.CANCELED) refresh()
            }
        }
        val observer = object : DefaultLifecycleObserver {
            override fun onStart(owner: LifecycleOwner) {
                checkBackgroundInstall()
                launch { refresh() }
            }
            override fun onStop(owner: LifecycleOwner) { checkBackgroundInstall() }
        }
        try {
            manager.registerListener(listener)
            lifecycle.addObserver(observer)
            launch { WayveilVpnService.status.collect { checkBackgroundInstall() } }
            refresh()
            awaitCancellation()
        } catch (failure: CancellationException) { throw failure }
        catch (_: Exception) { updateState(AppUpdateState.None) }
        finally {
            activeScope = null
            lifecycle.removeObserver(observer)
            setScreenOffReceiver(false)
            try { manager.unregisterListener(listener) } catch (_: Exception) { }
        }
    }

    private suspend fun refresh(launcher: ActivityResultLauncher<IntentSenderRequest>? = null) {
        val manager = manager ?: return
        val revision = installRevision
        try {
            // Consent intents are single use. Request fresh info for each download.
            val info = manager.requestAppUpdateInfo()
            if (revision != installRevision) return
            availability = info.updateAvailability()
            stalenessDays = info.clientVersionStalenessDays()
            flexibleAllowed = info.isUpdateTypeAllowed(AppUpdateType.FLEXIBLE)
            val next = appUpdateState(availability, info.installStatus(),
                info.bytesDownloaded(), info.totalBytesToDownload(), flexibleAllowed)
            if (launcher == null || next != AppUpdateState.Available) {
                updateState(next)
                return
            }
            val options = AppUpdateOptions.newBuilder(AppUpdateType.FLEXIBLE).build()
            if (!manager.startUpdateFlowForResult(info, launcher, options)) updateState(AppUpdateState.Failed)
        } catch (_: Exception) {
            currentCoroutineContext().ensureActive()
            // A failed background check must not erase progress already reported by Play.
            if (revision == installRevision && launcher != null) updateState(AppUpdateState.Failed)
        }
    }

    fun download(launcher: ActivityResultLauncher<IntentSenderRequest>) {
        val scope = activeScope ?: return
        if (state.value != AppUpdateState.Available) return
        installRevision++
        updateState(AppUpdateState.Pending)
        scope.launch { refresh(launcher) }
    }

    fun onFlowResult(result: ActivityResult) {
        // A Play listener may have already reported progress before the consent result.
        if (state.value != AppUpdateState.Pending && state.value != AppUpdateState.Available) return
        installRevision++
        updateState(when {
            result.data?.hasExtra(ActivityResultContracts.StartIntentSenderForResult.EXTRA_SEND_INTENT_EXCEPTION) == true ->
                AppUpdateState.Failed
            result.resultCode == Activity.RESULT_OK -> AppUpdateState.Pending
            result.resultCode == Activity.RESULT_CANCELED -> AppUpdateState.Available
            else -> AppUpdateState.Failed
        })
    }

    fun complete() = complete("foreground")

    private fun complete(trigger: String) {
        val manager = manager ?: return
        if (state.value != AppUpdateState.Downloaded) return
        installRevision++
        updateState(AppUpdateState.Installing)
        Telemetry.event("app.update", attributes = mapOf("update.action" to "install", "update.trigger" to trigger))
        try {
            manager.completeUpdate().addOnCompleteListener {
                if (!it.isSuccessful && state.value == AppUpdateState.Installing) updateState(AppUpdateState.Failed)
            }
        } catch (_: Exception) { updateState(AppUpdateState.Failed) }
    }

    private fun updateState(value: AppUpdateState) {
        mutableState.value = value
        mutableAutoUpdateHint.value = shouldShowAutoUpdateHint(availability, stalenessDays, value)
        checkBackgroundInstall()
    }

    private fun checkBackgroundInstall(trigger: String = "background") {
        val foreground = lifecycle.currentState.isAtLeast(Lifecycle.State.STARTED)
        val vpnRunning = WayveilVpnService.status.value.running
        if (shouldInstallAppUpdate(state.value, foreground, vpnRunning, power.isInteractive)) {
            complete(trigger)
        }
        setScreenOffReceiver(state.value == AppUpdateState.Downloaded && !foreground && vpnRunning)
    }

    private fun setScreenOffReceiver(waiting: Boolean) {
        if (waiting == screenOffRegistered) return
        if (waiting) ContextCompat.registerReceiver(context, screenOffReceiver,
            IntentFilter(Intent.ACTION_SCREEN_OFF), ContextCompat.RECEIVER_NOT_EXPORTED)
        else context.unregisterReceiver(screenOffReceiver)
        screenOffRegistered = waiting
    }
}

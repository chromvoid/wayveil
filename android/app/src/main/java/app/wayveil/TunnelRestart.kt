package app.wayveil

import android.app.ActivityManager
import android.app.ApplicationExitInfo
import android.app.job.JobInfo
import android.app.job.JobParameters
import android.app.job.JobScheduler
import android.app.job.JobService
import android.content.BroadcastReceiver
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.net.VpnService
import android.os.Build
import android.os.SystemClock
import android.provider.Settings

private const val RESTART_WINDOW_MS = 30 * 60_000L

internal fun shouldStartTunnel(hasIntent: Boolean, restartRequested: Boolean, sdkInt: Int): Boolean =
    hasIntent || (restartRequested && sdkInt >= 30)

internal fun skipTunnelRestartWithoutExitInfo(sdkInt: Int, trigger: String): Boolean =
    sdkInt < 30 && trigger == "app_start"

internal fun packageUpdatedSinceRequest(savedLastUpdateTime: Long?, currentLastUpdateTime: Long?): Boolean =
    currentLastUpdateTime != null && savedLastUpdateTime != currentLastUpdateTime

internal enum class TunnelRestartDecision(val result: String, val clearMarker: Boolean) {
    START("started", false),
    NOT_REQUESTED("skipped_not_requested", false),
    BOOT_CHANGED("skipped_boot_changed", true),
    NO_PERMISSION("skipped_no_permission", true),
    USER_EXIT("skipped_exit_reason", true),
    GAVE_UP("gave_up", true),
}

internal fun tunnelRestartDecision(
    markerBootCount: Int?,
    bootCount: Int,
    permissionGranted: Boolean,
    exitReason: Int?,
    restartHistory: List<Long>,
    now: Long,
    updatedSinceRequest: Boolean,
): TunnelRestartDecision = when {
    markerBootCount == null -> TunnelRestartDecision.NOT_REQUESTED
    markerBootCount != bootCount -> TunnelRestartDecision.BOOT_CHANGED
    !permissionGranted -> TunnelRestartDecision.NO_PERMISSION
    (!updatedSinceRequest && exitReason == ApplicationExitInfo.REASON_USER_REQUESTED) || exitReason in setOf(
        ApplicationExitInfo.REASON_USER_STOPPED,
        ApplicationExitInfo.REASON_PERMISSION_CHANGE,
        ApplicationExitInfo.REASON_PACKAGE_STATE_CHANGE,
    ) -> TunnelRestartDecision.USER_EXIT
    restartHistory.count { now - it < RESTART_WINDOW_MS } >= 3 -> TunnelRestartDecision.GAVE_UP
    else -> TunnelRestartDecision.START
}

internal class TunnelRestart(private val context: Context) {
    private val preferences = context.getSharedPreferences("tunnel_restart", Context.MODE_PRIVATE)
    private val scheduler = context.getSystemService(JobScheduler::class.java)
    private var startPending = false
    val isRequested get() = preferences.contains("boot")

    private fun bootCount(): Int = Settings.Global.getInt(context.contentResolver, Settings.Global.BOOT_COUNT, -1)

    @Suppress("DEPRECATION")
    private fun packageLastUpdateTime(): Long? = try {
        context.packageManager.getPackageInfo(context.packageName, 0).lastUpdateTime
    } catch (_: Exception) { null }

    @Synchronized fun requested() {
        val boot = bootCount()
        val editor = preferences.edit()
        if (!preferences.contains("boot") || preferences.getInt("boot", -1) != boot) editor.remove("history")
        val lastUpdateTime = packageLastUpdateTime()
        if (lastUpdateTime != null) editor.putLong("last_update_time", lastUpdateTime)
        else editor.remove("last_update_time")
        editor.putInt("boot", boot).commit()
        startPending = false
        postpone()
    }

    @Synchronized fun clear() {
        preferences.edit().clear().commit()
        scheduler.cancel(JOB_ID)
        startPending = false
    }

    @Synchronized fun postpone() {
        if (!preferences.contains("boot")) return
        scheduler.schedule(JobInfo.Builder(JOB_ID, ComponentName(context, TunnelRestartJobService::class.java))
            .setMinimumLatency(60_000L)
            .build())
    }

    @Synchronized fun restart(trigger: String) {
        if (!preferences.contains("boot")) return
        if (WayveilVpnService.isRunning || startPending) {
            postpone()
            return
        }
        val reason = if (Build.VERSION.SDK_INT >= 30) {
            context.getSystemService(ActivityManager::class.java)
                .getHistoricalProcessExitReasons(context.packageName, 0, 1).firstOrNull()?.reason
        } else null
        fun report(result: String, error: Exception? = null) {
            Telemetry.event("tunnel.restart", attributes = mapOf(
                "restart.trigger" to trigger, "exit.reason" to reasonName(reason), "result" to result,
            ) + (error?.let(TelemetryEncoding::describe) ?: emptyMap()))
        }
        val now = SystemClock.elapsedRealtime()
        val history = preferences.getString("history", "").orEmpty().split(',')
            .filter { it.isNotEmpty() }.map { it.toLong() }.filter { now - it < RESTART_WINDOW_MS }
        val updatedSinceRequest = packageUpdatedSinceRequest(
            if (preferences.contains("last_update_time")) preferences.getLong("last_update_time", 0L) else null,
            packageLastUpdateTime(),
        )
        val decision = tunnelRestartDecision(
            preferences.getInt("boot", -1),
            bootCount(), VpnService.prepare(context) == null, reason, history, now, updatedSinceRequest,
        )
        // Application startup already scheduled a retry; the same job delivery must wait for it.
        if (trigger == "job" &&
            (decision == TunnelRestartDecision.START || decision == TunnelRestartDecision.GAVE_UP) &&
            history.lastOrNull()?.let { now - it < 60_000L } == true) {
            postpone()
            return
        }
        if (decision.clearMarker) clear()
        if (decision != TunnelRestartDecision.START) {
            report(decision.result)
            return
        }
        if (skipTunnelRestartWithoutExitInfo(Build.VERSION.SDK_INT, trigger)) {
            // Before API 30 a job or package replacement confirms that this is not a force-stop.
            report("skipped_no_exit_info")
            return
        }
        // Persist the attempt before starting: a crash during startup must count toward the limit.
        preferences.edit().putString("history", (history + now).joinToString(",")).commit()
        postpone()
        try {
            startPending = true
            // ACTIVATE_VPN exempts configured VPN apps from background FGS start restrictions.
            WayveilVpnService.start(context, automatic = true)
            report("started")
        } catch (error: Exception) {
            // Includes IllegalStateException and its ForegroundServiceStartNotAllowedException subclass.
            startPending = false
            report("failed", error)
        }
    }

    private fun reasonName(reason: Int?): String = when (reason) {
        ApplicationExitInfo.REASON_ANR -> "ANR"
        ApplicationExitInfo.REASON_CRASH -> "CRASH"
        ApplicationExitInfo.REASON_CRASH_NATIVE -> "CRASH_NATIVE"
        ApplicationExitInfo.REASON_DEPENDENCY_DIED -> "DEPENDENCY_DIED"
        ApplicationExitInfo.REASON_EXCESSIVE_RESOURCE_USAGE -> "EXCESSIVE_RESOURCE_USAGE"
        ApplicationExitInfo.REASON_EXIT_SELF -> "EXIT_SELF"
        ApplicationExitInfo.REASON_FREEZER -> "FREEZER"
        ApplicationExitInfo.REASON_INITIALIZATION_FAILURE -> "INITIALIZATION_FAILURE"
        ApplicationExitInfo.REASON_LOW_MEMORY -> "LOW_MEMORY"
        ApplicationExitInfo.REASON_OTHER -> "OTHER"
        ApplicationExitInfo.REASON_PACKAGE_STATE_CHANGE -> "PACKAGE_STATE_CHANGE"
        ApplicationExitInfo.REASON_PACKAGE_UPDATED -> "PACKAGE_UPDATED"
        ApplicationExitInfo.REASON_PERMISSION_CHANGE -> "PERMISSION_CHANGE"
        ApplicationExitInfo.REASON_SIGNALED -> "SIGNALED"
        ApplicationExitInfo.REASON_USER_REQUESTED -> "USER_REQUESTED"
        ApplicationExitInfo.REASON_USER_STOPPED -> "USER_STOPPED"
        else -> "UNKNOWN"
    }

    private companion object {
        const val JOB_ID = 1
    }
}

class TunnelPackageReplacedReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action == Intent.ACTION_MY_PACKAGE_REPLACED) {
            (context.applicationContext as WayveilApplication).tunnelRestart.restart("package_replaced")
        }
    }
}

class TunnelRestartJobService : JobService() {
    override fun onStartJob(params: JobParameters): Boolean {
        (application as WayveilApplication).tunnelRestart.restart("job")
        return false
    }

    override fun onStopJob(params: JobParameters): Boolean = false
}

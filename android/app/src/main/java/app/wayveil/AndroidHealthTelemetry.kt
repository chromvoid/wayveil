package app.wayveil

import android.app.Activity
import android.app.Application
import android.os.Bundle
import android.os.Debug
import android.os.Handler
import android.os.HandlerThread
import android.os.Looper
import android.os.Process
import android.os.SystemClock
import android.view.FrameMetrics
import android.view.Window

/** Window metrics exclude the portal's independent SurfaceView. */
internal class AndroidHealthTelemetry : Application.ActivityLifecycleCallbacks {
    private val lock = Any()
    private val windows = mutableSetOf<Window>()
    private val frames = TelemetryFrames()
    private val lifecycleTiming = TelemetryLifecycle(SystemClock::uptimeMillis) {
        Telemetry.event(it.name, it.severity, it.body, it.attributes)
    }
    private val metricsHandler by lazy {
        Handler(HandlerThread("wayveil-frames").apply { start() }.looper)
    }
    private val main = Handler(Looper.getMainLooper())
    private val heartbeatToken = Any()
    private val watchLock = Object()
    private var watching = false
    private var watchdogThread: Thread? = null
    private val watchdog = TelemetryHangWatchdog(SystemClock::uptimeMillis,
        post = { main.postAtTime(it, heartbeatToken, SystemClock.uptimeMillis()) },
        stack = { Looper.getMainLooper().thread.stackTrace },
        write = { Telemetry.event(it.name, it.severity, it.body, it.attributes) })
    private var intervalAt = 0L
    private var cpuAt = 0L
    private var active = false
    private val frameListener = Window.OnFrameMetricsAvailableListener { window, metrics, _ ->
        synchronized(lock) {
            if (window in windows) {
                val duration = metrics.getMetric(FrameMetrics.TOTAL_DURATION)
                if (duration >= 0) frames.add(duration)
            }
        }
    }
    private val periodic = object : Runnable {
        override fun run() {
            synchronized(lock) {
                if (!active) return
                performance()
                metricsHandler.postDelayed(this, 300_000)
            }
        }
    }

    fun foreground(value: Boolean) {
        synchronized(lock) {
            if (active == value) return
            active = value
            if (value) {
                intervalAt = SystemClock.elapsedRealtime()
                cpuAt = Process.getElapsedCpuTime()
                metricsHandler.postDelayed(periodic, 300_000)
            } else {
                watch(false)
                metricsHandler.removeCallbacks(periodic)
                performance()
            }
        }
    }

    override fun onActivityPreStarted(activity: Activity) {
        lifecycleTiming.pre(activity)
        synchronized(lock) {
            if (!windows.add(activity.window)) return
            if (windows.size == 1) watch(true)
            activity.window.addOnFrameMetricsAvailableListener(frameListener, metricsHandler)
        }
    }

    override fun onActivityPostStarted(activity: Activity) = lifecycleTiming.post(activity, "onStart")

    override fun onActivityPrePaused(activity: Activity) = lifecycleTiming.pre(activity)
    override fun onActivityPostPaused(activity: Activity) = lifecycleTiming.post(activity, "onPause")

    override fun onActivityPreStopped(activity: Activity) = lifecycleTiming.pre(activity)

    override fun onActivityPostStopped(activity: Activity) {
        lifecycleTiming.post(activity, "onStop")
        synchronized(lock) {
            if (!windows.remove(activity.window)) return
            activity.window.removeOnFrameMetricsAvailableListener(frameListener)
            if (windows.isEmpty() && !activity.isChangingConfigurations) watch(false)
        }
    }

    // The watchdog has no timed wait or queued main-thread heartbeat while backgrounded.
    private fun watch(active: Boolean) = synchronized(watchLock) {
        if (watching == active) return@synchronized
        watching = active
        if (!active) watchdog.mainResponsive()
        watchdog.foreground(active)
        if (!active) main.removeCallbacksAndMessages(heartbeatToken)
        if (active && watchdogThread == null) {
            watchdogThread = Thread({
                synchronized(watchLock) {
                    while (true) {
                        while (!watching) watchLock.wait()
                        watchdog.poll()
                        watchLock.wait(500)
                    }
                }
            }, "wayveil-hangs").apply { isDaemon = true; start() }
        }
        watchLock.notifyAll()
    }

    private fun performance() {
        val now = SystemClock.elapsedRealtime()
        val cpu = Process.getElapsedCpuTime()
        Telemetry.event("app.perf", attributes = frames.snapshot() + mapOf(
            "cpu_ms" to cpu - cpuAt,
            "interval_ms" to now - intervalAt,
            "java_heap_kb" to (Runtime.getRuntime().totalMemory() - Runtime.getRuntime().freeMemory()) / 1024,
            "native_heap_kb" to Debug.getNativeHeapAllocatedSize() / 1024))
        intervalAt = now
        cpuAt = cpu
    }

    override fun onActivityCreated(activity: Activity, state: Bundle?) = Unit
    override fun onActivityStarted(activity: Activity) = Unit
    override fun onActivityResumed(activity: Activity) = Unit
    override fun onActivityPaused(activity: Activity) = Unit
    override fun onActivityStopped(activity: Activity) = Unit
    override fun onActivitySaveInstanceState(activity: Activity, state: Bundle) = Unit
    override fun onActivityDestroyed(activity: Activity) = Unit
}

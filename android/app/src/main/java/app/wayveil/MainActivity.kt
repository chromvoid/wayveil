package app.wayveil

import android.Manifest
import android.app.Activity
import android.content.ClipboardManager
import android.content.Intent
import android.net.VpnService
import android.os.Build
import android.os.Bundle
import android.os.Process
import android.os.SystemClock
import android.view.ViewTreeObserver
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.SystemBarStyle
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.runtime.*
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.lifecycle.lifecycleScope
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.repeatOnLifecycle
import com.journeyapps.barcodescanner.ScanContract
import com.journeyapps.barcodescanner.ScanOptions
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

internal val Exception.routingMessageResource: Int
    get() = if (this is RoutingFailure) when (code) {
        "conflicting_entry" -> R.string.routing_conflicting_entry
        "duplicate_entry" -> R.string.routing_duplicate_entry
        "too_many_entries" -> R.string.routing_too_many_entries
        else -> R.string.routing_invalid_domain
    } else R.string.routing_save_failed

class MainActivity : ComponentActivity() {
    private val profiles get() = (application as WayveilApplication).profiles
    private val access get() = (application as WayveilApplication).access
    private val routing get() = (application as WayveilApplication).routing
    private val appUpdates get() = (application as WayveilApplication).appUpdates
    private var importing by mutableStateOf(false)
    private var importText by mutableStateOf("")
    private var error by mutableStateOf<String?>(null)
    private var consent by mutableStateOf(false)
    private var saving by mutableStateOf(false)
    private var overrides by mutableStateOf(RoutingOverrides())
    private var overridesDamaged by mutableStateOf(false)
    private var savingOverrides by mutableStateOf(false)
    private var vpnAppsOpen by mutableStateOf(false)
    private var vpnApps by mutableStateOf<List<VpnApp>?>(null)

    private val vpnPermission = registerForActivityResult(ActivityResultContracts.StartActivityForResult()) { result ->
        if (result.resultCode == Activity.RESULT_OK) WayveilVpnService.start(this)
        else {
            accessFailure(AccessFailure("vpn_permission_denied"), "vpn_permission")
            error = getString(R.string.permission_denied)
        }
    }
    private val notificationPermission = registerForActivityResult(ActivityResultContracts.RequestPermission()) { prepareVpn() }
    private val updateLauncher = registerForActivityResult(ActivityResultContracts.StartIntentSenderForResult()) {
        appUpdates.onFlowResult(it)
    }
    private val scanner = registerForActivityResult(ScanContract()) { result ->
        result.contents?.let { showImport(it) }
    }
    private val document = registerForActivityResult(ActivityResultContracts.OpenDocument()) { uri ->
        if (uri != null) lifecycleScope.launch {
            try {
                val text = withContext(Dispatchers.IO) {
                    contentResolver.openInputStream(uri)!!.bufferedReader().use { reader ->
                        val result = StringBuilder()
                        val buffer = CharArray(4096)
                        while (true) {
                            val count = reader.read(buffer)
                            if (count == -1) break
                            result.append(buffer, 0, count)
                            require(result.length <= ConnectionProfile.MAX_LENGTH)
                        }
                        result.toString()
                    }
                }
                showImport(text)
            } catch (failure: Exception) {
                accessFailure(failure, "import_file")
                error = getString(R.string.read_failed)
            }
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        val coldStart = SystemClock.uptimeMillis() - Process.getStartUptimeMillis() <= 5_000
        super.onCreate(savedInstanceState)
        enableEdgeToEdge(
            statusBarStyle = SystemBarStyle.dark(android.graphics.Color.TRANSPARENT),
            navigationBarStyle = SystemBarStyle.dark(android.graphics.Color.TRANSPARENT),
        )
        if (profiles.loadFailed) error = getString(R.string.load_failed)
        overrides = routing.overrides()
        overridesDamaged = routing.overridesError != null
        handleIntent(intent, restored = savedInstanceState != null)
        lifecycleScope.launch {
            repeatOnLifecycle(Lifecycle.State.STARTED) {
                while (true) {
                    if (profiles.access.value != null) refreshCatalog()
                    delay(when {
                        access.state.value.catalog?.nodes?.any { it.ready } == true -> 60_000
                        profiles.access.value != null -> 5_000
                        else -> 15_000
                    })
                }
            }
        }
        setContent {
            val profile by profiles.profile.collectAsStateWithLifecycle()
            val status by WayveilVpnService.status.collectAsStateWithLifecycle()
            val metrics by WayveilVpnService.metrics.collectAsStateWithLifecycle()
            val traffic by profiles.traffic.collectAsStateWithLifecycle()
            val credentials by profiles.access.collectAsStateWithLifecycle()
            val catalog by access.state.collectAsStateWithLifecycle()
            val appUpdateState by appUpdates.state.collectAsStateWithLifecycle()
            val autoUpdateHint by appUpdates.autoUpdateHint.collectAsStateWithLifecycle()
            val selectedVpnApps by profiles.selectedVpnApps.collectAsStateWithLifecycle()
            val vpnAppIconSize = with(LocalDensity.current) { 40.dp.roundToPx() }
            LaunchedEffect(vpnAppsOpen, vpnAppIconSize) {
                if (vpnAppsOpen) {
                    val apps = withContext(Dispatchers.IO) { profiles.loadVpnApps(vpnAppIconSize) }
                    if (vpnAppsOpen) vpnApps = apps
                }
            }
            WayveilTheme {
                WayveilScreen(profile, status, error, credentials, catalog, metrics, traffic,
                    overrides = overrides, overridesDamaged = overridesDamaged, savingOverrides = savingOverrides,
                    vpnApps = vpnApps, selectedVpnApps = selectedVpnApps, vpnAppsOpen = vpnAppsOpen,
                    onOpenVpnApps = { vpnAppsOpen = true },
                    onDismissVpnApps = { vpnAppsOpen = false; vpnApps = null }, onSelectVpnApp = profiles::selectVpnApp,
                    appUpdateState = appUpdateState,
                    onAppUpdate = {
                        when (appUpdateState) {
                            AppUpdateState.Available -> appUpdates.download(updateLauncher)
                            AppUpdateState.Downloaded -> appUpdates.complete()
                            AppUpdateState.StoreOnly, AppUpdateState.Failed -> openPlayStore(this)
                            else -> Unit
                        }
                    },
                    autoUpdateHint = autoUpdateHint,
                    onOpenPlayStore = {
                        uiAction("open_play_store", mapOf("ui.context" to "auto_update_hint"))
                        openPlayStore(this)
                    },
                    onAddException = { input, direct -> updateRoutingOverrides { add(input, direct) } },
                    onRemoveException = { domain, direct -> updateRoutingOverrides { remove(domain, direct) } },
                    onConnect = {
                        uiAction(if (status.running) "disconnect" else "connect")
                        if (status.running) WayveilVpnService.stop(this)
                        else connect()
                    },
                    onPaste = {
                        val clip = getSystemService(ClipboardManager::class.java).primaryClip
                        val text = clip?.takeIf { it.itemCount > 0 }?.getItemAt(0)?.coerceToText(this)?.toString()?.trim()
                        if (text.isNullOrEmpty()) error = getString(R.string.clipboard_empty) else showImport(text)
                    },
                    onScan = ::scanProfile,
                    onFile = ::openProfileFile,
                    onRemove = {
                        if (credentials == null) profiles.remove()
                        else lifecycleScope.launch {
                            try { access.remove() }
                            catch (failure: AccessFailure) {
                                accessFailure(failure, "remove_profile")
                                error = getString(failure.messageResource)
                            }
                            catch (failure: CancellationException) { throw failure }
                            catch (failure: Exception) {
                                accessFailure(failure, "remove_profile")
                                error = getString(R.string.save_failed)
                            }
                        }
                    },
                    onRefresh = { lifecycleScope.launch { refreshCatalog() } },
                    onSelectNode = { id -> lifecycleScope.launch {
                        uiAction("select_node", mapOf("node.id" to id))
                        try { access.select(id) }
                        catch (failure: CancellationException) { throw failure }
                        catch (failure: Exception) {
                            accessFailure(failure, "select_node")
                            error = getString(R.string.save_failed)
                        }
                    } },
                    onDismissError = { error = null; access.clearError(); WayveilVpnService.clearError() })
                if (importing) ImportDialog(importText, saving, error,
                    onText = { importText = it; error = null },
                    onDismiss = { importing = false; importText = ""; error = null },
                    onConfirm = { importProfile() },
                    onFile = ::openProfileFile,
                    onScan = ::scanProfile)
                if (consent) ConsentDialog(
                    onDismiss = { consent = false },
                    onAgree = {
                        uiAction("consent_accept")
                        consent = false; profiles.grantConsent(); requestVpn()
                    })
            }
        }
        if (coldStart) window.decorView.viewTreeObserver.addOnPreDrawListener(object : ViewTreeObserver.OnPreDrawListener {
            override fun onPreDraw(): Boolean {
                window.decorView.viewTreeObserver.removeOnPreDrawListener(this)
                Telemetry.firstFrame(SystemClock.uptimeMillis() - Process.getStartUptimeMillis())
                return true
            }
        })
    }

    override fun onNewIntent(intent: Intent) { super.onNewIntent(intent); handleIntent(intent, restored = false) }

    private suspend fun updateRoutingOverrides(update: RoutingRulesStore.() -> Unit): Int? {
        // A second tap can be queued before the disabled button recomposes; drop it instead of reporting a duplicate.
        if (savingOverrides) return null
        savingOverrides = true
        return try {
            overrides = withContext(Dispatchers.IO) {
                routing.update()
                routing.overrides()
            }
            overridesDamaged = routing.overridesError != null
            null
        } catch (failure: CancellationException) { throw failure }
        catch (failure: Exception) {
            accessFailure(failure, "routing_overrides")
            failure.routingMessageResource
        }
        finally { savingOverrides = false }
    }

    private fun handleIntent(value: Intent, restored: Boolean) {
        when (value.action) {
            // Run with the activity already open:
            // adb shell am start -n com.chromvoid.wayveil/app.wayveil.MainActivity -a app.wayveil.DEBUG_HANG
            "app.wayveil.DEBUG_HANG" -> if (BuildConfig.DEBUG) Thread.sleep(3000)
            ACTION_CONNECT -> if (!restored && (value.flags and Intent.FLAG_ACTIVITY_LAUNCHED_FROM_HISTORY) == 0 &&
                !WayveilVpnService.status.value.running &&
                (profiles.profile.value != null || profiles.access.value != null)) connect()
            Intent.ACTION_VIEW -> value.dataString?.let(::showImport)
            Intent.ACTION_SEND -> value.getStringExtra(Intent.EXTRA_TEXT)?.let(::showImport)
        }
        value.action = null
        value.data = null
        value.removeExtra(Intent.EXTRA_TEXT)
    }

    private fun scanProfile() {
        scanner.launch(ScanOptions().setDesiredBarcodeFormats(ScanOptions.QR_CODE)
            .setPrompt(getString(R.string.scan_prompt)).setBeepEnabled(false).setOrientationLocked(false))
    }

    private fun openProfileFile() = document.launch(arrayOf("application/json", "text/*", "application/octet-stream"))

    private fun showImport(text: String) {
        if (WayveilVpnService.status.value.running) { error = getString(R.string.disconnect_first); return }
        importText = text.take(ConnectionProfile.MAX_LENGTH + 1)
        importing = true
        error = null
    }

    private fun importProfile() {
        if (saving) return
        lifecycleScope.launch {
            saving = true
            val activating = Invitation.isLink(importText)
            if (!activating) uiAction("import_profile")
            val started = SystemClock.elapsedRealtime()
            var result = "failed"
            try {
                if (activating) access.activate(importText)
                else {
                    if (profiles.access.value != null) throw AccessFailure("already_activated")
                    val profile = ConnectionProfile.parse(importText)
                    withContext(Dispatchers.IO) { profiles.save(profile) }
                }
                importText = ""; importing = false; error = null
                result = "success"
            } catch (failure: AccessFailure) {
                accessFailure(failure, if (activating) "activate" else "import_profile")
                error = getString(failure.messageResource)
                if (profiles.access.value?.device?.isNotEmpty() == true) { importText = ""; importing = false }
            } catch (failure: ProfileError) {
                accessFailure(failure, "import_profile")
                error = failure.message
            } catch (failure: CancellationException) {
                result = "cancelled"
                throw failure
            } catch (failure: Exception) {
                accessFailure(failure, if (activating) "activate" else "import_profile")
                error = getString(R.string.save_failed)
            } finally {
                if (activating) uiAction("activate", mapOf("result" to result, "duration_ms" to SystemClock.elapsedRealtime() - started))
                saving = false
            }
        }
    }

    private suspend fun refreshCatalog() {
        try { access.refresh() }
        catch (failure: AccessFailure) { accessFailure(failure, "refresh_catalog") }
    }

    private fun uiAction(action: String, attributes: Map<String, Any?> = emptyMap()) {
        Telemetry.event("ui.action", attributes = mapOf("action" to action) + attributes)
    }

    private fun connect() {
        lifecycleScope.launch {
            withContext(Dispatchers.IO) { profiles.refreshVpnApps() }
            if (profiles.selectedVpnApps.value.isEmpty()) {
                error = getString(R.string.vpn_apps_required)
                vpnAppsOpen = true
                return@launch
            }
            if (error == getString(R.string.vpn_apps_required)) error = null
            if (!profiles.consentGranted()) consent = true
            else requestVpn()
        }
    }

    private fun requestVpn() {
        if (Build.VERSION.SDK_INT >= 33 && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != android.content.pm.PackageManager.PERMISSION_GRANTED) {
            notificationPermission.launch(Manifest.permission.POST_NOTIFICATIONS)
        } else prepareVpn()
    }

    private fun prepareVpn() {
        val permission = VpnService.prepare(this)
        if (permission != null) vpnPermission.launch(permission) else WayveilVpnService.start(this)
    }

    companion object {
        const val ACTION_CONNECT = "app.wayveil.CONNECT"
    }
}

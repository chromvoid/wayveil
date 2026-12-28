package app.wayveil

import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.AtomicFile
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.graphics.asImageBitmap
import androidx.core.content.edit
import androidx.core.graphics.drawable.toBitmap
import java.io.File
import java.security.KeyStore
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonObject

data class VpnApp(val packageName: String, val label: String, val icon: ImageBitmap)

class ProfileStore(private val context: Context) {
    private val file = AtomicFile(File(context.noBackupFilesDir, "profile.enc"))
    private val accessFile = AtomicFile(File(context.noBackupFilesDir, "access.enc"))
    private val entryFile = AtomicFile(File(context.noBackupFilesDir, "entry-pool.enc"))
    private val catalogFile = AtomicFile(File(context.noBackupFilesDir, "catalog.enc"))
    private val preferences = context.getSharedPreferences("settings", Context.MODE_PRIVATE)
    private var vpnAppsSelection: VpnAppsSelection? = if (preferences.contains("vpn_apps")) {
        VpnAppsSelection(preferences.getStringSet("vpn_apps", emptySet()).orEmpty().toSet(),
            preferences.getStringSet("vpn_apps_deselected_defaults", emptySet()).orEmpty().toSet())
    } else null
    private var installedVpnPackages: Set<String>? = null
    private val savedVpnApps = MutableStateFlow<Set<String>>(vpnAppsSelection?.selected.orEmpty().filterTo(mutableSetOf()) {
        VpnApps.selectable(it, context.packageName)
    })
    val selectedVpnApps = savedVpnApps.asStateFlow()
    private val trafficPreferences = context.getSharedPreferences("traffic", Context.MODE_PRIVATE)
    private val savedTraffic = MutableStateFlow(TrafficTotals(
        since = trafficPreferences.getLong("since", 0),
        month = trafficPreferences.getString("month", "").orEmpty(),
        rxBytes = trafficPreferences.getLong("rx", 0),
        txBytes = trafficPreferences.getLong("tx", 0),
        monthRxBytes = trafficPreferences.getLong("month_rx", 0),
        monthTxBytes = trafficPreferences.getLong("month_tx", 0),
    ).inMonth(System.currentTimeMillis()))
    val traffic = savedTraffic.asStateFlow()
    private val savedProfile = MutableStateFlow<ConnectionProfile?>(null)
    val profile = savedProfile.asStateFlow()
    private val savedAccess = MutableStateFlow<DeviceAccess?>(null)
    val access = savedAccess.asStateFlow()
    var loadFailed = false
        private set

    init {
        if (file.baseFile.exists()) {
            try {
                savedProfile.value = ConnectionProfile.parse(readEncrypted(file))
            } catch (_: Exception) {
                loadFailed = true
            }
        }
        if (accessFile.baseFile.exists()) {
            try { savedAccess.value = DeviceAccess.parse(readEncrypted(accessFile)) }
            catch (_: Exception) { loadFailed = true }
        }
    }

    fun save(profile: ConnectionProfile) {
        writeEncrypted(file, profile.toJson())
        loadFailed = false
        savedProfile.value = profile
    }

    fun saveAccess(access: DeviceAccess) {
        writeEncrypted(accessFile, access.toJson())
        loadFailed = false
        savedAccess.value = access
    }

    fun removeAccess() {
        accessFile.delete()
        removeCatalog()
        savedAccess.value = null
    }

    fun saveCatalog(text: String) { writeEncrypted(catalogFile, text) }

    fun loadCatalog(): NodeCatalog? = try {
        NodeCatalog.parse(Json.parseToJsonElement(readEncrypted(catalogFile)).jsonObject)
            .takeIf { it.device.isNotEmpty() && it.device == savedAccess.value?.device }
    } catch (_: Exception) { null }

    internal fun entryPool(device: String): JsonObject? {
        if (!entryFile.baseFile.exists()) return null
        return try { Json.parseToJsonElement(readEncrypted(entryFile)).jsonObject.validEntryPool(device) }
        catch (_: Exception) { null }
    }

    internal fun saveEntryPool(pool: JsonObject?) {
        if (pool == null) entryFile.delete() else writeEncrypted(entryFile, pool.toString())
    }

    fun removeCatalog() {
        saveEntryPool(null)
        catalogFile.delete()
    }

    internal fun readEncrypted(source: AtomicFile): String {
        val bytes = source.readFully()
        require(bytes.size in 29..(ConnectionProfile.MAX_LENGTH * 4 + 28))
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.DECRYPT_MODE, key(), GCMParameterSpec(128, bytes.copyOfRange(0, 12)))
        return String(cipher.doFinal(bytes.copyOfRange(12, bytes.size)), Charsets.UTF_8)
    }

    internal fun writeEncrypted(target: AtomicFile, text: String) {
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.ENCRYPT_MODE, key())
        val output = target.startWrite()
        try {
            output.write(cipher.iv + cipher.doFinal(text.toByteArray(Charsets.UTF_8)))
            target.finishWrite(output)
        } catch (error: Exception) {
            target.failWrite(output)
            throw error
        }
    }

    fun remove() {
        file.delete()
        savedProfile.value = null
        loadFailed = false
    }

    fun consentGranted() = preferences.getBoolean("vpn_consent", false)
    fun grantConsent() { preferences.edit().putBoolean("vpn_consent", true).apply() }

    @Synchronized fun refreshVpnApps() {
        val intent = Intent(Intent.ACTION_MAIN).addCategory(Intent.CATEGORY_LAUNCHER)
        val packages = context.packageManager.queryIntentActivities(intent, 0)
            .map { it.activityInfo.packageName }
            .filterTo(mutableSetOf()) { VpnApps.selectable(it, context.packageName) }
        installedVpnPackages = packages
        val selection = VpnApps.reconcile(vpnAppsSelection, packages, context.packageName)
        saveVpnApps(selection)
    }

    fun loadVpnApps(sizePx: Int): List<VpnApp> {
        val packages = synchronized(this) {
            refreshVpnApps()
            installedVpnPackages.orEmpty()
        }
        val manager = context.packageManager
        return packages.mapNotNull { packageName ->
            try {
                val info = manager.getApplicationInfo(packageName, 0)
                VpnApp(packageName, manager.getApplicationLabel(info).toString(),
                    manager.getApplicationIcon(info).toBitmap(sizePx, sizePx).asImageBitmap())
            } catch (_: PackageManager.NameNotFoundException) { null }
        }
    }

    @Synchronized fun selectVpnApp(packageName: String, selected: Boolean) {
        if (installedVpnPackages == null) refreshVpnApps()
        val packages = installedVpnPackages.orEmpty()
        if (packageName !in packages) return
        val selection = VpnApps.reconcile(vpnAppsSelection, packages, context.packageName)
        saveVpnApps(VpnApps.select(selection, packageName, selected, context.packageName))
    }

    private fun saveVpnApps(selection: VpnAppsSelection) {
        if (selection != vpnAppsSelection) preferences.edit {
            putStringSet("vpn_apps", selection.selected.toSet())
            putStringSet("vpn_apps_deselected_defaults", selection.deselectedDefaults.toSet())
        }
        vpnAppsSelection = selection
        savedVpnApps.value = selection.selected.intersect(installedVpnPackages.orEmpty())
    }

    internal fun updateTraffic(totals: TrafficTotals, persist: Boolean) {
        savedTraffic.value = totals
        if (persist) trafficPreferences.edit {
            putLong("since", totals.since).putString("month", totals.month)
            putLong("rx", totals.rxBytes).putLong("tx", totals.txBytes)
            putLong("month_rx", totals.monthRxBytes).putLong("month_tx", totals.monthTxBytes)
        }
    }

    private fun key(): SecretKey {
        val store = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        (store.getKey("wayveil.profile", null) as? SecretKey)?.let { return it }
        return KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore").apply {
            init(KeyGenParameterSpec.Builder("wayveil.profile", KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT)
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setKeySize(256).build())
        }.generateKey()
    }
}

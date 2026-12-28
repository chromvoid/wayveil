package app.wayveil

import com.google.android.play.core.install.model.InstallStatus
import com.google.android.play.core.install.model.UpdateAvailability
import org.junit.Assert.assertEquals
import org.junit.Test

class AppUpdatesTest {
    private val states = listOf(AppUpdateState.None, AppUpdateState.Available,
        AppUpdateState.StoreOnly, AppUpdateState.Pending, AppUpdateState.Downloading(0.5f),
        AppUpdateState.Downloaded, AppUpdateState.Installing, AppUpdateState.Failed)

    @Test fun availabilityFallsBackToPlayWhenFlexibleUpdatesAreNotAllowed() {
        assertEquals(AppUpdateState.None, appUpdateState(UpdateAvailability.UPDATE_NOT_AVAILABLE, InstallStatus.UNKNOWN, 0, 0, true))
        assertEquals(AppUpdateState.Available, appUpdateState(UpdateAvailability.UPDATE_AVAILABLE, InstallStatus.UNKNOWN, 0, 0, true))
        assertEquals(AppUpdateState.StoreOnly, appUpdateState(UpdateAvailability.UPDATE_AVAILABLE, InstallStatus.UNKNOWN, 0, 0, false))
    }

    @Test fun ongoingDownloadsAndReadyUpdatesSurviveAnAvailabilityChange() {
        assertEquals(AppUpdateState.Downloading(0.42f), appUpdateState(UpdateAvailability.UPDATE_NOT_AVAILABLE, InstallStatus.DOWNLOADING, 42, 100, false))
        assertEquals(AppUpdateState.Downloading(null), appUpdateState(UpdateAvailability.UPDATE_NOT_AVAILABLE, InstallStatus.DOWNLOADING, 42, 0, false))
        assertEquals(AppUpdateState.Pending, appUpdateState(UpdateAvailability.UPDATE_NOT_AVAILABLE, InstallStatus.PENDING, 0, 100, false))
        assertEquals(AppUpdateState.Downloaded, appUpdateState(UpdateAvailability.UPDATE_NOT_AVAILABLE, InstallStatus.DOWNLOADED, 100, 100, false))
        assertEquals(AppUpdateState.Installing, appUpdateState(UpdateAvailability.UPDATE_NOT_AVAILABLE, InstallStatus.INSTALLING, 100, 100, false))
    }

    @Test fun failedUpdatesOfferPlayAndCanceledUpdatesCanBeStartedAgain() {
        assertEquals(AppUpdateState.Failed, appUpdateState(UpdateAvailability.UPDATE_AVAILABLE, InstallStatus.FAILED, 0, 0, true))
        assertEquals(AppUpdateState.Available, appUpdateState(UpdateAvailability.UPDATE_AVAILABLE, InstallStatus.CANCELED, 0, 0, true))
        assertEquals(AppUpdateState.None, appUpdateState(UpdateAvailability.UPDATE_NOT_AVAILABLE, InstallStatus.FAILED, 0, 0, true))
    }

    @Test fun quietInstallationRequiresABackgroundDownloadAndAnIdleVpnOrScreen() {
        val allowed = setOf(Triple(false, false, false), Triple(false, false, true), Triple(false, true, false))
        for (state in states) for (foreground in listOf(false, true)) {
            for (vpnRunning in listOf(false, true)) for (interactive in listOf(false, true)) {
                val expected = state == AppUpdateState.Downloaded && Triple(foreground, vpnRunning, interactive) in allowed
                assertEquals("state=$state, foreground=$foreground, vpn=$vpnRunning, screen=$interactive",
                    expected, shouldInstallAppUpdate(state, foreground, vpnRunning, interactive))
            }
        }
    }

    @Test fun autoUpdateHintRequiresAStaleAvailableUpdateOutsideTheDownloadFlow() {
        for (availability in listOf(UpdateAvailability.UPDATE_AVAILABLE, UpdateAvailability.UPDATE_NOT_AVAILABLE)) {
            for (staleness in listOf(null, 2, 3, 10)) for (state in states) {
                val expected = availability == UpdateAvailability.UPDATE_AVAILABLE && staleness in listOf(3, 10) &&
                    state in listOf(AppUpdateState.StoreOnly, AppUpdateState.Available)
                assertEquals("availability=$availability, staleness=$staleness, state=$state",
                    expected, shouldShowAutoUpdateHint(availability, staleness, state))
            }
        }
    }
}

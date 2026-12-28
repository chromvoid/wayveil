package app.wayveil.desktop

import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.runtime.withFrameNanos
import androidx.compose.ui.graphics.painter.BitmapPainter
import androidx.compose.ui.graphics.toComposeImageBitmap
import androidx.compose.ui.unit.DpSize
import androidx.compose.ui.unit.dp
import androidx.compose.ui.awt.ComposeWindow
import androidx.compose.ui.window.ApplicationScope
import androidx.compose.ui.window.Window
import androidx.compose.ui.window.application
import androidx.compose.ui.window.rememberWindowState
import java.awt.Desktop
import java.awt.Dimension
import java.awt.FileDialog
import java.io.File
import java.net.URI
import java.nio.file.Path

/** The socket the window talks to: the first argument, else WAYVEIL_SOCKET, else the service's default. */
fun socketPath(args: Array<String>, environment: Map<String, String> = System.getenv()): Path =
    Path.of(args.firstOrNull()?.takeIf { it.isNotBlank() } ?: environment["WAYVEIL_SOCKET"]?.takeIf { it.isNotBlank() } ?: DEFAULT_SOCKET)

fun main(args: Array<String>) = runWayveil(socketPath(args))

/** Opens the Wayveil window on [socket] and returns when it is closed. */
fun runWayveil(socket: Path, onWindow: (ComposeWindow) -> Unit = {}) {
    // The window is dark, so on a Mac its title bar is too; Linux window managers draw their own.
    System.setProperty("apple.awt.application.appearance", "NSAppearanceNameDarkAqua")
    application { WayveilWindow(socket, onWindow) }
}

@Composable
private fun ApplicationScope.WayveilWindow(socket: Path, onWindow: (ComposeWindow) -> Unit) {
    val strings = remember { Strings.forLocale() }
    val icon = remember {
        val bytes = (Strings::class.java.getResourceAsStream("/icon/wayveil.png") ?: error("Missing icon")).use { it.readBytes() }
        BitmapPainter(org.jetbrains.skia.Image.makeFromEncoded(bytes).toComposeImageBitmap())
    }
    val windowState = rememberWindowState(size = DpSize(440.dp, 780.dp))
    Window(onCloseRequest = ::exitApplication, state = windowState, title = strings[Str.app_name], icon = icon) {
        LaunchedEffect(Unit) {
            window.minimumSize = Dimension(380, 560)
            onWindow(window)
        }
        var portalAnimates by remember { mutableStateOf(true) }
        LaunchedEffect(Unit) {
            // Skiko settles on its renderer while drawing the first frames, falling back to software without a GPU.
            repeat(2) { withFrameNanos { } }
            portalAnimates = portalAnimates(window.renderApi)
        }
        val scope = rememberCoroutineScope()
        val client = remember { ServiceClient(socket, scope).start() }
        DisposableEffect(client) { onDispose { client.close() } }
        val controller = remember { WayveilController(client, strings, scope) }
        val link by client.link.collectAsState()
        LaunchedEffect(client) {
            var connected = false
            client.link.collect {
                val ready = it is ServiceLink.Ready
                if (it is ServiceLink.Ready) controller.onState(it.state)
                if (ready && !connected) controller.onConnected()
                connected = ready
            }
        }
        val model = present(link, controller.error, controller.dismissed, strings)
        val visible = !windowState.isMinimized
        CompositionLocalProvider(LocalStrings provides strings, LocalPortalAnimates provides portalAnimates) {
            WayveilTheme {
                WayveilScreen(controller, model, visible,
                    pickFile = {
                        val dialog = FileDialog(window, strings[Str.open_file], FileDialog.LOAD)
                        dialog.isVisible = true
                        dialog.file?.let { File(dialog.directory, it) }
                    },
                    openLink = ::openLink)
            }
        }
    }
}

/** Opens [url] in the browser; Linux desktops without the AWT browse action get xdg-open. */
private fun openLink(url: String) {
    try {
        if (Desktop.isDesktopSupported() && Desktop.getDesktop().isSupported(Desktop.Action.BROWSE)) {
            Desktop.getDesktop().browse(URI(url))
            return
        }
    } catch (_: Exception) { }
    try { ProcessBuilder("xdg-open", url).start() } catch (_: Exception) { }
}

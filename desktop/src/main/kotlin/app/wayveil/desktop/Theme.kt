package app.wayveil.desktop

import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.darkColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.SolidColor
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.graphics.vector.addPathNodes
import androidx.compose.ui.unit.dp
import javax.xml.parsers.DocumentBuilderFactory
import org.w3c.dom.Element

// The palette of android/app/src/main/java/app/wayveil/WayveilScreen.kt (docs/brand/README.md).
val Cyan = Color(0xFF84D5FF)
val Background = Color(0xFF0B0D10)
val Panel = Color(0xFF141B22)
val Muted = Color(0xFFA5B4C2)
val PageTop = Color(0xFF0E2D3B)

@Composable
fun WayveilTheme(content: @Composable () -> Unit) {
    MaterialTheme(colorScheme = darkColorScheme(
        primary = Cyan, onPrimary = Color(0xFF072C3C), background = Background,
        surface = Panel, surfaceVariant = Color(0xFF1E2933), onSurface = Color(0xFFEDF3F8),
        onSurfaceVariant = Muted, outline = Color(0xFF2C3B47), error = Color(0xFFFFB4AB),
    ), content = content)
}

/** A single-colour Android vector drawable, read from the resources the build copies from the Android app. */
class VectorDrawable(val width: Float, val height: Float, val paths: List<PathEntry>) {
    class PathEntry(val data: String)

    fun toImageVector(name: String): ImageVector = ImageVector.Builder(name, 24.dp, 24.dp, width, height).apply {
        paths.forEach { addPath(addPathNodes(it.data), fill = SolidColor(Color.White)) }
    }.build()

    companion object {
        fun load(resource: String): VectorDrawable {
            val stream = VectorDrawable::class.java.getResourceAsStream(resource) ?: error("Missing resource $resource")
            val document = stream.use {
                DocumentBuilderFactory.newInstance().apply {
                    setFeature("http://apache.org/xml/features/disallow-doctype-decl", true)
                }.newDocumentBuilder().parse(it)
            }
            val root = document.documentElement
            val paths = document.getElementsByTagName("path")
            return VectorDrawable(
                root.getAttribute("android:viewportWidth").toFloat(),
                root.getAttribute("android:viewportHeight").toFloat(),
                (0 until paths.length).map { PathEntry((paths.item(it) as Element).getAttribute("android:pathData")) },
            )
        }
    }
}

private fun material(name: String, data: String) = VectorDrawable(24f, 24f, listOf(VectorDrawable.PathEntry(data))).toImageVector(name)

/** The Android drawables and the Material icons the Android screen uses. */
object Icons {
    val Server = VectorDrawable.load("/drawable/ic_server.xml").toImageVector("server")
    val Route = VectorDrawable.load("/drawable/ic_route.xml").toImageVector("route")
    val Stats = VectorDrawable.load("/drawable/ic_stats.xml").toImageVector("stats")
    val Paste = VectorDrawable.load("/drawable/ic_paste.xml").toImageVector("paste")
    val File = VectorDrawable.load("/drawable/ic_file.xml").toImageVector("file")
    val Portal = VectorDrawable.load("/drawable/ic_portal.xml").toImageVector("portal")
    // Material Icons (Apache License 2.0): Close, Check, Delete and KeyboardArrowRight.
    val Settings = material("settings", "M10,2h4l.6,2.5 2,.85 2.2,-1.4 2.8,2.8 -1.4,2.2 .8,2 2,.5v3.1l-2,.5 -.8,2 1.4,2.2 -2.8,2.8 -2.2,-1.4 -2,.85 -.6,2.5h-4l-.6,-2.5 -2,-.85 -2.2,1.4 -2.8,-2.8 1.4,-2.2 -.8,-2 -2,-.5v-3.1l2,-.5 .8,-2 -1.4,-2.2 2.8,-2.8 2.2,1.4 2,-.85zM12,9.3a3.7,3.7 0,1 0,0 7.4a3.7,3.7 0,1 0,0 -7.4z")
    val Close = material("close", "M19,6.41L17.59,5 12,10.59 6.41,5 5,6.41 10.59,12 5,17.59 6.41,19 12,13.41 17.59,19 19,17.59 13.41,12z")
    val Check = material("check", "M9,16.17L4.83,12l-1.42,1.41L9,19 21,7l-1.41,-1.41z")
    val Delete = material("delete", "M6,19c0,1.1 0.9,2 2,2h8c1.1,0 2,-0.9 2,-2V7H6v12zM19,4h-3.5l-1,-1h-5l-1,1H5v2h14V4z")
    val ArrowRight = material("arrow_right", "M8.59,16.59L13.17,12 8.59,7.41 10,6l6,6 -6,6 -1.41,-1.41z")
}

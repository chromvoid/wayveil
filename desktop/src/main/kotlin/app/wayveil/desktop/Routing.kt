package app.wayveil.desktop

import java.net.IDN
import java.net.URI
import java.util.Locale

class RoutingFailure(val code: String) : Exception(code)

/**
 * The personal exceptions as `set_overrides` takes them. The service stores whole lists of normalised domains,
 * so the window turns what the person typed into a domain first, as RoutingOverrides on Android does.
 */
data class RoutingOverrides(val direct: List<String> = emptyList(), val proxy: List<String> = emptyList()) {
    val count get() = direct.size + proxy.size

    fun add(input: String, direct: Boolean): RoutingOverrides {
        val name = normalizeRoutingInput(input)
        val selected = if (direct) this.direct else proxy
        val other = if (direct) proxy else this.direct
        if (name in other) throw RoutingFailure("conflicting_entry")
        if (name in selected) throw RoutingFailure("duplicate_entry")
        if (selected.size >= 500) throw RoutingFailure("too_many_entries")
        return if (direct) copy(direct = selected + name) else copy(proxy = selected + name)
    }

    fun remove(domain: String, direct: Boolean): RoutingOverrides =
        if (direct) copy(direct = this.direct - domain) else copy(proxy = proxy - domain)
}

private val label = Regex("[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?")

/** RoutingRules.normalizeInput on Android and routing.NormalizeInput in the service. */
fun normalizeRoutingInput(text: String): String {
    try {
        val input = text.trim()
        val uri = URI(if (input.contains("://")) input else "https://$input")
        val authority = uri.rawAuthority ?: throw RoutingFailure("invalid_domain")
        if (uri.scheme.isNullOrEmpty() || authority.contains('@') || authority.contains('%')) throw RoutingFailure("invalid_domain")
        val parts = authority.split(':')
        if (parts.size > 2 || parts.size == 2 && parts[1].toIntOrNull()?.let { it in 1..65535 } != true) throw RoutingFailure("invalid_domain")
        val host = parts[0].lowercase(Locale.ROOT).removePrefix("www.")
        val ascii = IDN.toASCII(host, IDN.USE_STD3_ASCII_RULES).lowercase(Locale.ROOT)
        validateDomain(ascii)
        return ascii
    } catch (failure: RoutingFailure) {
        throw if (failure.code == "tld_not_allowed") failure else RoutingFailure("invalid_domain")
    } catch (_: Exception) {
        throw RoutingFailure("invalid_domain")
    }
}

private fun validateDomain(name: String) {
    if (name.length !in 1..253) throw RoutingFailure("invalid_domain")
    val labels = name.split('.')
    if (labels.any { !label.matches(it) }) throw RoutingFailure("invalid_domain")
    if (labels.size == 4 && labels.all { part -> part.toIntOrNull()?.let { it in 0..255 && part == it.toString() } == true }) {
        throw RoutingFailure("invalid_domain")
    }
    // A personal exception cannot be a whole top-level domain.
    if (labels.size == 1) throw RoutingFailure("tld_not_allowed")
}

/** A domain as people read it: .xn--p1ai shows as .рф. */
fun displayDomain(name: String): String = try { IDN.toUnicode(name) } catch (_: Exception) { name }

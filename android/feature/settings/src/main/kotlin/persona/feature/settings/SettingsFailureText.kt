package persona.feature.settings

import kotlinx.serialization.SerializationException
import persona.core.designsystem.UiText
import persona.core.designsystem.failureReasonText
import persona.core.hub.HubError
import persona.core.hub.HubFailure
import java.io.IOException

/**
 * Classifies a failure by its actual type: an explicit hub refusal keeps the hub's own words, a network/IO
 * failure gets the localized connectivity reason (even when its message is blank), and every other technical
 * exception falls back to the caller's localized sentence instead of leaking its message to the page.
 */
internal fun settingsFailureReasonText(error: Throwable, fallback: UiText): UiText {
    val chain = generateSequence(error) { it.cause }.take(16).toList()
    val hub = chain.filterIsInstance<HubFailure>().firstOrNull()
    if (hub != null) {
        val explicit = hub.userMessage?.takeIf { it.isNotBlank() }
            ?: hub.message.takeIf {
                hub.status in 400..499 && it.isNotBlank() && !it.startsWith("HTTP ") && it != hub.kind.name
            }
        if (explicit != null) return UiText.Plain(explicit)
        return when (hub.kind) {
            HubError.NoNetwork, HubError.AddressNotFound, HubError.ConnectionRefused,
            HubError.Unreachable, HubError.Timeout, HubError.Transport ->
                UiText.Res(persona.core.designsystem.R.string.designsystem_reason_unreachable)
            HubError.RateLimited, HubError.Server, HubError.Protocol ->
                UiText.Res(persona.core.designsystem.R.string.designsystem_reason_unknown)
            else -> fallback
        }
    }
    if (error is IOException) {
        // failureReasonText turns IOException (including a blank SocketTimeoutException) into its localized
        // connectivity/typed reason; it never falls back to a raw exception message for an IOException.
        return failureReasonText(error)
    }
    if (error is SerializationException) {
        return UiText.Res(persona.core.designsystem.R.string.designsystem_reason_unreadable)
    }
    return fallback
}

package persona.feature.settings

import android.app.Activity
import android.content.ActivityNotFoundException
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Bundle
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.remember
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalUriHandler
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.TimeoutCancellationException
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import persona.core.contracts.api.BindPrompt
import persona.core.contracts.api.ExtensionAuth
import persona.core.designsystem.failureReasonText
import java.io.BufferedInputStream
import java.io.IOException
import java.net.InetAddress
import java.net.ServerSocket
import java.net.Socket
import java.net.SocketTimeoutException
import java.net.URLDecoder
import java.nio.charset.StandardCharsets
import java.security.MessageDigest
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicReference
import kotlin.coroutines.coroutineContext

/**
 * Generic loopback OAuth client flow for any extension that declares `loopback_oauth` in `manifest.auth.flows`.
 *
 * Binds an ephemeral `127.0.0.1` HTTP server only while waiting for the OAuth provider redirect, verifies `state`
 * locally in constant time, returns a static minimal HTML page with `Content-Security-Policy: default-src 'none'`
 * (zero user/query input reflection), always releases the socket on completion/cancellation/timeout, and submits
 * `code` and `state` back to `auth.step`.
 */
internal object ExtensionLoopbackOAuth {
    const val DEFAULT_TIMEOUT_MS: Long = 180_000L
    const val CALLBACK_PATH: String = "/callback"
    const val CSP_HEADER: String = "default-src 'none'"
    private const val CUSTOM_TABS_SESSION_EXTRA: String = "android.support.customtabs.extra.SESSION"
    private const val MAX_REQUEST_LINE_BYTES: Int = 8192
    private const val MAX_HEADER_BYTES: Int = 32768
    private const val CLIENT_SO_TIMEOUT_MS: Int = 5_000

    private const val HTML_OK: String =
        "<!doctype html><html><head><meta charset=\"utf-8\"><title>Persona</title></head>" +
            "<body><p>Sign-in received. You can return to Persona.</p></body></html>"
    private const val HTML_ERROR: String =
        "<!doctype html><html><head><meta charset=\"utf-8\"><title>Persona</title></head>" +
            "<body><p>Sign-in could not be completed. Return to Persona and try again.</p></body></html>"

    internal sealed interface CallbackResult {
        data class Success(val code: String, val state: String) : CallbackResult
        data object StateMismatch : CallbackResult
        data object ProviderError : CallbackResult
        data object MissingCode : CallbackResult
    }

    internal sealed interface Outcome {
        /** Extension does not declare loopback_oauth; caller should run standard steps without callback_url. */
        data object FallbackToSteps : Outcome
        /** Extension returned a non-loopback step (fields/device_code/qr) or completed immediately. */
        data class PromptReturned(val prompt: BindPrompt) : Outcome
        /** Loopback OAuth received a verified callback and submitted code+state to auth.step. */
        data class Completed(val prompt: BindPrompt) : Outcome
        /** Callback state did not match prompt.state. */
        data object StateMismatch : Outcome
        /** Provider redirected with an error query parameter. */
        data object ProviderError : Outcome
        /** Timed out waiting for the browser callback. */
        data object TimedOut : Outcome
        /** Callback matched state but did not include an authorization code. */
        data object MissingCode : Outcome
        /** Extension returned kind=loopback_oauth without a safe web URL or non-empty state. */
        data object InvalidPrompt : Outcome
    }

    suspend fun run(
        auth: ExtensionAuth,
        authStep: suspend (step: String, values: Map<String, String>, callbackUrl: String?) -> BindPrompt,
        onPrompt: (BindPrompt) -> Unit,
        openBrowser: (String) -> Unit,
        timeoutMs: Long = DEFAULT_TIMEOUT_MS,
        ioDispatcher: CoroutineDispatcher = Dispatchers.IO,
        onServerBound: ((ServerSocket) -> Unit)? = null,
        onClientAccepted: ((Socket) -> Unit)? = null,
        onServerClosed: (() -> Unit)? = null,
    ): Outcome {
        if (!auth.supportsLoopbackOAuth) return Outcome.FallbackToSteps
        val sockets = LoopbackSockets(onClosed = onServerClosed)
        // Own the cleanup before any socket exists: cancellation while the listener is being created or handed
        // across the dispatcher boundary still closes it, and an accepted client closes with it.
        val serverCloser = CoroutineScope(coroutineContext).launch(start = CoroutineStart.UNDISPATCHED) {
            try {
                awaitCancellation()
            } finally {
                sockets.close()
            }
        }
        try {
            val server = withContext(ioDispatcher) {
                val created = ServerSocket(0, 1, InetAddress.getByName("127.0.0.1"))
                if (!sockets.attachListener(created)) {
                    closeQuietly(created)
                    throw CancellationException("Loopback callback server closed")
                }
                onServerBound?.invoke(created)
                created
            }
            val callbackUrl = "http://127.0.0.1:${server.localPort}$CALLBACK_PATH"
            val first = authStep("", emptyMap(), callbackUrl)
            if (first.done || first.kind != ExtensionAuth.FlowLoopbackOAuth) {
                return Outcome.PromptReturned(first)
            }
            val authUrl = first.url?.takeIf { StepView.isWebLink(it) } ?: return Outcome.InvalidPrompt
            val expectedState = first.state?.takeIf { it.isNotBlank() } ?: return Outcome.InvalidPrompt
            onPrompt(first)
            openBrowser(authUrl)
            val callback = try {
                withTimeout(timeoutMs) {
                    withContext(ioDispatcher) {
                        val innerCloser = launch(start = CoroutineStart.UNDISPATCHED) {
                            try {
                                awaitCancellation()
                            } finally {
                                sockets.close()
                            }
                        }
                        try {
                            awaitCallback(sockets, server, expectedState, timeoutMs, onClientAccepted)
                        } finally {
                            innerCloser.cancel()
                            sockets.close()
                        }
                    }
                }
            } catch (timeout: TimeoutCancellationException) {
                currentCoroutineContext().ensureActive()
                sockets.close()
                return Outcome.TimedOut
            } ?: run {
                currentCoroutineContext().ensureActive()
                sockets.close()
                return Outcome.TimedOut
            }
            currentCoroutineContext().ensureActive()
            sockets.close()
            return when (callback) {
                is CallbackResult.Success -> {
                    val finished = authStep(
                        first.step.orEmpty(),
                        mapOf("code" to callback.code, "state" to callback.state),
                        null,
                    )
                    Outcome.Completed(finished)
                }
                CallbackResult.StateMismatch -> Outcome.StateMismatch
                CallbackResult.ProviderError -> Outcome.ProviderError
                CallbackResult.MissingCode -> Outcome.MissingCode
            }
        } finally {
            serverCloser.cancel()
            sockets.close()
        }
    }

    private suspend fun awaitCallback(
        sockets: LoopbackSockets,
        server: ServerSocket,
        expectedState: String,
        timeoutMs: Long,
        onClientAccepted: ((Socket) -> Unit)?,
    ): CallbackResult? {
        val deadlineNs = System.nanoTime() + timeoutMs.coerceAtLeast(1L) * 1_000_000L
        while (!server.isClosed && !sockets.isClosed) {
            val remainingMs = ((deadlineNs - System.nanoTime()) / 1_000_000L)
            if (remainingMs <= 0L) return null
            val socket = try {
                server.soTimeout = remainingMs.coerceAtMost(Int.MAX_VALUE.toLong()).toInt().coerceAtLeast(1)
                server.accept()
            } catch (_: SocketTimeoutException) {
                return null
            } catch (e: IOException) {
                if (server.isClosed || sockets.isClosed) throw CancellationException("Loopback callback server closed", e)
                continue
            }
            val result = handleConnection(sockets, socket, expectedState, onClientAccepted)
            if (result != null) return result
        }
        throw CancellationException("Loopback callback server closed")
    }

    private suspend fun handleConnection(
        sockets: LoopbackSockets,
        socket: Socket,
        expectedState: String,
        onClientAccepted: ((Socket) -> Unit)?,
    ): CallbackResult? {
        if (!sockets.attachClient(socket)) {
            closeQuietly(socket)
            return null
        }
        try {
            onClientAccepted?.invoke(socket)
            // Cancellation may have closed the socket from the ownership boundary just after accept.
            currentCoroutineContext().ensureActive()
            val result = socket.use { conn -> handleConnectionBody(conn, expectedState) }
            currentCoroutineContext().ensureActive()
            return result
        } finally {
            sockets.detachClient(socket)
        }
    }

    private fun handleConnectionBody(conn: Socket, expectedState: String): CallbackResult? {
        conn.soTimeout = CLIENT_SO_TIMEOUT_MS
        val requestLine = try {
            readRequestLineAndDrainHeaders(conn)
        } catch (_: SocketTimeoutException) {
            return null
        } catch (_: IOException) {
            return null
        }
        if (requestLine == null) {
            writeResponse(conn, 400, "Bad Request", HTML_ERROR)
            return null
        }
        val parts = requestLine.split(' ')
        if (parts.size < 2) {
            writeResponse(conn, 400, "Bad Request", HTML_ERROR)
            return null
        }
        val method = parts[0]
        if (method != "GET") {
            writeResponse(conn, 405, "Method Not Allowed", "")
            return null
        }
        val target = parts[1]
        val qIndex = target.indexOf('?')
        val path = if (qIndex >= 0) target.substring(0, qIndex) else target
        if (path != CALLBACK_PATH) {
            writeResponse(conn, 404, "Not Found", "")
            return null
        }
        val rawQuery = if (qIndex >= 0) target.substring(qIndex + 1) else ""
        val params = parseQueryParams(rawQuery)
        val gotState = params["state"].orEmpty()
        if (gotState.isEmpty() || !constantTimeEquals(gotState, expectedState)) {
            writeResponse(conn, 400, "Bad Request", HTML_ERROR)
            return CallbackResult.StateMismatch
        }
        if (!params["error"].isNullOrBlank()) {
            writeResponse(conn, 400, "Bad Request", HTML_ERROR)
            return CallbackResult.ProviderError
        }
        val code = params["code"]?.trim().orEmpty()
        if (code.isEmpty()) {
            writeResponse(conn, 400, "Bad Request", HTML_ERROR)
            return CallbackResult.MissingCode
        }
        writeResponse(conn, 200, "OK", HTML_OK)
        return CallbackResult.Success(code = code, state = gotState)
    }

    private fun readRequestLineAndDrainHeaders(conn: Socket): String? {
        val input = BufferedInputStream(conn.getInputStream())
        val line = readBoundedLine(input, MAX_REQUEST_LINE_BYTES) ?: return null
        var headerBytes = 0
        while (headerBytes < MAX_HEADER_BYTES) {
            val next = readBoundedLine(input, MAX_HEADER_BYTES - headerBytes) ?: break
            if (next.isEmpty()) break
            headerBytes += next.length + 2
        }
        return line
    }

    private fun readBoundedLine(input: BufferedInputStream, limit: Int): String? {
        val buf = StringBuilder()
        while (buf.length < limit) {
            val b = input.read()
            if (b == -1) return if (buf.isEmpty()) null else buf.toString()
            if (b == '\n'.code) {
                if (buf.isNotEmpty() && buf[buf.length - 1] == '\r') buf.setLength(buf.length - 1)
                return buf.toString()
            }
            buf.append(b.toChar())
        }
        return null
    }

    private fun parseQueryParams(rawQuery: String): Map<String, String> {
        if (rawQuery.isEmpty()) return emptyMap()
        val out = LinkedHashMap<String, String>()
        for (pair in rawQuery.split('&')) {
            if (pair.isEmpty()) continue
            val eq = pair.indexOf('=')
            val rawKey = if (eq >= 0) pair.substring(0, eq) else pair
            val rawVal = if (eq >= 0) pair.substring(eq + 1) else ""
            val key = decodePercent(rawKey)
            if (key.isNotEmpty() && key !in out) {
                out[key] = decodePercent(rawVal)
            }
        }
        return out
    }

    private fun decodePercent(raw: String): String = try {
        URLDecoder.decode(raw, StandardCharsets.UTF_8.name())
    } catch (_: IllegalArgumentException) {
        ""
    }

    private fun constantTimeEquals(a: String, b: String): Boolean =
        MessageDigest.isEqual(a.toByteArray(StandardCharsets.UTF_8), b.toByteArray(StandardCharsets.UTF_8))

    private fun writeResponse(conn: Socket, status: Int, reason: String, htmlBody: String) {
        val bodyBytes = htmlBody.toByteArray(StandardCharsets.UTF_8)
        val headers = buildString {
            append("HTTP/1.1 ").append(status).append(' ').append(reason).append("\r\n")
            append("Content-Type: text/html; charset=utf-8\r\n")
            append("Content-Length: ").append(bodyBytes.size).append("\r\n")
            append("Content-Security-Policy: ").append(CSP_HEADER).append("\r\n")
            append("X-Content-Type-Options: nosniff\r\n")
            append("X-Frame-Options: DENY\r\n")
            append("Cache-Control: no-store\r\n")
            append("Referrer-Policy: no-referrer\r\n")
            append("Connection: close\r\n\r\n")
        }.toByteArray(StandardCharsets.US_ASCII)
        try {
            val out = conn.getOutputStream()
            out.write(headers)
            if (bodyBytes.isNotEmpty()) out.write(bodyBytes)
            out.flush()
        } catch (_: IOException) {
            // Browser may have closed the connection early.
        }
    }

    private fun closeQuietly(server: ServerSocket) {
        try {
            if (!server.isClosed) server.close()
        } catch (_: IOException) {
            // Best-effort cleanup.
        }
    }

    private fun closeQuietly(socket: Socket) {
        try {
            if (!socket.isClosed) socket.close()
        } catch (_: IOException) {
            // Best-effort cleanup.
        }
    }

    /** Launches [url] in Custom Tabs when the browser supports it, falling back to a standard browser intent or [fallbackOpenUri]. */
    fun openAuthBrowser(context: Context, url: String, fallbackOpenUri: (String) -> Unit) {
        if (!StepView.isWebLink(url)) return
        val intent = Intent(Intent.ACTION_VIEW, Uri.parse(url)).apply {
            val extras = Bundle()
            extras.putBinder(CUSTOM_TABS_SESSION_EXTRA, null)
            putExtras(extras)
            if (context !is Activity) addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        }
        val launched = try {
            context.startActivity(intent)
            true
        } catch (_: ActivityNotFoundException) {
            false
        }
        if (!launched) {
            try {
                fallbackOpenUri(url)
            } catch (_: RuntimeException) {
                // No browser available to open the URL.
            }
        }
    }

    /** Starts sign-in for [auth]: uses loopback OAuth when declared, otherwise delegates to [signIn].start(). */
    fun launchSignIn(
        scope: CoroutineScope,
        auth: ExtensionAuth?,
        signIn: ConnectorSignInModel,
        authStep: suspend (step: String, values: Map<String, String>, callbackUrl: String?) -> BindPrompt,
        openBrowser: (String) -> Unit,
    ): Job = scope.launch {
        if (auth == null || !auth.supportsLoopbackOAuth) {
            signIn.start()
            return@launch
        }
        if (!signIn.beginExternal()) return@launch
        val outcome = try {
            run(
                auth = auth,
                authStep = authStep,
                onPrompt = signIn::applyPrompt,
                openBrowser = openBrowser,
            )
        } catch (cancelled: CancellationException) {
            throw cancelled
        } catch (error: Exception) {
            signIn.failExternal(ResText.of(R.string.settings_src_connector_not_signed_in, failureReasonText(error)))
            return@launch
        }
        currentCoroutineContext().ensureActive()
        when (outcome) {
            Outcome.FallbackToSteps -> {
                signIn.cancel()
                signIn.start()
            }
            is Outcome.PromptReturned -> signIn.applyPrompt(outcome.prompt)
            is Outcome.Completed -> signIn.applyPrompt(outcome.prompt)
            Outcome.StateMismatch -> signIn.failExternal(ResText.of(R.string.settings_ext_auth_loopback_state_mismatch))
            Outcome.ProviderError -> signIn.failExternal(ResText.of(R.string.settings_ext_auth_loopback_denied))
            Outcome.TimedOut -> signIn.failExternal(ResText.of(R.string.settings_ext_auth_loopback_timeout))
            Outcome.MissingCode, Outcome.InvalidPrompt ->
                signIn.failExternal(ResText.of(R.string.settings_ext_auth_loopback_failed))
        }
    }
}

/**
 * One ownership boundary for the loopback listener and the browser client connection currently being served:
 * whichever thread closes it, both sockets are released and a late attach closes immediately.
 */
private class LoopbackSockets(private val onClosed: (() -> Unit)? = null) {
    private val closed = AtomicBoolean(false)
    private val listener = AtomicReference<ServerSocket?>(null)
    private val client = AtomicReference<Socket?>(null)

    val isClosed: Boolean get() = closed.get()

    fun attachListener(server: ServerSocket): Boolean {
        listener.set(server)
        if (closed.get()) {
            listener.getAndSet(null)?.let(::closeListener)
            return false
        }
        return true
    }

    fun attachClient(socket: Socket): Boolean {
        client.set(socket)
        if (closed.get()) {
            client.getAndSet(null)?.let(::closeClient)
            return false
        }
        return true
    }

    fun detachClient(socket: Socket) {
        client.compareAndSet(socket, null)
    }

    fun close() {
        if (!closed.compareAndSet(false, true)) return
        listener.getAndSet(null)?.let(::closeListener)
        client.getAndSet(null)?.let(::closeClient)
        onClosed?.invoke()
    }

    private fun closeListener(server: ServerSocket) {
        try {
            if (!server.isClosed) server.close()
        } catch (_: IOException) {
            // Best-effort cleanup.
        }
    }

    private fun closeClient(socket: Socket) {
        try {
            if (!socket.isClosed) socket.close()
        } catch (_: IOException) {
            // Best-effort cleanup.
        }
    }
}

internal class ExtensionAuthController(
    private val scope: CoroutineScope,
    private val signIn: ConnectorSignInModel,
    private val authStep: suspend (step: String, values: Map<String, String>, callbackUrl: String?) -> BindPrompt,
    private val openBrowser: (String) -> Unit,
) {
    private var activeJob: Job? = null

    fun start(auth: ExtensionAuth?) {
        activeJob?.cancel()
        signIn.cancel()
        activeJob = ExtensionLoopbackOAuth.launchSignIn(scope, auth, signIn, authStep, openBrowser)
    }

    fun cancel() {
        activeJob?.cancel()
        activeJob = null
        signIn.cancel()
    }

    fun dispose() {
        activeJob?.cancel()
        activeJob = null
        signIn.cancel()
    }
}

@Composable
internal fun rememberExtensionAuthController(
    extensionId: String,
    scope: CoroutineScope,
    signIn: ConnectorSignInModel,
    authStep: suspend (step: String, values: Map<String, String>, callbackUrl: String?) -> BindPrompt,
): ExtensionAuthController {
    val context = LocalContext.current
    val uri = LocalUriHandler.current
    val controller = remember(extensionId, signIn) {
        ExtensionAuthController(scope, signIn, authStep) { url ->
            ExtensionLoopbackOAuth.openAuthBrowser(context, url) { uri.openUri(it) }
        }
    }
    DisposableEffect(controller) { onDispose { controller.dispose() } }
    return controller
}

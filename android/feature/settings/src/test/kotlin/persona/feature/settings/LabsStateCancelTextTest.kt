package persona.feature.settings

import android.content.res.Resources
import androidx.test.ext.junit.runners.AndroidJUnit4
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.launch
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.withTimeout
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RuntimeEnvironment
import org.robolectric.annotation.Config
import persona.core.contracts.api.AssistantConfig
import persona.core.contracts.api.AssistantConfigUpdate
import persona.core.designsystem.UiText
import persona.core.hub.HubError
import persona.core.hub.HubFailure
import java.io.IOException
import java.net.SocketTimeoutException

private class GatedLabsApi(
    var current: AssistantConfig = AssistantConfig(manager = "assistant", timelineHighlights = true),
) : LabsAssistantApi {
    var configGate: CompletableDeferred<Unit>? = null
    var configEntered = CompletableDeferred<Unit>()
    var configFailure: Exception? = null
    var updateFailure: Exception? = null
    var configCalls = 0
    var updateGate: CompletableDeferred<Unit>? = null
    var updateEntered = CompletableDeferred<Unit>()

    override suspend fun config(): AssistantConfig {
        configCalls++
        val snapshot = current
        configGate?.let { waiting ->
            configEntered.complete(Unit)
            waiting.await()
        }
        configFailure?.let { throw it }
        return snapshot
    }

    override suspend fun updateConfig(update: AssistantConfigUpdate): AssistantConfig {
        updateGate?.let { waiting ->
            updateEntered.complete(Unit)
            waiting.await()
        }
        updateFailure?.let { throw it }
        current = current.copy(
            timelineHighlights = update.timelineHighlights ?: current.timelineHighlights,
            agentsHighlights = update.agentsHighlights ?: current.agentsHighlights,
            collaborationRoles = update.collaborationRoles ?: current.collaborationRoles,
        )
        return current
    }
}

@RunWith(AndroidJUnit4::class)
@Config(sdk = [35], qualifiers = "en")
class LabsStateCancelTextTest {
    private val res: Resources get() = RuntimeEnvironment.getApplication().resources

    private fun Any?.rendered(): String? = when (this) {
        null -> null
        is String -> this
        is UiText -> resolve(res)
        else -> toString()
    }

    @Test fun loadCancellationResetsLoadingAndAllowsRetry() = runTest {
        val api = GatedLabsApi().apply { configGate = CompletableDeferred() }
        val controller = LabsController("assistant", api)
        assertReturnsWhileInFlight(api.configEntered) { controller.load() }
        assertFalse(controller.state.value.loading)

        api.configGate = null
        controller.load()
        assertFalse(controller.state.value.loading)
        assertTrue(controller.state.value.config != null)
        assertEquals(2, api.configCalls)
    }

    @Test fun loadFailureShowsHumanNetworkReasonInsteadOfRawMessage() = runTest {
        val api = GatedLabsApi().apply {
            configFailure = HubFailure.from(SocketTimeoutException("Read timed out"))
        }
        val controller = LabsController("assistant", api)
        controller.load()
        assertFalse(controller.state.value.loading)
        val text = controller.state.value.loadError.rendered()
        assertEquals("Can't reach the hub", text)
        assertFalse(text!!.contains("Read timed out"))
        assertFalse(text.contains("Timeout"))
    }

    @Test fun loadFailurePreservesHubBusinessRefusal() = runTest {
        val api = GatedLabsApi().apply {
            configFailure = HubFailure(HubError.Server, "Assistant trials are turned off", 403)
        }
        val controller = LabsController("assistant", api)
        controller.load()
        assertEquals("Assistant trials are turned off", controller.state.value.loadError.rendered())
    }

    @Test fun loadFailureWithBlankExceptionUsesUnknownFallback() = runTest {
        val api = GatedLabsApi().apply { configFailure = RuntimeException() }
        val controller = LabsController("assistant", api)
        controller.load()
        assertEquals("Something went wrong", controller.state.value.loadError.rendered())
    }

    @Test fun loadOwnerMismatchKeepsBlankLoadErrorAndNoConfig() = runTest {
        val api = GatedLabsApi(AssistantConfig(manager = "other", timelineHighlights = true))
        val controller = LabsController("assistant", api)
        controller.load()
        assertFalse(controller.state.value.loading)
        assertEquals("", controller.state.value.loadError.rendered())
        assertNull(controller.state.value.config)
    }

    @Test fun toggleFailureShowsHumanNetworkReasonInsteadOfRawMessage() = runTest {
        val api = GatedLabsApi()
        val controller = LabsController("assistant", api)
        controller.load()
        api.updateFailure = HubFailure.from(SocketTimeoutException("Read timed out"))
        controller.toggle(AssistantLabFlag.TimelineHighlights, false)
        val notice = controller.state.value.notice!!
        assertEquals(LabsNoticeKind.Error, notice.kind)
        assertEquals(R.string.settings_labs_save_failed, notice.messageRes)
        val detail = notice.detail.rendered()
        assertEquals("Can't reach the hub", detail)
        assertFalse(detail!!.contains("Read timed out"))
        assertFalse(detail.contains("Timeout"))
        assertTrue(controller.state.value.savingFlags.isEmpty())
        assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
    }

    @Test fun toggleFailurePreservesHubBusinessRefusal() = runTest {
        val api = GatedLabsApi()
        val controller = LabsController("assistant", api)
        controller.load()
        api.updateFailure = HubFailure(HubError.Server, "An administrator turned this off", 403)
        controller.toggle(AssistantLabFlag.TimelineHighlights, false)
        assertEquals("An administrator turned this off", controller.state.value.notice?.detail.rendered())
    }

    @Test fun toggleGenericIoFailureUsesUnreachableText() = runTest {
        val api = GatedLabsApi()
        val controller = LabsController("assistant", api)
        controller.load()
        api.updateFailure = IOException("connection reset by peer")
        controller.toggle(AssistantLabFlag.TimelineHighlights, false)
        val detail = controller.state.value.notice?.detail.rendered()
        assertEquals("Can't reach the hub", detail)
        assertFalse(detail!!.contains("connection reset"))
    }

    @Test fun nonIoTechnicalFailureWithMessageUsesLocalizedFallback() = runTest {
        val api = GatedLabsApi()
        val controller = LabsController("assistant", api)
        controller.load()
        api.updateFailure = IllegalStateException("internal stack detail")
        controller.toggle(AssistantLabFlag.TimelineHighlights, false)
        val detail = controller.state.value.notice?.detail.rendered()
        assertEquals("Something went wrong", detail)
        assertFalse(detail!!.contains("internal stack detail"))
    }

    @Test fun loadFailureWithMessageExceptionUsesLocalizedUnknownFallback() = runTest {
        val api = GatedLabsApi().apply { configFailure = IllegalStateException("internal stack detail") }
        val controller = LabsController("assistant", api)
        controller.load()
        val text = controller.state.value.loadError.rendered()
        assertEquals("Something went wrong", text)
        assertFalse(text!!.contains("internal stack detail"))
    }

    @Test fun explicitRefusalKeepsInFlightAuthoritativeRead() = runTest {
        val api = GatedLabsApi().apply {
            configGate = CompletableDeferred()
            updateFailure = HubFailure(HubError.Server, "An administrator turned this off", 403)
        }
        val controller = LabsController(
            owner = "assistant",
            api = api,
            initialConfig = AssistantConfig(manager = "assistant", timelineHighlights = false),
        )
        val loadJob = launch { controller.load() }
        try {
            withTimeout(5_000) { api.configEntered.await() }

            controller.toggle(AssistantLabFlag.TimelineHighlights, true)
            assertFalse(controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights)!!)
            assertTrue(controller.state.value.loading)
            assertEquals("an explicit refusal must not start a competing read", 1, api.configCalls)
        } finally {
            api.configGate?.complete(Unit)
        }
        withTimeout(5_000) { loadJob.join() }
        assertFalse(controller.state.value.loading)
        assertTrue("the in-flight authoritative read must still publish", controller.state.value.configAuthoritative)
        assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
        assertNull(controller.state.value.loadError)
        assertEquals(LabsNoticeKind.Error, controller.state.value.notice?.kind)
    }

    @Test fun cancelledWriteFencesPreSaveReadAndReconcilesOnPageScope() = runTest {
        val api = GatedLabsApi().apply {
            configGate = CompletableDeferred()
            updateGate = CompletableDeferred()
        }
        val controller = LabsController(
            owner = "assistant",
            api = api,
            initialConfig = AssistantConfig(manager = "assistant", timelineHighlights = false),
        )
        val loadJob = launch { controller.load() }
        try {
            withTimeout(5_000) { api.configEntered.await() }
            val toggleJob = launch { controller.toggle(AssistantLabFlag.TimelineHighlights, true) }
            try {
                withTimeout(5_000) { api.updateEntered.await() }
                assertTrue(AssistantLabFlag.TimelineHighlights in controller.state.value.savingFlags)

                // Cancelling the write leaves the pre-save read unable to settle the page.
                toggleJob.cancel()
                withTimeout(5_000) { toggleJob.join() }
                assertTrue(toggleJob.isCancelled)
                assertTrue(controller.state.value.savingFlags.isEmpty())
                assertTrue(controller.state.value.loading)
            } finally {
                api.updateGate?.complete(Unit)
                toggleJob.cancel()
                withTimeout(5_000) { toggleJob.join() }
            }
        } finally {
            api.configGate?.complete(Unit)
        }
        withTimeout(5_000) { loadJob.join() }
        assertFalse(controller.state.value.loading)
        assertFalse(
            "a read sent before the cancelled write must not become authoritative",
            controller.state.value.configAuthoritative,
        )
        assertEquals(false, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
    }

    @Test fun cancelledWriteReconcilesFromPostSaveReadWhenScopeProvided() = runTest {
        val host = kotlinx.coroutines.SupervisorJob()
        val pageScope = kotlinx.coroutines.CoroutineScope(coroutineContext + host)
        val api = GatedLabsApi().apply {
            configGate = CompletableDeferred()
            updateGate = CompletableDeferred()
        }
        val controller = LabsController(
            owner = "assistant",
            api = api,
            initialConfig = AssistantConfig(manager = "assistant", timelineHighlights = false),
            reconcileScope = pageScope,
        )
        val firstConfigGate = api.configGate!!
        val loadJob = launch { controller.load() }
        try {
            withTimeout(5_000) { api.configEntered.await() }
            val toggleJob = launch { controller.toggle(AssistantLabFlag.TimelineHighlights, true) }
            try {
                withTimeout(5_000) { api.updateEntered.await() }

                api.configGate = null
                api.current = api.current.copy(timelineHighlights = true)
                toggleJob.cancel()
                withTimeout(5_000) { toggleJob.join() }
                assertTrue(toggleJob.isCancelled)
                withTimeout(5_000) {
                    while (!controller.state.value.configAuthoritative) kotlinx.coroutines.yield()
                }
            } finally {
                api.updateGate?.complete(Unit)
                toggleJob.cancel()
                withTimeout(5_000) { toggleJob.join() }
            }
        } finally {
            firstConfigGate.complete(Unit)
        }
        withTimeout(5_000) { loadJob.join() }
        assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
        assertFalse(controller.state.value.loading)
        assertTrue(controller.state.value.savingFlags.isEmpty())
        host.cancel()
    }

    @Test fun savedThenTimedOutWriteReReadsAuthoritativeConfig() = runTest {
        var server = AssistantConfig(manager = "assistant", timelineHighlights = true)
        var configCalls = 0
        val api = object : LabsAssistantApi {
            override suspend fun config(): AssistantConfig {
                configCalls++
                return server
            }
            override suspend fun updateConfig(update: AssistantConfigUpdate): AssistantConfig {
                server = server.copy(timelineHighlights = update.timelineHighlights ?: server.timelineHighlights)
                throw SocketTimeoutException("response lost after save")
            }
        }
        val controller = LabsController("assistant", api)
        controller.load()
        assertEquals(1, configCalls)

        controller.toggle(AssistantLabFlag.TimelineHighlights, false)
        assertEquals("the page must re-read after an unknown save result", 2, configCalls)
        assertFalse(controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights)!!)
        assertTrue(controller.state.value.configAuthoritative)
        assertEquals(LabsNoticeKind.Error, controller.state.value.notice?.kind)
        assertFalse(controller.state.value.loading)
    }

    @Test fun timedOutSaveFencesInFlightPreSaveReadFailure() = runTest {
        var server = AssistantConfig(manager = "assistant", timelineHighlights = false)
        val configGate = CompletableDeferred<Unit>()
        val configEntered = CompletableDeferred<Unit>()
        var configCalls = 0
        val api = object : LabsAssistantApi {
            override suspend fun config(): AssistantConfig {
                configCalls++
                val snapshot = server
                if (configCalls == 1) {
                    configEntered.complete(Unit)
                    configGate.await()
                    throw IOException("stale read failed")
                }
                return snapshot
            }
            override suspend fun updateConfig(update: AssistantConfigUpdate): AssistantConfig {
                server = server.copy(timelineHighlights = update.timelineHighlights ?: server.timelineHighlights)
                throw SocketTimeoutException("response lost after save")
            }
        }
        val controller = LabsController(
            "assistant",
            api,
            initialConfig = AssistantConfig(manager = "assistant", timelineHighlights = false),
        )
        val staleLoad = launch { controller.load() }
        try {
            withTimeout(5_000) { configEntered.await() }

            controller.toggle(AssistantLabFlag.TimelineHighlights, true)
            assertEquals("a post-save read must run even while the old read is in flight", 2, configCalls)
            assertTrue(controller.state.value.configAuthoritative)
            assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
        } finally {
            configGate.complete(Unit)
        }
        withTimeout(5_000) { staleLoad.join() }
        assertNull("stale read failure must not surface after a post-save read", controller.state.value.loadError)
        assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
        assertFalse(controller.state.value.loading)
    }

    @Test fun timedOutSaveSurvivesCancellationOfInFlightPreSaveRead() = runTest {
        var server = AssistantConfig(manager = "assistant", timelineHighlights = false)
        val configGate = CompletableDeferred<Unit>()
        val configEntered = CompletableDeferred<Unit>()
        var configCalls = 0
        val api = object : LabsAssistantApi {
            override suspend fun config(): AssistantConfig {
                configCalls++
                val snapshot = server
                if (configCalls == 1) {
                    configEntered.complete(Unit)
                    configGate.await()
                }
                return snapshot
            }
            override suspend fun updateConfig(update: AssistantConfigUpdate): AssistantConfig {
                server = server.copy(timelineHighlights = update.timelineHighlights ?: server.timelineHighlights)
                throw SocketTimeoutException("response lost after save")
            }
        }
        val controller = LabsController(
            "assistant",
            api,
            initialConfig = AssistantConfig(manager = "assistant", timelineHighlights = false),
        )
        val staleLoad = launch { controller.load() }
        try {
            withTimeout(5_000) { configEntered.await() }

            controller.toggle(AssistantLabFlag.TimelineHighlights, true)
            staleLoad.cancel()
            withTimeout(5_000) { staleLoad.join() }
            assertTrue(staleLoad.isCancelled)
            assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
            assertTrue(controller.state.value.configAuthoritative)
            assertFalse(controller.state.value.loading)
            assertNull(controller.state.value.loadError)
        } finally {
            configGate.complete(Unit)
        }
    }

    @Test fun failedWriteOnCachedConfigReReadsAuthoritativeState() = runTest {
        val api = GatedLabsApi().apply { updateFailure = IOException("offline") }
        val controller = LabsController(
            owner = "assistant",
            api = api,
            initialConfig = AssistantConfig(manager = "assistant", timelineHighlights = false),
        )
        controller.toggle(AssistantLabFlag.TimelineHighlights, true)
        assertEquals(1, api.configCalls)
        assertTrue(controller.state.value.configAuthoritative)
        assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
        assertNull(controller.state.value.loadError)
        assertEquals(LabsNoticeKind.Error, controller.state.value.notice?.kind)
    }

    @Test fun loadStartedBeforeToggleDoesNotSurfaceStaleFailure() = runTest {
        val api = GatedLabsApi().apply {
            configGate = CompletableDeferred()
            configFailure = HubFailure.from(SocketTimeoutException("Read timed out"))
        }
        val controller = LabsController(
            owner = "assistant",
            api = api,
            initialConfig = AssistantConfig(manager = "assistant", timelineHighlights = true),
        )
        val loadJob = launch { controller.load() }
        try {
            withTimeout(5_000) { api.configEntered.await() }

            controller.toggle(AssistantLabFlag.TimelineHighlights, false)
            assertEquals(false, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
        } finally {
            api.configGate?.complete(Unit)
        }
        withTimeout(5_000) { loadJob.join() }
        assertFalse(controller.state.value.loading)
        assertNull("stale load failure must not surface after confirmed toggle", controller.state.value.loadError)
        assertEquals(false, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
    }

    @Test fun loadStartedBeforeToggleDoesNotOverwriteConfirmedToggle() = runTest {
        val api = GatedLabsApi().apply { configGate = CompletableDeferred() }
        val controller = LabsController(
            owner = "assistant",
            api = api,
            initialConfig = AssistantConfig(manager = "assistant", timelineHighlights = true),
        )
        val loadJob = launch { controller.load() }
        try {
            withTimeout(5_000) { api.configEntered.await() }
            assertTrue(controller.state.value.loading)

            controller.toggle(AssistantLabFlag.TimelineHighlights, false)
            assertEquals(false, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
            assertTrue(controller.state.value.savingFlags.isEmpty())
        } finally {
            api.configGate?.complete(Unit)
        }
        withTimeout(5_000) { loadJob.join() }
        assertFalse(controller.state.value.loading)
        assertEquals(
            "stale load must not overwrite confirmed toggle",
            false,
            controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights),
        )
    }
}

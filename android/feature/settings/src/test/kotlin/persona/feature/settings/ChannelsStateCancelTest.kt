package persona.feature.settings

import androidx.test.ext.junit.runners.AndroidJUnit4
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.Job
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.flow.flowOf
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.annotation.Config
import persona.core.contracts.api.BindField
import persona.core.contracts.api.BindPrompt
import persona.core.contracts.api.BindQrCode
import persona.core.contracts.api.ChannelAccount
import persona.core.contracts.api.ChannelChange
import persona.core.contracts.api.ChannelDetail
import persona.core.contracts.api.ChannelManagement
import persona.core.contracts.api.ChannelSettingsMoved
import persona.core.contracts.api.ChannelTarget
import persona.core.contracts.api.HubChannel
import java.io.IOException

private val cancelTestChannel = HubChannel(
    id = "feishu",
    name = "Feishu Bot",
    kind = "im",
    source = "builtin",
    installed = true,
    enabled = true,
    state = "not_connected",
    bind = "fields",
)

private class GatedBindChannels(private val detail: ChannelDetail) : ChannelManagement {
    override val available = flowOf(true)
    val calls = mutableListOf<Pair<String?, Map<String, String>?>>()
    val prompts = ArrayDeque<BindPrompt>()
    var gate: CompletableDeferred<Unit>? = null
    var entered = CompletableDeferred<Unit>()

    override suspend fun channels(): List<HubChannel> = listOf(detail.channel)
    override suspend fun channel(id: String): ChannelDetail = detail
    override suspend fun update(id: String, change: ChannelChange): ChannelDetail = detail
    override suspend fun bind(id: String, step: String?, values: Map<String, String>?): BindPrompt {
        calls += step to values
        val answer = prompts.removeFirst()
        gate?.let { waiting ->
            entered.complete(Unit)
            waiting.await()
        }
        return answer
    }
    override suspend fun unbind(id: String): ChannelDetail = detail
    override suspend fun test(id: String) {}
}

private class RefreshChannels(var current: ChannelDetail) : ChannelManagement {
    override val available = flowOf(true)
    var channelCalls = 0
    var refreshEntered = CompletableDeferred<Unit>()
    val callEntered = mutableMapOf<Int, CompletableDeferred<Unit>>()
    fun entryFor(call: Int): CompletableDeferred<Unit> = callEntered.getOrPut(call) { CompletableDeferred() }
    var refreshGate: CompletableDeferred<Unit>? = null
    var staleDetail: ChannelDetail? = null
    var refreshFailure: Exception? = null
    val changes = mutableListOf<ChannelChange>()
    var updateGate: CompletableDeferred<Unit>? = null
    var updateEntered = CompletableDeferred<Unit>()
    var updateFailure: Exception? = null
    var unbindGate: CompletableDeferred<Unit>? = null
    var unbindEntered = CompletableDeferred<Unit>()
    var unbindFailure: Exception? = null

    override suspend fun channels(): List<HubChannel> = listOf(current.channel)
    override suspend fun channel(id: String): ChannelDetail {
        channelCalls++
        val snapshot = current
        if (channelCalls > 1) {
            refreshEntered.complete(Unit)
            entryFor(channelCalls).complete(Unit)
            refreshGate?.let { waiting -> waiting.await() }
            refreshFailure?.let { throw it }
            return staleDetail ?: snapshot
        }
        return snapshot
    }
    override suspend fun update(id: String, change: ChannelChange): ChannelDetail {
        changes += change
        updateGate?.let { waiting ->
            updateEntered.complete(Unit)
            waiting.await()
        }
        updateFailure?.let { throw it }
        val enabled = change.enabled ?: current.channel.enabled
        val target = change.target ?: current.channel.target
        current = current.copy(channel = current.channel.copy(enabled = enabled, target = target, state = if (enabled) "connected" else "disabled"))
        return current
    }
    override suspend fun bind(id: String, step: String?, values: Map<String, String>?): BindPrompt = error("unused")
    override suspend fun unbind(id: String): ChannelDetail {
        unbindGate?.let { waiting ->
            unbindEntered.complete(Unit)
            waiting.await()
        }
        unbindFailure?.let { throw it }
        current = current.copy(channel = current.channel.copy(state = "not_connected", account = null))
        return current
    }
    override suspend fun test(id: String) {}
}

private class BindingRefreshChannels(var current: ChannelDetail) : ChannelManagement {
    override val available = flowOf(true)
    val prompts = ArrayDeque<BindPrompt>()
    var channelCalls = 0
    var refreshEntered = CompletableDeferred<Unit>()
    val callEntered = mutableMapOf<Int, CompletableDeferred<Unit>>()
    fun entryFor(call: Int): CompletableDeferred<Unit> = callEntered.getOrPut(call) { CompletableDeferred() }
    var refreshGate: CompletableDeferred<Unit>? = null

    override suspend fun channels(): List<HubChannel> = listOf(current.channel)
    override suspend fun channel(id: String): ChannelDetail {
        channelCalls++
        val snapshot = current
        if (channelCalls > 1) {
            refreshGate?.let { waiting ->
                refreshEntered.complete(Unit)
                waiting.await()
            }
        }
        return snapshot
    }
    override suspend fun update(id: String, change: ChannelChange): ChannelDetail = error("unused")
    override suspend fun bind(id: String, step: String?, values: Map<String, String>?): BindPrompt {
        val answer = prompts.removeFirst()
        if (answer.done) {
            current = current.copy(
                channel = current.channel.copy(
                    state = "connected",
                    account = ChannelAccount(name = answer.account.orEmpty()),
                ),
            )
        }
        return answer
    }
    override suspend fun unbind(id: String): ChannelDetail = current
    override suspend fun test(id: String) {}
}

@RunWith(AndroidJUnit4::class)
@Config(sdk = [35], qualifiers = "en")
class ChannelsStateCancelTest {
    @Test fun startBindCancellationResetsSendingAndAllowsRetry() = runBlocking {
        val api = GatedBindChannels(ChannelDetail(cancelTestChannel))
        val model = ChannelModel(api, "feishu")
        api.gate = CompletableDeferred()
        api.prompts += BindPrompt(step = "credentials", fields = listOf(BindField("app_id", "App ID")))
        assertReturnsWhileInFlight(api.entered) { model.startBind() }
        assertFalse(model.state.value.bind.sending)

        api.gate = null
        api.prompts += BindPrompt(step = "credentials", fields = listOf(BindField("app_id", "App ID")))
        assertTrue(model.startBind())
        assertEquals("credentials", model.state.value.bind.prompt?.step)
        assertFalse(model.state.value.bind.sending)
        assertEquals(2, api.calls.size)
    }

    @Test fun submitCancellationResetsSendingAndAllowsRetry() = runBlocking {
        val api = GatedBindChannels(ChannelDetail(cancelTestChannel))
        val model = ChannelModel(api, "feishu")
        api.prompts += BindPrompt(step = "credentials", fields = listOf(BindField("app_id", "App ID")))
        assertTrue(model.startBind())
        model.setValue("app_id", "cli_x")

        api.gate = CompletableDeferred()
        api.entered = CompletableDeferred()
        api.prompts += BindPrompt(done = true, account = "Chen")
        assertReturnsWhileInFlight(api.entered) { model.submit() }
        assertFalse(model.state.value.bind.sending)

        api.gate = null
        api.prompts += BindPrompt(done = true, account = "Chen")
        assertTrue(model.submit())
        assertFalse(model.state.value.bind.sending)
        assertEquals("Chen", model.state.value.boundAs)
        assertEquals(3, api.calls.size)
    }

    @Test fun cancelBindDuringInFlightDropsStalePromptAndAllowsRetry() = runBlocking {
        val api = GatedBindChannels(ChannelDetail(cancelTestChannel))
        val model = ChannelModel(api, "feishu")
        api.gate = CompletableDeferred()
        api.prompts += BindPrompt(step = "old-step", fields = listOf(BindField("app_id", "App ID")))
        val job = launch { model.startBind() }
        try {
            withTimeout(5_000) { api.entered.await() }
            model.cancelBind()
        } finally {
            api.gate?.complete(Unit)
        }
        withTimeout(5_000) { job.join() }
        assertNull(model.state.value.bind.prompt)
        assertFalse(model.state.value.bind.sending)

        api.gate = null
        api.prompts += BindPrompt(step = "new-step", fields = listOf(BindField("app_id", "App ID")))
        assertTrue(model.startBind())
        assertEquals("new-step", model.state.value.bind.prompt?.step)
    }

    @Test fun cancelBindDuringInFlightDoneKeepsConfirmedBinding() = runBlocking {
        val api = GatedBindChannels(ChannelDetail(cancelTestChannel))
        val model = ChannelModel(api, "feishu")
        api.prompts += BindPrompt(step = "credentials", fields = listOf(BindField("app_id", "App ID")))
        assertTrue(model.startBind())
        model.setValue("app_id", "cli_x")

        api.gate = CompletableDeferred()
        api.entered = CompletableDeferred()
        api.prompts += BindPrompt(done = true, account = "Alice")
        val job = launch { model.submit() }
        try {
            withTimeout(5_000) { api.entered.await() }
            model.cancelBind()
        } finally {
            api.gate?.complete(Unit)
        }
        withTimeout(5_000) { job.join() }

        assertEquals("Alice", model.state.value.boundAs)
        assertEquals(1L, model.state.value.bindRefresh)
        assertNull(model.state.value.bind.prompt)
        assertTrue(model.state.value.bind.values.isEmpty())
        assertFalse(model.state.value.bind.sending)
    }

    @Test fun completedBindingDoesNotOverwriteNewRoundInput() = runBlocking {
        val api = GatedBindChannels(ChannelDetail(cancelTestChannel))
        val model = ChannelModel(api, "feishu")
        api.prompts += BindPrompt(step = "credentials", fields = listOf(BindField("app_id", "App ID")))
        assertTrue(model.startBind())
        model.setValue("app_id", "old")

        val oldGate = CompletableDeferred<Unit>()
        api.gate = oldGate
        api.entered = CompletableDeferred()
        api.prompts += BindPrompt(done = true, account = "Old Account")
        val job = launch { model.submit() }
        try {
            withTimeout(5_000) { api.entered.await() }
            model.cancelBind()

            api.gate = null
            api.prompts += BindPrompt(step = "new-step", fields = listOf(BindField("app_id", "App ID")))
            assertTrue(model.startBind())
            model.setValue("app_id", "new")
        } finally {
            oldGate.complete(Unit)
        }
        withTimeout(5_000) { job.join() }
        assertEquals("Old Account", model.state.value.boundAs)
        assertEquals(1L, model.state.value.bindRefresh)
        assertEquals("new-step", model.state.value.bind.prompt?.step)
        assertEquals("new", model.state.value.bind.values["app_id"])
        assertFalse(model.state.value.bind.sending)
    }

    @Test fun staleRefreshDoesNotOverwriteSavedSwitch() = runBlocking {
        val initial = ChannelDetail(cancelTestChannel.copy(enabled = true, state = "connected", revision = "rev-1"))
        val api = RefreshChannels(initial)
        val model = ChannelModel(api, "feishu")
        model.load()
        assertTrue(model.state.value.channel!!.enabled)

        api.staleDetail = initial
        api.refreshGate = CompletableDeferred()
        api.refreshEntered = CompletableDeferred()
        val refresh = launch { model.load() }
        try {
            withTimeout(5_000) { api.refreshEntered.await() }
            assertTrue(model.state.value.loading)
            assertTrue(model.setEnabled(false))
            assertFalse(model.state.value.channel!!.enabled)
        } finally {
            api.refreshGate?.complete(Unit)
        }
        withTimeout(5_000) { refresh.join() }
        assertFalse(model.state.value.loading)
        assertFalse("stale refresh must not overwrite the saved switch", model.state.value.channel!!.enabled)
        assertNull(model.state.value.error)
    }

    @Test fun staleRefreshFailureDoesNotOverwriteSavedSwitch() = runBlocking {
        val initial = ChannelDetail(cancelTestChannel.copy(enabled = true, state = "connected", revision = "rev-1"))
        val api = RefreshChannels(initial)
        val model = ChannelModel(api, "feishu")
        model.load()
        assertTrue(model.state.value.channel!!.enabled)

        api.refreshGate = CompletableDeferred()
        api.refreshEntered = CompletableDeferred()
        api.refreshFailure = IOException("stale refresh failed")
        val refresh = launch { model.load() }
        try {
            withTimeout(5_000) { api.refreshEntered.await() }
            assertTrue(model.setEnabled(false))
            assertFalse(model.state.value.channel!!.enabled)
        } finally {
            api.refreshGate?.complete(Unit)
        }
        withTimeout(5_000) { refresh.join() }
        assertFalse(model.state.value.loading)
        assertFalse(model.state.value.channel!!.enabled)
        assertNull("stale refresh failure must not surface after save", model.state.value.error)
    }

    @Test fun cancelledUpdateKeepsInFlightServerRefreshAndRetriesWithNewRevision() = runBlocking {
        val initial = ChannelDetail(cancelTestChannel.copy(enabled = true, state = "connected", revision = "rev-1"))
        val api = RefreshChannels(initial)
        val model = ChannelModel(api, "feishu")
        model.load()

        api.staleDetail = initial.copy(
            channel = initial.channel.copy(revision = "rev-2", target = ChannelTarget.New),
        )
        api.refreshGate = CompletableDeferred()
        api.refreshEntered = CompletableDeferred()
        val refresh = launch { model.load() }
        try {
            withTimeout(5_000) { api.refreshEntered.await() }

            api.updateGate = CompletableDeferred()
            api.updateEntered = CompletableDeferred()
            val update = launch { model.setEnabled(false) }
            try {
                withTimeout(5_000) { api.updateEntered.await() }
                update.cancel()
                withTimeout(5_000) { update.join() }
                assertTrue(update.isCancelled)
                assertNull(model.state.value.busy)
            } finally {
                api.updateGate?.complete(Unit)
                update.cancel()
                withTimeout(5_000) { update.join() }
            }
        } finally {
            api.refreshGate?.complete(Unit)
        }
        withTimeout(5_000) { refresh.join() }
        assertEquals("rev-2", model.state.value.detail?.revision)
        assertEquals(ChannelTarget.New, model.state.value.channel?.target)
        assertTrue("cancelled write must not discard the server read", model.state.value.channel!!.enabled)
        assertNull(model.state.value.loadError)
        assertNull(model.state.value.actionError)

        api.updateGate = null
        assertTrue(model.setEnabled(false))
        assertEquals("rev-2", api.changes.last().expectedRevision)
    }

    @Test fun failedUnbindKeepsInFlightServerRefreshAndSeparatesErrors() = runBlocking {
        val initial = ChannelDetail(cancelTestChannel.copy(enabled = true, state = "connected", revision = "rev-1"))
        val api = RefreshChannels(initial)
        val model = ChannelModel(api, "feishu")
        model.load()

        api.staleDetail = initial.copy(
            channel = initial.channel.copy(revision = "rev-2", state = "connected", account = ChannelAccount(name = "Server Owner")),
        )
        api.refreshGate = CompletableDeferred()
        api.refreshEntered = CompletableDeferred()
        val refresh = launch { model.load() }
        try {
            withTimeout(5_000) { api.refreshEntered.await() }

            api.unbindFailure = IOException("offline")
            assertFalse(model.unbind())
            assertNotNull(model.state.value.actionError)
            assertNull(model.state.value.loadError)
        } finally {
            api.refreshGate?.complete(Unit)
        }
        withTimeout(5_000) { refresh.join() }
        assertEquals("rev-2", model.state.value.detail?.revision)
        assertEquals("Server Owner", model.state.value.channel?.account?.name)
        assertNull(model.state.value.loadError)
        assertNotNull("action error stays separate from the read", model.state.value.actionError)
        assertEquals(model.state.value.actionError, model.state.value.error)
    }

    @Test fun loadAndActionErrorsAreKeptApart() = runBlocking {
        val initial = ChannelDetail(cancelTestChannel.copy(enabled = true, state = "connected", revision = "rev-1"))
        val api = RefreshChannels(initial)
        val model = ChannelModel(api, "feishu")
        model.load()

        api.updateFailure = IOException("update failed")
        assertFalse(model.setEnabled(false))
        val actionError = model.state.value.actionError
        assertNotNull(actionError)
        assertNull(model.state.value.loadError)

        api.refreshGate = CompletableDeferred()
        api.refreshEntered = CompletableDeferred()
        api.refreshFailure = IOException("refresh failed")
        val refresh = launch { model.load() }
        try {
            withTimeout(5_000) { api.refreshEntered.await() }
        } finally {
            api.refreshGate?.complete(Unit)
        }
        withTimeout(5_000) { refresh.join() }

        assertNotNull(model.state.value.loadError)
        assertEquals("action error must survive a failed read", actionError, model.state.value.actionError)
        assertEquals(actionError, model.state.value.error)
    }

    @Test fun completedBindingRefreshQueuesBehindInFlightLoad() = runBlocking {
        val initial = ChannelDetail(cancelTestChannel.copy(state = "not_connected", account = null, bind = "qr"))
        val api = BindingRefreshChannels(initial)
        val model = ChannelModel(api, "feishu")
        model.load()
        assertEquals(1, api.channelCalls)

        api.prompts += BindPrompt(step = "scan", kind = "qr", interval = 0, qr = BindQrCode(2, listOf("10", "01")))
        assertTrue(model.startBind())
        assertTrue(model.state.value.bind.active)

        val refreshGate = CompletableDeferred<Unit>()
        api.refreshGate = refreshGate
        api.refreshEntered = CompletableDeferred()
        val refresh = launch { model.load() }
        var queued: Job? = null
        try {
            withTimeout(5_000) { api.refreshEntered.await() }
            assertTrue(model.state.value.loading)

            api.prompts += BindPrompt(done = true, account = "Alice")
            assertTrue(model.catchUp())
            assertEquals("Alice", model.state.value.boundAs)
            assertEquals(1L, model.state.value.bindRefresh)
            assertFalse(model.state.value.bind.active)

            // The page's lifecycle refresh starts while the old read is in flight: it must queue, not be skipped.
            queued = launch(start = CoroutineStart.UNDISPATCHED) { model.load() }
            assertEquals(2, api.channelCalls)
        } finally {
            api.refreshGate = null
            refreshGate.complete(Unit)
            withTimeout(5_000) { refresh.join() }
            queued?.let { withTimeout(5_000) { it.join() } }
        }
        assertEquals(3, api.channelCalls)
        assertFalse(model.state.value.loading)
        assertEquals("connected", model.state.value.channel?.state)
    }

    @Test fun queuedRefreshRunsAfterInFlightReadIsCancelled() = runBlocking {
        val initial = ChannelDetail(cancelTestChannel.copy(enabled = true, state = "connected", revision = "rev-1"))
        val api = RefreshChannels(initial)
        val model = ChannelModel(api, "feishu")
        model.load()

        api.staleDetail = initial.copy(channel = initial.channel.copy(revision = "rev-2"))
        api.refreshGate = CompletableDeferred()
        api.refreshEntered = CompletableDeferred()
        val first = launch { model.load() }
        var queued: Job? = null
        try {
            withTimeout(5_000) { api.refreshEntered.await() }

            queued = launch(start = CoroutineStart.UNDISPATCHED) { model.load() }
            var thrown: Throwable? = null
            first.invokeOnCompletion { cause -> thrown = cause }
            first.cancel()
            withTimeout(5_000) { first.join() }
            assertTrue(first.isCancelled)
            assertTrue("cancelled read must fail with CancellationException", thrown is CancellationException)
            withTimeout(5_000) { api.entryFor(3).await() }
            assertEquals(3, api.channelCalls)
        } finally {
            api.refreshGate?.complete(Unit)
            withTimeout(5_000) { queued?.join() }
        }
        assertEquals(3, api.channelCalls)
        assertEquals("rev-2", model.state.value.detail?.revision)
        assertFalse(model.state.value.loading)
        assertNull(model.state.value.loadError)
    }

    @Test fun conflictRecoveryFreshReadClearsOldLoadError() = runBlocking {
        val initial = ChannelDetail(cancelTestChannel.copy(enabled = true, state = "connected", revision = "rev-1"))
        var current = initial
        var failRead = false
        var failUpdateWithMoved = true
        var channelCalls = 0
        val api = object : ChannelManagement {
            override val available = flowOf(true)
            override suspend fun channels(): List<HubChannel> = listOf(current.channel)
            override suspend fun channel(id: String): ChannelDetail {
                channelCalls++
                if (failRead) throw IOException("old read failed")
                return current
            }
            override suspend fun update(id: String, change: ChannelChange): ChannelDetail {
                if (failUpdateWithMoved) {
                    failUpdateWithMoved = false
                    throw ChannelSettingsMoved("moved", currentRevision = null)
                }
                current = current.copy(channel = current.channel.copy(enabled = change.enabled ?: current.channel.enabled))
                return current
            }
            override suspend fun bind(id: String, step: String?, values: Map<String, String>?): BindPrompt = error("unused")
            override suspend fun unbind(id: String): ChannelDetail = current
            override suspend fun test(id: String) {}
        }
        val model = ChannelModel(api, "feishu")
        model.load()
        assertEquals(1, channelCalls)
        failRead = true
        model.load()
        assertNotNull(model.state.value.loadError)
        assertEquals(2, channelCalls)

        failRead = false
        assertFalse(model.setEnabled(false))
        assertNotNull(model.state.value.conflict)
        assertNull(model.state.value.conflict?.currentRevision)
        assertNull(model.state.value.conflict?.latestDetail)

        assertTrue(model.applyDraftToLatest())
        assertEquals("conflict recovery must fetch a fresh revision first", 3, channelCalls)
        assertNull("fresh conflict read must clear the old read error", model.state.value.loadError)
        assertNull(model.state.value.actionError)
        assertNull(model.state.value.conflict)
    }
}

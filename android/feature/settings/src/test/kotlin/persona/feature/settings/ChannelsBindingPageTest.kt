package persona.feature.settings

import androidx.compose.ui.test.hasClickAction
import androidx.compose.ui.test.hasSetTextAction
import androidx.compose.ui.test.hasText
import androidx.compose.ui.test.isSelectable
import androidx.compose.ui.test.junit4.createComposeRule
import androidx.compose.ui.test.onAllNodesWithText
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performTextInput
import androidx.test.ext.junit.runners.AndroidJUnit4
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.flow.flowOf
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.annotation.Config
import persona.core.contracts.api.BindField
import persona.core.contracts.api.BindPrompt
import persona.core.contracts.api.ChannelAccount
import persona.core.contracts.api.ChannelChange
import persona.core.contracts.api.ChannelDetail
import persona.core.contracts.api.ChannelManagement
import persona.core.contracts.api.ChannelSettingsMoved
import persona.core.contracts.api.ChannelTarget
import persona.core.contracts.api.HubChannel
import persona.core.designsystem.PersonaTheme

private val bindingRaceChannel = HubChannel(
    id = "feishu",
    name = "Feishu Bot",
    kind = "im",
    source = "builtin",
    installed = true,
    enabled = true,
    state = "not_connected",
    bind = "fields",
    target = ChannelTarget.Main,
    revision = "rev-1",
)

private class BindingRaceChannels : ChannelManagement {
    override val available = flowOf(true)
    var current = ChannelDetail(bindingRaceChannel)
    val updateEntered = CompletableDeferred<Unit>()
    var updateGate = CompletableDeferred<Unit>()
    val refreshEntered = CompletableDeferred<Unit>()
    var refreshGate = CompletableDeferred<Unit>()
    var staleUpdateResponse: ChannelDetail? = null
    var channelCalls = 0
    var bindCalls = 0

    override suspend fun channels(): List<HubChannel> = listOf(current.channel)
    override suspend fun channel(id: String): ChannelDetail {
        channelCalls++
        val snapshot = current
        if (channelCalls > 1) {
            refreshEntered.complete(Unit)
            refreshGate.await()
        }
        return snapshot
    }
    override suspend fun update(id: String, change: ChannelChange): ChannelDetail {
        val target = change.target ?: current.channel.target
        val accepted = current.copy(channel = current.channel.copy(target = target))
        current = accepted
        val stale = staleUpdateResponse ?: accepted
        updateEntered.complete(Unit)
        updateGate.await()
        return stale
    }
    override suspend fun bind(id: String, step: String?, values: Map<String, String>?): BindPrompt {
        bindCalls++
        return if (step.isNullOrEmpty()) {
            BindPrompt(step = "credentials", fields = listOf(BindField("app_id", "App ID")))
        } else {
            current = current.copy(
                channel = current.channel.copy(
                    state = "connected",
                    account = ChannelAccount(name = "Alice"),
                ),
            )
            BindPrompt(done = true, account = "Alice")
        }
    }
    override suspend fun unbind(id: String): ChannelDetail = current
    override suspend fun test(id: String) {}
}

private class ConflictBindingChannels : ChannelManagement {
    override val available = flowOf(true)
    var current = ChannelDetail(bindingRaceChannel)
    var staleApplyResponse: ChannelDetail? = null
    var conflictRevision: String? = "rev-2"
    val internalGetEntered = CompletableDeferred<Unit>()
    var internalGetGate = CompletableDeferred<Unit>()
    val applyUpdateEntered = CompletableDeferred<Unit>()
    var applyUpdateGate = CompletableDeferred<Unit>()
    val refreshEntered = CompletableDeferred<Unit>()
    var refreshGate = CompletableDeferred<Unit>()
    var channelCalls = 0
    var updateCalls = 0

    override suspend fun channels(): List<HubChannel> = listOf(current.channel)
    override suspend fun channel(id: String): ChannelDetail {
        channelCalls++
        val snapshot = current
        if (channelCalls == 2 && conflictRevision == null) {
            internalGetEntered.complete(Unit)
            internalGetGate.await()
        } else if (channelCalls > 1) {
            refreshEntered.complete(Unit)
            refreshGate.await()
        }
        return snapshot
    }
    override suspend fun update(id: String, change: ChannelChange): ChannelDetail {
        updateCalls++
        if (updateCalls == 1) {
            throw ChannelSettingsMoved("moved", currentRevision = conflictRevision)
        }
        val target = change.target ?: current.channel.target
        val accepted = current.copy(channel = current.channel.copy(target = target))
        current = accepted
        val stale = staleApplyResponse ?: accepted
        if (conflictRevision != null) {
            applyUpdateEntered.complete(Unit)
            applyUpdateGate.await()
        }
        return stale
    }
    override suspend fun bind(id: String, step: String?, values: Map<String, String>?): BindPrompt {
        return if (step.isNullOrEmpty()) {
            BindPrompt(step = "credentials", fields = listOf(BindField("app_id", "App ID")))
        } else {
            current = current.copy(
                channel = current.channel.copy(
                    state = "connected",
                    account = ChannelAccount(name = "Alice"),
                ),
            )
            BindPrompt(done = true, account = "Alice")
        }
    }
    override suspend fun unbind(id: String): ChannelDetail = current
    override suspend fun test(id: String) {}
}

@RunWith(AndroidJUnit4::class)
@Config(sdk = [35], qualifiers = "en-w400dp-h3000dp-xhdpi")
class ChannelsBindingPageTest {
    @get:Rule val rule = createComposeRule()

    private fun show(api: ChannelManagement) {
        rule.setContent {
            PersonaTheme(darkTheme = false, reduceMotion = true) {
                ChannelPage(api, "feishu", onBack = {}, onOpen = {})
            }
        }
        rule.waitUntil(5_000) { rule.onAllNodesWithText("Send to").fetchSemanticsNodes().isNotEmpty() }
    }

    private fun startTargetChangeThenBind(api: BindingRaceChannels) {
        // Start an earlier target-change PUT that will answer late with an unbound snapshot.
        rule.onNodeWithText("Send to").performClick()
        val newChat = "New chat (starts with the next message)"
        rule.waitUntil(5_000) { rule.onAllNodes(isSelectable() and hasText(newChat)).fetchSemanticsNodes().isNotEmpty() }
        rule.onNode(isSelectable() and hasText(newChat)).performClick()
        rule.waitUntil(5_000) { api.updateEntered.isCompleted }

        // Bind through the real page controls while the target PUT is still in flight.
        rule.onNode(hasText("Link") and hasClickAction()).performClick()
        rule.waitUntil(5_000) { rule.onAllNodesWithText("App ID").fetchSemanticsNodes().isNotEmpty() }
        rule.onNode(hasSetTextAction()).performTextInput("cli_x")
        rule.onNodeWithText("Next").performClick()
        rule.waitUntil(5_000) { api.refreshEntered.isCompleted }
    }

    @Test fun lateUnboundTargetPutBeforeBoundRefreshStillShowsLinked() {
        val api = BindingRaceChannels()
        api.staleUpdateResponse = api.current.copy(
            channel = api.current.channel.copy(target = ChannelTarget.New, state = "not_connected", account = null),
        )
        try {
            show(api)

            startTargetChangeThenBind(api)
            api.updateGate.complete(Unit)
            rule.waitForIdle()
            api.refreshGate.complete(Unit)
            rule.waitUntil(5_000) { rule.onAllNodesWithText("Alice").fetchSemanticsNodes().isNotEmpty() }
            rule.waitForIdle()

            assertEquals(2, api.channelCalls)
            assertTrue(rule.onAllNodesWithText("Alice").fetchSemanticsNodes().isNotEmpty())
            assertTrue(rule.onAllNodes(hasText("Link") and hasClickAction()).fetchSemanticsNodes().isEmpty())
        } finally {
            api.updateGate.complete(Unit)
            api.refreshGate.complete(Unit)
        }
    }

    private fun startConflictApplyThenBind(
        api: ConflictBindingChannels,
        applyStarted: CompletableDeferred<Unit> = api.applyUpdateEntered,
    ) {
        rule.onNodeWithText("Send to").performClick()
        val newChat = "New chat (starts with the next message)"
        rule.waitUntil(5_000) { rule.onAllNodes(isSelectable() and hasText(newChat)).fetchSemanticsNodes().isNotEmpty() }
        rule.onNode(isSelectable() and hasText(newChat)).performClick()
        rule.waitUntil(5_000) { rule.onAllNodesWithText("Apply my changes").fetchSemanticsNodes().isNotEmpty() }
        rule.onNodeWithText("Apply my changes").performClick()
        rule.waitUntil(5_000) { applyStarted.isCompleted }

        // Bind through the real page controls while the conflict recovery request is still in flight.
        rule.onNode(hasText("Link") and hasClickAction()).performClick()
        rule.waitUntil(5_000) { rule.onAllNodesWithText("App ID").fetchSemanticsNodes().isNotEmpty() }
        rule.onNode(hasSetTextAction()).performTextInput("cli_x")
        rule.onNodeWithText("Next").performClick()
        rule.waitUntil(5_000) { api.refreshEntered.isCompleted }
    }

    private fun assertLinkedAndConflictCleared(api: ConflictBindingChannels) {
        assertEquals(2, api.channelCalls)
        assertEquals(2, api.updateCalls)
        assertTrue(rule.onAllNodesWithText("Alice").fetchSemanticsNodes().isNotEmpty())
        assertTrue(rule.onAllNodes(hasText("Link") and hasClickAction()).fetchSemanticsNodes().isEmpty())
        assertTrue(rule.onAllNodesWithText("Apply my changes").fetchSemanticsNodes().isEmpty())
    }

    @Test fun lateUnboundConflictRecoveryPutBeforeBoundRefreshStillShowsLinked() {
        val api = ConflictBindingChannels()
        api.staleApplyResponse = api.current.copy(
            channel = api.current.channel.copy(target = ChannelTarget.New, state = "not_connected", account = null),
        )
        try {
            show(api)

            startConflictApplyThenBind(api)
            api.applyUpdateGate.complete(Unit)
            rule.waitForIdle()
            api.refreshGate.complete(Unit)
            rule.waitUntil(5_000) { rule.onAllNodesWithText("Alice").fetchSemanticsNodes().isNotEmpty() }
            rule.waitForIdle()

            assertLinkedAndConflictCleared(api)
        } finally {
            api.applyUpdateGate.complete(Unit)
            api.refreshGate.complete(Unit)
        }
    }

    @Test fun lateUnboundConflictRecoveryPutAfterBoundRefreshStillShowsLinked() {
        val api = ConflictBindingChannels()
        api.staleApplyResponse = api.current.copy(
            channel = api.current.channel.copy(target = ChannelTarget.New, state = "not_connected", account = null),
        )
        try {
            show(api)

            startConflictApplyThenBind(api)
            api.refreshGate.complete(Unit)
            rule.waitUntil(5_000) { rule.onAllNodesWithText("Alice").fetchSemanticsNodes().isNotEmpty() }
            api.applyUpdateGate.complete(Unit)
            rule.waitForIdle()

            assertLinkedAndConflictCleared(api)
        } finally {
            api.applyUpdateGate.complete(Unit)
            api.refreshGate.complete(Unit)
        }
    }

    private fun assertStaleInternalGetSkippedPutAndStaysLinked(api: ConflictBindingChannels) {
        assertEquals(3, api.channelCalls)
        assertEquals("a stale conflict read must not send the old PUT", 1, api.updateCalls)
        assertTrue(rule.onAllNodesWithText("Alice").fetchSemanticsNodes().isNotEmpty())
        assertTrue(rule.onAllNodes(hasText("Link") and hasClickAction()).fetchSemanticsNodes().isEmpty())
        assertTrue(rule.onAllNodesWithText("Apply my changes").fetchSemanticsNodes().isEmpty())
    }

    @Test fun lateUnboundConflictReadBeforeBoundRefreshStillShowsLinked() {
        val api = ConflictBindingChannels().apply { conflictRevision = null }
        try {
            show(api)

            startConflictApplyThenBind(api, api.internalGetEntered)
            api.internalGetGate.complete(Unit)
            rule.waitForIdle()
            api.refreshGate.complete(Unit)
            rule.waitUntil(5_000) { rule.onAllNodesWithText("Alice").fetchSemanticsNodes().isNotEmpty() }
            rule.waitForIdle()

            assertStaleInternalGetSkippedPutAndStaysLinked(api)
        } finally {
            api.internalGetGate.complete(Unit)
            api.refreshGate.complete(Unit)
        }
    }

    @Test fun lateUnboundConflictReadAfterBoundRefreshStillShowsLinked() {
        val api = ConflictBindingChannels().apply { conflictRevision = null }
        try {
            show(api)

            startConflictApplyThenBind(api, api.internalGetEntered)
            api.refreshGate.complete(Unit)
            rule.waitUntil(5_000) { rule.onAllNodesWithText("Alice").fetchSemanticsNodes().isNotEmpty() }
            api.internalGetGate.complete(Unit)
            rule.waitForIdle()

            assertStaleInternalGetSkippedPutAndStaysLinked(api)
        } finally {
            api.internalGetGate.complete(Unit)
            api.refreshGate.complete(Unit)
        }
    }

    @Test fun lateUnboundTargetPutAfterBoundRefreshStillShowsLinked() {
        val api = BindingRaceChannels()
        api.staleUpdateResponse = api.current.copy(
            channel = api.current.channel.copy(target = ChannelTarget.New, state = "not_connected", account = null),
        )
        try {
            show(api)

            startTargetChangeThenBind(api)
            api.refreshGate.complete(Unit)
            rule.waitUntil(5_000) { rule.onAllNodesWithText("Alice").fetchSemanticsNodes().isNotEmpty() }
            api.updateGate.complete(Unit)
            rule.waitForIdle()

            assertEquals(2, api.channelCalls)
            assertTrue(rule.onAllNodesWithText("Alice").fetchSemanticsNodes().isNotEmpty())
            assertTrue(rule.onAllNodes(hasText("Link") and hasClickAction()).fetchSemanticsNodes().isEmpty())
        } finally {
            api.updateGate.complete(Unit)
            api.refreshGate.complete(Unit)
        }
    }
}

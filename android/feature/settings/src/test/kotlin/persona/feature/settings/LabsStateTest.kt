package persona.feature.settings

import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeout
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import persona.core.contracts.api.ASSISTANT_CONFIGURATION_CONFLICT_CODE
import persona.core.contracts.api.AssistantConfig
import persona.core.contracts.api.AssistantConfigUpdate
import persona.core.contracts.api.HubCodedFailure
import persona.core.contracts.api.TodosV2AutoSeen
import persona.core.designsystem.UiText

class LabsStateTest {
    private class FakeLabsApi(
        private var current: AssistantConfig,
        private val onUpdate: ((AssistantConfigUpdate) -> AssistantConfig)? = null,
    ) : LabsAssistantApi {
        var configCalls = 0
        val updates = mutableListOf<AssistantConfigUpdate>()

        fun setServerConfig(next: AssistantConfig) {
            current = next
        }

        override suspend fun config(): AssistantConfig {
            configCalls++
            return current
        }

        override suspend fun updateConfig(update: AssistantConfigUpdate): AssistantConfig {
            updates += update
            val next = onUpdate?.invoke(update) ?: current.copy(
                timelineHighlights = update.timelineHighlights ?: current.timelineHighlights,
                agentsHighlights = update.agentsHighlights ?: current.agentsHighlights,
                collaborationRoles = update.collaborationRoles ?: current.collaborationRoles,
            )
            current = next
            return next
        }
    }

    private class ConflictError(message: String = "setting changed") : Exception(message), HubCodedFailure {
        override val status: Int = 409
        override val code: String = ASSISTANT_CONFIGURATION_CONFLICT_CODE
    }

    private class ConcurrentConflictApi(
        private val initial: AssistantConfig,
        private val firstResponse: AssistantConfig,
        private val secondResponse: AssistantConfig,
    ) : LabsAssistantApi {
        val firstEntered = CompletableDeferred<Unit>()
        val secondEntered = CompletableDeferred<Unit>()
        val firstGate = CompletableDeferred<Unit>()
        val secondGate = CompletableDeferred<Unit>()
        var configCalls = 0

        override suspend fun config(): AssistantConfig {
            configCalls++
            return when (configCalls) {
                1 -> initial
                2 -> {
                    firstEntered.complete(Unit)
                    firstGate.await()
                    firstResponse
                }
                else -> {
                    secondEntered.complete(Unit)
                    secondGate.await()
                    secondResponse
                }
            }
        }

        override suspend fun updateConfig(update: AssistantConfigUpdate): AssistantConfig = throw ConflictError()
    }

    @Test fun togglesEveryFlagWithExpectedCasAndSyncsImmediately() = runTest {
        val api = FakeLabsApi(
            AssistantConfig(
                manager = "assistant",
                timelineHighlights = false,
                agentsHighlights = false,
                collaborationRoles = false,
            ),
        )
        val synced = mutableListOf<Pair<AssistantConfig, Boolean>>()
        val controller = LabsController("assistant", api, onSynced = { cfg, fromWrite -> synced += cfg to fromWrite })

        controller.load()
        assertEquals(1, api.configCalls)
        assertEquals(1, synced.size)
        assertFalse(synced.last().second)

        controller.toggle(AssistantLabFlag.TimelineHighlights, true)
        assertEquals(AssistantConfigUpdate(timelineHighlights = true, expectedTimelineHighlights = false), api.updates[0])
        assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
        assertEquals(LabsNoticeKind.Info, controller.state.value.notice?.kind)
        assertEquals(R.string.settings_labs_saved, controller.state.value.notice?.messageRes)
        assertTrue(synced.last().second)

        controller.toggle(AssistantLabFlag.AgentsHighlights, true)
        assertEquals(AssistantConfigUpdate(agentsHighlights = true, expectedAgentsHighlights = false), api.updates[1])
        assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.AgentsHighlights))

        val roleFlag = AssistantLabFlag.CollaborationRoles
        assertFalse(roleFlag.defaultValue)
        assertEquals(false, controller.state.value.valueOf(roleFlag))
        controller.toggle(roleFlag, true)
        assertEquals(AssistantConfigUpdate(collaborationRoles = true, expectedCollaborationRoles = false), api.updates.last())
        assertEquals(true, synced.last().first.collaborationRoles)
        controller.toggle(roleFlag, false)
        assertEquals(AssistantConfigUpdate(collaborationRoles = false, expectedCollaborationRoles = true), api.updates.last())
        assertEquals(false, controller.state.value.valueOf(roleFlag))
    }

    @Test fun liveCollaborationRoleChangesWinOverEarlierReadsForTheirOwnerOnly() = runTest {
        val started = CompletableDeferred<Unit>()
        val response = CompletableDeferred<AssistantConfig>()
        val flag = AssistantLabFlag.CollaborationRoles
        val api = object : LabsAssistantApi {
            override suspend fun config(): AssistantConfig {
                started.complete(Unit)
                return response.await()
            }
            override suspend fun updateConfig(update: AssistantConfigUpdate): AssistantConfig = error("Unexpected write")
        }
        val controller = LabsController("work", api, initialConfig = AssistantConfig(manager = "work", collaborationRoles = false))
        val load = launch { controller.load() }
        started.await()
        controller.syncCollaborationRoles(AssistantConfig(manager = "other", collaborationRoles = true))
        assertEquals(false, controller.state.value.valueOf(flag))
        controller.syncCollaborationRoles(AssistantConfig(manager = "work", collaborationRoles = true))
        response.complete(AssistantConfig(manager = "work", collaborationRoles = false))
        load.join()
        assertEquals(true, controller.state.value.valueOf(flag))
    }

    @Test fun equalValuedRoleSnapshotStillInvalidatesAnEarlierRead() = runTest {
        val started = CompletableDeferred<Unit>()
        val response = CompletableDeferred<AssistantConfig>()
        val flag = AssistantLabFlag.CollaborationRoles
        val api = object : LabsAssistantApi {
            override suspend fun config(): AssistantConfig {
                started.complete(Unit)
                return response.await()
            }
            override suspend fun updateConfig(update: AssistantConfigUpdate): AssistantConfig = error("Unexpected write")
        }
        val controller = LabsController(
            "work",
            api,
            initialConfig = AssistantConfig(manager = "work", collaborationRoles = true),
        )
        val load = launch { controller.load() }
        started.await()
        // Same value as the snapshot already held: it is still newer evidence and fences the older read.
        controller.syncCollaborationRoles(AssistantConfig(manager = "work", collaborationRoles = true))
        response.complete(AssistantConfig(manager = "work", collaborationRoles = false))
        load.join()
        assertEquals(true, controller.state.value.valueOf(flag))
    }

    @Test fun conflict409AutoRefreshesAuthoritativeConfigAndShowsNonSilentNotice() = runTest {
        lateinit var api: FakeLabsApi
        api = FakeLabsApi(
            current = AssistantConfig(
                manager = "assistant",
                timelineHighlights = true,
                agentsHighlights = false,
            ),
            onUpdate = {
                api.setServerConfig(
                    AssistantConfig(
                        manager = "assistant",
                        timelineHighlights = false,
                        agentsHighlights = true,
                    ),
                )
                throw ConflictError()
            },
        )
        val synced = mutableListOf<AssistantConfig>()
        val controller = LabsController("assistant", api, onSynced = { cfg, _ -> synced += cfg })

        controller.load()
        assertEquals(1, api.configCalls)

        controller.toggle(AssistantLabFlag.TimelineHighlights, false)
        // Expected CAS was sent, 409 triggered automatic refresh, latest values synced, error notice surfaced.
        assertEquals(AssistantConfigUpdate(timelineHighlights = false, expectedTimelineHighlights = true), api.updates.single())
        assertEquals(2, api.configCalls)
        assertEquals(false, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
        assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.AgentsHighlights))
        assertTrue(controller.state.value.savingFlags.isEmpty())
        assertEquals(LabsNoticeKind.Error, controller.state.value.notice?.kind)
        assertEquals(R.string.settings_labs_conflict, controller.state.value.notice?.messageRes)
        assertEquals(true, synced.last().agentsHighlights)
    }

    @Test fun nonConflictFailureKeepsConfirmedValueAndShowsErrorNotice() = runTest {
        val api = FakeLabsApi(
            current = AssistantConfig(manager = "assistant", timelineHighlights = true),
            onUpdate = { throw IllegalStateException("hub offline") },
        )
        val controller = LabsController("assistant", api)
        controller.load()

        controller.toggle(AssistantLabFlag.TimelineHighlights, false)
        assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
        assertTrue(controller.state.value.savingFlags.isEmpty())
        assertEquals(LabsNoticeKind.Error, controller.state.value.notice?.kind)
        assertEquals(R.string.settings_labs_save_failed, controller.state.value.notice?.messageRes)
        assertEquals(
            UiText.Res(persona.core.designsystem.R.string.designsystem_reason_unknown),
            controller.state.value.notice?.detail,
        )
    }

    @Test fun olderHubNullFlagsNeverSendWrites() = runTest {
        val api = FakeLabsApi(AssistantConfig(manager = "assistant"))
        val controller = LabsController("assistant", api)
        controller.load()

        for (flag in AssistantLabFlag.entries) {
            assertNull(controller.state.value.valueOf(flag))
            controller.toggle(flag, true)
            controller.toggle(flag, false)
        }
        assertTrue(api.updates.isEmpty())
    }

    @Test fun outOfOrderPutResponsesKeepLaterSavedSwitch() = runTest {
        val firstEntered = CompletableDeferred<Unit>()
        val secondEntered = CompletableDeferred<Unit>()
        val firstGate = CompletableDeferred<Unit>()
        val secondGate = CompletableDeferred<Unit>()
        var server = AssistantConfig(
            manager = "assistant",
            timelineHighlights = false,
            agentsHighlights = false,
        )
        val api = object : LabsAssistantApi {
            override suspend fun config(): AssistantConfig = server
            override suspend fun updateConfig(update: AssistantConfigUpdate): AssistantConfig {
                val applied = server.copy(
                    timelineHighlights = update.timelineHighlights ?: server.timelineHighlights,
                    agentsHighlights = update.agentsHighlights ?: server.agentsHighlights,
                )
                server = applied
                if (update.timelineHighlights != null) {
                    firstEntered.complete(Unit)
                    firstGate.await()
                } else {
                    secondEntered.complete(Unit)
                    secondGate.await()
                }
                return applied
            }
        }
        val synced = mutableListOf<AssistantConfig>()
        val controller = LabsController("assistant", api, onSynced = { cfg, _ -> synced += cfg })
        controller.load()

        val timeline = launch { controller.toggle(AssistantLabFlag.TimelineHighlights, true) }
        val agents = launch { controller.toggle(AssistantLabFlag.AgentsHighlights, true) }
        try {
            withTimeout(5_000) { firstEntered.await() }
            withTimeout(5_000) { secondEntered.await() }

            // The newer PUT (agents) answers first; the older full config response arrives later.
            secondGate.complete(Unit)
            withTimeout(5_000) { agents.join() }
            assertTrue(controller.state.value.valueOf(AssistantLabFlag.AgentsHighlights)!!)
            firstGate.complete(Unit)
            withTimeout(5_000) { timeline.join() }

            assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
            assertTrue(
                "stale full response must not overwrite the later saved switch",
                controller.state.value.valueOf(AssistantLabFlag.AgentsHighlights)!!,
            )
            assertEquals(true, synced.last().timelineHighlights)
            assertEquals(true, synced.last().agentsHighlights)
        } finally {
            firstGate.complete(Unit)
            secondGate.complete(Unit)
            withTimeout(5_000) { timeline.join() }
            withTimeout(5_000) { agents.join() }
        }
    }

    @Test fun oldConflictRefreshCannotOverwriteNewerSavedConfig() = runTest {
        val conflictReadEntered = CompletableDeferred<Unit>()
        val conflictReadGate = CompletableDeferred<Unit>()
        var server = AssistantConfig(
            manager = "assistant",
            timelineHighlights = false,
            agentsHighlights = false,
        )
        var configCalls = 0
        val api = object : LabsAssistantApi {
            override suspend fun config(): AssistantConfig {
                configCalls++
                val snapshot = server
                if (configCalls == 2) {
                    conflictReadEntered.complete(Unit)
                    conflictReadGate.await()
                }
                return snapshot
            }
            override suspend fun updateConfig(update: AssistantConfigUpdate): AssistantConfig {
                if (update.timelineHighlights != null) throw ConflictError()
                server = server.copy(agentsHighlights = update.agentsHighlights ?: server.agentsHighlights)
                return server
            }
        }
        val synced = mutableListOf<AssistantConfig>()
        val controller = LabsController("assistant", api, onSynced = { cfg, _ -> synced += cfg })
        controller.load()
        assertEquals(1, configCalls)

        val conflicting = launch { controller.toggle(AssistantLabFlag.TimelineHighlights, true) }
        try {
            withTimeout(5_000) { conflictReadEntered.await() }
            controller.toggle(AssistantLabFlag.AgentsHighlights, true)
            assertTrue(controller.state.value.valueOf(AssistantLabFlag.AgentsHighlights)!!)

            // The conflict GET captured the old config before the newer save and answers after it.
            conflictReadGate.complete(Unit)
            withTimeout(5_000) { conflicting.join() }
            assertTrue(
                "old conflict refresh must not overwrite newer config",
                controller.state.value.valueOf(AssistantLabFlag.AgentsHighlights)!!,
            )
            assertTrue(controller.state.value.configAuthoritative)
            assertEquals(true, synced.last().agentsHighlights)
        } finally {
            conflictReadGate.complete(Unit)
            withTimeout(5_000) { conflicting.join() }
        }
    }

    @Test fun concurrentConflictRefreshesKeepNewerConfigWhenOldReturnsFirst() = runTest {
        runConcurrentConflictRefreshes(newerReturnsFirst = false)
    }

    @Test fun concurrentConflictRefreshesKeepNewerConfigWhenNewerReturnsFirst() = runTest {
        runConcurrentConflictRefreshes(newerReturnsFirst = true)
    }

    private suspend fun kotlinx.coroutines.test.TestScope.runConcurrentConflictRefreshes(newerReturnsFirst: Boolean) {
        val old = AssistantConfig(
            manager = "assistant",
            timelineHighlights = false,
            agentsHighlights = false,
        )
        val newer = AssistantConfig(
            manager = "assistant",
            timelineHighlights = true,
            agentsHighlights = true,
        )
        val api = ConcurrentConflictApi(initial = old, firstResponse = old, secondResponse = newer)
        val synced = mutableListOf<AssistantConfig>()
        val controller = LabsController("assistant", api, onSynced = { cfg, _ -> synced += cfg })
        controller.load()

        val timeline = launch { controller.toggle(AssistantLabFlag.TimelineHighlights, true) }
        try {
            withTimeout(5_000) { api.firstEntered.await() }
            val agents = launch { controller.toggle(AssistantLabFlag.AgentsHighlights, true) }
            try {
                withTimeout(5_000) { api.secondEntered.await() }
                if (newerReturnsFirst) {
                    api.secondGate.complete(Unit)
                    withTimeout(5_000) { agents.join() }
                    api.firstGate.complete(Unit)
                    withTimeout(5_000) { timeline.join() }
                } else {
                    api.firstGate.complete(Unit)
                    withTimeout(5_000) { timeline.join() }
                    api.secondGate.complete(Unit)
                    withTimeout(5_000) { agents.join() }
                }
                assertEquals(3, api.configCalls)
                assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.TimelineHighlights))
                assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.AgentsHighlights))
                assertTrue(controller.state.value.configAuthoritative)
                assertEquals(true, synced.last().timelineHighlights)
                assertEquals(true, synced.last().agentsHighlights)
            } finally {
                api.firstGate.complete(Unit)
                api.secondGate.complete(Unit)
                withTimeout(5_000) { timeline.join() }
                withTimeout(5_000) { agents.join() }
            }
        } finally {
            api.firstGate.complete(Unit)
            api.secondGate.complete(Unit)
            withTimeout(5_000) { timeline.join() }
        }
    }

    @Test fun lateTodosResponseDoesNotOverwriteNewerLabsSwitch() = runTest {
        val initial = AssistantConfig(
            manager = "assistant",
            timelineHighlights = false,
            agentsHighlights = false,
            todosV2AutoSeen = TodosV2AutoSeen.OFF,
        )
        val todosEntered = CompletableDeferred<Unit>()
        val todosGate = CompletableDeferred<Unit>()
        var server = initial
        val api = object : LabsAssistantApi {
            override suspend fun config(): AssistantConfig = server
            override suspend fun updateConfig(update: AssistantConfigUpdate): AssistantConfig {
                val applied = server.copy(
                    timelineHighlights = update.timelineHighlights ?: server.timelineHighlights,
                    agentsHighlights = update.agentsHighlights ?: server.agentsHighlights,
                    collaborationRoles = update.collaborationRoles ?: server.collaborationRoles,
                    todosV2AutoSeen = update.todosV2AutoSeen ?: server.todosV2AutoSeen,
                )
                server = applied
                if (update.todosV2AutoSeen != null) {
                    todosEntered.complete(Unit)
                    todosGate.await()
                }
                return applied
            }
        }
        val controller = LabsController("assistant", api)
        controller.load()
        val snapshotApplied = mutableListOf<AssistantConfig>()
        val todos = TodosV2AttentionPrefsController(
            shownManagerId = "assistant",
            requestManager = null,
            assistantApi = api,
            initialConfig = initial,
            onConfigSaved = { updated ->
                controller.syncTodosV2Config(updated)?.let(snapshotApplied::add)
            },
        )
        val todosSave = launch { todos.saveAutoSeen(TodosV2AutoSeen.SUBTASKS) }
        try {
            withTimeout(5_000) { todosEntered.await() }
            controller.toggle(AssistantLabFlag.AgentsHighlights, true)
            assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.AgentsHighlights))

            // The Todos PUT response arrives after the later Labs switch was saved and applied.
            todosGate.complete(Unit)
            withTimeout(5_000) { todosSave.join() }
            assertEquals(true, controller.state.value.valueOf(AssistantLabFlag.AgentsHighlights))
            assertEquals(TodosV2AutoSeen.SUBTASKS, controller.state.value.config?.todosV2AutoSeen)
            assertEquals(true, snapshotApplied.last().agentsHighlights)
            assertEquals(TodosV2AutoSeen.SUBTASKS, snapshotApplied.last().todosV2AutoSeen)
        } finally {
            todosGate.complete(Unit)
            withTimeout(5_000) { todosSave.join() }
        }
    }

    @Test fun demoNullApiPerformsZeroNetworkWork() = runTest {
        val controller = LabsController("assistant", api = null)
        controller.load()
        controller.toggle(AssistantLabFlag.TimelineHighlights, false)
        assertFalse(controller.state.value.loading)
        assertNull(controller.state.value.config)
        assertNull(controller.state.value.notice)
    }
}

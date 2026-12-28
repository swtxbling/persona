package persona.feature.settings

import androidx.annotation.StringRes
import androidx.compose.runtime.Immutable
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import persona.core.contracts.api.AssistantConfig
import persona.core.contracts.api.AssistantConfigUpdate
import persona.core.contracts.api.AssistantManagement
import persona.core.contracts.api.AssistantRefused
import persona.core.contracts.api.HubCodedFailure
import persona.core.contracts.api.hubCodedFailure
import persona.core.contracts.api.isAssistantConfigurationConflict
import persona.core.designsystem.UiText

/**
 * Assistant-scoped Labs trials backed by `GET`/`PUT /api/v1/assistant` with optimistic-lock CAS (`expected_*`).
 * Order mirrors the Android Settings › Labs assistant section.
 */
internal enum class AssistantLabFlag(
    val wireKey: String,
    val defaultValue: Boolean,
    @param:StringRes val titleRes: Int,
    @param:StringRes val subtitleRes: Int,
) {
    TimelineHighlights(
        wireKey = "timeline_highlights",
        defaultValue = false,
        titleRes = R.string.settings_labs_timeline_highlights_title,
        subtitleRes = R.string.settings_labs_timeline_highlights_subtitle,
    ),
    AgentsHighlights(
        wireKey = "agents_highlights",
        defaultValue = false,
        titleRes = R.string.settings_labs_agents_highlights_title,
        subtitleRes = R.string.settings_labs_agents_highlights_subtitle,
    ),
    CollaborationRoles(
        wireKey = "collaboration_roles",
        defaultValue = false,
        titleRes = R.string.settings_roles_title,
        subtitleRes = R.string.settings_roles_labs_subtitle,
    ),
}

internal fun AssistantConfig.labValue(flag: AssistantLabFlag): Boolean? = when (flag) {
    AssistantLabFlag.TimelineHighlights -> timelineHighlights
    AssistantLabFlag.AgentsHighlights -> agentsHighlights
    AssistantLabFlag.CollaborationRoles -> collaborationRoles
}

private fun AssistantConfig.withLabValue(flag: AssistantLabFlag, value: Boolean): AssistantConfig = when (flag) {
    AssistantLabFlag.TimelineHighlights -> copy(timelineHighlights = value)
    AssistantLabFlag.AgentsHighlights -> copy(agentsHighlights = value)
    AssistantLabFlag.CollaborationRoles -> copy(collaborationRoles = value)
}

internal fun labConfigUpdate(
    flag: AssistantLabFlag,
    nextValue: Boolean,
    expectedValue: Boolean,
): AssistantConfigUpdate = when (flag) {
    AssistantLabFlag.TimelineHighlights -> AssistantConfigUpdate(
        timelineHighlights = nextValue,
        expectedTimelineHighlights = expectedValue,
    )
    AssistantLabFlag.AgentsHighlights -> AssistantConfigUpdate(
        agentsHighlights = nextValue,
        expectedAgentsHighlights = expectedValue,
    )
    AssistantLabFlag.CollaborationRoles -> AssistantConfigUpdate(
        collaborationRoles = nextValue,
        expectedCollaborationRoles = expectedValue,
    )
}

/** Narrow Labs transport surface over [AssistantManagement] so state logic stays cleanly testable. */
internal interface LabsAssistantApi {
    suspend fun config(): AssistantConfig
    suspend fun updateConfig(update: AssistantConfigUpdate): AssistantConfig
}

internal fun AssistantManagement.labsApi(): LabsAssistantApi = object : LabsAssistantApi {
    override suspend fun config(): AssistantConfig = this@labsApi.config()
    override suspend fun updateConfig(update: AssistantConfigUpdate): AssistantConfig = this@labsApi.updateConfig(update)
}

internal enum class LabsNoticeKind { Info, Error }

@Immutable
internal data class LabsNotice(
    val kind: LabsNoticeKind,
    @param:StringRes val messageRes: Int,
    val detail: UiText? = null,
)

@Immutable
internal data class LabsUiState(
    val loading: Boolean = false,
    val savingFlags: Set<AssistantLabFlag> = emptySet(),
    val config: AssistantConfig? = null,
    val configAuthoritative: Boolean = config != null,
    val loadError: UiText? = null,
    val notice: LabsNotice? = null,
) {
    fun valueOf(flag: AssistantLabFlag): Boolean? = config?.labValue(flag)
    fun isSaving(flag: AssistantLabFlag): Boolean = flag in savingFlags
}

/**
 * Manages loading and optimistic-lock (`expected_*`) updates for one selected assistant's Labs flags.
 * Older hubs omitting fields produce `null` values and never receive writes; 409 conflicts trigger an
 * immediate authoritative refresh and surface a non-silent notice.
 */
internal class LabsController(
    private val owner: String,
    private val api: LabsAssistantApi?,
    private val onSynced: suspend (config: AssistantConfig, fromWrite: Boolean) -> Unit = { _, _ -> },
    initialConfig: AssistantConfig? = null,
    private val reconcileScope: CoroutineScope? = null,
) {
    private val mutableState = MutableStateFlow(LabsUiState(config = initialConfig, configAuthoritative = false))
    val state: StateFlow<LabsUiState> = mutableState.asStateFlow()
    private val syncMutex = Mutex()
    private var generation = 0L
    private var writeGeneration = 0L
    private var rolesGeneration = 0L
    private var todosGeneration = 0L
    private var conflictReadSequence = 0L
    private var publishedConflictSequence = 0L
    private val conflictPublishLock = Any()

    private fun ownerMatches(config: AssistantConfig): Boolean =
        config.manager.isNullOrBlank() || config.manager == owner

    /** An assistant-settings refresh can arrive while this page has a read or write in flight. */
    fun syncCollaborationRoles(snapshot: AssistantConfig) {
        if (!ownerMatches(snapshot)) return
        // Even an equal-valued snapshot invalidates reads that started before it: the snapshot is newer
        // evidence about the roles field and an older read must not restore its stale value.
        rolesGeneration++
        if (state.value.config?.collaborationRoles == snapshot.collaborationRoles) return
        mutableState.update {
            it.copy(config = (it.config ?: snapshot).copy(collaborationRoles = snapshot.collaborationRoles))
        }
    }

    private fun AssistantConfig.withLatestRoles(atStart: Long): AssistantConfig =
        if (rolesGeneration == atStart) this else copy(collaborationRoles = state.value.config?.collaborationRoles)

    private fun AssistantConfig.withLatestTodos(atStart: Long): AssistantConfig =
        if (todosGeneration == atStart) this else {
            val latest = state.value.config
            if (latest == null) this else copy(
                todosV2AutoSeen = latest.todosV2AutoSeen,
                todosV2PendingReviewSlaHours = latest.todosV2PendingReviewSlaHours,
                todosV2CanWaitSlaHours = latest.todosV2CanWaitSlaHours,
                todosV2FoldChildren = latest.todosV2FoldChildren,
                todosV2QuietHours = latest.todosV2QuietHours,
                todosV2DigestWindowMinutes = latest.todosV2DigestWindowMinutes,
            )
        }

    suspend fun load() {
        val client = api ?: return
        val loadGen = ++generation
        val writeAtStart = writeGeneration
        val rolesAtStart = rolesGeneration
        val todosAtStart = todosGeneration
        val conflictPublishedAtStart = publishedConflictSequence
        mutableState.update { it.copy(loading = true, loadError = null) }
        try {
            val loaded = client.config().withLatestRoles(rolesAtStart).withLatestTodos(todosAtStart)
            if (loadGen != generation || writeAtStart != writeGeneration ||
                conflictPublishedAtStart != publishedConflictSequence
            ) return
            if (!ownerMatches(loaded)) {
                mutableState.update { it.copy(loadError = UiText.Plain("")) }
                return
            }
            mutableState.update { it.copy(config = loaded, configAuthoritative = true, loadError = null) }
            syncBestEffort(fromWrite = false)
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            if (loadGen != generation || writeAtStart != writeGeneration ||
                conflictPublishedAtStart != publishedConflictSequence
            ) return
            mutableState.update {
                it.copy(loadError = settingsFailureReasonText(e, UiText.Res(persona.core.designsystem.R.string.designsystem_reason_unknown)))
            }
        } finally {
            if (loadGen == generation) mutableState.update { it.copy(loading = false) }
        }
    }

    suspend fun toggle(flag: AssistantLabFlag, nextValue: Boolean) {
        val client = api ?: return
        val currentConfig = mutableState.value.config ?: return
        val current = currentConfig.labValue(flag) ?: return
        if (current == nextValue || flag in mutableState.value.savingFlags) return

        val rolesAtStart = rolesGeneration
        val todosAtStart = todosGeneration
        mutableState.update { it.copy(savingFlags = it.savingFlags + flag, notice = null) }
        var reconcileAfterWrite = false
        val confirmed = try {
            val response = client.updateConfig(labConfigUpdate(flag, nextValue = nextValue, expectedValue = current))
            val updated = response.withLatestRoles(rolesAtStart).withLatestTodos(todosAtStart)
            if (!ownerMatches(updated) || updated.labValue(flag) != nextValue) {
                refreshAfterMismatchOrConflict(client, R.string.settings_labs_save_unconfirmed)
            } else {
                writeGeneration++
                var merged: AssistantConfig? = null
                mutableState.update { prev ->
                    val next = (prev.config ?: updated).withLabValue(flag, nextValue)
                    merged = next
                    prev.copy(
                        config = next,
                        configAuthoritative = true,
                        notice = LabsNotice(LabsNoticeKind.Info, R.string.settings_labs_saved),
                    )
                }
                merged
            }
        } catch (cancelled: CancellationException) {
            // The write may already have reached the hub. Fence reads sent before it and reconcile from a
            // fresh read on the page scope when the caller itself was cancelled.
            writeGeneration++
            mutableState.update { it.copy(savingFlags = it.savingFlags - flag) }
            reconcileScope?.launch { load() }
            throw cancelled
        } catch (e: Exception) {
            if (isAssistantConfigurationConflict(e)) {
                refreshAfterMismatchOrConflict(client, R.string.settings_labs_conflict)
            } else {
                mutableState.update {
                    it.copy(
                        notice = LabsNotice(
                            kind = LabsNoticeKind.Error,
                            messageRes = R.string.settings_labs_save_failed,
                            detail = settingsFailureReasonText(e, UiText.Res(persona.core.designsystem.R.string.designsystem_reason_unknown)),
                        ),
                    )
                }
                if (isExplicitRefusal(e)) {
                    // The hub definitely refused the write: a read already in flight is still current.
                    if (!mutableState.value.configAuthoritative && !mutableState.value.loading) {
                        reconcileAfterWrite = true
                    }
                } else {
                    // Timeout or a lost response: the hub may have saved it. A read sent before the write
                    // must not settle the page; fence it and fetch a post-write authoritative config.
                    writeGeneration++
                    reconcileAfterWrite = true
                }
                null
            }
        } finally {
            mutableState.update { it.copy(savingFlags = it.savingFlags - flag) }
        }
        if (reconcileAfterWrite) load()
        if (confirmed != null) syncBestEffort(fromWrite = true)
    }

    fun dismissNotice() {
        mutableState.update { it.copy(notice = null) }
    }

    /** Merges only the fields owned by the TodosV2 section from its save response. */
    fun syncTodosV2Config(config: AssistantConfig): AssistantConfig? {
        if (!ownerMatches(config)) return null
        todosGeneration++
        var merged: AssistantConfig? = null
        mutableState.update { prev ->
            val next = (prev.config ?: config).copy(
                todosV2AutoSeen = config.todosV2AutoSeen,
                todosV2PendingReviewSlaHours = config.todosV2PendingReviewSlaHours,
                todosV2CanWaitSlaHours = config.todosV2CanWaitSlaHours,
                todosV2FoldChildren = config.todosV2FoldChildren,
                todosV2QuietHours = config.todosV2QuietHours,
                todosV2DigestWindowMinutes = config.todosV2DigestWindowMinutes,
            )
            merged = next
            prev.copy(config = next, configAuthoritative = true)
        }
        return merged
    }

    /** Backwards-compatible entry point for a TodosV2 save response. */
    fun syncAuthoritativeConfig(config: AssistantConfig) {
        syncTodosV2Config(config)
    }

    suspend fun publishLatestConfig() {
        syncBestEffort(fromWrite = false)
    }

    private suspend fun refreshAfterMismatchOrConflict(
        client: LabsAssistantApi,
        @StringRes messageRes: Int,
    ): AssistantConfig? {
        val readGen = generation
        val writeAtStart = writeGeneration
        val rolesAtStart = rolesGeneration
        val todosAtStart = todosGeneration
        val conflictSeq = ++conflictReadSequence
        val refreshed = try {
            client.config().withLatestRoles(rolesAtStart).withLatestTodos(todosAtStart).takeIf(::ownerMatches)
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
            null
        }
        val accepted = synchronized(conflictPublishLock) {
            if (readGen != generation || writeAtStart != writeGeneration ||
                conflictSeq < publishedConflictSequence
            ) {
                false
            } else {
                if (refreshed != null) publishedConflictSequence = conflictSeq
                mutableState.update {
                    it.copy(
                        config = refreshed ?: it.config,
                        configAuthoritative = it.configAuthoritative || refreshed != null,
                        notice = LabsNotice(LabsNoticeKind.Error, messageRes),
                    )
                }
                true
            }
        }
        if (!accepted) return null
        return refreshed
    }

    private fun isExplicitRefusal(error: Throwable): Boolean {
        val chain = generateSequence(error) { it.cause }.take(16).toList()
        if (chain.any { it is AssistantRefused }) return true
        val coded: HubCodedFailure? = hubCodedFailure(error)
        return coded?.status in 400..499
    }

    private suspend fun syncBestEffort(fromWrite: Boolean) {
        try {
            syncMutex.withLock {
                val latest = state.value.config ?: return@withLock
                onSynced(latest, fromWrite)
            }
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
            // The Labs page already holds the confirmed hub response; background refresh errors stay non-fatal.
        }
    }
}

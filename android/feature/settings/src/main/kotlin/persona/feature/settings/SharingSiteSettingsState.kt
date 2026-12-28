package persona.feature.settings

import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import persona.core.contracts.api.HubCodedFailure
import persona.core.contracts.api.SharingSite
import persona.core.contracts.api.SharingSiteApi
import persona.core.contracts.api.SharingSiteOrigin
import persona.core.designsystem.UiText

internal enum class SharingSiteSavedNotice { Saved, RestoredDefault, Cleared }

internal enum class SharingSiteSaveDisabledReason { EmptyOptional, EmptyPrivate, Unchanged }

internal data class SharingSiteSettingsUiState(
    val site: SharingSite? = null,
    val suggestedPublicOrigin: String? = null,
    val draftOrigin: String = "",
    val loading: Boolean = false,
    val saving: Boolean = false,
    val olderHub: Boolean = false,
    /** Failure of the page read; kept separate from a save failure so reconciliation cannot erase it by mistake. */
    val loadErrorCode: String? = null,
    /** Failure of the last save attempt; preserved while a queued read still returns the pre-save address. */
    val saveErrorCode: String? = null,
    val savedNotice: SharingSiteSavedNotice? = null,
    /** The page owns this reconciliation so a cancelled save or reconnect cannot drop the queued read. */
    val reconcilePending: Boolean = false,
) {
    /** One slot for callers that only show one error; a save failure wins over a read failure. */
    val errorCode: String? get() = saveErrorCode ?: loadErrorCode
    val trimmedDraft: String get() = draftOrigin.trim()
    val hasOrigin: Boolean get() = site?.origin?.isNotBlank() == true
    val isCustomOrigin: Boolean get() = site?.source == SharingSite.SOURCE_SETTINGS && hasOrigin
    val canSaveDraft: Boolean
        get() = !loading && !saving && site?.canEdit == true &&
            trimmedDraft.isNotEmpty() && (!isCustomOrigin || trimmedDraft != site.origin)
    val canRevertToHubAddress: Boolean
        get() = !loading && !saving && site?.canEdit == true && isCustomOrigin
    val saveDisabledReason: SharingSiteSaveDisabledReason?
        get() {
            if (loading || saving || site?.canEdit != true || canSaveDraft) return null
            return when {
                trimmedDraft.isNotEmpty() && isCustomOrigin && trimmedDraft == site.origin -> SharingSiteSaveDisabledReason.Unchanged
                hasOrigin -> SharingSiteSaveDisabledReason.EmptyOptional
                else -> SharingSiteSaveDisabledReason.EmptyPrivate
            }
        }
}

/** Controller for Settings › Hub › Sharing links (`GET`/`PUT /api/v1/sharing/site`). */
internal class SharingSiteSettingsModel(private val api: SharingSiteApi) {
    private val mutable = MutableStateFlow(
        SharingSiteSettingsUiState(suggestedPublicOrigin = SharingSiteOrigin.publicOrigin(api.connectedHubUrl)),
    )
    val state: StateFlow<SharingSiteSettingsUiState> = mutable.asStateFlow()
    private var loadGeneration = 0L
    private var saveGeneration = 0L
    /** The address shown before the last save, used to recognize a queued read that still returns it. */
    private var preSaveOrigin: String? = null
    /** The address the last save targeted, used to confirm only a read that returns that exact address. */
    private var saveTargetOrigin: String? = null

    fun updateDraft(value: String) {
        mutable.update { current ->
            if (current.saving) current else current.copy(
                draftOrigin = value,
                loadErrorCode = null,
                saveErrorCode = null,
                savedNotice = null,
            )
        }
    }

    private fun requestReconcile() {
        mutable.update { it.copy(reconcilePending = true) }
    }

    suspend fun load() {
        if (mutable.value.saving) {
            // The page came back online (or the user refreshed) while the save was in flight. Remember it and
            // let the page reconcile after the save finishes instead of dropping the only refresh.
            requestReconcile()
            return
        }
        if (mutable.value.loading) return
        performLoad()
    }

    private suspend fun performLoad() {
        val ticket = ++loadGeneration
        val suggested = SharingSiteOrigin.publicOrigin(api.connectedHubUrl)
        mutable.update {
            it.copy(
                loading = true,
                olderHub = false,
                loadErrorCode = null,
                reconcilePending = false,
                suggestedPublicOrigin = suggested,
            )
        }
        try {
            val loaded = api.site()
            if (ticket == loadGeneration) mutable.update { current ->
                val original = preSaveOrigin
                val target = saveTargetOrigin
                val hasSaveResult = current.saveErrorCode != null || current.savedNotice != null
                val confirmedSave = hasSaveResult && target != null && loaded.origin == target
                val staleOriginalAfterSave = hasSaveResult && !confirmedSave &&
                    original != null && loaded.origin == original
                when {
                    staleOriginalAfterSave -> {
                        // A queued read from before the save returned the old address: do not clear the save
                        // failure, the user's draft, or the saved notice with it.
                        current.copy(
                            olderHub = false,
                            loadErrorCode = null,
                            suggestedPublicOrigin = SharingSiteOrigin.publicOrigin(api.connectedHubUrl),
                        )
                    }
                    current.saveErrorCode != null && !confirmedSave -> {
                        // An external change to a third address is not confirmation of this save: keep the
                        // failure and draft while showing the authoritative server address.
                        current.copy(
                            site = loaded,
                            olderHub = false,
                            loadErrorCode = null,
                            suggestedPublicOrigin = SharingSiteOrigin.publicOrigin(api.connectedHubUrl),
                        )
                    }
                    else -> {
                        val saveWasConfirmed = current.saveErrorCode != null && confirmedSave
                        preSaveOrigin = null
                        saveTargetOrigin = null
                        current.copy(
                            site = loaded,
                            draftOrigin = if (loaded.source == SharingSite.SOURCE_SETTINGS) loaded.origin else "",
                            olderHub = false,
                            loadErrorCode = null,
                            saveErrorCode = if (saveWasConfirmed) null else current.saveErrorCode,
                            suggestedPublicOrigin = SharingSiteOrigin.publicOrigin(api.connectedHubUrl),
                        )
                    }
                }
            }
        } catch (cancelled: CancellationException) {
            mutable.update { it.copy(reconcilePending = true) }
            throw cancelled
        } catch (error: Exception) {
            if (ticket == loadGeneration) {
                val coded = error as? HubCodedFailure
                if (isMissingSharingSiteEndpoint(coded)) {
                    mutable.update {
                        it.copy(site = null, olderHub = true, loadErrorCode = null)
                    }
                } else {
                    mutable.update {
                        it.copy(loadErrorCode = coded?.code ?: "site_unavailable")
                    }
                }
            }
        } finally {
            mutable.update { it.copy(loading = false) }
        }
    }

    suspend fun saveDraft() {
        val current = mutable.value
        if (!current.canSaveDraft) return
        save(current.trimmedDraft)
    }

    suspend fun useSuggestedOrigin() {
        val current = mutable.value
        val suggested = current.suggestedPublicOrigin ?: return
        if (current.loading || current.saving || current.site?.canEdit != true) return
        save(suggested)
    }

    suspend fun useHubAddress() {
        if (!mutable.value.canRevertToHubAddress) return
        save("")
    }

    suspend fun save(origin: String) {
        if (mutable.value.saving) return
        val ticket = ++saveGeneration
        loadGeneration++
        val trimmed = origin.trim()
        preSaveOrigin = mutable.value.site?.origin
        saveTargetOrigin = if (trimmed.isNotEmpty()) trimmed else mutable.value.site?.defaultOrigin?.trim().orEmpty()
        mutable.update { it.copy(saving = true, saveErrorCode = null, savedNotice = null) }
        try {
            val updated = api.setSite(trimmed)
            if (ticket != saveGeneration) return
            saveTargetOrigin = updated.origin
            loadGeneration++
            val notice = when {
                trimmed.isNotEmpty() -> SharingSiteSavedNotice.Saved
                updated.defaultOrigin.isNotBlank() -> SharingSiteSavedNotice.RestoredDefault
                else -> SharingSiteSavedNotice.Cleared
            }
            mutable.update {
                it.copy(
                    site = updated,
                    draftOrigin = if (updated.source == SharingSite.SOURCE_SETTINGS) updated.origin else "",
                    loadErrorCode = null,
                    saveErrorCode = null,
                    savedNotice = notice,
                    olderHub = false,
                    suggestedPublicOrigin = SharingSiteOrigin.publicOrigin(api.connectedHubUrl),
                )
            }
        } catch (cancelled: CancellationException) {
            // The write may have landed; let the page fetch the authoritative address after the save ends.
            mutable.update { it.copy(reconcilePending = true) }
            throw cancelled
        } catch (error: Exception) {
            if (ticket != saveGeneration) return
            loadGeneration++
            val coded = error as? HubCodedFailure
            mutable.update {
                it.copy(saveErrorCode = coded?.code ?: "site_unavailable")
            }
        } finally {
            mutable.update { it.copy(saving = false) }
        }
    }

    companion object {
        internal fun isMissingSharingSiteEndpoint(failure: HubCodedFailure?): Boolean {
            if (failure == null) return false
            if (failure.status in setOf(404, 405, 501)) return true
            return failure.code in setOf("route_not_found", "method_not_allowed", "not_implemented", "hub_outdated")
        }
    }
}

/** Plain-language mapping for `PUT /api/v1/sharing/site` error codes (preserving `site_same_as_app` for older hubs). */
internal fun sharingSiteErrorText(code: String?): UiText = UiText.Res(when (code) {
    "site_invalid" -> R.string.settings_sharing_site_invalid
    "site_private_address" -> R.string.settings_sharing_site_private_address
    "site_same_as_app" -> R.string.settings_sharing_site_same_as_app
    "site_conflict" -> R.string.settings_sharing_site_conflict
    "site_private_network" -> R.string.settings_sharing_site_private_network
    "site_config" -> R.string.settings_sharing_site_config
    "site_member_hub" -> R.string.settings_sharing_site_member_hub
    "site_needs_admin" -> R.string.settings_sharing_site_needs_admin
    else -> R.string.settings_sharing_site_failure
})

internal fun sharingSiteReadOnlyText(site: SharingSite): UiText = UiText.Res(when {
    site.reason == "config" -> R.string.settings_sharing_from_config
    site.reason == "private_network" -> R.string.settings_sharing_site_private_network
    site.reason == "member_hub" -> R.string.settings_sharing_site_member_hub
    site.privateNetwork && site.origin.isBlank() -> R.string.settings_sharing_private_needs_admin
    else -> R.string.settings_sharing_site_needs_admin
})

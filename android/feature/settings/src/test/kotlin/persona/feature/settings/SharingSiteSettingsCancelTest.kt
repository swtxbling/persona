package persona.feature.settings

import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.launch
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.withTimeout
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import persona.core.contracts.api.AgentShareFailure
import persona.core.contracts.api.SharingSite
import persona.core.contracts.api.SharingSiteApi
import persona.core.designsystem.UiText

private val defaultSharingSite = SharingSite(
    origin = "https://persona.example.com",
    defaultOrigin = "https://persona.example.com",
    source = SharingSite.SOURCE_DEFAULT,
    ready = true,
    http = false,
    privateNetwork = false,
    canEdit = true,
)

private class GatedSharingSiteApi(
    var current: SharingSite = defaultSharingSite,
    override val connectedHubUrl: String? = "https://persona.example.com",
) : SharingSiteApi {
    var siteGate: CompletableDeferred<Unit>? = null
    var siteEntered = CompletableDeferred<Unit>()
    var saveGate: CompletableDeferred<Unit>? = null
    var saveEntered = CompletableDeferred<Unit>()
    var loadError: Exception? = null
    var saveError: Exception? = null
    var serverSite: SharingSite? = null
    var siteCalls = 0
    var saveCalls = 0

    override suspend fun site(): SharingSite {
        siteCalls++
        val snapshot = serverSite ?: current
        siteGate?.let { waiting ->
            siteEntered.complete(Unit)
            waiting.await()
        }
        loadError?.let { throw it }
        return snapshot
    }

    override suspend fun setSite(origin: String): SharingSite {
        saveCalls++
        saveGate?.let { waiting ->
            saveEntered.complete(Unit)
            waiting.await()
        }
        saveError?.let { throw it }
        current = if (origin.isEmpty()) {
            current.copy(
                origin = current.defaultOrigin,
                source = if (current.defaultOrigin.isNotBlank()) SharingSite.SOURCE_DEFAULT else "",
                ready = current.defaultOrigin.isNotBlank(),
                privateNetwork = current.defaultOrigin.isBlank(),
            )
        } else {
            current.copy(
                origin = origin,
                source = SharingSite.SOURCE_SETTINGS,
                ready = true,
                http = origin.startsWith("http://"),
                privateNetwork = false,
            )
        }
        return current
    }
}

class SharingSiteSettingsCancelTest {
    @Test fun loadCancellationResetsLoadingAndAllowsRetry() = runTest {
        val api = GatedSharingSiteApi().apply { siteGate = CompletableDeferred() }
        val model = SharingSiteSettingsModel(api)
        assertReturnsWhileInFlight(api.siteEntered) { model.load() }
        assertFalse(model.state.value.loading)
        assertNull(model.state.value.site)

        api.siteGate = null
        model.load()
        assertEquals("https://persona.example.com", model.state.value.site?.origin)
        assertFalse(model.state.value.loading)
        assertEquals(2, api.siteCalls)
    }

    @Test fun saveCancellationResetsSavingAndAllowsRetry() = runTest {
        val api = GatedSharingSiteApi()
        val model = SharingSiteSettingsModel(api)
        model.load()
        model.updateDraft("https://share.example.com")
        api.saveGate = CompletableDeferred()
        assertReturnsWhileInFlight(api.saveEntered) { model.saveDraft() }
        assertFalse(model.state.value.saving)
        assertTrue("a cancelled save must leave reconciliation to the page", model.state.value.reconcilePending)
        assertTrue(model.state.value.canSaveDraft)

        api.saveGate = null
        model.load()
        assertFalse(model.state.value.reconcilePending)
        model.updateDraft("https://share.example.com")
        model.saveDraft()
        assertFalse(model.state.value.saving)
        assertEquals("https://share.example.com", model.state.value.site?.origin)
        assertEquals(SharingSiteSavedNotice.Saved, model.state.value.savedNotice)
        assertEquals(2, api.saveCalls)
    }

    @Test fun loadAndSaveReentryGuardsIgnoreConcurrentCalls() = runTest {
        val api = GatedSharingSiteApi().apply { siteGate = CompletableDeferred() }
        val model = SharingSiteSettingsModel(api)
        val loading = launch { model.load() }
        try {
            withTimeout(5_000) { api.siteEntered.await() }
            assertTrue(model.state.value.loading)
            model.load()
            assertEquals(1, api.siteCalls)
        } finally {
            api.siteGate?.complete(Unit)
        }
        withTimeout(5_000) { loading.join() }
        assertFalse(model.state.value.loading)

        model.updateDraft("https://share.example.com")
        api.saveGate = CompletableDeferred()
        val saving = launch { model.saveDraft() }
        try {
            withTimeout(5_000) { api.saveEntered.await() }
            assertTrue(model.state.value.saving)
            model.updateDraft("https://changed.example.com")
            assertEquals("https://share.example.com", model.state.value.draftOrigin)
            model.saveDraft()
            model.save("https://other.example.com")
            assertEquals(1, api.saveCalls)
        } finally {
            api.saveGate?.complete(Unit)
        }
        withTimeout(5_000) { saving.join() }
        assertFalse(model.state.value.saving)
        assertEquals("https://share.example.com", model.state.value.site?.origin)
    }

    @Test fun missingEndpointStatuses404And405ReportOlderHub() = runTest {
        for (failure in listOf(
            AgentShareFailure("route_not_found", 404),
            AgentShareFailure("method_not_allowed", 405),
            AgentShareFailure("unexpected", 404),
            AgentShareFailure("", 405),
            AgentShareFailure("route_not_found", 500),
            AgentShareFailure("hub_outdated", 500),
            AgentShareFailure("method_not_allowed", 501),
        )) {
            val api = GatedSharingSiteApi().apply { loadError = failure }
            val model = SharingSiteSettingsModel(api)
            model.load()
            assertTrue("status=${failure.status} code=${failure.code}", model.state.value.olderHub)
            assertNull(model.state.value.site)
            assertNull(model.state.value.errorCode)
            assertFalse(model.state.value.loading)
        }
    }

    @Test fun nonMissingLoadFailureMapsErrorCodeInsteadOfOlderHub() = runTest {
        val coded = GatedSharingSiteApi().apply { loadError = AgentShareFailure("site_conflict", 500) }
        val codedModel = SharingSiteSettingsModel(coded)
        codedModel.load()
        assertEquals("site_conflict", codedModel.state.value.errorCode)
        assertFalse(codedModel.state.value.olderHub)
        assertFalse(codedModel.state.value.loading)

        val generic = GatedSharingSiteApi().apply { loadError = IllegalStateException("offline") }
        val genericModel = SharingSiteSettingsModel(generic)
        genericModel.load()
        assertEquals("site_unavailable", genericModel.state.value.errorCode)
        assertFalse(genericModel.state.value.olderHub)
        assertFalse(genericModel.state.value.loading)
    }

    @Test fun loadStartedBeforeSaveDoesNotOverwriteSavedSite() = runTest {
        val api = GatedSharingSiteApi().apply { siteGate = CompletableDeferred() }
        val model = SharingSiteSettingsModel(api)
        val loading = launch { model.load() }
        try {
            withTimeout(5_000) { api.siteEntered.await() }
            assertTrue(model.state.value.loading)

            model.save("https://new.example.com")
            assertEquals("https://new.example.com", model.state.value.site?.origin)
            assertFalse(model.state.value.saving)
        } finally {
            api.siteGate?.complete(Unit)
        }
        withTimeout(5_000) { loading.join() }
        assertFalse(model.state.value.loading)
        assertEquals("https://new.example.com", model.state.value.site?.origin)
        assertNull(model.state.value.errorCode)
    }

    @Test fun loadDuringSaveReconcilesToFinalServerLinkAfterSaveEnds() = runTest {
        val api = GatedSharingSiteApi().apply { saveGate = CompletableDeferred() }
        val model = SharingSiteSettingsModel(api)
        model.load()
        model.updateDraft("https://new.example.com")
        val saving = launch { model.saveDraft() }
        try {
            withTimeout(5_000) { api.saveEntered.await() }
            assertTrue(model.state.value.saving)

            model.load()
            assertEquals("load waits for the save instead of running beside it", 1, api.siteCalls)
            assertTrue(model.state.value.reconcilePending)

            api.serverSite = defaultSharingSite.copy(
                origin = "https://final.example.com",
                source = SharingSite.SOURCE_SETTINGS,
            )
        } finally {
            api.saveGate?.complete(Unit)
        }
        withTimeout(5_000) { saving.join() }
        assertTrue("the queued refresh is handed to the page", model.state.value.reconcilePending)
        assertEquals(1, api.siteCalls)
        assertFalse(model.state.value.loading)
        assertFalse(model.state.value.saving)

        model.load()
        assertEquals("the coalesced refresh runs after the save", 2, api.siteCalls)
        assertFalse(model.state.value.loading)
        assertFalse(model.state.value.reconcilePending)
        assertEquals("https://final.example.com", model.state.value.site?.origin)
        assertEquals("https://final.example.com", model.state.value.draftOrigin)
        assertNull(model.state.value.errorCode)
    }

    @Test fun lostSaveResponseStillReconcilesToFinalServerLink() = runTest {
        val api = GatedSharingSiteApi().apply { saveGate = CompletableDeferred() }
        val model = SharingSiteSettingsModel(api)
        model.load()
        model.updateDraft("https://final.example.com")
        val saving = launch { model.saveDraft() }
        try {
            withTimeout(5_000) { api.saveEntered.await() }

            model.load()
            assertEquals(1, api.siteCalls)
            api.serverSite = defaultSharingSite.copy(
                origin = "https://final.example.com",
                source = SharingSite.SOURCE_SETTINGS,
            )
            api.saveError = java.io.IOException("response lost")
        } finally {
            api.saveGate?.complete(Unit)
        }
        withTimeout(5_000) { saving.join() }
        assertTrue(model.state.value.reconcilePending)
        assertEquals(1, api.siteCalls)
        model.load()
        assertEquals(2, api.siteCalls)
        assertFalse(model.state.value.loading)
        assertFalse(model.state.value.saving)
        assertEquals("https://final.example.com", model.state.value.site?.origin)
        assertNull(model.state.value.errorCode)
    }

    @Test fun saveFailureCodesMapToUserTextAndDraftClearsNotices() = runTest {
        val api = GatedSharingSiteApi()
        val model = SharingSiteSettingsModel(api)
        model.load()
        model.updateDraft("https://share.example.com")
        api.saveError = AgentShareFailure("site_conflict", 409)
        model.saveDraft()
        assertEquals("site_conflict", model.state.value.errorCode)
        assertFalse(model.state.value.saving)
        assertNull(model.state.value.savedNotice)

        model.updateDraft("https://other.example.com")
        assertNull(model.state.value.errorCode)
        assertNull(model.state.value.savedNotice)

        api.saveError = IllegalStateException("offline")
        model.saveDraft()
        assertEquals("site_unavailable", model.state.value.errorCode)

        api.saveError = null
        model.saveDraft()
        assertEquals(SharingSiteSavedNotice.Saved, model.state.value.savedNotice)
        assertNull(model.state.value.errorCode)
        model.updateDraft("https://third.example.com")
        assertNull(model.state.value.savedNotice)
        assertNull(model.state.value.errorCode)
    }

    @Test fun loadAndSaveErrorsAreSeparateAndQueuedReadKeepsSaveFailure() = runTest {
        val api = GatedSharingSiteApi()
        val model = SharingSiteSettingsModel(api)
        model.load()
        model.updateDraft("https://new.example.com")

        api.saveError = AgentShareFailure("site_conflict", 409)
        model.saveDraft()
        assertEquals("site_conflict", model.state.value.saveErrorCode)
        assertNull(model.state.value.loadErrorCode)
        assertEquals("site_conflict", model.state.value.errorCode)

        // A queued read that still returns the pre-save address must not erase the save failure or the draft.
        api.saveError = null
        model.load()
        assertEquals("https://persona.example.com", model.state.value.site?.origin)
        assertEquals("site_conflict", model.state.value.saveErrorCode)
        assertNull(model.state.value.loadErrorCode)
        assertEquals("https://new.example.com", model.state.value.draftOrigin)
        assertNull(model.state.value.savedNotice)

        // A later read failure stays separate from the save failure; the save failure still wins the single slot.
        api.loadError = AgentShareFailure("site_unavailable", 500)
        model.load()
        assertEquals("site_unavailable", model.state.value.loadErrorCode)
        assertEquals("site_conflict", model.state.value.saveErrorCode)
        assertEquals("site_conflict", model.state.value.errorCode)
        assertFalse(model.state.value.olderHub)
    }

    @Test fun queuedReadReturningOriginalAddressPreservesSavedNoticeAndDraft() = runTest {
        val api = GatedSharingSiteApi()
        val model = SharingSiteSettingsModel(api)
        model.load()
        model.updateDraft("https://new.example.com")
        model.saveDraft()
        assertEquals(SharingSiteSavedNotice.Saved, model.state.value.savedNotice)
        assertEquals("https://new.example.com", model.state.value.site?.origin)

        // A queued read still returns the original address; the confirmed saved site and notice must stay.
        api.serverSite = defaultSharingSite
        model.load()
        assertEquals("https://new.example.com", model.state.value.site?.origin)
        assertEquals("https://new.example.com", model.state.value.draftOrigin)
        assertEquals(SharingSiteSavedNotice.Saved, model.state.value.savedNotice)
        assertNull(model.state.value.errorCode)
    }

    @Test fun pageReconciliationRunsAfterCancelledSave() = runTest {
        val api = GatedSharingSiteApi()
        val model = SharingSiteSettingsModel(api)
        model.load()
        model.updateDraft("https://new.example.com")
        api.saveGate = CompletableDeferred()
        val saving = launch { model.saveDraft() }
        try {
            withTimeout(5_000) { api.saveEntered.await() }
            saving.cancel()
            withTimeout(5_000) { saving.join() }
            assertTrue(saving.isCancelled)
            assertFalse(model.state.value.saving)
            assertTrue(model.state.value.reconcilePending)
        } finally {
            api.saveGate?.complete(Unit)
            saving.cancel()
            withTimeout(5_000) { saving.join() }
        }
        api.saveGate = null
        model.load()
        assertEquals(2, api.siteCalls)
        assertFalse(model.state.value.reconcilePending)
    }

    @Test fun externalThirdAddressDoesNotConfirmFailedSave() = runTest {
        val api = GatedSharingSiteApi()
        val model = SharingSiteSettingsModel(api)
        model.load()
        model.updateDraft("https://new.example.com")
        api.saveError = AgentShareFailure("site_conflict", 409)
        model.saveDraft()
        assertEquals("site_conflict", model.state.value.saveErrorCode)

        api.saveError = null
        api.serverSite = defaultSharingSite.copy(
            origin = "https://third.example.com",
            source = SharingSite.SOURCE_SETTINGS,
        )
        model.load()
        assertEquals("https://third.example.com", model.state.value.site?.origin)
        assertEquals("site_conflict", model.state.value.saveErrorCode)
        assertEquals("site_conflict", model.state.value.errorCode)
        assertEquals("https://new.example.com", model.state.value.draftOrigin)
        assertNull(model.state.value.savedNotice)
        assertNull(model.state.value.loadErrorCode)
    }

    @Test fun restoringOldDefaultAddressConfirmsFailedSave() = runTest {
        val oldOrigin = "https://old.example.com"
        val oldSite = defaultSharingSite.copy(
            origin = oldOrigin,
            defaultOrigin = oldOrigin,
            source = SharingSite.SOURCE_SETTINGS,
        )
        val api = GatedSharingSiteApi(current = oldSite)
        val model = SharingSiteSettingsModel(api)
        model.load()
        api.saveError = AgentShareFailure("site_conflict", 409)
        model.save("")
        assertEquals("site_conflict", model.state.value.saveErrorCode)

        api.saveError = null
        api.serverSite = oldSite.copy(source = SharingSite.SOURCE_DEFAULT)
        model.load()
        assertEquals(oldOrigin, model.state.value.site?.origin)
        assertNull(model.state.value.saveErrorCode)
        assertNull(model.state.value.errorCode)
        assertEquals("", model.state.value.draftOrigin)
    }

    @Test fun errorCodeMappingCoversEveryKnownCodeAndUnknownFallback() {
        assertEquals(UiText.Res(R.string.settings_sharing_site_invalid), sharingSiteErrorText("site_invalid"))
        assertEquals(UiText.Res(R.string.settings_sharing_site_private_address), sharingSiteErrorText("site_private_address"))
        assertEquals(UiText.Res(R.string.settings_sharing_site_same_as_app), sharingSiteErrorText("site_same_as_app"))
        assertEquals(UiText.Res(R.string.settings_sharing_site_conflict), sharingSiteErrorText("site_conflict"))
        assertEquals(UiText.Res(R.string.settings_sharing_site_private_network), sharingSiteErrorText("site_private_network"))
        assertEquals(UiText.Res(R.string.settings_sharing_site_config), sharingSiteErrorText("site_config"))
        assertEquals(UiText.Res(R.string.settings_sharing_site_member_hub), sharingSiteErrorText("site_member_hub"))
        assertEquals(UiText.Res(R.string.settings_sharing_site_needs_admin), sharingSiteErrorText("site_needs_admin"))
        assertEquals(UiText.Res(R.string.settings_sharing_site_failure), sharingSiteErrorText("site_unavailable"))
        assertEquals(UiText.Res(R.string.settings_sharing_site_failure), sharingSiteErrorText(null))
    }
}

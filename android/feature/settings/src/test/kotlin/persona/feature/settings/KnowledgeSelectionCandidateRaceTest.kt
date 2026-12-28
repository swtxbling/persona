package persona.feature.settings

import androidx.test.ext.junit.runners.AndroidJUnit4
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.emptyFlow
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import kotlinx.serialization.json.JsonObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.annotation.Config
import persona.core.contracts.api.KnowledgeDetail
import persona.core.contracts.api.KnowledgeList
import persona.core.contracts.api.KnowledgeSelection
import persona.core.contracts.api.KnowledgeSelectionCandidate
import persona.core.contracts.api.KnowledgeSelectionCandidates
import persona.core.contracts.api.KnowledgeSelectionChange
import persona.core.contracts.api.KnowledgeSelectionUnsupported
import persona.core.hub.HubError
import persona.core.hub.HubFailure

private class CandidateGate {
    val entered = CompletableDeferred<Unit>()
    val release = CompletableDeferred<KnowledgeSelectionCandidates>()
}

private class GatedCandidatesSelection(initial: JsonObject) : KnowledgeSelection {
    override val changes: Flow<KnowledgeSelectionChange> = emptyFlow()
    val gates = ArrayDeque<CandidateGate>()
    private val initialRoot = initial

    override suspend fun selection(): JsonObject = initialRoot
    override suspend fun put(document: JsonObject): JsonObject = document
    override suspend fun candidates(source: String): KnowledgeSelectionCandidates {
        val gate = gates.removeFirst()
        gate.entered.complete(Unit)
        return gate.release.await()
    }
    override suspend fun documents(): KnowledgeList = KnowledgeList()
    override suspend fun document(id: String): KnowledgeDetail = error("unused")
}

private fun candidatesFor(id: String) = KnowledgeSelectionCandidates(
    source = "messages",
    chats = listOf(KnowledgeSelectionCandidate(id = id, name = id, kind = "group", source = "messages", read = "none")),
)

@RunWith(AndroidJUnit4::class)
@Config(sdk = [35], qualifiers = "en")
class KnowledgeSelectionCandidateRaceTest {
    private fun model(): Pair<GatedCandidatesSelection, KnowledgeSelectionModel> {
        val api = GatedCandidatesSelection(KnowledgeSelectionDocument.defaults().root)
        return api to KnowledgeSelectionModel(api)
    }

    @Test fun staleSameSourceCandidatesResponseDoesNotOverwriteNewerResult() = runBlocking {
        val (api, model) = model()
        val oldGate = CandidateGate().also { api.gates += it }
        val newGate = CandidateGate().also { api.gates += it }
        val fresh = candidatesFor("fresh")
        val stale = candidatesFor("stale")

        val oldJob = launch { model.loadCandidates("messages") }
        val newJob = launch { model.loadCandidates("messages") }
        try {
            withTimeout(5_000) { oldGate.entered.await() }
            withTimeout(5_000) { newGate.entered.await() }

            newGate.release.complete(fresh)
            withTimeout(5_000) { newJob.join() }
            assertEquals(fresh, model.state.value.candidates)
            assertFalse(model.state.value.candidatesLoading)

            oldGate.release.complete(stale)
            withTimeout(5_000) { oldJob.join() }
            assertEquals("stale same-source response must not overwrite newer result", fresh, model.state.value.candidates)
            assertFalse(model.state.value.candidatesLoading)
        } finally {
            oldGate.release.complete(stale)
            newGate.release.complete(fresh)
            withTimeout(5_000) { oldJob.join() }
            withTimeout(5_000) { newJob.join() }
        }
    }

    @Test fun staleSameSourceCandidatesFailureDoesNotOverwriteNewerResult() = runBlocking {
        val (api, model) = model()
        val oldGate = CandidateGate().also { api.gates += it }
        val newGate = CandidateGate().also { api.gates += it }
        val fresh = candidatesFor("fresh")

        val oldJob = launch { model.loadCandidates("messages") }
        val newJob = launch { model.loadCandidates("messages") }
        try {
            withTimeout(5_000) { oldGate.entered.await() }
            withTimeout(5_000) { newGate.entered.await() }
            newGate.release.complete(fresh)
            withTimeout(5_000) { newJob.join() }
            assertEquals(fresh, model.state.value.candidates)

            oldGate.release.completeExceptionally(HubFailure(HubError.Server, "old failure", 500))
            withTimeout(5_000) { oldJob.join() }
            assertNull("stale failure must not surface over newer result", model.state.value.candidateError)
            assertEquals(fresh, model.state.value.candidates)
            assertFalse(model.state.value.candidatesLoading)
        } finally {
            oldGate.release.completeExceptionally(HubFailure(HubError.Server, "old failure", 500))
            newGate.release.complete(fresh)
            withTimeout(5_000) { oldJob.join() }
            withTimeout(5_000) { newJob.join() }
        }
    }

    @Test fun staleSameSourceUnsupportedDoesNotMarkNewerResultUnavailable() = runBlocking {
        val (api, model) = model()
        val oldGate = CandidateGate().also { api.gates += it }
        val newGate = CandidateGate().also { api.gates += it }
        val fresh = candidatesFor("fresh")

        val oldJob = launch { model.loadCandidates("messages") }
        val newJob = launch { model.loadCandidates("messages") }
        try {
            withTimeout(5_000) { oldGate.entered.await() }
            withTimeout(5_000) { newGate.entered.await() }
            newGate.release.complete(fresh)
            withTimeout(5_000) { newJob.join() }

            oldGate.release.completeExceptionally(KnowledgeSelectionUnsupported())
            withTimeout(5_000) { oldJob.join() }
            assertEquals(fresh, model.state.value.candidates)
            assertFalse(model.state.value.candidateUnavailable)
            assertNull(model.state.value.candidateError)
            assertFalse(model.state.value.candidatesLoading)
        } finally {
            oldGate.release.completeExceptionally(KnowledgeSelectionUnsupported())
            newGate.release.complete(fresh)
            withTimeout(5_000) { oldJob.join() }
            withTimeout(5_000) { newJob.join() }
        }
    }

    @Test fun staleSameSourceCancellationDoesNotClearNewerLoading() = runBlocking {
        val (api, model) = model()
        val oldGate = CandidateGate().also { api.gates += it }
        val newGate = CandidateGate().also { api.gates += it }
        val fresh = candidatesFor("fresh")

        val oldJob = launch { model.loadCandidates("messages") }
        val newJob = launch { model.loadCandidates("messages") }
        try {
            withTimeout(5_000) { oldGate.entered.await() }
            withTimeout(5_000) { newGate.entered.await() }

            oldJob.cancel()
            withTimeout(5_000) { oldJob.join() }
            assertTrue("old cancellation must not clear newer loading", model.state.value.candidatesLoading)
            assertNull(model.state.value.candidates)

            newGate.release.complete(fresh)
            withTimeout(5_000) { newJob.join() }
            assertEquals(fresh, model.state.value.candidates)
            assertFalse(model.state.value.candidatesLoading)
        } finally {
            oldGate.release.complete(candidatesFor("old"))
            newGate.release.complete(fresh)
            withTimeout(5_000) { oldJob.join() }
            withTimeout(5_000) { newJob.join() }
        }
    }

    @Test fun currentCandidateCancellationResetsLoading() = runBlocking {
        val (api, model) = model()
        val gate = CandidateGate().also { api.gates += it }
        assertReturnsWhileInFlight(gate.entered) { model.loadCandidates("messages") }
        assertFalse(model.state.value.candidatesLoading)
    }

    @Test fun mismatchedSourceResultBecomesRetryableError() = runBlocking {
        var calls = 0
        val api = object : KnowledgeSelection {
            override val changes: Flow<KnowledgeSelectionChange> = emptyFlow()
            override suspend fun selection(): JsonObject = KnowledgeSelectionDocument.defaults().root
            override suspend fun put(document: JsonObject): JsonObject = document
            override suspend fun candidates(source: String): KnowledgeSelectionCandidates {
                calls++
                return if (calls == 1) {
                    KnowledgeSelectionCandidates(
                        source = "other",
                        chats = listOf(KnowledgeSelectionCandidate(id = "bad", name = "Bad", kind = "group", source = "other", read = "whole")),
                    )
                } else {
                    candidatesFor("good")
                }
            }
            override suspend fun documents(): KnowledgeList = KnowledgeList()
            override suspend fun document(id: String): KnowledgeDetail = error("unused")
        }
        val model = KnowledgeSelectionModel(api)
        model.loadCandidates("messages")
        assertNull(model.state.value.candidates)
        assertFalse(model.state.value.candidatesLoading)
        assertNotNull("mismatched source must expose a retryable error", model.state.value.candidateError)

        model.loadCandidates("messages")
        assertEquals("good", model.state.value.candidates?.chats?.single()?.id)
        assertNull(model.state.value.candidateError)
        assertFalse(model.state.value.candidatesLoading)
    }

    @Test fun blankSourceStartsNoCandidateRequest() = runBlocking {
        val (api, model) = model()
        model.loadCandidates("   ")
        assertTrue(api.gates.isEmpty())
        assertFalse(model.state.value.candidatesLoading)
        assertNull(model.state.value.candidateSource)
    }
}

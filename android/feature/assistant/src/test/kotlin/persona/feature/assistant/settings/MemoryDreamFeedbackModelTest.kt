package persona.feature.assistant.settings

import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.launch
import kotlinx.coroutines.test.advanceTimeBy
import kotlinx.coroutines.test.runCurrent
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.withTimeout
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import persona.core.contracts.SessionKey
import persona.core.contracts.api.AssistantManagement
import persona.core.contracts.api.AssistantNotes
import persona.core.contracts.api.MemoryFile
import persona.core.contracts.api.Run
import persona.core.contracts.api.ScheduledTask
import persona.core.contracts.generated.MemoryDreamChange
import persona.core.contracts.generated.MemoryDreamKind
import persona.core.contracts.generated.MemoryDreamOperationID
import persona.core.contracts.generated.MemoryDreamRun
import persona.core.contracts.generated.MemoryDreamState
import persona.core.contracts.generated.MemoryDreamStatus
import persona.core.contracts.generated.MemoryDreamUndo
import java.io.IOException

private class FakeDreamManagement(
    var dreams: MemoryDreamStatus? = null,
) : AssistantManagement {
    var loadFailure: Exception? = null
    var undoFailure: Exception? = null
    var loadCalls = 0
    val undoIds = mutableListOf<String>()
    var loadGate: CompletableDeferred<Unit>? = null
    var loadEntered = CompletableDeferred<Unit>()
    var undoGate: CompletableDeferred<Unit>? = null
    var undoEntered = CompletableDeferred<Unit>()

    override suspend fun warm() {}
    override suspend fun endConversation(session: SessionKey) {}
    override suspend fun tasks(): List<ScheduledTask> = emptyList()
    override suspend fun saveTask(task: ScheduledTask): ScheduledTask = task
    override suspend fun deleteTask(id: String) {}
    override suspend fun runTask(id: String): SessionKey = error("unused")
    override suspend fun freshTask(id: String): ScheduledTask = error("unused")
    override suspend fun runs(): List<Run> = emptyList()
    override suspend fun notes(): AssistantNotes = AssistantNotes()
    override suspend fun setNotes(text: String) {}
    override suspend fun memory(): List<MemoryFile> = emptyList()
    override suspend fun saveMemory(name: String, content: String) {}
    override suspend fun deleteMemory(name: String) {}

    override suspend fun memoryDreams(): MemoryDreamStatus? {
        loadCalls++
        loadGate?.let { waiting ->
            loadEntered.complete(Unit)
            waiting.await()
        }
        loadFailure?.let { throw it }
        return dreams
    }

    override suspend fun undoMemoryDream(id: String): MemoryDreamStatus {
        undoIds += id
        undoGate?.let { waiting ->
            undoEntered.complete(Unit)
            waiting.await()
        }
        undoFailure?.let { throw it }
        val current = checkNotNull(dreams)
        fun undone(run: MemoryDreamRun): MemoryDreamRun =
            if (run.id.raw == id) run.copy(change = run.change?.copy(undo = MemoryDreamUndo.Undone)) else run
        val updated = current.copy(
            last = current.last?.let(::undone),
            history = current.history.map(::undone),
        )
        dreams = updated
        return updated
    }
}

private fun dreamRun(undo: MemoryDreamUndo, id: String): MemoryDreamRun = MemoryDreamRun(
    id = MemoryDreamOperationID(id),
    kind = MemoryDreamKind.Preferences,
    state = MemoryDreamState.Changed,
    change = MemoryDreamChange(undo = undo),
)

private fun dreamStatus(undo: MemoryDreamUndo, id: String = "run-1"): MemoryDreamStatus {
    val run = dreamRun(undo, id)
    return MemoryDreamStatus(last = run, history = listOf(run))
}

private fun twoAvailableDreams(): MemoryDreamStatus {
    val first = dreamRun(MemoryDreamUndo.Available, "run-1")
    val second = dreamRun(MemoryDreamUndo.Available, "run-2")
    return MemoryDreamStatus(last = first, history = listOf(first, second))
}

@OptIn(ExperimentalCoroutinesApi::class)
class MemoryDreamFeedbackModelTest {
    @Test fun loadFailureSetsReadFailedAndRetryClearsIt() = runTest {
        val api = FakeDreamManagement()
        api.loadFailure = IOException("offline")
        val model = MemoryDreamFeedbackModel(api)
        assertTrue(model.load())
        assertTrue(model.state.value.readFailed)
        assertNull(model.state.value.status)

        val expected = dreamStatus(MemoryDreamUndo.Available)
        api.loadFailure = null
        api.dreams = expected
        assertTrue(model.load())
        assertFalse(model.state.value.readFailed)
        assertEquals(expected, model.state.value.status)
    }

    @Test fun loadNullStatusReturnsFalseSoWatchStops() = runTest {
        val api = FakeDreamManagement()
        val model = MemoryDreamFeedbackModel(api)
        assertFalse(model.load())
        assertFalse(model.state.value.readFailed)
        model.watch()
        assertEquals(2, api.loadCalls)
    }

    @Test fun watchRefreshesEveryFiveSecondsUntilCancelled() = runTest {
        val api = FakeDreamManagement(dreamStatus(MemoryDreamUndo.Available))
        val model = MemoryDreamFeedbackModel(api)
        val job = launch { model.watch() }
        try {
            runCurrent()
            assertEquals(1, api.loadCalls)
            assertFalse(model.state.value.readFailed)

            advanceTimeBy(4_999)
            runCurrent()
            assertEquals("no read before the five-second interval", 1, api.loadCalls)
            advanceTimeBy(1)
            runCurrent()
            assertEquals(2, api.loadCalls)

            api.dreams = dreamStatus(MemoryDreamUndo.Undone, "run-2")
            advanceTimeBy(4_999)
            runCurrent()
            assertEquals("no read before the next five-second interval", 2, api.loadCalls)
            advanceTimeBy(1)
            runCurrent()
            assertEquals(3, api.loadCalls)
            assertEquals("run-2", model.state.value.status?.last?.id?.raw)
        } finally {
            job.cancel()
            withTimeout(5_000) { job.join() }
        }
        assertTrue(job.isCancelled)
        advanceTimeBy(10_000)
        runCurrent()
        assertEquals(3, api.loadCalls)
    }

    @Test fun watchKeepsRetryingAfterLoadFailure() = runTest {
        val api = FakeDreamManagement()
        api.loadFailure = IOException("offline")
        val model = MemoryDreamFeedbackModel(api)
        val job = launch { model.watch() }
        try {
            runCurrent()
            assertEquals(1, api.loadCalls)
            assertTrue(model.state.value.readFailed)

            advanceTimeBy(4_999)
            runCurrent()
            assertEquals(1, api.loadCalls)
            advanceTimeBy(1)
            runCurrent()
            assertEquals(2, api.loadCalls)
        } finally {
            job.cancel()
            withTimeout(5_000) { job.join() }
        }
        assertTrue(job.isCancelled)
    }

    @Test fun undoGuardsUnavailableBusyAndMissingRuns() = runTest {
        val unavailableApi = FakeDreamManagement(dreamStatus(MemoryDreamUndo.Conflict))
        val unavailableModel = MemoryDreamFeedbackModel(unavailableApi)
        unavailableModel.load()
        unavailableModel.undo("run-1")
        unavailableModel.undo("missing")
        assertTrue(unavailableApi.undoIds.isEmpty())
        assertNull(unavailableModel.state.value.undoing)

        val api = FakeDreamManagement(twoAvailableDreams())
        val model = MemoryDreamFeedbackModel(api)
        model.load()
        model.undo("missing")
        assertTrue("missing runs must not call undo", api.undoIds.isEmpty())
        assertNull(model.state.value.undoing)
        api.undoGate = CompletableDeferred()
        api.undoEntered = CompletableDeferred()
        val job = launch(start = CoroutineStart.UNDISPATCHED) { model.undo("run-1") }
        try {
            withTimeout(5_000) { api.undoEntered.await() }
            assertEquals("run-1", model.state.value.undoing)

            // A second undoable run is rejected while run-1 is busy, without touching the in-flight result.
            model.undo("run-2")
            assertEquals(listOf("run-1"), api.undoIds)
            assertNull(model.state.value.undoFailed)
        } finally {
            api.undoGate?.complete(Unit)
        }
        withTimeout(5_000) { job.join() }
        assertNull(model.state.value.undoing)
        assertNull(model.state.value.undoFailed)
        assertEquals(MemoryDreamUndo.Undone, model.state.value.run("run-1")?.change?.undo)
        assertEquals(MemoryDreamUndo.Available, model.state.value.run("run-2")?.change?.undo)

        // Once unlocked, run-2 is accepted and a failed attempt records its error.
        api.undoGate = null
        api.undoFailure = IOException("offline")
        model.undo("run-2")
        assertEquals(listOf("run-1", "run-2"), api.undoIds)
        assertNull(model.state.value.undoing)
        assertEquals("run-2", model.state.value.undoFailed)
        assertEquals(MemoryDreamUndo.Available, model.state.value.run("run-2")?.change?.undo)

        // Retrying clears that error before the request goes out, and the retry is accepted once the gate opens.
        api.undoFailure = null
        api.undoGate = CompletableDeferred()
        api.undoEntered = CompletableDeferred()
        val retry = launch(start = CoroutineStart.UNDISPATCHED) { model.undo("run-2") }
        try {
            withTimeout(5_000) { api.undoEntered.await() }
            assertNull("error must be clear before retrying", model.state.value.undoFailed)
            assertEquals("run-2", model.state.value.undoing)
        } finally {
            api.undoGate?.complete(Unit)
        }
        withTimeout(5_000) { retry.join() }
        assertEquals(listOf("run-1", "run-2", "run-2"), api.undoIds)
        assertNull(model.state.value.undoing)
        assertNull(model.state.value.undoFailed)
        assertEquals(MemoryDreamUndo.Undone, model.state.value.run("run-2")?.change?.undo)
    }

    @Test fun undoCancellationResetsUndoingAndPropagates() = runTest {
        val api = FakeDreamManagement(dreamStatus(MemoryDreamUndo.Available))
        val model = MemoryDreamFeedbackModel(api)
        model.load()
        api.undoGate = CompletableDeferred()
        api.undoEntered = CompletableDeferred()
        var returnedNormally = false
        var thrown: Throwable? = null
        val job = launch(start = CoroutineStart.UNDISPATCHED) {
            try {
                model.undo("run-1")
                returnedNormally = true
            } catch (failure: Throwable) {
                thrown = failure
                throw failure
            }
        }
        try {
            withTimeout(5_000) { api.undoEntered.await() }
            assertEquals("run-1", model.state.value.undoing)

            job.cancel()
            withTimeout(5_000) { job.join() }
        } finally {
            api.undoGate?.complete(Unit)
        }
        assertTrue(job.isCancelled)
        assertFalse("undo must propagate cancellation instead of returning", returnedNormally)
        assertTrue("undo must throw CancellationException, was $thrown", thrown is CancellationException)
        assertNull(model.state.value.undoing)
        assertNull(model.state.value.undoFailed)
        assertEquals(dreamStatus(MemoryDreamUndo.Available), model.state.value.status)
    }

    @Test fun undoFailureMarksRunFailedAndResetsUndoing() = runTest {
        val api = FakeDreamManagement(dreamStatus(MemoryDreamUndo.Available))
        val model = MemoryDreamFeedbackModel(api)
        model.load()
        api.undoFailure = IOException("offline")
        model.undo("run-1")
        assertEquals("run-1", model.state.value.undoFailed)
        assertNull(model.state.value.undoing)
        assertEquals(dreamStatus(MemoryDreamUndo.Available), model.state.value.status)
    }

    @Test fun loadCancellationDoesNotMarkReadFailed() = runTest {
        val api = FakeDreamManagement(dreamStatus(MemoryDreamUndo.Available))
        api.loadGate = CompletableDeferred()
        val model = MemoryDreamFeedbackModel(api)
        var returnedNormally = false
        var thrown: Throwable? = null
        val job = launch(start = CoroutineStart.UNDISPATCHED) {
            try {
                model.load()
                returnedNormally = true
            } catch (failure: Throwable) {
                thrown = failure
                throw failure
            }
        }
        try {
            withTimeout(5_000) { api.loadEntered.await() }

            job.cancel()
            withTimeout(5_000) { job.join() }
        } finally {
            api.loadGate?.complete(Unit)
        }
        assertTrue(job.isCancelled)
        assertFalse("load must propagate cancellation instead of returning", returnedNormally)
        assertTrue("load must throw CancellationException, was $thrown", thrown is CancellationException)
        assertFalse(model.state.value.readFailed)
        assertNull(model.state.value.status)
    }
}

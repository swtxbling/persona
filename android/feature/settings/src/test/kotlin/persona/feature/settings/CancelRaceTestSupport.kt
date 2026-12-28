package persona.feature.settings

import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.Deferred
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeout
import kotlinx.coroutines.withTimeoutOrNull
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicReference

/**
 * Runs [action] on this dispatcher until it reaches [entered], cancels it, and requires it to return promptly. Fails the
 * test instead of hanging when the gate is never reached, cancellation is swallowed, or cancellation is ignored.
 */
internal suspend fun CoroutineScope.assertReturnsWhileInFlight(
    entered: Deferred<*>,
    timeoutMs: Long = 5_000L,
    action: suspend () -> Unit,
): Job {
    val host = SupervisorJob()
    val workScope = CoroutineScope(coroutineContext + host)
    val returnedNormally = AtomicBoolean(false)
    val thrown = AtomicReference<Throwable?>(null)
    val job = workScope.launch(start = CoroutineStart.UNDISPATCHED) {
        try {
            action()
            returnedNormally.set(true)
        } catch (failure: Throwable) {
            thrown.set(failure)
            throw failure
        }
    }
    try {
        withTimeout(timeoutMs) { entered.await() }
        job.cancel()
        withTimeout(timeoutMs) { job.join() }
        assertTrue("in-flight work must be completed", job.isCompleted)
        assertTrue("in-flight work must finish cancelled", job.isCancelled)
        assertFalse("cancelled work must not swallow cancellation and return", returnedNormally.get())
        val failure = thrown.get()
        assertTrue("cancelled work must throw CancellationException, was $failure", failure is CancellationException)
        return job
    } finally {
        job.cancel()
        withTimeoutOrNull(timeoutMs) { job.join() }
        host.cancel()
    }
}

package persona.feature.settings

import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.cancel
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import persona.core.contracts.api.BindPrompt
import persona.core.contracts.api.ExtensionAuth
import java.util.concurrent.atomic.AtomicInteger

class ExtensionAuthControllerTest {
    private fun loopbackAuth() = ExtensionAuth(
        title = "Example OAuth",
        flows = listOf(ExtensionAuth.FlowLoopbackOAuth, ExtensionAuth.FlowSteps),
        state = ExtensionAuth.SignedOut,
    )

    @Test fun startReplacesActiveTaskAndRunsNewOne() = runBlocking {
        val parent = SupervisorJob()
        val scope = CoroutineScope(parent + Dispatchers.Default)
        try {
            val signIn = ConnectorSignInModel({ _, _ -> error("unexpected step") }, {})
            val calls = AtomicInteger(0)
            val oldEntered = CompletableDeferred<Unit>()
            val oldCancelled = CompletableDeferred<Unit>()
            val controller = ExtensionAuthController(
                scope = scope,
                signIn = signIn,
                authStep = { _, _, _ ->
                    when (calls.incrementAndGet()) {
                        1 -> {
                            oldEntered.complete(Unit)
                            try {
                                awaitCancellation()
                            } finally {
                                oldCancelled.complete(Unit)
                            }
                        }
                        else -> BindPrompt(done = true, account = "new-account")
                    }
                },
                openBrowser = {},
            )

            controller.start(loopbackAuth())
            withTimeout(5_000) { oldEntered.await() }
            assertTrue(signIn.state.value.bind.sending)

            controller.start(loopbackAuth())
            withTimeout(5_000) { oldCancelled.await() }
            val state = withTimeout(5_000) { signIn.state.first { it.signedInAs == "new-account" } }
            assertEquals("new-account", state.signedInAs)
            assertEquals(2, calls.get())
        } finally {
            scope.cancel()
        }
    }

    @Test fun cancelCancelsActiveTaskAndCallsSignInCancel() = runBlocking {
        val parent = SupervisorJob()
        val scope = CoroutineScope(parent + Dispatchers.Default)
        try {
            val signIn = ConnectorSignInModel({ _, _ -> error("unexpected step") }, {})
            val entered = CompletableDeferred<Unit>()
            val cancelled = CompletableDeferred<Unit>()
            val controller = ExtensionAuthController(
                scope = scope,
                signIn = signIn,
                authStep = { _, _, _ ->
                    entered.complete(Unit)
                    try {
                        awaitCancellation()
                    } finally {
                        cancelled.complete(Unit)
                    }
                },
                openBrowser = {},
            )

            controller.start(loopbackAuth())
            withTimeout(5_000) { entered.await() }
            assertTrue(signIn.state.value.bind.sending)

            controller.cancel()
            withTimeout(5_000) { cancelled.await() }
            withTimeout(5_000) { parent.children.toList().forEach { it.join() } }
            assertEquals(BindState(), signIn.state.value.bind)
            assertNull(signIn.state.value.bind.error)
        } finally {
            scope.cancel()
        }
    }

    @Test fun disposeCancelsActiveTaskWithoutFailureCallback() = runBlocking {
        val parent = SupervisorJob()
        val scope = CoroutineScope(parent + Dispatchers.Default)
        try {
            val signIn = ConnectorSignInModel({ _, _ -> error("unexpected step") }, {})
            val entered = CompletableDeferred<Unit>()
            val cancelled = CompletableDeferred<Unit>()
            val controller = ExtensionAuthController(
                scope = scope,
                signIn = signIn,
                authStep = { _, _, _ ->
                    entered.complete(Unit)
                    try {
                        awaitCancellation()
                    } finally {
                        cancelled.complete(Unit)
                    }
                },
                openBrowser = {},
            )

            controller.start(loopbackAuth())
            withTimeout(5_000) { entered.await() }

            controller.dispose()
            withTimeout(5_000) { cancelled.await() }
            withTimeout(5_000) { parent.children.toList().forEach { it.join() } }
            assertEquals(BindState(), signIn.state.value.bind)
            assertNull(signIn.state.value.bind.error)
            assertNull(signIn.state.value.signedInAs)
        } finally {
            scope.cancel()
        }
    }
}

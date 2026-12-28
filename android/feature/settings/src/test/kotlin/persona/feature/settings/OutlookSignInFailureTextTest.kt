package persona.feature.settings

import android.content.ActivityNotFoundException
import android.content.Context
import android.content.ContextWrapper
import android.content.Intent
import android.content.pm.ActivityInfo
import android.content.pm.ResolveInfo
import android.net.Uri
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.test.assertIsEnabled
import androidx.compose.ui.test.hasSetTextAction
import androidx.compose.ui.test.junit4.createAndroidComposeRule
import androidx.compose.ui.test.onAllNodesWithText
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performTextInput
import androidx.test.ext.junit.runners.AndroidJUnit4
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import persona.core.contracts.api.ConnectorsManagement
import persona.core.contracts.api.GoogleConfig
import persona.core.contracts.api.GoogleStart
import persona.core.contracts.api.MicrosoftConfig
import persona.core.designsystem.PersonaTheme
import persona.core.hub.HubError
import persona.core.hub.HubFailure
import java.net.SocketTimeoutException

@RunWith(AndroidJUnit4::class)
@Config(sdk = [35], qualifiers = "en-w400dp-h3000dp-xhdpi")
class OutlookSignInFailureTextTest {
    @get:Rule val rule = createAndroidComposeRule<ComponentActivity>()

    private class OutlookApi : ConnectorsApiStub() {
        var config = MicrosoftConfig(
            configured = true,
            clientId = "client-1",
            redirectUri = "persona-mail-oauth://outlook",
        )
        var configFailure: Exception? = null
        var saveFailure: Exception? = null
        var startFailure: Exception? = null
        val savedClientIds = mutableListOf<String>()

        override suspend fun googleConfig(): GoogleConfig = GoogleConfig(configured = true)

        override suspend fun microsoftConfig(): MicrosoftConfig {
            configFailure?.let { throw it }
            return config
        }

        override suspend fun setMicrosoftClientId(clientId: String): MicrosoftConfig {
            savedClientIds += clientId
            saveFailure?.let { throw it }
            config = config.copy(configured = true, clientId = clientId)
            return config
        }

        override suspend fun microsoftSignInStart(): GoogleStart {
            startFailure?.let { throw it }
            return GoogleStart(
                authUrl = "https://login.microsoftonline.com/common/oauth2/v2.0/authorize",
                callbackScheme = "persona-mail-oauth",
                state = "state-1",
            )
        }
    }

    private class FailingBrowserContext(base: Context) : ContextWrapper(base) {
        override fun startActivity(intent: Intent) {
            throw ActivityNotFoundException("no browser installed")
        }

        override fun startActivity(intent: Intent, options: Bundle?) {
            throw ActivityNotFoundException("no browser installed")
        }
    }

    private fun show(api: ConnectorsManagement, context: Context? = null) {
        rule.setContent {
            PersonaTheme(reduceMotion = true) {
                val page = @androidx.compose.runtime.Composable {
                    AddMailAccountPage(
                        api,
                        onBack = {},
                        onAdded = {},
                        start = MailAccountForm(MailAccountForm.Kind.OUTLOOK),
                    )
                }
                if (context == null) {
                    page()
                } else {
                    CompositionLocalProvider(LocalContext provides context) { page() }
                }
            }
        }
        rule.waitForIdle()
    }

    private fun waitForText(text: String) {
        rule.waitUntil(5_000) {
            rule.onAllNodesWithText(text).fetchSemanticsNodes().isNotEmpty()
        }
    }

    private fun assertTextAbsent(text: String) {
        assertTrue(
            "expected no text containing \"$text\"",
            rule.onAllNodesWithText(text, substring = true).fetchSemanticsNodes().isEmpty(),
        )
    }

    private fun registerMicrosoftRedirect() {
        val probe = Intent(Intent.ACTION_VIEW, Uri.parse("persona-mail-oauth://outlook"))
            .setPackage(rule.activity.packageName)
            .addCategory(Intent.CATEGORY_BROWSABLE)
        val info = ResolveInfo().apply {
            activityInfo = ActivityInfo().apply {
                packageName = rule.activity.packageName
                name = "Browser"
            }
        }
        shadowOf(rule.activity.packageManager).addResolveInfoForIntent(probe, info)
    }

    @Test
    fun configFailureOnPageKeepsHubRefusalThenLocalizesEmptyTimeoutOnRetry() {
        val api = OutlookApi().apply {
            configFailure = HubFailure(HubError.Server, "Outlook app config is invalid", 400)
        }
        show(api)
        waitForText("Couldn't read the Outlook sign-in settings: Outlook app config is invalid")
        rule.onNodeWithText("Retry").assertIsEnabled()

        api.configFailure = SocketTimeoutException()
        rule.onNodeWithText("Retry").performClick()
        waitForText("Couldn't read the Outlook sign-in settings: Can't reach the hub")
        assertTextAbsent("Timeout")
        assertTextAbsent("SocketTimeoutException")
    }

    @Test
    fun configTechnicalFailureOnPageUsesLocalizedFallback() {
        val api = OutlookApi().apply {
            configFailure = IllegalStateException("raw config detail")
        }
        show(api)
        waitForText("Couldn't read the Outlook sign-in settings: Something went wrong")
        assertTextAbsent("raw config detail")
    }

    @Test
    fun serverErrorTechnicalMessageUsesLocalizedFallback() {
        val api = OutlookApi().apply {
            configFailure = HubFailure(HubError.Server, "internal server failure", 500)
        }
        show(api)
        waitForText("Couldn't read the Outlook sign-in settings: Something went wrong")
        assertTextAbsent("internal server failure")
    }

    @Test
    fun serverErrorUserMessageIsStillShown() {
        val api = OutlookApi().apply {
            configFailure = HubFailure(
                HubError.Server,
                "internal server failure",
                503,
                userMessage = "The hub is updating. Try again soon.",
            )
        }
        show(api)
        waitForText("Couldn't read the Outlook sign-in settings: The hub is updating. Try again soon.")
        assertTextAbsent("internal server failure")
    }

    @Test
    fun saveClientIdFailureOnPageKeepsHubRefusalAndLocalizesEmptyTimeout() {
        val api = OutlookApi().apply {
            config = MicrosoftConfig(
                configured = false,
                clientId = null,
                redirectUri = "persona-mail-oauth://outlook",
            )
        }
        show(api)
        waitForText("Application (client) ID")
        rule.onNode(hasSetTextAction()).performTextInput("client-new")

        api.saveFailure = HubFailure(HubError.Server, "client ID is invalid", 400)
        rule.onNodeWithText("Save client ID").performClick()
        waitForText("client ID is invalid")

        api.saveFailure = SocketTimeoutException()
        rule.onNodeWithText("Save client ID").performClick()
        waitForText("Can't reach the hub")
        assertTextAbsent("Timeout")
        assertTextAbsent("SocketTimeoutException")
    }

    @Test
    fun saveClientIdTechnicalFailureOnPageUsesLocalizedFallback() {
        val api = OutlookApi().apply {
            config = MicrosoftConfig(
                configured = false,
                clientId = null,
                redirectUri = "persona-mail-oauth://outlook",
            )
            saveFailure = IllegalStateException("raw save detail")
        }
        show(api)
        waitForText("Application (client) ID")
        rule.onNode(hasSetTextAction()).performTextInput("client-new")
        rule.onNodeWithText("Save client ID").performClick()
        waitForText("Couldn't save the client ID")
        assertTextAbsent("raw save detail")
    }

    @Test
    fun signInHubRefusalOnPageKeepsHubMessage() {
        val api = OutlookApi().apply {
            startFailure = HubFailure(HubError.Server, "Admin disabled Outlook sign-in", 403)
        }
        show(api)
        waitForText("Sign in with Microsoft")
        rule.onNodeWithText("Sign in with Microsoft").performClick()
        waitForText("Admin disabled Outlook sign-in")
    }

    @Test
    fun signInEmptyTimeoutOnPageShowsUnreachableReason() {
        val api = OutlookApi().apply {
            startFailure = SocketTimeoutException()
        }
        show(api)
        waitForText("Sign in with Microsoft")
        rule.onNodeWithText("Sign in with Microsoft").performClick()
        waitForText("Can't reach the hub")
        assertTextAbsent("Timeout")
        assertTextAbsent("SocketTimeoutException")
    }

    @Test
    fun signInTechnicalFailureOnPageUsesLocalizedStartFallback() {
        val api = OutlookApi().apply {
            startFailure = IllegalStateException("raw start detail")
        }
        show(api)
        waitForText("Sign in with Microsoft")
        rule.onNodeWithText("Sign in with Microsoft").performClick()
        waitForText("Couldn't start the Microsoft sign-in")
        assertTextAbsent("raw start detail")
    }

    @Test
    fun browserLaunchFailureOnPageUsesLocalizedStartFallback() {
        registerMicrosoftRedirect()
        val api = OutlookApi()
        show(api, FailingBrowserContext(rule.activity))
        waitForText("Sign in with Microsoft")
        rule.onNodeWithText("Sign in with Microsoft").performClick()
        waitForText("Couldn't start the Microsoft sign-in")
        assertTextAbsent("no browser installed")
        assertTextAbsent("ActivityNotFoundException")
    }
}

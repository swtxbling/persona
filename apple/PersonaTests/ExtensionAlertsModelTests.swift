import Foundation
import Testing
@testable import Persona
import PersonaWire

/// Holds an async route in flight until the test releases it, to order a stale load behind a toggle or newer load.
@MainActor
private final class AlertsGate {
    private var entered = false
    private var enter: CheckedContinuation<Void, Never>?
    private var releases: [CheckedContinuation<Void, Never>] = []

    func hold() async {
        entered = true
        enter?.resume()
        enter = nil
        await withCheckedContinuation { releases.append($0) }
    }

    func waitForEntered() async {
        if entered { return }
        await withCheckedContinuation { enter = $0 }
    }

    func open() {
        let all = releases
        releases.removeAll()
        all.forEach { $0.resume() }
    }
}

/// Settings › Notifications › Extension alerts (#13402): the model is hidden without the hub feature, loads the
/// generated category list, toggles the existing notification-categories contribution PUT optimistically and puts the
/// switch back with a message when the hub refuses. Tests run in zh-Hans like the rest of PersonaTests.
@MainActor
struct ExtensionAlertsModelTests {
    private static let categoriesPath = "/api/v1/extensions/-/notification-categories"
    private static let putPath = "/api/v1/extensions/health-reminders/-/contributions/notification_categories/hydration"

    private static let categoriesJSON = #"""
    {"categories":[
      {"extension":"health-reminders","extension_name":"Health reminders","id":"medication","title":"Medication reminders","priority":"P0","enabled":true,"can_disable":false},
      {"extension":"health-reminders","extension_name":"Health reminders","id":"hydration","title":"Water reminders","priority":"P1","enabled":true,"can_disable":true}
    ]}
    """#

    /// A minimal but valid GET detail answer for the contribution PUT's decoded `HubExtensionDetail`.
    private static let detailJSON = #"{"id":"health-reminders","name":"Health reminders","kind":"extension","status":"running","enabled":true}"#

    private func client(_ hub: FakeHub) -> APIClient {
        var api = hub.client
        api.extensionsAPI = true
        return api
    }

    private func makeModel(api: APIClient, features: Set<String> = ["extension_notify_categories"],
                           fullCredentials: @escaping () -> Bool = { true }) -> ExtensionAlertsModel {
        ExtensionAlertsModel(deps: .init(api: { api }, features: { features }, fullCredentials: fullCredentials))
    }

    private func jsonBody(_ request: LocalRequest?) throws -> [String: Any] {
        let data = try #require(request?.body)
        return try #require(JSONSerialization.jsonObject(with: data) as? [String: Any])
    }

    @Test func hiddenWithoutTheFeatureAndFetchesNothing() async {
        let hub = FakeHub()
        hub.on("GET", Self.categoriesPath, json: Self.categoriesJSON)
        let api = client(hub)
        let model = makeModel(api: api, features: [])

        await model.load()

        #expect(!model.featureAvailable)
        #expect(!model.showsSection)
        #expect(model.categories.isEmpty)
        #expect(hub.sent("GET", Self.categoriesPath).isEmpty, "no list request behind the feature gate")
    }

    @Test func loadsCategoriesAndRespectsCanDisableAndCredentials() async throws {
        let hub = FakeHub()
        hub.on("GET", Self.categoriesPath, json: Self.categoriesJSON)
        let api = client(hub)
        let model = makeModel(api: api)

        await model.load()

        #expect(model.showsSection)
        #expect(model.categories.count == 2)
        let readOnly = try #require(model.categories.first { $0.id.rawValue == "medication" })
        let toggleable = try #require(model.categories.first { $0.id.rawValue == "hydration" })
        #expect(readOnly.canDisable == false)
        #expect(model.canToggle(readOnly) == false, "a read-only category cannot be toggled from the app")
        #expect(model.canToggle(toggleable) == true)

        let limited = makeModel(api: api, fullCredentials: { false })
        await limited.load()
        let limitedOptional = try #require(limited.categories.first { $0.id.rawValue == "hydration" })
        #expect(limited.canToggle(limitedOptional) == false, "devices without full credentials see the switch disabled")
    }

    @Test func theListRoute404DecodesAsNilAndHidesTheSection() async throws {
        let hub = FakeHub()
        hub.on("GET", Self.categoriesPath) { _ in throw APIError(status: 404, message: "no route") }
        let api = client(hub)

        let answer = try await api.extensionAlertCategories()
        #expect(answer == nil)

        let model = makeModel(api: api)
        await model.load()
        #expect(!model.showsSection && model.categories.isEmpty)
    }

    @Test func togglesOptimisticallyThroughTheContributionPut() async throws {
        let hub = FakeHub()
        hub.on("GET", Self.categoriesPath, json: Self.categoriesJSON)
        hub.on("PUT", Self.putPath) { _ in Data(Self.detailJSON.utf8) }
        let api = client(hub)
        let model = makeModel(api: api)
        await model.load()
        let hydration = try #require(model.categories.first { $0.id.rawValue == "hydration" })
        #expect(model.isOn(hydration) == true)

        await model.set(hydration, on: false)

        #expect(model.isOn(hydration) == false, "the row shows the new state at once")
        #expect(model.error == nil)
        let sent = try #require(hub.sent("PUT", Self.putPath).first)
        let body = try jsonBody(sent)
        #expect(body["enabled"] as? Bool == false)
        #expect(hub.sent("PUT", Self.putPath).count == 1)
    }

    @Test func aRefusedToggleIsPutBackWithTheReason() async throws {
        let hub = FakeHub()
        hub.on("GET", Self.categoriesPath, json: Self.categoriesJSON)
        hub.on("PUT", Self.putPath) { _ in throw APIError(status: 500, message: "down") }
        let api = client(hub)
        let model = makeModel(api: api)
        await model.load()
        let category = try #require(model.categories.first { $0.id.rawValue == "hydration" })

        await model.set(category, on: false)

        #expect(model.isOn(category) == true, "the optimistic switch reverts")
        #expect(model.error?.contains("down") == true)
        // The failure sentence ships in zh-Hans (the test scheme language) with the design's exact prefix.
        #expect(model.error?.contains("无法更改这类提醒") == true)
        #expect(model.changing.isEmpty, "the in-flight guard clears")
    }

    @Test func aToggleForADisabledCategoryDoesNotSend() async throws {
        let hub = FakeHub()
        hub.on("GET", Self.categoriesPath, json: Self.categoriesJSON)
        hub.on("PUT", Self.putPath) { _ in Data(Self.detailJSON.utf8) }
        let api = client(hub)
        let model = makeModel(api: api)
        await model.load()
        let readOnly = try #require(model.categories.first { $0.id.rawValue == "medication" })

        await model.set(readOnly, on: false)

        #expect(hub.sent("PUT", Self.putPath).isEmpty)
        #expect(model.isOn(readOnly) == true)
    }

    @Test func readOnlyCategoryDetailExplainsWhereToChangeItInZhHans() async throws {
        let hub = FakeHub()
        hub.on("GET", Self.categoriesPath, json: Self.categoriesJSON)
        let api = client(hub)
        let model = makeModel(api: api)
        await model.load()
        let medication = try #require(model.categories.first { $0.id.rawValue == "medication" })
        #expect(medication.canDisable == false, "the medication fixture represents a read-only config-file category")

        let detail = model.rowDetail(medication)
        // PersonaTests run in zh-Hans; the asserted substring is the shipped zh-Hans read-only alert reason,
        // worded identically to web #23142 and Android #23289.
        #expect(detail.contains("Health reminders"), "the extension name stays on the secondary line")
        #expect(detail.contains(" · "), "name and reason are joined by the row subtitle separator")
        #expect(detail.contains("在这个助手的配置文件中设置，请到那里修改"))
    }

    @Test func rowKeyStaysStableAcrossTheOptimisticToggle() async throws {
        let hub = FakeHub()
        hub.on("GET", Self.categoriesPath, json: Self.categoriesJSON)
        hub.on("PUT", Self.putPath) { _ in Data(Self.detailJSON.utf8) }
        let api = client(hub)
        let model = makeModel(api: api)
        await model.load()
        let hydration = try #require(model.categories.first { $0.id.rawValue == "hydration" })
        let keyBefore = hydration.rowKey
        #expect(keyBefore == "health-reminders/hydration", "the key is extension id plus category id")

        await model.set(hydration, on: false)

        let updated = try #require(model.categories.first { $0.id.rawValue == "hydration" })
        #expect(updated.rowKey == keyBefore,
                "the ForEach identity must not change when the mutable enabled flag flips (performance P6)")
        #expect(model.isOn(updated) == false)
    }

    @Test func aLateLoadDoesNotOverwriteACompletedSetAndClearsLoading() async throws {
        let hub = FakeHub()
        let gate = AlertsGate()
        var gets = 0
        hub.onAsync("GET", Self.categoriesPath) { _ in
            gets += 1
            let json = Data(Self.categoriesJSON.utf8)
            if gets == 1 { return json }
            await gate.hold()
            return json
        }
        hub.on("PUT", Self.putPath) { _ in Data(Self.detailJSON.utf8) }
        let api = client(hub)
        let model = makeModel(api: api)

        await model.load()
        let hydration = try #require(model.categories.first { $0.id.rawValue == "hydration" })
        #expect(model.isOn(hydration) == true)

        let lateLoad = Task { await model.load() }
        await gate.waitForEntered()
        #expect(model.loading)

        await model.set(hydration, on: false)
        #expect(model.isOn(hydration) == false, "the switch stays off after the confirmed write")

        gate.open()
        await lateLoad.value

        #expect(model.isOn(hydration) == false, "a stale load returning after set() must not clobber the new switch value")
        #expect(!model.loading, "loading must clear even when a write superseded the in-flight load")
        #expect(model.error == nil)
        #expect(model.changing.isEmpty)
    }

    @Test func aLateLoadErrorDoesNotOverwriteACompletedSet() async throws {
        let hub = FakeHub()
        let gate = AlertsGate()
        var gets = 0
        hub.onAsync("GET", Self.categoriesPath) { _ in
            gets += 1
            if gets == 1 { return Data(Self.categoriesJSON.utf8) }
            await gate.hold()
            throw URLError(.badServerResponse)
        }
        hub.on("PUT", Self.putPath) { _ in Data(Self.detailJSON.utf8) }
        let api = client(hub)
        let model = makeModel(api: api)

        await model.load()
        let hydration = try #require(model.categories.first { $0.id.rawValue == "hydration" })

        let lateLoad = Task { await model.load() }
        await gate.waitForEntered()
        await model.set(hydration, on: false)
        gate.open()
        await lateLoad.value

        #expect(model.isOn(hydration) == false)
        #expect(model.error == nil, "a stale load failure must not surface after a newer write succeeded")
        #expect(!model.loading)
    }

    @Test func anOlderLoadDoesNotOverwriteANewerLoad() async throws {
        let newerJSON = #"""
        {"categories":[
          {"extension":"health-reminders","extension_name":"Health reminders","id":"hydration","title":"Water reminders","priority":"P1","enabled":false,"can_disable":true}
        ]}
        """#
        let hub = FakeHub()
        let gate = AlertsGate()
        var gets = 0
        hub.onAsync("GET", Self.categoriesPath) { _ in
            gets += 1
            if gets == 1 {
                await gate.hold()
                return Data(Self.categoriesJSON.utf8)
            }
            return Data(newerJSON.utf8)
        }
        let api = client(hub)
        let model = makeModel(api: api)

        let older = Task { await model.load() }
        await gate.waitForEntered()
        await model.load()
        let hydration = try #require(model.categories.first { $0.id.rawValue == "hydration" })
        #expect(model.isOn(hydration) == false)
        #expect(!model.loading)

        gate.open()
        await older.value

        #expect(model.isOn(hydration) == false, "an older load must not overwrite a newer load")
        #expect(!model.loading)
        #expect(model.error == nil)
    }

    @Test func cancellationDuringLoadOrSetStaysQuietAndClearsInFlightState() async throws {
        for cancellation in [CancellationError() as Error, URLError(.cancelled)] {
            let loadHub = FakeHub()
            loadHub.on("GET", Self.categoriesPath) { _ in throw cancellation }
            let loadModel = makeModel(api: client(loadHub))
            await loadModel.load()
            #expect(loadModel.error == nil, "cancelled load stays quiet: \(cancellation)")
            #expect(!loadModel.loading)

            let setHub = FakeHub()
            setHub.on("GET", Self.categoriesPath, json: Self.categoriesJSON)
            setHub.on("PUT", Self.putPath) { _ in throw cancellation }
            let setModel = makeModel(api: client(setHub))
            await setModel.load()
            let hydration = try #require(setModel.categories.first { $0.id.rawValue == "hydration" })

            await setModel.set(hydration, on: false)
            #expect(setModel.isOn(hydration) == true, "cancelled write rolls back optimistic value: \(cancellation)")
            #expect(setModel.error == nil, "cancelled write stays quiet: \(cancellation)")
            #expect(setModel.changing.isEmpty)
        }
    }

    @Test func transportAndServerErrorsMapToSettingsFailureText() async throws {
        let plainFallback = String(localized: "Can't reach the hub")
        for failure in [URLError(.badServerResponse) as Error, URLError(.notConnectedToInternet), APIError(status: 503, message: "   ")] {
            let loadHub = FakeHub()
            loadHub.on("GET", Self.categoriesPath) { _ in throw failure }
            let loadModel = makeModel(api: client(loadHub))
            await loadModel.load()
            let loadError = try #require(loadModel.error)
            #expect(loadError == plainFallback, "\(failure)")
            #expect(!loadError.contains("NSURLErrorDomain") && !loadError.contains("error -"))
            #expect(!loadModel.loading)

            let setHub = FakeHub()
            setHub.on("GET", Self.categoriesPath, json: Self.categoriesJSON)
            setHub.on("PUT", Self.putPath) { _ in throw failure }
            let setModel = makeModel(api: client(setHub))
            await setModel.load()
            let hydration = try #require(setModel.categories.first { $0.id.rawValue == "hydration" })
            await setModel.set(hydration, on: false)
            #expect(setModel.isOn(hydration) == true)
            let setError = try #require(setModel.error)
            #expect(setError.contains(plainFallback), "\(failure)")
            #expect(!setError.contains("NSURLErrorDomain") && !setError.contains("error -"))
            #expect(setModel.changing.isEmpty)
        }

        let internal500 = APIError(status: 500, message: "", fields: ["code": "internal"])
        let hub500 = FakeHub()
        hub500.on("GET", Self.categoriesPath) { _ in throw internal500 }
        let model500 = makeModel(api: client(hub500))
        await model500.load()
        #expect(model500.error == internal500.settingsFailureText)
        #expect(model500.error?.contains("500") == true)
    }

    @Test func concurrentWritesToDifferentCategoriesRollBackOnlyTheFailedOne() async throws {
        let twoToggleableJSON = #"""
        {"categories":[
          {"extension":"health-reminders","extension_name":"Health reminders","id":"hydration","title":"Water reminders","priority":"P1","enabled":true,"can_disable":true},
          {"extension":"health-reminders","extension_name":"Health reminders","id":"sleep","title":"Sleep reminders","priority":"P1","enabled":true,"can_disable":true}
        ]}
        """#
        let sleepPutPath = "/api/v1/extensions/health-reminders/-/contributions/notification_categories/sleep"
        let hub = FakeHub()
        let gate = AlertsGate()
        hub.on("GET", Self.categoriesPath, json: twoToggleableJSON)
        hub.onAsync("PUT", Self.putPath) { _ in
            await gate.hold()
            throw URLError(.badServerResponse)
        }
        hub.on("PUT", sleepPutPath) { _ in Data(Self.detailJSON.utf8) }
        let api = client(hub)
        let model = makeModel(api: api)

        await model.load()
        let hydration = try #require(model.categories.first { $0.id.rawValue == "hydration" })
        let sleep = try #require(model.categories.first { $0.id.rawValue == "sleep" })

        let firstWrite = Task { await model.set(hydration, on: false) }
        await gate.waitForEntered()
        await model.set(sleep, on: false)
        gate.open()
        await firstWrite.value

        #expect(model.isOn(sleep) == false, "the succeeded category keeps its new value")
        #expect(model.isOn(hydration) == true, "the failed category still rolls back despite another concurrent write")
        #expect(model.error?.contains(String(localized: "Can't reach the hub")) == true)
        #expect(model.changing.isEmpty)
    }
}

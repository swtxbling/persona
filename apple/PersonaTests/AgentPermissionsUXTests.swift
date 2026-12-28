import Foundation
import SwiftUI
import Testing
import UIKit
@testable import Persona
import PersonaWire

@MainActor struct AgentPermissionsUXTests {
    @Test func executionPermissionChoiceHandlesFallbackOverrideAndBlockedStates() {
        let normal = TodoExecutionPermission(
            revision: "rev-1",
            roleHandle: "worker",
            machine: "box",
            agent: "claude",
            mode: "auto",
            source: "agent",
            allowedModes: ["default", "auto", "bypassPermissions", "unknown"],
            roleLabel: "Builder"
        )
        let inherited = ExecutionPermissionChoice(offer: normal, selectedMode: nil)
        #expect(inherited.mode == "auto")
        #expect(inherited.source == "agent")
        #expect(inherited.modes == ["default", "auto", "bypassPermissions"])
        #expect(!inherited.blocked)
        #expect(!inherited.fallback)

        let overridden = ExecutionPermissionChoice(offer: normal, selectedMode: "default")
        #expect(overridden.mode == "default")
        #expect(overridden.source == "once")
        #expect(!overridden.blocked)

        let unsupported = TodoExecutionPermission(
            revision: "rev-2",
            mode: "auto",
            source: "agent",
            allowedModes: ["default"],
            reason: "unsupported"
        )
        let fallbackChoice = ExecutionPermissionChoice(offer: unsupported, selectedMode: nil)
        #expect(fallbackChoice.fallback)
        #expect(fallbackChoice.blocked)
        #expect(fallbackChoice.mode == "")

        let fallbackConfirmed = ExecutionPermissionChoice(offer: unsupported, selectedMode: "default")
        #expect(fallbackConfirmed.fallback)
        #expect(!fallbackConfirmed.blocked)
        #expect(fallbackConfirmed.source == "once")

        let readonly = TodoExecutionPermission(
            revision: "rev-3",
            mode: "default",
            source: "agent",
            allowedModes: ["default"],
            reason: "readonly"
        )
        let readonlyChoice = ExecutionPermissionChoice(offer: readonly, selectedMode: "default")
        #expect(readonlyChoice.blocked)
        #expect(!readonlyChoice.fallback)
    }

    /// Each unverified_cause says why the option can't be chosen and what to do instead, naming the launcher or the
    /// computer it is about; "refresh" is left to a server that sends no cause, or one this build does not know.
    @Test func blockedOfferSaysWhyAndWhatToDo() {
        func copy(_ cause: OfferUnverifiedCause?, launcher: String? = "cc-wrap") -> (why: String, next: String?) {
            AgentPermissionCopy.restriction(TodoExecutionPermission(launcher: launcher, reason: "unverified", unverifiedCause: cause), machine: "Build box")
        }
        let generic = copy(nil)
        #expect(generic.next == nil)
        #expect(copy(OfferUnverifiedCause(rawValue: "from_a_newer_server")).why == generic.why)
        #expect(copy(.agentUnknown).why.contains("cc-wrap"))
        #expect(copy(.agentUnknown, launcher: nil).why != copy(.agentUnknown).why)
        #expect(copy(.computerOffline).why.contains("Build box"))
        let causes = OfferUnverifiedCause.all
        #expect(Set(causes.map { copy($0).why }).count == causes.count)
        #expect(Set(causes.compactMap { copy($0).next }).count == causes.count)
        #expect(!causes.contains { copy($0).why == generic.why })
    }

    /// A cause from a newer server is kept as it came: read as unknown, never as another one, and sent back unchanged.
    @Test func unknownCauseIsKeptAsItCame() throws {
        let sent = Data(#"{"reason":"unverified","unverified_cause":"from_a_newer_server"}"#.utf8)
        let offer = try JSONDecoder().decode(TodoExecutionPermission.self, from: sent)
        #expect(offer.unverifiedCause == .unknown("from_a_newer_server"))
        let back = try JSONSerialization.jsonObject(with: JSONEncoder().encode(offer)) as? [String: Any]
        #expect(back?["unverified_cause"] as? String == "from_a_newer_server")
        let row = try JSONDecoder().decode(TaskPermissionPreview.self, from: sent)
        #expect(row.unverifiedCause == .unknown("from_a_newer_server"))
    }

    @Test func decisionAnswersSendsExecutionFieldsAndRefreshesOnPermissionChange() async throws {
        let hub = FakeHub()
        var bodies: [[String: Any]] = []
        var calls = 0
        let handler: FakeHub.Route = { req in
            calls += 1
            if let body = req.body, let obj = try? JSONSerialization.jsonObject(with: body) as? [String: Any] {
                bodies.append(obj)
            }
            if calls == 1 {
                throw APIError(status: 409, message: "changed", fields: ["code": TodoAskRefusal.executionPermissionChanged])
            }
            return Data("{}".utf8)
        }
        hub.on("POST", "/api/v1/todos/t1/accept", handler)
        hub.on("POST", "/api/v1/tasks/t1/accept", handler)
        var failedMessages: [String] = []
        var refreshed = 0
        let answers = DecisionAnswers(
            api: { _ in hub.client },
            failed: { failedMessages.append($0) },
            taken: { refreshed += 1 },
            manager: { _ in nil }
        )
        let json = """
        {"outcome":"decide","asked_at":"2026-12-20T00:00:00Z","question":"Continue?",
         "options":[
           {"label":"Start fixes","execution_permission":{"revision":"r1","mode":"auto","source":"agent","allowed_modes":["default","auto"]}},
           {"label":"Stop"}
         ]}
        """
        let ask = try JSON.decoder.decode(TodoAsk.self, from: Data(json.utf8))
        #expect(ask.hasExecutionOffer)

        await answers.choose(0, of: ask, todo: "t1", group: "g1", executionMode: "default", executionRevision: "r1")
        #expect(answers.state(todo: "t1", ask: ask, group: "g1") == nil)
        #expect(failedMessages.count == 1)
        #expect(refreshed == 1)
        #expect(bodies.first?["execution_mode"] as? String == "default")
        #expect(bodies.first?["execution_revision"] as? String == "r1")

        await answers.choose(0, of: ask, todo: "t1", group: "g1", executionMode: "auto", executionRevision: "r2")
        if case .answered? = answers.state(todo: "t1", ask: ask, group: "g1") {} else {
            Issue.record("expected answered state after valid retry")
        }
        #expect(bodies.last?["execution_mode"] as? String == "auto")
        #expect(bodies.last?["execution_revision"] as? String == "r2")
    }

    @Test func todoOutboxTreatsExecutionPermissionChangedAsRefusedNotElsewhere() {
        let answer = TodoOutbox.AskAnswer(
            ask: "todo:decision@1",
            kind: OwnerAskKind.decision,
            round: "2026-12-20T00:00:00Z",
            option: "Start fixes",
            label: "Start fixes",
            executionMode: "auto",
            executionRevision: "r1"
        )
        let error = APIError(status: 409, message: "changed", fields: ["code": TodoAskRefusal.executionPermissionChanged])
        let result = TodoOutbox.outcome(error, of: .answer(answer))
        if case .refused = result {} else {
            Issue.record("expected refused outcome, got \(result)")
        }
        #expect(answer.body.executionMode == "auto")
        #expect(answer.body.executionRevision == "r1")
    }

    @Test func rowAnswersSuppressesQuickOKWhenExecutionOfferIsPresent() throws {
        let json = """
        {"asks":[{
          "id":"todo:decision@1","kind":"decision","home":"todo","risk":"safe","recommend":"Start fixes",
          "options":[
            {"label":"Start fixes","execution_permission":{"revision":"r1","mode":"auto","source":"agent","allowed_modes":["default","auto"]}},
            {"label":"Cancel"}
          ]
        }]}
        """
        let view = try JSON.decoder.decode(TodoSummary.self, from: Data(json.utf8))
        let row = TodoRowAnswersLogic.answers(view, section: .needsYou, closed: false, mark: nil)
        #expect(row?.primary == nil)
        #expect(row?.options == true)
    }

    @Test func taskPlanDecodesDeferredTasksAndRoutesPermissionStart() async throws {
        let planJSON = """
        {"id":"p1","conversation":"c1","state":"started",
         "tasks":[
           {"title":"Ready","prompt":"do a","machine":"m1","cwd":"/a","todo_id":"t1"},
           {"title":"Deferred","prompt":"do b","machine":"m2","cwd":"/b","permission_deferred":true,"native_permission":"managed",
            "permission_confirmation":{"requested":"auto","effective":"","source":"agent","reason":"unsupported","revision":"rev-b","allowed_modes":["default"],"machine":"m2","role_id":"worker","role":"Builder","workspace":"/b","launcher":"codex","agent":"codex"}}
         ]}
        """
        let plan = try JSON.decoder.decode(TaskPlan.self, from: Data(planJSON.utf8))
        #expect(plan.hasDeferredTasks)
        #expect(plan.isPendingStart)
        #expect(plan.pendingTaskCount == 1)
        #expect(plan.tasks[1].permissionConfirmation?.role == "Builder")
        #expect(plan.tasks[1].permissionConfirmation?.roleId == "worker")

        let hub = FakeHub()
        var hitPermissionStart = false
        hub.on("POST", "/api/v1/task-plans/p1/permission-start") { req in
            hitPermissionStart = true
            let obj = try? JSONSerialization.jsonObject(with: req.body ?? Data()) as? [String: Any]
            #expect(obj?["start_ready_only"] as? Bool == true)
            throw APIError(status: 409, message: "changed", fields: ["code": "permission_preview_changed"])
        }
        let store = TasksStore()
        let result = await store.start(plan, permissions: [TaskPermissionPreview(effective: "auto", revision: "rev-a")],
                                       startReadyOnly: true, api: hub.client)
        #expect(hitPermissionStart)
        #expect(result == .permissionChanged)
    }

    /// An unverified row the owner confirms on their own (owner_confirmable): only on the preview revision they saw, and
    /// the start names it in confirm_unverified; a start with nothing confirmed leaves the key out for older hubs.
    @Test func ownerConfirmationCountsOnlyItsRevisionAndIsSentWithTheStart() async throws {
        let row = TaskPermissionPreview(requested: "bypassPermissions", source: "launcher", reason: "unverified",
                                        ownerConfirmable: true, revision: "rev-1", machine: "m1", workspace: "/a",
                                        launcher: "cc-wrap", host: "herdr", agent: "claude")
        let choices = PlanChoices()
        let review = PlanPermissionReview(permissions: [row], readyCount: 0, blockedCount: 1)
        choices.ownerConfirmed[0] = "rev-1"
        #expect(choices.confirmedRows(review) == [0])
        choices.ownerConfirmed[0] = "rev-0"
        #expect(choices.confirmedRows(review).isEmpty)
        var plain = row
        plain.ownerConfirmable = nil
        choices.ownerConfirmed[0] = "rev-1"
        #expect(choices.confirmedRows(PlanPermissionReview(permissions: [plain], readyCount: 0, blockedCount: 1)).isEmpty)

        let plan = try JSON.decoder.decode(TaskPlan.self, from: Data("""
        {"id":"p1","conversation":"c1","state":"pending",
         "tasks":[{"title":"Clean up","prompt":"do a","machine":"m1","cwd":"/a","launcher":"cc-wrap"}]}
        """.utf8))
        let hub = FakeHub()
        var bodies: [[String: Any]] = []
        hub.on("POST", "/api/v1/task-plans/p1/permission-start") { req in
            bodies.append((try? JSONSerialization.jsonObject(with: req.body ?? Data()) as? [String: Any]) ?? [:])
            throw APIError(status: 409, message: "changed", fields: ["code": "permission_preview_changed"])
        }
        let store = TasksStore()
        _ = await store.start(plan, permissions: [row], confirmUnverified: [0], api: hub.client)
        _ = await store.start(plan, permissions: [row], api: hub.client)
        #expect(bodies.count == 2)
        #expect(bodies.first?["confirm_unverified"] as? [Int] == [0])
        #expect(bodies.last?["confirm_unverified"] == nil)
    }

    @Test func agentPermissionsModelLoadsAndSavesSettings() async throws {
        let hub = FakeHub()
        var assistantJSON = """
        {"machine_id":"m1","launcher":"claude","cwd":"/a","conversations":[],"manager":"assistant",
         "default_permission_mode":"","agent_card_supervision":"main_only","collaboration_roles":true}
        """
        hub.on("GET", "/api/v1/assistant") { _ in Data(assistantJSON.utf8) }
        hub.on("PUT", "/api/v1/assistant") { req in
            let body = (try? JSONSerialization.jsonObject(with: req.body ?? Data()) as? [String: Any]) ?? [:]
            var current = (try? JSONSerialization.jsonObject(with: Data(assistantJSON.utf8)) as? [String: Any]) ?? [:]
            for (k, v) in body { current[k] = v }
            let next = try JSONSerialization.data(withJSONObject: current)
            assistantJSON = String(decoding: next, as: UTF8.self)
            return next
        }
        let configJSON = """
        {"purposes":[
           {"id":"agent.new","name":"Agents","group":"agents","kind":"launcher","override":{"permission_mode":"auto"},"effective":{"provider":"launcher.claude","permission_mode":"auto"},
            "effective_permission":{"mode":"auto","source_kind":"explicit","source_label":"Agent default permission"},"revision":1,"fields":["provider","model","permission_mode"]},
           {"id":"assistant","name":"Main Chat","group":"chat","kind":"launcher","override":{},"effective":{"provider":"launcher.claude","permission_mode":"default"},
            "effective_permission":{"mode":"default","source_kind":"global_default","source_label":"Persona default permission"},"revision":1,"fields":["provider","model","permission_mode"]}
         ],
         "providers":[{"id":"launcher.claude","name":"Claude","kind":"launcher","agent":"claude"}],
         "default_permission_mode":""}
        """
        hub.on("GET", "/api/v1/model-config", json: configJSON)
        let rolesJSON = """
        {"revision":3,"effective_default_role":"worker","roles":{
           "worker":{"display_name":"Builder","description":"","prompt":"","launcher":"claude","permission_mode":"default","built_in":true,"role_kind":"worker","inherited":false,"readonly":false},
           "reviewer":{"display_name":"Reviewer","description":"","prompt":"","launcher":"claude","permission_mode":"plan","built_in":true,"role_kind":"worker","inherited":false,"readonly":true},
           "supervise":{"display_name":"Supervisor","description":"","prompt":"","launcher":"claude","built_in":true,"role_kind":"system","inherited":false,"readonly":false}
         }}
        """
        hub.on("GET", "/api/v1/model-roles", json: rolesJSON)
        var roleResetSent = false
        hub.on("PUT", "/api/v1/model-roles/worker") { req in
            let body = (try? JSONSerialization.jsonObject(with: req.body ?? Data()) as? [String: Any]) ?? [:]
            if body["permission_mode"] == nil { roleResetSent = true }
            return Data(rolesJSON.utf8)
        }

        let model = AgentPermissionsModel(deps: .init(
            api: { hub.client },
            hubFeatures: { [AgentPermissionsModel.modelRolesFeature] },
            heldAssistant: { nil },
            savedAssistant: { _ in },
            toast: { _ in }
        ))
        await model.load()

        #expect(model.codingEffectiveMode == "auto")
        #expect(model.personaDefaultMode == "")
        #expect(model.approvalRoutingScope == "main_only")
        #expect(model.workerRoleRows.count == 2)
        #expect(model.workerRoleRows[0].id == "worker")
        #expect(model.workerRoleRows[0].isException)
        #expect(model.workerRoleRows[0].isStricter)
        #expect(!model.workerRoleRows[1].isException)

        await model.saveApprovalRouting("supervised")
        #expect(model.approvalRoutingScope == "supervised")

        await model.savePersonaDefault("default")
        #expect(model.personaDefaultMode == "default")

        let resetOK = await model.saveRolePermission(id: "worker", mode: nil)
        #expect(resetOK)
        #expect(roleResetSent)
        #expect(AgentPermissionCopy.isStricter("default", than: "auto"))
        #expect(!AgentPermissionCopy.isStricter("bypassPermissions", than: "auto"))
    }

    @Test func agentPermissionsLoadStaysQuietOnCancellationAndMapsTransportErrors() async throws {
        let plainFallback = String(localized: "Can't reach the hub")
        for cancellation in [CancellationError() as Error, URLError(.cancelled)] {
            let hub = FakeHub()
            hub.on("GET", "/api/v1/assistant") { _ in throw cancellation }
            hub.on("GET", "/api/v1/model-config") { _ in throw cancellation }
            let model = AgentPermissionsModel(deps: .init(
                api: { hub.client },
                hubFeatures: { [] },
                heldAssistant: { nil },
                savedAssistant: { _ in },
                toast: { _ in }
            ))
            await model.load()
            #expect(model.error == nil, "cancelled load stays quiet: \(cancellation)")
            #expect(!model.loading)
        }

        let transportHub = FakeHub()
        transportHub.on("GET", "/api/v1/assistant") { _ in throw URLError(.badServerResponse) }
        transportHub.on("GET", "/api/v1/model-config") { _ in throw URLError(.badServerResponse) }
        let transportModel = AgentPermissionsModel(deps: .init(
            api: { transportHub.client },
            hubFeatures: { [] },
            heldAssistant: { nil },
            savedAssistant: { _ in },
            toast: { _ in }
        ))
        await transportModel.load()
        let loadError = try #require(transportModel.error)
        #expect(loadError == plainFallback)
        #expect(!loadError.contains("NSURLErrorDomain") && !loadError.contains("error -"))
        #expect(!transportModel.loading)

        let apiHub = FakeHub()
        apiHub.on("GET", "/api/v1/assistant") { _ in throw APIError(status: 500, message: "policy store down") }
        apiHub.on("GET", "/api/v1/model-config") { _ in throw APIError(status: 500, message: "policy store down") }
        let apiModel = AgentPermissionsModel(deps: .init(
            api: { apiHub.client },
            hubFeatures: { [] },
            heldAssistant: { nil },
            savedAssistant: { _ in },
            toast: { _ in }
        ))
        await apiModel.load()
        #expect(apiModel.error == "policy store down")
    }

    @Test func unifiedTierAndPlainExplainSavesStayQuietOnCancellationAndMapTransportErrors() async throws {
        let plainFallback = String(localized: "Can't reach the hub")
        let assistantJSON = #"""
        {"machine_id":"m1","launcher":"claude","cwd":"/a","conversations":[],"manager":"assistant",
         "permission_tier":"default","permission_tier_explicit":true,
         "permission_tiers":["default","acceptEdits","auto","bypassPermissions"],
         "default_permission_mode":"default","agent_card_supervision":"main_only","approval_plain_explain":false}
        """#
        let configJSON = #"{"purposes":[],"providers":[],"permission_tier":"default","default_permission_mode":"default"}"#

        for cancellation in [CancellationError() as Error, URLError(.cancelled)] {
            let hub = FakeHub()
            hub.on("GET", "/api/v1/assistant", json: assistantJSON)
            hub.on("GET", "/api/v1/model-config", json: configJSON)
            hub.on("PUT", "/api/v1/assistant") { _ in throw cancellation }
            var toasts: [Toast] = []
            let model = AgentPermissionsModel(deps: .init(
                api: { hub.client },
                hubFeatures: { [] },
                heldAssistant: { nil },
                savedAssistant: { _ in },
                toast: { toasts.append($0) }
            ))
            await model.load()

            let saved = await model.saveUnifiedTier(.auto, confirmFullAccess: false)
            #expect(!saved)
            #expect(model.error == nil, "cancelled unified tier save stays quiet: \(cancellation)")
            #expect(toasts.isEmpty, "cancelled unified tier save emits no toast: \(cancellation)")
            #expect(!model.savingTier)

            await model.saveApprovalPlainExplain(true)
            #expect(model.approvalPlainExplain == false, "cancelled plain-explain toggle still rolls back")
            #expect(toasts.isEmpty, "cancelled plain-explain save emits no toast: \(cancellation)")
            #expect(!model.savingPlainExplain)
        }

        let failHub = FakeHub()
        failHub.on("GET", "/api/v1/assistant", json: assistantJSON)
        failHub.on("GET", "/api/v1/model-config", json: configJSON)
        failHub.on("PUT", "/api/v1/assistant") { _ in throw URLError(.badServerResponse) }
        var toasts: [Toast] = []
        let failModel = AgentPermissionsModel(deps: .init(
            api: { failHub.client },
            hubFeatures: { [] },
            heldAssistant: { nil },
            savedAssistant: { _ in },
            toast: { toasts.append($0) }
        ))
        await failModel.load()

        let saved = await failModel.saveUnifiedTier(.auto, confirmFullAccess: false)
        #expect(!saved)
        let tierError = try #require(failModel.error)
        #expect(tierError == plainFallback)
        #expect(!tierError.contains("NSURLErrorDomain") && !tierError.contains("error -"))
        let tierToast = try #require(toasts.last)
        #expect(tierToast.style == .error)
        #expect(tierToast.message.contains(plainFallback))
        #expect(!tierToast.message.contains("NSURLErrorDomain") && !tierToast.message.contains("error -"))
        #expect(!failModel.savingTier)

        toasts.removeAll()
        await failModel.saveApprovalPlainExplain(true)
        #expect(failModel.approvalPlainExplain == false)
        let explainToast = try #require(toasts.last)
        #expect(explainToast.style == .error)
        #expect(explainToast.message.contains(plainFallback))
        #expect(!explainToast.message.contains("NSURLErrorDomain") && !explainToast.message.contains("error -"))
        #expect(!failModel.savingPlainExplain)
    }

    @Test func legacyPermissionSavesStayQuietOnCancellationAndMapTransportErrors() async throws {
        let plainFallback = String(localized: "Can't reach the hub")
        let assistantJSON = #"""
        {"machine_id":"m1","launcher":"claude","cwd":"/a","conversations":[],"manager":"assistant",
         "default_permission_mode":"","agent_card_supervision":"main_only","collaboration_roles":true}
        """#
        let configJSON = #"""
        {"purposes":[
           {"id":"agent.new","name":"Agents","group":"agents","kind":"launcher","override":{"permission_mode":"auto"},"effective":{"provider":"launcher.claude","permission_mode":"auto"},
            "effective_permission":{"mode":"auto","source_kind":"explicit","source_label":"Agent default permission"},"revision":1,"fields":["provider","model","permission_mode"]},
           {"id":"assistant","name":"Main Chat","group":"chat","kind":"launcher","override":{},"effective":{"provider":"launcher.claude","permission_mode":"default"},
            "effective_permission":{"mode":"default","source_kind":"global_default","source_label":"Persona default permission"},"revision":1,"fields":["provider","model","permission_mode"]}
         ],
         "providers":[{"id":"launcher.claude","name":"Claude","kind":"launcher","agent":"claude"}],
         "default_permission_mode":""}
        """#
        let rolesJSON = #"""
        {"revision":3,"effective_default_role":"worker","roles":{
           "worker":{"display_name":"Builder","description":"","prompt":"","launcher":"claude","permission_mode":"default","built_in":true,"role_kind":"worker","inherited":false,"readonly":false}
         }}
        """#

        func makeLoadedModel(writeError: Error) async throws -> (AgentPermissionsModel, () -> [Toast]) {
            let hub = FakeHub()
            hub.on("GET", "/api/v1/assistant", json: assistantJSON)
            hub.on("GET", "/api/v1/model-config", json: configJSON)
            hub.on("GET", "/api/v1/model-roles", json: rolesJSON)
            hub.on("PATCH", "/api/v1/model-config/purposes/agent.new") { _ in throw writeError }
            hub.on("PATCH", "/api/v1/model-config/purposes/assistant") { _ in throw writeError }
            hub.on("PUT", "/api/v1/assistant") { _ in throw writeError }
            hub.on("PUT", "/api/v1/model-roles/worker") { _ in throw writeError }
            var toasts: [Toast] = []
            let model = AgentPermissionsModel(deps: .init(
                api: { hub.client },
                hubFeatures: { [AgentPermissionsModel.modelRolesFeature] },
                heldAssistant: { nil },
                savedAssistant: { _ in },
                toast: { toasts.append($0) }
            ))
            await model.load()
            return (model, { toasts })
        }

        for cancellation in [CancellationError() as Error, URLError(.cancelled)] {
            let (model, getToasts) = try await makeLoadedModel(writeError: cancellation)
            let mainPurpose = try #require(model.personaPurposes.first { $0.id == "assistant" })

            #expect(!(await model.saveCodingDefault("default")))
            await model.saveApprovalRouting("supervised")
            #expect(model.approvalRoutingScope == "main_only", "cancelled routing save rolls back")
            #expect(!(await model.saveRolePermission(id: "worker", mode: "auto")))
            await model.savePersonaDefault("default")
            #expect(!(await model.savePurposePermission(mainPurpose, mode: "auto")))

            #expect(getToasts().isEmpty, "cancelled saves stay silent: \(cancellation)")
            #expect(!model.savingCoding && !model.savingRouting && !model.savingRole && !model.savingPersonaDefault && !model.savingPurpose)
        }

        let (failModel, getToasts) = try await makeLoadedModel(writeError: URLError(.badServerResponse))
        let mainPurpose = try #require(failModel.personaPurposes.first { $0.id == "assistant" })

        #expect(!(await failModel.saveCodingDefault("default")))
        await failModel.saveApprovalRouting("supervised")
        #expect(failModel.approvalRoutingScope == "main_only", "failed routing save rolls back")
        #expect(!(await failModel.saveRolePermission(id: "worker", mode: "auto")))
        await failModel.savePersonaDefault("default")
        #expect(!(await failModel.savePurposePermission(mainPurpose, mode: "auto")))

        let toasts = getToasts()
        #expect(toasts.count == 5)
        for toast in toasts {
            #expect(toast.style == .error)
            #expect(toast.message.contains(plainFallback))
            #expect(!toast.message.contains("NSURLErrorDomain") && !toast.message.contains("error -"))
        }
        #expect(!failModel.savingCoding && !failModel.savingRouting && !failModel.savingRole && !failModel.savingPersonaDefault && !failModel.savingPurpose)
    }

    @Test func renderPermissionUXScreenshotsWhenRequested() async throws {
        guard let dir = ProcessInfo.processInfo.environment["PERSONA_SHOTS"] else { return }
        try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)

        let scene = try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
        let folder = FileManager.default.temporaryDirectory.appending(path: "perm-ux-shots-\(UUID().uuidString)")
        let appModel = AppModel(stateFolder: folder)
        appModel.forgetRestoredForTests()

        let hub = FakeHub()
        let assistantJSON = """
        {"machine_id":"m1","launcher":"claude","cwd":"/a","conversations":[],"manager":"assistant",
         "default_permission_mode":"","agent_card_supervision":"main_only","collaboration_roles":true}
        """
        hub.on("GET", "/api/v1/assistant", json: assistantJSON)
        let configJSON = """
        {"purposes":[
           {"id":"agent.new","name":"Agents","group":"agents","kind":"launcher","override":{"permission_mode":"auto"},"effective":{"provider":"launcher.claude","permission_mode":"auto"},
            "effective_permission":{"mode":"auto","source_kind":"explicit","source_label":"Agent default permission"},"revision":1,"fields":["provider","model","permission_mode"]},
           {"id":"assistant","name":"Main Chat","group":"chat","kind":"launcher","override":{},"effective":{"provider":"launcher.claude","permission_mode":"default"},
            "effective_permission":{"mode":"default","source_kind":"global_default","source_label":"Persona default permission"},"revision":1,"fields":["provider","model","permission_mode"]}
         ],
         "providers":[{"id":"launcher.claude","name":"Claude Code","kind":"launcher","agent":"claude"}],
         "default_permission_mode":""}
        """
        hub.on("GET", "/api/v1/model-config", json: configJSON)
        let rolesJSON = """
        {"revision":3,"effective_default_role":"worker","roles":{
           "worker":{"display_name":"Builder","description":"","prompt":"","launcher":"claude","permission_mode":"default","built_in":true,"role_kind":"worker","inherited":false,"readonly":false},
           "reviewer":{"display_name":"Reviewer","description":"","prompt":"","launcher":"claude","permission_mode":"plan","built_in":true,"role_kind":"worker","inherited":false,"readonly":true}
         }}
        """
        hub.on("GET", "/api/v1/model-roles", json: rolesJSON)
        let permModel = AgentPermissionsModel(deps: .init(
            api: { hub.client },
            hubFeatures: { [AgentPermissionsModel.modelRolesFeature] },
            heldAssistant: { nil },
            savedAssistant: { _ in },
            toast: { _ in }
        ))
        await permModel.load()

        let askJSON = """
        {"outcome":"decide","asked_at":"2026-12-20T00:00:00Z","question":"Review found 2 issues. Switch to a writable workspace to fix?",
         "options":[
           {"label":"Start fixes","leads_to":"Use an isolated workspace and run tests","execution_permission":{"revision":"r1","role_handle":"worker","role_label":"Builder","machine":"studio","agent":"claude","host":"herdr","mode":"auto","source":"agent","allowed_modes":["default","auto","bypassPermissions"],"workspace":"/Users/me/app-fix"}},
           {"label":"Stop"}
         ]}
        """
        let ask = try JSON.decoder.decode(TodoAsk.self, from: Data(askJSON.utf8))
        let todo = TodoItem(id: "t-perm", title: "Fix auth token refresh", createdAt: .now, updatedAt: .now)
        let answers = DecisionAnswers(api: { _ in hub.client }, failed: { _ in }, taken: {}, manager: { _ in nil })

        let planJSON = """
        {"id":"p-shot","conversation":"c1","state":"open",
         "tasks":[
           {"title":"Update server validation","prompt":"do a","machine":"studio","cwd":"/Users/me/persona"},
           {"title":"Update client confirmation copy","prompt":"do b","machine":"laptop","cwd":"/Users/me/persona"}
         ]}
        """
        let plan = try JSON.decoder.decode(TaskPlan.self, from: Data(planJSON.utf8))
        let planChoices = PlanChoices()
        planChoices.previewKey = "shot"
        planChoices.preview = PlanPermissionReview(
            permissions: [
                TaskPermissionPreview(requested: "auto", effective: "auto", source: "agent", revision: "rev-1",
                                      allowedModes: ["default", "auto"], machine: "studio", role: "Builder",
                                      workspace: "/Users/me/persona", agent: "claude"),
                TaskPermissionPreview(requested: "auto", effective: "", source: "agent", reason: "unsupported",
                                      revision: "", allowedModes: ["default"], machine: "laptop", role: "Builder",
                                      workspace: "/Users/me/persona", agent: "codex"),
            ],
            readyCount: 1,
            blockedCount: 1
        )

        func capture<V: View>(_ name: String, height: CGFloat = 844, _ content: V) async {
            for scheme: ColorScheme in [.light, .dark] {
                let window = UIWindow(windowScene: scene)
                window.frame = CGRect(x: 0, y: 0, width: 390, height: height)
                let root = content
                    .environment(appModel)
                    .environment(\.colorScheme, scheme)
                window.rootViewController = UIHostingController(rootView: root)
                window.overrideUserInterfaceStyle = scheme == .dark ? .dark : .light
                window.backgroundColor = .systemBackground
                window.isHidden = false
                window.layoutIfNeeded()
                try? await Task.sleep(for: .milliseconds(250))
                let image = UIGraphicsImageRenderer(bounds: window.bounds).image { _ in
                    window.drawHierarchy(in: window.bounds, afterScreenUpdates: true)
                }
                let tag = scheme == .dark ? "dark" : "light"
                try? image.pngData()?.write(to: URL(fileURLWithPath: "\(dir)/\(name)-\(tag).png"))
                window.isHidden = true
            }
        }

        await capture("ios-permissions-settings", height: 960, NavigationStack {
            Form { AgentPermissionsSections(injectedModel: permModel) }
                .themedGroupedPage()
                .navigationTitle(String(localized: "Default Permissions"))
                .navigationBarTitleDisplayMode(.inline)
        })
        await capture("ios-decision-execution-permission", height: 520, ScrollView {
            DecisionRow(todo: todo, ask: ask, group: "g1", answers: answers)
                .padding()
        }.themedPage())
        await capture("ios-plan-permission-preview", height: 640, ScrollView {
            VStack(alignment: .leading, spacing: Theme.Space.m) {
                PlanTaskRow(number: 1, task: plan.tasks[0], numbered: true, permission: planChoices.preview?.permissions[0])
                Divider()
                PlanTaskRow(number: 2, task: plan.tasks[1], numbered: true, permission: planChoices.preview?.permissions[1])
                NoticeBanner(text: String(localized: "\(1) ready to start · \(1) need attention [Agent Permissions]") + "\n" + String(localized: "Tasks that need attention will stay here for you to review. [Agent Permissions]"), tone: .caution, lineLimit: nil) {}
            }
            .card(padding: Theme.Space.l)
            .padding()
        }.themedPage())
    }
}

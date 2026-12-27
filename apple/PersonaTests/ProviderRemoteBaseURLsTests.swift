import Foundation
import Testing
@testable import Persona
import PersonaWire

/// Settings › Model Providers cross-computer and per-computer Base URLs (`remote_base_url` and `machine_base_urls`,
/// Refs #36483, #36563, #43924): loopback detection, progressive disclosure, unknown/offline machine preservation,
/// minimal diff PATCH serialization with explicit empty-string clears, URL and row validation, and trilingual copy.
@MainActor
struct ProviderRemoteBaseURLsTests {
    private static let machines = [
        Machine(id: "hub-box", name: "Studio Hub", kind: "local", online: true),
        Machine(id: "mac", name: "MacBook Pro", kind: "link", online: true),
        Machine(id: "work", name: "Work Linux", kind: "ssh", online: false),
        { var m = Machine(id: "pending-box", name: "New Laptop", kind: "link", online: true); m.trust = "pending"; return m }(),
    ]

    private func body(_ req: LocalRequest?) throws -> [String: JSONValue] {
        try #require(try JSON.decoder.decode(JSONValue.self, from: req?.body ?? Data()).object)
    }

    private func wizard(_ hub: FakeHub, existing: LauncherView? = nil) -> ProviderWizardModel {
        ProviderWizardModel(existing: existing, deps: .init(api: { hub.client }, machines: { Self.machines }))
    }

    private static func storedView(
        kind: String = "launcher",
        api: String = "messages",
        baseURL: String = "http://localhost:8088",
        remoteBaseURL: String? = "https://gw.example.com",
        machineBaseURLs: [String: String]? = [
            "work": "https://gw-work.example.com",
            "ghost-offline": "https://ghost-offline.example.com:8088",
        ]
    ) throws -> LauncherView {
        var extra = ""
        if let remoteBaseURL {
            extra += #","remote_base_url":"\#(remoteBaseURL)""#
        }
        if let machineBaseURLs {
            let pairs = machineBaseURLs.sorted(by: { $0.key < $1.key })
                .map { #""\#($0.key)":"\#($0.value)""# }
                .joined(separator: ",")
            extra += #","machine_base_urls":{\#(pairs)}"#
        }
        let json = #"""
        {"name":"gate","source":"persona","kind":"\#(kind)","agent":"claude","api":"\#(api)",
         "base_url":"\#(baseURL)","model":"m1","models":[{"id":"m1"}],"has_key":true,"auth":"bearer"\#(extra)}
        """#
        return try JSON.decoder.decode(LauncherView.self, from: Data(json.utf8))
    }

    // MARK: Loopback detection

    @Test func loopbackDetectionMatchesServerAndWebRules() {
        // Loopback (RFC 1122 / RFC 4291) and documentation-only (RFC 5737 / RFC 3849) test fixture addresses.
        let cases: [(String, Bool)] = [
            ("http://127.0.0.1:8088", true),
            ("  http://127.0.0.1:8088/v1  ", true),
            ("http://127.1.2.3", true),
            ("http://localhost:8088/", true),
            ("http://gw.localhost", true),
            ("http://sub.gw.localhost:3000", true),
            ("http://[::1]:8088", true),
            ("http://[0:0:0:0:0:0:0:1]:8088", true),
            ("https://LOCALHOST.:443/api", true),
            ("http://[::ffff:127.0.0.1]:8088", true),
            ("https://gw.example.com", false),
            ("http://203.0.113.1", false),
            ("http://[2001:db8::1]:8088", false),
            ("", false),
            ("   ", false),
            ("not a url", false),
            ("https://127.0.0.1.example.com", false),
            ("http://my-localhost.example.com", false),
            ("http://localhost..", false),
            ("ftp://127.0.0.1:8088", false),
        ]
        for (url, expected) in cases {
            #expect(ProviderRemoteBaseURLsForm.isLoopbackBaseURL(url) == expected, "URL: \(url)")
        }
    }

    // MARK: Progressive disclosure & loopback guidance

    @Test func progressiveDisclosureOpensOnlyForLoopbackOrExistingOverrides() throws {
        // Loopback main URL with no remote addresses: shows guidance and expands automatically.
        let loopback = wizard(FakeHub(), existing: try Self.storedView(remoteBaseURL: nil, machineBaseURLs: nil))
        #expect(loopback.supportsRemoteBaseURLs)
        #expect(loopback.isLoopbackBaseURL)
        #expect(loopback.needsLoopbackRemoteHint)
        #expect(loopback.shouldInitiallyExpandRemoteURLs)

        // Adding a remote address clears the warning guidance.
        loopback.remoteURLs.remoteBaseURL = "https://gw.example.com"
        #expect(!loopback.needsLoopbackRemoteHint)

        // Clearing remote_base_url and adding only a half-edited machine row keeps the warning visible.
        loopback.remoteURLs.remoteBaseURL = ""
        loopback.remoteURLs.machineBaseURLs = [MachineBaseURLRow(machineID: "mac", url: "")]
        #expect(loopback.remoteURLs.hasConfigured)
        #expect(!loopback.remoteURLs.hasEffective)
        #expect(loopback.needsLoopbackRemoteHint)

        // Completing the machine row clears the warning guidance.
        loopback.remoteURLs.machineBaseURLs[0].url = "https://mac.example.com"
        #expect(loopback.remoteURLs.hasEffective)
        #expect(!loopback.needsLoopbackRemoteHint)

        // Standard public URL with no overrides stays collapsed by default.
        let publicPlain = wizard(FakeHub(), existing: try Self.storedView(baseURL: "https://gw.example.com", remoteBaseURL: nil, machineBaseURLs: nil))
        #expect(publicPlain.supportsRemoteBaseURLs)
        #expect(!publicPlain.isLoopbackBaseURL)
        #expect(!publicPlain.needsLoopbackRemoteHint)
        #expect(!publicPlain.shouldInitiallyExpandRemoteURLs)

        // Standard public URL with an existing override expands so saved overrides stay visible.
        let publicWithOverride = wizard(FakeHub(), existing: try Self.storedView(baseURL: "https://gw.example.com", remoteBaseURL: nil, machineBaseURLs: ["mac": "https://mac.example.com"]))
        #expect(!publicWithOverride.needsLoopbackRemoteHint)
        #expect(publicWithOverride.shouldInitiallyExpandRemoteURLs)

        // Responses/Chat direct APIs stay hidden unless overrides are already configured; Messages direct API supports them.
        let responsesPlain = wizard(FakeHub(), existing: try Self.storedView(kind: "api", api: "responses", baseURL: "http://localhost:8088", remoteBaseURL: nil, machineBaseURLs: nil))
        #expect(!responsesPlain.supportsRemoteBaseURLs)
        #expect(!responsesPlain.needsLoopbackRemoteHint)

        let responsesConfigured = wizard(FakeHub(), existing: try Self.storedView(kind: "api", api: "responses", baseURL: "http://localhost:8088", remoteBaseURL: "https://gw.example.com", machineBaseURLs: nil))
        #expect(responsesConfigured.supportsRemoteBaseURLs)
        // Clearing a stored remote URL on a Responses provider keeps the section visible and sends explicit "" on save.
        responsesConfigured.remoteURLs.remoteBaseURL = ""
        #expect(responsesConfigured.supportsRemoteBaseURLs)
        #expect(responsesConfigured.input.remoteBaseURL == "")

        let messagesAPI = wizard(FakeHub(), existing: try Self.storedView(kind: "api", api: "messages", baseURL: "http://localhost:8088", remoteBaseURL: nil, machineBaseURLs: nil))
        #expect(messagesAPI.supportsRemoteBaseURLs)
        #expect(messagesAPI.needsLoopbackRemoteHint)
    }

    // MARK: Hydration, unknown/offline preservation, POST & minimal diff PUT serialization

    @Test func hydratesUnknownAndOfflineMachinesAndOmitsUnchangedFieldsOnSave() async throws {
        let hub = FakeHub()
        var bodies: [[String: JSONValue]] = []
        hub.on("PUT", "/api/v1/launchers/gate") { req in
            bodies.append(try JSON.decoder.decode(JSONValue.self, from: req.body ?? Data()).object ?? [:])
            return Data(#"{"ok":true}"#.utf8)
        }

        let stored = try Self.storedView()
        #expect(stored.remoteBaseURL == "https://gw.example.com")
        #expect(stored.machineBaseURLs == [
            "work": "https://gw-work.example.com",
            "ghost-offline": "https://ghost-offline.example.com:8088",
        ])

        let w = wizard(hub, existing: stored)
        #expect(w.remoteURLs.remoteBaseURL == "https://gw.example.com")
        #expect(w.remoteURLs.machineBaseURLs.map(\.machineID) == ["ghost-offline", "work"])
        #expect(w.remoteURLs.machineBaseURLs.map(\.url) == ["https://ghost-offline.example.com:8088", "https://gw-work.example.com"])

        // Unchanged save omits both remote_base_url and machine_base_urls so untouched unknown/offline entries survive.
        #expect(w.canSave)
        #expect(await w.save())
        let sent = try #require(bodies.first)
        #expect(!sent.keys.contains("remote_base_url"))
        #expect(!sent.keys.contains("machine_base_urls"))
    }

    @Test func postOmitsEmptyFieldsAndTrimsProvidedValues() async throws {
        let hub = FakeHub()
        var bodies: [[String: JSONValue]] = []
        hub.on("POST", "/api/v1/launchers") { req in
            bodies.append(try JSON.decoder.decode(JSONValue.self, from: req.body ?? Data()).object ?? [:])
            return Data(#"{"ok":true}"#.utf8)
        }

        let plain = wizard(hub)
        plain.kind = .custom
        plain.name = "gate_plain"
        plain.baseURL = "http://localhost:8088"
        plain.apiKey = "sk-test"
        plain.toggle(ProviderModel(id: "m1"))
        #expect(await plain.save())
        #expect(!bodies[0].keys.contains("remote_base_url"))
        #expect(!bodies[0].keys.contains("machine_base_urls"))

        let withRemote = wizard(hub)
        withRemote.kind = .custom
        withRemote.name = "gate_remote"
        withRemote.baseURL = "http://localhost:8088"
        withRemote.apiKey = "sk-test"
        withRemote.toggle(ProviderModel(id: "m1"))
        withRemote.remoteURLs.remoteBaseURL = "  https://gw.example.com  "
        withRemote.remoteURLs.machineBaseURLs = [MachineBaseURLRow(machineID: " mac ", url: "  https://mac-lan.example.com:8088  ")]
        #expect(withRemote.canContinueConnect && withRemote.canSave)
        #expect(await withRemote.save())
        #expect(bodies[1]["remote_base_url"]?.string == "https://gw.example.com")
        #expect(bodies[1]["machine_base_urls"]?.object == ["mac": .string("https://mac-lan.example.com:8088")])
    }

    @Test func putSendsMinimalPatchForAddEditRemoveWhilePreservingUntouchedUnknownMachine() async throws {
        let hub = FakeHub()
        var bodies: [[String: JSONValue]] = []
        hub.on("PUT", "/api/v1/launchers/gate") { req in
            bodies.append(try JSON.decoder.decode(JSONValue.self, from: req.body ?? Data()).object ?? [:])
            return Data(#"{"ok":true}"#.utf8)
        }

        let stored = try Self.storedView()
        let w = wizard(hub, existing: stored)
        w.remoteURLs.remoteBaseURL = "  https://gw-new.example.com  "
        // Keep ghost-offline untouched, remove work, add mac.
        let workID = try #require(w.remoteURLs.machineBaseURLs.first { $0.machineID == "work" }?.id)
        w.remoteURLs.removeRow(id: workID)
        w.remoteURLs.machineBaseURLs.append(MachineBaseURLRow(machineID: "mac", url: "  https://mac-tunnel.example.com  "))

        #expect(w.canSave)
        #expect(await w.save())
        let sent = try #require(bodies.first)
        #expect(sent["remote_base_url"]?.string == "https://gw-new.example.com")
        #expect(sent["machine_base_urls"]?.object == [
            "mac": .string("https://mac-tunnel.example.com"),
            "work": .string(""),
        ])
    }

    @Test func putSendsExplicitEmptyStringsWhenClearingRemoteURLAndMachineOverrides() async throws {
        let hub = FakeHub()
        var bodies: [[String: JSONValue]] = []
        hub.on("PUT", "/api/v1/launchers/gate") { req in
            bodies.append(try JSON.decoder.decode(JSONValue.self, from: req.body ?? Data()).object ?? [:])
            return Data(#"{"ok":true}"#.utf8)
        }

        let stored = try Self.storedView()

        // 1. Clearing remote_base_url to whitespace and removing all machine rows sends explicit "" for each.
        let w1 = wizard(hub, existing: stored)
        w1.remoteURLs.remoteBaseURL = "   "
        w1.remoteURLs.machineBaseURLs = []
        #expect(w1.canSave)
        #expect(await w1.save())
        #expect(bodies[0]["remote_base_url"] == .string(""))
        #expect(bodies[0]["machine_base_urls"]?.object == [
            "ghost-offline": .string(""),
            "work": .string(""),
        ])

        // 2. Emptying the URL of an already-saved machine row is valid and sends explicit "" only for that machine.
        let w2 = wizard(hub, existing: stored)
        let workIdx = try #require(w2.remoteURLs.machineBaseURLs.firstIndex { $0.machineID == "work" })
        w2.remoteURLs.machineBaseURLs[workIdx].url = "   "
        #expect(w2.remoteBaseURLsProblem == nil)
        #expect(w2.canContinueConnect && w2.canSave)
        #expect(await w2.save())
        #expect(!bodies[1].keys.contains("remote_base_url"))
        #expect(bodies[1]["machine_base_urls"]?.object == ["work": .string("")])
    }

    // MARK: Validation & probe isolation

    @Test func validatesRemoteURLsAndPerComputerRowsAndBlocksSaveWithoutBlockingHubProbe() async throws {
        // Remote URL validation
        for valid in ["", "   ", "https://gw.example.com", "  http://gw-lan.example.com:8088  ", "http://[::1]:8088/v1"] {
            #expect(ProviderRemoteBaseURLsForm.remoteBaseURLProblem(valid) == nil, "Expected valid: \(valid)")
        }
        for invalid in [
            "ftp://gw.example.com",
            "not-a-url",
            "http://",
            "http://:8080",
            "http:gw.example.com",
            "https://user:pw@gw.example.com",
            "https://user@gw.example.com",
            "https://gw.example.com?token=1",
            "https://gw.example.com#frag",
            "https://gw.example.com?",
            "https://gw.example.com#",
        ] {
            #expect(ProviderRemoteBaseURLsForm.remoteBaseURLProblem(invalid) != nil, "Expected invalid: \(invalid)")
        }

        // Row validation: empty machine, invalid URL, duplicates (including trimmed), missing URL for unsaved vs saved.
        let rows = [
            MachineBaseURLRow(machineID: "", url: "https://a.example.com"),
            MachineBaseURLRow(machineID: "mac", url: "ftp://bad.example.com"),
            MachineBaseURLRow(machineID: "work", url: "https://work1.example.com"),
            MachineBaseURLRow(machineID: " work ", url: "https://work2.example.com"),
            MachineBaseURLRow(machineID: "dev", url: ""),
            MachineBaseURLRow(machineID: "saved-box", url: ""),
        ]
        var form = ProviderRemoteBaseURLsForm()
        form.machineBaseURLs = rows
        let problems = form.rowProblems(savedIDs: ["saved-box"])
        try #require(problems.count == 6)
        #expect(problems[0].machine != nil && problems[0].url == nil)
        #expect(problems[1].machine == nil && problems[1].url != nil)
        #expect(problems[2].machine != nil)
        #expect(problems[3].machine != nil)
        #expect(problems[4].machine == nil && problems[4].url != nil)
        #expect(problems[5].machine == nil && problems[5].url == nil)

        // Invalid remote URL blocks Connect/Save without blocking hub reachability probes or altering probe payload.
        let hub = FakeHub()
        hub.on("POST", "/api/v1/launchers/test", json: #"{"ok":true,"ms":42,"model":"m1"}"#)
        hub.on("POST", "/api/v1/launchers/discover", json: #"{"models":[{"id":"m1"}]}"#)
        let w = wizard(hub, existing: try Self.storedView(remoteBaseURL: nil, machineBaseURLs: nil))
        w.remoteURLs.remoteBaseURL = "ftp://bad.example.com"
        #expect(w.remoteBaseURLsProblem != nil)
        #expect(!w.canContinueConnect)
        #expect(!w.canSave)
        #expect(w.connectionReady)
        #expect(w.canTest)

        await w.runTest()
        await w.discover()
        let testBody = try body(hub.sent("POST", "/api/v1/launchers/test").first)
        let discoverBody = try body(hub.sent("POST", "/api/v1/launchers/discover").first)
        #expect(!testBody.keys.contains("remote_base_url") && !testBody.keys.contains("machine_base_urls"))
        #expect(!discoverBody.keys.contains("remote_base_url") && !discoverBody.keys.contains("machine_base_urls"))

        // Fixing remote URL re-enables Connect and Save; invalid machine row blocks them again.
        w.remoteURLs.remoteBaseURL = "https://gw.example.com"
        #expect(w.canContinueConnect && w.canSave)
        w.remoteURLs.machineBaseURLs = [MachineBaseURLRow(machineID: "mac", url: "https://user:pw@mac.example.com")]
        #expect(!w.canContinueConnect && !w.canSave)
        w.remoteURLs.machineBaseURLs[0].url = "https://mac.example.com"
        #expect(w.canContinueConnect && w.canSave)
    }

    // MARK: Picker options, addRow, and detail view entries

    @Test func pickerOptionsAndDetailEntriesPreserveUnknownOfflineAndPendingMachines() throws {
        // addRow chooses the first unused confirmed machine, skipping pending computers.
        var form = ProviderRemoteBaseURLsForm()
        form.addRow(machines: Self.machines)
        form.addRow(machines: Self.machines)
        form.addRow(machines: Self.machines)
        form.addRow(machines: Self.machines)
        #expect(form.machineBaseURLs.map(\.machineID) == ["hub-box", "mac", "work", ""])

        // Confirmed machines exclude pending unless selected; offline shows suffix; unknown stays selectable.
        let unknownRow = MachineBaseURLRow(machineID: "ghost-offline", url: "https://ghost-offline.example.com:8088")
        let unknownOpts = ProviderRemoteBaseURLsForm.pickerOptions(for: unknownRow, machines: Self.machines)
        try #require(unknownOpts.map(\.id) == ["ghost-offline", "hub-box", "mac", "work"])
        #expect(unknownOpts[0].label.contains("ghost-offline"))
        #expect(unknownOpts[3].label.contains("Work Linux") && unknownOpts[3].label != "Work Linux")

        let pendingRow = MachineBaseURLRow(machineID: "pending-box", url: "https://pending.example.com")
        let pendingOpts = ProviderRemoteBaseURLsForm.pickerOptions(for: pendingRow, machines: Self.machines)
        #expect(pendingOpts.map(\.id) == ["hub-box", "mac", "work", "pending-box"])

        // Detail entries sort deterministically by machine ID and resolve display names while keeping unknown IDs.
        let stored = try Self.storedView()
        let details = ProviderRemoteBaseURLsForm.detailEntries(from: stored) { id in
            Self.machines.first { $0.id == id }?.name ?? id
        }
        #expect(details == [
            .init(id: "ghost-offline", label: "ghost-offline", url: "https://ghost-offline.example.com:8088"),
            .init(id: "work", label: "Work Linux", url: "https://gw-work.example.com"),
        ])
    }

    // MARK: Trilingual localization & plain-language copy

    @Test func trilingualLocalizationIsCompleteAndFreeOfInternalJargon() throws {
        let appleRoot = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
        let catalogURL = appleRoot.appending(path: "Shared/Localization/Localizable.xcstrings")
        let data = try Data(contentsOf: catalogURL)
        let root = try #require(try JSONSerialization.jsonObject(with: data) as? [String: Any])
        let strings = try #require(root["strings"] as? [String: [String: Any]])

        let requiredKeys = [
            "Addresses for other computers",
            "Optional",
            "Configured",
            "This address only works on the computer running the Persona server. To use this provider on other computers, enter a LAN or tunnel address below, or assign an address per computer; otherwise other computers will skip it.",
            "Address for other computers",
            "LAN, tunnel, or public address used by computers other than the Persona server. Leave empty to use the main URL above.",
            "Per-computer address overrides",
            "Set a dedicated address for a specific computer (such as its own tunnel port). Takes priority over the addresses above.",
            "Add computer address",
            "Computer",
            "Choose a computer…",
            "Address for this computer",
            "Remove computer address",
            "%@ (offline)",
            "%@ (not connected)",
            "Saving clears this computer's custom address.",
            "No computers are connected yet. Connect a computer to set a per-computer address.",
            "Other computers",
            "Per-computer addresses",
            "Enter a URL",
            "The URL must start with http(s)://",
            "The URL can't include a user, credentials, a query or a fragment",
            "Choose a computer",
            "Each computer can only have one address",
        ]
        let forbidden = ["loopback", "err_scope_loopback", "remote_base_url", "machine_base_urls"]

        for key in requiredKeys {
            let entry = try #require(strings[key], "Missing Localizable.xcstrings key: \(key)")
            let locs = try #require(entry["localizations"] as? [String: [String: Any]], "Missing localizations for: \(key)")
            for lang in ["en", "zh-Hans", "ja"] {
                let unit = try #require(locs[lang]?["stringUnit"] as? [String: Any], "Missing \(lang) stringUnit for: \(key)")
                #expect((unit["state"] as? String) == "translated", "\(lang) not translated for: \(key)")
                let value = try #require(unit["value"] as? String)
                #expect(!value.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, "Empty \(lang) value for: \(key)")
                let lower = value.lowercased()
                for term in forbidden {
                    #expect(!lower.contains(term), "Internal jargon '\(term)' leaked into \(lang) copy for \(key): \(value)")
                }
                if key.contains("%@") {
                    #expect(value.contains("%@") || value.contains("%1$@"), "Missing placeholder in \(lang) copy for \(key): \(value)")
                }
            }
        }
    }
}

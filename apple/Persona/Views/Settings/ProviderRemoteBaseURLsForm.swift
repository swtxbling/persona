import Darwin
import Foundation

/// One editable per-computer Base URL override row (models_launchers_baseurl.go).
nonisolated struct MachineBaseURLRow: Identifiable, Equatable, Hashable, Sendable {
    var id: UUID = UUID()
    var machineID: String
    var url: String
}

/// Cross-computer and per-computer Base URL overrides for a Persona-managed provider (models_launchers_baseurl.go).
/// Mirrors Web `providers.ts` (`isLoopbackBaseUrl`, `remoteBaseUrlProblem`, `machineBaseUrlProblems`, `providerBody`)
/// so local loopback gateways on the Persona server computer can be reached from other computers via a LAN, tunnel,
/// or per-computer address without losing untouched or unknown/offline computer IDs on save.
nonisolated struct ProviderRemoteBaseURLsForm: Equatable, Sendable {
    nonisolated struct RowProblem: Equatable, Sendable {
        var machine: String?
        var url: String?
        var first: String? { machine ?? url }
    }

    nonisolated struct Fields: Equatable, Sendable {
        var remoteBaseURL: String?
        var machineBaseURLs: [String: String]?
    }

    nonisolated struct PickerOption: Equatable, Hashable, Identifiable, Sendable {
        var id: String
        var label: String
    }

    nonisolated struct DetailEntry: Equatable, Hashable, Identifiable, Sendable {
        var id: String
        var label: String
        var url: String
    }

    /// Base URL computers other than the Persona server's own receive; empty clears a stored value on update.
    var remoteBaseURL: String = ""
    /// Per-computer Base URL overrides kept as ordered rows so unknown/offline computer IDs stay preserved.
    var machineBaseURLs: [MachineBaseURLRow] = []

    init() {}

    init(view: LauncherView?) {
        guard let view else { return }
        remoteBaseURL = view.remoteBaseURL ?? ""
        machineBaseURLs = (view.machineBaseURLs ?? [:])
            .filter { !$0.value.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
            .sorted { $0.key < $1.key }
            .map { MachineBaseURLRow(machineID: $0.key, url: $0.value) }
    }

    // MARK: Loopback & URL validation

    /// True when `raw` is an http(s) address pointing at this computer's own loopback interface
    /// (localhost, subdomains of localhost, IPv4 loopback, IPv6 loopback, or IPv4-mapped loopback),
    /// matching server `loopbackBase` in `models_launchers_baseurl.go` and Web `isLoopbackBaseUrl`.
    static func isLoopbackBaseURL(_ raw: String) -> Bool {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, let components = URLComponents(string: trimmed) else { return false }
        guard let scheme = components.scheme?.lowercased(), scheme == "http" || scheme == "https" else { return false }
        guard let rawHost = components.host, !rawHost.isEmpty else { return false }

        var host = rawHost.lowercased()
        if host.hasPrefix("[") && host.hasSuffix("]") {
            host = String(host.dropFirst().dropLast())
        }
        if host.hasSuffix(".") {
            host = String(host.dropLast())
        }
        guard !host.isEmpty else { return false }

        if host == "localhost" || host.hasSuffix(".localhost") {
            return true
        }
        var addr4 = in_addr()
        if inet_pton(AF_INET, host, &addr4) == 1 {
            return (UInt32(bigEndian: addr4.s_addr) >> 24) == 127
        }
        var addr6 = in6_addr()
        if inet_pton(AF_INET6, host, &addr6) == 1 {
            return withUnsafeBytes(of: &addr6) { rawBytes in
                guard rawBytes.count == 16 else { return false }
                // IPv6 loopback (first 15 bytes zero, last byte 1)
                let isIPv6Loopback = (0..<15).allSatisfy { rawBytes[$0] == 0 } && rawBytes[15] == 1
                if isIPv6Loopback { return true }
                // IPv4-mapped IPv6 loopback (10 zero bytes, two 0xff bytes, leading octet 127)
                let isIPv4MappedLoopback = (0..<10).allSatisfy { rawBytes[$0] == 0 }
                    && rawBytes[10] == 0xff && rawBytes[11] == 0xff
                    && rawBytes[12] == 127
                return isIPv4MappedLoopback
            }
        }
        return false
    }

    /// Validates a gateway Base URL against server `checkGateway`: http(s), non-empty host, valid optional port,
    /// and no embedded credentials, query string, or fragment.
    static func gatewayProblem(_ raw: String) -> String? {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.isEmpty { return String(localized: "Enter a URL") }
        guard let components = URLComponents(string: trimmed),
              let scheme = components.scheme?.lowercased(),
              scheme == "http" || scheme == "https",
              let host = components.host, !host.isEmpty else {
            return String(localized: "The URL must start with http(s)://")
        }
        if let port = components.port, !(1...65535).contains(port) {
            return String(localized: "The URL must start with http(s)://")
        }
        if components.percentEncodedUser != nil || components.percentEncodedPassword != nil
            || components.percentEncodedQuery != nil || components.percentEncodedFragment != nil {
            return String(localized: "The URL can't include a user, credentials, a query or a fragment")
        }
        return nil
    }

    /// Validates the optional `remote_base_url` field: empty is allowed, otherwise must pass `gatewayProblem`.
    static func remoteBaseURLProblem(_ raw: String) -> String? {
        if raw.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { return nil }
        return gatewayProblem(raw)
    }

    /// Machine IDs that already have a non-empty stored override on `view`.
    static func savedIDs(from view: LauncherView?) -> Set<String> {
        Set((view?.machineBaseURLs ?? [:]).compactMap { key, value in
            let id = key.trimmingCharacters(in: .whitespacesAndNewlines)
            let url = value.trimmingCharacters(in: .whitespacesAndNewlines)
            return (!id.isEmpty && !url.isEmpty) ? id : nil
        })
    }

    // MARK: Progressive disclosure state

    /// Whether the form has any configured remote URL or per-computer override row (including half-edited rows).
    var hasConfigured: Bool {
        !remoteBaseURL.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            || machineBaseURLs.contains {
                !$0.machineID.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
                    || !$0.url.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            }
    }

    /// Whether the form provides at least one usable cross-computer address (either `remoteBaseURL` or a complete row).
    var hasEffective: Bool {
        !remoteBaseURL.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            || machineBaseURLs.contains {
                !$0.machineID.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
                    && !$0.url.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            }
    }

    /// Launchers and Messages direct API providers can be delivered to remote computers; Responses/Chat direct APIs
    /// run on the server unless overrides are configured or already stored on `old` (so stored values can be cleared).
    func supports(kind: String?, api: String?, old: LauncherView? = nil) -> Bool {
        if kind != "api" || api == nil || api == "" || api == "messages" || hasConfigured { return true }
        guard let old else { return false }
        if !(old.remoteBaseURL ?? "").trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { return true }
        return (old.machineBaseURLs ?? [:]).values.contains { !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
    }

    /// True when a loopback main URL still lacks any cross-computer address and warrants plain-language guidance.
    func needsLoopbackHint(kind: String?, api: String?, baseURL: String, old: LauncherView? = nil) -> Bool {
        supports(kind: kind, api: api, old: old) && Self.isLoopbackBaseURL(baseURL) && !hasEffective
    }

    /// Opens automatically for loopback main URLs or when cross-computer addresses are already configured; stays
    /// collapsed by default for regular public URLs without overrides.
    func shouldInitiallyExpand(kind: String?, api: String?, baseURL: String, old: LauncherView? = nil) -> Bool {
        supports(kind: kind, api: api, old: old) && (Self.isLoopbackBaseURL(baseURL) || hasConfigured)
    }

    var remoteProblem: String? { Self.remoteBaseURLProblem(remoteBaseURL) }

    /// Validates per-computer Base URL rows: non-empty computer ID, unique computer IDs, and valid http(s) URLs.
    /// Emptying the URL of an already-saved computer ID (`savedIDs`) is allowed and clears that override on save.
    func rowProblems(savedIDs: Set<String> = []) -> [RowProblem] {
        var counts: [String: Int] = [:]
        for row in machineBaseURLs {
            let id = row.machineID.trimmingCharacters(in: .whitespacesAndNewlines)
            if !id.isEmpty { counts[id, default: 0] += 1 }
        }
        return machineBaseURLs.map { row in
            let id = row.machineID.trimmingCharacters(in: .whitespacesAndNewlines)
            let url = row.url.trimmingCharacters(in: .whitespacesAndNewlines)
            let machineProblem: String?
            if id.isEmpty {
                machineProblem = String(localized: "Choose a computer")
            } else if counts[id, default: 0] > 1 {
                machineProblem = String(localized: "Each computer can only have one address")
            } else {
                machineProblem = nil
            }
            let urlProblem: String?
            if url.isEmpty {
                urlProblem = (!id.isEmpty && savedIDs.contains(id)) ? nil : String(localized: "Enter a URL")
            } else {
                urlProblem = Self.gatewayProblem(url)
            }
            return RowProblem(machine: machineProblem, url: urlProblem)
        }
    }

    /// First validation problem across `remoteBaseURL` and `machineBaseURLs`, or nil when valid.
    func problem(savedIDs: Set<String> = []) -> String? {
        if let remoteProblem { return remoteProblem }
        return rowProblems(savedIDs: savedIDs).compactMap(\.first).first
    }

    // MARK: Row editing

    mutating func addRow(machines: [Machine]) {
        let confirmed = machines.filter { !$0.isPending }
        let used = Set(machineBaseURLs.map { $0.machineID.trimmingCharacters(in: .whitespacesAndNewlines) }.filter { !$0.isEmpty })
        let nextID = confirmed.first { !used.contains($0.id) }?.id ?? ""
        machineBaseURLs.append(MachineBaseURLRow(machineID: nextID, url: ""))
    }

    mutating func removeRow(id: UUID) {
        machineBaseURLs.removeAll { $0.id == id }
    }

    // MARK: Minimal diff POST / PUT payload

    /// Computes minimal diff fields for POST / PUT `/api/v1/launchers`:
    /// - On POST (`old == nil`), omits empty fields and sends trimmed non-empty values.
    /// - On PUT (`old != nil`), omits unchanged values so untouched unknown/offline computer IDs survive untouched,
    ///   and sends explicit empty strings `""` when clearing `remote_base_url` or removing/emptying a saved computer.
    func fields(old: LauncherView?) -> Fields {
        var out = Fields()
        let nextRemote = remoteBaseURL.trimmingCharacters(in: .whitespacesAndNewlines)
        let prevRemote = (old?.remoteBaseURL ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        if old != nil {
            if nextRemote != prevRemote { out.remoteBaseURL = nextRemote }
        } else if !nextRemote.isEmpty {
            out.remoteBaseURL = nextRemote
        }

        var nextMachines: [String: String] = [:]
        for row in machineBaseURLs {
            let id = row.machineID.trimmingCharacters(in: .whitespacesAndNewlines)
            let url = row.url.trimmingCharacters(in: .whitespacesAndNewlines)
            if !id.isEmpty, !url.isEmpty { nextMachines[id] = url }
        }
        if let old {
            let prevMachines = old.machineBaseURLs ?? [:]
            var patch: [String: String] = [:]
            for (id, url) in nextMachines {
                let prev = (prevMachines[id] ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
                if url != prev { patch[id] = url }
            }
            for (id, prevURL) in prevMachines {
                if !prevURL.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, nextMachines[id] == nil {
                    patch[id] = ""
                }
            }
            if !patch.isEmpty { out.machineBaseURLs = patch }
        } else if !nextMachines.isEmpty {
            out.machineBaseURLs = nextMachines
        }
        return out
    }

    func apply(to input: inout LauncherInput, old: LauncherView?) {
        let diff = fields(old: old)
        input.remoteBaseURL = diff.remoteBaseURL
        input.machineBaseURLs = diff.machineBaseURLs
    }

    // MARK: Display helpers

    /// Picker choices for one row: confirmed computers (with offline markers), plus the row's current computer if it
    /// is pending or unknown so saved overrides are never dropped by the picker.
    static func pickerOptions(for row: MachineBaseURLRow, machines: [Machine]) -> [PickerOption] {
        let confirmed = machines.filter { !$0.isPending }
        let knownIDs = Set(machines.map(\.id))
        let trimmedID = row.machineID.trimmingCharacters(in: .whitespacesAndNewlines)
        var options: [PickerOption] = []
        if !trimmedID.isEmpty, !knownIDs.contains(trimmedID) {
            options.append(PickerOption(id: row.machineID, label: String(localized: "\(trimmedID) (not connected)")))
        }
        var listed = confirmed
        if !trimmedID.isEmpty, let pending = machines.first(where: { $0.id == trimmedID && $0.isPending }) {
            listed.append(pending)
        }
        for m in listed {
            let display = m.name.isEmpty ? m.id : m.name
            let label = m.online ? display : String(localized: "\(display) (offline)")
            options.append(PickerOption(id: m.id, label: label))
        }
        return options
    }

    /// Sorted non-empty per-computer overrides for the provider detail view.
    static func detailEntries(from view: LauncherView, name: (String) -> String) -> [DetailEntry] {
        (view.machineBaseURLs ?? [:])
            .compactMap { id, raw -> DetailEntry? in
                let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
                guard !trimmed.isEmpty else { return nil }
                return DetailEntry(id: id, label: name(id), url: trimmed)
            }
            .sorted { $0.id < $1.id }
    }
}

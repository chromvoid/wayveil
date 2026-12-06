#if os(iOS)
import Foundation
import NetworkExtension
import Security

enum VPNActionSource: String {
    case app
    case controlCenter = "control_center"
}

struct VPNDiagnosticEvent: Codable {
    let id: UUID
    let milliseconds: Int64
    let name: String
    let attributes: [String: String]
    // Only attach a bearer token when the currently enrolled device produced this event.
    let device: String?
    let version: String
    let build: String

    init(_ name: String, _ attributes: [String: String], device: String?, at: Date = Date()) {
        id = UUID()
        milliseconds = Int64(at.timeIntervalSince1970 * 1000)
        self.name = name
        self.attributes = attributes
        self.device = device
        version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? ""
        build = Bundle.main.object(forInfoDictionaryKey: "CFBundleVersion") as? String ?? ""
    }

    var account: String { "\(milliseconds)-\(id.uuidString)" }

    static func payload(_ events: [Self], installation: UUID) throws -> Data {
        func attribute(_ key: String, _ value: String) -> [String: Any] {
            ["key": key, "value": ["stringValue": value]]
        }
        let resource = ["wayveil.installation_id": installation.uuidString, "service.name": "wayveil-ios",
                        "service.version": events.last?.version ?? "", "os.name": "ios"]
        let records: [[String: Any]] = events.map { event in
            var fields = event.attributes
            fields["event.id"] = event.id.uuidString
            fields["service.version"] = event.version
            fields["service.version.code"] = event.build
            return ["eventName": event.name, "timeUnixNano": String(event.milliseconds * 1_000_000),
                    "severityText": "INFO", "severityNumber": 9, "attributes": fields.map(attribute)]
        }
        return try JSONSerialization.data(withJSONObject: ["resourceLogs": [
            ["resource": ["attributes": resource.map(attribute)], "scopeLogs": [["logRecords": records]]]
        ]])
    }
}

// Each event owns a keychain item. App, control and provider can append and acknowledge independently.
enum VPNDiagnostics {
    private static let consentService = "com.chromvoid.vpn.diagnostics.consent"
    private static let startService = "com.chromvoid.vpn.diagnostics.start"
    private static let startKey = "wayveil.pendingStart"

    private static func query(_ service: String, account: String? = nil) -> [String: Any] {
        var query: [String: Any] = [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service,
                                    kSecAttrAccessGroup as String: AppIdentity.keychainAccessGroup,
                                    kSecAttrSynchronizable as String: false]
        query[kSecAttrAccount as String] = account
        return query
    }

    private static func add(_ data: Data, service: String, account: String) -> OSStatus {
        var item = query(service, account: account)
        item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        item[kSecValueData as String] = data
        return SecItemAdd(item as CFDictionary, nil)
    }

    static var installation: UUID? {
        var item = query(consentService, account: "installation")
        item[kSecReturnData as String] = true
        var result: CFTypeRef?
        guard SecItemCopyMatching(item as CFDictionary, &result) == errSecSuccess, let data = result as? Data,
              let value = String(data: data, encoding: .utf8) else { return nil }
        return UUID(uuidString: value)
    }

    static func setEnabled(_ enabled: Bool) {
        if enabled {
            _ = add(Data(UUID().uuidString.utf8), service: consentService, account: "installation")
        } else if let current = installation {
            SecItemDelete(query(consentService, account: "installation") as CFDictionary)
            SecItemDelete(query(service(current)) as CFDictionary)
            SecItemDelete(query(startService, account: current.uuidString) as CFDictionary)
        }
    }

    private static func service(_ id: UUID) -> String { "com.chromvoid.vpn.diagnostics.events." + id.uuidString }

    static func record(_ name: String, _ fields: [String: String], at: Date = Date()) {
        guard let installation else { return }
        let event = VPNDiagnosticEvent(name, fields, device: (try? AccessStore().readAccess())?.device, at: at)
        enqueue(event, installation: installation)
        guard self.installation == installation else { acknowledge(event, installation: installation); return }
        flush()
    }

    static func enqueue(_ event: VPNDiagnosticEvent, installation: UUID) {
        guard let data = try? JSONEncoder().encode(event),
              add(data, service: service(installation), account: event.account) == errSecSuccess else { return }
        _ = accounts(installation)
    }

    static func flush() { Task { await VPNDiagnosticUpload.shared.schedule() } }

    private static func accounts(_ installation: UUID) -> [String] {
        var item = query(service(installation))
        item[kSecReturnAttributes as String] = true
        item[kSecMatchLimit as String] = kSecMatchLimitAll
        var result: CFTypeRef?
        guard SecItemCopyMatching(item as CFDictionary, &result) == errSecSuccess,
              let rows = result as? [[String: Any]] else { return [] }
        let now = Date().timeIntervalSince1970
        var kept: [String] = []
        for account in rows.compactMap({ $0[kSecAttrAccount as String] as? String }).sorted(by: >) {
            if let millis = Double(account.prefix(while: { $0 != "-" })),
               (now - 7 * 86400 ... now + 86400).contains(millis / 1000), kept.count < 256 {
                kept.append(account)
            } else {
                SecItemDelete(query(service(installation), account: account) as CFDictionary)
            }
        }
        return kept.reversed()
    }

    static func pending(_ installation: UUID) -> [VPNDiagnosticEvent] {
        accounts(installation).prefix(32).compactMap { account in
            var item = query(service(installation), account: account)
            item[kSecReturnData as String] = true
            var result: CFTypeRef?
            guard SecItemCopyMatching(item as CFDictionary, &result) == errSecSuccess, let data = result as? Data else { return nil }
            return try? JSONDecoder().decode(VPNDiagnosticEvent.self, from: data)
        }
    }

    static func deliver(_ batch: [VPNDiagnosticEvent], installation: UUID, token: String, client: AccessHTTPClient) async throws {
        let body = try VPNDiagnosticEvent.payload(batch, installation: installation)
        let response = try await client.request(method: "POST", path: "/v1/telemetry/logs", token: token, body: body)
        guard let reply = try JSONSerialization.jsonObject(with: response) as? [String: Any],
              reply["partialSuccess"] == nil else { throw AccessFailure("incomplete_batch") }
        for event in batch { acknowledge(event, installation: installation) }
    }

    private static func acknowledge(_ event: VPNDiagnosticEvent, installation: UUID) {
        SecItemDelete(query(service(installation), account: event.account) as CFDictionary)
    }

    static func action(_ action: String, source: VPNActionSource, id: UUID) {
        record("vpn.user_action", ["action": action, "source": source.rawValue, "action.id": id.uuidString])
    }

    static func startOptions(_ source: VPNActionSource, action: UUID) -> [String: NSObject] {
        ["wayveil.source": source.rawValue as NSString, "wayveil.action": action.uuidString as NSString]
    }

    static func stopReason(_ reason: NEProviderStopReason) -> String {
        // Raw values are stable across iOS versions, including reasons added by newer SDKs.
        let names = ["none", "user_initiated", "provider_failed", "no_network", "unrecoverable_network_change",
                     "provider_disabled", "authentication_canceled", "configuration_failed", "idle_timeout",
                     "configuration_disabled", "configuration_removed", "superseded", "user_logout", "user_switch",
                     "connection_failed", "sleep", "app_update", "internal_error"]
        return names.indices.contains(reason.rawValue) ? names[reason.rawValue] : "unknown"
    }

    // Saving On Demand preferences can start the provider before startTunnel(options:) is called.
    // Only the first launch with this exact saved configuration may claim the tap.
    static func prepareStart(_ tunnel: NETunnelProviderProtocol, source: VPNActionSource, action: UUID,
                             installation: UUID? = VPNDiagnostics.installation, now: Date = Date()) {
        guard let installation else { return }
        let key = query(startService, account: installation.uuidString)
        let marker = [kSecAttrGeneric as String: Data(action.uuidString.utf8)]
        var item = key.merging(marker) { _, new in new }
        item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        var status = SecItemAdd(item as CFDictionary, nil)
        if status == errSecDuplicateItem { status = SecItemUpdate(key as CFDictionary, marker as CFDictionary) }
        guard status == errSecSuccess else { return }

        var fields = startOptions(source, action: action)
        fields["issuedAt"] = NSNumber(value: now.timeIntervalSince1970)
        var configuration = tunnel.providerConfiguration ?? [:]
        configuration[startKey] = fields
        tunnel.providerConfiguration = configuration
    }

    static func cancelPreparedStart(_ tunnel: NETunnelProviderProtocol) {
        let saved = tunnel.providerConfiguration?[startKey] as? [String: NSObject]
        if let raw = saved?["wayveil.action"] as? String, let id = UUID(uuidString: raw) { discardStart(id) }
    }

    @discardableResult
    static func discardStart(_ action: UUID, installation: UUID? = VPNDiagnostics.installation) -> Bool {
        guard let installation else { return false }
        var key = query(startService, account: installation.uuidString)
        // Matching and deleting in one operation prevents a second provider from reusing the same tap.
        key[kSecAttrGeneric as String] = Data(action.uuidString.utf8)
        return SecItemDelete(key as CFDictionary) == errSecSuccess
    }

    static func startFields(_ options: [String: NSObject]?, tunnel: NETunnelProviderProtocol? = nil,
                            installation: UUID? = VPNDiagnostics.installation, now: Date = Date()) -> [String: String] {
        func action(_ fields: [String: NSObject]?) -> (source: VPNActionSource, id: UUID)? {
            guard let value = fields?["wayveil.source"] as? String, let source = VPNActionSource(rawValue: value),
                  let raw = fields?["wayveil.action"] as? String, let id = UUID(uuidString: raw) else { return nil }
            return (source, id)
        }

        let saved = tunnel?.providerConfiguration?[startKey] as? [String: NSObject]
        let savedAction = action(saved)
        let claimed = savedAction.map { discardStart($0.id, installation: installation) } ?? false
        if let (source, id) = action(options) {
            if id != savedAction?.id { discardStart(id, installation: installation) }
            return ["source": source.rawValue, "action.id": id.uuidString, "action.link": "start_options"]
        }
        // An abandoned connection attempt must not label a much later On Demand start.
        guard claimed, let (source, id) = savedAction, let issued = saved?["issuedAt"] as? NSNumber,
              (0...120).contains(now.timeIntervalSince1970 - issued.doubleValue) else {
            return ["source": "system_or_unspecified"]
        }
        return ["source": source.rawValue, "action.id": id.uuidString, "action.link": "saved_configuration"]
    }
}

private actor VPNDiagnosticUpload {
    static let shared = VPNDiagnosticUpload()
    private var scheduled = false
    private var retryAfter = Date.distantPast
    private var backoff: TimeInterval = 10

    func schedule() {
        guard !scheduled else { return }
        scheduled = true
        Task {
            let delay = max(1, retryAfter.timeIntervalSinceNow)
            try? await Task.sleep(nanoseconds: UInt64(min(delay, 3600) * 1e9))
            await send()
        }
    }

    private func send() async {
        guard let installation = VPNDiagnostics.installation else { scheduled = false; return }
        let pending = VPNDiagnostics.pending(installation)
        guard let first = pending.first else { scheduled = false; return }
        let batch = pending.filter { $0.device == first.device }
        do {
            let access = try AccessStore().readAccess()
            let token = first.device == access?.device ? access?.token ?? "" : ""
            guard VPNDiagnostics.installation == installation else { scheduled = false; return }
            try await VPNDiagnostics.deliver(batch, installation: installation, token: token, client: AccessHTTPClient())
            backoff = 10
            retryAfter = Date().addingTimeInterval(10)
        } catch {
            let rateLimited = (error as? AccessFailure)?.code == "try_again_later"
            retryAfter = Date().addingTimeInterval(rateLimited ? 3600 : backoff)
            backoff = min(backoff * 2, 300)
        }
        scheduled = false
        if !VPNDiagnostics.pending(installation).isEmpty { schedule() }
    }
}
#endif

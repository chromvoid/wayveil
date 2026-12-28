#if os(macOS)
import Foundation

// A system extension runs as root. The user app owns the Keychain items and passes
// a single connection's inputs at start, never in the saved VPN configuration.
final class DirectTunnelState: AccessStorage, @unchecked Sendable {
    private static let key = "wayveil.connection"
    private struct Snapshot: Codable {
        let access: DeviceAccess?
        let catalog: Data?
        let profile: Data?
        let overrides: Data
        let totals: TunnelMetricsTotals?
    }

    static func startOptions() throws -> [String: NSObject] {
        let store = AccessStore()
        let access = try store.readAccess()
        let previous = ProfileStore.tunnelMetricsSnapshot
        let totals = previous.map { TunnelMetricsTotals(total: $0.total, month: $0.month,
            trackingStartedAt: $0.trackingStartedAt, monthComponents: $0.monthComponents) }
        return try startOptions(access: access, catalog: access == nil ? nil : store.readCatalog(),
                                profile: access == nil ? ProfileStore.read() : nil,
                                overrides: RoutingOverrideStore.read(), totals: totals)
    }

    static func startOptions(access: DeviceAccess?, catalog: Data?, profile: ConnectionProfile?,
                             overrides: RoutingOverrides, totals: TunnelMetricsTotals? = nil) throws -> [String: NSObject] {
        if let access, access.device.isEmpty || !access.invitation.isEmpty { throw AccessFailure("activating") }
        let snapshot = try Snapshot(access: access, catalog: catalog, profile: profile.map { try JSONEncoder().encode($0) },
                                    overrides: JSONEncoder().encode(overrides), totals: totals)
        return [key: try PropertyListEncoder().encode(snapshot) as NSData]
    }

    let profile: ConnectionProfile?
    let overrides: RoutingOverrides
    let totals: TunnelMetricsTotals?
    private let lock = NSLock()
    private var access: DeviceAccess?
    private var catalog: Data?
    private var pool: StoredEntryPool?

    init(options: [String: NSObject]?) throws {
        guard let data = options?[Self.key] as? Data, data.count <= 512 * 1024 else { throw ProfileError.invalid }
        let snapshot = try PropertyListDecoder().decode(Snapshot.self, from: data)
        if let access = snapshot.access {
            guard !access.device.isEmpty, !access.installation.isEmpty, !access.token.isEmpty,
                  access.invitation.isEmpty, snapshot.profile == nil else { throw ProfileError.invalid }
            if let catalog = snapshot.catalog, try NodeCatalog.parse(catalog).device != access.device {
                throw ProfileError.invalid
            }
            self.access = access
            self.catalog = snapshot.catalog
            profile = nil
        } else {
            guard let data = snapshot.profile, snapshot.catalog == nil,
                  let text = String(data: data, encoding: .utf8) else { throw ProfileError.invalid }
            profile = try ConnectionProfile.parse(text)
        }
        overrides = try RoutingOverrides.parse(snapshot.overrides)
        totals = snapshot.totals
    }

    // AccessManager serializes catalog changes. The provider also reads the pin
    // on its work queue while the manager may be refreshing a ticket.
    func readAccess() -> DeviceAccess? { lock.withLock { access } }
    func saveAccess(_ value: DeviceAccess) { lock.withLock { access = value } }
    func readCatalog() -> Data? { lock.withLock { catalog } }
    func saveCatalog(_ data: Data) { lock.withLock { catalog = data } }
    func readEntryPool() -> StoredEntryPool? { lock.withLock { pool } }
    func saveEntryPool(_ value: StoredEntryPool?) { lock.withLock { pool = value } }
    func removeCatalog() { lock.withLock { catalog = nil; pool = nil } }
    func removeAccess() { lock.withLock { access = nil; catalog = nil; pool = nil } }

    private struct Selection: Codable {
        let device: String
        let pinnedNode: String?
    }

    static func selectionMessage(_ access: DeviceAccess) throws -> Data {
        try JSONEncoder().encode(Selection(device: access.device, pinnedNode: access.pinned ? access.node : nil))
    }

    func applySelection(_ data: Data, to manager: AccessManager) async throws {
        let selection = try JSONDecoder().decode(Selection.self, from: data)
        guard selection.device == readAccess()?.device else { throw AccessFailure("unauthorized") }
        if let id = selection.pinnedNode { try await manager.select(id) }
        else { try await manager.selectAuto() }
    }
}
#endif

import Foundation

extension JSONValue {
    var routeTier: Int? {
        guard case .object(let fields) = self, case .number(let tier)? = fields["route_tier"],
              let value = Int(tier.description), (1...4).contains(value) else { return nil }
        return value
    }

    var endpointID: String? {
        guard case .object(let fields) = self, case .string(let id)? = fields["id"] else { return nil }
        return id
    }

    var isISPEntry: Bool {
        guard case .object(let fields) = self else { return false }
        return fields["entry_socks5"] != nil
    }

    var isManagedRelayEndpoint: Bool {
        endpointID?.hasPrefix("relay.") == true
    }
}

enum TunnelConfiguration {
    private struct Configuration: Encodable {
        let profile: ConnectionProfile
        let routing: String
        let rules: RoutingRules
        let endpoints: [JSONValue]?
        let preferredEndpoint: String?
        let entryFallback: Bool?
        let parallelStart: Bool?

        enum CodingKeys: String, CodingKey {
            case profile, routing, rules, endpoints
            case preferredEndpoint = "preferred_endpoint"
            case entryFallback = "entry_fallback"
            case parallelStart = "parallel_start"
        }
    }

    static func make(profile: ConnectionProfile, base: RoutingDocument,
                     overrides: RoutingOverrides = .empty, endpoints: [JSONValue]? = nil,
                     preferredEndpoint: String? = nil, entryFallback: Bool = false, parallelStart: Bool = false, russiaExit: Bool = false) throws -> String {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        let points = endpoints?.isEmpty == false ? endpoints : nil
        let ranked = points?.contains { $0.routeTier != nil } == true
        let ordered = ranked
            ? points?.sorted { ($0.routeTier ?? 5) < ($1.routeTier ?? 5) }
            : points?.sorted { !$0.isManagedRelayEndpoint && $1.isManagedRelayEndpoint }
        let preference: String?
        if ranked {
            let firstTier = ordered?.first?.routeTier
            preference = ordered?.first {
                (entryFallback ? $0.isISPEntry : $0.routeTier == firstTier) && $0.endpointID == preferredEndpoint
            }?.endpointID
        } else {
            preference = points == nil || preferredEndpoint?.hasPrefix("relay.") == true ? nil : preferredEndpoint
        }
        let configuration = Configuration(profile: profile, routing: russiaExit ? "ALL" : "RUSSIAN_DIRECT",
            rules: russiaExit ? RoutingRules(base: RoutingDocument(version: base.version, categories: []), overrides: .empty)
                               : RoutingRules(base: base, overrides: overrides),
            endpoints: ordered, preferredEndpoint: preference, entryFallback: entryFallback ? true : nil,
            parallelStart: parallelStart ? true : nil)
        return String(decoding: try encoder.encode(configuration), as: UTF8.self)
    }
}

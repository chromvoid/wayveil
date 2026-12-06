import NetworkExtension

struct VPNControlValue {
    let isOn: Bool
    let statusKey: String
}

func vpnControlValue(for status: NEVPNStatus?, onDemand: Bool = false) -> VPNControlValue {
    switch status {
    case .connecting?:
        return VPNControlValue(isOn: true, statusKey: "connecting")
    case .connected?:
        return VPNControlValue(isOn: true, statusKey: "connected")
    case .reasserting?:
        return VPNControlValue(isOn: true, statusKey: "reconnecting")
    case .disconnecting?:
        return VPNControlValue(isOn: false, statusKey: "stopping")
    case .disconnected? where onDemand:
        return VPNControlValue(isOn: true, statusKey: "reconnecting")
    case .disconnected?, .invalid?, nil:
        return VPNControlValue(isOn: false, statusKey: "disconnected")
    @unknown default:
        return VPNControlValue(isOn: false, statusKey: "disconnected")
    }
}

#if os(iOS)
extension NETunnelProviderManager {
    func enableReconnect(source: VPNActionSource, action: UUID) {
        if [.invalid, .disconnected].contains(connection.status), let tunnel = protocolConfiguration as? NETunnelProviderProtocol {
            VPNDiagnostics.prepareStart(tunnel, source: source, action: action)
            protocolConfiguration = tunnel
        }
        onDemandRules = [NEOnDemandRuleConnect()]
        isOnDemandEnabled = true
    }

    // Persist the user's off switch before stopping, so network traffic cannot restart the tunnel.
    func stopUserConnection(action: UUID) async throws {
        if let tunnel = protocolConfiguration as? NETunnelProviderProtocol {
            VPNDiagnostics.cancelPreparedStart(tunnel)
        }
        try await disableOnDemand()
        VPNDiagnostics.record("vpn.stop_requested", ["action.id": action.uuidString, "on_demand": String(isOnDemandEnabled)])
        connection.stopVPNTunnel()
    }

    func disableOnDemand() async throws {
        guard isOnDemandEnabled else { return }
        isOnDemandEnabled = false
        try await saveToPreferences()
        try await loadFromPreferences()
    }
}
#endif

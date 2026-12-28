import SwiftUI

enum Brand {
    // ChromVoid's dark palette (hue 232 in OKLCH); its HEX fallbacks are in chromvoid's business/brand/color-system.md.
    static let cyan = Color(red: 132 / 255, green: 213 / 255, blue: 255 / 255)
    static let background = Color(red: 11 / 255, green: 13 / 255, blue: 16 / 255)
    static let pageTop = Color(red: 14 / 255, green: 45 / 255, blue: 59 / 255)
    static let panel = Color(red: 20 / 255, green: 27 / 255, blue: 34 / 255)
    static let text = Color(red: 237 / 255, green: 243 / 255, blue: 248 / 255)
    static let muted = Color(red: 165 / 255, green: 180 / 255, blue: 194 / 255)
    static let ready = Color(red: 18 / 255, green: 58 / 255, blue: 77 / 255)
    static let ink = Color(red: 7 / 255, green: 44 / 255, blue: 60 / 255)
}

struct PortalButton: View {
    let phase: TunnelPhase
    let style: PortalStyle
    /// The tunnel's live traffic in bytes per second, nil when it is not connected or not known yet.
    let traffic: Double?
    let enabled: Bool
    var viewportHeight: CGFloat = .infinity
    let action: () -> Void
    @Environment(\.scenePhase) private var scenePhase
    @ScaledMetric(relativeTo: .body) private var scaledDiameter = 164.0
    @State private var logoBounds = CGRect.zero
    @State private var pressed = false
    private var diameter: CGFloat { min(236, scaledDiameter) }
    #if os(iOS)
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    private var showsMetal: Bool { !reduceMotion }
    @State private var visible = true
    private var portalActive: Bool { scenePhase == .active && visible }

    private var phaseSymbol: String {
        switch phase {
        case .disconnected: return "power"
        case .connecting: return "ellipsis"
        case .connected: return "checkmark.shield.fill"
        case .reconnecting: return "arrow.clockwise"
        case .stopping: return "stop.fill"
        case .error: return "exclamationmark.triangle.fill"
        }
    }
    #else
    private var showsMetal: Bool { true }
    // A Mac window stays on screen while another app is in front; the renderer stops when it is hidden or minimized.
    private var portalActive: Bool { scenePhase != .background }
    #endif

    var body: some View {
        GeometryReader { geometry in
            let side = min(diameter + 128, geometry.size.width)
            let buttonDiameter = min(diameter, side * 0.6)
            ZStack {
                #if os(iOS)
                // The opaque centre of a rendered Metal frame covers this face as soon as it is ready.
                Circle().fill(pressed ? Brand.ready : Brand.panel)
                    .overlay {
                        Circle().strokeBorder(
                            LinearGradient(colors: [Brand.cyan, Brand.ready, Brand.cyan], startPoint: .topLeading, endPoint: .bottomTrailing),
                            lineWidth: phase == .connected ? 4 : 2)
                    }
                    .frame(width: buttonDiameter * 1.37, height: buttonDiameter * 1.37)
                    .accessibilityHidden(true)
                Image("PortalCyan").resizable()
                    .frame(width: logoBounds.width, height: logoBounds.height)
                    .position(x: logoBounds.midX, y: logoBounds.midY)
                    .accessibilityHidden(true)
                #else
                Circle().stroke(Brand.cyan.opacity(0.12), lineWidth: 1)
                    .frame(width: buttonDiameter * 1.37, height: buttonDiameter * 1.37)
                    .accessibilityHidden(true)
                #endif
                if showsMetal {
                    PortalEffect(phase: phase, buttonDiameter: buttonDiameter, logoBounds: logoBounds, active: portalActive,
                                 pressed: pressed, traffic: traffic, style: style)
                        .allowsHitTesting(false).accessibilityHidden(true)
                }
                Button(action: action) {
                    VStack(spacing: 8) {
                        Color.clear.frame(width: buttonDiameter * 0.38, height: buttonDiameter * 0.38)
                            .background(GeometryReader { proxy in
                                Color.clear.preference(key: PortalLogoBoundsKey.self,
                                                       value: proxy.frame(in: .named("portalStage")))
                            })
                            #if os(iOS)
                            .overlay(alignment: .bottomTrailing) {
                                Image(systemName: phaseSymbol)
                                    .font(.system(size: buttonDiameter * 0.075, weight: .bold))
                                    .frame(width: buttonDiameter * 0.14, height: buttonDiameter * 0.14)
                                    .background(Brand.panel, in: Circle())
                            }
                            #endif
                            .accessibilityHidden(true)
                        Text(L(phase.running ? "disconnect" : "connect"))
                            #if os(iOS)
                            .font((buttonDiameter < 132 ? Font.caption : .subheadline).weight(.semibold))
                            .multilineTextAlignment(.center)
                            .lineLimit(1).minimumScaleFactor(0.7)
                            .frame(width: buttonDiameter * 1.08)
                            #else
                            .font(.subheadline.weight(.semibold)).multilineTextAlignment(.center).padding(.horizontal, 12)
                            #endif
                    }
                    .foregroundColor(Brand.cyan)
                    .frame(width: buttonDiameter, height: buttonDiameter)
                    // The ring reads as the edge of the button, so a tap anywhere up to its outer edge counts.
                    .frame(width: buttonDiameter * 1.5, height: buttonDiameter * 1.5)
                    .contentShape(Circle())
                }
                .buttonStyle(PortalPressStyle(pressed: $pressed))
                .disabled(!enabled || phase == .stopping)
                .accessibilityLabel(L(phase.running ? "disconnect" : "connect"))
                .accessibilityValue(L(phase.rawValue))
            }
            .frame(width: side, height: side)
            .coordinateSpace(name: "portalStage")
            .onPreferenceChange(PortalLogoBoundsKey.self) { logoBounds = $0 }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
        #if os(iOS)
        .aspectRatio(1, contentMode: .fit)
        .onGeometryChange(for: Bool.self) { proxy in
            let frame = proxy.frame(in: .named("homeScroll"))
            return frame.maxY > 0 && frame.minY < viewportHeight
        } action: { visible = $0 }
        #else
        .frame(height: diameter + 128)
        #endif
    }
}

/// Shows no pressed look of its own: it hands the press to the portal ring, which answers it.
private struct PortalPressStyle: ButtonStyle {
    @Binding var pressed: Bool

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .onChange(of: configuration.isPressed) { pressed = $0 }
    }
}

private struct PortalLogoBoundsKey: PreferenceKey {
    static var defaultValue = CGRect.zero
    static func reduce(value: inout CGRect, nextValue: () -> CGRect) { value = nextValue() }
}

#if os(iOS)
import SwiftUI

enum HomeLayout: String, CaseIterable {
    case minimal, balanced, dashboard
}

struct AppearanceSheet: View {
    @Binding var layout: HomeLayout
    @Binding var style: PortalStyle
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 10) {
                    Text(L("home_layout")).foregroundColor(Brand.muted)
                    ForEach(HomeLayout.allCases, id: \.self) { option in
                        choice(selected: layout == option, action: { layout = option }) {
                            thumbnail(option)
                            VStack(alignment: .leading, spacing: 4) {
                                Text(option.rawValue.capitalized).font(.headline)
                                Text(L("home_\(option.rawValue)_hint")).font(.footnote).foregroundColor(Brand.muted)
                            }
                        }
                    }
                    Text(L("portal_animation")).foregroundColor(Brand.muted).padding(.top, 10)
                    LazyVGrid(columns: [GridItem(.adaptive(minimum: 144))], spacing: 8) {
                        ForEach(PortalStyle.allCases, id: \.self) { option in
                            choice(selected: style == option, action: { style = option }) {
                                Text(L("portal_" + option.rawValue)).font(.subheadline)
                            }
                        }
                    }
                }.padding(20).frame(maxWidth: 520).frame(maxWidth: .infinity)
            }
            .background(Brand.background)
            .navigationTitle(L("appearance")).navigationBarTitleDisplayMode(.inline)
            .toolbar { ToolbarItem(placement: .confirmationAction) { Button(L("done")) { dismiss() } } }
        }.preferredColorScheme(.dark).tint(Brand.cyan)
    }

    private func choice(selected: Bool, action: @escaping () -> Void, @ViewBuilder label: () -> some View) -> some View {
        Button(action: action) {
            HStack(spacing: 10) {
                label()
                Spacer(minLength: 0)
                if selected { Image(systemName: "checkmark").foregroundColor(Brand.cyan) }
            }
            .padding(12).frame(minHeight: 46).multilineTextAlignment(.leading)
            .background(selected ? Brand.ready : Brand.panel, in: RoundedRectangle(cornerRadius: 16))
        }.buttonStyle(.plain).accessibilityAddTraits(selected ? .isSelected : [])
    }

    private func thumbnail(_ option: HomeLayout) -> some View {
        Canvas { context, _ in
            func bar(_ x: CGFloat, _ y: CGFloat, _ width: CGFloat, _ height: CGFloat = 3) {
                context.fill(Path(CGRect(x: x, y: y, width: width, height: height)), with: .color(Brand.cyan.opacity(0.5)))
            }
            func ring(_ x: CGFloat, _ y: CGFloat, _ radius: CGFloat) {
                let rect = CGRect(x: x - radius, y: y - radius, width: radius * 2, height: radius * 2)
                context.stroke(Path(ellipseIn: rect), with: .color(Brand.cyan), lineWidth: 1.8)
            }
            switch option {
            case .minimal:
                ring(22, 26, 15)
                bar(13, 46, 18)
                bar(6, 55, 32)
                bar(6, 62, 32)
            case .balanced:
                bar(12, 6, 20)
                ring(22, 26, 12)
                for x in [6, 18, 30] { bar(CGFloat(x), 45, 8) }
                bar(6, 55, 32)
                bar(6, 62, 32)
            case .dashboard:
                bar(6, 6, 32)
                bar(6, 18, 12)
                bar(6, 25, 9)
                ring(31, 23, 8)
                for (index, height) in [4, 8, 6, 12, 8, 5, 10, 13].enumerated() {
                    bar(CGFloat(6 + index * 4), CGFloat(50 - height), 3, CGFloat(height))
                }
                bar(6, 56, 14, 9)
                bar(24, 56, 14, 9)
            }
        }.frame(width: 44, height: 72).background(Brand.background, in: RoundedRectangle(cornerRadius: 7))
            .accessibilityHidden(true)
    }
}

extension View {
    func dashboardPanel() -> some View {
        background(Color(red: 21/255, green: 36/255, blue: 53/255), in: RoundedRectangle(cornerRadius: 20))
            .overlay(RoundedRectangle(cornerRadius: 20).strokeBorder(Brand.muted.opacity(0.16)))
    }
}

private let downloadColor = Color(red: 114/255, green: 220/255, blue: 1)
private let uploadColor = Color(red: 173/255, green: 152/255, blue: 1)
let connectedColor = Color(red: 96/255, green: 223/255, blue: 186/255)

struct HomeStatus: View {
    let layout: HomeLayout
    let phase: TunnelPhase
    let text: String
    let metrics: TunnelMetricsSnapshot?
    @Environment(\.locale) private var locale
    @Environment(\.scenePhase) private var scenePhase

    private var color: Color {
        switch phase {
        case .connected: return connectedColor
        case .disconnected: return Brand.muted
        case .error: return .red
        default: return Brand.cyan
        }
    }

    var body: some View {
        let dashboard = layout == .dashboard
        let stack = layout == .balanced ? AnyLayout(HStackLayout(spacing: 10)) :
            AnyLayout(VStackLayout(alignment: dashboard ? .leading : .center, spacing: 6))
        stack {
            HStack(spacing: 7) {
                Circle().fill(color).frame(width: 8, height: 8)
                Text(text).font(.subheadline.weight(.medium))
            }
            if phase == .connected, let started = metrics?.sessionStartedAt {
                TimelineView(.periodic(from: .now, by: scenePhase == .active ? 1 : 3600)) { context in
                    let seconds = max(0, Int(context.date.timeIntervalSince(started)))
                    Text(String(format: "%02d:%02d:%02d", seconds / 3600, seconds / 60 % 60, seconds % 60))
                        .monospacedDigit()
                }
                .font(dashboard ? .title.weight(.semibold) : layout == .minimal ? .title2 : .subheadline)
                .foregroundColor(dashboard ? Brand.text : Brand.muted)
                .lineLimit(1).minimumScaleFactor(0.7)
            } else if dashboard {
                Text("—:—:—").font(.title2).foregroundColor(Brand.muted)
            }
            if dashboard {
                let latency = metrics?.currentLatencyMs.map { TunnelMetricsFormat.latency($0, locale: locale) } ?? "—"
                Label(latency, systemImage: "waveform.path.ecg")
                    .font(.subheadline).foregroundColor(Brand.muted)
                    .accessibilityLabel(L("stats_latency")).accessibilityValue(latency)
            }
        }.frame(minHeight: 48).contentShape(Rectangle())
    }
}

struct ConnectionSpeeds: View {
    let history: SpeedHistory
    @Environment(\.locale) private var locale
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        let sample = history.samples.last
        let latency = history.latest?.currentLatencyMs.map { TunnelMetricsFormat.latency($0, locale: locale) }
        let stack = typeSize.isAccessibilitySize ? AnyLayout(VStackLayout(spacing: 12)) : AnyLayout(HStackLayout(spacing: 8))
        stack {
            value("home_download", sample.map { "↓ " + TunnelMetricsFormat.speed($0.download, locale: locale) }, Brand.cyan)
            value("home_upload", sample.map { "↑ " + TunnelMetricsFormat.speed($0.upload, locale: locale) }, uploadColor)
            value("stats_latency", latency, connectedColor)
        }.frame(maxWidth: .infinity, minHeight: 48).contentShape(Rectangle())
    }

    private func value(_ key: String, _ text: String?, _ color: Color) -> some View {
        VStack(spacing: 4) {
            Text(text ?? "—").font(.subheadline.weight(.semibold)).foregroundColor(color).monospacedDigit()
                .lineLimit(1).minimumScaleFactor(0.72)
            Text(L(key)).font(.caption).foregroundColor(Brand.muted)
        }.frame(maxWidth: .infinity).accessibilityElement(children: .combine)
    }
}

struct DashboardChart: View {
    let samples: [SpeedSample]
    let compact: Bool
    @Environment(\.locale) private var locale

    var body: some View {
        VStack(spacing: compact ? 6 : 10) {
            HStack {
                Text(L("stats_speed")).font(.headline)
                Spacer()
                Image(systemName: "chevron.right").font(.footnote.weight(.semibold)).foregroundColor(Brand.muted)
            }
            ViewThatFits(in: .horizontal) {
                HStack(spacing: 24) { rates }
                VStack(alignment: .leading, spacing: 6) { rates }
            }.frame(maxWidth: .infinity, alignment: .leading)
            chart.frame(height: compact ? 56 : 88)
            HStack {
                Text(L("home_last_minute"))
                Spacer()
                Text(L("stats_now"))
            }.font(.caption2).foregroundColor(Brand.muted)
        }.padding(.horizontal, 16).padding(.vertical, compact ? 10 : 14).dashboardPanel()
    }

    @ViewBuilder private var rates: some View {
        rate("home_download", "↓", samples.last?.download, downloadColor)
        rate("home_upload", "↑", samples.last?.upload, uploadColor)
    }

    private func rate(_ label: String, _ arrow: String, _ speed: Double?, _ color: Color) -> some View {
        let kilo = speed.map { $0 > 0 && $0 < 1_000_000 } ?? false
        let value = speed.map { String(format: "%.1f", locale: locale, $0 / (kilo ? 1000 : 1_000_000)) } ?? "—"
        let unit = L(kilo ? "home_speed_kb" : "home_speed_unit")
        return HStack(spacing: 5) {
            Text(arrow).font(.title3).foregroundColor(color)
            Text(value).font(.headline).monospacedDigit()
            Text(unit).font(.caption).foregroundColor(Brand.muted)
        }.fixedSize().accessibilityElement(children: .ignore).accessibilityLabel("\(L(label)) \(value) \(unit)")
    }

    private var chart: some View {
        Canvas { context, size in
            let top: CGFloat = 7
            for index in 0...3 {
                let y = top + (size.height - top) * CGFloat(index) / 3
                var grid = Path()
                grid.move(to: CGPoint(x: 0, y: y))
                grid.addLine(to: CGPoint(x: size.width, y: y))
                context.stroke(grid, with: .color(Brand.muted.opacity(0.2)), style: StrokeStyle(dash: [3, 5]))
            }
            guard samples.count >= 2, let end = samples.last?.at else { return }
            let peak = samples.reduce(1.0) { max($0, $1.upload, $1.download) }
            let xs = samples.map { size.width * (1 - end.timeIntervalSince($0.at) / 60) }
            func line(_ speed: KeyPath<SpeedSample, Double>) -> Path {
                var path = Path()
                for (index, sample) in samples.enumerated() {
                    let y = size.height - (size.height - top) * sample[keyPath: speed] / peak
                    let point = CGPoint(x: xs[index], y: y)
                    if index == 0 { path.move(to: point) } else { path.addLine(to: point) }
                }
                return path
            }
            let download = line(\.download)
            var area = download
            area.addLine(to: CGPoint(x: size.width, y: size.height))
            area.addLine(to: CGPoint(x: xs[0], y: size.height))
            area.closeSubpath()
            context.fill(area, with: .linearGradient(Gradient(colors: [downloadColor.opacity(0.4), .blue.opacity(0.02)]),
                                                    startPoint: .zero, endPoint: CGPoint(x: 0, y: size.height)))
            context.stroke(download, with: .color(downloadColor), style: StrokeStyle(lineWidth: 2.3, lineJoin: .round))
            context.stroke(line(\.upload), with: .color(uploadColor), style: StrokeStyle(lineWidth: 1.8, lineJoin: .round))
        }.accessibilityHidden(true)
    }
}

struct ServerIcon: View {
    let node: CatalogNode?

    private var flag: String? {
        guard let id = node?.id, let dash = id.firstIndex(of: "-") else { return nil }
        let code = id[..<dash].uppercased()
        guard code.count == 2, Locale.Region.isoRegions.contains(Locale.Region(code)) else { return nil }
        return String(String.UnicodeScalarView(code.unicodeScalars.compactMap { UnicodeScalar(0x1F1E6 + $0.value - 65) }))
    }

    var body: some View {
        Group {
            if let flag { Text(flag).font(.system(size: 22)) }
            else { Image(systemName: node == nil ? "arrow.triangle.branch" : "server.rack").foregroundColor(Brand.cyan) }
        }.frame(width: 40, height: 40).background(Brand.cyan.opacity(0.09), in: Circle()).accessibilityHidden(true)
    }
}
#endif

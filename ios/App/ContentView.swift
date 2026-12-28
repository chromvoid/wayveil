import SwiftUI
import CoreImage.CIFilterBuiltins
#if os(macOS)
import AppKit
#endif

struct ContentView: View {
    @ObservedObject var controller: VPNController
    #if os(iOS)
    @AppStorage("home_layout") private var layout = HomeLayout.balanced
    @State private var showAppearance = false
    @Environment(\.dynamicTypeSize) private var typeSize
    @StateObject private var updateChecker = AppUpdateChecker()
    #endif
    @Environment(\.scenePhase) private var scenePhase
    @Environment(\.locale) private var locale
    @State private var showImport = false
    @State private var importText = ""
    @State private var showAbout = false
    @AppStorage("portal_style") private var portalStyle = PortalStyle.silk
    @State private var showConsent = false
    @State private var consentControlAction: UUID?
    #if os(iOS)
    private let consentKey = "vpn_consent_lifecycle_diagnostics"
    #else
    private let consentKey = "vpn_consent"
    #endif
    @State private var showConnection = false
    @State private var showRouting = false
    @State private var showStats = false
    @State private var exceptionCount = 0

    #if os(iOS)
    private static let addProfileHint = "add_profile_hint"
    #else
    // A Mac has no camera QR scanning, so the hint names only what it offers.
    private static let addProfileHint = "add_profile_hint_mac"
    #endif

    var body: some View {
        ZStack {
            LinearGradient(colors: [Brand.pageTop, Brand.background], startPoint: .top, endPoint: .bottom).ignoresSafeArea()
            #if os(iOS)
            mobileHome
            #else
            ScrollView {
                VStack(spacing: 0) {
                    header
                    Spacer().frame(height: 12)
                    portal()
                    // Always one line, so the rows below never move when the phase changes.
                    Spacer().frame(height: 18)
                    Text(L(controller.presentation.waitingForServer ? "waiting_server" : controller.phase.rawValue)).font(.subheadline).foregroundColor(Brand.muted)
                        .lineLimit(1).minimumScaleFactor(0.85).frame(maxWidth: 330)
                        .contentTransition(.opacity).animation(.easeInOut(duration: 0.25), value: controller.phase)
                    Spacer().frame(height: 28)
                    errorBanner
                    SummaryRow(icon: "server.rack",
                               title: controller.access != nil ? controller.presentation.title : controller.profile?.name ?? L("add_profile"),
                               subtitle: controller.access != nil ? controller.presentation.subtitle : L(controller.profile == nil ? Self.addProfileHint : "own_profile")) { showConnection = true }
                    Spacer().frame(height: 10)
                    SummaryRow(icon: "arrow.triangle.branch", title: L(controller.displayedNode?.russiaExit == true ? "route_all" : "route_ru"),
                               subtitle: controller.displayedNode?.russiaExit != true && exceptionCount > 0 ? String(format: L("routing_exceptions_count"), exceptionCount) : nil) { showRouting = true }
                    if controller.canConnect || controller.phase.running || statsSubtitle != nil {
                        Spacer().frame(height: 10)
                        SummaryRow(icon: "chart.bar.fill", title: L("stats_title"), subtitle: statsSubtitle) { showStats = true }
                    }
                }
                .padding(.horizontal, 24).padding(.vertical, 18).frame(maxWidth: 520)
                .frame(maxWidth: .infinity)
            }
            #endif
        }
        .foregroundColor(Brand.text)
        .onAppear {
            controller.activate()
            refreshExceptionCount()
            #if os(iOS)
            connectIfRequestedByControl()
            #endif
        }
        #if os(iOS)
        .task { await updateChecker.check() }
        .sheet(isPresented: $showAppearance) { AppearanceSheet(layout: $layout, style: $portalStyle) }
        #endif
        .onDisappear { controller.deactivate() }
        .onChange(of: scenePhase) { value in
            if value == .active {
                controller.activate()
                #if os(iOS)
                connectIfRequestedByControl()
                Task { await updateChecker.check() }
                #endif
            } else { controller.deactivate() }
        }
        #if os(iOS)
        .onReceive(NotificationCenter.default.publisher(for: controlConnectRequestedNotification)) { _ in
            connectIfRequestedByControl()
        }
        #endif
        .onOpenURL { url in
            guard !controller.phase.running else { controller.error = L("disconnect_first"); return }
            if url.isFileURL {
                do { importText = try ImportProfileView.readFile(url); showImport = true }
                catch { controller.error = L("read_failed") }
            } else { importText = url.absoluteString; showImport = true }
        }
        .sheet(isPresented: $showImport) { ImportProfileView(controller: controller, text: $importText) }
        .sheet(isPresented: $showAbout) { AboutView() }
        .sheet(isPresented: $showConnection) { ConnectionSheet(controller: controller) }
        .sheet(isPresented: $showRouting, onDismiss: refreshExceptionCount) { RoutingSheet(controller: controller) }
        .sheet(isPresented: $showStats) { StatsSheet(controller: controller) }
        .sheet(isPresented: $showConsent) {
            ConsentView {
                showConsent = false
                ProfileStore.preferences.set(true, forKey: consentKey)
                controller.connect(controlAction: consentControlAction)
            }
        }
    }

    private var header: some View {
        HStack {
            Text(L("app_name")).font(.title.weight(.semibold)).tracking(-1).frame(maxWidth: .infinity, alignment: .leading)
            Menu {
                #if os(iOS)
                Button { showAppearance = true } label: { Label(L("appearance"), systemImage: "paintpalette") }
                #else
                Section(L("portal_animation")) {
                    Picker(L("portal_animation"), selection: $portalStyle) {
                        ForEach(PortalStyle.allCases, id: \.self) { style in
                            Text(L("portal_" + style.rawValue)).tag(style)
                        }
                    }.pickerStyle(.inline).labelsHidden()
                }
                #endif
                Button(L("about")) { showAbout = true }
            } label: {
                Image(systemName: "gearshape.fill").font(.title3).frame(width: 44, height: 44)
            }
            .buttonStyle(.borderless).fixedSize().foregroundColor(Brand.muted).accessibilityLabel(L("settings"))
        }
    }

    private func portal(height: CGFloat = .infinity) -> some View {
        PortalButton(phase: controller.phase, style: portalStyle, traffic: liveTraffic, enabled: true, viewportHeight: height) {
            if controller.phase.running { controller.disconnect() }
            else { connect() }
        }
    }

    @ViewBuilder private var errorBanner: some View {
        if let error = controller.presentation.visibleError {
            HStack {
                Text(error).font(.subheadline).frame(maxWidth: .infinity, alignment: .leading)
                Button { controller.clearError() } label: { Image(systemName: "xmark").frame(width: 44, height: 44) }.buttonStyle(.borderless).accessibilityLabel(L("dismiss_error"))
            }
            .foregroundColor(Color(red: 1, green: 0.71, blue: 0.67)).padding(12)
            .background(Color.red.opacity(0.1), in: RoundedRectangle(cornerRadius: 18))
            .padding(.bottom, 16)
        }
    }

    #if os(iOS)
    private var mobileHome: some View {
        GeometryReader { geometry in
            let width = min(520, geometry.size.width)
            let dashboard = layout == .dashboard
            let compact = geometry.size.height < width * 1.75
            let paired = dashboard && width >= 320 && typeSize <= .xLarge
            ScrollView {
                VStack(spacing: 0) {
                    header.padding(.bottom, 12)
                    if updateChecker.available {
                        SummaryRow(icon: "arrow.down.circle.fill", title: L("update_available"),
                                   subtitle: L("update_available_hint"), border: Brand.cyan.opacity(0.45)) { updateChecker.openAppStore() }
                            .padding(.bottom, 12)
                    }
                    if layout != .minimal { serverButton.padding(.bottom, 12) }
                    Spacer(minLength: 0)
                    if paired {
                        HStack(spacing: 0) {
                            status.frame(maxWidth: .infinity, alignment: .leading)
                            portal(height: geometry.size.height).frame(width: min(216, max(156, width * 0.47)))
                        }
                    } else {
                        portal(height: geometry.size.height).frame(maxWidth: layout == .minimal ? 292 : 260)
                        status
                    }
                    if dashboard { Spacer(minLength: 0) }
                    if layout != .minimal {
                        Button { showStats = true } label: {
                            if dashboard { DashboardChart(samples: controller.history.samples, compact: compact) }
                            else { ConnectionSpeeds(history: controller.history) }
                        }.buttonStyle(.plain).accessibilityHint(L("stats_title"))
                    }
                    if !dashboard { Spacer(minLength: 0) }
                    Spacer().frame(height: dashboard ? 12 : 16)
                    if controller.currentMetrics?.endpointKind == "vless_xhttp_cdn", let quota = controller.catalog?.cdnQuota {
                        quotaCard(quota).padding(.bottom, 12)
                    }
                    errorBanner
                    if layout == .minimal { serverButton.padding(.bottom, 10) }
                    shortcuts(paired: paired)
                }
                .padding(.horizontal, dashboard ? width * 0.056 : 24)
                .padding(.vertical, dashboard ? 10 : 18)
                .frame(maxWidth: 520, minHeight: geometry.size.height).frame(maxWidth: .infinity)
            }.coordinateSpace(name: "homeScroll")
        }
    }

    private var status: some View {
        let key = controller.presentation.waitingForServer ? "waiting_server" :
            controller.currentMetrics?.endpointKind == "vless_xhttp_cdn" ? "cdn_connected" : controller.phase.rawValue
        return Button { showStats = true } label: {
            HomeStatus(layout: layout, phase: controller.phase, text: L(key), metrics: controller.currentMetrics)
        }.buttonStyle(.plain).accessibilityHint(L("stats_title"))
    }

    @ViewBuilder private var serverButton: some View {
        let managed = controller.access != nil
        let auto = managed && controller.selection == .auto
        let node = controller.displayedNode
        let name = managed ? node?.name ?? controller.presentation.title : controller.profile?.name ?? L("add_profile")
        let mode = auto ? L("node_auto") : managed ? controller.catalog?.label :
            L(controller.profile == nil ? Self.addProfileHint : "own_profile")
        if layout == .dashboard && managed {
            let automatic = auto && (controller.phase != .connected || node == nil)
            Button { showConnection = true } label: {
                HStack(spacing: 10) {
                    ServerIcon(node: automatic ? nil : node)
                    Text(automatic ? L("home_auto_server") : name).font(.headline).multilineTextAlignment(.leading)
                    if !automatic {
                        Text(L(auto ? "node_auto" : "home_manual")).font(.caption).foregroundColor(Brand.cyan)
                            .padding(.horizontal, 8).padding(.vertical, 4).background(Brand.cyan.opacity(0.12), in: Capsule())
                    }
                    Spacer(minLength: 0)
                    Image(systemName: "chevron.right").font(.footnote).foregroundColor(Brand.muted)
                }.padding(.horizontal, 14).padding(.vertical, 8).dashboardPanel()
            }.buttonStyle(.plain)
        } else if layout == .balanced && controller.canConnect {
            Button { showConnection = true } label: {
                HStack(spacing: 8) {
                    Image(systemName: "server.rack").foregroundColor(Brand.cyan)
                    Text(name).lineLimit(1)
                    if auto { Text(L("node_auto")).font(.caption).foregroundColor(Brand.cyan) }
                    Image(systemName: "chevron.right").font(.footnote).foregroundColor(Brand.muted)
                }.padding(.horizontal, 16).frame(minHeight: 48).background(Brand.panel, in: Capsule())
            }.buttonStyle(.plain)
        } else {
            SummaryRow(icon: "server.rack", title: name, subtitle: mode) { showConnection = true }
        }
    }

    private func shortcuts(paired: Bool) -> some View {
        let stack = paired ? AnyLayout(HStackLayout(spacing: 12)) : AnyLayout(VStackLayout(spacing: 10))
        let sites = controller.displayedNode?.russiaExit == true ? L("route_all")
            : exceptionCount > 0 ? String(format: L("routing_exceptions_count"), exceptionCount) : L("route_ru")
        return stack {
            shortcut("arrow.triangle.branch", "home_sites", sites, tile: paired) { showRouting = true }
            if layout != .minimal {
                shortcut("chart.bar.fill", "stats_title", trafficSummary, tile: paired) { showStats = true }
            }
        }.fixedSize(horizontal: false, vertical: true)
    }

    @ViewBuilder private func shortcut(_ icon: String, _ title: String, _ subtitle: String, tile: Bool,
                                       action: @escaping () -> Void) -> some View {
        if tile {
            Button(action: action) {
                VStack(alignment: .leading, spacing: 6) {
                    Image(systemName: icon).font(.title3).foregroundColor(Brand.cyan).accessibilityHidden(true)
                    Text(L(title)).font(.subheadline.weight(.semibold))
                    Text(subtitle).font(.caption).foregroundColor(Brand.muted)
                }
                .multilineTextAlignment(.leading).frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
                .padding(14).dashboardPanel()
            }.buttonStyle(.plain)
        } else {
            SummaryRow(icon: icon, title: L(title), subtitle: subtitle, action: action)
        }
    }

    private var trafficSummary: String {
        let total = controller.metrics?.total ?? TunnelTraffic()
        let amount = TunnelMetricsFormat.bytes(total.downloadBytes + total.uploadBytes, locale: locale)
        return String(format: L("stats_total_summary"), amount.replacingOccurrences(of: " ", with: "\u{00a0}"))
    }

    private func quotaCard(_ quota: NodeCatalog.CDNQuota) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            Label(L("cdn_connected"), systemImage: "network").foregroundColor(Brand.cyan)
            if quota.quota_bytes > 0 {
                let used = min(1, max(0, Double(quota.used_bytes) / Double(quota.quota_bytes)))
                let remaining = TunnelMetricsFormat.bytes(max(0, quota.quota_bytes - quota.used_bytes), locale: locale)
                let total = TunnelMetricsFormat.bytes(quota.quota_bytes, locale: locale)
                Text(String(format: L("cdn_remaining"), remaining, total)).font(.footnote).foregroundColor(Brand.muted)
                if let end = try? Date(quota.period_end, strategy: .iso8601) {
                    let format = Date.FormatStyle(locale: locale, timeZone: TimeZone(secondsFromGMT: 3 * 3600)!)
                    let date = end.formatted(format.day().month(.wide))
                    Text(String(format: L("cdn_until"), date)).font(.caption).foregroundColor(Brand.muted)
                }
                ProgressView(value: used).tint(used >= 0.8 ? .orange : Brand.cyan)
            }
        }.frame(maxWidth: .infinity, alignment: .leading).padding(16).background(Brand.panel, in: RoundedRectangle(cornerRadius: 20))
    }

    private func connectIfRequestedByControl() {
        guard let value = ProfileStore.preferences.object(forKey: "control_connect_requested") else { return }
        ProfileStore.preferences.removeObject(forKey: "control_connect_requested")
        connect(controlAction: (value as? String).flatMap(UUID.init(uuidString:)) ?? UUID())
    }
    #endif

    private func connect(controlAction: UUID? = nil) {
        guard !controller.phase.running else { return }
        if !controller.canConnect { showConnection = true }
        else if ProfileStore.preferences.bool(forKey: consentKey) { controller.connect(controlAction: controlAction) }
        else { consentControlAction = controlAction; showConsent = true }
    }

    private func refreshExceptionCount() {
        exceptionCount = (try? RoutingOverrideStore.read()).map { $0.direct.count + $0.proxy.count } ?? 0
    }

    /// Download and upload together, while connected.
    private var liveTraffic: Double? {
        guard controller.phase == .connected, let download = controller.liveDownloadBps else { return nil }
        return download + (controller.liveUploadBps ?? 0)
    }

    private var statsSubtitle: String? {
        if controller.phase == .connected {
            let latency = controller.currentMetrics?.currentLatencyMs.map { TunnelMetricsFormat.latency($0, locale: locale) }
            var speed: String?
            if let download = controller.liveDownloadBps, let upload = controller.liveUploadBps {
                speed = "↓ \(TunnelMetricsFormat.speed(download, locale: locale))  ↑ \(TunnelMetricsFormat.speed(upload, locale: locale))"
            }
            let parts = [latency, speed].compactMap { $0 }
            return parts.isEmpty ? nil : parts.joined(separator: " · ")
        }
        if controller.phase.running { return nil }
        guard let total = controller.metrics?.total, total.downloadBytes + total.uploadBytes > 0 else { return nil }
        return String(format: L("stats_total_summary"), TunnelMetricsFormat.bytes(total.downloadBytes + total.uploadBytes, locale: locale))
    }
}

private func sectionLabel(_ key: String) -> some View {
    Text(L(key)).font(.caption2.weight(.semibold)).tracking(1.3).foregroundColor(Brand.muted)
}

private struct SummaryRow: View {
    let icon: String
    let title: String
    let subtitle: String?
    var border: Color? = nil
    let action: () -> Void
    var body: some View {
        Button(action: action) {
            HStack(spacing: 14) {
                Image(systemName: icon).font(.title3).foregroundColor(Brand.cyan).frame(width: 26).accessibilityHidden(true)
                VStack(alignment: .leading, spacing: 2) {
                    Text(title).font(.body).lineLimit(1)
                    if let subtitle { Text(subtitle).font(.footnote).foregroundColor(Brand.muted).lineLimit(1) }
                }.frame(maxWidth: .infinity, alignment: .leading)
                Image(systemName: "chevron.right").font(.footnote.weight(.semibold)).foregroundColor(Brand.muted).accessibilityHidden(true)
            }
            .padding(.leading, 18).padding(.trailing, 16).padding(.vertical, 14)
            .background(Brand.panel, in: RoundedRectangle(cornerRadius: 20))
            .overlay(RoundedRectangle(cornerRadius: 20).strokeBorder(border ?? .clear, lineWidth: 1))
            .contentShape(RoundedRectangle(cornerRadius: 20))
        }.buttonStyle(.plain)
    }
}

private struct OptionRow<Content: View>: View {
    let selected: Bool
    @ViewBuilder let content: Content
    var body: some View {
        HStack(spacing: 10) { content }
            .padding(.leading, 18).padding(.trailing, 12).padding(.vertical, 8).frame(minHeight: 56)
            .background(Brand.panel, in: RoundedRectangle(cornerRadius: 18))
            .overlay(RoundedRectangle(cornerRadius: 18).stroke(Brand.cyan.opacity(selected ? 0.45 : 0), lineWidth: 1))
    }
}

private struct ConnectionSheet: View {
    private enum Step: Identifiable {
        #if os(iOS)
        case scan
        #endif
        case review
        var id: Self { self }
    }
    private struct ProfileExport: Identifiable {
        let id = UUID()
        let link: String
        let qrCode: CGImage?
    }
    private static let qrContext = CIContext()
    @ObservedObject var controller: VPNController
    @Environment(\.locale) private var locale
    #if os(macOS)
    @Environment(\.dismiss) private var dismiss
    #endif
    @State private var step: Step?
    @State private var showFile = false
    @State private var showRemove = false
    @State private var showRemoveAccess = false
    @State private var profileExport: ProfileExport?
    @State private var importText = ""
    @State private var error: String?

    var body: some View {
        let running = controller.phase.running
        ScrollView {
            VStack(alignment: .leading, spacing: 10) {
                if controller.access != nil {
                    catalogSection
                } else {
                    Text(L("connection_title")).font(.title2.weight(.semibold)).padding(.bottom, 4)
                    if let profile = controller.profile {
                        sectionLabel("profile").padding(.top, 8)
                        OptionRow(selected: true) {
                            VStack(alignment: .leading, spacing: 3) {
                                Text(profile.name).lineLimit(2)
                                Text(profile.server).font(.footnote).foregroundColor(Brand.muted).lineLimit(1)
                            }.frame(maxWidth: .infinity, alignment: .leading)
                            Button {
                                let link = profile.exportLink()
                                profileExport = ProfileExport(link: link, qrCode: Self.makeQRCode(link))
                            } label: { Image(systemName: "square.and.arrow.up").frame(width: 44, height: 44) }
                                .foregroundColor(Brand.muted).accessibilityLabel(L("export_profile"))
                            Button { showRemove = true } label: { Image(systemName: "trash").frame(width: 44, height: 44) }
                                .foregroundColor(Brand.muted).disabled(running).accessibilityLabel(L("remove_profile"))
                        }
                    }
                    Text(L(controller.profile == nil ? "add_profile" : "replace_profile").uppercased())
                        .font(.caption2.weight(.semibold)).tracking(1.3).foregroundColor(Brand.muted).padding(.top, 8)
                    ViewThatFits(in: .horizontal) {
                        HStack(spacing: 8) { sourceButtons }
                        VStack(alignment: .leading, spacing: 8) { sourceButtons }
                    }.disabled(running)
                    if running { Text(L("edit_disconnected")).font(.footnote).foregroundColor(Brand.cyan.opacity(0.7)) }
                }
                if let error { Text(error).font(.footnote).foregroundColor(Color(red: 1, green: 0.71, blue: 0.67)) }
            }
            .padding(.horizontal, 20).padding(.top, 28).padding(.bottom, 24).frame(maxWidth: 520).frame(maxWidth: .infinity)
            .modifier(FitSheet())
        }
        .foregroundColor(Brand.text)
        .background(Brand.background.ignoresSafeArea())
        .preferredColorScheme(.dark).tint(Brand.cyan)
        #if os(macOS)
        .safeAreaInset(edge: .bottom) {
            Button(L("close")) { dismiss() }.keyboardShortcut(.cancelAction).padding(20)
        }
        .frame(minWidth: 380, idealWidth: 440, minHeight: 480, idealHeight: 600)
        #endif
        .sheet(item: $step) { value in
            switch value {
            #if os(iOS)
            case .scan: QRScanner { code in importText = code; step = .review }
            #endif
            case .review: ImportProfileView(controller: controller, text: $importText)
            }
        }
        .sheet(item: $profileExport) { value in
            ExportProfileSheet(link: value.link, qrCode: value.qrCode)
        }
        .fileImporter(isPresented: $showFile, allowedContentTypes: [.json, .plainText]) { result in
            do { importText = try ImportProfileView.readFile(result.get()); error = nil; step = .review }
            catch { self.error = L("read_failed") }
        }
        .alert(L("remove_profile"), isPresented: $showRemove) {
            Button(L("remove"), role: .destructive) { controller.removeProfile() }
            Button(L("cancel"), role: .cancel) { }
        } message: { Text(L("remove_confirm")) }
        .alert(L("remove_access"), isPresented: $showRemoveAccess) {
            Button(L("remove"), role: .destructive) {
                Task { @MainActor in
                    do { try await controller.removeAccess(); error = nil }
                    catch { self.error = accessError(error) }
                }
            }
            Button(L("cancel"), role: .cancel) { }
        } message: { Text(L("remove_access_confirm")) }
    }

    #if os(macOS)
    private var catalogSection: some View {
        Group {
            Text(L("connection_title")).font(.title2.weight(.semibold)).padding(.bottom, 4)
            Text((controller.catalog.map { $0.label.isEmpty ? L("node_catalog") : $0.label } ?? L("node_catalog")).uppercased())
                .font(.caption2.weight(.semibold)).tracking(1.3).foregroundColor(Brand.muted).padding(.top, 8)
            if let expiresAt = controller.catalog?.expiresAt, expiresAt != 0 {
                Text(String(format: L("access_valid_until"), accessDate(expiresAt)))
                    .font(.footnote).foregroundColor(Brand.muted)
            }
            Button {
                Task { @MainActor in
                    do { try await controller.selectServer(nil); error = nil }
                    catch { self.error = accessError(error) }
                }
            } label: {
                OptionRow(selected: controller.selection == .auto) {
                    VStack(alignment: .leading, spacing: 3) {
                        Text(L("node_auto"))
                        Text(L("node_auto_hint")).font(.footnote).foregroundColor(Brand.muted)
                    }.frame(maxWidth: .infinity, alignment: .leading)
                }
            }
            .buttonStyle(.plain)
            .disabled(controller.phase.running || controller.accessLoading)
            ForEach(controller.catalog?.nodes ?? [], id: \.id) { node in
                Button {
                    Task { @MainActor in
                        do { try await controller.selectServer(node.id); error = nil }
                        catch { self.error = accessError(error) }
                    }
                } label: {
                    OptionRow(selected: controller.selection == .pinned && controller.access?.node == node.id) {
                        VStack(alignment: .leading, spacing: 3) {
                            Text(node.name).lineLimit(2)
                            if !node.ready {
                                Text(L("access_activating")).font(.footnote).foregroundColor(Brand.muted)
                            } else if !node.location.isEmpty {
                                Text(node.location).font(.footnote).foregroundColor(Brand.muted)
                            }
                        }.frame(maxWidth: .infinity, alignment: .leading)
                    }
                }
                .buttonStyle(.plain)
                .disabled(!node.ready || controller.phase.running || controller.accessLoading)
            }
            Button(L(controller.accessLoading ? "catalog_refreshing" : "refresh_catalog")) {
                Task { await controller.refreshCatalog() }
            }.buttonStyle(.bordered).disabled(controller.accessLoading).padding(.top, 8)
            Button(L("remove_access"), role: .destructive) { showRemoveAccess = true }
                .buttonStyle(.bordered).disabled(controller.phase.running || controller.accessLoading)
        }
    }
    #else
    private var catalogSection: some View {
        Group {
            HStack {
                Text(L("choose_server")).font(.title2.weight(.semibold))
                Spacer()
                Button { Task { await controller.refreshCatalog() } } label: {
                    Group {
                        if controller.accessLoading { ProgressView() }
                        else { Image(systemName: "arrow.clockwise").foregroundColor(Brand.cyan) }
                    }.frame(width: 44, height: 44)
                }.buttonStyle(.plain).disabled(controller.accessLoading)
                    .accessibilityLabel(L(controller.accessLoading ? "catalog_refreshing" : "refresh_catalog"))
            }
            serverOption(nil)
            if controller.catalog?.nodes.isEmpty != false {
                Text(L("no_nodes")).font(.subheadline).foregroundColor(Brand.muted)
            }
            ForEach(controller.catalog?.nodes ?? [], id: \.id) { node in serverOption(node) }
            if controller.phase == .connected {
                Text(L("server_switch_hint")).font(.footnote).foregroundColor(Brand.cyan)
            }
            Divider()
            Text((controller.catalog.map { $0.label.isEmpty ? L("node_catalog") : $0.label } ?? L("node_catalog")).uppercased())
                .font(.caption2.weight(.semibold)).tracking(1.3).foregroundColor(Brand.muted).padding(.top, 8)
            if let expiresAt = controller.catalog?.expiresAt, expiresAt != 0 {
                Text(String(format: L("access_valid_until"), accessDate(expiresAt)))
                    .font(.footnote).foregroundColor(Brand.muted)
            }
            Button(L("remove_access"), role: .destructive) { showRemoveAccess = true }
                .buttonStyle(.bordered).disabled(controller.phase.running || controller.accessLoading)
        }
    }

    private func serverOption(_ node: CatalogNode?) -> some View {
        let selected = node == nil ? controller.selection == .auto :
            controller.selection == .pinned && controller.access?.node == node?.id
        let ready = node?.ready ?? true
        let active = node != nil && controller.phase == .connected && controller.currentMetrics?.nodeID == node?.id
        return Button {
            guard !selected else { return }
            Task { @MainActor in
                do { try await controller.selectServer(node?.id); error = nil }
                catch { self.error = accessError(error) }
            }
        } label: {
            OptionRow(selected: selected) {
                VStack(spacing: 10) {
                    HStack(spacing: 12) {
                        ServerIcon(node: node)
                        VStack(alignment: .leading, spacing: 4) {
                            Text(node?.name ?? L("node_auto")).font(.headline).foregroundColor(ready ? Brand.text : Brand.muted)
                            if let node {
                                if !node.location.isEmpty && node.location.caseInsensitiveCompare(node.name) != .orderedSame {
                                    Text(node.location).font(.footnote).foregroundColor(Brand.muted)
                                }
                                if node.portMbps > 0 {
                                    Text(String(format: L("server_port_speed"), TunnelMetricsFormat.portSpeed(node.portMbps, locale: locale)))
                                        .font(.caption).foregroundColor(Brand.cyan).padding(.horizontal, 6).padding(.vertical, 2)
                                        .background(Brand.cyan.opacity(0.09), in: RoundedRectangle(cornerRadius: 6))
                                }
                                if node.russiaExit { Text(L("server_russia_exit")).font(.footnote).foregroundColor(Brand.muted) }
                                if !ready { Text(L("server_activating")).font(.footnote).foregroundColor(.orange) }
                                if active { Label(L("server_connected"), systemImage: "checkmark").font(.caption).foregroundColor(.mint) }
                            } else {
                                Text(L("node_auto_hint")).font(.footnote).foregroundColor(Brand.muted)
                            }
                        }.frame(maxWidth: .infinity, alignment: .leading)
                        if selected { Image(systemName: "checkmark.circle.fill").font(.title3).foregroundColor(Brand.cyan) }
                    }
                    if active {
                        Divider()
                        ConnectionSpeeds(history: controller.history)
                    }
                }.multilineTextAlignment(.leading).padding(.vertical, 4)
            }
        }
        .buttonStyle(.plain)
        .accessibilityAddTraits(selected ? .isSelected : [])
        .disabled(!ready || !controller.canSelectServer)
    }
    #endif

    private func accessDate(_ timestamp: Int64) -> String {
        let formatter = DateFormatter()
        formatter.locale = locale
        formatter.dateStyle = .short
        formatter.timeStyle = .short
        return formatter.string(from: Date(timeIntervalSince1970: TimeInterval(timestamp)))
    }

    private func accessError(_ error: Error) -> String {
        guard let failure = error as? AccessFailure else { return L("save_failed") }
        return L(failure.code == "selection_pending" ? failure.code : AccessPresentation.errorKey(failure.code))
    }

    @ViewBuilder private var sourceButtons: some View {
        #if os(iOS)
        PasteButton(payloadType: String.self) { values in
            guard let value = values.first else { return }
            Task { @MainActor in importText = String(value.prefix(ConnectionProfile.maximumLength + 1)); step = .review }
        }
        .labelStyle(.titleAndIcon).buttonBorderShape(.capsule).tint(Brand.ready)
        sourceButton("qrcode.viewfinder", "source_qr") { step = .scan }
        #else
        // A Mac reads the pasteboard without asking, and the system paste button stays disabled for a copied link.
        sourceButton("doc.on.clipboard", "source_paste") {
            guard let value = NSPasteboard.general.string(forType: .string) else { return }
            importText = String(value.prefix(ConnectionProfile.maximumLength + 1)); step = .review
        }
        #endif
        sourceButton("doc", "source_file") { showFile = true }
    }

    private func sourceButton(_ icon: String, _ key: String, action: @escaping () -> Void) -> some View {
        Button(action: action) { Label(L(key), systemImage: icon).lineLimit(1) }
            .buttonStyle(.borderedProminent)
            #if os(iOS)
            .buttonBorderShape(.capsule)
            #endif
            .tint(Brand.ready).foregroundColor(.white)
    }

    private static func makeQRCode(_ link: String) -> CGImage? {
        let filter = CIFilter.qrCodeGenerator()
        filter.message = Data(link.utf8)
        for level in ["M", "L"] {
            filter.correctionLevel = level
            if let image = filter.outputImage {
                let bounds = image.extent.insetBy(dx: -4, dy: -4)
                let background = CIImage(color: .white).cropped(to: bounds)
                return qrContext.createCGImage(image.composited(over: background), from: bounds)
            }
        }
        return nil
    }
}

private struct ExportProfileSheet: View {
    @Environment(\.dismiss) private var dismiss
    @State private var copiedAt: Date?
    let link: String
    let qrCode: CGImage?

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(spacing: 20) {
                    Text(L("export_warning")).font(.subheadline).foregroundColor(Brand.muted)
                        .frame(maxWidth: .infinity, alignment: .leading)
                    if let qrCode {
                        Image(decorative: qrCode, scale: 1).resizable().interpolation(.none).scaledToFit()
                            .frame(maxWidth: 320).accessibilityHidden(true)
                    } else {
                        Text(L("export_qr_too_large")).font(.subheadline).foregroundColor(Brand.muted)
                            .frame(maxWidth: .infinity, alignment: .leading)
                    }
                    Button {
                        #if os(iOS)
                        UIPasteboard.general.setItems([["public.utf8-plain-text": link]],
                            options: [.expirationDate: Date().addingTimeInterval(5 * 60)])
                        #else
                        NSPasteboard.general.clearContents()
                        NSPasteboard.general.setString(link, forType: .string)
                        #endif
                        copiedAt = Date()
                    } label: {
                        Label(L(copiedAt != nil ? "copied" : "copy_link"), systemImage: copiedAt != nil ? "checkmark" : "doc.on.doc")
                            .frame(maxWidth: .infinity, minHeight: 44)
                    }
                    .buttonStyle(.borderedProminent).foregroundColor(Brand.ink)
                    .task(id: copiedAt) {
                        guard copiedAt != nil else { return }
                        do { try await Task.sleep(nanoseconds: 2_000_000_000); copiedAt = nil }
                        catch { }
                    }
                    ShareLink(item: link) {
                        Label(L("share"), systemImage: "square.and.arrow.up").frame(maxWidth: .infinity, minHeight: 44)
                    }.buttonStyle(.bordered)
                }.padding(24).frame(maxWidth: 520).frame(maxWidth: .infinity)
            }
            .background(Brand.background).foregroundColor(Brand.text)
            .navigationTitle(L("export_title"))
            #if os(iOS)
            .navigationBarTitleDisplayMode(.inline)
            #endif
            .toolbar { ToolbarItem(placement: .confirmationAction) { Button(L("close")) { dismiss() } } }
        }
        .preferredColorScheme(.dark).tint(Brand.cyan)
        #if os(macOS)
        .frame(minWidth: 380, idealWidth: 440, minHeight: 520, idealHeight: 640)
        #endif
    }
}

private struct FitSheet: ViewModifier {
    @State private var height: CGFloat = 320
    func body(content: Content) -> some View {
        content
            #if os(iOS)
            .background(GeometryReader { proxy in Color.clear.preference(key: SheetHeightKey.self, value: proxy.size.height) })
            .onPreferenceChange(SheetHeightKey.self) { height = $0 + 12 }
            .presentationDetents([.height(height), .large]).presentationDragIndicator(.visible)
            #endif
    }
}

private struct SheetHeightKey: PreferenceKey {
    static var defaultValue: CGFloat = 0
    static func reduce(value: inout CGFloat, nextValue: () -> CGFloat) { value = max(value, nextValue()) }
}

private struct RoutingSheet: View {
    @ObservedObject var controller: VPNController
    #if os(macOS)
    @Environment(\.dismiss) private var dismiss
    #endif
    @State private var showOverrides = false

    var body: some View {
        let running = controller.phase.running
        ScrollView {
            VStack(alignment: .leading, spacing: 10) {
                Text(L("routing_title")).font(.title2.weight(.semibold)).padding(.bottom, 6)
                Text(L(controller.displayedNode?.russiaExit == true ? "server_russia_exit" : "route_ru_hint")).font(.footnote).foregroundColor(Brand.muted)
                    .padding(.horizontal, 4)
                SummaryRow(icon: "list.bullet", title: L("overrides_title"), subtitle: nil) { showOverrides = true }
                if running { Text(L("edit_disconnected")).font(.footnote).foregroundColor(Brand.cyan.opacity(0.7)) }
            }
            .padding(.horizontal, 20).padding(.top, 28).padding(.bottom, 24).frame(maxWidth: 520).frame(maxWidth: .infinity)
            .modifier(FitSheet())
        }
        .foregroundColor(Brand.text)
        .background(Brand.background.ignoresSafeArea())
        .preferredColorScheme(.dark).tint(Brand.cyan)
        #if os(macOS)
        .safeAreaInset(edge: .bottom) {
            Button(L("close")) { dismiss() }.keyboardShortcut(.cancelAction).padding(20)
        }
        .frame(minWidth: 380, idealWidth: 440, minHeight: 480, idealHeight: 600)
        #endif
        .sheet(isPresented: $showOverrides) { RoutingOverridesView(controller: controller) }
    }
}

private struct StatsSheet: View {
    @ObservedObject var controller: VPNController
    #if os(macOS)
    @Environment(\.dismiss) private var dismiss
    #endif
    @Environment(\.locale) private var locale

    private var connected: Bool { controller.phase == .connected }
    private var sessionMetrics: TunnelMetricsSnapshot? { connected ? controller.currentMetrics : controller.metrics }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 10) {
                Text(L("stats_title")).font(.title2.weight(.semibold)).padding(.bottom, 6)
                statsSection("stats_server") {
                    #if os(iOS)
                    statsRow("stats_server", value: controller.displayedNode?.name ?? controller.connectionProfile?.name ?? "—")
                    if let location = controller.displayedNode?.location, !location.isEmpty {
                        statsRow("stats_location", value: location)
                    }
                    statsRow("stats_address", value: serverAddress)
                    statsRow("stats_protocol", value: protocolName)
                    if let port = controller.displayedNode?.portMbps, port > 0 {
                        statsRow("stats_port_speed", value: TunnelMetricsFormat.portSpeed(port, locale: locale))
                        Text(L("stats_port_hint")).font(.footnote).foregroundColor(Brand.muted)
                    }
                    #else
                    statsRow("stats_server", value: controller.connectionProfile?.name ?? "—")
                    statsRow("stats_address", value: serverAddress)
                    statsRow("stats_protocol", value: "Hysteria2 · UDP")
                    #endif
                }
                statsSection("stats_latency") {
                    statsRow("stats_now", value: latency(controller.currentMetrics?.currentLatencyMs))
                    statsRow("stats_median", value: latency(controller.currentMetrics?.medianLatencyMs))
                }
                statsSection("stats_speed") {
                    statsRow("stats_now", value: liveSpeed)
                    statsRow("stats_median_download", value: downloadSpeed(sessionMetrics?.downloadMedianBps))
                    statsRow("stats_peak", value: downloadSpeed(sessionMetrics?.downloadPeakBps))
                }
                Text(L("stats_median_hint")).font(.footnote).foregroundColor(Brand.muted).padding(.horizontal, 4)
                statsSection("stats_traffic") {
                    statsRow("stats_session", value: traffic(sessionMetrics?.session ?? TunnelTraffic()))
                    statsRow("stats_month", value: traffic(controller.metrics?.monthTraffic() ?? TunnelTraffic()))
                    statsRow("stats_total", value: traffic(controller.metrics?.total ?? TunnelTraffic()), detail: trackingSince)
                }
            }
            .padding(.horizontal, 20).padding(.top, 28).padding(.bottom, 24).frame(maxWidth: 520).frame(maxWidth: .infinity)
            .modifier(FitSheet())
        }
        .foregroundColor(Brand.text)
        .background(Brand.background.ignoresSafeArea())
        .preferredColorScheme(.dark).tint(Brand.cyan)
        #if os(macOS)
        .safeAreaInset(edge: .bottom) {
            Button(L("close")) { dismiss() }.keyboardShortcut(.cancelAction).padding(20)
        }
        .frame(minWidth: 380, idealWidth: 440, minHeight: 480, idealHeight: 600)
        #endif
        .onAppear { controller.setStatsVisible(true) }
        .onDisappear { controller.setStatsVisible(false) }
    }

    private func statsSection<Content: View>(_ key: String, @ViewBuilder content: () -> Content) -> some View {
        VStack(alignment: .leading, spacing: 10) {
            sectionLabel(key).textCase(.uppercase).padding(.horizontal, 4)
            VStack(spacing: 16, content: content).padding(18)
                .background(Brand.panel, in: RoundedRectangle(cornerRadius: 20))
        }.padding(.top, 8)
    }

    private func statsRow(_ key: String, value: String, detail: String? = nil) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 12) {
            Text(L(key)).foregroundColor(Brand.muted)
            VStack(alignment: .trailing, spacing: 3) {
                Text(value).monospacedDigit()
                if let detail { Text(detail).font(.caption).foregroundColor(Brand.muted) }
            }.frame(maxWidth: .infinity, alignment: .trailing).multilineTextAlignment(.trailing)
        }.font(.subheadline).fixedSize(horizontal: false, vertical: true)
    }

    private var protocolName: String {
        if controller.access == nil, controller.profile != nil { return "Hysteria2 · UDP" }
        switch controller.currentMetrics?.endpointKind {
        case "hysteria2": return "Hysteria2 · UDP"
        case "vless_reality": return "VLESS · REALITY · TCP"
        case "vless_xhttp": return "VLESS · XHTTP · TCP"
        case "vless_xhttp_cdn": return "VLESS · XHTTP · CDN"
        default: return "—"
        }
    }

    private var serverAddress: String {
        guard let profile = controller.connectionProfile else { return "—" }
        let server = profile.server.contains(":") ? "[\(profile.server)]" : profile.server
        return "\(server):\(profile.port)"
    }

    private func latency(_ value: Double?) -> String {
        guard connected, let value else { return "—" }
        return TunnelMetricsFormat.latency(value, locale: locale)
    }

    private var liveSpeed: String {
        guard connected, let download = controller.liveDownloadBps, let upload = controller.liveUploadBps else { return "—" }
        return "↓ \(TunnelMetricsFormat.speed(download, locale: locale))  ↑ \(TunnelMetricsFormat.speed(upload, locale: locale))"
    }

    private func downloadSpeed(_ value: Double?) -> String {
        guard let value, value > 0 else { return "—" }
        return TunnelMetricsFormat.speed(value, locale: locale)
    }

    private func traffic(_ value: TunnelTraffic) -> String {
        "↓ \(TunnelMetricsFormat.bytes(value.downloadBytes, locale: locale))  ↑ \(TunnelMetricsFormat.bytes(value.uploadBytes, locale: locale))"
    }

    private var trackingSince: String? {
        guard let date = controller.metrics?.trackingStartedAt else { return nil }
        let formatter = DateFormatter()
        formatter.locale = locale
        formatter.dateStyle = .short
        return String(format: L("stats_since"), formatter.string(from: date))
    }
}

private struct RoutingOverridesView: View {
    @ObservedObject var controller: VPNController
    @Environment(\.dismiss) private var dismiss
    @State private var overrides = RoutingOverrides.empty
    @State private var directInput = ""
    @State private var proxyInput = ""
    @State private var directError: String?
    @State private var proxyError: String?
    @State private var damaged = false
    @State private var clearError: String?

    var body: some View {
        NavigationStack {
            List {
                Section {
                    Text(L("overrides_hint")).foregroundColor(Brand.muted).fixedSize(horizontal: false, vertical: true)
                    if controller.phase.running {
                        Text(L("overrides_reconnect")).foregroundColor(Brand.cyan).fixedSize(horizontal: false, vertical: true)
                    }
                }.listRowBackground(Brand.panel)
                if damaged {
                    Section {
                        VStack(alignment: .leading, spacing: 12) {
                            Text(L("overrides_damaged")).fixedSize(horizontal: false, vertical: true)
                            Button(L("overrides_clear")) { clear() }
                                .frame(minHeight: 44).buttonStyle(.bordered)
                                #if os(iOS)
                                .buttonBorderShape(.capsule)
                                #endif
                            if let clearError { Text(L(clearError)).font(.subheadline).foregroundColor(Brand.muted).fixedSize(horizontal: false, vertical: true) }
                        }
                    }.listRowBackground(Brand.panel)
                }
                overrideSection(.direct, input: $directInput, error: $directError)
                overrideSection(.proxy, input: $proxyInput, error: $proxyError)
            }
            #if os(iOS)
            .listStyle(.insetGrouped)
            #else
            .listStyle(.inset)
            #endif
            .scrollContentBackground(.hidden)
            .background(Brand.background).foregroundColor(Brand.cyan)
            .navigationTitle(L("overrides_title"))
            #if os(iOS)
            .navigationBarTitleDisplayMode(.inline)
            #endif
            .toolbar { ToolbarItem(placement: .confirmationAction) { Button(L("close")) { dismiss() } } }
        }
        .preferredColorScheme(.dark).tint(Brand.cyan)
        #if os(macOS)
        .frame(minWidth: 380, idealWidth: 440, minHeight: 520, idealHeight: 640)
        #endif
        .onAppear {
            do { overrides = try RoutingOverrideStore.read() }
            catch { damaged = true }
        }
    }

    private func overrideSection(_ list: RoutingOverrides.List, input: Binding<String>, error: Binding<String?>) -> some View {
        let names = list == .direct ? overrides.direct : overrides.proxy
        return Section {
            VStack(alignment: .leading, spacing: 10) {
                Text(L("overrides_address")).font(.caption).foregroundColor(Brand.muted)
                TextField(L("overrides_address"), text: input, axis: .vertical)
                    #if os(iOS)
                    .textInputAutocapitalization(.never).keyboardType(.URL)
                    #endif
                    .autocorrectionDisabled()
                    .submitLabel(.done).padding(.vertical, 8)
                    .onSubmit { add(to: list, input: input, error: error) }
                    .onChange(of: input.wrappedValue) { _ in error.wrappedValue = nil }
                if let key = error.wrappedValue {
                    Text(L(key)).font(.subheadline).foregroundColor(Brand.muted).fixedSize(horizontal: false, vertical: true)
                }
                Button(L("overrides_add")) { add(to: list, input: input, error: error) }
                    .frame(minHeight: 44).buttonStyle(.bordered)
                    #if os(iOS)
                    .buttonBorderShape(.capsule)
                    #endif
            }
            if names.isEmpty {
                Text(L("overrides_empty")).font(.subheadline).foregroundColor(Brand.muted)
            }
            ForEach(names, id: \.self) { name in
                HStack(alignment: .top, spacing: 8) {
                    Text(name).font(.subheadline).frame(maxWidth: .infinity, minHeight: 44, alignment: .leading)
                        .fixedSize(horizontal: false, vertical: true)
                    Button { remove(name, from: list, error: error) } label: {
                        Image(systemName: "trash").frame(width: 44, height: 44)
                    }
                    .buttonStyle(.borderless).accessibilityLabel(L("remove"))
                }
                .swipeActions {
                    Button(L("remove")) { remove(name, from: list, error: error) }.tint(Brand.ready)
                }
            }
        } header: {
            Text(L(list == .direct ? "overrides_direct" : "overrides_proxy"))
                .font(.headline).foregroundColor(Brand.cyan).textCase(nil).fixedSize(horizontal: false, vertical: true)
        }
        .listRowBackground(Brand.panel)
    }

    private func add(to list: RoutingOverrides.List, input: Binding<String>, error: Binding<String?>) {
        do {
            overrides = try RoutingOverrideStore.add(input.wrappedValue, to: list)
            input.wrappedValue = ""; error.wrappedValue = nil
        } catch let failure { show(failure, error: error) }
    }

    private func remove(_ name: String, from list: RoutingOverrides.List, error: Binding<String?>) {
        do {
            overrides = try RoutingOverrideStore.remove(name, from: list)
            error.wrappedValue = nil
        } catch let failure { show(failure, error: error) }
    }

    private func show(_ failure: Error, error: Binding<String?>) {
        let key = RoutingOverrideStore.errorKey(failure)
        if key == "overrides_damaged" {
            damaged = true; overrides = .empty; error.wrappedValue = nil
        } else { error.wrappedValue = key }
    }

    private func clear() {
        do {
            try RoutingOverrideStore.remove()
            overrides = .empty; damaged = false; clearError = nil; directError = nil; proxyError = nil
        } catch { clearError = RoutingOverrideStore.errorKey(error) }
    }
}

#if os(iOS)
private struct DiagnosticsPreference: View {
    @State private var enabled = VPNDiagnostics.installation != nil

    var body: some View {
        VStack(alignment: .leading) {
            Toggle(L("send_diagnostics"), isOn: Binding(get: { enabled }, set: {
                VPNDiagnostics.setEnabled($0)
                enabled = VPNDiagnostics.installation != nil
            }))
            Text(L("diagnostics_description")).font(.footnote).foregroundColor(Brand.muted)
        }
    }
}
#endif

private struct ConsentView: View {
    let agree: () -> Void
    @Environment(\.dismiss) private var dismiss
    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 20) {
                    Text(L("consent_body")).frame(maxWidth: .infinity, alignment: .leading)
                    #if os(iOS)
                    DiagnosticsPreference()
                    #endif
                    Link(L("privacy_policy"), destination: URL(string: "https://link.chromvoid.com/privacy")!)
                        .frame(minHeight: 44)
                }.padding(24)
            }
            .background(Brand.background).navigationTitle(L("consent_title"))
            #if os(iOS)
            .navigationBarTitleDisplayMode(.inline)
            #endif
            .safeAreaInset(edge: .bottom) { Button(L("agree_connect"), action: agree).buttonStyle(.borderedProminent).foregroundColor(Brand.ink).padding(20) }
            .toolbar { ToolbarItem(placement: .cancellationAction) { Button(L("cancel")) { dismiss() } } }
        }.preferredColorScheme(.dark).tint(Brand.cyan)
        #if os(macOS)
        .frame(minWidth: 380, idealWidth: 440, minHeight: 520, idealHeight: 640)
        #endif
    }
}

private struct AboutView: View {
    @Environment(\.dismiss) private var dismiss
    @State private var licenses = false
    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(spacing: 24) {
                    Image("Portal").resizable().renderingMode(.template).scaledToFit().frame(width: 72, height: 72).foregroundColor(Brand.cyan).accessibilityHidden(true)
                    if licenses {
                        Text((try? String(contentsOf: Bundle.main.url(forResource: "ThirdPartyNotices", withExtension: "txt")!, encoding: .utf8)) ?? "")
                            .font(.caption).frame(maxWidth: .infinity, alignment: .leading)
                    } else {
                        Text(String(format: L("about_body"), Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "0.1.0", AppIdentity.coreVersion))
                            .frame(maxWidth: .infinity, alignment: .leading)
                        #if os(iOS)
                        DiagnosticsPreference()
                        #endif
                        Button(L("licenses")) { licenses = true }
                        Link(L("privacy_policy"), destination: URL(string: "https://link.chromvoid.com/privacy")!)
                            .frame(minHeight: 44)
                        #if os(iOS)
                        Link(L("source_code"), destination: URL(string: "https://github.com/chromvoid/wayveil/releases")!)
                        #else
                        Link(L("source_code"), destination: URL(string: "https://github.com/chromvoid/wayveil/releases/tag/ios-v0.1.0-build.8")!)
                        #endif
                    }
                }.padding(24)
            }
            .background(Brand.background).navigationTitle(L(licenses ? "licenses" : "about"))
            #if os(iOS)
            .navigationBarTitleDisplayMode(.inline)
            #endif
            .toolbar { ToolbarItem(placement: .confirmationAction) { Button(L("close")) { dismiss() } } }
        }.preferredColorScheme(.dark).tint(Brand.cyan)
        #if os(macOS)
        .frame(minWidth: 380, idealWidth: 440, minHeight: 520, idealHeight: 640)
        #endif
    }
}

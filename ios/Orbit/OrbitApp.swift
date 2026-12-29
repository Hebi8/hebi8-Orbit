import SwiftUI

enum OrbitPalette {
    static let bg = Color(red: 0x10 / 255.0, green: 0x14 / 255.0, blue: 0x1c / 255.0)
    static let card = Color(red: 0x17 / 255.0, green: 0x1c / 255.0, blue: 0x26 / 255.0)
    static let accent = Color(red: 0xa3 / 255.0, green: 0xb8 / 255.0, blue: 0xff / 255.0)
    static let text = Color(red: 0xec / 255.0, green: 0xee / 255.0, blue: 0xf5 / 255.0)
    static let muted = Color(red: 0x8f / 255.0, green: 0x9b / 255.0, blue: 0xb3 / 255.0)
    static let err = Color(red: 1.0, green: 0.45, blue: 0.45)
    static let line = Color.white.opacity(0.08)
}

@main
struct OrbitApp: App {
    var body: some Scene {
        WindowGroup { RootView() }
    }
}

private struct RootView: View {
    private static let hubURLKey = "orbit.hubURL"

    @State private var savedHubURL: URL?
    @State private var showingSetup: Bool
    @State private var setupPrefill: String
    @State private var pendingTokenSeed: PendingClientTokenSeed?
    @State private var webSessionID = UUID()
    @State private var retryToken = 0
    @State private var loadErrorMessage: String?

    init() {
        let parsed = UserDefaults.standard.string(forKey: Self.hubURLKey)
            .flatMap { try? HubConnectionParser.parse($0).baseURL }
        _savedHubURL = State(initialValue: parsed)
        _showingSetup = State(initialValue: parsed == nil)
        _setupPrefill = State(initialValue: parsed?.absoluteString ?? "")
    }

    var body: some View {
        ZStack {
            OrbitPalette.bg.ignoresSafeArea()

            if let hubURL = savedHubURL {
                OrbitWebView(
                    hubURL: hubURL,
                    pendingTokenSeed: pendingTokenSeed,
                    retryToken: retryToken,
                    onOpenSetup: { origin in
                        let trimmed = origin?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
                        setupPrefill = trimmed.isEmpty ? hubURL.absoluteString : trimmed
                        showingSetup = true
                    },
                    onTokenSeeded: { pendingTokenSeed = nil },
                    onLoadError: { loadErrorMessage = $0 }
                )
                .id(webSessionID)
                .ignoresSafeArea()

                if let loadErrorMessage, !showingSetup {
                    OfflineOverlayView(
                        hubURL: hubURL,
                        message: loadErrorMessage,
                        onRetry: { self.loadErrorMessage = nil; retryToken += 1 },
                        onChangeHub: { setupPrefill = hubURL.absoluteString; showingSetup = true }
                    )
                }
            }

            if showingSetup || savedHubURL == nil {
                HubSetupView(
                    initialInput: setupPrefill,
                    canCancel: savedHubURL != nil,
                    onCancel: { showingSetup = false },
                    onConnected: { url, token in
                        UserDefaults.standard.set(url.absoluteString, forKey: Self.hubURLKey)
                        savedHubURL = url
                        setupPrefill = url.absoluteString
                        pendingTokenSeed = token.flatMap { t in
                            HubConnectionParser.canonicalOrigin(for: url).map { PendingClientTokenSeed(origin: $0, token: t) }
                        }
                        loadErrorMessage = nil
                        webSessionID = UUID()
                        showingSetup = false
                    }
                )
            }
        }
        .preferredColorScheme(.dark)
    }
}

private struct OfflineOverlayView: View {
    let hubURL: URL
    let message: String
    let onRetry: () -> Void
    let onChangeHub: () -> Void

    var body: some View {
        ZStack {
            OrbitPalette.bg.opacity(0.96).ignoresSafeArea()
            VStack(alignment: .leading, spacing: 14) {
                Text("Unable to Reach Hub").font(.headline).foregroundColor(OrbitPalette.text)
                Text(hubURL.absoluteString).font(.caption.monospaced()).foregroundColor(OrbitPalette.accent)
                Text(message).font(.footnote).foregroundColor(OrbitPalette.muted).fixedSize(horizontal: false, vertical: true)
                HStack(spacing: 10) {
                    Button("重试", action: onRetry)
                        .font(.subheadline.weight(.semibold)).frame(maxWidth: .infinity).padding(.vertical, 11)
                        .background(OrbitPalette.accent).foregroundColor(OrbitPalette.bg).cornerRadius(10)
                    Button("更换 Hub 地址", action: onChangeHub)
                        .font(.subheadline.weight(.medium)).frame(maxWidth: .infinity).padding(.vertical, 11)
                        .background(Color.white.opacity(0.08)).foregroundColor(OrbitPalette.text).cornerRadius(10)
                }.padding(.top, 4)
            }
            .padding(18).background(OrbitPalette.card).cornerRadius(14)
            .overlay(RoundedRectangle(cornerRadius: 14).stroke(OrbitPalette.line, lineWidth: 1))
            .padding(.horizontal, 24).frame(maxWidth: 440)
        }
    }
}

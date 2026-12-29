import SwiftUI
import UIKit

private struct PairClientRequest: Encodable { let code: String; let deviceName: String? }
private struct PairClientResponse: Decodable { let clientToken: String }
private struct HubAPIErrorResponse: Decodable { let message: String? }

struct HubSetupView: View {
    let canCancel: Bool
    let onCancel: () -> Void
    let onConnected: (URL, String?) -> Void

    @State private var hubInput: String
    @State private var deviceName: String
    @State private var errorMessage: String?
    @State private var isConnecting = false

    init(initialInput: String, canCancel: Bool, onCancel: @escaping () -> Void, onConnected: @escaping (URL, String?) -> Void) {
        self.canCancel = canCancel
        self.onCancel = onCancel
        self.onConnected = onConnected
        _hubInput = State(initialValue: initialInput)
        _deviceName = State(initialValue: UIDevice.current.name)
    }

    var body: some View {
        ZStack {
            OrbitPalette.bg.ignoresSafeArea()
            ScrollView {
                VStack(alignment: .leading, spacing: 20) {
                    VStack(alignment: .leading, spacing: 6) {
                        Text("Orbit").font(.system(size: 28, weight: .semibold)).foregroundColor(OrbitPalette.text)
                        Text("Connect to your Hub via URL, join link, or h8o join command.")
                            .font(.subheadline).foregroundColor(OrbitPalette.muted)
                    }.padding(.top, 24)

                    VStack(alignment: .leading, spacing: 14) {
                        fieldBlock("Hub Address or Invite") {
                            TextField("https://orbit.example.ts.net", text: $hubInput)
                                .keyboardType(.asciiCapable)
                                .textInputAutocapitalization(.never)
                                .autocorrectionDisabled(true)
                                .submitLabel(.go)
                                .onSubmit { connect() }
                        }
                        fieldBlock("Device Name (for pairing)") {
                            TextField("iPhone", text: $deviceName)
                                .autocorrectionDisabled(true)
                                .submitLabel(.go)
                                .onSubmit { connect() }
                        }
                        if let errorMessage {
                            Text(errorMessage).font(.footnote).foregroundColor(OrbitPalette.err)
                                .fixedSize(horizontal: false, vertical: true)
                        }
                        HStack(spacing: 10) {
                            if canCancel {
                                Button("Cancel", action: onCancel)
                                    .disabled(isConnecting)
                                    .frame(maxWidth: .infinity).padding(.vertical, 12)
                                    .background(Color.white.opacity(0.06)).foregroundColor(OrbitPalette.text)
                                    .cornerRadius(10)
                            }
                            Button(action: connect) {
                                HStack(spacing: 8) {
                                    if isConnecting { ProgressView().tint(OrbitPalette.bg).scaleEffect(0.85) }
                                    Text(isConnecting ? "Connecting..." : "Connect").fontWeight(.semibold)
                                }
                                .frame(maxWidth: .infinity).padding(.vertical, 12)
                                .background(OrbitPalette.accent).foregroundColor(OrbitPalette.bg)
                                .cornerRadius(10)
                            }
                            .disabled(isConnecting || hubInput.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                        }.padding(.top, 4)
                    }
                    .padding(16).background(OrbitPalette.card).cornerRadius(14)
                    .overlay(RoundedRectangle(cornerRadius: 14).stroke(OrbitPalette.line, lineWidth: 1))

                    Text("Examples:\n• https://orbit.example.ts.net\n• https://orbit.example.ts.net/#/join/K7QM-2XPA\n• h8o join https://orbit.example.ts.net K7QM-2XPA --no-runner")
                        .font(.caption.monospaced()).foregroundColor(OrbitPalette.muted.opacity(0.85)).lineSpacing(4)
                }
                .padding(.horizontal, 20).frame(maxWidth: 520).frame(maxWidth: .infinity)
            }
        }
        .preferredColorScheme(.dark)
    }

    private func fieldBlock<Content: View>(_ label: String, @ViewBuilder content: () -> Content) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(label).font(.caption.weight(.medium)).foregroundColor(OrbitPalette.muted)
            content()
                .padding(12).background(OrbitPalette.bg).foregroundColor(OrbitPalette.text).cornerRadius(10)
                .overlay(RoundedRectangle(cornerRadius: 10).stroke(Color.white.opacity(0.10), lineWidth: 1))
        }
    }

    private func connect() {
        guard !isConnecting else { return }
        errorMessage = nil
        let parsed: ParsedHubConnection
        do { parsed = try HubConnectionParser.parse(hubInput) }
        catch { errorMessage = error.localizedDescription; return }
        guard let pairingCode = parsed.pairingCode else { onConnected(parsed.baseURL, nil); return }

        isConnecting = true
        let trimmedName = deviceName.trimmingCharacters(in: .whitespacesAndNewlines)
        Task {
            do {
                let token = try await pairClient(baseURL: parsed.baseURL, code: pairingCode, deviceName: trimmedName.isEmpty ? nil : trimmedName)
                isConnecting = false
                onConnected(parsed.baseURL, token)
            } catch {
                isConnecting = false
                errorMessage = error.localizedDescription
            }
        }
    }

    private func pairClient(baseURL: URL, code: String, deviceName: String?) async throws -> String {
        var req = URLRequest(url: baseURL.appendingPathComponent("api/auth/pair-client"))
        req.httpMethod = "POST"
        req.timeoutInterval = 15
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.setValue("1", forHTTPHeaderField: "X-Orbit-Request")
        req.httpBody = try JSONEncoder().encode(PairClientRequest(code: code, deviceName: deviceName))

        let (data, response) = try await URLSession.shared.data(for: req)
        guard let http = response as? HTTPURLResponse else { throw URLError(.badServerResponse) }
        guard (200..<300).contains(http.statusCode) else {
            let msg = (try? JSONDecoder().decode(HubAPIErrorResponse.self, from: data))?.message?.trimmingCharacters(in: .whitespacesAndNewlines)
            throw NSError(domain: "OrbitPairing", code: http.statusCode,
                          userInfo: [NSLocalizedDescriptionKey: (msg?.isEmpty == false ? msg! : "Pairing failed (HTTP \(http.statusCode)).")])
        }
        let paired = try JSONDecoder().decode(PairClientResponse.self, from: data)
        guard !paired.clientToken.isEmpty else {
            throw NSError(domain: "OrbitPairing", code: -1, userInfo: [NSLocalizedDescriptionKey: "Hub returned an empty client token."])
        }
        return paired.clientToken
    }
}

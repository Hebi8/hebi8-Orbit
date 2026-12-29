import AVFAudio
import Foundation

@MainActor
final class AudioSessionCoordinator {
    static let shared = AudioSessionCoordinator()

    private var isCaptureActive = false
    private var observersInstalled = false

    private init() {
        // Keep idle app launch silent: never activate AVAudioSession until capture is requested.
    }

    func prepareForWebMediaCapture() {
        installObserversIfNeeded()
        isCaptureActive = true
        configureAndActivate()
    }

    func endWebMediaCapture() {
        guard isCaptureActive else { return }
        isCaptureActive = false
        let session = AVAudioSession.sharedInstance()
        try? session.overrideOutputAudioPort(.none)
        try? session.setActive(false, options: .notifyOthersOnDeactivation)
    }

    private func installObserversIfNeeded() {
        guard !observersInstalled else { return }
        observersInstalled = true
        let nc = NotificationCenter.default
        nc.addObserver(forName: AVAudioSession.routeChangeNotification, object: nil, queue: .main) { [weak self] _ in
            Task { @MainActor in self?.handleRouteChange() }
        }
        nc.addObserver(forName: AVAudioSession.interruptionNotification, object: nil, queue: .main) { [weak self] note in
            let raw = note.userInfo?[AVAudioSessionInterruptionTypeKey] as? UInt
            Task { @MainActor in self?.handleInterruption(rawType: raw) }
        }
    }

    private func configureAndActivate() {
        let session = AVAudioSession.sharedInstance()
        #if compiler(>=6.2)
        let options: AVAudioSession.CategoryOptions = [.defaultToSpeaker, .allowBluetoothHFP, .allowBluetoothA2DP, .mixWithOthers]
        #else
        let options: AVAudioSession.CategoryOptions = [.defaultToSpeaker, .allowBluetooth, .allowBluetoothA2DP, .mixWithOthers]
        #endif
        try? session.setCategory(.playAndRecord, mode: .default, options: options)
        try? session.setActive(true)
        ensureSpeakerIfEarpieceOnly(session)
    }

    private func handleRouteChange() {
        guard isCaptureActive else { return }
        ensureSpeakerIfEarpieceOnly(AVAudioSession.sharedInstance())
    }

    private func handleInterruption(rawType: UInt?) {
        guard isCaptureActive, let rawType,
              AVAudioSession.InterruptionType(rawValue: rawType) == .ended else { return }
        configureAndActivate()
    }

    private func ensureSpeakerIfEarpieceOnly(_ session: AVAudioSession) {
        let outputs = session.currentRoute.outputs
        guard !outputs.isEmpty, outputs.allSatisfy({ $0.portType == .builtInReceiver }) else { return }
        try? session.overrideOutputAudioPort(.speaker)
    }
}

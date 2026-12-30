import SwiftUI
import UIKit
import WebKit

struct PendingClientTokenSeed: Equatable {
    let origin: String
    let token: String
}

private final class WeakScriptMessageHandler: NSObject, WKScriptMessageHandler {
    weak var target: WKScriptMessageHandler?
    init(_ target: WKScriptMessageHandler) { self.target = target }
    func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage) {
        target?.userContentController(controller, didReceive: message)
    }
}

struct OrbitWebView: UIViewRepresentable {
    let hubURL: URL
    let pendingTokenSeed: PendingClientTokenSeed?
    let retryToken: Int
    let onOpenSetup: (String?) -> Void
    let onTokenSeeded: () -> Void
    let onLoadError: (String?) -> Void

    static let messageHandlerName = "orbitIos"
    private static let shellFlagJS = "window.__ORBIT_IOS_SHELL__ = true;"
    private static let bgUIColor = UIColor(red: 0x10 / 255.0, green: 0x14 / 255.0, blue: 0x1c / 255.0, alpha: 1.0)

    func makeCoordinator() -> Coordinator { Coordinator(self) }

    func makeUIView(context: Context) -> WKWebView {
        let controller = WKUserContentController()
        controller.addUserScript(WKUserScript(source: Self.shellFlagJS, injectionTime: .atDocumentStart, forMainFrameOnly: true))
        if let seed = pendingTokenSeed,
           let hubOrigin = HubConnectionParser.canonicalOrigin(for: hubURL),
           seed.origin.lowercased() == hubOrigin.lowercased(),
           let seedJS = Self.makeTokenSeedScript(origin: hubOrigin.lowercased(), token: seed.token) {
            controller.addUserScript(WKUserScript(source: seedJS, injectionTime: .atDocumentStart, forMainFrameOnly: true))
        }
        controller.add(WeakScriptMessageHandler(context.coordinator), name: Self.messageHandlerName)

        let config = WKWebViewConfiguration()
        config.websiteDataStore = .default()
        config.userContentController = controller
        config.allowsInlineMediaPlayback = true
        config.mediaTypesRequiringUserActionForPlayback = []

        let webView = WKWebView(frame: .zero, configuration: config)
        webView.isOpaque = false
        webView.backgroundColor = Self.bgUIColor
        webView.scrollView.backgroundColor = Self.bgUIColor
        webView.scrollView.contentInsetAdjustmentBehavior = .never
        webView.allowsBackForwardNavigationGestures = true
        webView.uiDelegate = context.coordinator
        webView.navigationDelegate = context.coordinator
        context.coordinator.observeMicCapture(on: webView)
        context.coordinator.lastRetryToken = retryToken
        webView.load(URLRequest(url: hubURL))
        return webView
    }

    func updateUIView(_ webView: WKWebView, context: Context) {
        context.coordinator.parent = self
        if context.coordinator.lastRetryToken != retryToken {
            context.coordinator.lastRetryToken = retryToken
            context.coordinator.seedErrorActive = false
            webView.load(URLRequest(url: hubURL))
        }
    }

    static func dismantleUIView(_ webView: WKWebView, coordinator: Coordinator) {
        coordinator.cleanup()
        webView.configuration.userContentController.removeScriptMessageHandler(forName: messageHandlerName)
        webView.uiDelegate = nil
        webView.navigationDelegate = nil
    }

    private static func makeTokenSeedScript(origin: String, token: String) -> String? {
        guard let oData = try? JSONSerialization.data(withJSONObject: [origin]),
              let tData = try? JSONSerialization.data(withJSONObject: [token]),
              let oJSON = String(data: oData, encoding: .utf8),
              let tJSON = String(data: tData, encoding: .utf8) else { return nil }
        return """
        (function(){var e=\(oJSON)[0],t=\(tJSON)[0],h=window.webkit&&window.webkit.messageHandlers&&window.webkit.messageHandlers.\(messageHandlerName);\
        if(window.location.origin.toLowerCase()!==e)return;\
        try{window.localStorage.setItem('orbit.clientToken',t);\
        if(window.localStorage.getItem('orbit.clientToken')!==t)throw new Error('storage readback mismatch');\
        h&&h.postMessage({type:'tokenSeeded'});}\
        catch(err){h&&h.postMessage({type:'tokenSeedFailed',message:String(err&&err.message||err||'Failed to persist login token')});}})();
        """
    }

    @MainActor
    final class Coordinator: NSObject, WKUIDelegate, WKNavigationDelegate, WKScriptMessageHandler {
        var parent: OrbitWebView
        var lastRetryToken = 0
        var seedErrorActive = false
        private var micObservation: NSKeyValueObservation?
        private var pendingMicCheckTask: Task<Void, Never>?
        private var pendingPanelFallbacks: [UUID: () -> Void] = [:]
        private weak var activeAlert: UIAlertController?

        init(_ parent: OrbitWebView) { self.parent = parent }

        private func cancelPendingMicCheck() {
            pendingMicCheckTask?.cancel()
            pendingMicCheckTask = nil
        }

        private func schedulePendingMicCheck(for webView: WKWebView) {
            cancelPendingMicCheck()
            pendingMicCheckTask = Task { @MainActor [weak self, weak webView] in
                try? await Task.sleep(nanoseconds: 2_500_000_000)
                guard !Task.isCancelled else { return }
                self?.pendingMicCheckTask = nil
                if let webView, webView.microphoneCaptureState != WKMediaCaptureState.none {
                    return
                }
                AudioSessionCoordinator.shared.endWebMediaCapture()
            }
        }

        func observeMicCapture(on webView: WKWebView) {
            micObservation = webView.observe(\.microphoneCaptureState, options: [.old, .new]) { [weak self] _, change in
                let oldState = change.oldValue ?? .none
                let newState = change.newValue ?? .none
                Task { @MainActor [weak self] in
                    if newState == .active {
                        self?.cancelPendingMicCheck()
                        AudioSessionCoordinator.shared.prepareForWebMediaCapture()
                    } else if newState != .none {
                        self?.cancelPendingMicCheck()
                    } else if oldState != .none && newState == .none {
                        self?.cancelPendingMicCheck()
                        AudioSessionCoordinator.shared.endWebMediaCapture()
                    }
                }
            }
        }

        func cleanup() {
            cancelPendingMicCheck()
            micObservation?.invalidate()
            micObservation = nil
            if let alert = activeAlert, alert.presentingViewController != nil { alert.dismiss(animated: false) }
            activeAlert = nil
            let fallbacks = Array(pendingPanelFallbacks.values)
            pendingPanelFallbacks.removeAll()
            fallbacks.forEach { $0() }
            AudioSessionCoordinator.shared.endWebMediaCapture()
        }

        func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage) {
            guard message.name == OrbitWebView.messageHandlerName, message.frameInfo.isMainFrame else { return }
            let sec = message.frameInfo.securityOrigin
            guard HubConnectionParser.matchesHubOrigin(scheme: sec.protocol, host: sec.host, port: sec.port, hubURL: parent.hubURL),
                  let body = message.body as? [String: Any], let type = body["type"] as? String else { return }
            switch type {
            case "openSetup":
                parent.onOpenSetup(body["origin"] as? String)
            case "openExternal":
                if let raw = (body["url"] as? String)?.trimmingCharacters(in: .whitespacesAndNewlines),
                   let url = URL(string: raw),
                   let scheme = url.scheme?.lowercased(),
                   scheme == "http" || scheme == "https" {
                    UIApplication.shared.open(url)
                }
            case "tokenSeeded":
                seedErrorActive = false
                controller.removeAllUserScripts()
                controller.addUserScript(WKUserScript(source: OrbitWebView.shellFlagJS, injectionTime: .atDocumentStart, forMainFrameOnly: true))
                parent.onTokenSeeded()
            case "tokenSeedFailed":
                seedErrorActive = true
                let detail = (body["message"] as? String)?.trimmingCharacters(in: .whitespacesAndNewlines)
                parent.onLoadError(detail?.isEmpty == false ? detail! : "Failed to save client token. Tap Retry to try again.")
            default:
                break
            }
        }

        func webView(_ webView: WKWebView, requestMediaCapturePermissionFor origin: WKSecurityOrigin,
                     initiatedByFrame frame: WKFrameInfo, type: WKMediaCaptureType,
                     decisionHandler: @escaping (WKPermissionDecision) -> Void) {
            let fSec = frame.securityOrigin
            guard HubConnectionParser.shouldGrantMediaCapture(
                isMainFrame: frame.isMainFrame,
                topScheme: origin.protocol, topHost: origin.host, topPort: origin.port,
                frameScheme: fSec.protocol, frameHost: fSec.host, framePort: fSec.port,
                hubURL: parent.hubURL
            ) else {
                decisionHandler(.deny)
                return
            }
            if type == .microphone || type == .cameraAndMicrophone {
                AudioSessionCoordinator.shared.prepareForWebMediaCapture()
                schedulePendingMicCheck(for: webView)
            }
            decisionHandler(.grant)
        }

        func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration,
                     for navigationAction: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
            if let url = navigationAction.request.url {
                if HubConnectionParser.matchesHubOrigin(url: url, hubURL: parent.hubURL), !HubConnectionParser.isExternalPasskeyPath(url) {
                    webView.load(navigationAction.request)
                } else {
                    UIApplication.shared.open(url)
                }
            }
            return nil
        }

        func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage message: String,
                     initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping () -> Void) {
            presentJSPanel(from: webView, message: message, cancelFallback: completionHandler) { alert, finish in
                alert.addAction(UIAlertAction(title: "OK", style: .default) { _ in finish(completionHandler) })
            }
        }

        func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String,
                     initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping (Bool) -> Void) {
            presentJSPanel(from: webView, message: message, cancelFallback: { completionHandler(false) }) { alert, finish in
                alert.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in finish { completionHandler(false) } })
                alert.addAction(UIAlertAction(title: "OK", style: .default) { _ in finish { completionHandler(true) } })
            }
        }

        func webView(_ webView: WKWebView, runJavaScriptTextInputPanelWithPrompt prompt: String, defaultText: String?,
                     initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping (String?) -> Void) {
            presentJSPanel(from: webView, message: prompt, cancelFallback: { completionHandler(nil) }) { alert, finish in
                alert.addTextField { $0.text = defaultText }
                alert.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in finish { completionHandler(nil) } })
                alert.addAction(UIAlertAction(title: "OK", style: .default) { [weak alert] _ in finish { completionHandler(alert?.textFields?.first?.text) } })
            }
        }

        func webView(_ webView: WKWebView, decidePolicyFor navigationAction: WKNavigationAction,
                     decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
            guard let url = navigationAction.request.url else { decisionHandler(.allow); return }
            let scheme = url.scheme?.lowercased() ?? ""
            if scheme == "orbit-desktop", url.host?.lowercased() == "setup" {
                let origin = URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems?.first(where: { $0.name == "origin" })?.value
                parent.onOpenSetup(origin)
                decisionHandler(.cancel)
                return
            }
            if navigationAction.targetFrame?.isMainFrame ?? true,
               HubConnectionParser.isExternalPasskeyPath(url) ||
               ((scheme == "http" || scheme == "https") && navigationAction.navigationType == .linkActivated &&
                !HubConnectionParser.matchesHubOrigin(url: url, hubURL: parent.hubURL)) ||
               !["http", "https", "about", "blob", "data"].contains(scheme) {
                UIApplication.shared.open(url)
                decisionHandler(.cancel)
                return
            }
            decisionHandler(.allow)
        }

        func webView(_ webView: WKWebView, didStartProvisionalNavigation navigation: WKNavigation!) {
            seedErrorActive = false
            if webView.microphoneCaptureState == .none {
                cancelPendingMicCheck()
                AudioSessionCoordinator.shared.endWebMediaCapture()
            }
        }
        func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) { if !seedErrorActive { parent.onLoadError(nil) } }
        func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) { if !seedErrorActive { parent.onLoadError(nil) } }
        func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) { reportError(error) }
        func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) { reportError(error) }
        func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
            cancelPendingMicCheck()
            AudioSessionCoordinator.shared.endWebMediaCapture()
            webView.reload()
        }

        private func reportError(_ error: Error) {
            let nsErr = error as NSError
            if (nsErr.domain == NSURLErrorDomain && nsErr.code == NSURLErrorCancelled) ||
                (nsErr.domain == "WebKitErrorDomain" && nsErr.code == 102) { return }
            parent.onLoadError(error.localizedDescription)
        }

        private func presentJSPanel(
            from webView: WKWebView,
            message: String,
            cancelFallback: @escaping () -> Void,
            configure: (UIAlertController, @escaping (@escaping () -> Void) -> Void) -> Void
        ) {
            guard let presenter = activePresenter(for: webView) else { cancelFallback(); return }
            let id = UUID()
            pendingPanelFallbacks[id] = cancelFallback
            let finish: (@escaping () -> Void) -> Void = { [weak self] invoke in
                guard self?.pendingPanelFallbacks.removeValue(forKey: id) != nil else { return }
                invoke()
            }
            let alert = UIAlertController(title: nil, message: message, preferredStyle: .alert)
            configure(alert, finish)
            activeAlert = alert
            presenter.present(alert, animated: true)
            if alert.presentingViewController == nil {
                activeAlert = nil
                finish(cancelFallback)
            }
        }

        private func activePresenter(for webView: WKWebView) -> UIViewController? {
            guard let window = webView.window,
                  window.windowScene?.activationState == .foregroundActive,
                  var top = window.rootViewController else { return nil }
            while let next = top.presentedViewController {
                if next.isBeingDismissed { return nil }
                top = next
            }
            guard top.viewIfLoaded?.window != nil, !top.isBeingDismissed, !top.isBeingPresented else { return nil }
            return top
        }
    }
}

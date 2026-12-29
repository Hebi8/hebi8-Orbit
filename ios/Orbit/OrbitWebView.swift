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
        context.coordinator.lastRetryToken = retryToken
        webView.load(URLRequest(url: hubURL))
        return webView
    }

    func updateUIView(_ webView: WKWebView, context: Context) {
        context.coordinator.parent = self
        if context.coordinator.lastRetryToken != retryToken {
            context.coordinator.lastRetryToken = retryToken
            webView.load(URLRequest(url: hubURL))
        }
    }

    static func dismantleUIView(_ webView: WKWebView, coordinator: Coordinator) {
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
        (function(){var e=\(oJSON)[0],t=\(tJSON)[0];if(window.location.origin.toLowerCase()!==e)return;\
        try{window.localStorage.setItem('orbit.clientToken',t);}catch(_){}\
        try{window.webkit&&window.webkit.messageHandlers&&window.webkit.messageHandlers.\(messageHandlerName)&&\
        window.webkit.messageHandlers.\(messageHandlerName).postMessage({type:'tokenSeeded'});}catch(_){}})();
        """
    }

    @MainActor
    final class Coordinator: NSObject, WKUIDelegate, WKNavigationDelegate, WKScriptMessageHandler {
        var parent: OrbitWebView
        var lastRetryToken = 0
        init(_ parent: OrbitWebView) { self.parent = parent }

        func userContentController(_ controller: WKUserContentController, didReceive message: WKScriptMessage) {
            guard message.name == OrbitWebView.messageHandlerName, message.frameInfo.isMainFrame else { return }
            let sec = message.frameInfo.securityOrigin
            guard HubConnectionParser.matchesHubOrigin(scheme: sec.protocol, host: sec.host, port: sec.port, hubURL: parent.hubURL),
                  let body = message.body as? [String: Any], let type = body["type"] as? String else { return }
            if type == "openSetup" {
                parent.onOpenSetup(body["origin"] as? String)
            } else if type == "tokenSeeded" {
                controller.removeAllUserScripts()
                controller.addUserScript(WKUserScript(source: OrbitWebView.shellFlagJS, injectionTime: .atDocumentStart, forMainFrameOnly: true))
                parent.onTokenSeeded()
            }
        }

        func webView(_ webView: WKWebView, requestMediaCapturePermissionFor origin: WKSecurityOrigin,
                     initiatedByFrame frame: WKFrameInfo, type: WKMediaCaptureType,
                     decisionHandler: @escaping (WKPermissionDecision) -> Void) {
            guard HubConnectionParser.matchesHubOrigin(scheme: origin.protocol, host: origin.host, port: origin.port, hubURL: parent.hubURL) else {
                decisionHandler(.deny)
                return
            }
            if type == .microphone || type == .cameraAndMicrophone {
                AudioSessionCoordinator.shared.prepareForWebMediaCapture()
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
            guard let presenter = topViewController() else { completionHandler(); return }
            let alert = UIAlertController(title: nil, message: message, preferredStyle: .alert)
            alert.addAction(UIAlertAction(title: "OK", style: .default) { _ in completionHandler() })
            presenter.present(alert, animated: true)
        }

        func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String,
                     initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping (Bool) -> Void) {
            guard let presenter = topViewController() else { completionHandler(false); return }
            let alert = UIAlertController(title: nil, message: message, preferredStyle: .alert)
            alert.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in completionHandler(false) })
            alert.addAction(UIAlertAction(title: "OK", style: .default) { _ in completionHandler(true) })
            presenter.present(alert, animated: true)
        }

        func webView(_ webView: WKWebView, runJavaScriptTextInputPanelWithPrompt prompt: String, defaultText: String?,
                     initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping (String?) -> Void) {
            guard let presenter = topViewController() else { completionHandler(nil); return }
            let alert = UIAlertController(title: nil, message: prompt, preferredStyle: .alert)
            alert.addTextField { $0.text = defaultText }
            alert.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in completionHandler(nil) })
            alert.addAction(UIAlertAction(title: "OK", style: .default) { _ in completionHandler(alert.textFields?.first?.text) })
            presenter.present(alert, animated: true)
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
            if navigationAction.targetFrame?.isMainFrame ?? true {
                if HubConnectionParser.isExternalPasskeyPath(url) ||
                    ((scheme == "http" || scheme == "https") && navigationAction.navigationType == .linkActivated &&
                     !HubConnectionParser.matchesHubOrigin(url: url, hubURL: parent.hubURL)) ||
                    !["http", "https", "about", "blob", "data"].contains(scheme) {
                    UIApplication.shared.open(url)
                    decisionHandler(.cancel)
                    return
                }
            }
            decisionHandler(.allow)
        }

        func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) { parent.onLoadError(nil) }
        func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) { parent.onLoadError(nil) }
        func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) { reportError(error) }
        func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) { reportError(error) }
        func webViewWebContentProcessDidTerminate(_ webView: WKWebView) { webView.reload() }

        private func reportError(_ error: Error) {
            let nsErr = error as NSError
            if (nsErr.domain == NSURLErrorDomain && nsErr.code == NSURLErrorCancelled) ||
                (nsErr.domain == "WebKitErrorDomain" && nsErr.code == 102) { return }
            parent.onLoadError(error.localizedDescription)
        }

        private func topViewController() -> UIViewController? {
            let scenes = UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }
            let scene = scenes.first { $0.activationState == .foregroundActive } ?? scenes.first
            guard var top = scene?.windows.first(where: \.isKeyWindow)?.rootViewController
                    ?? scene?.windows.first?.rootViewController else { return nil }
            while let next = top.presentedViewController { top = next }
            return top
        }
    }
}

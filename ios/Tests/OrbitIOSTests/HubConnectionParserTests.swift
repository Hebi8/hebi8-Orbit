import XCTest
@testable import Orbit

final class HubConnectionParserTests: XCTestCase {
    func testParsesRemoteURLsAndDefaultsToHTTPS() throws {
        let bare = try HubConnectionParser.parse("orbit.example.ts.net")
        XCTAssertEqual(bare.baseURL.absoluteString, "https://orbit.example.ts.net")
        XCTAssertNil(bare.pairingCode)

        let full = try HubConnectionParser.parse("https://ORBIT.EXAMPLE.TS.NET:443/tasks/123?foo=bar#section")
        XCTAssertEqual(full.baseURL.absoluteString, "https://orbit.example.ts.net")
        XCTAssertNil(full.pairingCode)

        let customPort = try HubConnectionParser.parse("https://orbit.example.ts.net:8443/path")
        XCTAssertEqual(customPort.baseURL.absoluteString, "https://orbit.example.ts.net:8443")
        XCTAssertNil(customPort.pairingCode)
    }

    func testParsesLoopbackAndLANAddressesWithHTTPDefault() throws {
        let cases: [(String, String)] = [
            ("127.0.0.1:8787", "http://127.0.0.1:8787"),
            ("[::1]:8787", "http://[::1]:8787"),
            ("localhost:8787", "http://localhost:8787"),
            ("mac-node.local:8787", "http://mac-node.local:8787"),
            ("192.168.1.10:8787", "http://192.168.1.10:8787"),
            ("10.0.0.5:8787", "http://10.0.0.5:8787"),
            ("172.16.4.2:8787", "http://172.16.4.2:8787"),
            ("http://192.168.1.10:80/foo", "http://192.168.1.10"),
            ("172.32.4.2:8787", "https://172.32.4.2:8787"),
        ]
        for (input, expected) in cases {
            let parsed = try HubConnectionParser.parse(input)
            XCTAssertEqual(parsed.baseURL.absoluteString, expected, "Input: \(input)")
            XCTAssertNil(parsed.pairingCode)
        }
    }

    func testParsesJoinLinksAndCLICommands() throws {
        let joinLink = try HubConnectionParser.parse("https://orbit.example.ts.net/#/join/k7qm-2xpa")
        XCTAssertEqual(joinLink.baseURL.absoluteString, "https://orbit.example.ts.net")
        XCTAssertEqual(joinLink.pairingCode, "K7QM-2XPA")

        let scopedLink = try HubConnectionParser.parse("https://orbit.example.ts.net/#/join/K7QM-2XPA?scope=client")
        XCTAssertEqual(scopedLink.baseURL.absoluteString, "https://orbit.example.ts.net")
        XCTAssertEqual(scopedLink.pairingCode, "K7QM-2XPA")

        let cliCmd = try HubConnectionParser.parse("h8o join https://orbit.example.ts.net K7QM-2XPA --no-runner")
        XCTAssertEqual(cliCmd.baseURL.absoluteString, "https://orbit.example.ts.net")
        XCTAssertEqual(cliCmd.pairingCode, "K7QM-2XPA")

        let cliQuoted = try HubConnectionParser.parse("h8o join 'https://orbit.example.ts.net/#/join/K7QM-2XPA' --no-runner")
        XCTAssertEqual(cliQuoted.baseURL.absoluteString, "https://orbit.example.ts.net")
        XCTAssertEqual(cliQuoted.pairingCode, "K7QM-2XPA")

        let cliNamed = try HubConnectionParser.parse("h8o join https://orbit.example.ts.net --name my-phone --code k7qm-2xpa")
        XCTAssertEqual(cliNamed.baseURL.absoluteString, "https://orbit.example.ts.net")
        XCTAssertEqual(cliNamed.pairingCode, "K7QM-2XPA")
    }

    func testRejectsInvalidSchemesAndCredentials() {
        XCTAssertThrowsError(try HubConnectionParser.parse("   ")) { error in
            XCTAssertEqual(error as? HubConnectionParseError, .empty)
        }
        for badScheme in ["ftp://orbit.example.ts.net", "file:///etc/passwd", "javascript:alert(1)", "ws://127.0.0.1:8787"] {
            XCTAssertThrowsError(try HubConnectionParser.parse(badScheme), "Input: \(badScheme)") { error in
                XCTAssertEqual(error as? HubConnectionParseError, .unsupportedScheme)
            }
        }
        for withCreds in ["https://user:pass@example.com", "https://user@example.com"] {
            XCTAssertThrowsError(try HubConnectionParser.parse(withCreds), "Input: \(withCreds)") { error in
                XCTAssertEqual(error as? HubConnectionParseError, .credentialsNotAllowed)
            }
        }
        XCTAssertThrowsError(try HubConnectionParser.parse("h8o join --no-runner")) { error in
            XCTAssertEqual(error as? HubConnectionParseError, .invalidURL)
        }
    }

    func testStrictOriginEqualityAndPasskeyPathCheck() throws {
        let httpsHub = URL(string: "https://orbit.example.ts.net")!
        XCTAssertTrue(HubConnectionParser.matchesHubOrigin(scheme: "https", host: "ORBIT.EXAMPLE.TS.NET", port: 0, hubURL: httpsHub))
        XCTAssertTrue(HubConnectionParser.matchesHubOrigin(scheme: "https", host: "orbit.example.ts.net", port: 443, hubURL: httpsHub))
        XCTAssertTrue(HubConnectionParser.matchesHubOrigin(scheme: "https", host: "orbit.example.ts.net", port: nil, hubURL: httpsHub))
        XCTAssertFalse(HubConnectionParser.matchesHubOrigin(scheme: "http", host: "orbit.example.ts.net", port: 80, hubURL: httpsHub))
        XCTAssertFalse(HubConnectionParser.matchesHubOrigin(scheme: "https", host: "orbit.example.ts.net", port: 8443, hubURL: httpsHub))
        XCTAssertFalse(HubConnectionParser.matchesHubOrigin(scheme: "https", host: "evil.example.com", port: 443, hubURL: httpsHub))
        XCTAssertFalse(HubConnectionParser.matchesHubOrigin(scheme: "about", host: "", port: 0, hubURL: httpsHub))

        let localHub = URL(string: "http://127.0.0.1:8787")!
        XCTAssertTrue(HubConnectionParser.matchesHubOrigin(scheme: "http", host: "127.0.0.1", port: 8787, hubURL: localHub))
        XCTAssertFalse(HubConnectionParser.matchesHubOrigin(scheme: "http", host: "127.0.0.1", port: 8788, hubURL: localHub))
        XCTAssertFalse(HubConnectionParser.matchesHubOrigin(scheme: "http", host: "127.0.0.1", port: 0, hubURL: localHub))

        XCTAssertTrue(HubConnectionParser.isExternalPasskeyPath(URL(string: "https://orbit.example.ts.net/arm/req_123")!))
        XCTAssertTrue(HubConnectionParser.isExternalPasskeyPath(URL(string: "https://orbit.example.ts.net/arm")!))
        XCTAssertFalse(HubConnectionParser.isExternalPasskeyPath(URL(string: "https://orbit.example.ts.net/api/v1/arm/status")!))

        XCTAssertTrue(HubConnectionParser.shouldGrantMediaCapture(
            isMainFrame: true,
            topScheme: "https", topHost: "orbit.example.ts.net", topPort: 0,
            frameScheme: "https", frameHost: "ORBIT.EXAMPLE.TS.NET", framePort: 443,
            hubURL: httpsHub
        ))
        XCTAssertFalse(HubConnectionParser.shouldGrantMediaCapture(
            isMainFrame: false,
            topScheme: "https", topHost: "orbit.example.ts.net", topPort: 443,
            frameScheme: "https", frameHost: "orbit.example.ts.net", framePort: 443,
            hubURL: httpsHub
        ))
        XCTAssertFalse(HubConnectionParser.shouldGrantMediaCapture(
            isMainFrame: true,
            topScheme: "https", topHost: "orbit.example.ts.net", topPort: 443,
            frameScheme: "https", frameHost: "evil.example.com", framePort: 443,
            hubURL: httpsHub
        ))
    }
}

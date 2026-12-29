import Foundation

struct ParsedHubConnection: Equatable {
    let baseURL: URL
    let pairingCode: String?
}

enum HubConnectionParseError: LocalizedError, Equatable {
    case empty, unsupportedScheme, credentialsNotAllowed, invalidURL

    var errorDescription: String? {
        switch self {
        case .empty: return "Enter a Hub URL, join link, or h8o join command."
        case .unsupportedScheme: return "Only http:// and https:// Hub addresses are supported."
        case .credentialsNotAllowed: return "Hub URL must not include embedded credentials."
        case .invalidURL: return "Invalid Hub address. Example: https://orbit.example.ts.net"
        }
    }
}

enum HubConnectionParser {
    static func parse(_ rawInput: String) throws -> ParsedHubConnection {
        let trimmed = stripQuotes(rawInput.trimmingCharacters(in: .whitespacesAndNewlines))
        guard !trimmed.isEmpty else { throw HubConnectionParseError.empty }

        let (rawTarget, cliCode) = extractTargetAndCode(from: trimmed)
        guard !rawTarget.isEmpty else { throw HubConnectionParseError.invalidURL }
        try rejectUnsupportedScheme(in: rawTarget)

        let withScheme = rawTarget.contains("://")
            ? rawTarget
            : "\(isLocalOrLANHost(extractHostCandidate(from: rawTarget)) ? "http" : "https")://\(rawTarget)"

        guard let comp = URLComponents(string: withScheme),
              let scheme = comp.scheme?.lowercased(), scheme == "http" || scheme == "https" else {
            throw HubConnectionParseError.invalidURL
        }
        if comp.user != nil || comp.password != nil { throw HubConnectionParseError.credentialsNotAllowed }
        guard let host = comp.host?.lowercased(), !host.isEmpty, !host.contains(where: \.isWhitespace) else {
            throw HubConnectionParseError.invalidURL
        }
        if let port = comp.port, !(1...65535).contains(port) { throw HubConnectionParseError.invalidURL }

        var canonical = URLComponents()
        canonical.scheme = scheme
        canonical.host = host
        if let port = comp.port, port != defaultPort(for: scheme) { canonical.port = port }
        guard let baseURL = canonical.url else { throw HubConnectionParseError.invalidURL }

        let rawCode = (cliCode ?? extractJoinCode(fromFragment: comp.fragment))?.trimmingCharacters(in: .whitespacesAndNewlines)
        return ParsedHubConnection(baseURL: baseURL, pairingCode: rawCode?.isEmpty == false ? rawCode?.uppercased() : nil)
    }

    static func canonicalOrigin(for url: URL) -> String? {
        guard let comp = URLComponents(url: url, resolvingAgainstBaseURL: false),
              let scheme = comp.scheme?.lowercased(), scheme == "http" || scheme == "https",
              let host = comp.host?.lowercased(), !host.isEmpty else { return nil }
        let formatted = host.contains(":") && !host.hasPrefix("[") ? "[\(host)]" : host
        if let port = comp.port, port != defaultPort(for: scheme) { return "\(scheme)://\(formatted):\(port)" }
        return "\(scheme)://\(formatted)"
    }

    static func normalizedPort(scheme: String, port: Int?) -> Int? {
        guard let fallback = defaultPort(for: scheme.lowercased()) else { return nil }
        guard let port, port != 0 else { return fallback }
        return (1...65535).contains(port) ? port : nil
    }

    static func matchesHubOrigin(scheme: String, host: String, port: Int?, hubURL: URL) -> Bool {
        guard let hubComp = URLComponents(url: hubURL, resolvingAgainstBaseURL: false),
              let hubScheme = hubComp.scheme?.lowercased(),
              let hubHost = hubComp.host?.lowercased(), !hubHost.isEmpty else { return false }
        let candScheme = scheme.lowercased()
        guard candScheme == hubScheme, candScheme == "http" || candScheme == "https" else { return false }
        let normHost = stripBrackets(host.lowercased())
        guard !normHost.isEmpty, normHost == stripBrackets(hubHost) else { return false }
        guard let p1 = normalizedPort(scheme: candScheme, port: port),
              let p2 = normalizedPort(scheme: hubScheme, port: hubComp.port) else { return false }
        return p1 == p2
    }

    static func matchesHubOrigin(url: URL, hubURL: URL) -> Bool {
        guard let comp = URLComponents(url: url, resolvingAgainstBaseURL: false),
              let scheme = comp.scheme, let host = comp.host else { return false }
        return matchesHubOrigin(scheme: scheme, host: host, port: comp.port, hubURL: hubURL)
    }

    static func isExternalPasskeyPath(_ url: URL) -> Bool {
        url.path == "/arm" || url.path.hasPrefix("/arm/")
    }

    private static func defaultPort(for scheme: String) -> Int? {
        scheme == "http" ? 80 : (scheme == "https" ? 443 : nil)
    }

    private static func stripQuotes(_ s: String) -> String {
        guard s.count >= 2,
              (s.hasPrefix("\"") && s.hasSuffix("\"")) || (s.hasPrefix("'") && s.hasSuffix("'")) else { return s }
        return String(s.dropFirst().dropLast())
    }

    private static func stripBrackets(_ h: String) -> String {
        h.hasPrefix("[") && h.hasSuffix("]") ? String(h.dropFirst().dropLast()) : h
    }

    private static func extractTargetAndCode(from input: String) -> (String, String?) {
        var tokens = input.split(whereSeparator: \.isWhitespace).map { stripQuotes(String($0)) }.filter { !$0.isEmpty }
        guard !tokens.isEmpty else { return ("", nil) }
        if tokens.count >= 2, URL(fileURLWithPath: tokens[0]).lastPathComponent.lowercased() == "h8o",
           tokens[1].lowercased() == "join" {
            tokens.removeFirst(2)
        }
        var positional: [String] = []
        var explicitCode: String?
        var i = 0
        while i < tokens.count {
            let tok = tokens[i]
            if tok == "--code", i + 1 < tokens.count { explicitCode = tokens[i + 1]; i += 2 }
            else if tok.hasPrefix("--code=") { explicitCode = String(tok.dropFirst(7)); i += 1 }
            else if (tok == "--name" || tok == "-n"), i + 1 < tokens.count { i += 2 }
            else if tok.hasPrefix("-") { i += 1 }
            else { positional.append(tok); i += 1 }
        }
        guard let target = positional.first else { return ("", nil) }
        return (target, explicitCode ?? (positional.count >= 2 ? positional[1] : nil))
    }

    private static func rejectUnsupportedScheme(in raw: String) throws {
        if let range = raw.range(of: "://") {
            let scheme = raw[..<range.lowerBound].lowercased()
            if scheme != "http" && scheme != "https" { throw HubConnectionParseError.unsupportedScheme }
            return
        }
        guard !raw.hasPrefix("[") else { return }
        let authority = raw[..<(raw.firstIndex(where: { "/?#".contains($0) }) ?? raw.endIndex)]
        guard let colon = authority.firstIndex(of: ":") else { return }
        let head = String(authority[..<colon])
        let tail = String(authority[authority.index(after: colon)...])
        let isPort = !tail.isEmpty && tail.allSatisfy { $0.isASCII && $0.isNumber }
        let isScheme = head.first?.isLetter == true && head.allSatisfy { $0.isLetter || $0.isNumber || "+.-".contains($0) }
        if isScheme && !isPort { throw HubConnectionParseError.unsupportedScheme }
    }

    private static func extractHostCandidate(from raw: String) -> String {
        var auth = String(raw[..<(raw.firstIndex(where: { "/?#".contains($0) }) ?? raw.endIndex)])
        if let at = auth.lastIndex(of: "@") { auth = String(auth[auth.index(after: at)...]) }
        if auth.hasPrefix("["), let close = auth.firstIndex(of: "]") {
            return String(auth[auth.index(after: auth.startIndex)..<close])
        }
        return auth.firstIndex(of: ":").map { String(auth[..<$0]) } ?? auth
    }

    private static func isLocalOrLANHost(_ host: String) -> Bool {
        let lower = stripBrackets(host.lowercased())
        if lower == "localhost" || lower == "::1" || lower.hasSuffix(".local") { return true }
        let parts = lower.split(separator: ".", omittingEmptySubsequences: false)
        let octets = parts.count == 4 ? parts.compactMap { UInt8($0) } : []
        guard octets.count == 4 else { return false }
        let (a, b) = (octets[0], octets[1])
        return a == 127 || a == 10 || (a == 172 && (16...31).contains(b)) || (a == 192 && b == 168) || (a == 169 && b == 254)
    }

    private static func extractJoinCode(fromFragment fragment: String?) -> String? {
        guard let fragment, !fragment.isEmpty else { return nil }
        let route = fragment.split(separator: "?", maxSplits: 1).first.map(String.init) ?? fragment
        let normalized = route.hasPrefix("/") ? route : "/\(route)"
        guard normalized.lowercased().hasPrefix("/join/") else { return nil }
        let seg = String(normalized.dropFirst(6)).split(separator: "/", maxSplits: 1).first.map(String.init) ?? ""
        return seg.removingPercentEncoding ?? seg
    }
}
